package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// What a pass counts as cold and pinned while views hold a unit, when idle
// ages begin (the unit's release, the Mac's sleep), and what a view's exit
// gives the store.

// metacopyAt makes p a metadata-only copy as overlayfs leaves one in an
// upper (its xattr), last used ago.
func metacopyAt(t *testing.T, p string, ago time.Duration) {
	t.Helper()
	writeAged(t, p, 0, ago)
	if err := unix.Setxattr(p, "trusted.overlay.metacopy", nil, 0); err != nil {
		t.Skipf("no trusted xattrs here: %v", err)
	}
	ts := time.Now().Add(-ago)
	if err := os.Chtimes(p, ts, ts); err != nil {
		t.Fatal(err)
	}
}

func mtimeOf(t *testing.T, p string) time.Time {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.ModTime()
}

// A reader's exit gives each store entry it copied up metadata-only that
// copy's mtime (never later than now), and nothing else: not a full copy (a
// reader's own entry), not an entry the store lacks, not an older mtime.
func TestCopyViewUseTimes(t *testing.T) {
	useFence(t, "boot-a")
	store := t.TempDir()
	upper := t.TempDir()
	name := func(n int) string {
		return strings.Repeat("ab", 32)[:62] + []string{"00", "01", "02", "03", "04"}[n] + "-d"
	}
	shard := "ab"
	for i := range 5 {
		writeAged(t, filepath.Join(store, shard, name(i)), 64, 40*time.Hour)
	}
	metacopyAt(t, filepath.Join(upper, shard, name(0)), time.Hour)                      // used an hour ago
	metacopyAt(t, filepath.Join(upper, shard, name(1)), -48*time.Hour)                  // a clock ahead: now at most
	writeAged(t, filepath.Join(upper, shard, name(2)), 64, 0)                           // a full copy: the reader's own
	metacopyAt(t, filepath.Join(upper, shard, name(3)), 50*time.Hour)                   // older than the store's
	metacopyAt(t, filepath.Join(upper, "cd", strings.Repeat("cd", 32)+"-a"), time.Hour) // a shard the store lacks
	sf := openDir(t, store)
	if n := copyViewUseTimes(upper, sf); n != 2 {
		t.Fatalf("copied %d mtimes, want 2", n)
	}
	if got := time.Since(mtimeOf(t, filepath.Join(store, shard, name(0)))); got < 59*time.Minute || got > 61*time.Minute {
		t.Fatalf("entry 0 is %s old, want the copy's hour", got)
	}
	if got := mtimeOf(t, filepath.Join(store, shard, name(1))); got.After(time.Now()) || time.Since(got) > time.Minute {
		t.Fatalf("entry 1 got %s: never later than now", got)
	}
	for _, i := range []int{2, 3, 4} {
		if got := time.Since(mtimeOf(t, filepath.Join(store, shard, name(i)))); got < 39*time.Hour {
			t.Fatalf("entry %d changed: %s old", i, got)
		}
	}
	if _, err := os.Stat(filepath.Join(store, "cd")); !os.IsNotExist(err) {
		t.Fatalf("a shard the store lacked was made: %v", err)
	}
}

// Span multiple getdents buffers in one shard. A second shard and a
// misfiled entry must not borrow the first shard's destination.
func TestCopyViewUseTimesAcrossBuffers(t *testing.T) {
	store, upper := t.TempDir(), t.TempDir()
	const entries = dirWalkBufSize/66 + 1
	for i := range entries {
		name := fmt.Sprintf("ab%062x-d", i)
		metacopyAt(t, filepath.Join(upper, "ab", name), time.Hour)
		writeAged(t, filepath.Join(store, "ab", name), 1, 40*time.Hour)
	}
	misfiled := strings.Repeat("cd", 32) + "-a"
	metacopyAt(t, filepath.Join(upper, "ab", misfiled), time.Hour)
	wrong := filepath.Join(store, "ab", misfiled)
	writeAged(t, wrong, 1, 40*time.Hour)
	outside := filepath.Join(t.TempDir(), "outside")
	writeAged(t, outside, 1, 40*time.Hour)
	metacopyAt(t, filepath.Join(upper, "cd", misfiled), time.Hour)
	if err := os.Mkdir(filepath.Join(store, "cd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(store, "cd", misfiled)); err != nil {
		t.Fatal(err)
	}
	if n := copyViewUseTimes(upper, openDir(t, store)); n != entries {
		t.Fatalf("copied %d mtimes across buffers, want %d", n, entries)
	}
	for _, p := range []string{wrong, outside} {
		if age := time.Since(mtimeOf(t, p)); age < 39*time.Hour {
			t.Fatalf("%s changed: %s old", p, age)
		}
	}
}

// Reader-compiled entries have no metacopy xattr. This path can also
// be measured without permission to set trusted xattrs.
func BenchmarkCopyViewUseTimesFullCopies(b *testing.B) {
	upper := b.TempDir()
	shard := filepath.Join(upper, "ab")
	if err := os.Mkdir(shard, 0o755); err != nil {
		b.Fatal(err)
	}
	for i := range 512 {
		if err := os.WriteFile(filepath.Join(shard, fmt.Sprintf("ab%062x-d", i)), nil, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	store, err := os.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if n := copyViewUseTimes(upper, store); n != 0 {
			b.Fatalf("copied %d full-entry mtimes", n)
		}
	}
}

// A writer's exit gives the store a copied-up entry's mtime never later
// than now.
func TestWriterHarvestNeverDatesAnEntryAhead(t *testing.T) {
	useFence(t, "boot-a")
	store := t.TempDir()
	upper := t.TempDir()
	name := strings.Repeat("ef", 32) + "-d"
	writeAged(t, filepath.Join(store, "ef", name), 64, 40*time.Hour)
	metacopyAt(t, filepath.Join(upper, "ef", name), -24*time.Hour)
	if _, err := harvestWriterUpper(upper, openDir(t, store), nil); err != nil {
		t.Fatal(err)
	}
	if got := mtimeOf(t, filepath.Join(store, "ef", name)); got.After(time.Now()) || time.Since(got) > time.Minute {
		t.Fatalf("the store's entry got %s", got)
	}
}

// While views hold a unit, an old entry a view copied up is not cold (a live
// trim leaves it), so reclaimable and stuck say what a pass can really free;
// and what a writer's view holds in its upper on the cache disk is counted,
// pinned, with the container named.
func TestPressureCountsViewsCopiesAndUppers(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{"eviction":{"unitCapPct":0,"liveTrim":true}}`)
	viewed := r.entry("pv", 1, mib, 30*time.Hour)
	r.entry("pv", 2, mib, 30*time.Hour)
	if err := touchUsed("pv", "gobuild"); err != nil {
		t.Fatal(err)
	}
	upper := filepath.Join(cacheRoot, ".views", "0123456789ab", "upper")
	n := filepath.Base(viewed)
	writeAged(t, filepath.Join(upper, n[:2], n), 0, 0)
	writeAged(t, filepath.Join(upper, "ff", strings.Repeat("ff", 32)+"-d"), 3*mib, 0)
	lock, err := unitLock("pv", "gobuild", false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	noteTrimHolder("pv", "gobuild", lock, trimHolder{mode: trimHolderView, upper: upper, who: "c0ffee0writ"})
	defer forgetTrimHolder("pv", "gobuild", lock)

	snap := r.eng.inspectCaches(true)
	u := unitUsage(t, snap, "pv", "gobuild")
	if u.ColdBytes < mib || u.ColdBytes >= 2*mib {
		t.Fatalf("cold %d: want the one entry no view copied up", u.ColdBytes)
	}
	if u.ViewUpperBytes < 3*mib || snap.Totals.ViewUpperBytes != u.ViewUpperBytes {
		t.Fatalf("view upper %d (totals %d)", u.ViewUpperBytes, snap.Totals.ViewUpperBytes)
	}
	p := snap.Pressure
	var named bool
	for _, pin := range p.Pinned {
		if pin.Reason == pinViewUpper && pin.Bytes == u.ViewUpperBytes && strings.Contains(pin.Why, "c0ffee0writ") {
			named = true
		}
	}
	if !named || p.PinnedByReason[pinViewUpper] != u.ViewUpperBytes || p.ReclaimableBytes >= 2*mib {
		t.Fatalf("pressure %+v", p)
	}
	ex, err := r.eng.explainCacheUnit("pv", "gobuild")
	if err != nil || ex.Usage.ColdBytes != u.ColdBytes || !strings.Contains(strings.Join(ex.Reasons, "; "), "c0ffee0writ") {
		t.Fatalf("explain %+v %v", ex, err)
	}
}

// fakeClock drives cacheClock: wall and monotonic time set by the test.
type fakeClock struct{ r clockReading }

func useFakeClock(t *testing.T, wall time.Time) *fakeClock {
	t.Helper()
	c := &fakeClock{r: clockReading{wall: wall, mono: time.Hour}}
	prevRead, prevClock := readCacheClock, cacheClock
	readCacheClock = func() clockReading { return c.r }
	cacheClock = &clockSteps{}
	cacheClock.observe()
	t.Cleanup(func() { readCacheClock, cacheClock = prevRead, prevClock })
	return c
}

// run advances both clocks; sleep moves only the wall clock (the guest's
// counter stops while the Mac sleeps; the host steps the wall clock after).
func (c *fakeClock) run(d time.Duration)   { c.r.wall, c.r.mono = c.r.wall.Add(d), c.r.mono+d }
func (c *fakeClock) sleep(d time.Duration) { c.r.wall = c.r.wall.Add(d) }

// A cutoff leaves out the time the Mac slept: after a 7-hour sleep, 6 hours
// of idle age reach 13 hours back; a step before the cutoff moves nothing;
// small corrections and backward steps are not steps.
func TestIdleCutoffsLeaveOutTheMacsSleep(t *testing.T) {
	start := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	c := useFakeClock(t, start)
	c.run(time.Hour)
	if got := cacheClock.cutoff(6 * time.Hour); !got.Equal(start.Add(-5 * time.Hour)) {
		t.Fatalf("no sleep: cutoff %s", got)
	}
	c.sleep(7 * time.Hour)
	c.run(2 * time.Second)
	now := c.r.wall
	if got := cacheClock.cutoff(6 * time.Hour); !got.Equal(now.Add(-13 * time.Hour)) {
		t.Fatalf("after a 7h sleep: cutoff %s, want %s", got, now.Add(-13*time.Hour))
	}
	// A day later the sleep is older than any 6-hour cutoff.
	c.run(24 * time.Hour)
	if got := cacheClock.cutoff(6 * time.Hour); !got.Equal(c.r.wall.Add(-6 * time.Hour)) {
		t.Fatalf("a day on: cutoff %s", got)
	}
	// Under a 30-hour age it still counts.
	if got := cacheClock.cutoff(30 * time.Hour); !got.Equal(c.r.wall.Add(-37 * time.Hour)) {
		t.Fatalf("30h a day on: cutoff %s", got)
	}
	// A second's correction and a step back are not sleeps.
	c.r.wall = c.r.wall.Add(time.Second)
	c.r.wall = c.r.wall.Add(-time.Hour)
	c.run(time.Minute)
	if got := cacheClock.cutoff(6 * time.Hour); !got.Equal(c.r.wall.Add(-6 * time.Hour)) {
		t.Fatalf("after a correction: cutoff %s", got)
	}
}

// Live trim, an idle Go build cache's cap trim and capIdleSeconds all leave
// out the sleep: right after the Mac wakes from 7 hours, nothing a paused
// build marked before it went to sleep counts as idle for 6 hours.
func TestPassesLeaveOutTheMacsSleep(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"unitCapPct":0,"liveTrim":true,"liveTrimIdleSeconds":21600,"capIdleSeconds":21600}}`)
	now := time.Now().Round(0)
	// The guest's wall clock read 7 hours earlier before the Mac slept.
	c := useFakeClock(t, now.Add(-7*time.Hour-time.Minute))
	r.hold("slept")
	marked := r.entry("slept", 1, mib, 7*time.Hour+2*time.Minute) // marked just before the sleep
	stale := r.entry("slept", 2, mib, 20*time.Hour)               // idle long before it
	r.unit("npmslept", "npm", 80*mib, 7*time.Hour+2*time.Minute)
	c.run(time.Minute)
	c.sleep(7 * time.Hour)
	c.run(time.Second)
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Unit: "gobuild", Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !exists(marked) || exists(stale) {
		t.Fatalf("live trim after the sleep: marked kept %v, stale kept %v (%+v)", exists(marked), exists(stale), res.Actions)
	}
	// capIdle: the npm unit was last used 7 hours of wall clock ago, minutes
	// of the machine's time: over its 64 MiB cap it is not idle yet.
	r.setPolicy(`{"eviction":{"unitCapPct":0,"liveTrim":true,"liveTrimIdleSeconds":21600,"capIdleSeconds":21600,"tools":{"npm":{"capBytes":67108864}}}}`)
	res, err = r.eng.pruneCaches(context.Background(), cachePruneRequest{Reason: "test", janitor: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "npmslept", "npm"); a.Action != "skipped-recent" {
		t.Fatalf("npm after the sleep: %+v", a)
	}
	// Without the sleep's discount it would have gone.
	cacheClock = &clockSteps{}
	res, _ = r.eng.pruneCaches(context.Background(), cachePruneRequest{Reason: "test", janitor: true}, 0)
	if a := actionOf(res, "npmslept", "npm"); a.Action != "evicted" {
		t.Fatalf("npm with no sleep to leave out: %+v", a)
	}
}

// An idle Go build cache over its cap gives up entries unused for the idle
// age only once the unit itself has been idle that long: entries used only
// through readers' views look old in the store until then.
func TestIdleGoCacheCapWaitsForTheUnitsRelease(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"unitCapBytes":67108864,"tools":{"gobuild":{"capBytes":67108864}}}}`)
	var entries []string
	for i := range 4 {
		entries = append(entries, r.entry("rel", i, 32*mib, time.Duration(30+i)*time.Hour))
	}
	r.unit("rel", "gobuild", 0, time.Hour) // released an hour ago
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{Reason: "test", janitor: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "rel", "gobuild"); a.Action != "skipped-recent" || !strings.Contains(a.Why, "released within the idle age") {
		t.Fatalf("released an hour ago: %+v", a)
	}
	for _, p := range entries {
		if !exists(p) {
			t.Fatalf("%s went", p)
		}
	}
	r.unit("rel", "gobuild", 0, 25*time.Hour)
	res, err = r.eng.pruneCaches(context.Background(), cachePruneRequest{Reason: "test", janitor: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "rel", "gobuild"); a.Action != "partial-evicted" {
		t.Fatalf("released a day ago: %+v", a)
	}
}

// A janitor pass's later rounds decide from its first measurement: a unit a
// container used since is not evicted whole on that measurement.
func TestAWholeEvictionReadsTheUnitsLastUseAgain(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"capIdleSeconds":3600,"tools":{"npm":{"capBytes":67108864}}}}`)
	r.unit("again", "npm", 80*mib, 5*time.Hour)
	snap := r.eng.inspectCaches(true)
	// Used and let go after the measurement.
	if err := touchUsed("again", "npm"); err != nil {
		t.Fatal(err)
	}
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{Reason: "test", janitor: true, snap: &snap}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "again", "npm"); a.Action != "skipped-recent" || !strings.Contains(a.Why, "used since") || !exists(filepath.Join(cacheRoot, "scopes/again/npm/blob")) {
		t.Fatalf("a unit used since the measurement: %+v", a)
	}
}
