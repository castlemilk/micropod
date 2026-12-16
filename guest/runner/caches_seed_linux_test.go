package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// The sealed store's views, its seeder and the seeder's inputs.

// overlayCall is one view mount a test saw.
type overlayCall struct {
	lowers []string // what each lower resolves to
	base   string
	opts   cacheViewOptions
	merged string
}

// fakeViews stands in for overlayfs: a view's merged directory is its upper
// (writes land there, as they would), and what it was asked is recorded.
func fakeViews(t *testing.T) *[]overlayCall {
	t.Helper()
	var calls []overlayCall
	var mu sync.Mutex
	prev := cacheOverlayMount
	cacheOverlayMount = func(lowers []string, base string, o cacheViewOptions) (string, error) {
		var resolved []string
		for _, l := range lowers {
			p, err := os.Readlink(l)
			if err != nil {
				p = l
			}
			resolved = append(resolved, p)
		}
		upper := o.upperDir
		if upper == "" {
			upper = filepath.Join(base, "upper")
			os.RemoveAll(base)
			if err := os.MkdirAll(upper, 0777); err != nil {
				return "", err
			}
		}
		if o.stamp {
			if err := writeTrimStamp(upper); err != nil {
				return "", err
			}
		}
		mu.Lock()
		calls = append(calls, overlayCall{resolved, base, o, upper})
		mu.Unlock()
		return upper, nil
	}
	t.Cleanup(func() { cacheOverlayMount = prev })
	return &calls
}

func callFor(t *testing.T, calls []overlayCall, suffix string) overlayCall {
	t.Helper()
	for _, c := range calls {
		if strings.HasSuffix(c.base, suffix) {
			return c
		}
	}
	t.Fatalf("no view %s among %d", suffix, len(calls))
	return overlayCall{}
}

func readerGoPlan(t *testing.T, scope string, goImage bool) cachePlan {
	t.Helper()
	var bins []string
	if goImage {
		bins = []string{"go"}
	}
	p := decide(t, defaultCachePolicy(), dockerConfig{Labels: map[string]string{
		"io.micropod.cache": "go", "io.micropod.cache.scope": scope, "io.micropod.cache.trust": "untrusted",
	}}, testFacts(golangEnv, nil, bins...))
	p.views = cacheViewSettings{sealed: true, trimStamp: true}
	return p
}

// fillGoStore has a trusted writer of scope leave an entry in its gobuild
// store.
func fillGoStore(t *testing.T, scope string, e goEntry) {
	t.Helper()
	w := goPlan(t, scope)
	a := openCacheMounts(&w, "")
	_, src := mountAt(t, a, cacheMountRoot+"/gobuild")
	writeEntries(t, src, e)
	a.close()
	if err := cacheDirty.syncOnce(); err != nil {
		t.Fatal(err)
	}
}

// S10: the sealed generations are the view's top lowers, std above mod,
// above the project's store; the upper gets a fresh trim stamp.
func TestSealedViewTakesTheSealedGenerationsAboveTheStore(t *testing.T) {
	useSealed(t)
	calls := fakeViews(t)
	gStd := publishEntries(t, testKey, sealedSeriesStd, "s", newGoEntry("fmt"))
	gMod := publishEntries(t, testKey, sealedSeriesMod, "m", newGoEntry("uuid"))
	fillGoStore(t, "cf-a", newGoEntry("project"))
	plan := readerGoPlan(t, "cf-a", true)
	a := openCacheMounts(&plan, filepath.Join(t.TempDir(), "shim"))
	defer a.close()
	c := callFor(t, *calls, "-gobuild")
	want := []string{
		filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, gStd),
		filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesMod, gMod),
		filepath.Join(cacheRoot, "scopes", "cf-a", "gobuild"),
	}
	if strings.Join(c.lowers, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lowers\n%s\nwant\n%s", strings.Join(c.lowers, "\n"), strings.Join(want, "\n"))
	}
	if !c.opts.stamp {
		t.Fatal("no trim stamp")
	}
	b, err := os.ReadFile(filepath.Join(c.merged, "trim.txt"))
	if err != nil || len(b) < 9 {
		t.Fatalf("trim.txt %q %v", b, err)
	}
	if a.goView == nil || len(a.goView.Lowers) != 3 || !strings.HasPrefix(a.goView.Lowers[0], "sealed:") || a.goView.Lowers[2] != "scope:cf-a" {
		t.Fatalf("view record %+v", a.goView)
	}
	if !sealedHeld(testKey, sealedSeriesStd, gStd) || !sealedHeld(testKey, sealedSeriesMod, gMod) {
		t.Fatal("the view does not hold its generations")
	}
	gomod := callFor(t, *calls, "-gomod")
	if gomod.opts.stamp || len(gomod.lowers) > 1 {
		t.Fatalf("the module cache's view took %+v", gomod)
	}
	a.close()
	if sealedHeld(testKey, sealedSeriesStd, gStd) {
		t.Fatal("still held after release")
	}
}

// A reader whose project has no store yet gets the sealed lowers alone (where
// it got no Go build cache at all before), and makes nothing on the cache
// disk. So does one whose image has no go command: a job that installs Go as
// it runs (actions/setup-go in a runner image) reads them too.
func TestSealedViewWithoutAProjectStore(t *testing.T) {
	useSealed(t)
	calls := fakeViews(t)
	publishEntries(t, testKey, sealedSeriesStd, "s", newGoEntry("fmt"))
	plan := readerGoPlan(t, "cf-new", true)
	a := openCacheMounts(&plan, filepath.Join(t.TempDir(), "shim"))
	if reason, gone := a.skipped["gobuild"]; gone {
		t.Fatalf("gobuild skipped: %s", reason)
	}
	c := callFor(t, *calls, "-gobuild")
	if len(c.lowers) != 1 || !strings.Contains(c.lowers[0], "/sealed/gobuild/") {
		t.Fatalf("lowers %v", c.lowers)
	}
	mountAt(t, a, cacheMountRoot+"/gobuild")
	if _, err := os.Stat(filepath.Join(cacheRoot, ".meta", "cf-new")); !os.IsNotExist(err) {
		t.Fatalf("a reader made the scope's metadata: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheRoot, "scopes", "cf-new")); !os.IsNotExist(err) {
		t.Fatalf("a reader made the scope: %v", err)
	}
	a.close()
	noGo := readerGoPlan(t, "cf-new", false)
	b := openCacheMounts(&noGo, filepath.Join(t.TempDir(), "shim"))
	defer b.close()
	if reason, gone := b.skipped["gobuild"]; gone || b.goView == nil || len(b.goView.Lowers) != 1 || !strings.HasPrefix(b.goView.Lowers[0], "sealed:") {
		t.Fatalf("an image without go (Go installed as the job runs): skipped %q view %+v", reason, b.goView)
	}
	mountAt(t, b, cacheMountRoot+"/gobuild")
}

func TestSealedViewOffIsTheViewOfBefore(t *testing.T) {
	useSealed(t)
	calls := fakeViews(t)
	publishEntries(t, testKey, sealedSeriesStd, "s", newGoEntry("fmt"))
	fillGoStore(t, "cf-a", newGoEntry("project"))
	plan := readerGoPlan(t, "cf-a", true)
	plan.views.sealed = false
	a := openCacheMounts(&plan, filepath.Join(t.TempDir(), "shim"))
	defer a.close()
	c := callFor(t, *calls, "-gobuild")
	if len(c.lowers) != 1 || !strings.HasSuffix(c.lowers[0], "/scopes/cf-a/gobuild") {
		t.Fatalf("lowers %v", c.lowers)
	}
	if a.goView.SealedReason != sealedOff {
		t.Fatalf("reason %q", a.goView.SealedReason)
	}
	if len(a.sealedPins) != 0 {
		t.Fatal("pins taken while off")
	}
}

// S3: the sealed generations are only ever overlay lowers: without overlayfs
// a reader gets its project's store read-only, as before, and no bind of
// anything below sealed/; the generations are not held.
func TestSealedNeverBoundWithoutOverlay(t *testing.T) {
	useSealed(t)
	g := publishEntries(t, testKey, sealedSeriesStd, "s", newGoEntry("fmt"))
	fillGoStore(t, "cf-a", newGoEntry("project"))
	prev := cacheOverlayMount
	cacheOverlayMount = func([]string, string, cacheViewOptions) (string, error) { return "", unix.EPERM }
	t.Cleanup(func() { cacheOverlayMount = prev })
	for _, scope := range []string{"cf-a", "cf-none"} {
		plan := readerGoPlan(t, scope, true)
		a := openCacheMounts(&plan, filepath.Join(t.TempDir(), "shim"))
		for _, m := range a.mounts {
			src, _ := os.Readlink(m.HostPath)
			if strings.Contains(src, "/sealed") {
				t.Fatalf("scope %s: %s bound at %s", scope, src, m.ContainerPath)
			}
		}
		if sealedHeld(testKey, sealedSeriesStd, g) {
			t.Fatalf("scope %s: the generation is held without a view", scope)
		}
		if scope == "cf-a" && a.access["gobuild"] != accessReadOnly {
			t.Fatalf("cf-a: access %v skipped %v", a.access, a.skipped)
		}
		if scope == "cf-none" && a.skipped["gobuild"] != skipNoStore {
			t.Fatalf("cf-none: skipped %v", a.skipped)
		}
		if a.goView == nil || a.goView.SealedReason != sealedNoOverlay {
			t.Fatalf("scope %s: view %+v", scope, a.goView)
		}
		a.close()
	}
}

// A sealed series whose current is broken is left out; the start goes on
// with the project's store.
func TestSealedBrokenSeriesDoesNotFailAStart(t *testing.T) {
	useSealed(t)
	calls := fakeViews(t)
	publishEntries(t, testKey, sealedSeriesStd, "s", newGoEntry("fmt"))
	fillGoStore(t, "cf-a", newGoEntry("project"))
	series := filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd)
	os.Remove(filepath.Join(series, "current"))
	os.Symlink("../../../../escape", filepath.Join(series, "current"))
	plan := readerGoPlan(t, "cf-a", true)
	a := openCacheMounts(&plan, filepath.Join(t.TempDir(), "shim"))
	defer a.close()
	if _, gone := a.skipped["gobuild"]; gone {
		t.Fatalf("skipped %v", a.skipped)
	}
	if c := callFor(t, *calls, "-gobuild"); len(c.lowers) != 1 {
		t.Fatalf("lowers %v", c.lowers)
	}
}

// A trusted writer reads the sealed generations too; what it compiles goes
// into its own store at its exit, except what a sealed generation holds;
// Go's trim of a store entry (a whiteout) removes it from the store.
func TestSealedWriterViewMovesItsEntriesIntoItsStore(t *testing.T) {
	useSealed(t)
	calls := fakeViews(t)
	sealedE := newGoEntry("fmt")
	publishEntries(t, testKey, sealedSeriesStd, "s", sealedE)
	old := newGoEntry("old")
	fillGoStore(t, "cf-w", old)
	w := goPlan(t, "cf-w")
	w.views = cacheViewSettings{sealed: true, trimStamp: true}
	a := openCacheMounts(&w, filepath.Join(t.TempDir(), "shim"))
	c := callFor(t, *calls, "-gobuild")
	if len(c.lowers) != 2 || !strings.HasSuffix(c.lowers[1], "/scopes/cf-w/gobuild") || c.opts.upperDir == "" || c.opts.stamp {
		t.Fatalf("writer view %+v", c)
	}
	if !strings.HasPrefix(c.opts.upperDir, filepath.Join(cacheRoot, ".views")+"/") {
		t.Fatalf("writer upper %s is not on the cache disk", c.opts.upperDir)
	}
	fresh := newGoEntry("fresh")
	writeEntries(t, c.merged, fresh, sealedE)
	// Go trimmed the store's old entry.
	os.MkdirAll(filepath.Join(c.merged, old.output[:2]), 0777)
	if err := unix.Mknod(filepath.Join(c.merged, old.output[:2], old.output+"-d"), unix.S_IFCHR, 0); err != nil {
		t.Skipf("mknod: %v", err)
	}
	v := a.closeGoView(nil)
	if v == nil || !v.Writer || v.Moved == nil || *v.Moved != 2 {
		t.Fatalf("closed view %+v", v)
	}
	a.close()
	store := filepath.Join(cacheRoot, "scopes", "cf-w", "gobuild")
	for _, name := range []string{fresh.action + "-a", fresh.output + "-d"} {
		st, err := os.Stat(filepath.Join(store, name[:2], name))
		if err != nil || st.Mode().Perm() != 0666 {
			t.Fatalf("%s in the store: %v %v", name, st, err)
		}
	}
	if _, err := os.Stat(filepath.Join(store, sealedE.output[:2], sealedE.output+"-d")); !os.IsNotExist(err) {
		t.Fatalf("an entry the sealed store holds was copied into the project's: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store, old.output[:2], old.output+"-d")); !os.IsNotExist(err) {
		t.Fatalf("a trimmed entry stayed: %v", err)
	}
	if _, err := os.Stat(c.opts.upperDir); !os.IsNotExist(err) {
		t.Fatalf("the writer's upper stayed: %v", err)
	}
}

// ---- the seeder ----

const testImageID = "sha256:" + testKey + "fedcba9876543210fedcba9876543210"

// testSeeder is a seeder over a policy file, with no CRI: runner stands in
// for the seed pod.
func testSeeder(t *testing.T, pol string, runner func(spec seedPodSpec) (seedPodResult, error)) (*sealedSeeder, sealedSettings) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "cache-policy.json")
	if err := os.WriteFile(file, []byte(pol), 0644); err != nil {
		t.Fatal(err)
	}
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	s.cachePolicy.path = file
	s.capacity.proc = "/proc"
	q := newSealedSeeder(s)
	q.harvestRoot = filepath.Join(t.TempDir(), "harvest")
	q.needFree = 0
	q.runner = func(_ context.Context, spec seedPodSpec, _ *seedMonitor) (seedPodResult, error) { return runner(spec) }
	q.keys[testKey] = sealedKeyInfo{ref: "docker.io/library/golang@sha256:" + strings.Repeat("ab", 32), imageID: testImageID, goVersion: "go1.27.4"}
	prev := sealedSeed
	sealedSeed = q
	t.Cleanup(func() { sealedSeed = prev })
	return q, s.cachePolicy.get().sealed()
}

const stdPolicy = `{"sealedGo":{"mode":"std","toolchains":["docker.io/library/golang@sha256:abababababababababababababababababababababababababababababababab"],"configs":["cgo1"]}}`

func mountOf(spec seedPodSpec, target string) string {
	for _, m := range spec.mounts {
		if m.container == target {
			return m.host
		}
	}
	return ""
}

// seedWriting is a seed pod that compiles entries into its view.
func seedWriting(entries ...goEntry) func(seedPodSpec) (seedPodResult, error) {
	return func(spec seedPodSpec) (seedPodResult, error) {
		gc := mountOf(spec, "/seed/gocache")
		for _, e := range entries {
			for _, f := range []struct {
				name string
				body []byte
			}{{e.output + "-d", e.body}, {e.action + "-a", e.actionLine()}} {
				os.MkdirAll(filepath.Join(gc, f.name[:2]), 0777)
				if err := os.WriteFile(filepath.Join(gc, f.name[:2], f.name), f.body, 0666); err != nil {
					return seedPodResult{}, err
				}
			}
		}
		b, _ := json.Marshal(seedHelperResult{GoVersion: "go1.27.4", Selected: len(entries), Compiled: len(entries)})
		os.WriteFile(filepath.Join(mountOf(spec, "/seed/out"), "result.json"), b, 0644)
		return seedPodResult{cpuSeconds: 1.5}, nil
	}
}

// testRef is the toolchain stdPolicy pins.
const testRef = "docker.io/library/golang@sha256:abababababababababababababababababababababababababababababababab"

func stdJob(config string) *seedJob {
	return &seedJob{id: seedBatchID("std", config, testKey, "", nil), key: testKey, imageID: testImageID, ref: testRef, kind: "std", config: config, series: sealedSeriesStd}
}

func TestSealedSeedPublishesABatch(t *testing.T) {
	useSealed(t)
	fakeViews(t)
	e := newGoEntry("fmt")
	q, set := testSeeder(t, stdPolicy, seedWriting(e))
	j := stdJob("cgo1")
	q.execute(context.Background(), j, set)
	b := loadSealedState(testKey).Batches[j.id]
	if b == nil || b.Status != "published" || b.Files != 2 || b.Gen != "gen-000001" || b.Reason != "go1.27.4" {
		t.Fatalf("batch %+v", b)
	}
	pin, ok, err := pinSealedCurrent(testKey, sealedSeriesStd)
	if !ok || err != nil {
		t.Fatalf("no current: %v", err)
	}
	defer pin.release()
	if _, ok := statInLower(pin.dir, e.output[:2], e.output+"-d"); !ok {
		t.Fatal("entry not published")
	}
	entries, _ := os.ReadDir(sealedRoot())
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), ".staging-") {
			t.Fatalf("staging %s left", en.Name())
		}
	}
	// A std batch published is not queued again.
	q.queueStd(set)
	if len(q.queue) != 0 {
		t.Fatalf("queue %v", q.queue)
	}
	// S4: the seed never entered the Docker API's container table, so no
	// Docker call can find it.
	if len(q.engine.containers) != 0 {
		t.Fatalf("the seed is in the Docker table: %v", q.engine.containers)
	}
}

// A warm reader's upper (its own packages, its test link's inputs) is looked
// at once, within a bound, and never takes a scan slot; one too large for the
// look goes to the full scan.
func TestSealedFirstLookAtAReadersUpper(t *testing.T) {
	needRoot(t)
	upper := t.TempDir()
	requires := []modRequire{{Path: "github.com/google/uuid", Version: "v1.6.0"}}
	own := "!<arch>\nexample.com/phasea/main.go"
	writeEntries(t, upper, goEntry{action: hexOf("main"), output: hexOf(own), body: []byte(own)})
	if pkgs, complete := seedPackagesFirstLook(upper, requires); !complete || len(pkgs) != 0 {
		t.Fatalf("warm upper: %v %v", pkgs, complete)
	}
	big := make([]byte, seedFirstLookBytes+1)
	copy(big, "!<arch>\ngithub.com/google/uuid@v1.6.0/dce.go")
	writeEntries(t, upper, goEntry{action: hexOf("big"), output: hexOf(string(big)), body: big})
	if _, complete := seedPackagesFirstLook(upper, requires); complete {
		t.Fatal("an upper past the bound was looked at in full")
	}
	if pkgs := seedPackagesFromUpper(upper, requires, 1<<30); strings.Join(pkgs, ",") != "github.com/google/uuid" {
		t.Fatalf("full scan %v", pkgs)
	}
}

// A failed seed never touches current, and a start meanwhile reads the
// generation that was current.
func TestSealedSeedFailureLeavesCurrentAndStartsAlone(t *testing.T) {
	useSealed(t)
	calls := fakeViews(t)
	g1 := publishEntries(t, testKey, sealedSeriesStd, "first", newGoEntry("fmt"))
	release := make(chan struct{})
	started := make(chan struct{})
	q, set := testSeeder(t, stdPolicy, func(spec seedPodSpec) (seedPodResult, error) {
		close(started)
		<-release
		gc := mountOf(spec, "/seed/gocache")
		os.MkdirAll(filepath.Join(gc, "ab"), 0777)
		os.Symlink("/etc/shadow", filepath.Join(gc, "ab", strings.Repeat("ab", 32)+"-d"))
		return seedPodResult{}, nil
	})
	j := stdJob("cgo0")
	done := make(chan struct{})
	go func() { q.execute(context.Background(), j, set); close(done) }()
	select {
	case <-started:
	case <-done:
		t.Fatalf("the seed ended before its pod ran: %+v", loadSealedState(testKey).Batches[j.id])
	}
	plan := readerGoPlan(t, "cf-x", true)
	a := openCacheMounts(&plan, filepath.Join(t.TempDir(), "shim"))
	if _, gone := a.skipped["gobuild"]; gone {
		t.Fatalf("a start during a seed lost its Go cache: %v", a.skipped)
	}
	if c := callFor(t, *calls, "cf-x-gobuild"); len(c.lowers) != 1 || !strings.HasSuffix(c.lowers[0], g1) {
		t.Fatalf("lowers during the seed %v", c.lowers)
	}
	a.close()
	close(release)
	<-done
	if cur, _ := os.Readlink(filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, "current")); cur != g1 {
		t.Fatalf("current %q after a refused seed", cur)
	}
	b := loadSealedState(testKey).Batches[j.id]
	if b == nil || b.Status != "failed" || !b.Deterministic || b.FailedUntil < time.Now().Add(23*time.Hour).Unix() {
		t.Fatalf("refused batch %+v", b)
	}
	if !strings.Contains(b.Reason, "symlink") {
		t.Fatalf("reason %q", b.Reason)
	}
}

// Transient failures come back with backoff, deterministic ones a day later;
// a seed stopped at a limit publishes what it built and is tried again.
func TestSealedSeedFailureClasses(t *testing.T) {
	useSealed(t)
	fakeViews(t)
	e := newGoEntry("partial")
	var mode string
	q, set := testSeeder(t, stdPolicy, func(spec seedPodSpec) (seedPodResult, error) {
		switch mode {
		case "pod":
			return seedPodResult{}, errors.New("RunPodSandbox: boom")
		case "frozen":
			return seedPodResult{killed: "frozen-out", frozenSeconds: 3600}, nil
		case "cpu":
			res, _ := seedWriting(e)(spec)
			res.killed = "cpu"
			return res, nil
		}
		return seedPodResult{}, nil
	})
	j := stdJob("cgo1")
	for _, c := range []struct {
		mode          string
		status        string
		deterministic bool
		requeued      bool
	}{
		{"pod", "failed", false, true},
		{"frozen", "failed", false, true},
		{"cpu", "published", false, true},
	} {
		mode = c.mode
		q.queue = nil
		q.execute(context.Background(), j, set)
		b := loadSealedState(testKey).Batches[j.id]
		if b.Status != c.status || b.Deterministic != c.deterministic || b.FailedUntil <= time.Now().Unix() {
			t.Fatalf("%s: %+v", c.mode, b)
		}
		if (len(q.queue) == 1) != c.requeued {
			t.Fatalf("%s: queue %d", c.mode, len(q.queue))
		}
	}
	if got := seedBackoff(1); got != seedBackoffBase {
		t.Fatalf("backoff 1 %v", got)
	}
	if got := seedBackoff(30); got != seedBackoffMax {
		t.Fatalf("backoff 30 %v", got)
	}
}

// S4: the seed pod has no way in or out but what the engine gives it.
func TestSealedSeedPodConfiguration(t *testing.T) {
	useSealed(t)
	staging := filepath.Join(sealedRoot(), ".staging-cfg")
	for _, d := range []string{"in", "out", "gomod", "log"} {
		os.MkdirAll(filepath.Join(staging, d), 0777)
	}
	view := openDir(t, staging)
	set := cachePolicy{SealedGo: &sealedGoPolicy{Mode: sealedModeModules}}.sealed()
	for _, kind := range []string{"std", "modules"} {
		j := &seedJob{kind: kind, imageID: testImageID, key: testKey}
		spec, closeSpec, err := seedPodSpecFor(j, set, staging, view, "http://10.42.0.1:7677/go")
		if err != nil {
			t.Fatal(err)
		}
		var targets []string
		for _, m := range spec.mounts {
			targets = append(targets, fmt.Sprintf("%s:%v", m.container, m.readonly))
			if !strings.HasPrefix(m.host, "/proc/") {
				t.Fatalf("%s: mount source %s is a path", kind, m.host)
			}
		}
		sort.Strings(targets)
		want := "/seed/bin/micropod-seed:true,/seed/gocache:false,/seed/in:true,/seed/out:false"
		if kind == "modules" {
			want = "/go/pkg/mod:false," + want
		}
		if strings.Join(targets, ",") != want {
			t.Fatalf("%s mounts %s", kind, strings.Join(targets, ","))
		}
		if (spec.relayBase != "") != (kind == "modules") {
			t.Fatalf("%s relay %q", kind, spec.relayBase)
		}
		cfg, pod := seedContainerConfig(spec, "0123456789abcdef0123456789abcdef")
		sc := cfg.Linux.SecurityContext
		switch {
		case cfg.Image.Image != testImageID:
			t.Fatalf("image %s", cfg.Image.Image)
		case sc.RunAsUser.GetValue() != seedUID || sc.RunAsGroup.GetValue() != seedUID:
			t.Fatalf("user %v", sc.RunAsUser)
		case !sc.ReadonlyRootfs || !sc.NoNewPrivs || sc.Privileged:
			t.Fatalf("security %+v", sc)
		case len(sc.Capabilities.AddCapabilities) != 0 || strings.Join(sc.Capabilities.DropCapabilities, ",") != "ALL":
			t.Fatalf("capabilities %+v", sc.Capabilities)
		case sc.Seccomp.GetProfileType() != cri.SecurityProfile_RuntimeDefault:
			t.Fatalf("seccomp %+v", sc.Seccomp)
		case cfg.Linux.Resources.CpuShares != 2 || cfg.Linux.Resources.MemoryLimitInBytes != seedMemoryBytes || cfg.Linux.Resources.Unified["pids.max"] != "4096":
			t.Fatalf("resources %+v", cfg.Linux.Resources)
		case strings.Join(cfg.Command, " ") != seedHelperPath+" seed-helper run":
			t.Fatalf("command %v", cfg.Command)
		case pod.Metadata.Namespace != "micropod-ci" || pod.Labels[owner] == "":
			t.Fatalf("pod %+v", pod.Metadata)
		}
		for _, kv := range cfg.Envs {
			if strings.HasPrefix(kv.Key, "GOFLAGS") || strings.HasPrefix(kv.Key, "GOPROXY") {
				t.Fatalf("the pod's own environment sets %s (the helper decides)", kv.Key)
			}
		}
		closeSpec()
	}
}

// S5: the toolchain is named by digest, resolved to the local image that
// carries that digest, and held against removal.
type pinImages struct {
	cri.ImageServiceClient
	images  map[string]*cri.Image
	pulled  []string
	offline bool
}

func (p *pinImages) ImageStatus(_ context.Context, req *cri.ImageStatusRequest, _ ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	return &cri.ImageStatusResponse{Image: p.images[req.GetImage().GetImage()]}, nil
}

func (p *pinImages) PullImage(_ context.Context, req *cri.PullImageRequest, _ ...grpc.CallOption) (*cri.PullImageResponse, error) {
	p.pulled = append(p.pulled, req.GetImage().GetImage())
	if p.offline {
		return nil, status.Error(codes.Unavailable, "offline")
	}
	// A pull that succeeds and still leaves an image without the digest
	// (the registry or the store answered with another one).
	return &cri.PullImageResponse{ImageRef: p.images[req.GetImage().GetImage()].GetId()}, nil
}

type pinStore struct {
	updated []*images.UpdateImageRequest
	// forged names a record whose target is not its own digest: what a job's
	// docker load can write under imageNames shared (ctr's import takes an
	// archive's io.containerd.image.name as it is).
	forged map[string]string
}

func (p *pinStore) Create(context.Context, *images.CreateImageRequest, ...grpc.CallOption) (*images.CreateImageResponse, error) {
	return nil, errors.New("unused")
}
func (p *pinStore) Update(_ context.Context, r *images.UpdateImageRequest, _ ...grpc.CallOption) (*images.UpdateImageResponse, error) {
	// containerd decodes the whole record before the mask: no target panics it.
	if r.GetImage().GetTarget() == nil {
		return nil, errors.New("update without a target")
	}
	p.updated = append(p.updated, r)
	return &images.UpdateImageResponse{}, nil
}
func (p *pinStore) Get(_ context.Context, r *images.GetImageRequest, _ ...grpc.CallOption) (*images.GetImageResponse, error) {
	// CRI's pull by digest names its record repo@<digest> and points it at that digest.
	target := "sha256:" + strings.Repeat("cd", 32)
	if _, d, ok := strings.Cut(r.Name, "@"); ok {
		target = d
	}
	if f, ok := p.forged[r.Name]; ok {
		target = f
	}
	return &images.GetImageResponse{Image: &images.Image{Name: r.Name, Labels: map[string]string{}, Target: &types.Descriptor{Digest: target, MediaType: "application/vnd.oci.image.index.v1+json"}}}, nil
}
func (p *pinStore) List(context.Context, *images.ListImagesRequest, ...grpc.CallOption) (*images.ListImagesResponse, error) {
	return nil, errors.New("unused")
}
func (p *pinStore) Delete(context.Context, *images.DeleteImageRequest, ...grpc.CallOption) (*emptypb.Empty, error) {
	return nil, errors.New("unused")
}

func TestSealedToolchainIsResolvedByDigestAndHeld(t *testing.T) {
	ref := "docker.io/library/golang@sha256:" + strings.Repeat("ab", 32)
	for _, bad := range []string{"golang:1", "docker.io/library/golang:1@sha256:" + strings.Repeat("ab", 32), "golang@sha256:abc", "golang@md5:" + strings.Repeat("ab", 16)} {
		if _, err := sealedToolchainRef(bad); err == nil {
			t.Errorf("toolchain %q accepted", bad)
		}
	}
	if got, err := sealedToolchainRef("golang@sha256:" + strings.Repeat("ab", 32)); err != nil || got != ref {
		t.Fatalf("normalized %q %v", got, err)
	}
	// golang:1 retagged to another image: the digest still resolves to the
	// image that carries it, or to nothing.
	imgs := &pinImages{images: map[string]*cri.Image{
		ref: {Id: "sha256:" + strings.Repeat("ee", 32), RepoDigests: []string{"docker.io/library/golang@sha256:" + strings.Repeat("cd", 32)}},
	}}
	store := &pinStore{}
	n := node{images: imgs, imageStore: store}
	if _, err := n.resolvePinnedToolchain(context.Background(), ref, true); err == nil {
		t.Fatal("an image without the pinned digest was taken after a pull")
	}
	imgs.offline = true
	if _, err := n.resolvePinnedToolchain(context.Background(), ref, true); err == nil {
		t.Fatal("an image without the pinned digest was taken while the registry was down")
	}
	if _, err := n.resolvePinnedToolchain(context.Background(), ref, false); err == nil {
		t.Fatal("an image without the pinned digest was taken without a pull")
	}
	imgs.offline = false
	imgs.images[ref] = &cri.Image{Id: testImageID, RepoDigests: []string{ref}}
	id, err := n.resolvePinnedToolchain(context.Background(), ref, true)
	if err != nil || id != testImageID {
		t.Fatalf("resolved %q %v", id, err)
	}
	if len(store.updated) != 1 || store.updated[0].Image.Labels["io.cri-containerd.pinned"] != "pinned" || store.updated[0].Image.Name != ref {
		t.Fatalf("hold %+v", store.updated)
	}
	// The record of the pinned name pointed at other content (a job's load of
	// an archive whose io.containerd.image.name is the pinned reference,
	// under imageNames shared): the pin means the digest's content, so the
	// toolchain is refused and nothing is held.
	store.forged = map[string]string{ref: "sha256:" + strings.Repeat("ef", 32)}
	store.updated = nil
	if id, err := n.resolvePinnedToolchain(context.Background(), ref, true); err == nil || id != "" || len(store.updated) != 0 {
		t.Fatalf("a record of the pinned name pointing at other content resolved %q (%v), held %d", id, err, len(store.updated))
	}
}

// ---- limits ----

func fakeCgroup(t *testing.T, cpuSeconds float64) string {
	t.Helper()
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "cpu.stat"), []byte(fmt.Sprintf("usage_usec %d\nuser_usec 0\n", int64(cpuSeconds*1e6))), 0644)
	os.WriteFile(filepath.Join(d, "cgroup.freeze"), []byte("0"), 0644)
	return d
}

func TestSealedMonitorFreezesAndCountsOnlyRunningTime(t *testing.T) {
	cg := fakeCgroup(t, 0)
	var busy atomicBool
	busy.set(true)
	m := &seedMonitor{interval: 5 * time.Millisecond, maxCPU: 100, maxRunning: 150 * time.Millisecond, maxElapsed: time.Hour, thaw: 20 * time.Millisecond,
		busy: func(float64) bool { return busy.get() }, quiet: func() bool { return !busy.get() }}
	done := make(chan struct{})
	killed := make(chan struct{}, 1)
	var why string
	var running float64
	finished := make(chan struct{})
	go func() {
		why, _, _, running = m.watch(cg, done, func() { killed <- struct{}{} }, func() string { return "" })
		close(finished)
	}()
	time.Sleep(300 * time.Millisecond)
	if b, _ := os.ReadFile(filepath.Join(cg, "cgroup.freeze")); string(b) != "1" {
		t.Fatalf("not frozen while busy: %q", b)
	}
	select {
	case <-killed:
		t.Fatal("killed for wall time while frozen")
	default:
	}
	busy.set(false)
	select {
	case <-killed:
	case <-time.After(2 * time.Second):
		t.Fatal("not stopped at the running limit")
	}
	close(done)
	<-finished
	if why != "wall" || running < 0.1 || running > 0.5 {
		t.Fatalf("killed %q after %.2f s running", why, running)
	}
	if b, _ := os.ReadFile(filepath.Join(cg, "cgroup.freeze")); string(b) != "0" {
		t.Fatalf("left frozen: %q", b)
	}
}

type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (a *atomicBool) set(v bool) { a.mu.Lock(); a.v = v; a.mu.Unlock() }
func (a *atomicBool) get() bool  { a.mu.Lock(); defer a.mu.Unlock(); return a.v }

func TestSealedMonitorStopsAtTheCPULimitAndWhenFrozenOut(t *testing.T) {
	for _, c := range []struct {
		cpu  float64
		busy bool
		want string
	}{{20, false, "cpu"}, {0, true, "frozen-out"}} {
		cg := fakeCgroup(t, c.cpu)
		m := &seedMonitor{interval: 5 * time.Millisecond, maxCPU: 10, maxRunning: time.Hour, maxElapsed: 100 * time.Millisecond, thaw: time.Hour,
			busy: func(float64) bool { return c.busy }, quiet: func() bool { return false }}
		done := make(chan struct{})
		stopped := make(chan struct{}, 1)
		var why string
		fin := make(chan struct{})
		go func() {
			why, _, _, _ = m.watch(cg, done, func() { stopped <- struct{}{} }, func() string { return "" })
			close(fin)
		}()
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: not stopped", c.want)
		}
		close(done)
		<-fin
		if why != c.want {
			t.Fatalf("killed %q, want %q", why, c.want)
		}
	}
}

// Modules batches: std first, then the scope that seeded least recently,
// each scope within its hourly budget and all within the machine's.
func TestSealedQueueOrderAndHourlyBudgets(t *testing.T) {
	useSealed(t)
	q, _ := testSeeder(t, stdPolicy, nil)
	saveSealedState(testKey, sealedKeyState{Batches: map[string]*sealedBatch{
		seedBatchID("std", "cgo1", testKey, "", nil): {Kind: "std", Status: "published"},
	}})
	set := cachePolicy{GoProxy: "http://proxy/go", ProxyUntrusted: true, SealedGo: &sealedGoPolicy{Mode: sealedModeModules, Toolchains: []string{"x"}, SeedsPerHour: 3, SeedsPerScopeHour: 1}}.sealed()
	mod := func(scope, id string) *seedJob {
		return &seedJob{id: id, key: testKey, kind: "modules", config: "cgo1", scope: scope, series: sealedSeriesMod}
	}
	q.enqueue(mod("a", "a1"))
	q.enqueue(mod("a", "a2"))
	q.enqueue(mod("b", "b1"))
	q.enqueue(stdJob("cgo0"))
	if j := q.peek(set); j == nil || j.kind != "std" {
		t.Fatalf("first %+v", j)
	}
	q.take(q.peek(set))
	q.running = nil
	q.completed = []seedDone{{at: time.Now().Add(-10 * time.Minute), scope: "a"}}
	if j := q.peek(set); j == nil || j.scope != "b" {
		t.Fatalf("next %+v (scope a is at its hourly budget)", j)
	}
	q.completed = append(q.completed, seedDone{time.Now(), "b"}, seedDone{time.Now(), "c"})
	if j := q.peek(set); j != nil {
		t.Fatalf("over the machine's hourly budget: %+v", j)
	}
	q.completed = []seedDone{{at: time.Now().Add(-2 * time.Hour), scope: "a"}}
	if j := q.peek(set); j == nil || j.scope != "b" {
		t.Fatalf("round robin: %+v", j)
	}
	// A batch of a toolchain the policy stopped pinning never runs.
	q.mu.Lock()
	q.keys = map[string]sealedKeyInfo{}
	q.mu.Unlock()
	if j := q.peek(set); j != nil {
		t.Fatalf("a batch of an unpinned toolchain: %+v", j)
	}
	q.mu.Lock()
	q.keys[testKey] = sealedKeyInfo{imageID: testImageID}
	q.mu.Unlock()
	off := cachePolicy{SealedGo: &sealedGoPolicy{Mode: sealedModeModules, Toolchains: []string{"x"}}}.sealed()
	if off.modulesWhyNot != harvestNoGoProxy {
		t.Fatalf("modules without a proxy: %q", off.modulesWhyNot)
	}
	if j := q.peek(off); j != nil {
		t.Fatalf("modules batch run without a proxy: %+v", j)
	}
	noUntrusted := cachePolicy{GoProxy: "http://proxy/go", SealedGo: &sealedGoPolicy{Mode: sealedModeModules, Toolchains: []string{"x"}}}.sealed()
	if noUntrusted.modulesWhyNot != harvestProxyUntrustedOff {
		t.Fatalf("modules without proxyUntrusted: %q", noUntrusted.modulesWhyNot)
	}
}

// Eviction: the asking scope's own least recently used batches first, then
// anyone's; bytes a view holds in an older generation count.
func TestSealedEvictionOrder(t *testing.T) {
	useSealed(t)
	q, _ := testSeeder(t, stdPolicy, nil)
	now := time.Now().Unix()
	saveSealedState(testKey, sealedKeyState{Batches: map[string]*sealedBatch{
		"a-old":  {Kind: "modules", Status: "published", Scope: "a", Bytes: 400 << 20, LastUsed: now - 900},
		"a-new":  {Kind: "modules", Status: "published", Scope: "a", Bytes: 400 << 20, LastUsed: now - 10},
		"b-old":  {Kind: "modules", Status: "published", Scope: "b", Bytes: 300 << 20, LastUsed: now - 5000},
		"b-used": {Kind: "modules", Status: "published", Scope: "b", Bytes: 300 << 20, LastUsed: now - 6000},
	}})
	// b-used was used just now by a reader (its stamp is newer than state's).
	q.lastUse[testKey] = map[string]int64{"b-used": now}
	set := cachePolicy{SealedGo: &sealedGoPolicy{Mode: sealedModeModules, MaxBytes: 1 << 30, ScopeQuotaBytes: 1 << 30}}.sealed()
	j := &seedJob{id: "new", key: testKey, kind: "modules", scope: "a"}
	got, err := q.evictionsFor(j, 300<<20, set)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "a-old" {
		t.Fatalf("scope quota evicted %v, want a-old", got)
	}
	set.scopeQuotaBytes = 2 << 30
	got, err = q.evictionsFor(j, 300<<20, set)
	if err != nil {
		t.Fatal(err)
	}
	// No generation is on disk in this test, so only the manifest-less
	// state counts: nothing is current, nothing needs to go.
	if len(got) != 0 {
		t.Fatalf("evicted %v with room", got)
	}
	if _, err := q.evictionsFor(j, 3<<30, set); err == nil {
		t.Fatal("a batch over the scope quota was accepted")
	}
}

// ---- a reader's exit ----

func TestSealedReaderExitStampsUseAndHarvestsOnlyMisses(t *testing.T) {
	useSealed(t)
	q, _ := testSeeder(t, `{"goProxy":"http://127.0.0.1:1/go","proxyUntrusted":true,"sealedGo":{"mode":"modules","toolchains":["docker.io/library/golang@sha256:abababababababababababababababababababababababababababababababab"]}}`, nil)
	q.cacheOnly.ok, q.cacheOnly.at = true, time.Now()
	ws := t.TempDir()
	q.engine.workspace = ws
	proj := filepath.Join(ws, "proj")
	os.MkdirAll(proj, 0755)
	os.WriteFile(filepath.Join(proj, "go.mod"), []byte("module example.com/p\n\ngo 1.26.0\n\nrequire github.com/google/uuid v1.6.0\n"), 0644)
	gm, _ := parseHarvestGoMod([]byte("module example.com/p\n\ngo 1.26.0\n\nrequire github.com/google/uuid v1.6.0\n"), "")
	saveSealedState(testKey, sealedKeyState{Batches: map[string]*sealedBatch{"m1": {Kind: "modules", Status: "published", RequireDigest: gm.digest, Modules: []string{"github.com/google/uuid@v1.6.0"}}}})
	c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("c", 64), ImageID: testImageID,
		Config: dockerConfig{WorkingDir: "/workspace", HostConfig: dockerHost{Binds: []string{proj + ":/workspace"}}},
		Cache:  &cachePlan{Scope: "cf-p", GoImage: true}}}
	held := startHeld(t, q.engine, c)
	upper := filepath.Join(t.TempDir(), "upper")
	os.MkdirAll(upper, 0777)
	// What a reader that compiled uuid itself leaves.
	body := "!<arch>\ngithub.com/google/uuid@v1.6.0/dce.go"
	writeEntries(t, upper, goEntry{action: hexOf("uuid"), output: hexOf(body), body: []byte(body)})
	few := uint64(20)
	v := &goViewState{Lowers: []string{"sealed:" + testKey[:12] + "/std@gen-000001"}, UpperEntries: &few, upper: upper}
	if got := q.readerExit(c, held, v); got != harvestBelowThreshold {
		t.Fatalf("warm reader: %s", got)
	}
	if q.lastUse[testKey]["m1"] == 0 {
		t.Fatal("a warm reader did not stamp the batch its go.mod matches")
	}
	many := uint64(400)
	v.UpperEntries = &many
	q.pending = seedPendingHarvests
	if got := q.readerExit(c, held, v); got != harvestBusy {
		t.Fatalf("with no scan slot: %s", got)
	}
	q.pending = 0
	c.Config.Env = []string{"GOPRIVATE=corp.example"}
	if got := q.readerExit(c, held, v); got != harvestEnvPrivate {
		t.Fatalf("GOPRIVATE: %s", got)
	}
	c.Config.Env = nil
	other := &dockerContainer{dockerRecord: c.dockerRecord}
	other.ImageID = "sha256:" + strings.Repeat("9", 64)
	if got := q.readerExit(other, held, v); got != harvestNotPinned {
		t.Fatalf("another image: %s", got)
	}
	if got := q.readerExit(c, held, v); got != harvestQueued {
		t.Fatalf("a miss: %s", got)
	}
	if _, err := os.Stat(upper); !os.IsNotExist(err) {
		t.Fatalf("the upper was not taken for the scan: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		q.mu.Lock()
		p := q.pending
		q.mu.Unlock()
		if p == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if entries, _ := os.ReadDir(q.harvestRoot); len(entries) != 0 {
		t.Fatalf("scan left %d uppers", len(entries))
	}
}

// ---- go.mod ----

func TestSealedGoModRefusals(t *testing.T) {
	ok := "module example.com/p\n\ngo 1.26.0\n\nrequire (\n\tgithub.com/google/uuid v1.6.0\n\tgolang.org/x/sync v0.25.0 // indirect\n)\n"
	gm, why := parseHarvestGoMod([]byte(ok), "go1.27.4")
	if why != "" || len(gm.requires) != 2 || gm.goDirective != "1.26.0" || gm.digest == "" {
		t.Fatalf("accepted %+v %q", gm, why)
	}
	many := "module x\n\ngo 1.22\n\nrequire (\n"
	for i := 0; i <= seedMaxRequires; i++ {
		many += fmt.Sprintf("\texample.com/m%d v1.0.0\n", i)
	}
	many += ")\n"
	for name, c := range map[string]struct{ mod, want string }{
		"replace":      {ok + "replace github.com/google/uuid => ./evil\n", "refused-replace"},
		"exclude":      {ok + "exclude github.com/google/uuid v1.5.0\n", "refused-exclude"},
		"dash path":    {"module x\n\ngo 1.22\n\nrequire -compiled v1.0.0\n", "refused-"},
		"flag path":    {"module x\n\ngo 1.22\n\nrequire -toolexec=/tmp/x v1.0.0\n", "refused-"},
		"spaces":       {"module x\n\ngo 1.22\n\nrequire \"a b/c\" v1.0.0\n", "refused-"},
		"no version":   {"module x\n\ngo 1.22\n\nrequire example.com/m latest\n", "refused-"},
		"too new":      {"module x\n\ngo 1.99\n", "refused-go-newer-than-toolchain"},
		"bad go":       {"module x\n\ngo banana\n", "refused-"},
		"no go":        {"module x\n", "refused-go-directive"},
		"too many":     {many, "refused-requires"},
		"too large":    {ok + strings.Repeat("// pad\n", seedGoModLimit/7+1), "refused-size"},
		"unknown verb": {ok + "frobnicate x\n", "refused-parse"},
	} {
		if _, why := parseHarvestGoMod([]byte(c.mod), "go1.27.4"); !strings.HasPrefix(why, c.want) {
			t.Errorf("%s: %q, want %q", name, why, c.want)
		}
	}
}

func TestSealedReaderGoModIsReadBeneathItsMountOnly(t *testing.T) {
	needRoot(t)
	ws := t.TempDir()
	s := &dockerEngine{workspace: ws}
	proj := filepath.Join(ws, "proj")
	os.MkdirAll(filepath.Join(proj, "sub"), 0755)
	secret := filepath.Join(ws, "other", "go.mod")
	os.MkdirAll(filepath.Dir(secret), 0755)
	os.WriteFile(secret, []byte("module other\n\ngo 1.22\n"), 0644)
	c := &dockerContainer{dockerRecord: dockerRecord{Config: dockerConfig{WorkingDir: "/w/sub", HostConfig: dockerHost{Binds: []string{proj + ":/w"}}}}}
	held := startHeld(t, s, c)
	read := func() string {
		b, why := s.readerGoMod(c, held)
		if why != "" {
			return why
		}
		return string(b)
	}
	if got := read(); got != harvestNoGoMod {
		t.Fatalf("empty project: %q", got)
	}
	// A symlink out of the mount is never followed, as the last component
	// or on the way.
	os.Symlink(secret, filepath.Join(proj, "sub", "go.mod"))
	if got := read(); got != harvestNoGoMod {
		t.Fatalf("followed a symlink: %q", got)
	}
	os.Remove(filepath.Join(proj, "sub", "go.mod"))
	os.Symlink(filepath.Dir(secret), filepath.Join(proj, "away"))
	c.Config.WorkingDir = "/w/away"
	if got := read(); got != harvestNoGoMod {
		t.Fatalf("followed a directory symlink out of the mount: %q", got)
	}
	c.Config.WorkingDir = "/w/sub"
	os.Remove(filepath.Join(proj, "away"))
	// A FIFO does not block the exit.
	unix.Mkfifo(filepath.Join(proj, "sub", "go.mod"), 0666)
	done := make(chan string, 1)
	go func() { done <- read() }()
	select {
	case got := <-done:
		if got != harvestNoGoMod {
			t.Fatalf("fifo: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked on a FIFO")
	}
	os.Remove(filepath.Join(proj, "sub", "go.mod"))
	os.WriteFile(filepath.Join(proj, "sub", "go.mod"), make([]byte, seedGoModLimit+1), 0644)
	if got := read(); got != harvestNoGoMod {
		t.Fatalf("oversized: %q", got)
	}
	os.WriteFile(filepath.Join(proj, "sub", "go.mod"), []byte("module mine\n"), 0644)
	if got := read(); got != "module mine\n" {
		t.Fatalf("working directory's: %q", got)
	}
	os.WriteFile(filepath.Join(proj, "sub", "go.work"), []byte("go 1.22\n"), 0644)
	if got := read(); got != harvestRefused+"go-work" {
		t.Fatalf("go.work: %q", got)
	}
	os.Remove(filepath.Join(proj, "sub", "go.work"))
	c.Config.Env = []string{"GOWORK=/w/go.work"}
	if got := read(); got != harvestRefused+"go-work" {
		t.Fatalf("GOWORK: %q", got)
	}
}

// ---- the package list from a reader's upper (S11: no project code) ----

func TestSealedPackagesFromAReadersUpper(t *testing.T) {
	needRoot(t)
	upper := t.TempDir()
	requires := []modRequire{{Path: "github.com/google/uuid", Version: "v1.6.0"}, {Path: "github.com/BurntSushi/toml", Version: "v1.4.0"}, {Path: "golang.org/x/sync", Version: "v0.25.0"}}
	archive := func(name string, parts ...string) {
		body := "!<arch>\n__.PKGDEF\x00" + strings.Join(parts, "")
		e := goEntry{action: hexOf(name), output: hexOf(body), body: []byte(body)}
		writeEntries(t, upper, e)
	}
	// As the compiler's string tables hold them: run together.
	archive("uuid", "github.com/google/uuid@v1.6.0/dce.gobuiltinbyteString", "xgithub.com/google/uuid@v1.6.0/hash.go")
	archive("toml", "\x07github.com/BurntSushi/toml@v1.4.0/internal/tz.go\x00")
	archive("errgroup", "golang.org/x/sync@v0.25.0/errgroup/errgroup.goFOO")
	archive("wrong version", "golang.org/x/sync@v0.24.0/semaphore/semaphore.go")
	archive("main module", "example.com/phasea/main.go", "example.com/phasea@v0.0.0/x/y.go")
	archive("std", "fmt/print.go", "internal/poll/fd.go")
	// Not an archive: never read.
	os.WriteFile(filepath.Join(upper, "ab", strings.Repeat("ab", 32)+"-d"), []byte("golang.org/x/sync@v0.25.0/singleflight/x.go"), 0666)
	got := seedPackagesFromUpper(upper, requires, 1<<30)
	want := []string{"github.com/BurntSushi/toml/internal", "github.com/google/uuid", "golang.org/x/sync/errgroup"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("packages %v, want %v", got, want)
	}
	if got := seedPackagesFromUpper(upper, requires, 1); len(got) > 1 {
		t.Fatalf("read past its budget: %v", got)
	}
}

// ---- the relay ----

// fakeDepproxy answers as Cuttlefish's depproxy does
// (internal/runner/depproxy/cacheonly.go, server.go): /cache-only/healthz
// with X-Cuttle-Depproxy-Cache-Only: go, /cache-only/go/<request> from the
// store or 404 naming go, never an upstream; /go/<request> from the store or,
// for anything it lacks, from the upstream (counted). Without the mode
// (cacheOnly false) it routes /go/ only, and answers 404 for any other path.
type fakeDepproxy struct {
	mu        sync.Mutex
	held      map[string]string // path below /go/ -> body
	upstream  map[string]string // what the upstream would answer
	cacheOnly bool
	requests  []string
	fetched   []string // requests that reached the upstream
}

func (f *fakeDepproxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	p := r.URL.Path
	switch {
	case f.cacheOnly && p == "/cache-only/healthz":
		w.Header().Set("X-Cuttle-Depproxy-Cache-Only", "go")
		w.Write([]byte(`{"cacheOnly":["go"],"goPath":"/cache-only/go/"}`))
	case f.cacheOnly && strings.HasPrefix(p, "/cache-only/go/"):
		if body, ok := f.held[strings.TrimPrefix(p, "/cache-only/go/")]; ok {
			w.Write([]byte(body))
			return
		}
		w.Header().Set("X-Cuttle-Depproxy-Cache-Only", "go")
		http.Error(w, "not in the store", http.StatusNotFound)
	case strings.HasPrefix(p, "/go/"):
		rest := strings.TrimPrefix(p, "/go/")
		if body, ok := f.held[rest]; ok {
			w.Write([]byte(body))
			return
		}
		f.fetched = append(f.fetched, rest)
		if body, ok := f.upstream[rest]; ok {
			w.Write([]byte(body))
			return
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func TestSealedRelayForwardsOnlyCachedPublicModules(t *testing.T) {
	dp := &fakeDepproxy{cacheOnly: true, held: map[string]string{
		"github.com/google/uuid/@v/v1.6.0.mod":                      "module github.com/google/uuid\n",
		"github.com/google/uuid/@v/v1.6.0.zip":                      strings.Repeat("z", 100),
		"sumdb/sum.golang.org/supported":                            "",
		"sumdb/sum.golang.org/lookup/github.com/google/uuid@v1.6.0": "lookup",
	}, upstream: map[string]string{
		// What the ordinary path would fetch: a seed must never get it.
		"corp.example/secret/@v/v1.0.0.mod": "module corp.example/secret\n",
	}}
	srv := httptest.NewServer(dp)
	defer srv.Close()
	// The policy's goProxy, as the rig's is (http://10.42.0.1:7677/go).
	goProxy := srv.URL + "/go"
	base, root, ok := cacheOnlyGoBase(goProxy)
	if !ok || base != srv.URL+"/cache-only/go" || root != srv.URL {
		t.Fatalf("cache-only base of %s: %q %q %v", goProxy, base, root, ok)
	}
	for in, want := range map[string]string{
		"http://10.42.0.1:7677/go/": "http://10.42.0.1:7677/cache-only/go",
		"http://h:1/t/tok123/go":    "http://h:1/t/tok123/cache-only/go",
		"https://proxy.golang.org":  "",
		"http://h:1/gocache":        "",
		"http://user:pw@h:1/go":     "",
		"http://h:1/go?x=1":         "",
		"ftp://h/go":                "",
	} {
		if got, _, _ := cacheOnlyGoBase(in); got != want {
			t.Errorf("cacheOnlyGoBase(%s) = %q, want %q", in, got, want)
		}
	}
	if !probeCacheOnly(context.Background(), goProxy) {
		t.Fatal("the probe refused a proxy that serves the cache-only path")
	}
	r := newSeedRelay(base, 150)
	relay := httptest.NewServer(r)
	defer relay.Close()
	get := func(method, p string) int {
		req, _ := http.NewRequest(method, relay.URL+p, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/go/sumdb/sum.golang.org/lookup/github.com/google/uuid@v1.6.0", 404}, // not served yet
		{"GET", "/go/github.com/google/uuid/@v/v1.6.0.mod", 200},
		{"GET", "/go/sumdb/sum.golang.org/lookup/github.com/google/uuid@v1.6.0", 200},
		{"GET", "/go/sumdb/sum.golang.org/supported", 200},
		{"GET", "/go/corp.example/secret/@v/v1.0.0.mod", 404},
		{"POST", "/go/github.com/google/uuid/@v/v1.6.0.mod", 403},
		{"GET", "/go/github.com/google/uuid/@v/v1.6.0.mod?x=1", 403},
		{"GET", "/healthz", 403},
		{"GET", "/go/-toolexec/@v/v1.0.0.mod", 403},
		{"GET", "/go/github.com/google/uuid/@v/../../x.mod", 403},
		{"GET", "/go/sumdb/evil.example/lookup/x@v1", 403},
	} {
		if got := get(c.method, c.path); got != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, got, c.want)
		}
	}
	if r.noCacheOnly.Load() {
		t.Fatal("a store miss under the cache-only path was taken for a proxy without the mode")
	}
	dp.mu.Lock()
	for _, line := range dp.requests {
		if strings.Contains(line, " /go/") {
			t.Errorf("the relay asked the ordinary path: %s", line)
		}
	}
	if len(dp.fetched) != 0 {
		t.Errorf("a seed request reached the upstream: %v", dp.fetched)
	}
	dp.mu.Unlock()
	// The download limit.
	get("GET", "/go/github.com/google/uuid/@v/v1.6.0.zip")
	get("GET", "/go/github.com/google/uuid/@v/v1.6.0.zip")
	if !r.over.Load() {
		t.Fatal("download limit not reached")
	}
	kept, err := precheckRequires(context.Background(), base, []modRequire{{Path: "github.com/google/uuid", Version: "v1.6.0"}, {Path: "corp.example/secret", Version: "v1.0.0"}})
	if err != nil || len(kept) != 1 || kept[0].Path != "github.com/google/uuid" {
		t.Fatalf("precheck kept %v %v", kept, err)
	}
	// A proxy without the mode: the probe refuses it, and a relay pointed at
	// it anyway gets nothing and marks it.
	dp.mu.Lock()
	dp.cacheOnly = false
	dp.mu.Unlock()
	if probeCacheOnly(context.Background(), goProxy) {
		t.Fatal("the probe took a proxy without the cache-only path")
	}
	r2 := newSeedRelay(base, 1<<20)
	relay2 := httptest.NewServer(r2)
	defer relay2.Close()
	resp, err := http.Get(relay2.URL + "/go/github.com/google/uuid/@v/v1.6.0.mod")
	if err != nil || resp.StatusCode != 404 || !r2.noCacheOnly.Load() {
		t.Fatalf("a proxy without cache-only answered: %v %v %v", resp.StatusCode, err, r2.noCacheOnly.Load())
	}
	if len(dp.fetched) != 0 {
		t.Errorf("a seed request reached the upstream: %v", dp.fetched)
	}
	// A proxy whose goProxy has no /go base is no cache-only proxy.
	if probeCacheOnly(context.Background(), srv.URL+"/gocache") {
		t.Fatal("the probe took a proxy URL that is not a depproxy's /go base")
	}
}

func TestSealedRelayFallbackAndNegativeMissCache(t *testing.T) {
	primary := &fakeDepproxy{cacheOnly: true, held: map[string]string{
		"github.com/primary/pkg/@v/v1.0.0.mod": "module github.com/primary/pkg\n",
	}}
	fallback := &fakeDepproxy{cacheOnly: true, held: map[string]string{
		"github.com/local/pkg/@v/v1.0.0.mod": "module github.com/local/pkg\n",
	}}
	primarySrv := httptest.NewServer(primary)
	defer primarySrv.Close()
	fallbackSrv := httptest.NewServer(fallback)
	defer fallbackSrv.Close()

	r := newSeedRelayWithFallback(primarySrv.URL+"/cache-only/go", fallbackSrv.URL+"/cache-only/go", 1<<20)
	relay := httptest.NewServer(r)
	defer relay.Close()

	// 1. Primary miss falls back to local cache-only store.
	resp, err := http.Get(relay.URL + "/go/github.com/local/pkg/@v/v1.0.0.mod")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "module github.com/local/pkg\n" {
		t.Fatalf("fallback serve failed: status=%d body=%q", resp.StatusCode, body)
	}

	// 2. Confirmed miss across both primary and fallback is negative-cached so
	//    repeated go list requests do not re-hit either upstream.
	for range 3 {
		resp, err := http.Get(relay.URL + "/go/github.com/missing/pkg/@v/v1.0.0.mod")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Fatalf("expected 404 for missing module, got %d", resp.StatusCode)
		}
	}
	primary.mu.Lock()
	primaryMissCalls := 0
	for _, line := range primary.requests {
		if strings.Contains(line, "github.com/missing/pkg") {
			primaryMissCalls++
		}
	}
	primary.mu.Unlock()
	if primaryMissCalls != 1 {
		t.Fatalf("expected missing module to hit primary once due to negative cache, got %d", primaryMissCalls)
	}

	// 3. When primary fails with a transport error, both forward and
	//    precheckRequiresWithFallback fall back to fallbackBase.
	primarySrv.Close()
	resp, err = http.Get(relay.URL + "/go/github.com/local/pkg/@v/v1.0.0.mod")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected fallback on primary transport error, got %d", resp.StatusCode)
	}
	kept, err := precheckRequiresWithFallback(context.Background(), primarySrv.URL+"/cache-only/go", fallbackSrv.URL+"/cache-only/go", []modRequire{
		{Path: "github.com/local/pkg", Version: "v1.0.0"},
		{Path: "github.com/missing/pkg", Version: "v1.0.0"},
	})
	if err != nil || len(kept) != 1 || kept[0].Path != "github.com/local/pkg" {
		t.Fatalf("precheckRequiresWithFallback on primary outage = %v, %v", kept, err)
	}
}

// ---- the helper in the seed pod (S6, S7) ----

func TestSealedSeedEnvironment(t *testing.T) {
	for _, c := range []struct {
		req  seedHelperRequest
		want map[string]string
	}{
		{seedHelperRequest{Kind: "std", Config: sealedConfigCgo1}, map[string]string{"CGO_ENABLED": "1", "GOFLAGS": "-trimpath", "GOPROXY": "off", "GOSUMDB": "off"}},
		{seedHelperRequest{Kind: "std", Config: sealedConfigCgo0}, map[string]string{"CGO_ENABLED": "0", "GOFLAGS": "-trimpath"}},
		{seedHelperRequest{Kind: "std", Config: sealedConfigNoTrimpath}, map[string]string{"CGO_ENABLED": "1", "GOFLAGS": ""}},
		{seedHelperRequest{Kind: "modules", Config: sealedConfigCgo1}, map[string]string{"GOFLAGS": "-trimpath -mod=mod", "GOPROXY": "http://127.0.0.1:7677/go", "GOSUMDB": "sum.golang.org", "GOMODCACHE": "/go/pkg/mod"}},
	} {
		env := seedEnv(c.req, "/usr/local/go/bin:/usr/bin")
		for k, v := range c.want {
			if got, _ := envLookup(env, k, false); got != v {
				t.Errorf("%+v: %s=%q, want %q", c.req, k, got, v)
			}
		}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			if strings.Contains(v, "toolexec") || strings.Contains(v, "direct") || k == "GOPRIVATE" || k == "GONOSUMDB" || k == "GOINSECURE" || k == "CC" || strings.HasPrefix(k, "CGO_") && k != "CGO_ENABLED" {
				t.Errorf("%+v: %s", c.req, kv)
			}
		}
		for _, k := range []string{"GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOVCS=*:off"} {
			if !contains(env, k) {
				t.Errorf("%+v: no %s", c.req, k)
			}
		}
	}
}

func TestSealedSelectDropsWhatCouldRunOrMisname(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "evil_arm64.s"), []byte("#include \"/tmp/payload.h\"\nTEXT ·x(SB),0,$0\n"), 0644)
	os.WriteFile(filepath.Join(dir, "up_arm64.s"), []byte("  #include \"../other/x.h\"\n"), 0644)
	os.WriteFile(filepath.Join(dir, "ok_arm64.s"), []byte("#include \"textflag.h\"\n#include <go_asm.h>\n"), 0644)
	mod := func(p, v string) *struct {
		Path, Version string
		Main          bool
		Replace       *struct{ Path, Version string }
	} {
		return &struct {
			Path, Version string
			Main          bool
			Replace       *struct{ Path, Version string }
		}{Path: p, Version: v}
	}
	pkgs := []goListPackage{
		{ImportPath: "example.com/good", Name: "good", GoFiles: []string{"a.go"}, Module: mod("example.com/good", "v1.0.0"), Deps: []string{"fmt", "example.com/good/internal/x"}},
		{ImportPath: "example.com/good/internal/x", Name: "x", GoFiles: []string{"a.go"}, Module: mod("example.com/good", "v1.0.0")},
		{ImportPath: "fmt", Name: "fmt", Standard: true, GoFiles: []string{"print.go"}},
		{ImportPath: "example.com/cgo", Name: "cgo", GoFiles: []string{"a.go"}, CgoFiles: []string{"c.go"}, Module: mod("example.com/cgo", "v1.0.0")},
		{ImportPath: "example.com/usescgo", Name: "u", GoFiles: []string{"a.go"}, Module: mod("example.com/usescgo", "v1.0.0"), Deps: []string{"example.com/cgo"}},
		{ImportPath: "example.com/swig", Name: "s", GoFiles: []string{"a.go"}, SwigFiles: []string{"x.swig"}, Module: mod("example.com/swig", "v1.0.0")},
		{ImportPath: "example.com/asm", Name: "asm", Dir: dir, GoFiles: []string{"a.go"}, SFiles: []string{"evil_arm64.s"}, Module: mod("example.com/asm", "v1.0.0")},
		{ImportPath: "example.com/asm2", Name: "asm2", Dir: dir, GoFiles: []string{"a.go"}, SFiles: []string{"up_arm64.s"}, Module: mod("example.com/asm", "v1.0.0")},
		{ImportPath: "example.com/asmok", Name: "asmok", Dir: dir, GoFiles: []string{"a.go"}, SFiles: []string{"ok_arm64.s"}, Module: mod("example.com/asm", "v1.0.0")},
		{ImportPath: "example.com/cmd", Name: "main", GoFiles: []string{"a.go"}, Module: mod("example.com/cmd", "v1.0.0")},
		{ImportPath: "example.com/old", Name: "old", GoFiles: []string{"a.go"}, Module: mod("example.com/old", "v0.9.0")},
		{ImportPath: "example.com/broken", Name: "b", GoFiles: []string{"a.go"}, Module: mod("example.com/broken", "v1.0.0"), Error: &struct{ Err string }{"no"}},
		{ImportPath: seedMainModule + "/x", Name: "x", GoFiles: []string{"a.go"}, Module: &struct {
			Path, Version string
			Main          bool
			Replace       *struct{ Path, Version string }
		}{Path: seedMainModule, Main: true}},
	}
	req := seedHelperRequest{Packages: []string{"example.com/good", "example.com/good/internal/x", "fmt", "example.com/cgo", "example.com/usescgo", "example.com/swig",
		"example.com/asm", "example.com/asm2", "example.com/asmok", "example.com/cmd", "example.com/old", "example.com/broken", seedMainModule + "/x", "example.com/absent"},
		Requires: []modRequire{{Path: "example.com/old", Version: "v1.0.0"}}}
	build := map[string]string{"example.com/good": "v1.0.0", "example.com/cgo": "v1.0.0", "example.com/usescgo": "v1.0.0", "example.com/swig": "v1.0.0",
		"example.com/asm": "v1.0.0", "example.com/cmd": "v1.0.0", "example.com/old": "v0.9.0", "example.com/broken": "v1.0.0"}
	dropped := map[string]int{}
	got := seedSelect(req, pkgs, build, func(w string) { dropped[w]++ })
	if strings.Join(got, ",") != "example.com/asmok,example.com/good" {
		t.Fatalf("selected %v (dropped %v)", got, dropped)
	}
	for _, w := range []string{"cgo", "dependency-cgo", "swig", "include", "command", "version", "error", "main-module", "not-listed"} {
		if dropped[w] == 0 {
			t.Errorf("nothing dropped for %s: %v", w, dropped)
		}
	}
}

// The helper runs nothing but the go command's list, test -c -o /dev/null
// and vet, with every package after "--", and records what failed.
func TestSealedHelperRunsOnlyListCompileAndVet(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "args")
	script := `#!/bin/sh
printf '%s\n' "$*" >>` + log + `
case "$1" in
env) echo go1.27.4 ;;
list)
  case "$*" in
  *" -m "*) echo '{"Path":"example.com/good","Version":"v1.0.0"}' ;;
  *) echo '{"ImportPath":"example.com/good","Name":"good","GoFiles":["a.go"],"Module":{"Path":"example.com/good","Version":"v1.0.0"}}' ;;
  esac ;;
test) echo '# example.com/good' >&2; exit 1 ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	work := t.TempDir()
	var res seedHelperResult
	req := seedHelperRequest{Kind: "modules", Config: sealedConfigCgo1, GoDirective: "1.22", Packages: []string{"example.com/good", "-toolexec=/tmp/x"}, Requires: []modRequire{{Path: "example.com/good", Version: "v1.0.0"}}, CPUs: 2}
	if err := seedHelperRun(req, &res, work); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	want := []string{"env GOVERSION", "list -e -deps -json -- example.com/good -toolexec=/tmp/x", "list -e -m -json all", "test -c -o /dev/null .", "vet ."}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("ran\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if res.Selected != 1 || res.TestExit != 1 || strings.Join(res.FailedPackages, ",") != "example.com/good" || res.GoVersion != "go1.27.4" {
		t.Fatalf("result %+v", res)
	}
	mod, _ := os.ReadFile(filepath.Join(work, "go.mod"))
	if string(mod) != "module micropod.seed/m\n\ngo 1.22\n\nrequire (\n\texample.com/good v1.0.0\n)\n" {
		t.Fatalf("go.mod %q", mod)
	}
	src, _ := os.ReadFile(filepath.Join(work, "seed.go"))
	if !strings.Contains(string(src), `_ "example.com/good"`) || strings.Contains(string(src), "toolexec") {
		t.Fatalf("seed.go %q", src)
	}
}

func TestSealedPolicyParsing(t *testing.T) {
	ref := "docker.io/library/golang@sha256:" + strings.Repeat("ab", 32)
	pol, err := parseCachePolicy([]byte(`{"goViewTrimStamp":false,"sealedGo":{"mode":"modules","toolchains":["golang@sha256:` + strings.Repeat("ab", 32) + `"],"configs":["cgo1","race"],"seedCPUs":2,"future":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	set := pol.sealed()
	if set.mode != sealedModeModules || set.toolchains[0] != ref || set.seedCPUs != 2 || strings.Join(set.configs, ",") != "cgo1,race" || !pol.GoViewTrimStampOff {
		t.Fatalf("%+v", set)
	}
	if v := pol.viewSettings(); v.trimStamp || !v.sealed {
		t.Fatalf("views %+v", v)
	}
	if v := defaultCachePolicy().viewSettings(); !v.trimStamp || v.sealed {
		t.Fatalf("default views %+v", v)
	}
	if defaultCachePolicy().digest() != (cachePolicy{Mode: "auto", DefaultScope: "default", AllowedScopes: []string{"*"}, Tools: allCacheKinds(), GoTrimpath: true, PnpmLegacyEnv: true}).digest() {
		t.Fatal("the default policy's digest changed")
	}
	for _, bad := range []string{
		`{"sealedGo":{"mode":"all"}}`, `{"sealedGo":{"mode":"std","toolchains":["golang:1"]}}`,
		`{"sealedGo":{"mode":"std","configs":["msan"]}}`, `{"sealedGo":{"mode":"std","seedCPUs":0.5}}`, `{"sealedGo":{"seedCPUs":1000}}`,
		`{"sealedGo":{"maxBytes":1024}}`, `{"sealedGo":"on"}`,
	} {
		p, err := parseCachePolicy([]byte(bad))
		if err == nil || !p.untrustedByDefault() || p.sealedMode() != sealedModeOff {
			t.Errorf("%s: err %v, fail closed %v", bad, err, p.untrustedByDefault())
		}
	}
	if p, _ := parseCachePolicy([]byte(`{"sealedGo":{"mode":"std"}}`)); p.sealedMode() != sealedModeOff {
		t.Fatal("std without a toolchain is on")
	}
	// The table the host's validation is held to as well
	// (HVFSealedGoPolicyTests): the guest's answer for each reference, and a
	// policy naming one it refuses fails closed.
	var table struct {
		Refs []struct {
			Ref       string `json:"ref"`
			Canonical string `json:"canonical"`
		} `json:"refs"`
		Duplicates [][]string `json:"duplicates"`
	}
	b, err := os.ReadFile("testdata/sealed_toolchain_refs.json")
	if err == nil {
		err = json.Unmarshal(b, &table)
	}
	if err != nil || len(table.Refs) < 40 {
		t.Fatalf("table: %v (%d rows)", err, len(table.Refs))
	}
	policyOf := func(refs ...string) []byte {
		list, _ := json.Marshal(refs)
		return []byte(`{"sealedGo":{"mode":"std","toolchains":` + string(list) + `}}`)
	}
	for _, r := range table.Refs {
		got, err := sealedToolchainRef(r.Ref)
		if (err == nil) != (r.Canonical != "") || got != r.Canonical {
			t.Errorf("%q: %q %v, the table says %q", r.Ref, got, err, r.Canonical)
		}
		if _, err := parseCachePolicy(policyOf(r.Ref)); (err == nil) != (r.Canonical != "") {
			t.Errorf("%q: policy error %v", r.Ref, err)
		}
	}
	for _, d := range table.Duplicates {
		if _, err := parseCachePolicy(policyOf(d...)); err == nil {
			t.Errorf("%q named twice was accepted", d)
		}
	}
}

// The trim stamp a view's upper gets is a time Go accepts as a recent trim.
func TestSealedTrimStamp(t *testing.T) {
	dir := t.TempDir()
	if err := writeTrimStamp(dir); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "trim.txt"))
	var sec int64
	if _, err := fmt.Sscanf(string(b), "%d", &sec); err != nil || time.Since(time.Unix(sec, 0)) > time.Minute || time.Until(time.Unix(sec, 0)) > time.Minute {
		t.Fatalf("trim.txt %q", b)
	}
	st, _ := os.Stat(filepath.Join(dir, "trim.txt"))
	if st.Mode().Perm() != 0666 {
		t.Fatalf("mode %o", st.Mode().Perm())
	}
	var sys = st.Sys().(*syscall.Stat_t)
	_ = sys
}

// ---- review findings ----

// startHeld opens a container's binds as its start does (openMount below the
// workspace) and returns them as the start's held descriptors.
func startHeld(t *testing.T, s *dockerEngine, c *dockerContainer) *heldBinds {
	t.Helper()
	mounts, err := c.Config.mounts()
	if err != nil {
		t.Fatal(err)
	}
	h := &heldBinds{byTarget: map[string]*os.File{}}
	for _, m := range mounts {
		if m.Type != "bind" {
			continue
		}
		f, err := openMount(s.workspace, m.Source)
		if err != nil {
			t.Fatalf("bind %s: %v", m.Source, err)
		}
		h.byTarget[m.Target] = f
		t.Cleanup(func() { f.Close() })
	}
	return h
}

// setPolicy rewrites the seeder's policy file and has the next read see it.
func setPolicy(t *testing.T, q *sealedSeeder, pol string) {
	t.Helper()
	l := &q.engine.cachePolicy
	if err := os.WriteFile(l.path, []byte(pol), 0644); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	l.checked = time.Time{}
	l.mu.Unlock()
}

// A policy the host did not write (an invalid file, a value this engine does
// not know, a missing file) retires nothing; one read from the file that pins
// no toolchain at all retires a key only after the grace.
func TestSealedCollectKeepsTheStoreUnderAPolicyTheHostDidNotWrite(t *testing.T) {
	useSealed(t)
	g := publishEntries(t, testKey, sealedSeriesStd, "s", newGoEntry("fmt"))
	cur := filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, "current")
	ctx := context.Background()
	for name, pol := range map[string]string{
		"invalid":                 `{"sealedGo":{"mode":"later"}}`,
		"an unknown config":       `{"sealedGo":{"mode":"std","toolchains":["` + testRef + `"],"configs":["msan"]}}`,
		"not JSON":                `{`,
		"an unknown sealedGo key": `{"sealedGo":"on"}`,
	} {
		q, _ := testSeeder(t, pol, nil)
		set, read := q.refresh(ctx)
		if read || set.mode != sealedModeOff {
			t.Fatalf("%s: read %v mode %s", name, read, set.mode)
		}
		// However long it lasts: no grace runs under it.
		start := time.Now()
		for _, after := range []time.Duration{0, sealedRetireGrace + time.Hour} {
			q.now = func() time.Time { return start.Add(after) }
			q.collect(set, read)
			if got, _ := os.Readlink(cur); got != g {
				t.Fatalf("%s: the store was retired after %v (current %q)", name, after, got)
			}
		}
	}
	q, _ := testSeeder(t, stdPolicy, nil)
	os.Remove(q.engine.cachePolicy.path)
	q.engine.cachePolicy.mu.Lock()
	q.engine.cachePolicy.checked = time.Time{}
	q.engine.cachePolicy.mu.Unlock()
	set, read := q.refresh(ctx)
	q.collect(set, read)
	if got, _ := os.Readlink(cur); got != g || read {
		t.Fatalf("missing file: read %v, current %q", read, got)
	}
	// Read from the file, no sealedGo section: kept for the grace, then
	// retired.
	q, _ = testSeeder(t, `{}`, nil)
	set, read = q.refresh(ctx)
	if !read {
		t.Fatal("a valid file was not taken as read")
	}
	q.collect(set, read)
	if got, _ := os.Readlink(cur); got != g {
		t.Fatalf("retired at once by a policy that pins nothing (current %q)", got)
	}
	start := time.Now()
	q.now = func() time.Time { return start.Add(sealedRetireGrace + time.Minute) }
	q.collect(set, read)
	if _, err := os.Lstat(filepath.Join(sealedRoot(), "gobuild", testKey)); !os.IsNotExist(err) {
		t.Fatalf("not retired after the grace: %v", err)
	}
}

// A seed whose toolchain the policy stopped pinning while it ran is not
// published: the check reads the policy, not the seeder's keys (which the
// loop has not brought up to date yet).
func TestSealedSeedThePolicyStopsWantingIsNotPublished(t *testing.T) {
	useSealed(t)
	fakeViews(t)
	write := seedWriting(newGoEntry("fmt"))
	var q *sealedSeeder
	q, set := testSeeder(t, stdPolicy, func(spec seedPodSpec) (seedPodResult, error) {
		res, err := write(spec)
		// While it ran, the owner pinned another toolchain instead.
		setPolicy(t, q, `{"sealedGo":{"mode":"std","toolchains":["docker.io/library/golang@sha256:`+strings.Repeat("cd", 32)+`"]}}`)
		return res, err
	})
	j := stdJob("cgo1")
	q.execute(context.Background(), j, set)
	if _, _, pinned := q.pinnedKey(testImageID); !pinned {
		t.Fatal("the test means the seeder's keys to be stale")
	}
	b := loadSealedState(testKey).Batches[j.id]
	if b == nil || b.Status != "failed" || b.Reason != seedStopUnpinned {
		t.Fatalf("batch %+v", b)
	}
	if _, err := os.Lstat(filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesStd, "current")); !os.IsNotExist(err) {
		t.Fatalf("published for a toolchain no longer pinned: %v", err)
	}
	// Switched off: the same.
	q.queue = nil
	setPolicy(t, q, stdPolicy)
	q2, set2 := testSeeder(t, stdPolicy, nil)
	q2.runner = func(_ context.Context, spec seedPodSpec, _ *seedMonitor) (seedPodResult, error) {
		res, err := write(spec)
		setPolicy(t, q2, `{"sealedGo":{"mode":"off","toolchains":["`+testRef+`"]}}`)
		return res, err
	}
	j2 := stdJob("cgo0")
	q2.execute(context.Background(), j2, set2)
	if b := loadSealedState(testKey).Batches[j2.id]; b == nil || b.Status != "failed" || b.Reason != seedStopOff {
		t.Fatalf("switched off: %+v", b)
	}
}

// The monitor stops a seed, frozen or not, once the policy stops wanting it.
func TestSealedMonitorStopsASeedThePolicyNoLongerWants(t *testing.T) {
	useSealed(t)
	q, set := testSeeder(t, stdPolicy, nil)
	m := newSeedMonitor(q, set, stdJob("cgo1"))
	m.interval = 5 * time.Millisecond
	m.busy = func(float64) bool { return true }
	m.quiet = func() bool { return false }
	cg := fakeCgroup(t, 0)
	done := make(chan struct{})
	stopped := make(chan struct{}, 1)
	var why string
	fin := make(chan struct{})
	go func() {
		why, _, _, _ = m.watch(cg, done, func() { stopped <- struct{}{} }, func() string { return "" })
		close(fin)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if b, _ := os.ReadFile(filepath.Join(cg, "cgroup.freeze")); string(b) == "1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not frozen")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-stopped:
		t.Fatal("stopped while still wanted")
	case <-time.After(100 * time.Millisecond):
	}
	setPolicy(t, q, `{"sealedGo":{"mode":"off","toolchains":["`+testRef+`"]}}`)
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("a frozen seed the policy switched off kept running")
	}
	close(done)
	<-fin
	if why != seedStopOff {
		t.Fatalf("stopped for %q", why)
	}
	if b, _ := os.ReadFile(filepath.Join(cg, "cgroup.freeze")); string(b) != "0" {
		t.Fatalf("left frozen: %q", b)
	}
}

// A reader stamps every batch holding a module version its go.mod requires,
// so a project's first batch is not taken for unused after a dependency bump
// made a second one; evicting a batch evicts the batches seeded over it that
// rely on its entries; of two used as recently, the later one goes first.
func TestSealedUseFollowsModuleVersionsAndEvictionTakesWhatReliedOnIt(t *testing.T) {
	useSealed(t)
	q, _ := testSeeder(t, stdPolicy, nil)
	now := time.Now().Unix()
	sealedStateMu.Lock()
	saveSealedState(testKey, sealedKeyState{Batches: map[string]*sealedBatch{
		"first": {Kind: "modules", Status: "published", Scope: "p", RequireDigest: "d1", Bytes: 300 << 20, Published: now - 7200, LastUsed: now - 7200,
			Modules: []string{"github.com/google/uuid@v1.6.0", "golang.org/x/sync@v0.25.0"}},
		"bump": {Kind: "modules", Status: "published", Scope: "p", RequireDigest: "d2", Bytes: 10 << 20, Published: now - 3600, LastUsed: now - 3600,
			Modules: []string{"golang.org/x/sync@v0.26.0"}, Over: []string{"first"}},
		"other": {Kind: "modules", Status: "published", Scope: "o", RequireDigest: "d3", Bytes: 300 << 20, Published: now - 5000, LastUsed: now - 5000,
			Modules: []string{"github.com/BurntSushi/toml@v1.4.0"}},
	}})
	sealedStateMu.Unlock()
	// The project's reader after the bump (digest d2): uuid as before, sync
	// bumped.
	q.stampUse(testKey, []modRequire{{Path: "github.com/google/uuid", Version: "v1.6.0"}, {Path: "golang.org/x/sync", Version: "v0.26.0"}})
	if q.lastUse[testKey]["first"] == 0 || q.lastUse[testKey]["bump"] == 0 || q.lastUse[testKey]["other"] != 0 {
		t.Fatalf("stamped %v; want first and bump", q.lastUse[testKey])
	}
	// Scope p must make room for 750 MB under a 1 GiB quota: its least
	// recently used batch is first (bump was used since), and bump relies on
	// it, so both go.
	q.lastUse = map[string]map[string]int64{testKey: {"bump": now}}
	set := cachePolicy{SealedGo: &sealedGoPolicy{Mode: sealedModeModules, MaxBytes: 64 << 30, ScopeQuotaBytes: 1 << 30}}.sealed()
	got, err := q.evictionsFor(&seedJob{id: "new", key: testKey, kind: "modules", scope: "p"}, 750<<20, set)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "bump,first" {
		t.Fatalf("evicted %v; want bump with the batch it was seeded over", got)
	}
	// Used as recently: the one published later goes first.
	q.lastUse = map[string]map[string]int64{testKey: {"first": now, "bump": now}}
	sealedStateMu.Lock()
	st := loadSealedState(testKey)
	st.Batches["bump"].Over = nil
	saveSealedState(testKey, st)
	sealedStateMu.Unlock()
	// 310 MB held by p plus 720 MB passes the quota; either one going makes
	// room.
	got, err = q.evictionsFor(&seedJob{id: "new", key: testKey, kind: "modules", scope: "p"}, 720<<20, set)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "bump" {
		t.Fatalf("evicted %v; want the later of two used as recently", got)
	}
	if mods := modulesOf([]string{"github.com/google/uuid", "golang.org/x/sync/errgroup", "example.com/none"},
		[]modRequire{{Path: "github.com/google/uuid", Version: "v1.6.0"}, {Path: "golang.org/x/sync", Version: "v0.26.0"}, {Path: "golang.org/x", Version: "v1.0.0"}}); strings.Join(mods, ",") != "github.com/google/uuid@v1.6.0,golang.org/x/sync@v0.26.0" {
		t.Fatalf("modules %v", mods)
	}
}

// The batch records are read once and kept: a reader's exit parses no file.
// Records of batches no longer published go once they have not mattered for
// the retention.
func TestSealedStateIsReadOnceAndPruned(t *testing.T) {
	useSealed(t)
	q, _ := testSeeder(t, stdPolicy, nil)
	now := time.Now()
	sealedStateMu.Lock()
	saveSealedState(testKey, sealedKeyState{Batches: map[string]*sealedBatch{
		"live": {Kind: "modules", Status: "published", RequireDigest: "d", Config: "cgo1", Packages: []string{"github.com/google/uuid"},
			Modules: []string{"github.com/google/uuid@v1.6.0"}},
		"evicted-long-ago": {Kind: "modules", Status: "evicted", LastUsed: now.Add(-8 * 24 * time.Hour).Unix()},
		"failed-long-ago":  {Kind: "modules", Status: "failed", FailedUntil: now.Add(-8 * 24 * time.Hour).Unix()},
		"failed-recently":  {Kind: "modules", Status: "failed", FailedUntil: now.Add(time.Hour).Unix()},
	}})
	sealedStateMu.Unlock()
	var disk sealedKeyState
	b, _ := os.ReadFile(sealedMetaDir(testKey, "state.json"))
	if err := json.Unmarshal(b, &disk); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for id := range disk.Batches {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if strings.Join(ids, ",") != "failed-recently,live" {
		t.Fatalf("saved %v", ids)
	}
	// The file is no longer what a reader's exit reads.
	if err := os.WriteFile(sealedMetaDir(testKey, "state.json"), []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	q.stampUse(testKey, []modRequire{{Path: "github.com/google/uuid", Version: "v1.6.0"}})
	if q.lastUse[testKey]["live"] == 0 {
		t.Fatal("a reader's exit did not find the batch it used")
	}
	if !q.knownPackages(testKey, "d", "cgo1", []string{"github.com/google/uuid"}) {
		t.Fatal("a reader's exit did not find the packages a batch holds")
	}
	// Beyond the cap, the oldest unpublished records go first.
	sealedStateMu.Lock()
	st := loadSealedState(testKey)
	for i := 0; i < sealedStateMaxUnpublished+10; i++ {
		st.Batches[fmt.Sprintf("f%04d", i)] = &sealedBatch{Kind: "modules", Status: "failed", FailedUntil: now.Add(time.Duration(i) * time.Minute).Unix()}
	}
	saveSealedState(testKey, st)
	st = loadSealedState(testKey)
	sealedStateMu.Unlock()
	// 523 unpublished: the 11 that mattered least recently (f0000-f0010) go.
	if len(st.Batches) != sealedStateMaxUnpublished+1 || st.Batches["live"] == nil || st.Batches["f0010"] != nil || st.Batches["f0011"] == nil || st.Batches["failed-recently"] == nil {
		t.Fatalf("after the cap: %d records", len(st.Batches))
	}
}

// The harvest reads go.mod through what the start bound the container from:
// a bind's directory replaced by a symlink before the exit (into another
// project's checkout) is not followed by name.
func TestSealedReaderGoModReadsTheBindItsStartHeld(t *testing.T) {
	ws := t.TempDir()
	s := &dockerEngine{workspace: ws}
	mine := filepath.Join(ws, "job", "sub")
	other := filepath.Join(ws, "other")
	for dir, mod := range map[string]string{mine: "module mine\n", other: "module other\n"} {
		os.MkdirAll(dir, 0755)
		os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0644)
	}
	c := &dockerContainer{dockerRecord: dockerRecord{Config: dockerConfig{WorkingDir: "/w", HostConfig: dockerHost{Binds: []string{mine + ":/w"}}}}}
	held := startHeld(t, s, c)
	if err := os.Rename(mine, mine+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../other", mine); err != nil {
		t.Fatal(err)
	}
	b, why := s.readerGoMod(c, held)
	if why != "" || string(b) != "module mine\n" {
		t.Fatalf("read %q (%s); want the bind's own go.mod", b, why)
	}
	if _, why := s.readerGoMod(c, nil); why != harvestNoGoMod {
		t.Fatalf("without the start's descriptors: %q", why)
	}
}

// The budget is checked before a pod runs: a std batch that cannot fit, and
// a modules batch while the store is at its cap and the modules generation
// evicting would free is held, wait without a failure and without a pod.
func TestSealedBudgetIsCheckedBeforeTheSeedRuns(t *testing.T) {
	useSealed(t)
	fakeViews(t)
	ran := 0
	q, set := testSeeder(t, stdPolicy, func(spec seedPodSpec) (seedPodResult, error) {
		ran++
		return seedPodResult{}, nil
	})
	set.maxBytes = 1000
	j := stdJob("cgo1")
	q.execute(context.Background(), j, set)
	if ran != 0 {
		t.Fatal("a std batch over the budget ran its pod")
	}
	if b := loadSealedState(testKey).Batches[j.id]; b != nil {
		t.Fatalf("a deferred batch was recorded as %+v", b)
	}
	if len(q.queue) != 1 || q.queue[0].notBefore.Before(time.Now().Add(seedDeferFor/2)) || q.peek(set) != nil {
		t.Fatalf("deferred batch: queue %+v", q.queue)
	}
	// Modules: a current modules generation, held by a running view, and a
	// batch in it to evict.
	g := publishEntries(t, testKey, sealedSeriesMod, "old", newGoEntry("uuid"))
	man, _ := readSealedManifest(testKey, sealedSeriesMod, g)
	sealedStateMu.Lock()
	saveSealedState(testKey, sealedKeyState{Batches: map[string]*sealedBatch{
		"old": {Kind: "modules", Status: "published", Scope: "p", Bytes: man.Bytes, Packages: []string{"github.com/google/uuid"}, Published: time.Now().Unix()},
	}})
	sealedStateMu.Unlock()
	pin, _, _ := pinSealedCurrent(testKey, sealedSeriesMod)
	set.maxBytes = man.Bytes + man.Bytes/2
	mj := &seedJob{id: "m1", key: testKey, imageID: testImageID, ref: testRef, kind: "modules", config: "cgo1", series: sealedSeriesMod, scope: "p", packages: []string{"github.com/google/uuid"}}
	q.queue = nil
	q.execute(context.Background(), mj, set)
	if ran != 0 || len(q.queue) != 1 || loadSealedState(testKey).Batches["m1"] != nil {
		t.Fatalf("a modules batch at the cap with its generation held: ran %d queue %d", ran, len(q.queue))
	}
	pin.release()
	if _, err := q.evictionsFor(mj, q.seedEstimateBytes(mj, set), set); err != nil {
		t.Fatalf("once unheld the eviction makes room: %v", err)
	}
}

// The output limit is what the seed wrote into its staging directory, not
// what the cache disk lost meanwhile.
func TestSealedSeedOutputIsWhatTheSeedWrote(t *testing.T) {
	staging := t.TempDir()
	var dirs []string
	for _, d := range []string{"upper", "out", "gomod", "log"} {
		dirs = append(dirs, filepath.Join(staging, d))
		os.MkdirAll(filepath.Join(staging, d, "ab"), 0755)
	}
	os.WriteFile(filepath.Join(staging, "gomod", "ab", "x.zip"), make([]byte, 2<<20), 0644)
	os.WriteFile(filepath.Join(staging, "upper", "ab", "y-d"), make([]byte, 1<<20), 0644)
	// Another job's 32 MiB on the same filesystem.
	os.WriteFile(filepath.Join(t.TempDir(), "other"), make([]byte, 32<<20), 0644)
	m := &seedOutputMeter{dirs: dirs}
	if m.over(8 << 20) {
		t.Fatalf("over at %d bytes", m.bytes)
	}
	if !m.over(2 << 20) {
		t.Fatalf("not over at %d bytes", m.bytes)
	}
}

func TestSealedUnknownPackagesFiltersPublishedAndFailed(t *testing.T) {
	useCacheRoot(t)
	now := time.Now()
	q := newSealedSeeder(&dockerEngine{})
	q.now = func() time.Time { return now }

	sealedStateMu.Lock()
	saveSealedState(testKey, sealedKeyState{Batches: map[string]*sealedBatch{
		"pub": {
			ID: "pub", Kind: "modules", Config: "cgo1", Status: "published",
			RequireDigest:  "d1",
			Packages:       []string{"example.com/ok"},
			FailedPackages: []string{"example.com/missing404"},
			Published:      now.Add(-time.Hour).Unix(),
		},
		"fail": {
			ID: "fail", Kind: "modules", Config: "cgo1", Status: "failed",
			RequireDigest: "d1",
			Packages:      []string{"example.com/broken"},
			FailedUntil:   now.Add(12 * time.Hour).Unix(),
		},
	}})
	sealedStateMu.Unlock()

	got := q.unknownPackages(testKey, "d1", "cgo1", []string{
		"example.com/ok",
		"example.com/missing404",
		"example.com/broken",
		"example.com/newpkg",
	})
	if len(got) != 1 || got[0] != "example.com/newpkg" {
		t.Fatalf("unknownPackages = %v, want [example.com/newpkg]", got)
	}
}

func TestSealedHelperPreservesIndirectAndRecordsListErrors(t *testing.T) {
	modSrc := `module example.com/app

go 1.25.0

require (
	example.com/direct v1.2.3
	example.com/indirect v0.4.5 // indirect
)
`
	gm, why := parseHarvestGoMod([]byte(modSrc), "go1.27.4")
	if why != "" {
		t.Fatalf("parseHarvestGoMod refused valid go.mod: %s", why)
	}
	if len(gm.requires) != 2 || gm.requires[0].Indirect || !gm.requires[1].Indirect {
		t.Fatalf("indirect flags not preserved: %+v", gm.requires)
	}
	gotMod := string(seedGoModFile(seedHelperRequest{GoDirective: gm.goDirective, Requires: gm.requires}))
	if !strings.Contains(gotMod, "\texample.com/direct v1.2.3\n") {
		t.Fatalf("direct require missing in seed go.mod:\n%s", gotMod)
	}
	if !strings.Contains(gotMod, "\texample.com/indirect v0.4.5 // indirect\n") {
		t.Fatalf("indirect marker dropped from seed go.mod:\n%s", gotMod)
	}

	// Packages that fail during `go list` (e.g. missing transitive .mod 404)
	// must be recorded in FailedPackages so unknownPackages negatively caches them.
	bin := t.TempDir()
	script := `#!/bin/sh
case "$1" in
env) echo go1.27.4 ;;
list)
  case "$*" in
  *" -m "*) echo '{"Path":"example.com/direct","Version":"v1.2.3"}' ;;
  *)
    echo '{"ImportPath":"example.com/direct/ok","Name":"ok","GoFiles":["a.go"],"Module":{"Path":"example.com/direct","Version":"v1.2.3"}}'
    echo '{"ImportPath":"example.com/direct/broken","Error":{"Err":"reading http://127.0.0.1:7677/go/x: 404 Not Found"}}'
    ;;
  esac ;;
test|vet) exit 0 ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	var res seedHelperResult
	req := seedHelperRequest{
		Kind:        "modules",
		Config:      sealedConfigCgo1,
		GoDirective: "1.25.0",
		Requires:    gm.requires,
		Packages:    []string{"example.com/direct/ok", "example.com/direct/broken"},
		CPUs:        1,
	}
	if err := seedHelperRun(req, &res, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if res.Selected != 1 || res.Compiled != 1 {
		t.Fatalf("expected Selected=1 Compiled=1, got %+v", res)
	}
	if !contains(res.FailedPackages, "example.com/direct/broken") {
		t.Fatalf("list-errored package missing from FailedPackages: %+v", res)
	}
}

func TestMeasureSealedUsageMemoizesAndCountsHeld(t *testing.T) {
	useSealed(t)
	seriesDir := filepath.Join(sealedRoot(), "gobuild", testKey, sealedSeriesMod)
	gen1 := filepath.Join(seriesDir, "gen-000001", "aa")
	gen2 := filepath.Join(seriesDir, "gen-000002", "aa")
	metaDir := filepath.Join(sealedRoot(), ".meta", testKey)
	for _, d := range []string{gen1, gen2, metaDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	shared := filepath.Join(gen2, "shared-a")
	heldOnly := filepath.Join(gen1, "held-a")
	metaFile := filepath.Join(metaDir, "state.json")
	if err := os.WriteFile(shared, make([]byte, 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(shared, filepath.Join(gen1, "shared-a")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(heldOnly, make([]byte, 16384), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaFile, []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gen-000002", filepath.Join(seriesDir, "current")); err != nil {
		t.Fatal(err)
	}
	invalidateSealedUsage()

	cold := measureSealedUsageCold(sealedRoot())
	u1 := measureSealedUsage()
	if u1 != cold || u1.files != 3 || u1.bytes == 0 || u1.held == 0 || u1.held >= u1.bytes {
		t.Fatalf("unexpected sealed usage: u1=%+v cold=%+v", u1, cold)
	}
	// Repeat call hits memoized sealedUsageCache with matching fingerprint.
	u2 := measureSealedUsage()
	if u2 != u1 {
		t.Fatalf("memoized sealed usage mismatch: u2=%+v u1=%+v", u2, u1)
	}
	// Adding a .staging-* directory bypasses cache so active staging bytes are visible.
	staging := filepath.Join(sealedRoot(), ".staging-test1234")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "tmp.o"), make([]byte, 32768), 0o644); err != nil {
		t.Fatal(err)
	}
	u3 := measureSealedUsage()
	if u3.files != u1.files+1 || u3.bytes <= u1.bytes {
		t.Fatalf("expected live staging bytes to be counted: u3=%+v u1=%+v", u3, u1)
	}
	if err := removeAllParallel(staging); err != nil {
		t.Fatal(err)
	}
	invalidateSealedUsage()
	u4 := measureSealedUsage()
	if u4 != u1 {
		t.Fatalf("post-staging cleanup usage mismatch: u4=%+v u1=%+v", u4, u1)
	}
}

func TestSealedRaceArchiveDetectionAndDemandQueue(t *testing.T) {
	// 1. Archive tail detection: real Go -race archives embed "\x00-race " in
	//    their trailing _go_.o ABI flags; normal archives do not.
	raceUpper := t.TempDir()
	shard := filepath.Join(raceUpper, "ab")
	if err := os.MkdirAll(shard, 0o755); err != nil {
		t.Fatal(err)
	}
	normalArchive := append([]byte("!<arch>\n"), bytes.Repeat([]byte("a"), 300)...)
	normalArchive = append(normalArchive, []byte("go object linux arm64 go1.27.4 X:nodwarf5\n")...)
	if err := os.WriteFile(filepath.Join(shard, strings.Repeat("a", 64)+"-d"), normalArchive, 0o644); err != nil {
		t.Fatal(err)
	}
	if upperHasRaceArchives(raceUpper) {
		t.Fatal("normal archive falsely detected as -race")
	}
	raceArchive := append([]byte("!<arch>\n"), bytes.Repeat([]byte("r"), 300)...)
	raceArchive = append(raceArchive, []byte("go object linux arm64 go1.27.4\x00-race -trimpath\n")...)
	if err := os.WriteFile(filepath.Join(shard, strings.Repeat("b", 64)+"-d"), raceArchive, 0o644); err != nil {
		t.Fatal(err)
	}
	if !upperHasRaceArchives(raceUpper) {
		t.Fatal("-race archive not detected in upper")
	}

	// 2. readerSeedConfigFor honors default-config on-demand race detection via
	//    archive trailer, GOFLAGS, or Cmd, and respects explicit policy configs.
	defaultSet := defaultCachePolicy().sealed()
	defaultSet.mode = sealedModeModules
	if got := readerSeedConfigFor(&dockerContainer{}, raceUpper, defaultSet); got != sealedConfigRace {
		t.Fatalf("readerSeedConfigFor(raceUpper, default) = %q, want %q", got, sealedConfigRace)
	}
	if got := readerSeedConfigFor(&dockerContainer{dockerRecord: dockerRecord{Config: dockerConfig{Env: []string{"GOFLAGS=-race"}}}}, "", defaultSet); got != sealedConfigRace {
		t.Fatalf("readerSeedConfigFor(GOFLAGS=-race) = %q, want %q", got, sealedConfigRace)
	}
	if got := readerSeedConfigFor(&dockerContainer{dockerRecord: dockerRecord{Config: dockerConfig{Cmd: []string{"go", "test", "-race", "./..."}}}}, "", defaultSet); got != sealedConfigRace {
		t.Fatalf("readerSeedConfigFor(Cmd -race) = %q, want %q", got, sealedConfigRace)
	}
	explicitCgo1Only := defaultSet
	explicitCgo1Only.configsExplicit = true
	explicitCgo1Only.configs = []string{sealedConfigCgo1}
	if got := readerSeedConfigFor(&dockerContainer{}, raceUpper, explicitCgo1Only); got != sealedConfigCgo1 {
		t.Fatalf("explicit cgo1-only policy unexpectedly selected %q", got)
	}

	// 3. unknownPackages retries FailedPackages in a partially-published batch
	//    after seedFailedFor (24h), while still suppressing fresh failures.
	useCacheRoot(t)
	now := time.Now()
	q := newSealedSeeder(&dockerEngine{})
	q.now = func() time.Time { return now }
	sealedStateMu.Lock()
	saveSealedState(testKey, sealedKeyState{Batches: map[string]*sealedBatch{
		"b-fresh": {
			ID: "b-fresh", Kind: "modules", Config: sealedConfigCgo1, Status: "published",
			RequireDigest:  "d-retry",
			Published:      now.Add(-time.Hour).Unix(),
			Packages:       []string{"example.com/ok", "example.com/fail-fresh"},
			FailedPackages: []string{"example.com/fail-fresh"},
		},
		"b-old": {
			ID: "b-old", Kind: "modules", Config: sealedConfigCgo1, Status: "published",
			RequireDigest:  "d-retry",
			Published:      now.Add(-seedFailedFor - time.Hour).Unix(),
			Packages:       []string{"example.com/ok2", "example.com/fail-old"},
			FailedPackages: []string{"example.com/fail-old"},
		},
	}})
	sealedStateMu.Unlock()
	unk := q.unknownPackages(testKey, "d-retry", sealedConfigCgo1, []string{"example.com/ok", "example.com/fail-fresh", "example.com/ok2", "example.com/fail-old"})
	if strings.Join(unk, ",") != "example.com/fail-old" {
		t.Fatalf("unknownPackages = %v, want [example.com/fail-old]", unk)
	}
}

func TestSealedHelperRetriesAfterTransitiveMod404(t *testing.T) {
	bin := t.TempDir()
	attemptsFile := filepath.Join(t.TempDir(), "attempts")
	script := `#!/bin/sh
case "$1" in
env) echo go1.27.4 ;;
list)
  case "$*" in
  *" -m "*) echo '{"Path":"example.com/good","Version":"v1.0.0"}' ;;
  *)
    echo x >>` + attemptsFile + `
    if grep -q "example.com/poison" go.mod; then
      echo '{"ImportPath":"example.com/good/pkg","Error":{"Err":"example.com/poison@v0.2.0 requires github.com/missing/winonly@v0.5.2: reading http://127.0.0.1:7677/go/github.com/missing/winonly/@v/v0.5.2.mod: 404 Not Found"}}'
    else
      echo '{"ImportPath":"example.com/good/pkg","Name":"pkg","GoFiles":["a.go"],"Module":{"Path":"example.com/good","Version":"v1.0.0"}}'
    fi
    ;;
  esac ;;
test|vet) exit 0 ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	work := t.TempDir()
	var res seedHelperResult
	req := seedHelperRequest{
		Kind:        "modules",
		Config:      sealedConfigCgo1,
		GoDirective: "1.25.0",
		Requires: []modRequire{
			{Path: "example.com/good", Version: "v1.0.0"},
			{Path: "example.com/poison", Version: "v0.2.0", Indirect: true},
		},
		Packages: []string{"example.com/good/pkg"},
		CPUs:     1,
	}
	if err := seedHelperRun(req, &res, work); err != nil {
		t.Fatal(err)
	}
	if res.Selected != 1 || res.Compiled != 1 || len(res.FailedPackages) != 0 {
		t.Fatalf("expected retry to salvage package after pruning poison module, got %+v", res)
	}
	b, _ := os.ReadFile(attemptsFile)
	if lines := strings.Split(strings.TrimSpace(string(b)), "\n"); len(lines) != 2 {
		t.Fatalf("expected exactly 2 go list attempts (initial + 1 retry), got %d", len(lines))
	}
	gotMod, _ := os.ReadFile(filepath.Join(work, "go.mod"))
	if strings.Contains(string(gotMod), "example.com/poison") {
		t.Fatalf("poison module still in retried go.mod:\n%s", gotMod)
	}
}
