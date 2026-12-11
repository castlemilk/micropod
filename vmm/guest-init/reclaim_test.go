package main

import (
	"testing"
	"time"
)

func TestIdleReclaimInterval(t *testing.T) {
	if d, ok, err := idleReclaimInterval(map[string]string{}); err != nil || !ok || d != defaultIdleReclaimInterval {
		t.Fatalf("default: got (%v, %v, %v)", d, ok, err)
	}
	if d, ok, err := idleReclaimInterval(map[string]string{"mp.idle_reclaim": "off"}); err != nil || ok || d != 0 {
		t.Fatalf("off: got (%v, %v, %v)", d, ok, err)
	}
	if d, ok, err := idleReclaimInterval(map[string]string{"mp.idle_reclaim": "30"}); err != nil || !ok || d != 30*time.Second {
		t.Fatalf("30s: got (%v, %v, %v)", d, ok, err)
	}
	if d, ok, err := idleReclaimInterval(map[string]string{"mp.idle_reclaim": "2"}); err == nil || !ok || d != defaultIdleReclaimInterval {
		t.Fatalf("too small: got (%v, %v, %v)", d, ok, err)
	}
}

func TestParseReclaimableFileCacheBytes(t *testing.T) {
	sample := []byte(`MemTotal:       8388608 kB
MemFree:        1048576 kB
Buffers:          65536 kB
Cached:         2097152 kB
Shmem:           524288 kB
Dirty:             8192 kB
Writeback:         2048 kB
`)
	got := parseReclaimableFileCacheBytes(sample)
	want := uint64(65536+2097152-524288-8192-2048) * 1024
	if got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
	// Never underflows when Shmem > Cached.
	underflow := []byte("Cached: 100 kB\nShmem: 200 kB\n")
	if got := parseReclaimableFileCacheBytes(underflow); got != 0 {
		t.Fatalf("expected 0 on underflow, got %d", got)
	}
}

func TestActiveReclaimBytes(t *testing.T) {
	const gib = uint64(1 << 30)
	// 48 GiB VM: high-water is 12 GiB (25%), target is 9 GiB.
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 48 * gib, fileCacheBytes: 11 * gib}); got != 0 {
		t.Fatalf("below high-water: got %d, want 0", got)
	}
	// 20 GiB clean cache -> excess 11 GiB, capped to 2 GiB per step.
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 48 * gib, fileCacheBytes: 20 * gib}); got != activeReclaimMaxStepBytes {
		t.Fatalf("above high-water: got %d, want %d", got, activeReclaimMaxStepBytes)
	}
	// 4 GiB small VM: high-water capped at 50% (2 GiB), target 1.5 GiB.
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 4 * gib, fileCacheBytes: 3 * gib}); got != 3*gib-1536*(1<<20) {
		t.Fatalf("small VM: got %d, want %d", got, 3*gib-1536*(1<<20))
	}
}
