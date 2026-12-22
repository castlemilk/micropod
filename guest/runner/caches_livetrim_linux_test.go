package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// liveRig is a fenced cache root (useFence) under a fake cache disk of total
// bytes whose free space is total less what the root holds, with the given
// reserve and policy, so a pass's evictions and live trims show on the disk.
type liveRig struct {
	t     *testing.T
	eng   *dockerEngine
	total uint64
	file  string
	// drops counts the dentry-cache drops of live trims (none reach the
	// kernel unless a test puts the real one back).
	drops int
}

func newLiveRig(t *testing.T, total, reserve uint64, policy string) *liveRig {
	t.Helper()
	useFence(t, "boot-a")
	origSpace, origReserve := cacheDiskSpace, cacheDiskReserveOf
	t.Cleanup(func() { cacheDiskSpace, cacheDiskReserveOf = origSpace, origReserve })
	cacheDiskReserveOf = func(uint64) uint64 { return reserve }
	r := &liveRig{t: t, total: total, file: filepath.Join(t.TempDir(), "cache-policy.json")}
	cacheDiskSpace = func() (uint64, uint64, bool) {
		used, _, _, _ := walkDirUsage(cacheRoot)
		return r.total, r.total - min(r.total, used), true
	}
	r.setPolicy(policy)
	r.eng = &dockerEngine{cachePolicy: policyLoader{path: r.file}}
	origDrop, origTrim := dropDentryCaches, fitrimDisk
	dropDentryCaches = func() error { r.drops++; return nil }
	fitrimDisk = func(string, uint64, uint64, uint64) (uint64, error) { return 0, nil }
	t.Cleanup(func() { dropDentryCaches, fitrimDisk = origDrop, origTrim })
	cacheJanitor.setHeld(nil)
	t.Cleanup(func() { cacheJanitor.setHeld(nil) })
	return r
}

func (r *liveRig) setPolicy(policy string) {
	r.t.Helper()
	if err := os.WriteFile(r.file, []byte(policy), 0644); err != nil {
		r.t.Fatal(err)
	}
	if r.eng != nil {
		r.eng.cachePolicy = policyLoader{path: r.file}
	}
}

// entry writes one Go build-cache entry of size bytes into scope's gobuild
// store, last used ago, and returns its path.
func (r *liveRig) entry(scope string, n, size int, ago time.Duration) string {
	r.t.Helper()
	dir, err := ensureStore(scope, "gobuild", nil)
	if err != nil {
		r.t.Fatal(err)
	}
	name := fmt.Sprintf("%064x", n)
	p := filepath.Join(dir, name[:2], name+"-d")
	writeAged(r.t, p, size, ago)
	return p
}

// unit makes an idle unit of scope holding size bytes, last used ago.
func (r *liveRig) unit(scope, unit string, size int, ago time.Duration) {
	r.t.Helper()
	kind, uid, _ := parseCacheUnit(unit)
	dir, err := ensureStore(scope, kind, uid)
	if err != nil {
		r.t.Fatal(err)
	}
	if size > 0 {
		writeAged(r.t, filepath.Join(dir, "blob"), size, 0)
	}
	if err := touchUsed(scope, unit); err != nil {
		r.t.Fatal(err)
	}
	ts := time.Now().Add(-ago)
	if err := os.Chtimes(filepath.Join(cacheRoot, ".meta", scope, unit+".used"), ts, ts); err != nil {
		r.t.Fatal(err)
	}
}

// hold makes a trusted writer of scope's Go caches, as a container's start
// does (bound to the store, recorded for live trim), and lets go of it at the
// end of the test.
func (r *liveRig) hold(scope string) cacheAttachment {
	r.t.Helper()
	plan := goPlan(r.t, scope)
	a := openCacheMounts(&plan, "")
	if _, gone := a.skipped["gobuild"]; gone {
		r.t.Fatalf("gobuild skipped: %v", a.skipped)
	}
	r.t.Cleanup(func() {
		a.release()
		closeMounts(a.files)
	})
	return a
}

func (r *liveRig) free() uint64 {
	_, free, _ := cacheDiskSpace()
	return free
}

func actionOf(res cachePruneResult, scope, unit string) cachePruneAction {
	for _, a := range res.Actions {
		if a.Scope == scope && a.Unit == unit {
			return a
		}
	}
	return cachePruneAction{}
}

// Every kind of the cache table has a live-trim rule, and only Go's build
// cache may be trimmed while in use.
func TestEveryCacheKindHasALiveTrimRule(t *testing.T) {
	for _, tool := range cacheTable {
		rule, ok := cacheLiveTrimRules[tool.Kind]
		if !ok || rule.why == "" {
			t.Errorf("%s has no live-trim rule", tool.Kind)
		}
		if rule.ok != (tool.Kind == "gobuild") {
			t.Errorf("%s live-trimmable = %v", tool.Kind, rule.ok)
		}
	}
	for kind := range cacheLiveTrimRules {
		if cacheToolByKind(kind) == nil {
			t.Errorf("a rule for %s, which is no cache kind", kind)
		}
	}
}

// The eviction policy keeps what is in range and drops (and logs) the rest:
// a hand-edited file never turns caches off or fails the policy closed.
func TestEvictionPolicyParsesAndDropsWhatIsOutOfRange(t *testing.T) {
	if ok, why := defaultCachePolicy().eviction().liveTrimFor("gobuild"); ok || !strings.Contains(why, "experimental") || strings.Contains(why, "--live-trim on") {
		t.Fatalf("live trim by default: %v (%q), want off, said to be experimental, and not recommended", ok, why)
	}
	if got := defaultCachePolicy().eviction().liveTrimState(); got != "off" {
		t.Fatalf("live trim state by default: %q", got)
	}
	pol, err := parseCachePolicy([]byte(`{"maxBytes":30064771072,"eviction":{
		"liveTrim":true,"capIdleSeconds":60,"unitCapPct":3,"lowWaterPct":95,"liveTrimIdleSeconds":60,"intervalSeconds":600,"passBudgetSeconds":30,
		"targetFreeBytes":12884901888,"protectedScopes":["keep","ci-*","Bad!"],
		"scopes":{"pri":{"priority":-5,"capBytes":1},"Nope":{"priority":1}},
		"tools":{"gomod":{"liveTrim":true},"gobuild":{"capBytes":134217728,"liveTrim":false},"nosuch":{}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	e := pol.eviction()
	if e.UnitCapPct != nil || e.LiveTrimIdleSeconds != nil || e.CapIdleSeconds != nil {
		t.Fatalf("out-of-range values kept: %+v", e)
	}
	if e.capIdle() != defaultCapIdle || defaultLiveTrimIdle != 24*time.Hour || minLiveTrimIdle != 6*time.Hour {
		t.Fatalf("capIdle %s, idle default %s, minimum %s", e.capIdle(), defaultLiveTrimIdle, minLiveTrimIdle)
	}
	if e.lowWater(100) != 95 || e.interval() != 10*time.Minute || e.passBudget() != 30*time.Second || e.liveTrimIdle() != defaultLiveTrimIdle {
		t.Fatalf("lowWater %d interval %s budget %s idle %s", e.lowWater(100), e.interval(), e.passBudget(), e.liveTrimIdle())
	}
	if p, _ := e.protected("keep"); !p {
		t.Error("keep is not protected")
	}
	if p, why := e.protected("ci-main"); !p || !strings.Contains(why, "ci-*") {
		t.Errorf("ci-main protected %v by %q", p, why)
	}
	if p, _ := e.protected("other"); p {
		t.Error("other is protected")
	}
	if len(e.ProtectedScopes) != 2 {
		t.Errorf("protectedScopes %v", e.ProtectedScopes)
	}
	if e.priority("pri") != -5 || e.scopeCap("pri") != 0 || e.priority("x") != 0 {
		t.Errorf("pri: priority %d cap %d", e.priority("pri"), e.scopeCap("pri"))
	}
	if _, ok := e.Scopes["Nope"]; ok {
		t.Error("an invalid scope name was kept")
	}
	if _, ok := e.Tools["nosuch"]; ok {
		t.Error("an unknown kind was kept")
	}
	if ok, _ := e.liveTrimFor("gomod"); ok {
		t.Error("gomod became live-trimmable")
	}
	if ok, why := e.liveTrimFor("gobuild"); ok || !strings.Contains(why, "tools.gobuild.liveTrim") {
		t.Errorf("gobuild live trim %v (%q) with the tool's liveTrim off", ok, why)
	}
	if c, from := cacheUnitCap(pol, 0, "gobuild"); c != 128<<20 || from != "eviction.tools.gobuild.capBytes" {
		t.Errorf("gobuild cap %d from %s", c, from)
	}
	if t2 := cacheTargetFree(pol, 100<<30); t2 != 12<<30 {
		t.Errorf("target free %d", t2)
	}
	// The default policy has none of it, so its JSON and digest stay as they were.
	b, _ := json.Marshal(defaultCachePolicy())
	if strings.Contains(string(b), "eviction") {
		t.Fatalf("default policy JSON names eviction: %s", b)
	}
}

// The unit cap: half the budget by default (maxBytes, else the disk less its
// reserve), unitCapBytes or unitCapPct when set, none at unitCapPct 0.
func TestUnitCapDefaultsAndOverrides(t *testing.T) {
	origReserve := cacheDiskReserveOf
	defer func() { cacheDiskReserveOf = origReserve }()
	cacheDiskReserveOf = func(total uint64) uint64 { return total / 20 }
	for _, c := range []struct {
		policy string
		disk   uint64
		want   uint64
	}{
		{`{"maxBytes":30064771072}`, 100 << 30, (28 << 30) / 100 * 50},
		{`{}`, 100 << 30, (95 << 30) / 100 * 50},
		{`{"maxBytes":30064771072,"eviction":{"unitCapPct":25}}`, 100 << 30, (28 << 30) / 100 * 25},
		{`{"maxBytes":30064771072,"eviction":{"unitCapBytes":4294967296}}`, 100 << 30, 4 << 30},
		{`{"maxBytes":30064771072,"eviction":{"unitCapPct":0}}`, 100 << 30, 0},
	} {
		pol, err := parseCachePolicy([]byte(c.policy))
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := cacheUnitCap(pol, c.disk, "npm"); got != c.want {
			t.Errorf("%s: cap %d, want %d", c.policy, got, c.want)
		}
	}
}

func TestParseProcLocks(t *testing.T) {
	text := `1: FLOCK  ADVISORY  READ  1234 fe:10:5678 0 EOF
1: -> FLOCK  ADVISORY  WRITE 999 fe:10:5678 0 EOF
2: POSIX  ADVISORY  WRITE 55 fe:10:5678 0 EOF
3: FLOCK  ADVISORY  WRITE 77 fe:10:9999 0 EOF
4: FLOCK  ADVISORY  WRITE 4321 fe:10:5678 0 EOF
5: OFDLCK ADVISORY  READ  -1 fe:10:5678 0 EOF
`
	got, err := parseProcLocks(strings.NewReader(text), 0xfe, 0x10, 5678)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (flockHolder{pid: 1234}) || got[1] != (flockHolder{pid: 4321, write: true}) {
		t.Fatalf("holders %+v", got)
	}
	// The real table: a unit lock this process holds LOCK_SH is there.
	needRoot(t)
	useCacheRoot(t)
	if err := ensureScopeMetaForTest("p"); err != nil {
		t.Fatal(err)
	}
	lock, err := unitLock("p", "gobuild", false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	holders, err := flockHoldersOf(unitLockPath("p", "gobuild"))
	if err != nil || len(holders) != 1 || holders[0].pid != os.Getpid() || holders[0].write {
		t.Fatalf("holders of a lock this process holds: %+v %v", holders, err)
	}
}

func ensureScopeMetaForTest(scope string) error {
	return os.MkdirAll(filepath.Join(cacheRoot, ".meta", scope), 0700)
}

// An in-use Go build cache gives up only entries nobody used within the idle
// age, while its writer keeps it: an entry touched within it is never
// removed, an older one is, and the unit stays in use throughout.
func TestLiveTrimTakesOnlyEntriesOlderThanTheIdleAge(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"unitCapPct":0,"liveTrim":true}}`)
	r.hold("ci")
	old := []string{r.entry("ci", 1, 64<<10, 50*time.Hour), r.entry("ci", 2, 64<<10, 25*time.Hour)}
	recent := []string{r.entry("ci", 3, 64<<10, time.Hour), r.entry("ci", 4, 64<<10, 23*time.Hour+50*time.Minute), r.entry("ci", 5, 64<<10, 0)}
	// Not a Go cache entry: never removed by a live trim.
	other := filepath.Join(cacheRoot, "scopes/ci/gobuild/00/README")
	writeAged(t, other, 16, 40*time.Hour)

	dry, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, DryRun: true, Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(dry, "ci", "gobuild"); a.Action != "would-live-trim" || a.Files != 2 {
		t.Fatalf("dry run %+v: want would-live-trim of the two old entries", dry.Actions)
	}
	if a := actionOf(dry, "ci", "gomod"); a.Action != "skipped-in-use" || a.Pin != pinInUse || !strings.Contains(a.Why, "module cache") {
		t.Fatalf("gomod in the dry run: %+v", a)
	}
	for _, p := range append(old, recent...) {
		if !exists(p) {
			t.Fatalf("the dry run removed %s", p)
		}
	}

	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "ci", "gobuild"); a.Action != "live-trimmed" || a.Files != 2 || res.LiveTrimmedFiles != 2 || res.LiveTrimmedBytes < 128<<10 {
		t.Fatalf("result %+v", res)
	}
	for _, p := range old {
		if exists(p) {
			t.Fatalf("%s, unused for longer than the idle age, is still there", p)
		}
	}
	for _, p := range append(recent, other) {
		if !exists(p) {
			t.Fatalf("%s was removed from a store in use", p)
		}
	}
	if u := unitUsage(t, r.eng.inspectCaches(true), "ci", "gobuild"); !u.InUse || !u.LiveTrim || u.ColdBytes != 0 {
		t.Fatalf("after the trim: %+v", u)
	}
	// Recorded as a live trim, and counted.
	ev := r.eng.metrics.cache.evictionSummary()
	if n := len(ev.Recent); n == 0 || !ev.Recent[n-1].Live || ev.Recent[n-1].Unit != "gobuild" {
		t.Fatalf("evictions.recent %+v", ev.Recent)
	}
	if m := r.eng.metrics.cache.snapshot(); m["cache_live_trims"] != uint64(1) || m["cache_live_trimmed_files"] != uint64(2) {
		t.Fatalf("live-trim counters %v %v", m["cache_live_trims"], m["cache_live_trimmed_files"])
	}

	// Nothing older than the idle age is left: the next pass skips it, and
	// says so.
	res, err = r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "ci", "gobuild"); a.Action != "skipped-in-use" || a.Pin != pinInUseRecent || !strings.Contains(a.Why, "24h") {
		t.Fatalf("second pass %+v", a)
	}
	// A longer idle age keeps more; live off (or not asked for) keeps all.
	r.entry("ci", 6, 64<<10, 30*time.Hour)
	r.setPolicy(`{"eviction":{"unitCapPct":0,"liveTrim":true,"liveTrimIdleSeconds":172800}}`)
	res, _ = r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Reason: "test"}, 0)
	if a := actionOf(res, "ci", "gobuild"); a.Action != "skipped-in-use" {
		t.Fatalf("a 30h-old entry went under a 48h idle age: %+v", a)
	}
	r.setPolicy(`{"eviction":{"unitCapPct":0,"liveTrim":true}}`)
	no := false
	res, _ = r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Live: &no, Reason: "test"}, 0)
	if a := actionOf(res, "ci", "gobuild"); a.Action != "skipped-in-use" || !strings.Contains(a.Why, "live: false") {
		t.Fatalf("live false: %+v", a)
	}
	r.setPolicy(`{"eviction":{"unitCapPct":0,"liveTrim":false}}`)
	res, _ = r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Reason: "test"}, 0)
	if a := actionOf(res, "ci", "gobuild"); a.Action != "skipped-in-use" || !strings.Contains(a.Why, "eviction.liveTrim") ||
		!strings.Contains(a.Why, "until they release it") || strings.Contains(a.Why, "--live-trim on") {
		t.Fatalf("policy liveTrim off: %+v", a)
	}
	// A request can only make a pass more conservative: live true over a
	// policy that has it off changes nothing.
	yes := true
	res, _ = r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Live: &yes, Reason: "test"}, 0)
	if a := actionOf(res, "ci", "gobuild"); a.Action != "skipped-in-use" || !exists(filepath.Join(cacheRoot, "scopes/ci/gobuild/00", fmt.Sprintf("%064x-d", 6))) {
		t.Fatalf("live true turned live trim on over the policy: %+v", a)
	}
}

// A view of the store refreshes what it uses in its own upper, so an old
// entry a view has copied up stays; a holder the engine cannot see refresh
// anything (bound read-only, untracked, in another process) keeps the whole
// store out of live trim.
func TestLiveTrimHonoursViewsAndHoldersItCannotSee(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"unitCapPct":0,"liveTrim":true}}`)
	usedInView := r.entry("v", 1, 4096, 30*time.Hour)
	cold := r.entry("v", 2, 4096, 30*time.Hour)
	whitedOut := r.entry("v", 3, 4096, 30*time.Hour)
	if err := touchUsed("v", "gobuild"); err != nil {
		t.Fatal(err)
	}
	lock, err := unitLock("v", "gobuild", false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	trim := func() cachePruneAction {
		t.Helper()
		res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, DryRun: true, Reason: "test"}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return actionOf(res, "v", "gobuild")
	}

	// Untracked: a lock the engine recorded nothing about.
	if a := trim(); a.Action != "skipped-in-use" || !strings.Contains(a.Why, "not ones the engine tracks") {
		t.Fatalf("untracked holder: %+v", a)
	}
	// Bound read-only.
	noteTrimHolder("v", "gobuild", lock, trimHolder{mode: trimHolderReadOnly})
	if a := trim(); a.Action != "skipped-in-use" || !strings.Contains(a.Why, "read-only") {
		t.Fatalf("read-only holder: %+v", a)
	}
	// A view whose upper copied one entry up and whited another out.
	upper := t.TempDir()
	name := filepath.Base(usedInView)
	writeAged(t, filepath.Join(upper, name[:2], name), 0, 0)
	white := filepath.Base(whitedOut)
	if err := os.MkdirAll(filepath.Join(upper, white[:2]), 0755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mknod(filepath.Join(upper, white[:2], white), unix.S_IFCHR, 0); err != nil {
		t.Fatal(err)
	}
	noteTrimHolder("v", "gobuild", lock, trimHolder{mode: trimHolderView, upper: upper})
	// A unit held through a view stays whole, and says why.
	if a := trim(); a.Action != "skipped-in-use" || !strings.Contains(a.Why, "copy-on-write view(s) of the store are mounted") || !strings.Contains(a.Why, "recycled") {
		t.Fatalf("view holder with views refused: %+v", a)
	}
	if g := liveTrimGateFor(r.eng.cachePolicy.get(), "v", "gobuild"); g.OK || g.Views != 1 {
		t.Fatalf("gate under a view: %+v", g)
	}
	// The groundwork behind the switch: a view's copied-up and whited-out
	// entries are honoured.
	useLiveTrimUnderViews(t)
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "v", "gobuild"); a.Action != "live-trimmed" || a.Files != 2 {
		t.Fatalf("view holder: %+v", res.Actions)
	}
	if !exists(usedInView) || exists(cold) || exists(whitedOut) {
		t.Fatal("the trim took the entry a view uses, or left one no view uses")
	}
	// Released: forgotten with its lock.
	forgetTrimHolder("v", "gobuild", lock)
	if got := recordedTrimHolders("v", "gobuild"); len(got) != 0 {
		t.Fatalf("holders after forget: %+v", got)
	}
	// Another process.
	noteTrimHolder("v", "gobuild", lock, trimHolder{mode: trimHolderDirect})
	defer forgetTrimHolder("v", "gobuild", lock)
	orig := liveTrimHolders
	defer func() { liveTrimHolders = orig }()
	liveTrimHolders = func(string, string) ([]flockHolder, error) {
		return []flockHolder{{pid: os.Getpid()}, {pid: os.Getpid() + 100000}}, nil
	}
	if g := liveTrimGateFor(r.eng.cachePolicy.get(), "v", "gobuild"); g.OK || g.Foreign != 1 || !strings.Contains(g.Why, "another process") {
		t.Fatalf("foreign holder gate %+v", g)
	}
	liveTrimHolders = func(string, string) ([]flockHolder, error) { return []flockHolder{{pid: 1, write: true}}, nil }
	if g := liveTrimGateFor(r.eng.cachePolicy.get(), "v", "gobuild"); g.OK {
		t.Fatalf("gate open while held exclusively: %+v", g)
	}
}

// A pass runs to its target, not to a count of files: more than the old
// 10,000-file cap goes in one pass, in batches.
func TestATrimRunsToItsTargetAcrossManyBatches(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"unitCapPct":0}}`)
	const n = 10500
	for i := range n {
		r.entry("big", i, 1, 2*time.Hour)
	}
	if err := touchUsed("big", "gobuild"); err != nil {
		t.Fatal(err)
	}
	partial := true
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, PartialGoBuild: &partial, Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.FreedFiles != n || res.ShortBytes != 0 && res.AfterBytes > 1 {
		t.Fatalf("freed %d files (want %d), after %d, short %d, stopped by %q", res.FreedFiles, n, res.AfterBytes, res.ShortBytes, res.StoppedBy)
	}
	// A pass ends at its time budget and says so.
	for i := range 64 {
		r.entry("big", n+i, 1, 2*time.Hour)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	res, err = r.eng.pruneCaches(ctx, cachePruneRequest{MaxBytes: 1, PartialGoBuild: &partial, Reason: "test"}, 0)
	if err == nil && res.StoppedBy != "time-budget" {
		t.Fatalf("a pass past its deadline: %+v", res)
	}
}

// Units over their cap give back their excess first, the furthest over first:
// an idle Go build cache is trimmed to its cap, another kind evicted whole; a
// scope with a cap of its own is held to it; a protected scope is never
// touched; a scope of lower priority goes first when the pass must free space.
func TestCapsPriorityAndProtectedScopes(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"maxBytes":20971520,"eviction":{
		"protectedScopes":["keep"],
		"scopes":{"low":{"priority":-10},"capped":{"capBytes":67108864}}}}`)
	// Unit cap: half of 20 MiB. Released over a day ago (an idle Go build
	// cache's entries count as unused for the idle age only once the unit
	// has been).
	for i := range 16 {
		r.entry("gb", i, mib, time.Duration(25+i)*time.Hour)
	}
	r.unit("gb", "gobuild", 0, 25*time.Hour)
	r.unit("mods", "gomod", 12*mib, time.Minute)
	r.unit("keep", "npm", 11*mib, 100*time.Hour)
	r.unit("low", "npm", mib, time.Minute)
	r.unit("high", "npm", mib, 50*time.Hour)

	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{Reason: "test", janitor: true, MaxBytes: 20971520}, 0)
	if err != nil {
		t.Fatal(err)
	}
	acts := pruneActions(res)
	if acts["gb/gobuild"] != "partial-evicted" || acts["mods/gomod"] != "evicted" {
		t.Fatalf("caps: %v", acts)
	}
	if a := actionOf(res, "mods", "gomod"); a.Reason != evictReasonCap {
		t.Fatalf("mods/gomod went for %q", a.Reason)
	}
	// To the low water of its cap (90 % of 10 MiB): 8 of 16 MiB left.
	if u := unitUsage(t, r.eng.inspectCaches(true), "gb", "gobuild"); u.Bytes > 9*mib || u.Bytes < 8*mib {
		t.Fatalf("gb/gobuild holds %d bytes after its trim below its 10 MiB cap", u.Bytes)
	}
	// The oldest entries went: the newest are there.
	for i := range 8 {
		name := fmt.Sprintf("%064x", i)
		if !exists(filepath.Join(cacheRoot, "scopes/gb/gobuild", name[:2], name+"-d")) {
			t.Fatalf("entry %d (used %dh ago) went before older ones", i, 25+i)
		}
	}
	if acts["keep/npm"] != "skipped-protected" || !exists(filepath.Join(cacheRoot, "scopes/keep/npm/blob")) {
		t.Fatalf("protected scope: %v", acts)
	}
	if a := actionOf(res, "keep", "npm"); a.Pin != pinProtected || !strings.Contains(a.Why, "protectedScopes keep") {
		t.Fatalf("protected action %+v", a)
	}
	// Over the budget still (keep holds 11 MiB it may not lose, and does
	// not hold the others back): low, of lower priority, went before high,
	// which was unused for longer.
	at := func(scope string) int {
		for i, a := range res.Actions {
			if a.Scope == scope && a.Action == "evicted" {
				return i
			}
		}
		return -1
	}
	if lo, hi := at("low"), at("high"); lo < 0 || hi >= 0 && hi < lo {
		t.Fatalf("priority: low at %d, high at %d in %+v", lo, hi, res.Actions)
	}
	if res.SkippedProtected != 1 || res.Skipped[pinProtected].Bytes < 11*mib {
		t.Fatalf("skipped %+v", res.Skipped)
	}

	// A scope's own cap.
	for i := range 3 {
		r.entry("capped", 100+i, 32*mib, time.Duration(25+i)*time.Hour)
	}
	r.unit("capped", "gobuild", 0, 25*time.Hour)
	r.setPolicy(`{"eviction":{"unitCapPct":0,"scopes":{"capped":{"capBytes":67108864}}}}`)
	res, err = r.eng.pruneCaches(context.Background(), cachePruneRequest{Reason: "test", janitor: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if u := unitUsage(t, r.eng.inspectCaches(true), "capped", "gobuild"); u.Bytes > 64*mib {
		t.Fatalf("capped/gobuild holds %d bytes over its scope's 64 MiB cap: %+v", u.Bytes, res.Actions)
	}
}

// The pressure signal tells "full of cache a pass can take back" from "full
// and stuck".
func TestPressureClassification(t *testing.T) {
	r := newLiveRig(t, 100*mib, 5*mib, `{"maxBytes":83886080,"eviction":{"protectedScopes":["keep"]}}`)
	pol := r.eng.cachePolicy.get()
	units := []cacheUnitUsage{
		{Scope: "idle", Unit: "npm", Kind: "npm", Bytes: 30 * mib},
		{Scope: "keep", Unit: "npm", Kind: "npm", Bytes: 10 * mib},
		{Scope: "busy", Unit: "gomod", Kind: "gomod", Bytes: 20 * mib, InUse: true},
		{Scope: "mark", Unit: "pip.u0", Kind: "pip", Bytes: 5 * mib, Dirty: true},
	}
	// 70 MiB stores, 30 MiB free: ok (warn below 10 MiB, critical below 5).
	p := computeCachePressure(pol, units, 65*mib, 100*mib, 30*mib, true, nil)
	if p.State != pressureOK || p.CriticalFreeBytes != 5*mib || p.WarnFreeBytes != 10*mib || p.Stuck {
		t.Fatalf("ok: %+v", p)
	}
	if p.ReclaimableBytes != 30*mib || p.PinnedBytes != 35*mib || p.PinnedByReason[pinProtected] != 10*mib || p.PinnedByReason[pinInUse] != 20*mib || p.PinnedByReason[pinDirty] != 5*mib {
		t.Fatalf("breakdown %+v", p)
	}
	if p.Pinned[0].Scope != "busy" || p.Pinned[0].Reason != pinInUse {
		t.Fatalf("pinned %+v", p.Pinned)
	}
	// 8 MiB free: warn, and 30 MiB reclaimable covers the 2 MiB it needs.
	p = computeCachePressure(pol, units, 65*mib, 100*mib, 8*mib, true, nil)
	if p.State != pressureWarn || p.NeedBytes != 2*mib || p.Stuck {
		t.Fatalf("warn: %+v", p)
	}
	// 3 MiB free with nothing idle: critical and stuck.
	p = computeCachePressure(pol, units[1:], 35*mib, 100*mib, 3*mib, true, nil)
	if p.State != pressureCritical || !p.Stuck || p.ReclaimableBytes != 0 || !strings.Contains(p.Reason, "under the 5 MiB floor") {
		t.Fatalf("critical: %+v", p)
	}
	// Over the ceiling: warn, needing the stores down to their low water.
	p = computeCachePressure(pol, units, 90*mib, 100*mib, 30*mib, true, nil)
	if p.State != pressureWarn || p.NeedBytes != 90*mib-pol.eviction().lowWater(80*mib) {
		t.Fatalf("over the ceiling: %+v", p)
	}

	// An in-use Go build cache: with live trim off (the default) all of it
	// is pinned, and the report says who holds it and that they must let it
	// go (it recommends no live trim); with it on, its cold entries are
	// reclaimable.
	r.hold("gb")
	r.entry("gb", 1, mib, 30*time.Hour)
	r.entry("gb", 2, mib, time.Hour)
	off := r.eng.inspectCaches(true)
	if off.LiveTrim != "off" || off.Pressure.LiveTrim != "off" {
		t.Fatalf("live trim state: inventory %q, pressure %q", off.LiveTrim, off.Pressure.LiveTrim)
	}
	if p, ok := r.eng.cacheMeasured.refresh(r.eng.cachePolicy.get()); !ok || p.LiveTrim != "off" {
		t.Fatalf("refreshed pressure: %+v", p)
	}
	for _, pin := range off.Pressure.Pinned {
		if pin.Scope == "gb" && pin.Unit == "gobuild" && (pin.Reason != pinInUse || pin.Bytes != 2*mib ||
			!strings.Contains(pin.Why, "hold it") || !strings.Contains(pin.Why, "recycled") || strings.Contains(pin.Why, "--live-trim on")) {
			t.Fatalf("gb/gobuild with live trim off: %+v", pin)
		}
	}
	if ex, err := r.eng.explainCacheUnit("gb", "gobuild"); err != nil || ex.Evictable != "no" ||
		!strings.Contains(strings.Join(ex.Reasons, "; "), "until they release it") || strings.Contains(strings.Join(ex.Reasons, "; "), "--live-trim on") {
		t.Fatalf("explain with live trim off: %+v %v", ex, err)
	}
	r.setPolicy(`{"maxBytes":83886080,"eviction":{"protectedScopes":["keep"],"liveTrim":true}}`)
	snap := r.eng.inspectCaches(true)
	if snap.Pressure == nil {
		t.Fatal("no pressure in GET /micropod/caches")
	}
	var gb *cachePinned
	for i := range snap.Pressure.Pinned {
		if snap.Pressure.Pinned[i].Scope == "gb" && snap.Pressure.Pinned[i].Unit == "gobuild" {
			gb = &snap.Pressure.Pinned[i]
		}
	}
	if gb == nil || gb.Reason != pinInUseRecent || gb.Bytes != mib || snap.Pressure.ReclaimableBytes < mib {
		t.Fatalf("gb/gobuild in the pressure %+v", snap.Pressure)
	}

	// GET /micropod/caches/pressure answers from the last measurement with
	// the disk read now.
	rr := httptest.NewRecorder()
	if handled, err := cachePressureRoutes(r.eng, rr, httptest.NewRequest(http.MethodGet, "/micropod/caches/pressure", nil), "GET", "micropod/caches/pressure"); !handled || err != nil || rr.Code != 200 {
		t.Fatalf("pressure route: %v %v %d", handled, err, rr.Code)
	}
	var got cachePressure
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || got.State == "" || got.MeasuredUnix == 0 || got.TotalBytes != 100*mib || !slices.Contains(got.Features, "cache-trim") {
		t.Fatalf("pressure body %s: %v", rr.Body, err)
	}
	// And explains a unit.
	rr = httptest.NewRecorder()
	if handled, err := cachePressureRoutes(r.eng, rr, httptest.NewRequest(http.MethodGet, "/micropod/caches/explain?scope=gb&unit=gobuild", nil), "GET", "micropod/caches/explain"); !handled || err != nil {
		t.Fatalf("explain route: %v", err)
	}
	var ex cacheUnitExplain
	if err := json.Unmarshal(rr.Body.Bytes(), &ex); err != nil || ex.Evictable != "live-trim" || ex.LiveTrim.Gate == nil || !ex.LiveTrim.Gate.OK || ex.Usage.ColdBytes != mib {
		t.Fatalf("explain %s: %v", rr.Body, err)
	}
	if _, err := r.eng.explainCacheUnit("gb", "nosuch"); err == nil {
		t.Fatal("explain of an unknown kind")
	}
}

// Today's incident in miniature (GiB as MiB): a 94 MiB cache disk with a
// 6 MiB floor, a 28 MiB ceiling, 51 units across 11 scopes holding 91.8 MiB,
// and one Go build cache of 64.6 MiB that an idle CI runner holds the whole
// time. A janitor pass started by the disk's pressure brings the unit under
// its cap without the unit going idle, removing only entries older than the
// live-trim idle age, and the disk back above its low-water target. Before,
// every pass skipped the unit as in use and freed nothing of it.
func TestJanitorLiveTrimsTheHeldGoBuildCacheThatFilledTheDisk(t *testing.T) {
	r := newLiveRig(t, 94*mib+mib/2, 0, `{"maxBytes":29360128,"maxAgeDays":30,"minFreeBytes":6291456}`)
	r.hold("runner")
	// 52 MiB unused for more than a day, 12.6 MiB used within the last hours.
	var old, recent []string
	for i := range 52 {
		old = append(old, r.entry("runner", i, mib, 30*time.Hour+time.Duration(i)*time.Hour))
	}
	for i := range 63 {
		recent = append(recent, r.entry("runner", 1000+i, 200<<10, time.Duration(i%5)*time.Hour))
	}
	// Ten other projects: 2.7 MiB each, some units empty.
	for i := range 10 {
		scope := fmt.Sprintf("p%02d", i)
		r.unit(scope, "gomod", 2500<<10, time.Duration(i+2)*time.Hour)
		r.unit(scope, "npm", 200<<10, time.Duration(i+2)*time.Hour)
		for _, u := range []string{"pip.u0", "uv", "corepack"} {
			r.unit(scope, u, 0, 3*time.Hour)
		}
	}
	if free := r.free(); free >= 6*mib {
		t.Fatalf("the disk is not under its floor: %d free", free)
	}
	snap := r.eng.inspectCaches(true)
	// With live trim off the held unit is pinned: full and stuck, which a
	// CI agent's gate must tell from a disk full of reclaimable cache.
	if snap.Pressure == nil || snap.Pressure.State != pressureCritical || !snap.Pressure.Stuck || snap.Pressure.PinnedByReason[pinInUse] < 64*mib {
		t.Fatalf("pressure before, live trim off: %+v", snap.Pressure)
	}
	if u := unitUsage(t, snap, "runner", "gobuild"); !u.InUse || u.OverCapBytes == 0 || u.CapBytes != 29360128/100*50 {
		t.Fatalf("runner/gobuild before: %+v", u)
	}
	// Live trim is off by default in this release: the held unit stays
	// whole, and every report says why and what turns it on.
	dry, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 29360128, DryRun: true, Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(dry, "runner", "gobuild"); a.Action != "skipped-in-use" || !strings.Contains(a.Why, "until they release it") || strings.Contains(a.Why, "--live-trim on") {
		t.Fatalf("dry run with live trim off: %+v", dry.Actions)
	}
	// On: the dry run says what a pass would take of it.
	r.setPolicy(`{"maxBytes":29360128,"maxAgeDays":30,"minFreeBytes":6291456,"eviction":{"liveTrim":true}}`)
	dry, err = r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 29360128, DryRun: true, Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(dry, "runner", "gobuild"); a.Action != "would-live-trim" || a.Bytes < 50*mib {
		t.Fatalf("dry run: %+v", dry.Actions)
	}
	if p := r.eng.inspectCaches(true).Pressure; p.Stuck || p.ReclaimableBytes < 52*mib {
		t.Fatalf("pressure before, live trim on: %+v", p)
	}

	out := r.eng.runCacheJanitorPass(context.Background(), janitorTriggerPressure)
	if !out.ran {
		t.Fatal("no pass")
	}
	snap = r.eng.inspectCaches(true)
	u := unitUsage(t, snap, "runner", "gobuild")
	if !u.InUse || u.Bytes > u.CapBytes {
		t.Fatalf("runner/gobuild after the pass: %+v (cap %d)", u, u.CapBytes)
	}
	for _, p := range recent {
		if !exists(p) {
			t.Fatalf("an entry used within the idle age went: %s", p)
		}
	}
	gone := 0
	for _, p := range old {
		if !exists(p) {
			gone++
		}
	}
	if gone < 50 {
		t.Fatalf("only %d of the old entries went", gone)
	}
	if free := r.free(); free < cacheTargetFree(r.eng.cachePolicy.get(), r.total) {
		t.Fatalf("%d bytes free after the pass, want the low-water target %d", free, cacheTargetFree(r.eng.cachePolicy.get(), r.total))
	}
	if snap.Pressure.State != pressureOK {
		t.Fatalf("pressure after: %+v", snap.Pressure)
	}
	st := r.eng.janitorState(r.eng.cachePolicy.get())
	if st.Last == nil || st.Last.Trigger != janitorTriggerPressure || st.Last.LiveTrimmedBytes < 50*mib || st.Last.TargetFreeBytes == 0 || st.IntervalSeconds != 300 || st.PassBudgetSeconds != 120 {
		t.Fatalf("janitor state %+v", st)
	}
	var capLive bool
	for _, e := range r.eng.metrics.cache.evictionSummary().Recent {
		if e.Scope == "runner" && e.Unit == "gobuild" && e.Live && e.Reason == evictReasonCap {
			capLive = true
		}
	}
	if !capLive {
		t.Fatalf("no live trim for its cap in %+v", r.eng.metrics.cache.evictionSummary().Recent)
	}
}

// useLiveTrimUnderViews turns the view path on for one test (the engine
// never does).
func useLiveTrimUnderViews(t *testing.T) {
	t.Helper()
	liveTrimUnderViews = true
	t.Cleanup(func() { liveTrimUnderViews = false })
}

// useLiveTrimPace shortens a live trim's batches and its wait for a holder,
// and clears the test hooks afterwards.
func useLiveTrimPace(t *testing.T, batch int, wait time.Duration) {
	t.Helper()
	prevBatch, prevWait := liveTrimBatch, liveTrimHolderWait
	liveTrimBatch, liveTrimHolderWait = batch, wait
	t.Cleanup(func() {
		liveTrimBatch, liveTrimHolderWait = prevBatch, prevWait
		liveTrimBeforeTake, liveTrimBeforeRemoval = nil, nil
	})
}

// A view is recorded with its upper, and the unit's generation moves, before
// the view is mounted: a live trim that runs while a container starts knows
// the upper before anything can be copied up into it.
func TestAViewIsRecordedBeforeItIsMounted(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"unitCapPct":0,"liveTrim":true}}`)
	r.entry("rv", 1, 4096, 30*time.Hour)
	if err := touchUsed("rv", "gobuild"); err != nil {
		t.Fatal(err)
	}
	fakeViews(t)
	inner := cacheOverlayMount
	var atMount []trimHolder
	var genAt uint64
	cacheOverlayMount = func(lowers []string, base string, o cacheViewOptions) (string, error) {
		if strings.HasSuffix(base, "-gobuild") {
			atMount, genAt = recordedTrimHolders("rv", "gobuild"), trimHoldersGen("rv", "gobuild")
		}
		return inner(lowers, base, o)
	}
	before := trimHoldersGen("rv", "gobuild")
	plan := untrustedGoPlan(t, "rv")
	shim := filepath.Join(t.TempDir(), "c0ffee0reader", "shim")
	a := openCacheMounts(&plan, shim)
	defer a.close()
	want := filepath.Join(shim, "cow-rv-gobuild", "upper")
	if len(atMount) != 1 || atMount[0].mode != trimHolderView || atMount[0].upper != want || atMount[0].who != "c0ffee0reade" || genAt <= before {
		t.Fatalf("recorded at the mount: %+v (gen %d -> %d), want the view with upper %s", atMount, before, genAt, want)
	}
	// Recorded again as what it became, which changes nothing.
	if got := recordedTrimHolders("rv", "gobuild"); len(got) != 1 || got[0] != atMount[0] {
		t.Fatalf("after the start: %+v", got)
	}
}

// A holder that attaches during a pass is looked at before anything more is
// removed: a read-only bind stops the trim and every entry it had taken out
// goes back; a view the trim learns of before it takes the entry the view
// copied up leaves that entry in place; a start between its lock and its view
// is waited for; a holder that never shows up stops the trim.
func TestLiveTrimLooksAtHoldersThatAttachMidPass(t *testing.T) {
	setup := func(t *testing.T, scope string, n int) (*liveRig, []string) {
		r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"unitCapPct":0,"liveTrim":true}}`)
		useLiveTrimPace(t, 2, 200*time.Millisecond)
		r.hold(scope)
		var entries []string
		for i := range n {
			entries = append(entries, r.entry(scope, i, 4096, time.Duration(40-i)*time.Hour))
		}
		return r, entries
	}
	prune := func(t *testing.T, r *liveRig, scope string) cachePruneAction {
		t.Helper()
		res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Reason: "test"}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return actionOf(res, scope, "gobuild")
	}
	attach := func(t *testing.T, scope string, h *trimHolder) *os.File {
		t.Helper()
		lock, err := unitLock(scope, "gobuild", false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { forgetTrimHolder(scope, "gobuild", lock); lock.Close() })
		if h != nil {
			noteTrimHolder(scope, "gobuild", lock, *h)
		}
		return lock
	}

	t.Run("read-only bind", func(t *testing.T) {
		r, entries := setup(t, "mro", 6)
		attached := false
		liveTrimBeforeRemoval = func([]string) {
			if !attached {
				attached = true
				attach(t, "mro", &trimHolder{mode: trimHolderReadOnly})
			}
		}
		a := prune(t, r, "mro")
		for _, p := range entries {
			if !exists(p) {
				t.Fatalf("%s went after a read-only holder attached", p)
			}
		}
		if !strings.Contains(a.Why, "read-only") {
			t.Fatalf("action %+v: want why the pass stopped", a)
		}
		m := r.eng.metrics.cache.snapshot()
		if m["cache_live_trim_stopped"] != uint64(1) || m["cache_live_trim_restored"] != uint64(2) {
			t.Fatalf("stopped %v restored %v", m["cache_live_trim_stopped"], m["cache_live_trim_restored"])
		}
	})

	t.Run("a view it learns of", func(t *testing.T) {
		r, entries := setup(t, "mview", 6)
		useLiveTrimUnderViews(t)
		upper := t.TempDir()
		used := filepath.Base(entries[4])
		writeAged(t, filepath.Join(upper, used[:2], used), 0, 0)
		liveTrimBeforeTake = func(name string) {
			if name == filepath.Base(entries[3]) {
				attach(t, "mview", &trimHolder{mode: trimHolderView, upper: upper})
			}
		}
		a := prune(t, r, "mview")
		if !exists(entries[4]) || a.Files != 5 {
			t.Fatalf("action %+v; the entry the new view copied up is there: %v", a, exists(entries[4]))
		}
		// Looked at before it was taken out: never in quarantine.
		if m := r.eng.metrics.cache.snapshot(); m["cache_live_trim_restored"] != uint64(0) || r.drops == 0 {
			t.Fatalf("restored %v, drops %d", m["cache_live_trim_restored"], r.drops)
		}
	})

	t.Run("a start between its lock and its view", func(t *testing.T) {
		r, entries := setup(t, "mstart", 4)
		liveTrimBeforeRemoval = func([]string) {
			if liveTrimBeforeRemoval == nil {
				return
			}
			liveTrimBeforeRemoval = nil
			lock := attach(t, "mstart", nil)
			go func() {
				time.Sleep(50 * time.Millisecond)
				noteTrimHolder("mstart", "gobuild", lock, trimHolder{mode: trimHolderDirect})
			}()
		}
		a := prune(t, r, "mstart")
		if a.Action != "live-trimmed" || a.Files != 4 || a.Why != "" {
			t.Fatalf("action %+v", a)
		}
		for _, p := range entries {
			if exists(p) {
				t.Fatalf("%s stayed", p)
			}
		}
	})

	t.Run("a holder in another process", func(t *testing.T) {
		r, entries := setup(t, "mforeign", 200)
		liveTrimBatch = 4096
		orig := liveTrimHolders
		t.Cleanup(func() { liveTrimHolders = orig })
		taken := 0
		liveTrimBeforeTake = func(string) {
			if taken++; taken == 10 {
				// A scheduler job binds the store: no generation moves.
				liveTrimHolders = func(scope, unit string) ([]flockHolder, error) {
					hs, err := orig(scope, unit)
					return append(hs, flockHolder{pid: os.Getpid() + 100000}), err
				}
			}
		}
		a := prune(t, r, "mforeign")
		if !strings.Contains(a.Why, "another process") {
			t.Fatalf("action %+v", a)
		}
		for _, p := range entries {
			if !exists(p) {
				t.Fatalf("%s went with a holder in another process", p)
			}
		}
		if m := r.eng.metrics.cache.snapshot(); m["cache_live_trim_restored"] == uint64(0) {
			t.Fatal("nothing was taken out before the holder was seen")
		}
	})

	t.Run("a holder that never shows up", func(t *testing.T) {
		r, entries := setup(t, "mghost", 4)
		liveTrimBeforeRemoval = func([]string) {
			if liveTrimBeforeRemoval != nil {
				liveTrimBeforeRemoval = nil
				attach(t, "mghost", nil)
			}
		}
		a := prune(t, r, "mghost")
		if !strings.Contains(a.Why, "not ones the engine tracks") {
			t.Fatalf("action %+v", a)
		}
		for _, p := range entries {
			if !exists(p) {
				t.Fatalf("%s went with an untracked holder", p)
			}
		}
	})
}

// Only a trim with a view among its holders drops the dentry cache; a store
// bound to writers alone needs none.
func TestLiveTrimDropsDentriesOnlyForViews(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"eviction":{"unitCapPct":0,"liveTrim":true}}`)
	useLiveTrimUnderViews(t)
	r.hold("dw")
	r.entry("dw", 1, 4096, 30*time.Hour)
	if _, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Reason: "test"}, 0); err != nil {
		t.Fatal(err)
	}
	if r.drops != 0 {
		t.Fatalf("%d drops for a store held by a writer", r.drops)
	}
	lock, err := unitLock("dw", "gobuild", false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	noteTrimHolder("dw", "gobuild", lock, trimHolder{mode: trimHolderView, upper: t.TempDir()})
	defer forgetTrimHolder("dw", "gobuild", lock)
	r.entry("dw", 2, 4096, 30*time.Hour)
	if _, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Reason: "test"}, 0); err != nil {
		t.Fatal(err)
	}
	if r.drops != 1 {
		t.Fatalf("%d drops for a store a view holds", r.drops)
	}
	// A drop that fails puts the batch back.
	dropDentryCaches = func() error { return errors.New("denied") }
	e3 := r.entry("dw", 3, 4096, 30*time.Hour)
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 1, Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "dw", "gobuild"); !exists(e3) || !strings.Contains(a.Why, "dentry cache") {
		t.Fatalf("with no drop: %+v, entry there %v", a, exists(e3))
	}
}

// What a trim interrupted by a crash left in quarantine goes back into its
// store at the engine's start, before any container, never over an entry of
// the same name; what cannot go back is removed.
func TestLiveTrimQuarantineIsPutBackAtStart(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{}`)
	kept := r.entry("qs", 1, 64, 30*time.Hour) // makes the store and shard 00
	name := func(n int) string { return fmt.Sprintf("%064x-d", n) }
	pass := filepath.Join(liveTrimQuarantineDir(), "qs.gobuild.abc123")
	writeAged(t, filepath.Join(pass, name(2)), 64, 30*time.Hour)                          // goes back
	writeAged(t, filepath.Join(pass, name(1)), 7, 30*time.Hour)                           // its name is taken
	writeAged(t, filepath.Join(pass, "ff"+name(3)[2:]), 64, 30*time.Hour)                 // its shard is gone
	writeAged(t, filepath.Join(pass, "README"), 1, 0)                                     // no entry's name
	writeAged(t, filepath.Join(liveTrimQuarantineDir(), "gone.gobuild.x", name(4)), 1, 0) // no store
	restored, removed := sweepLiveTrimQuarantine()
	if restored != 1 || removed != 4 {
		t.Fatalf("restored %d, removed %d", restored, removed)
	}
	back := filepath.Join(cacheRoot, "scopes/qs/gobuild/00", name(2))
	if st, err := os.Stat(back); err != nil || st.Size() != 64 {
		t.Fatalf("the entry did not go back: %v", err)
	}
	if st, _ := os.Stat(kept); st.Size() != 64 {
		t.Fatal("an entry was put back over the store's own")
	}
	if entries, _ := os.ReadDir(liveTrimQuarantineDir()); len(entries) != 0 {
		t.Fatalf("left %d", len(entries))
	}
}

func TestDropDentryCachesRaisesAndRestoresLowVFSCachePressure(t *testing.T) {
	dir := t.TempDir()
	pressureFile := filepath.Join(dir, "vfs_cache_pressure")
	dropFile := filepath.Join(dir, "drop_caches")
	if err := os.WriteFile(pressureFile, []byte("50\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropFile, nil, 0644); err != nil {
		t.Fatal(err)
	}
	oldDropPath, oldPressurePath := dropCachesPath, vfsCachePressurePath
	dropCachesPath, vfsCachePressurePath = dropFile, pressureFile
	t.Cleanup(func() {
		dropCachesPath, vfsCachePressurePath = oldDropPath, oldPressurePath
	})

	if err := realDropDentryCaches(); err != nil {
		t.Fatalf("dropDentryCaches: %v", err)
	}
	gotPressure, err := os.ReadFile(pressureFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotPressure) != "50\n" {
		t.Fatalf("vfs_cache_pressure not restored: got %q, want %q", string(gotPressure), "50\n")
	}
	gotDrop, err := os.ReadFile(dropFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(gotDrop)) != "2" {
		t.Fatalf("drop_caches = %q, want 2", string(gotDrop))
	}

	// Missing vfs_cache_pressure must not fail the drop.
	vfsCachePressurePath = filepath.Join(dir, "missing_pressure")
	if err := realDropDentryCaches(); err != nil {
		t.Fatalf("dropDentryCaches without vfs_cache_pressure: %v", err)
	}
}
