//go:build linux

package main

import (
	"fmt"
	"os"
	"time"
)

func machineDeepIdle() bool {
	readCPU := func() (cpuSample, bool) {
		b, err := os.ReadFile("/proc/stat")
		if err != nil {
			return cpuSample{}, false
		}
		s, err := parseProcStat(b)
		return s, err == nil
	}
	readIO := func() (uint64, bool) {
		b, err := os.ReadFile("/proc/pressure/io")
		if err != nil {
			return 0, false
		}
		return psiSomeTotal(b)
	}
	cpu0, ok0 := readCPU()
	io0, ioOK0 := readIO()
	time.Sleep(time.Second)
	cpu1, ok1 := readCPU()
	io1, ioOK1 := readIO()
	if !ok0 || !ok1 || busyCPUs(cpu0, cpu1) >= reclaimBusyCPUs {
		return false
	}
	if ioOK0 && ioOK1 && float64(io1-io0) >= reclaimIOStallShare*1_000_000 {
		return false
	}
	return true
}

func ioStallLow(ceiling float64) bool {
	readIO := func() (uint64, bool) {
		b, err := os.ReadFile("/proc/pressure/io")
		if err != nil {
			return 0, false
		}
		return psiSomeTotal(b)
	}
	io0, ok0 := readIO()
	if !ok0 {
		return true
	}
	time.Sleep(time.Second)
	io1, ok1 := readIO()
	if !ok1 {
		return true
	}
	return float64(io1-io0) < ceiling*1_000_000
}

// reclaimColdFileCache asks cgroup v2 to reclaim `bytes` of coldest clean file
// page cache (swappiness=0 so anonymous memory is never touched). When compact
// is true, it also triggers memory compaction so Linux virtio_balloon free-page
// reporting returns contiguous blocks to macOS; during active CI bursts compact
// is rate-limited to avoid synchronous kernel-wide compaction stalls.
func reclaimColdFileCache(bytes uint64, swapTotal uint64, compact bool) bool {
	const path = "/sys/fs/cgroup/memory.reclaim"
	payload := fmt.Sprintf("%d swappiness=0\n", bytes)
	if err := os.WriteFile(path, []byte(payload), 0644); err == nil {
		if compact {
			_ = os.WriteFile("/proc/sys/vm/compact_memory", []byte("1\n"), 0644)
		}
		return true
	}
	// Fallback for kernels without swappiness= only when no swap is configured
	// (so memory.reclaim can only evict clean file cache, never anonymous pages).
	if swapTotal == 0 {
		if err := os.WriteFile(path, []byte(fmt.Sprintf("%d\n", bytes)), 0644); err == nil {
			if compact {
				_ = os.WriteFile("/proc/sys/vm/compact_memory", []byte("1\n"), 0644)
			}
			return true
		}
	}
	return false
}

func startIdleReclaim(params map[string]string) {
	interval, ok, err := idleReclaimInterval(params)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] %v\n", err)
	}
	if !ok {
		return
	}
	// Two-stage deep-idle clean cache + slab reclaim: short lulls trim down to
	// a warm floor via LRU memory.reclaim so back-to-back CI waves stay warm;
	// sustained idle (>= idleDeepIntervals consecutive checks) drops everything
	// and compacts for maximum host RAM return.
	go func() {
		consecutiveIdle := 0
		for !trimStopping.Load() {
			time.Sleep(interval)
			if trimStopping.Load() {
				return
			}
			raw, err := os.ReadFile("/proc/meminfo")
			if err != nil {
				continue
			}
			s := parseMeminfoReclaimSummary(raw)
			if s.fileCacheBytes < idleReclaimMinBytes && s.slabBytes < idleReclaimSlabMinBytes {
				continue
			}
			if !machineDeepIdle() || trimStopping.Load() {
				consecutiveIdle = 0
				continue
			}
			consecutiveIdle++
			before := s.fileCacheBytes + s.slabBytes
			if consecutiveIdle < idleDeepIntervals {
				excess := idleWarmReclaimBytes(s)
				if excess == 0 {
					continue
				}
				if !reclaimColdFileCache(excess, s.swapTotalBytes, false) {
					continue
				}
			} else {
				// Sustained deep idle: drop clean page cache ("1"), or page cache +
				// reclaimable slab dentries/inodes ("3") when build/git trees left
				// >64 MiB of slab, then compact fragmented pages for virtio_balloon.
				if s.slabBytes >= idleReclaimSlabMinBytes {
					_ = os.WriteFile("/proc/sys/vm/drop_caches", []byte("3\n"), 0644)
				} else {
					_ = os.WriteFile("/proc/sys/vm/drop_caches", []byte("1\n"), 0644)
				}
				_ = os.WriteFile("/proc/sys/vm/compact_memory", []byte("1\n"), 0644)
			}
			var freed uint64
			if afterRaw, err := os.ReadFile("/proc/meminfo"); err == nil {
				afterFile, afterSlab := parseReclaimableMemory(afterRaw)
				if after := afterFile + afterSlab; before > after {
					freed = before - after
				}
			}
			guestReclaimStats.record("idle", freed, time.Now())
		}
	}()
	// Active-rig bounded clean page-cache LRU trim: keeps dead build page cache
	// from growing unbounded when back-to-back CI jobs prevent deep idle.
	go func() {
		var lastCompact time.Time
		wait := activeReclaimInterval
		for !trimStopping.Load() {
			time.Sleep(wait)
			if trimStopping.Load() {
				return
			}
			raw, err := os.ReadFile("/proc/meminfo")
			if err != nil {
				wait = activeReclaimInterval
				continue
			}
			s := parseMeminfoReclaimSummary(raw)
			excess, nextWait, ioCeiling := activeReclaimPlan(s)
			wait = nextWait
			if excess == 0 {
				continue
			}
			if !ioStallLow(ioCeiling) || trimStopping.Load() {
				continue
			}
			now := time.Now()
			doCompact := lastCompact.IsZero() || now.Sub(lastCompact) >= activeCompactMinInterval
			if reclaimColdFileCache(excess, s.swapTotalBytes, doCompact) {
				if doCompact {
					lastCompact = now
				}
				var freed uint64
				if afterRaw, err := os.ReadFile("/proc/meminfo"); err == nil {
					after := parseMeminfoReclaimSummary(afterRaw)
					before := s.fileCacheBytes + s.slabBytes
					afterTotal := after.fileCacheBytes + after.slabBytes
					if before > afterTotal {
						freed = before - afterTotal
					}
					_, afterWait, _ := activeReclaimPlan(after)
					wait = afterWait
				}
				guestReclaimStats.record("active", freed, time.Now())
			}
		}
	}()
}
