package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWave4BJanitorHasWorkSkipsUnderBudgetAndDetectsExpiredMeta(t *testing.T) {
	r := newJanitorRig(t, 100<<20, 1<<20, `{"mode":"auto","maxBytes":10485760,"maxAgeDays":7}`)
	r.store("default", "gomod", 64<<10, time.Hour)

	pol := r.eng.cachePolicy.get()
	total, free, ok := cacheDiskSpace()
	if !ok {
		t.Fatal("cacheDiskSpace returned !ok")
	}
	if r.eng.janitorHasWork(pol, total, free, true) {
		t.Fatalf("janitorHasWork = true for fresh 64 KiB store under 10 MiB budget, want false")
	}

	// Age the .meta timestamp past maxAgeDays: janitorHasWork must detect it via
	// .meta stat without requiring whole-store walks.
	ts := time.Now().Add(-10 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(cacheRoot, ".meta", "default", "gomod.used"), ts, ts); err != nil {
		t.Fatal(err)
	}
	if !hasExpiredCacheUnit(7) {
		t.Fatal("hasExpiredCacheUnit(7) = false after aging unit 10d, want true")
	}
	if !r.eng.janitorHasWork(pol, total, free, true) {
		t.Fatal("janitorHasWork = false for 10d expired unit with maxAgeDays=7, want true")
	}

	// Restore fresh timestamp and lower budget below disk usage -> must trigger.
	now := time.Now()
	if err := os.Chtimes(filepath.Join(cacheRoot, ".meta", "default", "gomod.used"), now, now); err != nil {
		t.Fatal(err)
	}
	pol.MaxBytes = 32 << 10
	if !r.eng.janitorHasWork(pol, total, free, true) {
		t.Fatal("janitorHasWork = false when disk used exceeds MaxBytes, want true")
	}
}

func TestWave4BPruneNoopPreservesInspectCache(t *testing.T) {
	r := newJanitorRig(t, 100<<20, 1<<20, `{"mode":"auto","maxBytes":10485760}`)
	r.store("default", "gomod", 32<<10, time.Hour)

	// Populate cacheInspectFlight & idleCacheUnitStats via inspectCachesShared.
	_ = r.eng.inspectCachesShared(true, true)
	beforeGen := idleCacheUnitGen.Load()
	r.eng.cacheInspectFlight.mu.Lock()
	beforeAt := r.eng.cacheInspectFlight.cachedAt
	r.eng.cacheInspectFlight.mu.Unlock()
	if beforeAt.IsZero() {
		t.Fatal("expected inspectCachesShared(true, true) to populate cacheInspectFlight.cachedAt")
	}

	// Dry-run and no-op live prune must NOT invalidate cacheInspectFlight or idleCacheUnitGen.
	if _, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{DryRun: true, OlderThanSecs: 1}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{OlderThanSecs: 7200}, 0); err != nil {
		t.Fatal(err)
	}
	r.eng.cacheInspectFlight.mu.Lock()
	afterNoopAt := r.eng.cacheInspectFlight.cachedAt
	r.eng.cacheInspectFlight.mu.Unlock()
	if idleCacheUnitGen.Load() != beforeGen || afterNoopAt.IsZero() {
		t.Fatalf("no-op/dry-run prune invalidated inspect cache: gen %d->%d cachedAt=%v", beforeGen, idleCacheUnitGen.Load(), afterNoopAt)
	}

	// Actual eviction MUST invalidate cacheInspectFlight and bump idleCacheUnitGen.
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{OlderThanSecs: 1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.EvictedUnits == 0 {
		t.Fatal("expected prune to evict aged unit")
	}
	r.eng.cacheInspectFlight.mu.Lock()
	afterEvictAt := r.eng.cacheInspectFlight.cachedAt
	r.eng.cacheInspectFlight.mu.Unlock()
	if idleCacheUnitGen.Load() <= beforeGen || !afterEvictAt.IsZero() {
		t.Fatalf("evicting prune did not invalidate inspect cache: gen %d->%d cachedAt=%v", beforeGen, idleCacheUnitGen.Load(), afterEvictAt)
	}
}

func TestWave4BDepProxyCancelGuardDetachedSingleflightNegCacheSumdbAndNpm(t *testing.T) {
	if shouldFallbackRigUpstream(0, context.Canceled) {
		t.Fatal("context.Canceled must not trip rig proxy fallback")
	}
	if !shouldFallbackRigUpstream(0, context.DeadlineExceeded) {
		t.Fatal("context.DeadlineExceeded should trip rig proxy fallback")
	}
	if !shouldFallbackRigUpstream(http.StatusBadGateway, io.ErrUnexpectedEOF) {
		t.Fatal("502 Bad Gateway with error should trip rig proxy fallback")
	}
	if shouldFallbackRigUpstream(http.StatusNotFound, io.ErrUnexpectedEOF) {
		t.Fatal("404 Not Found must not trip rig proxy fallback")
	}

	base := t.TempDir()
	oldRoot := cacheRoot
	cacheRoot = base
	t.Cleanup(func() { cacheRoot = oldRoot })

	var slowHits, missingHits, sumdbHits, npmHits atomic.Int32
	slowStarted := make(chan struct{}, 1)
	allowSlowFinish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/example.com/slow/@v/v1.0.0.info":
			slowHits.Add(1)
			select {
			case slowStarted <- struct{}{}:
			default:
			}
			<-allowSlowFinish
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Version":"v1.0.0"}`))
		case "/example.com/missing/@v/v1.0.0.info":
			missingHits.Add(1)
			http.NotFound(w, r)
		case "/lookup/example.com@v1.0.0":
			sumdbHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("1\nexample.com v1.0.0 h1:abc=\n"))
		case "/@scope%2fpkg", "/@scope%2Fpkg", "/@scope/pkg":
			npmHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"@scope/pkg","versions":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	dp := newDepProxyServer(base, upstream.URL, upstream.URL, upstream.URL)
	srv := httptest.NewServer(dp)
	defer srv.Close()

	// 1. Detached singleflight: first caller cancels mid-flight, second caller
	//    still completes with 200 OK from the single upstream fetch.
	ctx1, cancel1 := context.WithCancel(context.Background())
	req1, _ := http.NewRequestWithContext(ctx1, http.MethodGet, srv.URL+"/go/example.com/slow/@v/v1.0.0.info", nil)
	done1 := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req1)
		if resp != nil {
			resp.Body.Close()
		}
		done1 <- err
	}()
	<-slowStarted
	done2 := make(chan int, 1)
	go func() {
		resp, err := http.Get(srv.URL + "/go/example.com/slow/@v/v1.0.0.info")
		if err != nil {
			done2 <- -1
			return
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		done2 <- resp.StatusCode
	}()
	// Give caller 2 a moment to join singleflight, then cancel caller 1 and release upstream.
	time.Sleep(20 * time.Millisecond)
	cancel1()
	<-done1
	close(allowSlowFinish)
	if code := <-done2; code != http.StatusOK {
		t.Fatalf("second singleflight caller got status %d after first caller canceled, want 200", code)
	}
	if hits := slowHits.Load(); hits != 1 {
		t.Fatalf("slow upstream hits = %d, want 1", hits)
	}

	// 2. Go 404 negative cache: second identical request must not hit upstream.
	for i := 0; i < 2; i++ {
		resp, err := http.Get(srv.URL + "/go/example.com/missing/@v/v1.0.0.info")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("missing request %d status = %d, want 404", i, resp.StatusCode)
		}
	}
	if hits := missingHits.Load(); hits != 1 {
		t.Fatalf("missing Go 404 upstream hits = %d, want 1 (negative cached)", hits)
	}

	// 3. /cache-only/sumdb/... returns 404 on miss without calling upstream.
	resp, err := http.Get(srv.URL + "/cache-only/sumdb/lookup/example.com@v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || sumdbHits.Load() != 0 {
		t.Fatalf("cache-only sumdb miss: status=%d upstreamHits=%d, want 404/0", resp.StatusCode, sumdbHits.Load())
	}

	// 4. Scoped npm packument canonicalization: %2F and %2f share one cache key.
	for _, p := range []string{"/npm/@scope%2Fpkg", "/npm/@scope%2fpkg"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", p, resp.StatusCode)
		}
	}
	if hits := npmHits.Load(); hits != 1 {
		t.Fatalf("scoped npm upstream hits across %%2F/%%2f = %d, want 1", hits)
	}
}

func TestWave4BContainersByNameIndexAndConcurrentRWMutex(t *testing.T) {
	s := &dockerEngine{
		containers:       map[string]*dockerContainer{},
		containersByName: map[string]*dockerContainer{},
	}
	c := &dockerContainer{
		dockerRecord: dockerRecord{
			ID:      strings.Repeat("a", 64),
			Name:    "worker-1",
			Phase:   "running",
			Created: time.Now(),
			Config:  dockerConfig{Image: "alpine:3.20"},
		},
		changed: make(chan struct{}),
	}
	s.mu.Lock()
	s.containers[c.ID] = c
	s.indexContainerNameLocked(c)
	got, err := s.resolveContainerLocked("", "worker-1")
	if err != nil || got != c {
		s.mu.Unlock()
		t.Fatalf("resolveContainerLocked(worker-1) = %v, %v", got, err)
	}
	// Rename keeps index consistent.
	s.unindexContainerNameLocked(c, c.Name)
	c.Name = "worker-2"
	s.indexContainerNameLocked(c)
	if _, err := s.resolveContainerLocked("", "worker-1"); err == nil {
		s.mu.Unlock()
		t.Fatal("stale container name still resolved after unindex")
	}
	got, err = s.resolveContainerLocked("", "worker-2")
	s.mu.Unlock()
	if err != nil || got != c {
		t.Fatalf("resolveContainerLocked(worker-2) = %v, %v", got, err)
	}

	// Concurrent GET /containers/{id}/json reads under RWMutex.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/v1.47/containers/worker-2/json", nil)
				s.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("GET /containers/worker-2/json status = %d, want 200", rec.Code)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestWave4BFilterEffectiveUnsetEnvAndNeedsOCISpecDefaultShm(t *testing.T) {
	got := filterEffectiveUnsetEnv(
		[]string{"ABSENT_VAR", "FROM_IMAGE", "PATH", "OTHER_ABSENT"},
		[]string{"FROM_IMAGE=1", "KEEP_ME=2"},
	)
	if !slices.Equal(got, []string{"FROM_IMAGE", "PATH"}) {
		t.Fatalf("filterEffectiveUnsetEnv = %v, want [FROM_IMAGE PATH]", got)
	}
	// Unknown (empty) imageEnv preserves unset list conservatively.
	raw := []string{"FOO", "BAR"}
	if got := filterEffectiveUnsetEnv(raw, nil); !slices.Equal(got, raw) {
		t.Fatalf("filterEffectiveUnsetEnv with empty imageEnv = %v, want %v", got, raw)
	}

	// Default 64 MiB shm without memory limit matches CRI's pod /dev/shm.
	var cfg dockerConfig
	cfg.HostConfig.ShmSize = dockerShmDefault
	if cfg.needsOCISpec() {
		t.Fatal("needsOCISpec = true for default 64 MiB ShmSize with Memory=0, want false")
	}
	var cfgCustomShm dockerConfig
	cfgCustomShm.HostConfig.ShmSize = 128 << 20
	if !cfgCustomShm.needsOCISpec() {
		t.Fatal("needsOCISpec = false for custom 128 MiB ShmSize, want true")
	}
	var cfgMem dockerConfig
	cfgMem.HostConfig.ShmSize = dockerShmDefault
	cfgMem.HostConfig.Memory = 512 << 20
	if !cfgMem.needsOCISpec() {
		t.Fatal("needsOCISpec = false for ShmSize with Memory limit, want true")
	}
}

func TestWave4BStatsNaNStringAndFamilySingleBucketAndBudgetEviction(t *testing.T) {
	r := newStatsRig(t, `{"mode":"auto"}`)
	c1 := r.container(strings.Repeat("1", 64), "job-a", "", map[string]string{
		familyLabel:      "ci",
		"unrelated.blob": "drop-me",
	})
	c2 := r.container(strings.Repeat("2", 64), "job-b", "", map[string]string{
		familyLabel: "ci",
	})
	r.run(c1, statsRuntimeID(1))
	r.run(c2, statsRuntimeID(2))
	r.cgroup(statsRuntimeID(1), cgroupCounters{usageUsec: 1_000_000, mem: 100 << 20, pids: 5})
	r.cgroup(statsRuntimeID(2), cgroupCounters{usageUsec: 2_000_000, mem: 200 << 20, pids: 7})
	// Pass 1: rate columns are unknown (NaN) -> tests NaN serialization.
	r.pass(5 * time.Second)

	// nan=string emits "NaN" in repeated series arrays (directly decodable by
	// SwiftProtobuf) while keeping singular latest optional fields as null.
	recStr := httptest.NewRecorder()
	reqStr := httptest.NewRequest(http.MethodGet, "/micropod/stats/containers?since=5m&nan=string", nil)
	r.s.ServeHTTP(recStr, reqStr)
	if recStr.Code != http.StatusOK {
		t.Fatalf("GET stats?nan=string status=%d body=%s", recStr.Code, recStr.Body.String())
	}
	bodyStr := recStr.Body.String()
	if !strings.Contains(bodyStr, `"cpu_cores":["NaN"`) {
		t.Fatalf("expected series \"cpu_cores\":[\"NaN\"...] in nan=string payload, got: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, `"cpu_cores":null`) {
		t.Fatalf("expected latest singular \"cpu_cores\":null in nan=string payload, got: %s", bodyStr)
	}

	// Default (omitted nan) emits null in series arrays too.
	recNull := httptest.NewRecorder()
	reqNull := httptest.NewRequest(http.MethodGet, "/micropod/stats/containers?since=5m", nil)
	r.s.ServeHTTP(recNull, reqNull)
	if recNull.Code != http.StatusOK {
		t.Fatalf("GET stats status=%d", recNull.Code)
	}
	if !strings.Contains(recNull.Body.String(), `"cpu_cores":[null`) {
		t.Fatalf("expected series \"cpu_cores\":[null...] in default payload")
	}

	// Invalid nan value returns 400.
	recBad := httptest.NewRecorder()
	r.s.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/micropod/stats/containers?nan=bogus", nil))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("GET stats?nan=bogus status=%d, want 400", recBad.Code)
	}

	// Pass 2: verify family series sums match container series (single-bucket reuse)
	// and cached defaultLabels filtered unrelated labels.
	r.cgroup(statsRuntimeID(1), cgroupCounters{usageUsec: 6_000_000, mem: 150 << 20, pids: 6})
	r.cgroup(statsRuntimeID(2), cgroupCounters{usageUsec: 7_000_000, mem: 250 << 20, pids: 8})
	r.pass(5 * time.Second)

	rec2 := httptest.NewRecorder()
	r.s.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/micropod/stats/containers?since=1m&fields=mem_bytes,pids", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET stats pass 2 status=%d", rec2.Code)
	}
	var parsed struct {
		Containers []struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
			Series struct {
				MemBytes []*float64 `json:"mem_bytes"`
				Pids     []*float64 `json:"pids"`
			} `json:"series"`
		} `json:"containers"`
		Families []struct {
			Name   string `json:"name"`
			Series struct {
				MemBytes []*float64 `json:"mem_bytes"`
				Pids     []*float64 `json:"pids"`
			} `json:"series"`
		} `json:"families"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Containers) != 2 || len(parsed.Families) != 1 {
		t.Fatalf("got %d containers, %d families, want 2, 1", len(parsed.Containers), len(parsed.Families))
	}
	for _, c := range parsed.Containers {
		if _, leaked := c.Labels["unrelated.blob"]; leaked {
			t.Fatalf("cached defaultLabels leaked unrelated label on %s", c.Name)
		}
		if c.Labels[familyLabel] != "ci" {
			t.Fatalf("cached defaultLabels missing familyLabel on %s: %v", c.Name, c.Labels)
		}
	}
	last := len(parsed.Families[0].Series.Pids) - 1
	if parsed.Families[0].Series.Pids[last] == nil || *parsed.Families[0].Series.Pids[last] != 14 {
		t.Fatalf("family pids sum = %v, want 14", parsed.Families[0].Series.Pids[last])
	}

	// Verify budgetLocked evicts oldest exited entries first in deterministic order.
	r.cs.mu.Lock()
	eOld := &statsEntry{
		id: "exited-old", ended: r.now.Add(-20 * time.Minute), gone: true,
		series: newStatsSeries(containerFields[:], 64, 16),
	}
	eNew := &statsEntry{
		id: "exited-new", ended: r.now.Add(-5 * time.Minute), gone: true,
		series: newStatsSeries(containerFields[:], 64, 16),
	}
	var sample [containerFieldCount]float32
	eOld.series.add(r.now.UnixMilli(), sample[:])
	eNew.series.add(r.now.UnixMilli(), sample[:])
	r.cs.entries[eOld.id] = eOld
	r.cs.entries[eNew.id] = eNew
	// Budget just tight enough to force evicting exactly one exited series.
	total := int64(r.cs.machine.bytes())
	for _, e := range r.cs.entries {
		if e.series != nil {
			total += int64(e.series.bytes())
		}
	}
	pol := defaultStatsPolicy()
	pol.maxMemory = total - 1
	r.cs.budgetLocked(pol)
	_, oldStillPresent := r.cs.entries[eOld.id]
	_, newStillPresent := r.cs.entries[eNew.id]
	r.cs.mu.Unlock()
	if oldStillPresent {
		t.Fatal("budgetLocked failed to evict oldest exited entry first")
	}
	if !newStillPresent {
		t.Fatal("budgetLocked evicted newer exited entry when evicting oldest was sufficient")
	}
}
