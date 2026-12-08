package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func cacheRoute(t *testing.T, eng *dockerEngine, method, target, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.ContentLength = int64(len(body))
	rr := httptest.NewRecorder()
	path := strings.TrimPrefix(strings.SplitN(target, "?", 2)[0], "/")
	for _, route := range []func(*dockerEngine, http.ResponseWriter, *http.Request, string, string) (bool, error){cacheRoutes, cachePressureRoutes} {
		if handled, err := route(eng, rr, req, method, path); handled || err != nil {
			return rr, err
		}
	}
	t.Fatalf("no route for %s %s", method, target)
	return nil, nil
}

// A prune means what it always meant: the fields that narrow a pass are the
// trim route's, which an engine that predates them answers with an error
// rather than reading the request as a wider prune. A trim names a target,
// refuses unknown keys by name, and the engine says it takes one.
func TestPruneRefusesTheTrimFieldsAndATrimNeedsATarget(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{}`)
	r.unit("a", "npm", mib, 30*time.Hour)
	for _, body := range []string{
		`{"dryRun":false,"targetFreeBytes":1048576}`, `{"dryRun":false,"unit":"npm"}`, `{"dryRun":false,"live":false}`,
	} {
		_, err := cacheRoute(t, r.eng, "POST", "/micropod/caches/prune", body)
		if err == nil || !strings.Contains(err.Error(), "POST /micropod/caches/trim") {
			t.Fatalf("prune %s: %v", body, err)
		}
	}
	// Round 0's query spellings too: a prune never reads them as a wider
	// prune.
	for _, q := range []string{"unit=npm", "target_free_bytes=1048576", "targetFreeBytes=1", "live=false"} {
		_, err := cacheRoute(t, r.eng, "POST", "/micropod/caches/prune?dry_run=0&"+q, "")
		if err == nil || !strings.Contains(err.Error(), "POST /micropod/caches/trim") {
			t.Fatalf("prune ?%s: %v", q, err)
		}
	}
	if !exists(filepath.Join(cacheRoot, "scopes/a/npm/blob")) {
		t.Fatal("a refused prune evicted a unit")
	}
	for body, want := range map[string]string{
		`{"dryRun":false,"scope":"a"}`:                     "name a target",
		`{"dryRun":false,"targetFreeBytes":1,"untis":"x"}`: `unknown field "untis"`,
		`{"dryRun":false,"maxBytes":1,"unit":"nope"}`:      "unknown cache unit",
	} {
		if _, err := cacheRoute(t, r.eng, "POST", "/micropod/caches/trim", body); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("trim %s: %v, want %q", body, err, want)
		}
	}
	// A trim is a dry run unless it says otherwise.
	rr, err := cacheRoute(t, r.eng, "POST", "/micropod/caches/trim", `{"maxBytes":1}`)
	if err != nil {
		t.Fatal(err)
	}
	var res cachePruneResult
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || !res.DryRun || res.FreedBytes == 0 {
		t.Fatalf("trim dry run: %s %v", rr.Body, err)
	}
	if !exists(filepath.Join(cacheRoot, "scopes/a/npm/blob")) {
		t.Fatal("a dry-run trim evicted a unit")
	}
	rr, err = cacheRoute(t, r.eng, "GET", "/micropod/caches?stats=0", "")
	if err != nil {
		t.Fatal(err)
	}
	var inv struct {
		Features []string `json:"features"`
		LiveTrim string   `json:"liveTrim"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &inv); err != nil || !slices.Contains(inv.Features, "cache-trim") || !slices.Contains(inv.Features, "cache-pressure") || inv.LiveTrim != "off" {
		t.Fatalf("features %s: %v", rr.Body, err)
	}
	rr, err = cacheRoute(t, r.eng, "GET", "/micropod/caches/pressure", "")
	if err != nil {
		t.Fatal(err)
	}
	var pr cachePressure
	if err := json.Unmarshal(rr.Body.Bytes(), &pr); err != nil || pr.LiveTrim != "off" || !slices.Contains(pr.Features, "live-trim") {
		t.Fatalf("pressure %s: %v", rr.Body, err)
	}
}

// The janitor's measurement walk runs in the idle I/O class, and the thread
// is back in its own class afterwards (it never returns to Go's pool idle).
func TestMeasurementWalksRunInTheIdleIOClassAndNothingElse(t *testing.T) {
	get := func() uintptr {
		v, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, ioprioWhoProcess, 0, 0)
		if errno != 0 {
			t.Skipf("ioprio_get: %v", errno)
		}
		return v
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		before := get()
		var during uintptr
		withIdleIO(func() { during = get() })
		if during>>ioprioClassShift != ioprioClassIdle {
			t.Errorf("class during the walk %#x, want idle", during)
		}
		if after := get(); after != before {
			t.Errorf("class after the walk %#x, want %#x as before", after, before)
		}
	}()
	<-done
}

// A janitor pass measures before the maintenance lock and reuses that walk
// when no other pass took the lock in between; otherwise it walks again.
func TestTheJanitorReusesItsEarlyWalkOnlyWhenNoPassCameBetween(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"maxBytes":1048576,"eviction":{"unitCapPct":0}}`)
	r.unit("a", "npm", 2*mib, 30*time.Hour)
	r.unit("b", "npm", 2*mib, 30*time.Hour)
	walks := cacheWalks.Load()
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 3 * mib, janitor: true, Reason: "test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := cacheWalks.Load() - walks; got != 1 || res.BeforeBytes < 4*mib || res.FreedBytes < mib {
		t.Fatalf("janitor pass: %d walks (want its early one alone), %+v", got, res)
	}
	// Another pass took the lock between the early walk and this one's:
	// what it measured may be gone, so the pass walks again under the lock.
	r.unit("c", "npm", 2*mib, 30*time.Hour)
	afterEarlyWalk = func() {
		if f, err := lockCacheMaintenance(context.Background()); err == nil && f != nil {
			f.Close()
		}
	}
	defer func() { afterEarlyWalk = func() {} }()
	walks = cacheWalks.Load()
	if _, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{MaxBytes: 3 * mib, janitor: true, Reason: "test"}, 0); err != nil {
		t.Fatal(err)
	}
	if got := cacheWalks.Load() - walks; got != 2 {
		t.Fatalf("after another pass came between: %d walks, want 2", got)
	}
}

// A cap never thrashes a hot set: an idle Go build cache over its cap keeps
// every entry used within the idle age, another idle kind over its cap is
// evicted whole only once unused for capIdleSeconds (or when a pass must
// free space), and both are reported, pinned as recent.
func TestCapsLeaveARecentlyUsedSetAndSaySo(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"maxBytes":20971520,"eviction":{"unitCapPct":20}}`)
	var hot []string
	for i := range 6 {
		hot = append(hot, r.entry("gb", i, mib, time.Hour))
	}
	if err := touchUsed("gb", "gobuild"); err != nil {
		t.Fatal(err)
	}
	r.unit("recent", "npm", 5*mib, time.Hour)
	r.unit("stale", "npm", 5*mib, 7*time.Hour)

	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{Reason: "janitor", janitor: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range hot {
		if !exists(p) {
			t.Fatalf("a cap took an entry used an hour ago: %s", p)
		}
	}
	if a := actionOf(res, "gb", "gobuild"); a.Action != "skipped-recent" || a.Pin != pinRecent || !strings.Contains(a.Why, "idle age (24h)") {
		t.Fatalf("gb/gobuild: %+v", a)
	}
	if a := actionOf(res, "recent", "npm"); a.Action != "skipped-recent" || !strings.Contains(a.Why, "capIdleSeconds") || !exists(filepath.Join(cacheRoot, "scopes/recent/npm/blob")) {
		t.Fatalf("recent/npm: %+v", a)
	}
	if a := actionOf(res, "stale", "npm"); a.Action != "evicted" || a.Reason != evictReasonCap {
		t.Fatalf("stale/npm, unused for longer than capIdleSeconds: %+v", a)
	}
	if res.Skipped[pinRecent].Units != 2 {
		t.Fatalf("skipped %+v", res.Skipped)
	}
	if u := unitUsage(t, r.eng.inspectCaches(true), "gb", "gobuild"); u.OverCapBytes == 0 {
		t.Fatalf("gb/gobuild no longer reported over its cap: %+v", u)
	}
}

// A requested pass frees what its target takes and no more: a disk that
// already has the free space asked for loses nothing, units over their cap
// included, and one short of it loses the over-cap unit first.
func TestARequestedTrimFreesNoMoreThanAsked(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{"maxBytes":33554432,"eviction":{"unitCapPct":20}}`)
	r.unit("big", "npm", 8*mib, 30*time.Hour)
	r.unit("small", "npm", 2*mib, 40*time.Hour)
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{TargetFreeBytes: 40 * mib, Reason: "trim", trim: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.FreedBytes != 0 || len(res.Actions) != 0 {
		t.Fatalf("a trim with its target met freed %d: %+v", res.FreedBytes, res.Actions)
	}
	res, err = r.eng.pruneCaches(context.Background(), cachePruneRequest{TargetFreeBytes: r.free() + mib, Reason: "trim", trim: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "big", "npm"); a.Action != "evicted" || !exists(filepath.Join(cacheRoot, "scopes/small/npm/blob")) {
		t.Fatalf("want only the over-cap unit: %+v", res.Actions)
	}
}

// A requester that goes away ends the pass before its next unit or batch;
// what it did stays done and is recorded, nothing is left half-evicted.
func TestARequesterThatGoesAwayEndsThePassAndItIsRecorded(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{}`)
	for i := range 3 {
		r.unit(fmt.Sprintf("s%d", i), "npm", mib, time.Duration(10-i)*time.Hour)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seen := 0
	orig := cachePruneHook
	cachePruneHook = func(string, string) {
		seen++
		if seen == 1 {
			cancel() // the requester hangs up while the first unit goes
		}
	}
	defer func() { cachePruneHook = orig }()
	res, err := r.eng.pruneCaches(ctx, cachePruneRequest{Reason: "prune"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.EvictedUnits != 1 || res.StoppedBy != "canceled" {
		t.Fatalf("result %+v", res)
	}
	left := 0
	for i := range 3 {
		if exists(filepath.Join(cacheRoot, "scopes", fmt.Sprintf("s%d", i), "npm/blob")) {
			left++
		}
	}
	if left != 2 {
		t.Fatalf("%d units left, want 2", left)
	}
	passes := r.eng.metrics.cache.janitorPasses()
	if n := len(passes); n == 0 || passes[n-1].Trigger != "prune" || passes[n-1].StoppedBy != "canceled" || passes[n-1].Units != 1 {
		t.Fatalf("pass records %+v", passes)
	}
}

// A machine with no budget is not walked every interval: once a measurement
// finds no unit over its cap, the janitor waits for the disk to grow or an
// hour to pass; a unit over its cap keeps it measuring.
func TestJanitorHasWorkFromTheLastMeasurement(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{}`) // a 30 MiB unit cap
	orig := janitorRegrowBytes
	janitorRegrowBytes = mib
	defer func() { janitorRegrowBytes = orig }()
	r.unit("a", "npm", 20*mib, time.Hour)
	r.unit("b", "npm", 20*mib, time.Hour)
	pol := r.eng.cachePolicy.get()
	work := func() bool {
		total, free, ok := cacheDiskSpace()
		return r.eng.janitorHasWork(pol, total, free, ok)
	}
	if !work() {
		t.Fatal("more used than a cap and no measurement yet: the janitor must measure")
	}
	r.eng.inspectCaches(true)
	if work() {
		t.Fatal("nothing over its cap and the disk unchanged: no walk")
	}
	r.unit("c", "npm", 2*mib, time.Hour)
	if !work() {
		t.Fatal("the disk grew: the janitor must measure again")
	}
	r.unit("d", "npm", 35*mib, time.Hour)
	r.eng.inspectCaches(true)
	if !work() {
		t.Fatal("a unit over its cap: the janitor must keep measuring")
	}
}

// ?measure=1 walks once: a second within measureMinGap answers with the last
// measurement.
func TestMeasuringPressureIsRateLimited(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{}`)
	r.unit("a", "npm", mib, time.Hour)
	if _, err := cacheRoute(t, r.eng, "GET", "/micropod/caches/pressure?measure=1", ""); err != nil {
		t.Fatal(err)
	}
	first, _ := r.eng.cacheMeasured.lastWalk()
	time.Sleep(10 * time.Millisecond)
	if _, err := cacheRoute(t, r.eng, "GET", "/micropod/caches/pressure?measure=1", ""); err != nil {
		t.Fatal(err)
	}
	second, _ := r.eng.cacheMeasured.lastWalk()
	if !second.at.Equal(first.at) {
		t.Fatalf("a second measurement %s after the first", second.at.Sub(first.at))
	}
}

// The contract a CI agent builds against on the engine's socket: the exact
// keys of the pressure answer and of a trim's answer, and the feature
// names. A key added is additive; one renamed or removed breaks this test.
func TestTheCIAgentContractShapes(t *testing.T) {
	if !slices.Contains(cacheFeatures, "cache-pressure") || !slices.Contains(cacheFeatures, "cache-trim") {
		t.Fatalf("features %v", cacheFeatures)
	}
	keys := func(v any) []string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		var out []string
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	p := cachePressure{
		State: pressureWarn, Reason: "r", TotalBytes: 1, FreeBytes: 1, CriticalFreeBytes: 1, WarnFreeBytes: 1,
		StoresBytes: 1, CeilingBytes: 1, ReclaimableBytes: 1, PinnedBytes: 1, PinnedByReason: map[string]uint64{pinInUse: 1},
		Pinned: []cachePinned{{Scope: "s", Unit: "gobuild", Bytes: 1, Reason: pinInUse, Why: "w"}}, NeedBytes: 1,
		Stuck: true, MeasuredUnix: 1, Features: cacheFeatures, LiveTrim: "off",
	}
	want := []string{"ceilingBytes", "criticalFreeBytes", "features", "freeBytes", "liveTrim", "measuredUnix", "needBytes", "pinned",
		"pinnedByReason", "pinnedBytes", "reason", "reclaimableBytes", "state", "storesBytes", "stuck", "totalBytes",
		"warnFreeBytes"}
	if got := keys(p); !slices.Equal(got, want) {
		t.Fatalf("pressure keys %v, want %v", got, want)
	}
	if got := keys(p.Pinned[0]); !slices.Equal(got, []string{"bytes", "reason", "scope", "unit", "why"}) {
		t.Fatalf("pinned keys of a unit nobody holds %v", got)
	}
	// pinned-holders: added keys, of a unit in use.
	if !slices.Contains(cacheFeatures, "pinned-holders") {
		t.Fatalf("features %v", cacheFeatures)
	}
	held := cachePinned{Scope: "s", Unit: "gobuild", Bytes: 1, Reason: pinInUse, Why: "w",
		Holders:    &cacheHolders{Total: 2, Containers: 1, Views: 1, Foreign: 1},
		Containers: []cacheHolderContainer{{ID: "0123456789ab", Name: "n", CreatedUnix: 1, Owner: "o"}}, MoreContainers: 1}
	if got := keys(held); !slices.Equal(got, []string{"bytes", "containers", "holders", "moreContainers", "reason", "scope", "unit", "why"}) {
		t.Fatalf("pinned keys %v", got)
	}
	if got := keys(*held.Holders); !slices.Equal(got, []string{"containers", "direct", "foreign", "readOnly", "total", "views"}) {
		t.Fatalf("holders keys %v", got)
	}
	if got := keys(held.Containers[0]); !slices.Equal(got, []string{"createdUnix", "id", "name", "owner"}) {
		t.Fatalf("holder container keys %v", got)
	}
	r := cachePruneResult{
		DryRun: true, Reason: "trim", FreedBytes: 1, FreedFiles: 1, EvictedUnits: 1, SkippedInUse: 1, SkippedDirty: 1,
		BeforeBytes: 2, AfterBytes: 1, Actions: []cachePruneAction{{Scope: "s", Unit: "gobuild", Action: "skipped-in-use", Bytes: 1, Pin: pinInUse, Why: "w"}},
		NeedBytes: 2, ShortBytes: 1, Skipped: map[string]evictionCount{pinInUse: {Units: 1, Bytes: 1}}, TargetFreeBytes: 1,
		StoppedBy: "time-budget", LiveTrimmedBytes: 1, LiveTrimmedFiles: 1, SkippedProtected: 1,
	}
	want = []string{"actions", "afterBytes", "beforeBytes", "dryRun", "evictedUnits", "freedBytes", "freedFiles",
		"liveTrimmedBytes", "liveTrimmedFiles", "needBytes", "reason", "shortBytes", "skipped", "skippedDirty",
		"skippedInUse", "skippedProtected", "stoppedBy", "targetFreeBytes", "targetReached"}
	if got := keys(r); !slices.Equal(got, want) {
		t.Fatalf("trim answer keys %v, want %v", got, want)
	}
	if got := keys(r.Actions[0]); !slices.Equal(got, []string{"action", "bytes", "pin", "scope", "unit", "why"}) {
		t.Fatalf("action keys %v", got)
	}
}
