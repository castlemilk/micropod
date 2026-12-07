package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	tasks "github.com/containerd/containerd/api/services/tasks/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestDockerRestartTimeout(t *testing.T) {
	for _, tc := range []struct {
		query   string
		timeout int64
		status  int
	}{
		{query: "", timeout: 10},
		{query: "t=0", timeout: 0},
		{query: "t=12", timeout: 12},
		{query: "t=65535", timeout: 65535},
		{query: "t=12&signal=sigkill", timeout: 0},
		{query: "signal=9", timeout: 0},
		{query: "t=-1", status: 501},
		{query: "t=65536", status: 400},
		{query: "t=bad", status: 400},
		{query: "signal=SIGINT", status: 501},
	} {
		t.Run(tc.query, func(t *testing.T) {
			q, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			timeout, err := dockerRestartTimeout(q)
			if tc.status != 0 {
				var failure apiError
				if !errors.As(err, &failure) || failure.code != tc.status {
					t.Fatalf("restart options returned %v, want status %d", err, tc.status)
				}
			} else if err != nil || timeout != tc.timeout {
				t.Fatalf("restart options = %d, %v, want %d", timeout, err, tc.timeout)
			}
		})
	}
}

func TestDockerRestartRejectsUnsupportedInputsBeforeMutation(t *testing.T) {
	for _, tc := range []struct {
		name, phase, query string
		removed            bool
		status             int
	}{
		{name: "invalid timeout", phase: "running", query: "t=invalid", status: 400},
		{name: "unsupported signal", phase: "running", query: "signal=SIGTERM", status: 501},
		{name: "unlimited grace", phase: "running", query: "t=-1", status: 501},
		{name: "dead container", phase: "dead", status: 409},
		{name: "deleted container", phase: "removing", removed: true, status: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &dockerEngine{}
			c := &dockerContainer{dockerRecord: dockerRecord{Phase: tc.phase}, removed: tc.removed}
			r := httptest.NewRequest(http.MethodPost, "/restart?"+tc.query, nil)
			err := engine.containerLifecycle(httptest.NewRecorder(), r, c, "restart")
			var failure apiError
			if !errors.As(err, &failure) || failure.code != tc.status || c.Phase != tc.phase {
				t.Fatalf("restart returned %v, phase %q, want status %d and phase %q", err, c.Phase, tc.status, tc.phase)
			}
			if tc.query != "" && c.lifecycle != nil {
				t.Fatal("rejected input allocated lifecycle state")
			}
		})
	}
}

// A restart of a running AutoRemove container keeps it at the exit it
// causes (dockerd's HasBeenManuallyRestarted) instead of refusing it; when
// the start after it fails, the container is removed, as dockerd removes it.
func TestDockerRestartOfAnAutoRemoveContainer(t *testing.T) {
	s, c := startFixture(t, 'd', "running")
	c.Config.HostConfig.AutoRemove = true
	c.RuntimeID = "first"
	keptAtExit := false
	s.node.runtime = restartTestRuntime{stop: func(context.Context, *cri.StopContainerRequest) (*cri.StopContainerResponse, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		keptAtExit = !c.removedAtExit()
		c.Phase, c.RuntimeID = "exited", ""
		c.Exits++
		c.signal()
		return &cri.StopContainerResponse{}, nil
	}}
	refused := errors.New("start refused")
	old := startLease
	startLease = func() (io.Closer, error) { return nil, refused }
	t.Cleanup(func() { startLease = old })
	r := httptest.NewRequest(http.MethodPost, "/restart?t=1", nil)
	if err := s.containerLifecycle(httptest.NewRecorder(), r, c, "restart"); !errors.Is(err, refused) {
		t.Fatalf("restart = %v, want the start's failure", err)
	}
	s.mu.Lock()
	removed, flagged := c.removed, c.manualRestart
	s.mu.Unlock()
	if !keptAtExit || flagged {
		t.Fatalf("the restart's exit removed the container (%v) or left it kept for the next (%v)", !keptAtExit, flagged)
	}
	if !removed {
		t.Fatal("an AutoRemove container whose restart failed to start was kept")
	}
	for _, tc := range []struct{ autoRemove, restarting, removed bool }{{true, false, true}, {true, true, false}, {false, false, false}} {
		c := &dockerContainer{manualRestart: tc.restarting}
		c.Config.HostConfig.AutoRemove = tc.autoRemove
		if c.removedAtExit() != tc.removed {
			t.Errorf("AutoRemove %v, restarting %v: removed at exit %v", tc.autoRemove, tc.restarting, !tc.removed)
		}
	}
}

// dockerd answers a stop of a container that does not run 304 and a kill of
// one 409, whatever the signal; a container its restart policy is about to
// start again counts as running, and the stop or kill cancels that restart.
func TestDockerStopAndKillOfAContainerThatDoesNotRun(t *testing.T) {
	for _, phase := range []string{"created", "exited", "dead", "restarting"} {
		for _, tc := range []struct {
			op, query string
			status    int
		}{
			{"stop", "", http.StatusNotModified},
			{"stop", "t=0&signal=SIGINT", http.StatusNotModified},
			{"kill", "", http.StatusConflict},
			{"kill", "signal=KILL", http.StatusConflict},
			{"kill", "signal=SIGHUP", http.StatusConflict},
		} {
			t.Run(phase+"/"+tc.op+"?"+tc.query, func(t *testing.T) {
				// A signal reaches the task service only for a running container.
				engine := &dockerEngine{node: node{execTasks: stopSignalTasks{killed: make(chan *tasks.KillRequest, 1)}}}
				c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), Phase: phase}, changed: make(chan struct{})}
				restarting := phase == "restarting"
				if restarting {
					c.Phase = "exited"
					c.restartPending = time.AfterFunc(time.Hour, func() {})
					defer c.cancelRestartLocked()
				}
				w := httptest.NewRecorder()
				err := engine.containerLifecycle(w, httptest.NewRequest(http.MethodPost, "/"+tc.op+"?"+tc.query, nil), c, tc.op)
				switch {
				case restarting && tc.query == "signal=SIGHUP":
					// Only a stop or a SIGKILL ends a restart (docs: a kill
					// with another signal is no stop).
					if apiCode(err) != http.StatusConflict {
						t.Fatalf("%s = %v, want 409", tc.op, err)
					}
				case restarting:
					if err != nil || w.Code != http.StatusNoContent || c.restartPending != nil || !c.manualStop {
						t.Fatalf("%s of a restarting container = %v (HTTP %d), restart pending %v", tc.op, err, w.Code, c.restartPending != nil)
					}
				case apiCode(err) != tc.status:
					t.Fatalf("%s = %v, want %d", tc.op, err, tc.status)
				}
				if tc.status == http.StatusConflict && !restarting && !strings.Contains(err.Error(), "container "+c.ID+" is not running") {
					t.Fatalf("kill message %q", err)
				}
			})
		}
	}
}

func TestDockerStopOptions(t *testing.T) {
	for _, tc := range []struct {
		op, query string
		timeout   int64
		status    int
	}{
		{op: "stop", timeout: 10},
		{op: "stop", query: "t=0", timeout: 0},
		{op: "stop", query: "t=12", timeout: 12},
		{op: "stop", query: "t=-1", timeout: math.MaxInt32},
		{op: "stop", query: "t=-30", timeout: math.MaxInt32},
		{op: "stop", query: "t=65536", status: 400},
		{op: "stop", query: "t=bad", status: 400},
		{op: "kill", timeout: 0},
	} {
		q, _ := url.ParseQuery(tc.query)
		timeout, err := dockerStopTimeout(tc.op, q)
		if tc.status != 0 {
			if apiCode(err) != tc.status {
				t.Errorf("%s?%s = %v, want %d", tc.op, tc.query, err, tc.status)
			}
		} else if err != nil || timeout != tc.timeout {
			t.Errorf("%s?%s = %d, %v, want %d", tc.op, tc.query, timeout, err, tc.timeout)
		}
	}
	for raw, want := range map[string]unix.Signal{"": 0, "SIGINT": unix.SIGINT, "quit": unix.SIGQUIT, "15": unix.SIGTERM, "SIGRTMIN+3": 37} {
		if got, err := dockerStopRequestSignal(raw); err != nil || got != want {
			t.Errorf("stop signal %q = %d, %v, want %d", raw, got, err, want)
		}
	}
	for _, raw := range []string{"SIGNOPE", "0", "65"} {
		if _, err := dockerStopRequestSignal(raw); apiCode(err) != http.StatusBadRequest {
			t.Errorf("stop signal %q = %v, want 400", raw, err)
		}
	}
}

type stopSignalTasks struct {
	tasks.TasksClient
	killed chan *tasks.KillRequest
}

func (f stopSignalTasks) Kill(_ context.Context, req *tasks.KillRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	f.killed <- req
	return &emptypb.Empty{}, nil
}

// A stop's signal (`docker stop --signal`) goes first in place of the
// container's own stop signal; without one, the container's goes.
func TestDockerStopSendsItsSignal(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  unix.Signal
	}{
		{"t=5&signal=SIGINT", unix.SIGINT},
		{"t=5", unix.SIGUSR1},
	} {
		t.Run(tc.query, func(t *testing.T) {
			killed := make(chan *tasks.KillRequest, 1)
			engine := &dockerEngine{node: node{
				execTasks: stopSignalTasks{killed: killed},
				runtime: restartTestRuntime{stop: func(context.Context, *cri.StopContainerRequest) (*cri.StopContainerResponse, error) {
					return nil, errors.New("the stop went past its signal to CRI's")
				}},
			}}
			c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("b", 64), Phase: "running", RuntimeID: "task",
				Config: dockerConfig{StopSignal: "SIGUSR1"}}, changed: make(chan struct{})}
			done := make(chan error, 1)
			w := httptest.NewRecorder()
			go func() {
				done <- engine.containerLifecycle(w, httptest.NewRequest(http.MethodPost, "/stop?"+tc.query, nil), c, "stop")
			}()
			select {
			case req := <-killed:
				if req.ContainerID != "task" || unix.Signal(req.Signal) != tc.want {
					t.Fatalf("stop sent %d to %q, want %d", req.Signal, req.ContainerID, tc.want)
				}
			case err := <-done:
				t.Fatalf("stop returned before signalling: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("stop sent no signal")
			}
			engine.mu.Lock()
			c.Phase, c.RuntimeID = "exited", ""
			c.Exits++
			c.signal()
			engine.mu.Unlock()
			select {
			case err := <-done:
				if err != nil || w.Code != http.StatusNoContent {
					t.Fatalf("stop = %v, HTTP %d", err, w.Code)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("stop did not return after the exit")
			}
		})
	}
	engine := &dockerEngine{}
	c := &dockerContainer{dockerRecord: dockerRecord{Phase: "running", RuntimeID: "task"}, changed: make(chan struct{})}
	if err := engine.containerLifecycle(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/stop?signal=SIGNOPE", nil), c, "stop"); apiCode(err) != http.StatusBadRequest || c.lifecycle != nil {
		t.Fatalf("stop with an invalid signal = %v", err)
	}
}

type restartTestRuntime struct {
	cri.RuntimeServiceClient
	stop func(context.Context, *cri.StopContainerRequest) (*cri.StopContainerResponse, error)
}

func (r restartTestRuntime) StopContainer(ctx context.Context, req *cri.StopContainerRequest, _ ...grpc.CallOption) (*cri.StopContainerResponse, error) {
	return r.stop(ctx, req)
}

func TestDockerRestartFencesOtherMutationsAndSurvivesDisconnect(t *testing.T) {
	const timeout = 3
	stopFailure := errors.New("failed to stop original process")
	stopping := make(chan context.Context, 1)
	finish := make(chan struct{})
	defer close(finish)
	requested := make(chan *cri.StopContainerRequest, 1)
	runtime := restartTestRuntime{stop: func(ctx context.Context, req *cri.StopContainerRequest) (*cri.StopContainerResponse, error) {
		requested <- req
		stopping <- ctx
		<-finish
		return nil, stopFailure
	}}
	engine := &dockerEngine{node: node{runtime: runtime}}
	c := &dockerContainer{dockerRecord: dockerRecord{Phase: "running", RuntimeID: "first"}, changed: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, "/restart?t=3", nil).WithContext(ctx)
	done := make(chan error, 1)
	go func() { done <- engine.containerLifecycle(httptest.NewRecorder(), r, c, "restart") }()
	var stopCtx context.Context
	select {
	case stopCtx = <-stopping:
	case err := <-done:
		t.Fatalf("restart returned before stopping the process: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("restart did not request a stop")
	}
	if req := <-requested; req.ContainerId != "first" || req.Timeout != timeout {
		t.Fatalf("restart stopped %q with grace %d", req.ContainerId, req.Timeout)
	}
	cancel()
	if stopCtx.Err() != nil {
		t.Fatal("client cancellation interrupted an admitted restart")
	}
	queued, cancelQueued := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelQueued()
	if release, err := engine.lockContainerLifecycle(queued, c); !errors.Is(err, context.DeadlineExceeded) || release != nil {
		t.Fatal("another lifecycle call entered while restart owned the container")
	}
	otherCtx, cancelOther := context.WithTimeout(context.Background(), time.Second)
	defer cancelOther()
	other, err := engine.lockContainerLifecycle(otherCtx, &dockerContainer{})
	if err != nil {
		t.Fatalf("restart blocked another container: %v", err)
	}
	other()
	// Release the stop RPC without completing a successful stop. The request
	// must return the failure while retaining the original generation.
	finish <- struct{}{}
	select {
	case err := <-done:
		if !errors.Is(err, stopFailure) || c.RuntimeID != "first" {
			t.Fatalf("restart after failed stop returned %v, runtime %q", err, c.RuntimeID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("failed restart did not release the lifecycle")
	}
	afterward, cancelAfterward := context.WithTimeout(context.Background(), time.Second)
	defer cancelAfterward()
	release, err := engine.lockContainerLifecycle(afterward, c)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

type gatedWaitResponse struct {
	*httptest.ResponseRecorder
	flushed  chan struct{}
	resume   chan struct{}
	canceled <-chan struct{}
}

func (w gatedWaitResponse) Flush() {
	w.ResponseRecorder.Flush()
	close(w.flushed)
	select {
	case <-w.resume:
	case <-w.canceled:
	}
}

func TestDockerWaitReturnsTheOriginalExitAfterReplacement(t *testing.T) {
	for _, condition := range []string{"", "not-running", "next-exit"} {
		t.Run(condition, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			engine := &dockerEngine{}
			c := &dockerContainer{dockerRecord: dockerRecord{Phase: "running", RuntimeID: "original"}, changed: make(chan struct{})}
			w := gatedWaitResponse{httptest.NewRecorder(), make(chan struct{}), make(chan struct{}), ctx.Done()}
			r := httptest.NewRequest(http.MethodPost, "/wait?condition="+condition, nil).WithContext(ctx)
			done := make(chan error, 1)
			go func() { done <- engine.wait(w, r, c) }()
			select {
			case <-w.flushed:
			case <-ctx.Done():
				t.Fatal("wait did not acknowledge registration")
			}
			// Two generations complete while the handler cannot write its reply.
			engine.mu.Lock()
			for _, code := range []int32{137, 41} {
				c.Phase, c.RuntimeID, c.Exit = "exited", "", code
				c.Exits++
				c.signal()
				c.Phase, c.RuntimeID, c.Exit = "running", "replacement", 0
				c.signal()
			}
			if c.exitReceipt != nil {
				t.Error("container retained a completed wait receipt")
			}
			engine.mu.Unlock()
			close(w.resume)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("wait followed a replacement process")
			}
			var reply struct{ StatusCode int32 }
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.StatusCode != 137 {
				t.Fatalf("wait returned %s (%v), want original code 137", w.Body, err)
			}
		})
	}
}
