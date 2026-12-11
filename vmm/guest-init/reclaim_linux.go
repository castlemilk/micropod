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

func startIdleReclaim(params map[string]string) {
	interval, ok, err := idleReclaimInterval(params)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] %v\n", err)
	}
	if !ok {
		return
	}
	go func() {
		for !trimStopping.Load() {
			time.Sleep(interval)
			if trimStopping.Load() {
				return
			}
			raw, err := os.ReadFile("/proc/meminfo")
			if err != nil {
				continue
			}
			reclaimable, slab := parseReclaimableMemory(raw)
			if reclaimable < idleReclaimMinBytes && slab < idleReclaimSlabMinBytes {
				continue
			}
			if !machineDeepIdle() || trimStopping.Load() {
				continue
			}
			// Drop clean page cache ("1"), or page cache + reclaimable slab
			// dentries/inodes ("3") when build/git trees left >64 MiB of slab.
			// Then compact fragmented 16 KiB pages into 16/32 MiB free blocks
			// so Linux virtio_balloon free-page reporting actually returns them
			// to macOS.
			if slab >= idleReclaimSlabMinBytes {
				_ = os.WriteFile("/proc/sys/vm/drop_caches", []byte("3\n"), 0644)
			} else {
				_ = os.WriteFile("/proc/sys/vm/drop_caches", []byte("1\n"), 0644)
			}
			_ = os.WriteFile("/proc/sys/vm/compact_memory", []byte("1\n"), 0644)
		}
	}()
}
