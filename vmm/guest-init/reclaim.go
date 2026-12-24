package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Idle clean page-cache reclaim: Linux's virtio-balloon free-page reporting
// only gives pages back to macOS once they return to the buddy allocator.
// Cold file page cache from earlier builds or image pulls stays resident
// indefinitely unless dropped when the VM is idle. Dropping ONLY clean page
// cache ("1" -> /proc/sys/vm/drop_caches) leaves active anonymous memory,
// tmpfs (Shmem), dirty pages, and dentries/inodes untouched while returning
// gigabytes of idle host footprint to macOS.
const (
	idleReclaimArg = "mp.idle_reclaim"
	// Keep warm Go/npm/golangci-lint file page cache resident between back-to-back
	// CI jobs (< 5 min apart) while still releasing gigabytes of idle cache and
	// slab dentries back to macOS once a VM is genuinely idle.
	defaultIdleReclaimInterval = 5 * time.Minute
	minIdleReclaimInterval     = 10 * time.Second
	// Only reclaim when clean file cache exceeds 256 MiB (or reclaimable slab
	// dentries/inodes exceed 64 MiB) so small working sets stay hot in RAM.
	idleReclaimMinBytes     = 256 << 20
	idleReclaimSlabMinBytes = 64 << 20
	// Stricter idle thresholds than fstrim so active workloads never lose cache.
	reclaimBusyCPUs     = 0.25
	reclaimIOStallShare = 0.02
	// Active clean page-cache + reclaimable slab high-water trim: on busy CI
	// rigs that never reach deep idle, Linux otherwise holds 20-40 GiB of dead
	// build page cache and multi-GiB dentry/inode slab, which macOS compresses
	// and charges to phys_footprint. Conversely, capping a 48 GiB CI rig at
	// 6 GiB caused 351 active evictions (716 GiB) + 351 compact_memory stalls
	// over 12.85h, forcing 660 GiB of disk re-reads and fragmenting guest RAM
	// into 10,904 macOS VM regions. Every activeReclaimInterval (60s), when
	// clean file cache plus reclaimable slab exceeds the scaled high-water cap
	// (min(16 GiB, max(4 GiB, 25% of MemTotal)), capped at 50% of MemTotal —
	// 12 GiB on a 48 GiB VM, 4 GiB on 10-16 GiB VMs) and I/O stall is modest,
	// reclaim only the coldest LRU clean file pages and reclaimable slab via
	// cgroup v2 memory.reclaim (swappiness=0) in bounded 2 GiB steps down to
	// 75% of the high-water mark, rate-limiting compact_memory to >= 10m.
	activeReclaimInterval               = 60 * time.Second
	activeReclaimBurstInterval          = 20 * time.Second
	activeReclaimMinHighWater           = 4 << 30
	activeReclaimMaxHighWater           = 16 << 30
	activeReclaimMaxStepBytes           = 2 << 30
	activeReclaimElevatedStepBytes      = 4 << 30
	activeReclaimUrgentStepBytes        = 8 << 30
	activeReclaimMinStepBytes           = 256 << 20
	activeReclaimIOStallCeiling         = 0.15
	activeReclaimElevatedIOStallCeiling = 0.25
	activeReclaimUrgentIOStallCeiling   = 0.35
	activeCompactMinInterval            = 10 * time.Minute
	// Short 5m idle lulls between CI waves preserve a warm floor of hot
	// container layers and compilers (min(2 GiB, MemTotal/16)) via LRU
	// memory.reclaim instead of wiping 100% with drop_caches=3. Full
	// drop_caches + compact_memory runs once the VM stays deeply idle for
	// idleDeepIntervals consecutive checks (~15m).
	idleWarmMaxFloorBytes = 2 << 30
	idleDeepIntervals     = 3
	// Path where guest init atomically publishes cumulative idle/active page-cache
	// reclaim counters for /micropod/metrics and Prometheus export.
	reclaimStatsFile = "/run/micropod/reclaim-stats.json"
)

func idleReclaimInterval(params map[string]string) (interval time.Duration, ok bool, err error) {
	value, present := params[idleReclaimArg]
	if !present {
		return defaultIdleReclaimInterval, true, nil
	}
	if value == "off" {
		return 0, false, nil
	}
	seconds, perr := strconv.ParseUint(value, 10, 32)
	if d := time.Duration(seconds) * time.Second; perr == nil && d >= minIdleReclaimInterval {
		return d, true, nil
	}
	return defaultIdleReclaimInterval, true, fmt.Errorf(
		"%s=%q is not \"off\" or an interval of at least %d seconds; reclaiming every %s",
		idleReclaimArg, value, int(minIdleReclaimInterval/time.Second), defaultIdleReclaimInterval,
	)
}

// meminfoReclaimSummary captures the /proc/meminfo fields used by idle and
// active clean page-cache reclaim.
type meminfoReclaimSummary struct {
	memTotalBytes  uint64
	swapTotalBytes uint64
	fileCacheBytes uint64
	slabBytes      uint64
}

func parseMeminfoReclaimSummary(meminfo []byte) meminfoReclaimSummary {
	var memTotal, swapTotal, buffers, cached, shmem, dirty, writeback, sreclaimable uint64
	for line := range bytes.Lines(meminfo) {
		fields := strings.Fields(string(line))
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		bytesVal := kb * 1024
		switch fields[0] {
		case "MemTotal:":
			memTotal = bytesVal
		case "SwapTotal:":
			swapTotal = bytesVal
		case "Buffers:":
			buffers = bytesVal
		case "Cached:":
			cached = bytesVal
		case "Shmem:":
			shmem = bytesVal
		case "Dirty:":
			dirty = bytesVal
		case "Writeback:":
			writeback = bytesVal
		case "SReclaimable:":
			sreclaimable = bytesVal
		}
	}
	var fileCacheBytes uint64
	total := buffers + cached
	pinned := shmem + dirty + writeback
	if total > pinned {
		fileCacheBytes = total - pinned
	}
	return meminfoReclaimSummary{
		memTotalBytes:  memTotal,
		swapTotalBytes: swapTotal,
		fileCacheBytes: fileCacheBytes,
		slabBytes:      sreclaimable,
	}
}

// activeReclaimPlan returns the reclaim step size, next poll interval, and
// allowable I/O PSI stall ceiling for active clean page-cache + slab trimming.
// Under heavy CI write bursts (~200 MB/s), a flat 2 GiB / 60 s (~34 MB/s) cap
// cannot keep up and lets guest page cache climb past 35 GiB, pushing macOS to
// swap out gigabytes of micropod-vmm RAM. Scaling step size and cadence once
// reclaimable memory exceeds 1.5x and 2.0x high-water keeps guest cache near
// the working-set cap without hurting moderate workloads.
func activeReclaimPlan(s meminfoReclaimSummary) (bytes uint64, nextInterval time.Duration, ioCeiling float64) {
	nextInterval = activeReclaimInterval
	ioCeiling = activeReclaimIOStallCeiling
	if s.memTotalBytes == 0 {
		return 0, nextInterval, ioCeiling
	}
	highWater := min(uint64(activeReclaimMaxHighWater), max(uint64(activeReclaimMinHighWater), s.memTotalBytes/4))
	if half := s.memTotalBytes / 2; highWater > half {
		highWater = half
	}
	reclaimable := s.fileCacheBytes + s.slabBytes
	if reclaimable <= highWater {
		return 0, nextInterval, ioCeiling
	}
	stepCap := uint64(activeReclaimMaxStepBytes)
	switch {
	case reclaimable > highWater*2:
		stepCap = activeReclaimUrgentStepBytes
		nextInterval = activeReclaimBurstInterval
		ioCeiling = activeReclaimUrgentIOStallCeiling
	case reclaimable > highWater*3/2:
		stepCap = activeReclaimElevatedStepBytes
		nextInterval = activeReclaimBurstInterval
		ioCeiling = activeReclaimElevatedIOStallCeiling
	}
	target := highWater * 3 / 4
	excess := reclaimable - target
	if excess < activeReclaimMinStepBytes {
		return 0, nextInterval, ioCeiling
	}
	if excess > stepCap {
		return stepCap, nextInterval, ioCeiling
	}
	return excess, nextInterval, ioCeiling
}

// activeReclaimBytes returns how many bytes of coldest clean file cache and
// reclaimable kernel slab (SReclaimable dentries/inodes) to reclaim
// proactively when the machine is active, or 0 when combined reclaimable
// memory is within the working-set high-water bound.
func activeReclaimBytes(s meminfoReclaimSummary) uint64 {
	bytes, _, _ := activeReclaimPlan(s)
	return bytes
}

// idleWarmReclaimBytes returns how many bytes to trim on a short deep-idle
// lull (before idleDeepIntervals consecutive idle periods) while preserving a
// warm floor of min(2 GiB, MemTotal/16) so back-to-back CI waves keep hot
// compiler binaries and container layers resident in RAM.
func idleWarmReclaimBytes(s meminfoReclaimSummary) uint64 {
	if s.memTotalBytes == 0 {
		return 0
	}
	warmFloor := min(uint64(idleWarmMaxFloorBytes), s.memTotalBytes/16)
	reclaimable := s.fileCacheBytes + s.slabBytes
	if reclaimable <= warmFloor {
		return 0
	}
	excess := reclaimable - warmFloor
	if excess < activeReclaimMinStepBytes {
		return 0
	}
	return excess
}

// reclaimStats records cumulative clean page-cache reclaim activity performed
// by guest init so host telemetry and Prometheus can correlate guest reclaims
// with VMM host phys_footprint changes.
type reclaimStats struct {
	IdleRuns         uint64 `json:"idleRuns"`
	IdleBytes        uint64 `json:"idleBytes"`
	ActiveRuns       uint64 `json:"activeRuns"`
	ActiveBytes      uint64 `json:"activeBytes"`
	LastReclaimUnix  int64  `json:"lastReclaimUnix,omitempty"`
	LastMode         string `json:"lastMode,omitempty"`
	LastReclaimBytes uint64 `json:"lastReclaimBytes,omitempty"`
}

type reclaimStatsTracker struct {
	mu    sync.Mutex
	path  string
	stats reclaimStats
}

var guestReclaimStats = &reclaimStatsTracker{path: reclaimStatsFile}

func (t *reclaimStatsTracker) record(mode string, reclaimedBytes uint64, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch mode {
	case "idle":
		t.stats.IdleRuns++
		t.stats.IdleBytes += reclaimedBytes
	case "active":
		t.stats.ActiveRuns++
		t.stats.ActiveBytes += reclaimedBytes
	}
	t.stats.LastReclaimUnix = now.Unix()
	t.stats.LastMode = mode
	t.stats.LastReclaimBytes = reclaimedBytes
	_ = writeReclaimStatsAtomic(t.path, t.stats)
}

func writeReclaimStatsAtomic(path string, st reclaimStats) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// parseReclaimableMemory parses /proc/meminfo and returns clean reclaimable
// file page cache (Buffers + Cached - Shmem - Dirty - Writeback) and
// reclaimable kernel slab (SReclaimable: dentries and inodes).
func parseReclaimableMemory(meminfo []byte) (fileCacheBytes, slabBytes uint64) {
	s := parseMeminfoReclaimSummary(meminfo)
	return s.fileCacheBytes, s.slabBytes
}

// parseReclaimableFileCacheBytes parses /proc/meminfo and returns an estimate
// of clean reclaimable file page cache: (Buffers + Cached - Shmem - Dirty - Writeback).
func parseReclaimableFileCacheBytes(meminfo []byte) uint64 {
	fileCache, _ := parseReclaimableMemory(meminfo)
	return fileCache
}
