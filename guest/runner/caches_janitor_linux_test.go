package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// janitorRig is a cache root of real stores under a fake cache disk of
// diskTotal bytes whose free space is diskTotal less what the root holds,
// with a reserve of reserve bytes, so a pass's evictions show on the disk as
// they would on the machine.
type janitorRig struct {
	t         *testing.T
	eng       *dockerEngine
	diskTotal uint64
	stage     string // where a store's bytes are written before they appear
}

func newJanitorRig(t *testing.T, diskTotal, reserve uint64, policy string) *janitorRig {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("cache store layout tests require root (Linux guest)")
	}
	origRoot, origSpace, origReserve := cacheRoot, cacheDiskSpace, cacheDiskReserveOf
	cacheRoot = t.TempDir()
	t.Cleanup(func() { cacheRoot, cacheDiskSpace, cacheDiskReserveOf = origRoot, origSpace, origReserve })
	cacheDiskReserveOf = func(uint64) uint64 { return reserve }
	r := &janitorRig{t: t, diskTotal: diskTotal, stage: filepath.Join(cacheRoot, "..", "stage")}
	if err := os.MkdirAll(r.stage, 0755); err != nil {
		t.Fatal(err)
	}
	cacheDiskSpace = func() (uint64, uint64, bool) {
		used, _, _, _ := walkDirUsage(cacheRoot)
		return r.diskTotal, r.diskTotal - min(r.diskTotal, used), true
	}
	file := filepath.Join(t.TempDir(), "cache-policy.json")
	if err := os.WriteFile(file, []byte(policy), 0644); err != nil {
		t.Fatal(err)
	}
	r.eng = &dockerEngine{cachePolicy: policyLoader{path: file}}
	cacheJanitor.setHeld(nil)
	t.Cleanup(func() { cacheJanitor.setHeld(nil) })
	return r
}

// store makes scope's unit holding size bytes (none: an empty store), last
// used ago.
func (r *janitorRig) store(scope, unit string, size int, ago time.Duration) {
	r.t.Helper()
	kind, uid, ok := parseCacheUnit(unit)
	if !ok {
		r.t.Fatalf("unit %q", unit)
	}
	dir, err := ensureStore(scope, kind, uid)
	if err != nil {
		r.t.Fatalf("ensureStore %s/%s: %v", scope, unit, err)
	}
	if size > 0 {
		// Written outside the root and renamed in, so a janitor running
		// meanwhile sees the store whole or not at all.
		staged := filepath.Join(r.stage, scope+"-"+unit)
		if err := os.WriteFile(staged, make([]byte, size), 0644); err != nil {
			r.t.Fatal(err)
		}
		if err := os.Rename(staged, filepath.Join(dir, "blob")); err != nil {
			r.t.Fatal(err)
		}
	}
	if err := touchUsed(scope, unit); err != nil {
		r.t.Fatal(err)
	}
	ts := time.Now().Add(-ago)
	if err := os.Chtimes(filepath.Join(cacheRoot, ".meta", scope, unit+".used"), ts, ts); err != nil {
		r.t.Fatal(err)
	}
}

func (r *janitorRig) exists(scope, unit string) bool {
	kind, uid, _ := parseCacheUnit(unit)
	_, err := os.Stat(filepath.Join(cacheRoot, "scopes", scope, cacheStoreSub(kind, uid), "blob"))
	return err == nil
}

func (r *janitorRig) free() uint64 {
	_, free, _ := cacheDiskSpace()
	return free
}

const mib = 1 << 20

// The battle gate's diskfull finding in miniature: nine projects' stores, most
// of their units empty and all used before it, and one trusted writer that
// filled the cache disk. One janitor pass under pressure evicts the filler,
// over its unit cap (half the budget, which the scope share it is also over
// would have cut it to), and nothing of the other projects: the old pass
// (least recently used first, 50 units) spent its cap on their stores, 38 of
// them empty, and kept the filler.
func TestJanitorUnderPressureEvictsTheFillerAndNoOtherProjectsStores(t *testing.T) {
	// A 64 MiB disk with a 4 MiB reserve (target 8 MiB free) and a 54 MiB
	// budget: a 27 MiB share.
	r := newJanitorRig(t, 64*mib, 4*mib, `{"maxBytes":56623104,"maxAgeDays":30}`)
	var others []string
	for i := range 9 {
		scope := fmt.Sprintf("bt-p%d", i)
		others = append(others, scope)
		r.store(scope, "gomod", mib, 2*time.Hour)
		for _, u := range []string{"corepack", "npm", "pip.u0", "pnpm", "uv"} {
			r.store(scope, u, 0, 3*time.Hour)
		}
	}
	r.store("bt-fill", "gomod", 52*mib, time.Minute)
	if free := r.free(); free >= 4*mib {
		t.Fatalf("the disk is not below its reserve: %d free", free)
	}

	out := r.eng.runCacheJanitorPass(context.Background(), janitorTriggerPressure)
	if !out.ran || out.short {
		t.Fatalf("pass: %+v", out)
	}
	if r.exists("bt-fill", "gomod") {
		t.Fatal("the filler is still there")
	}
	for _, scope := range others {
		if !r.exists(scope, "gomod") {
			t.Fatalf("%s lost its module store", scope)
		}
	}
	if free := r.free(); free < 8*mib {
		t.Fatalf("%d bytes free after the pass, want the 8 MiB target", free)
	}
	ev := r.eng.metrics.cache.evictionSummary()
	if len(ev.Recent) != 1 || ev.Recent[0].Scope != "bt-fill" || ev.Recent[0].Unit != "gomod" || ev.Recent[0].Reason != evictReasonCap || ev.Recent[0].Bytes < 52*mib {
		t.Fatalf("evictions.recent %+v, want only bt-fill/gomod for its cap", ev.Recent)
	}
	if ev.ByReason[evictReasonCap].Units != 1 || ev.Shortfall != nil {
		t.Fatalf("by reason %+v, shortfall %+v", ev.ByReason, ev.Shortfall)
	}
	m := r.eng.metrics.snapshot()
	if m["cache_janitor_passes"].(map[string]uint64)[janitorTriggerPressure] != 1 {
		t.Fatalf("cache_janitor_passes %v", m["cache_janitor_passes"])
	}
}

// While the filler's writer still runs, its store is in use: the pass frees
// nothing of anyone else's (the others are within their share), says who
// holds the space, and the writer's exit starts the next pass, which
// evicts the filler.
func TestJanitorKeepsOtherProjectsWhileTheFillerIsHeldAndRunsAgainAtItsRelease(t *testing.T) {
	r := newJanitorRig(t, 64*mib, 4*mib, `{"maxBytes":56623104}`)
	for i := range 4 {
		r.store(fmt.Sprintf("bt-p%d", i), "gomod", 2*mib, time.Hour)
	}
	r.store("bt-fill", "gomod", 54*mib, time.Minute)
	pin, err := unitLock("bt-fill", "gomod", false)
	if err != nil {
		t.Fatal(err)
	}
	drain := func() {
		select {
		case <-cacheJanitor.kick:
		default:
		}
	}
	drain()

	out := r.eng.runCacheJanitorPass(context.Background(), janitorTriggerPressure)
	if !out.short || out.freedBytes != 0 {
		t.Fatalf("pass with the filler in use: %+v", out)
	}
	for i := range 4 {
		if !r.exists(fmt.Sprintf("bt-p%d", i), "gomod") {
			t.Fatalf("bt-p%d lost its store while the filler was held", i)
		}
	}
	short := r.eng.metrics.cache.evictionSummary().Shortfall
	if short == nil || short.Trigger != janitorTriggerPressure || short.ShortBytes == 0 || short.ReserveBytes != 4*mib || short.TargetFreeBytes != 8*mib {
		t.Fatalf("shortfall %+v", short)
	}
	var fill, protected *cacheHold
	for i := range short.Held {
		switch h := &short.Held[i]; {
		case h.Scope == "bt-fill":
			fill = h
		case h.ProtectedBytes > 0 && protected == nil:
			protected = h
		}
	}
	if fill == nil || fill.InUseBytes < 54*mib || fill.OverShareBytes == 0 || strings.Join(fill.Units, ",") != "gomod" {
		t.Fatalf("held %+v: want bt-fill's gomod in use, over its share", short.Held)
	}
	if protected == nil || protected.ProtectedBytes < 2*mib {
		t.Fatalf("held %+v: want the other projects' stores kept within their share", short.Held)
	}
	if msg := describeShortfall(short); !strings.Contains(msg, "bt-fill holds") || !strings.Contains(msg, "MiB, 54 MiB in use (gomod)") || !strings.Contains(msg, "within their share") {
		t.Fatalf("log line %q", msg)
	}

	// Letting go of another unit starts nothing; the filler's does.
	noteCacheRelease("bt-p0", "gomod")
	select {
	case why := <-cacheJanitor.kick:
		t.Fatalf("a release of a unit nobody waits for started a pass (%s)", why)
	default:
	}
	pin.Close()
	noteCacheRelease("bt-fill", "gomod")
	select {
	case why := <-cacheJanitor.kick:
		if why != janitorTriggerRelease {
			t.Fatalf("kick %q", why)
		}
	default:
		t.Fatal("the filler's release started no pass")
	}
	out = r.eng.runCacheJanitorPass(context.Background(), janitorTriggerRelease)
	if out.short || r.exists("bt-fill", "gomod") {
		t.Fatalf("pass after the release: %+v, filler there %v", out, r.exists("bt-fill", "gomod"))
	}
	if r.eng.metrics.cache.evictionSummary().Shortfall != nil {
		t.Fatal("the shortfall outlived the pass that met its target")
	}
}

// Empty units cost a pass nothing toward its cap: a budget pass evicts every
// empty unit ahead of the ones that hold bytes and still reaches its target
// within maxUnits of those.
func TestEmptyUnitsDoNotCountAgainstThePassCap(t *testing.T) {
	r := newJanitorRig(t, 1<<40, 4*mib, `{"scopeQuotaBytes":1099511627776}`)
	empty := 0
	for i := range 12 {
		for _, u := range []string{"corepack", "npm", "pip.u0", "pnpm", "uv"} {
			r.store(fmt.Sprintf("e%02d", i), u, 0, 5*time.Hour)
			empty++
		}
	}
	for _, u := range []string{"gomod", "npm", "cargo", "pip.u0"} {
		r.store("z", u, mib, time.Hour)
	}
	snap := r.eng.inspectCaches(true)
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: snap.Totals.TotalBytes - 2*mib - mib/2, MaxUnits: 3, Reason: "test", janitor: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.EvictedUnits != uint64(empty)+3 || res.CapReached || res.ShortBytes != 0 || res.Pressure {
		t.Fatalf("result %+v: want %d empty units and 3 others evicted, the target met", res, empty)
	}
	for _, a := range res.Actions {
		if a.Reason != evictReasonBudget {
			t.Fatalf("action %+v: want reason budget", a)
		}
	}

	// A cap of 1 stops after one unit that holds bytes, short of the target.
	for _, u := range []string{"gomod", "npm", "cargo"} {
		r.store("y", u, mib, 30*time.Minute)
	}
	snap = r.eng.inspectCaches(true)
	res, err = r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: snap.Totals.TotalBytes - mib - mib/2, MaxUnits: 1, Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.EvictedUnits != 1 || !res.CapReached || res.ShortBytes == 0 || res.Actions[0].Reason != evictReasonPrune {
		t.Fatalf("capped result %+v", res)
	}
}

// A pass under pressure goes on round after round, each at most
// janitorMaxUnitsPerSweep units that hold bytes, until the disk has its
// target free: it is not stopped by one round's cap.
func TestJanitorPassRunsRoundsUntilTheTargetIsMet(t *testing.T) {
	// 540 units of 64 KiB across 60 projects on a 40 MiB disk with an 8 MiB
	// reserve: 6.25 MiB free, and the 12 MiB target needs 92 units back.
	r := newJanitorRig(t, 40*mib, 8*mib, `{"scopeQuotaBytes":1099511627776}`)
	for i := range 60 {
		for j := range 9 {
			r.store(fmt.Sprintf("p%02d", i), fmt.Sprintf("pip.u%d", j), 64<<10, time.Duration(i*9+j+1)*time.Hour)
		}
	}
	if free := r.free(); free >= 8*mib {
		t.Fatalf("the disk is not below its reserve: %d free", free)
	}
	out := r.eng.runCacheJanitorPass(context.Background(), janitorTriggerPressure)
	if out.short || out.units <= janitorMaxUnitsPerSweep || out.units > 100 {
		t.Fatalf("pass %+v: want more than one round's %d units, the target met and no more", out, janitorMaxUnitsPerSweep)
	}
	if free := r.free(); free < 12*mib {
		t.Fatalf("%d free after the pass, want the 12 MiB target", free)
	}
	// Oldest first among equal sizes.
	if !r.exists("p00", "pip.u0") || r.exists("p59", "pip.u8") {
		t.Fatal("the pass did not take the least recently used units first")
	}
	for _, e := range r.eng.metrics.cache.evictionSummary().Recent {
		if e.Reason != evictReasonPressure {
			t.Fatalf("record %+v: want reason pressure", e)
		}
	}
}

// Under pressure the victims are the units that free the most for how long
// ago they were used, never one in use or marked; a project at work counts as
// used now.
func TestCacheEvictionScore(t *testing.T) {
	now := time.Now()
	u := func(bytes uint64, ago time.Duration) cacheUnitUsage {
		return cacheUnitUsage{Bytes: bytes, LastUsedUnix: now.Add(-ago).Unix()}
	}
	score := func(x cacheUnitUsage) float64 { return cacheEvictionScore(x, now, false) }
	if !(score(u(28<<30, time.Minute)) > score(u(400<<20, time.Hour))) {
		t.Error("a 28 GiB store written a minute ago should go before 400 MiB unused for an hour")
	}
	if !(score(u(400<<20, 24*time.Hour)) > score(u(2<<30, time.Hour))) {
		t.Error("400 MiB unused for a day should go before 2 GiB used an hour ago")
	}
	if cacheEvictionScore(u(1<<30, 30*24*time.Hour), now, true) >= score(u(1<<30, time.Hour)) {
		t.Error("a store of a project at work should count as used now")
	}
	if score(u(0, 365*24*time.Hour)) != 0 {
		t.Error("an empty store frees nothing")
	}
}

// Every reason is recorded with the unit, its bytes and files, and counted:
// age and budget on the timer, prune for a requester, and the HTTP routes
// answer them (evictions.recent, cache_evictions_by_reason, started_unix,
// units[].lastWrittenUnix). The 4 MiB ceiling's low water (90 %) takes one
// unit for the budget; no unit cap, so none goes for its cap.
func TestEvictionReasonsAreRecordedAndServed(t *testing.T) {
	r := newJanitorRig(t, 1<<40, 4*mib, `{"maxBytes":4194304,"maxAgeDays":30,"scopeQuotaBytes":1099511627776,"eviction":{"unitCapPct":0}}`)
	r.eng.metrics.started.Store(1796000000)
	r.store("old", "npm", mib, 40*24*time.Hour)
	r.store("a", "gomod", 2*mib, 2*time.Hour)
	r.store("b", "gomod", 2*mib, time.Hour)
	r.store("c", "cargo", mib, time.Minute)

	out := r.eng.runCacheJanitorPass(context.Background(), janitorTriggerTimer)
	if !out.ran || out.short {
		t.Fatalf("timer pass %+v", out)
	}
	if r.exists("old", "npm") || r.exists("a", "gomod") || !r.exists("c", "cargo") {
		t.Fatal("the timer pass took the wrong stores")
	}
	ev := r.eng.metrics.cache.evictionSummary()
	got := map[string]string{}
	for _, e := range ev.Recent {
		got[e.Scope+"/"+e.Unit] = e.Reason
		if e.Unix == 0 || e.Bytes == 0 || e.Files == 0 {
			t.Fatalf("record %+v lacks its time, bytes or files", e)
		}
	}
	if got["old/npm"] != evictReasonAge || got["a/gomod"] != evictReasonBudget {
		t.Fatalf("recent %+v", ev.Recent)
	}
	// A requester's prune.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/micropod/caches/prune", strings.NewReader(`{"scope":"c","dryRun":false}`))
	req.ContentLength = int64(len(`{"scope":"c","dryRun":false}`))
	if handled, err := cacheRoutes(r.eng, rr, req, "POST", "micropod/caches/prune"); !handled || err != nil || rr.Code != 200 {
		t.Fatalf("prune: %v %v %d %s", handled, err, rr.Code, rr.Body)
	}

	rr = httptest.NewRecorder()
	r.store("w", "pnpm", 4096, time.Minute)
	if handled, err := cacheRoutes(r.eng, rr, httptest.NewRequest(http.MethodGet, "/micropod/caches", nil), "GET", "micropod/caches"); !handled || err != nil {
		t.Fatal(err)
	}
	var caches struct {
		Units []struct {
			Scope, Unit     string
			LastWrittenUnix int64 `json:"lastWrittenUnix"`
		}
		Evictions struct {
			Recent []struct {
				Unix                int64
				Scope, Unit, Reason string
				Bytes, Files        uint64
			}
			ByReason map[string]struct{ Units, Files, Bytes uint64 } `json:"byReason"`
		}
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &caches); err != nil {
		t.Fatal(err)
	}
	reasons := map[string]bool{}
	for _, e := range caches.Evictions.Recent {
		reasons[e.Reason] = true
	}
	if !reasons[evictReasonAge] || !reasons[evictReasonBudget] || !reasons[evictReasonPrune] {
		t.Fatalf("evictions.recent %+v", caches.Evictions.Recent)
	}
	if caches.Evictions.ByReason[evictReasonPrune].Units != 1 || caches.Evictions.ByReason[evictReasonAge].Bytes < mib {
		t.Fatalf("evictions.byReason %+v", caches.Evictions.ByReason)
	}
	written := false
	for _, u := range caches.Units {
		if u.Scope == "w" && u.Unit == "pnpm" {
			written = u.LastWrittenUnix >= time.Now().Add(-time.Minute).Unix()
		}
	}
	if !written {
		t.Fatalf("units %+v: want w/pnpm's lastWrittenUnix now", caches.Units)
	}
	m := r.eng.metrics.snapshot()
	if m["started_unix"] != int64(1796000000) {
		t.Fatalf("started_unix %v", m["started_unix"])
	}
	by := m["cache_evictions_by_reason"].(map[string]evictionCount)
	if by[evictReasonAge].Units != 1 || by[evictReasonBudget].Units != 1 || by[evictReasonPrune].Units != 1 {
		t.Fatalf("cache_evictions_by_reason %+v", by)
	}
}

// The janitor runs a pass within its poll of the cache disk falling below its
// reserve, and an ENOSPC of the engine's own write starts one; passes are
// spaced by janitorPressureMinGap.
func TestJanitorStartsAPassWhenTheDiskFallsBelowItsReserve(t *testing.T) {
	r := newJanitorRig(t, 64*mib, 4*mib, `{}`)
	oldPoll, oldGap, oldIdle := janitorPressurePoll, janitorPressureMinGap, janitorFruitlessGap
	janitorPressurePoll, janitorPressureMinGap, janitorFruitlessGap = 20*time.Millisecond, 300*time.Millisecond, time.Hour
	t.Cleanup(func() { janitorPressurePoll, janitorPressureMinGap, janitorFruitlessGap = oldPoll, oldGap, oldIdle })
	select {
	case <-cacheJanitor.kick:
	default:
	}
	r.store("a", "gomod", 8*mib, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.eng.runCacheJanitor(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	passes := func(trigger string) uint64 {
		r.eng.metrics.cache.mu.Lock()
		defer r.eng.metrics.cache.mu.Unlock()
		return r.eng.metrics.cache.passes[trigger]
	}
	time.Sleep(200 * time.Millisecond)
	if passes(janitorTriggerPressure) != 0 {
		t.Fatal("a pass ran with the disk above its reserve and no budget")
	}
	r.store("b", "gomod", 54*mib, time.Minute) // 2 MiB free: below the reserve
	deadline := time.Now().Add(5 * time.Second)
	for passes(janitorTriggerPressure) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if passes(janitorTriggerPressure) != 1 || r.free() < 8*mib {
		t.Fatalf("pressure passes %d, %d free", passes(janitorTriggerPressure), r.free())
	}
	// An ENOSPC with the disk fine starts nothing; with it full, one pass,
	// after the gap.
	noteCacheWriteError(fmt.Errorf("write: %w", syscall.ENOSPC))
	time.Sleep(100 * time.Millisecond)
	if passes(janitorTriggerENOSPC) != 0 {
		t.Fatal("an ENOSPC with space free started a pass")
	}
	noteCacheWriteError(syscall.EIO)
	r.store("c", "gomod", 58*mib, time.Minute)
	noteCacheWriteError(&os.PathError{Op: "mkdir", Path: "x", Err: syscall.ENOSPC})
	deadline = time.Now().Add(5 * time.Second)
	for passes(janitorTriggerENOSPC)+passes(janitorTriggerPressure) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := passes(janitorTriggerENOSPC) + passes(janitorTriggerPressure); n != 2 {
		t.Fatalf("%d passes after the ENOSPC", n)
	}
}

func TestScopeShareReserveAndTargetDefaults(t *testing.T) {
	pol, err := parseCachePolicy([]byte(`{"maxBytes":29205777612,"scopeQuotaBytes":4294967296}`))
	if err != nil || pol.ScopeQuotaBytes != 4<<30 {
		t.Fatalf("scopeQuotaBytes: %+v %v", pol.ScopeQuotaBytes, err)
	}
	if got := cacheScopeShare(pol, 32<<30); got != 4<<30 {
		t.Fatalf("an explicit share: %d", got)
	}
	pol.ScopeQuotaBytes = 0
	if got := cacheScopeShare(pol, 32<<30); got != pol.MaxBytes/100*50 {
		t.Fatalf("the default share: %d, want half of maxBytes", got)
	}
	// No budget: half the disk less its reserve.
	if got := cacheScopeShare(cachePolicy{}, 32<<30); got != (30<<30)/100*50 {
		t.Fatalf("the share of a machine with no budget: %d", got)
	}
	// The battle gate's 32 GiB cache disk and the rig's 94 GiB one.
	rig := uint64(94 << 30)
	rigReserve := uint64(float64(rig) * 0.05)
	for _, c := range []struct{ total, reserve, target uint64 }{
		{32 << 30, 2 << 30, 4 << 30},
		{rig, rigReserve, 2 * rigReserve},
		{4 << 30, 2 << 30, 2<<30 + (4<<30)/10},
	} {
		if r := cacheDiskReserve(cachePolicy{}, c.total); r != c.reserve {
			t.Errorf("reserve of %d GiB: %d, want %d", c.total>>30, r, c.reserve)
		}
		if tf := cacheDiskTargetFree(cachePolicy{}, c.total); tf != c.target {
			t.Errorf("target of %d GiB: %d, want %d", c.total>>30, tf, c.target)
		}
	}
	if r := cacheDiskReserve(cachePolicy{MinFreeBytes: 8 << 30}, 32<<30); r != 8<<30 {
		t.Errorf("minFreeBytes above the reserve: %d", r)
	}
	// A seed never takes the cache disk below its reserve.
	origRoot := cacheRoot
	cacheRoot = t.TempDir()
	defer func() { cacheRoot = origRoot }()
	if err := sealedFreeSpaceFor(cachePolicy{MinFreeBytes: 1 << 62}, 0); err == nil || !strings.Contains(err.Error(), "reserve") {
		t.Fatalf("sealedFreeSpaceFor under the reserve: %v", err)
	}
}

func TestPruneEmptyCacheScopesReapsIdleZeroByteUnitsAndScopes(t *testing.T) {
	origRoot := cacheRoot
	cacheRoot = t.TempDir()
	defer func() { cacheRoot = origRoot }()

	now := time.Now()
	oldTime := now.Add(-48 * time.Hour)
	freshTime := now.Add(-2 * time.Hour)

	mkDir := func(rel string, mod time.Time) string {
		t.Helper()
		p := filepath.Join(cacheRoot, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		return p
	}
	touchMeta := func(scope, unit string, mod time.Time) {
		t.Helper()
		p := filepath.Join(cacheRoot, ".meta", scope, unit+".used")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Old scope with empty nested pip/u0 + gobuild (with empty skeleton
	// subdirs like 00/ and http/) -> both units & scope reaped.
	oldScope := mkDir("scopes/stale-probe", oldTime)
	mkDir("scopes/stale-probe/gobuild/00", oldTime)
	mkDir("scopes/stale-probe/pip/u0/http", oldTime)
	touchMeta("stale-probe", "gobuild", oldTime)
	touchMeta("stale-probe", "pip.u0", oldTime)
	_ = os.Chtimes(oldScope, oldTime, oldTime)

	// 2. Fresh empty scope -> preserved.
	freshScope := mkDir("scopes/fresh-probe", freshTime)
	mkDir("scopes/fresh-probe/uv", freshTime)
	touchMeta("fresh-probe", "uv", freshTime)

	// 3. Old scope with one real file -> non-empty unit & scope preserved; sibling empty unit reaped.
	liveScope := mkDir("scopes/live-repo", oldTime)
	liveGo := mkDir("scopes/live-repo/gobuild", oldTime)
	if err := os.WriteFile(filepath.Join(liveGo, "obj.a"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	emptySib := mkDir("scopes/live-repo/uv", oldTime)
	touchMeta("live-repo", "uv", oldTime)

	// 4. Protected "default" scope: empty unit reaped, scope dir itself preserved.
	defScope := mkDir("scopes/default", oldTime)
	defUnit := mkDir("scopes/default/uv", oldTime)
	touchMeta("default", "uv", oldTime)
	_ = os.Chtimes(defScope, oldTime, oldTime)

	// 5. Legacy hollow scope: empty pip/ and yarn/ partition parent dirs left
	// behind by earlier unit prunes (mtime recently bumped 10m ago when its last
	// unit was removed) -> both hollow parents and scope reaped past hollowScopeRetention.
	recentHollowTime := now.Add(-10 * time.Minute)
	hollowScope := mkDir("scopes/hollow-phasea", recentHollowTime)
	mkDir("scopes/hollow-phasea/pip", recentHollowTime)
	mkDir("scopes/hollow-phasea/yarn", recentHollowTime)
	_ = os.Chtimes(hollowScope, recentHollowTime, recentHollowTime)

	_, units := discoverCacheUnits()
	for i := range units {
		units[i].Bytes, units[i].LogicalBytes, units[i].Files, units[i].LastWrittenUnix =
			walkDirUsage(filepath.Join(cacheRoot, units[i].Path))
	}

	removed := pruneEmptyCacheScopes(units, now, emptyScopeRetention)
	if removed < 6 {
		t.Fatalf("removed = %d, want at least 6 (4 empty units + 2 empty scopes)", removed)
	}
	if _, err := os.Stat(oldScope); !os.IsNotExist(err) {
		t.Fatalf("stale-probe scope should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(hollowScope); !os.IsNotExist(err) {
		t.Fatalf("hollow-phasea scope should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(freshScope); err != nil {
		t.Fatalf("fresh-probe scope should be preserved: %v", err)
	}
	if _, err := os.Stat(liveScope); err != nil {
		t.Fatalf("live-repo scope should be preserved: %v", err)
	}
	if _, err := os.Stat(emptySib); !os.IsNotExist(err) {
		t.Fatalf("live-repo/uv empty unit should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(defUnit); !os.IsNotExist(err) {
		t.Fatalf("default/uv empty unit should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(defScope); err != nil {
		t.Fatalf("default scope dir itself must never be removed: %v", err)
	}

	// Verify sweepIdleEmptyCacheUnits reaps stale empty skeleton trees on a quiet
	// disk without touching populated units.
	quietEmpty := mkDir("scopes/quiet-empty/npm/_cacache", oldTime)
	touchMeta("quiet-empty", "npm", oldTime)
	if n := sweepIdleEmptyCacheUnits(now, emptyScopeRetention); n < 1 {
		t.Fatalf("sweepIdleEmptyCacheUnits removed = %d, want >= 1", n)
	}
	if _, err := os.Stat(quietEmpty); !os.IsNotExist(err) {
		t.Fatalf("quiet-empty/npm skeleton should be removed, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(liveGo, "obj.a")); err != nil {
		t.Fatalf("populated live-repo/gobuild file must stay intact: %v", err)
	}
}
