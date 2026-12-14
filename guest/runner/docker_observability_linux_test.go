package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNormalizeDockerRoute(t *testing.T) {
	cases := map[string]string{
		"/v1.47/containers/create":                 "/containers/create",
		"/v1.47/containers/abcdef123456/start":     "/containers/{id}/start",
		"/v1.44/containers/mp-tc-123/json":         "/containers/{id}/json",
		"/v1.47/containers/abcdef123456":           "/containers/{id}",
		"/v1.47/containers/json":                   "/containers/json",
		"/v1.47/networks/create":                   "/networks/create",
		"/v1.47/networks/net123/connect":           "/networks/{id}/connect",
		"/v1.47/volumes/my-vol":                    "/volumes/{id}",
		"/v1.47/images/alpine:3.23/json":           "/images/{id}/json",
		"/v1.47/images/ghcr.io/foo/bar:v1/json":    "/images/{id}/json",
		"/v1.47/exec/exec123/start":                "/exec/{id}/start",
		"/_ping":                                   "/_ping",
		"/v1.47/system/df":                         "/system/df",
		"/v1.47/build":                             "/build",
		"/v1.47/build/prune":                       "/build/prune",
		"/v1.47/commit":                            "/commit",
		"/v1.47/plugins":                           "/plugins",
		"/v1.47/plugins/my-name/json":              "/plugins/{id}/json",
		"/v1.47/distribution/alpine:3.23/json":     "/distribution/{id}/json",
		"/v1.47/micropod/metrics":                  "/micropod/metrics",
		"/v1.47/micropod/containers/summary":       "/micropod/containers/summary",
		"/micropod/caches/prune":                   "/micropod/caches/prune",
		"/micropod/caches/reclaim":                 "/micropod/caches/reclaim",
		"/micropod/caches/pressure":                "/micropod/caches/pressure",
		"/micropod/caches/proxy/stats":             "/micropod/caches/proxy/stats",
		"/micropod/caches/explain":                 "/micropod/caches/explain",
		"/micropod/caches/trim":                    "/micropod/caches/trim",
		"/micropod/caches/sealed/hash":             "/micropod/caches/sealed/hash",
		"/micropod/caches/sealed/retry":            "/micropod/caches/sealed/retry",
		"/micropod/caches/":                        "/micropod/caches",
		"/micropod/debug/ebpf/capabilities":        "/micropod/debug/ebpf/capabilities",
		"/micropod/debug/ebpf/capture":             "/micropod/debug/ebpf/capture",
		"/micropod/volumes/policy":                 "/micropod/volumes/policy",
		"/micropod/containers/import-image":        "/micropod/containers/import-image",
		"/micropod/containers/abc123/import-image": "/micropod/containers/{id}/import-image",
		"/v1.47/micropod/stats/containers":         "/micropod/stats/containers",
		"/v1.47/micropod/stats/containers/abc":     "/micropod/stats/containers/{id}",
		"/micropod/stats/families":                 "/micropod/stats/families",
		"/micropod/stats/machine":                  "/micropod/stats/machine",
		"/micropod/debug/pprof/heap":               "/micropod/debug/pprof",
		"/micropod/debug/containerd/pprof/heap":    "/micropod/debug/containerd/pprof",
		"/micropod/containers/abc123":              "/micropod/other",
		"/micropod/made-up":                        "/micropod/other",
	}
	for in, want := range cases {
		if got := normalizeDockerRoute(in); got != want {
			t.Fatalf("normalizeDockerRoute(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAPIMetricsCapturesIssuesAndTracesWithoutPollingNoise(t *testing.T) {
	var m apiMetrics
	now := time.Now()
	// Routine GET and HEAD 404 polling (Ryuk wait-for-removal, docker cp StatPath)
	// counts in 4xx + not_found_404_probes but does NOT flood recent_issues.
	m.recordHTTP("docker_api", "GET", "/v1.47/containers/abc123/json", 404, now, 2*time.Millisecond, "no such container")
	m.recordHTTP("docker_api", "HEAD", "/v1.47/containers/abc123/archive", 404, now, 1*time.Millisecond, "no such container path")
	// 409 conflict (e.g. concurrent Testcontainers Ryuk create race) IS recorded.
	m.recordHTTP("docker_api", "POST", "/v1.47/containers/create", 409, now, 4*time.Millisecond, `Conflict. The container name "/reaper_abc" is already in use`)
	// 501 unsupported IS recorded.
	m.recordHTTP("docker_api", "POST", "/v1.47/networks/n2/connect", 501, now, 3*time.Millisecond, "unsupported secondary network")
	// Slow non-streaming API call (>50ms) IS recorded.
	m.recordHTTP("docker_api", "POST", "/v1.47/containers/abc123/start", 204, now, 75*time.Millisecond, "")
	// Streaming call (>50ms) is NOT flagged as slow.
	m.recordHTTP("docker_api", "GET", "/v1.47/events", 200, now, 5*time.Second, "")
	// Streaming exec/grpc calls record per-route duration without flagging slow or poisoning global max.
	m.recordHTTP("docker_api", "POST", "/v1.47/exec/ex1/start", 200, now, 120*time.Millisecond, "")
	// Long-running maintenance / capture routes record per-route duration without flagging slow or poisoning global max.
	m.recordHTTP("docker_api", "POST", "/v1.47/micropod/caches/reclaim", 200, now, 30*time.Second, "")
	m.recordHTTP("docker_api", "POST", "/v1.47/micropod/debug/ebpf/capture", 200, now, 5*time.Second, "")

	snap, issues := m.snapshot()
	if snap["requests_total"].(uint64) != 9 {
		t.Fatalf("requests_total = %v, want 9", snap["requests_total"])
	}
	if snap["errors_4xx"].(uint64) != 3 || snap["not_found_404_probes"].(uint64) != 2 ||
		snap["conflicts_409"].(uint64) != 1 || snap["not_implemented_501"].(uint64) != 1 {
		t.Fatalf("unexpected error counters: %+v", snap)
	}
	if snap["slow_requests_total"].(uint64) != 1 {
		t.Fatalf("slow_requests_total = %v, want 1", snap["slow_requests_total"])
	}
	if gotMax := snap["max_duration_usec"].(int64); gotMax != (75 * time.Millisecond).Microseconds() {
		t.Fatalf("max_duration_usec = %d, want 75000 (maintenance/streaming must not poison global max)", gotMax)
	}
	routes := snap["routes"].(map[string]routeStats)
	if rs := routes["GET /containers/{id}/json"]; rs.NotFound404Probes != 1 {
		t.Fatalf("GET /containers/{id}/json not_found_404_probes = %d, want 1", rs.NotFound404Probes)
	}
	if rs := routes["POST /exec/{id}/start"]; rs.DurationUSTotal != (120 * time.Millisecond).Microseconds() {
		t.Fatalf("POST /exec/{id}/start duration_usec_total = %d, want 120000", rs.DurationUSTotal)
	}
	if rs := routes["POST /micropod/caches/reclaim"]; rs.DurationUSTotal != (30 * time.Second).Microseconds() {
		t.Fatalf("POST /micropod/caches/reclaim duration_usec_total = %d, want 30s", rs.DurationUSTotal)
	}
	if rs := routes["POST /micropod/debug/ebpf/capture"]; rs.DurationUSTotal != (5 * time.Second).Microseconds() {
		t.Fatalf("POST /micropod/debug/ebpf/capture duration_usec_total = %d, want 5s", rs.DurationUSTotal)
	}
	if len(issues) != 3 {
		t.Fatalf("len(issues) = %d, want 3: %+v", len(issues), issues)
	}
	if issues[0].Kind != "conflict" || issues[1].Kind != "unsupported" || issues[2].Kind != "slow" {
		t.Fatalf("unexpected issue kinds: %+v", issues)
	}

	otlp := m.renderOTLPTraces()
	raw, err := json.Marshal(otlp)
	if err != nil {
		t.Fatalf("marshal OTLP traces: %v", err)
	}
	var parsed struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					Name string `json:"name"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal OTLP traces: %v", err)
	}
	if len(parsed.ResourceSpans) != 1 || len(parsed.ResourceSpans[0].ScopeSpans[0].Spans) != 3 {
		t.Fatalf("unexpected OTLP trace span count: %s", raw)
	}
	m.clearTraces()
	otlp2 := m.renderOTLPTraces()
	raw2, _ := json.Marshal(otlp2)
	_ = json.Unmarshal(raw2, &parsed)
	if len(parsed.ResourceSpans[0].ScopeSpans[0].Spans) != 0 {
		t.Fatalf("expected 0 spans after clearTraces")
	}
}

// The batched container listing the host's list uses
// (/micropod/containers/summary) is one counted request, so one listing is
// one guest request on the guest's own counter (B24). Reading that counter
// (/micropod/metrics, the traces) does not change it, and made-up /micropod
// paths share one route key.
func TestAPIMetricsCountTheBatchedListingButNotTheirOwnReads(t *testing.T) {
	s := &dockerEngine{}
	serve := func(method, target string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
		return rec
	}
	type apiSnap struct {
		RequestsTotal uint64                `json:"requests_total"`
		Routes        map[string]routeStats `json:"routes"`
	}
	read := func() apiSnap {
		t.Helper()
		rec := serve("GET", "/v1.47/micropod/metrics")
		var v struct{ API apiSnap }
		if err := json.Unmarshal(rec.Body.Bytes(), &v); rec.Code != 200 || err != nil {
			t.Fatalf("metrics: %d %s %v", rec.Code, rec.Body, err)
		}
		return v.API
	}
	before := read()
	if rec := serve("GET", "/v1.47/micropod/containers/summary"); rec.Code != 200 {
		t.Fatalf("summary: %d %s", rec.Code, rec.Body)
	}
	after := read()
	if got := after.RequestsTotal - before.RequestsTotal; got != 1 {
		t.Fatalf("one listing counted as %d requests: %+v", got, after)
	}
	if got := after.Routes["GET /micropod/containers/summary"].Count; got != 1 {
		t.Fatalf("summary route count %d: %v", got, after.Routes)
	}
	serve("GET", "/micropod/traces")
	serve("POST", "/micropod/traces/clear")
	if again := read(); again.RequestsTotal != after.RequestsTotal {
		t.Fatalf("reading the metrics and traces counted: %d then %d", after.RequestsTotal, again.RequestsTotal)
	}
	for _, target := range []string{"/micropod/x1", "/v1.47/micropod/x2/y", "/micropod"} {
		serve("GET", target)
	}
	last := read()
	if got := last.RequestsTotal - after.RequestsTotal; got != 3 {
		t.Fatalf("made-up /micropod paths counted as %d requests", got)
	}
	for route := range last.Routes {
		switch route {
		case "GET /micropod/containers/summary", "GET /micropod/other":
		default:
			t.Fatalf("route key %q (keys %v)", route, last.Routes)
		}
	}
	if got := last.Routes["GET /micropod/other"].Count; got != 3 {
		t.Fatalf("made-up paths under %d keys: %v", got, last.Routes)
	}
}

// What the host polls to watch the engine (the update's health probe,
// machine status and rig health, CI health) is not recorded, so a dashboard
// polling it moves none of the counters, error counts or recent issues the
// engine is judged by. What callers ask of the engine is recorded.
func TestAPIMetricsLeaveTheHostsWatchReadsOut(t *testing.T) {
	var m apiMetrics
	at := time.Now()
	record := func(method, path string, status int, took time.Duration) {
		m.recordHTTP("docker_api", method, path, status, at, took, "")
	}
	// A CI health poll of an engine without BuildKit, and a slow inventory.
	record("GET", "/v1.47/micropod/buildkit", 503, time.Millisecond)
	record("GET", "/micropod/storage", 200, time.Millisecond)
	record("GET", "/micropod/caches", 200, 80*time.Millisecond)
	record("GET", "/micropod/caches", 500, time.Millisecond)
	record("GET", "/micropod/caches/pressure", 200, time.Millisecond) // an admission gate's poll
	record("GET", "/micropod/metrics", 200, time.Millisecond)
	record("POST", "/micropod/traces/clear", 200, time.Millisecond)
	snap, issues := m.snapshot()
	if snap["requests_total"] != uint64(0) || snap["errors_5xx"] != uint64(0) || snap["slow_requests_total"] != uint64(0) ||
		len(issues) != 0 || len(snap["routes"].(map[string]routeStats)) != 0 {
		t.Fatalf("watching the engine was recorded: %+v, issues %+v", snap, issues)
	}

	record("GET", "/_ping", 200, time.Millisecond)
	record("GET", "/v1.47/micropod/containers/summary", 200, time.Millisecond)
	record("POST", "/micropod/caches/prune", 200, time.Millisecond)
	record("DELETE", "/micropod/caches", 500, time.Millisecond)
	record("GET", "/micropod/caches/dedupe", 200, 80*time.Millisecond)
	snap, issues = m.snapshot()
	routes := snap["routes"].(map[string]routeStats)
	if snap["requests_total"] != uint64(5) || snap["errors_5xx"] != uint64(1) || snap["slow_requests_total"] != uint64(1) || len(issues) != 2 {
		t.Fatalf("caller requests: %+v, issues %+v", snap, issues)
	}
	for _, key := range []string{"GET /_ping", "GET /micropod/containers/summary", "POST /micropod/caches/prune", "DELETE /micropod/caches", "GET /micropod/caches/dedupe"} {
		if routes[key].Count != 1 {
			t.Fatalf("%s counted %d times: %v", key, routes[key].Count, routes)
		}
	}
}

func TestReaperMetricsAndStatusRecorder(t *testing.T) {
	var r reaperMetrics
	r.sessionsStarted.Add(1)
	r.activeSessions.Add(1)
	r.recordDelete("containers", 12*time.Millisecond, nil)
	r.recordDelete("networks", 5*time.Millisecond, nil)
	r.recordDelete("volumes", 3*time.Millisecond, nil)
	r.recordDelete("containers", 8*time.Millisecond, fail(500, "boom"))
	r.activeSessions.Add(-1)
	r.sessionsClosed.Add(1)

	snap := r.snapshot()
	if snap["containers_reaped"].(uint64) != 1 || snap["networks_reaped"].(uint64) != 1 ||
		snap["volumes_reaped"].(uint64) != 1 || snap["reap_errors"].(uint64) != 1 ||
		snap["active_sessions"].(int64) != 0 || snap["sessions_closed"].(uint64) != 1 {
		t.Fatalf("unexpected reaper snapshot: %+v", snap)
	}

	rr := httptest.NewRecorder()
	sr := &statusRecorder{ResponseWriter: rr}
	sr.WriteHeader(http.StatusCreated)
	_, _ = sr.Write([]byte("ok"))
	if sr.status != http.StatusCreated {
		t.Fatalf("statusRecorder captured %d, want 201", sr.status)
	}
}

func TestStartingPhaseMapsToValidDockerStatus(t *testing.T) {
	c := &dockerContainer{dockerRecord: dockerRecord{ID: "abc", Name: "reaper_test", Phase: "starting"}}
	if got := c.dockerStatus(); got != "created" {
		t.Fatalf("initial starting status = %q, want created", got)
	}
	if state := c.inspect()["State"].(map[string]any); state["Status"] != "created" || state["Running"] != false {
		t.Fatalf("inspect during initial start = %+v", state)
	}
	c.Exits = 1
	if got := c.dockerStatus(); got != "exited" {
		t.Fatalf("restart starting status = %q, want exited", got)
	}
	c.Phase = "running"
	if got := c.dockerStatus(); got != "running" {
		t.Fatalf("running status = %q, want running", got)
	}
}

func TestIsRyukImageRecognizesMirrorsAndDigests(t *testing.T) {
	good := []string{
		"testcontainers/ryuk:0.11.0",
		"docker.io/testcontainers/ryuk:0.14.0",
		"mirror.gcr.io/testcontainers/ryuk:0.11.0",
		"registry.internal:5000/org/mirror/testcontainers/ryuk:0.14.0",
		"testcontainers/ryuk@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"ghcr.io/testcontainers/ryuk:0.11.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	for _, img := range good {
		if !isRyukImage(img) {
			t.Errorf("isRyukImage(%q) = false, want true", img)
		}
	}
	bad := []string{
		"",
		"testcontainers/ryuk",
		"mirror.gcr.io/testcontainers/ryuk",
		"testcontainers/not-ryuk:0.11.0",
		"alpine:latest",
		"evil.example/fake-testcontainers/ryuk:1",
	}
	for _, img := range bad {
		if isRyukImage(img) {
			t.Errorf("isRyukImage(%q) = true, want false", img)
		}
	}
}
