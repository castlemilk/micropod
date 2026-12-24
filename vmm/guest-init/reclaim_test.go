package main

import (
	"encoding/json"
	"os"
	"path/filepath"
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
	// 48 GiB VM: high-water is 12 GiB (25% of 48 GiB, <= 16 GiB cap), target is 9 GiB.
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 48 * gib, fileCacheBytes: 12 * gib}); got != 0 {
		t.Fatalf("at 48 GiB high-water: got %d, want 0", got)
	}
	// 12.5 GiB clean cache on 48 GiB VM -> excess 3.5 GiB, capped to 2 GiB per step.
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 48 * gib, fileCacheBytes: 12*gib + 512*(1<<20)}); got != activeReclaimMaxStepBytes {
		t.Fatalf("just above 48 GiB high-water: got %d, want %d", got, activeReclaimMaxStepBytes)
	}
	// 80 GiB VM: high-water capped at 16 GiB (target 12 GiB).
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 80 * gib, fileCacheBytes: 16 * gib}); got != 0 {
		t.Fatalf("at 16 GiB cap: got %d, want 0", got)
	}
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 80 * gib, fileCacheBytes: 17 * gib}); got != activeReclaimMaxStepBytes {
		t.Fatalf("above 16 GiB cap: got %d, want %d", got, activeReclaimMaxStepBytes)
	}
	// 16 GiB VM: high-water is 4 GiB (25%), target 3 GiB.
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 16 * gib, fileCacheBytes: 4 * gib}); got != 0 {
		t.Fatalf("16 GiB at high-water: got %d, want 0", got)
	}
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 16 * gib, fileCacheBytes: 5 * gib}); got != 2*gib {
		t.Fatalf("16 GiB above high-water: got %d, want %d", got, 2*gib)
	}
	// 4 GiB small VM: high-water capped at 50% (2 GiB), target 1.5 GiB.
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 4 * gib, fileCacheBytes: 3 * gib}); got != 3*gib-1536*(1<<20) {
		t.Fatalf("small VM: got %d, want %d", got, 3*gib-1536*(1<<20))
	}
	// Combined clean file cache + SReclaimable slab (e.g. 10.5 GiB file cache +
	// 2.5 GiB dentry/inode slab on 48 GiB VM) triggers bounded active reclaim
	// even when fileCacheBytes alone is under 12 GiB.
	if got := activeReclaimBytes(meminfoReclaimSummary{memTotalBytes: 48 * gib, fileCacheBytes: 10*gib + 512*(1<<20), slabBytes: 2*gib + 512*(1<<20)}); got != activeReclaimMaxStepBytes {
		t.Fatalf("combined file+slab above high-water: got %d, want %d", got, activeReclaimMaxStepBytes)
	}
}

func TestActiveReclaimPlanScalesUnderHeavyCacheBacklog(t *testing.T) {
	const gib = uint64(1 << 30)
	// 48 GiB VM: high-water = 12 GiB, 1.5x = 18 GiB, 2.0x = 24 GiB.
	// Moderate excess (14 GiB): 2 GiB step, 60s cadence, 0.15 IO ceiling.
	b, wait, ioCeil := activeReclaimPlan(meminfoReclaimSummary{memTotalBytes: 48 * gib, fileCacheBytes: 14 * gib})
	if b != activeReclaimMaxStepBytes || wait != activeReclaimInterval || ioCeil != activeReclaimIOStallCeiling {
		t.Fatalf("moderate excess: got (%d, %v, %v)", b, wait, ioCeil)
	}
	// Elevated excess (20 GiB > 18 GiB): 4 GiB step, 20s burst cadence, 0.25 IO ceiling.
	b, wait, ioCeil = activeReclaimPlan(meminfoReclaimSummary{memTotalBytes: 48 * gib, fileCacheBytes: 20 * gib})
	if b != activeReclaimElevatedStepBytes || wait != activeReclaimBurstInterval || ioCeil != activeReclaimElevatedIOStallCeiling {
		t.Fatalf("elevated excess: got (%d, %v, %v)", b, wait, ioCeil)
	}
	// Urgent runaway backlog (35 GiB file + 4 GiB slab > 24 GiB): 8 GiB step, 20s burst cadence, 0.35 IO ceiling.
	b, wait, ioCeil = activeReclaimPlan(meminfoReclaimSummary{memTotalBytes: 48 * gib, fileCacheBytes: 35 * gib, slabBytes: 4 * gib})
	if b != activeReclaimUrgentStepBytes || wait != activeReclaimBurstInterval || ioCeil != activeReclaimUrgentIOStallCeiling {
		t.Fatalf("urgent excess: got (%d, %v, %v)", b, wait, ioCeil)
	}
	// Small 16 GiB VM (high-water 4 GiB, 2x = 8 GiB): at 10 GiB, excess = 7 GiB (< 8 GiB cap).
	b, wait, ioCeil = activeReclaimPlan(meminfoReclaimSummary{memTotalBytes: 16 * gib, fileCacheBytes: 10 * gib})
	if b != 7*gib || wait != activeReclaimBurstInterval || ioCeil != activeReclaimUrgentIOStallCeiling {
		t.Fatalf("16 GiB urgent excess: got (%d, %v, %v)", b, wait, ioCeil)
	}
}

func TestIdleWarmReclaimBytes(t *testing.T) {
	const gib = uint64(1 << 30)
	// 48 GiB VM: warm floor is min(2 GiB, 48/16=3 GiB) = 2 GiB.
	if got := idleWarmReclaimBytes(meminfoReclaimSummary{memTotalBytes: 48 * gib, fileCacheBytes: 2 * gib}); got != 0 {
		t.Fatalf("at 2 GiB warm floor: got %d, want 0", got)
	}
	if got := idleWarmReclaimBytes(meminfoReclaimSummary{memTotalBytes: 48 * gib, fileCacheBytes: 6 * gib, slabBytes: 1 * gib}); got != 5*gib {
		t.Fatalf("above 2 GiB warm floor: got %d, want %d", got, 5*gib)
	}
	// 16 GiB VM: warm floor is 1 GiB (16/16).
	if got := idleWarmReclaimBytes(meminfoReclaimSummary{memTotalBytes: 16 * gib, fileCacheBytes: 3 * gib}); got != 2*gib {
		t.Fatalf("16 GiB above 1 GiB warm floor: got %d, want %d", got, 2*gib)
	}
}

func TestReclaimStatsTrackerAtomicWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reclaim-stats.json")
	tracker := &reclaimStatsTracker{path: path}
	t0 := time.Unix(1_700_000_000, 0)
	tracker.record("active", 1<<30, t0)
	tracker.record("idle", 2<<30, t0.Add(time.Minute))

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read stats: %v", err)
	}
	var got reclaimStats
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.ActiveRuns != 1 || got.ActiveBytes != 1<<30 || got.IdleRuns != 1 || got.IdleBytes != 2<<30 || got.LastMode != "idle" || got.LastReclaimBytes != 2<<30 || got.LastReclaimUnix != t0.Add(time.Minute).Unix() {
		t.Fatalf("unexpected reclaim stats: %+v", got)
	}
}
