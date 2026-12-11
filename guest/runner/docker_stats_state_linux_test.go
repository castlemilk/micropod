package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// statsRuntime is CRI as the stats route reads it: ContainerStats answers
// from stats (call n, from 1), ContainerStatus from state.
type statsRuntime struct {
	cri.RuntimeServiceClient
	mu          sync.Mutex
	calls       int
	stats       func(call int) (*cri.ContainerStatsResponse, error)
	state       func() (*cri.ContainerStatusResponse, error)
	statusCalls int
}

func (f *statsRuntime) ContainerStats(context.Context, *cri.ContainerStatsRequest, ...grpc.CallOption) (*cri.ContainerStatsResponse, error) {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	return f.stats(n)
}

func (f *statsRuntime) ContainerStatus(_ context.Context, req *cri.ContainerStatusRequest, _ ...grpc.CallOption) (*cri.ContainerStatusResponse, error) {
	f.mu.Lock()
	f.statusCalls++
	f.mu.Unlock()
	if req.GetVerbose() { // kernelStats: no task pid in these tests
		return &cri.ContainerStatusResponse{Status: &cri.ContainerStatus{Id: req.GetContainerId()}}, nil
	}
	if f.state == nil {
		return &cri.ContainerStatusResponse{Status: &cri.ContainerStatus{Id: req.GetContainerId(), State: cri.ContainerState_CONTAINER_RUNNING}}, nil
	}
	return f.state()
}

func criSample(cpu uint64) *cri.ContainerStatsResponse {
	return &cri.ContainerStatsResponse{Stats: &cri.ContainerStats{
		Cpu:    &cri.CpuUsage{Timestamp: time.Now().UnixNano(), UsageCoreNanoSeconds: &cri.UInt64Value{Value: cpu}},
		Memory: &cri.MemoryUsage{UsageBytes: &cri.UInt64Value{Value: 4096}, WorkingSetBytes: &cri.UInt64Value{Value: 2048}},
	}}
}

func criState(state cri.ContainerState) func() (*cri.ContainerStatusResponse, error) {
	return func() (*cri.ContainerStatusResponse, error) {
		return &cri.ContainerStatusResponse{Status: &cri.ContainerStatus{State: state}}, nil
	}
}

func statsEngine(t *testing.T, rt *statsRuntime, c *dockerContainer) *dockerEngine {
	t.Helper()
	s := &dockerEngine{node: node{runtime: rt}, containers: map[string]*dockerContainer{}}
	if c != nil {
		s.containers[c.ID] = c
	}
	return s
}

func statsContainer(phase, runtimeID string) *dockerContainer {
	c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), Name: "svc", Phase: phase, RuntimeID: runtimeID,
		Created: time.Unix(100, 0)}}
	if phase != "created" {
		c.Started = time.Unix(200, 0)
	}
	return c
}

type statsDoc struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Read     time.Time `json:"read"`
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64 `json:"usage"`
	} `json:"memory_stats"`
}

// getStats serves GET /containers/{id}/stats and decodes every document of
// the answer.
func getStats(t *testing.T, s *dockerEngine, ctx context.Context, id, query string) (int, []statsDoc, string) {
	t.Helper()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1.47/containers/"+id+"/stats"+query, nil).WithContext(ctx))
	var docs []statsDoc
	if w.Code == http.StatusOK {
		sc := bufio.NewScanner(strings.NewReader(w.Body.String()))
		for sc.Scan() {
			var d statsDoc
			if err := json.Unmarshal(sc.Bytes(), &d); err != nil {
				t.Fatalf("stats document %q: %v", sc.Text(), err)
			}
			docs = append(docs, d)
		}
	}
	return w.Code, docs, w.Body.String()
}

// serverErrors is what the engine's API counters and recent issues hold
// against the stats route.
func serverErrors(s *dockerEngine) (errors5xx any, issues int) {
	summary, recent := s.metrics.api.snapshot()
	for _, i := range recent {
		if strings.Contains(i.Route, "stats") {
			issues++
		}
	}
	return summary["errors_5xx"], issues
}

func withStatsTick(t *testing.T, tick func(n int) bool) {
	t.Helper()
	old := statsTick
	n := 0
	statsTick = func(ctx context.Context) bool {
		n++
		ok := tick(n)
		return ok && ctx.Err() == nil
	}
	t.Cleanup(func() { statsTick = old })
}

// A one-shot read is Docker's: 404 for a container that does not exist, the
// counters of a running one, and 200 with the empty sample (zero read time,
// zero counters, its name and ID) for one that exists without a running
// task: created, exited, or whose task went between the engine's record and
// CRI's answer (CRI's empty metrics list or its container not found), and
// one whose task runs without counters yet. None of them is a server error
// in the engine's counters or recent issues.
func TestStatsOfAContainerThatIsNotRunningIsDockersEmptySample(t *testing.T) {
	taskGoneMetrics := status.Error(codes.Unknown, "unexpected metrics response: []")
	criContainerGone := status.Error(codes.NotFound, "failed to find container: not found")
	for _, tc := range []struct {
		name       string
		c          *dockerContainer
		stats      func(int) (*cri.ContainerStatsResponse, error)
		state      func() (*cri.ContainerStatusResponse, error)
		wantSample bool
		wantCRI    bool
	}{
		{name: "running", c: statsContainer("running", "rt"), stats: func(int) (*cri.ContainerStatsResponse, error) { return criSample(5_000), nil },
			wantSample: true, wantCRI: true},
		{name: "created", c: statsContainer("created", "")},
		{name: "starting", c: statsContainer("starting", "")},
		{name: "exited", c: statsContainer("exited", "")},
		{name: "dead", c: statsContainer("dead", "")},
		// The engine knows the process exited; its teardown is under way
		// and the record still says running: CRI is not asked.
		{name: "task ended, teardown under way", c: func() *dockerContainer {
			c := statsContainer("running", "rt")
			c.taskEnded = true
			return c
		}()},
		{name: "task gone: empty metrics, CRI exited", c: statsContainer("running", "rt"),
			stats: func(int) (*cri.ContainerStatsResponse, error) { return nil, taskGoneMetrics },
			state: criState(cri.ContainerState_CONTAINER_EXITED), wantCRI: true},
		// containerd's task is gone before CRI's status catches up with the
		// exit (the two 500s the throwaway machine still answered).
		{name: "task gone: empty metrics, CRI still says running", c: statsContainer("running", "rt"),
			stats: func(int) (*cri.ContainerStatsResponse, error) { return nil, taskGoneMetrics },
			state: criState(cri.ContainerState_CONTAINER_RUNNING), wantCRI: true},
		{name: "task gone: CRI exited, other error", c: statsContainer("running", "rt"),
			stats: func(int) (*cri.ContainerStatsResponse, error) {
				return nil, status.Error(codes.Unknown, "failed to decode metrics")
			},
			state: criState(cri.ContainerState_CONTAINER_EXITED), wantCRI: true},
		{name: "task gone: CRI container not found", c: statsContainer("running", "rt"),
			stats: func(int) (*cri.ContainerStatsResponse, error) { return nil, criContainerGone },
			state: func() (*cri.ContainerStatusResponse, error) { return nil, criContainerGone }, wantCRI: true},
		{name: "running, no counters yet", c: statsContainer("running", "rt"),
			stats: func(int) (*cri.ContainerStatsResponse, error) {
				return &cri.ContainerStatsResponse{Stats: &cri.ContainerStats{}}, nil
			},
			wantCRI: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &statsRuntime{stats: tc.stats, state: tc.state}
			if rt.stats == nil {
				rt.stats = func(int) (*cri.ContainerStatsResponse, error) {
					return nil, errors.New("CRI was asked for the counters of a container with no task")
				}
			}
			s := statsEngine(t, rt, tc.c)
			code, docs, body := getStats(t, s, context.Background(), tc.c.ID, "?stream=false")
			if code != http.StatusOK || len(docs) != 1 {
				t.Fatalf("stats = %d with %d documents: %s", code, len(docs), body)
			}
			d := docs[0]
			if d.ID != tc.c.ID || d.Name != "/svc" {
				t.Errorf("document names %q %q, want the container's ID and /svc", d.ID, d.Name)
			}
			if tc.wantSample {
				if d.Read.IsZero() || d.CPUStats.CPUUsage.TotalUsage != 5_000 || d.MemoryStats.Usage != 4096 {
					t.Errorf("running sample %+v, want CRI's counters", d)
				}
			} else {
				if !d.Read.IsZero() || d.CPUStats.CPUUsage.TotalUsage != 0 || d.MemoryStats.Usage != 0 {
					t.Errorf("not-running sample %+v, want a zero read time and zero counters", d)
				}
				if !strings.Contains(body, `"read":"0001-01-01T00:00:00Z"`) || !strings.Contains(body, `"memory_stats":{}`) {
					t.Errorf("not-running body %s, want Docker's empty sample", body)
				}
			}
			if asked := rt.calls > 0; asked != tc.wantCRI {
				t.Errorf("CRI asked for counters: %v, want %v", asked, tc.wantCRI)
			}
			if e5, issues := serverErrors(s); e5 != uint64(0) || issues != 0 {
				t.Errorf("errors_5xx %v and %d recent stats issues, want none", e5, issues)
			}
		})
	}

	// A container that does not exist: 404, which the engine counts as a
	// client's miss, not a server error or an issue.
	s := statsEngine(t, &statsRuntime{}, nil)
	if code, _, body := getStats(t, s, context.Background(), "nope", "?stream=false"); code != http.StatusNotFound {
		t.Fatalf("stats of a missing container = %d %s, want 404", code, body)
	}
	if e5, issues := serverErrors(s); e5 != uint64(0) || issues != 0 {
		t.Errorf("a missing container: errors_5xx %v and %d recent issues, want none", e5, issues)
	}
}

// A CRI that fails to sample a task it says runs is still a failure: the
// container is not taken for exited when CRI cannot say it is.
func TestStatsWhenCRIFailsForARunningTaskIsAnError(t *testing.T) {
	down := status.Error(codes.Unavailable, "connection refused")
	for name, state := range map[string]func() (*cri.ContainerStatusResponse, error){
		"CRI says running":  criState(cri.ContainerState_CONTAINER_RUNNING),
		"CRI status fails":  func() (*cri.ContainerStatusResponse, error) { return nil, down },
		"CRI state unknown": criState(cri.ContainerState_CONTAINER_UNKNOWN),
	} {
		t.Run(name, func(t *testing.T) {
			rt := &statsRuntime{stats: func(int) (*cri.ContainerStatsResponse, error) { return nil, down }, state: state}
			c := statsContainer("running", "rt")
			s := statsEngine(t, rt, c)
			if code, _, body := getStats(t, s, context.Background(), c.ID, "?stream=false"); code != http.StatusInternalServerError {
				t.Fatalf("stats = %d %s, want 500", code, body)
			}
		})
	}
}

// A stream follows the container: counters every tick while it runs, then
// at its exit (the record moves on, or CRI's task goes first) the empty
// sample once and the end of the stream, a 200 throughout.
func TestStatsStreamAcrossAnExitEndsCleanly(t *testing.T) {
	for _, how := range []string{"record", "cri"} {
		t.Run(how, func(t *testing.T) {
			c := statsContainer("running", "rt")
			var s *dockerEngine
			rt := &statsRuntime{state: criState(cri.ContainerState_CONTAINER_RUNNING)}
			rt.stats = func(call int) (*cri.ContainerStatsResponse, error) {
				if call <= 2 {
					return criSample(uint64(call) * 1000), nil
				}
				if how == "record" {
					return nil, errors.New("CRI was asked after the record said exited")
				}
				// containerd's task went; CRI's status still says running.
				return nil, status.Error(codes.Unknown, "unexpected metrics response: []")
			}
			s = statsEngine(t, rt, c)
			withStatsTick(t, func(n int) bool {
				if n == 2 && how == "record" {
					s.mu.Lock()
					c.RuntimeID, c.Phase, c.Finished = "", "exited", time.Unix(300, 0)
					s.mu.Unlock()
				}
				return n < 10
			})
			code, docs, body := getStats(t, s, context.Background(), c.ID, "?stream=true")
			if code != http.StatusOK || len(docs) != 3 {
				t.Fatalf("stream = %d with %d documents, want 200 with 3: %s", code, len(docs), body)
			}
			if docs[0].CPUStats.CPUUsage.TotalUsage != 1000 || docs[1].CPUStats.CPUUsage.TotalUsage != 2000 || docs[0].Read.IsZero() {
				t.Errorf("running frames %+v %+v, want CRI's counters", docs[0], docs[1])
			}
			if !docs[2].Read.IsZero() || docs[2].ID != c.ID {
				t.Errorf("last frame %+v, want the empty sample", docs[2])
			}
			if e5, issues := serverErrors(s); e5 != uint64(0) || issues != 0 {
				t.Errorf("errors_5xx %v and %d recent stats issues, want none", e5, issues)
			}
		})
	}
}

// A stream opened before the container starts (the Cuttlefish attempt
// collector opens its stream after the create) sends the empty sample every
// tick until the start and the counters from then on, as Docker's does,
// instead of a 409 that sends the client to polling; it ends when the client
// goes, or when the container is removed.
func TestStatsStreamWaitsForTheStart(t *testing.T) {
	c := statsContainer("created", "")
	rt := &statsRuntime{stats: func(call int) (*cri.ContainerStatsResponse, error) { return criSample(uint64(call) * 7), nil }}
	s := statsEngine(t, rt, c)
	withStatsTick(t, func(n int) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch n {
		case 2:
			c.Phase = "starting"
		case 3:
			c.RuntimeID, c.Phase, c.Started = "rt", "running", time.Unix(200, 0)
		case 5:
			c.removed = true
		}
		return true
	})
	code, docs, body := getStats(t, s, context.Background(), c.ID, "")
	if code != http.StatusOK || len(docs) != 5 {
		t.Fatalf("stream = %d with %d documents, want 200 with 5 (3 empty, 2 running): %s", code, len(docs), body)
	}
	for i, d := range docs {
		if running := !d.Read.IsZero(); running != (i >= 3) {
			t.Errorf("frame %d running %v (%+v)", i, running, d)
		}
	}
	if docs[3].CPUStats.CPUUsage.TotalUsage != 7 || docs[4].CPUStats.CPUUsage.TotalUsage != 14 {
		t.Errorf("running frames %+v %+v", docs[3], docs[4])
	}

	// The client goes while the container has not started: the stream ends.
	c2 := statsContainer("created", "")
	s2 := statsEngine(t, &statsRuntime{}, c2)
	ctx, cancel := context.WithCancel(context.Background())
	withStatsTick(t, func(n int) bool {
		if n == 2 {
			cancel()
		}
		return true
	})
	if code, docs, _ := getStats(t, s2, ctx, c2.ID, "?stream=1"); code != http.StatusOK || len(docs) != 2 {
		t.Fatalf("stream until the client went = %d with %d documents, want 200 with 2", code, len(docs))
	}
}

// A task wait that ends because the task's shim closed its connection
// (containerd's "ttrpc: closed", 98 of 98 logged wait failures on the rig)
// or because CRI deleted the task is routine; anything else is logged.
func TestATaskWaitClosedByItsShimIsRoutine(t *testing.T) {
	for err, want := range map[error]bool{
		status.Error(codes.Unknown, "ttrpc: closed"):           true,
		status.Error(codes.Unavailable, "ttrpc: closed"):       true,
		status.Error(codes.NotFound, "no running task found"):  true,
		status.Error(codes.Unavailable, "transport closed"):    false,
		status.Error(codes.Unknown, "shim crashed"):            false,
		status.Error(codes.DeadlineExceeded, "ttrpc: closed?"): false,
	} {
		if got := routineTaskWaitEnd(err); got != want {
			t.Errorf("routineTaskWaitEnd(%v) = %v, want %v", err, got, want)
		}
	}
}

func TestReadDirectCgroupCounters(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec 123456\nuser_usec 100000\nsystem_usec 23456\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.current"), []byte("10485760\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.stat"), []byte("anon 4194304\ninactive_file 2097152\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cpuNS, memUsage, inact, hasInact, ok := readDirectCgroupCounters(dir)
	if !ok {
		t.Fatal("expected readDirectCgroupCounters to succeed")
	}
	if cpuNS != 123_456_000 || memUsage != 10_485_760 || !hasInact || inact != 2_097_152 {
		t.Fatalf("got cpuNS=%d mem=%d inact=%d hasInact=%v", cpuNS, memUsage, inact, hasInact)
	}
	// Missing memory.current causes fallback to CRI.
	if err := os.Remove(filepath.Join(dir, "memory.current")); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, ok := readDirectCgroupCounters(dir); ok {
		t.Fatal("expected fallback when memory.current is absent")
	}
}
