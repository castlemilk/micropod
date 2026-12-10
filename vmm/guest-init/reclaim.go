package main

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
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
	idleReclaimArg             = "mp.idle_reclaim"
	defaultIdleReclaimInterval = 60 * time.Second
	minIdleReclaimInterval     = 10 * time.Second
	// Only reclaim when clean file cache exceeds 256 MiB so small working sets
	// stay hot in RAM.
	idleReclaimMinBytes = 256 << 20
	// Stricter idle thresholds than fstrim so active workloads never lose cache.
	reclaimBusyCPUs     = 0.25
	reclaimIOStallShare = 0.02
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

// parseReclaimableFileCacheBytes parses /proc/meminfo and returns an estimate
// of clean reclaimable file page cache: (Buffers + Cached - Shmem - Dirty - Writeback).
func parseReclaimableFileCacheBytes(meminfo []byte) uint64 {
	var buffers, cached, shmem, dirty, writeback uint64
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
		}
	}
	total := buffers + cached
	pinned := shmem + dirty + writeback
	if total <= pinned {
		return 0
	}
	return total - pinned
}
