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
	"sync/atomic"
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

// A restart of a running AutoRemove container keeps it at the exit the
// restart causes (dockerd's HasBeenManuallyRestarted) instead of refusing
// it. Whatever then ends the restart short of a running container removes
// it, as that exit would have: its start fails; the record cannot be saved
// at that exit (a full disk leaves it dead, and the restart refuses a dead
// container); or the stop answers an error once the exit came.
func TestDockerRestartOfAnAutoRemoveContainer(t *testing.T) {
	refused := errors.New("start refused")
	stopFailed := errors.New("CRI stop answered after the exit")
	for _, tc := range []struct {
		name    string
		phase   string // at the kept exit
		stopErr error
		want    func(error) bool
	}{
		{"start fails", "exited", nil, func(err error) bool { return errors.Is(err, refused) }},
		{"save fails at the exit", "dead", nil, func(err error) bool { return apiCode(err) == http.StatusConflict }},
		{"stop fails after the exit", "exited", stopFailed, func(err error) bool { return errors.Is(err, stopFailed) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c := startFixture(t, 'd', "running")
			c.Config.HostConfig.AutoRemove = true
			c.RuntimeID = "first"
			keptAtExit := false
			s.node.runtime = restartTestRuntime{stop: func(context.Context, *cri.StopContainerRequest) (*cri.StopContainerResponse, error) {
				s.mu.Lock()
				defer s.mu.Unlock()
				keptAtExit = !c.removedAtExit()
				c.Phase, c.RuntimeID = tc.phase, ""
				if tc.phase == "dead" {
					c.Exit, c.Failure = -1, "save Docker container: no space left on device"
				}
				c.Exits++
				c.signal()
				return &cri.StopContainerResponse{}, tc.stopErr
			}}
			holdStartLease(t, refused)
			r := httptest.NewRequest(http.MethodPost, "/restart?t=1", nil)
			if err := s.containerLifecycle(httptest.NewRecorder(), r, c, "restart"); !tc.want(err) {
				t.Fatalf("restart = %v", err)
			}
			s.mu.Lock()
			removed, restarts := c.removed, c.restarts
			s.mu.Unlock()
			if !keptAtExit || restarts != 0 {
				t.Fatalf("the restart's exit removed the container (%v), or %d restarts are left under way", !keptAtExit, restarts)
			}
			if !removed {
				t.Fatal("an AutoRemove container whose restart ended short of running was left behind")
			}
		})
	}
	for _, tc := range []struct {
		autoRemove bool
		restarts   int
		removed    bool
	}{{true, 0, true}, {true, 1, false}, {true, 2, false}, {false, 0, false}} {
		c := &dockerContainer{restarts: tc.restarts}
		c.Config.HostConfig.AutoRemove = tc.autoRemove
		if c.removedAtExit() != tc.removed {
			t.Errorf("AutoRemove %v, %d restarts: removed at exit %v", tc.autoRemove, tc.restarts, !tc.removed)
		}
	}
}

// Two restarts of an AutoRemove container may overlap (it takes no
// lifecycle lock). One whose stop fails while the other waits for the exit
// leaves that exit kept, and does not remove the container under it: the
// other restart goes on to its start.
func TestDockerOverlappingRestartsOfAnAutoRemoveContainer(t *testing.T) {
	s, c := startFixture(t, 'd', "running")
	c.Config.HostConfig.AutoRemove = true
	c.RuntimeID = "first"
	stopFailed := errors.New("CRI stop failed")
	refused := errors.New("start refused")
	var calls atomic.Int32
	bothStopping, firstEnded := make(chan struct{}), make(chan struct{})
	kept := make(chan bool, 1)
	s.node.runtime = restartTestRuntime{stop: func(context.Context, *cri.StopContainerRequest) (*cri.StopContainerResponse, error) {
		if calls.Add(1) == 1 {
			<-bothStopping
			return nil, stopFailed // c runs on
		}
		close(bothStopping)
		<-firstEnded
		s.mu.Lock()
		defer s.mu.Unlock()
		kept <- !c.removedAtExit() && !c.removed
		c.Phase, c.RuntimeID = "exited", ""
		c.Exits++
		c.signal()
		return &cri.StopContainerResponse{}, nil
	}}
	holdStartLease(t, refused)
	results := make(chan error, 2)
	for range 2 {
		go func() {
			results <- s.containerLifecycle(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/restart?t=1", nil), c, "restart")
		}()
	}
	next := func(what string) error {
		t.Helper()
		select {
		case err := <-results:
			return err
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not return", what)
			return nil
		}
	}
	if err := next("the restart whose stop failed"); !errors.Is(err, stopFailed) {
		t.Fatalf("first restart = %v, want its stop's failure", err)
	}
	s.mu.Lock()
	removed := c.removed
	s.mu.Unlock()
	if removed {
		t.Fatal("the failed restart removed the container under the other")
	}
	close(firstEnded)
	if err := next("the other restart"); !errors.Is(err, refused) {
		t.Fatalf("other restart = %v, want its start's failure", err)
	}
	if !<-kept {
		t.Fatal("the failed restart let the other restart's exit remove the container")
	}
	s.mu.Lock()
	removed = c.removed
	s.mu.Unlock()
	if !removed {
		t.Fatal("the container was left behind after both restarts ended")
	}
}

// holdStartLease makes every start fail with err where it takes its lease.
func holdStartLease(t *testing.T, err error) {
	t.Helper()
	old := startLease
	startLease = func() (io.Closer, error) { return nil, err }
	t.Cleanup(func() { startLease = old })
}

// dockerd answers a stop of a container that does not run 304 and a kill of
// one 409, whatever the signal (one a failed start gave back created or
// exited does not run either); a container its restart policy is about to
// start again counts as running, and a stop or kill of it, with any signal,
// answers 204 and cancels that restart.
func TestDockerStopAndKillOfAContainerThatDoesNotRun(t *testing.T) {
	for _, phase := range []string{"created", "exited", "dead", "restarting", "start failed"} {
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
				if phase == "start failed" {
					// Given back exited after a start that failed (giveBackLocked).
					c.Phase, c.Exit, c.Failure = "exited", 128, "exec: no such file or directory"
				}
				restarting := phase == "restarting"
				if restarting {
					c.Phase = "exited"
					c.restartPending = time.AfterFunc(time.Hour, func() {})
					defer c.cancelRestartLocked()
				}
				w := httptest.NewRecorder()
				err := engine.containerLifecycle(w, httptest.NewRequest(http.MethodPost, "/"+tc.op+"?"+tc.query, nil), c, tc.op)
				switch {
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

// A kill with a signal other than SIGKILL of a container its restart
// policy is about to start again has no process to signal: dockerd answers
// 204, and cancels the restart (ExitOnNext) unless the container has a stop
// signal of its own that the kill does not send.
func TestDockerKillWithASignalOfARestartingContainer(t *testing.T) {
	for _, tc := range []struct {
		stopSignal, signal string
		cancelled          bool
	}{
		{"", "SIGHUP", true},
		{"SIGTERM", "SIGTERM", true},
		{"SIGTERM", "SIGHUP", false},
	} {
		killed := make(chan *tasks.KillRequest, 1)
		engine := &dockerEngine{node: node{execTasks: stopSignalTasks{killed: killed}}}
		c := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), Phase: "exited",
			Config: dockerConfig{StopSignal: tc.stopSignal}}, changed: make(chan struct{})}
		c.restartPending = time.AfterFunc(time.Hour, func() {})
		w := httptest.NewRecorder()
		err := engine.containerLifecycle(w, httptest.NewRequest(http.MethodPost, "/kill?signal="+tc.signal, nil), c, "kill")
		if err != nil || w.Code != http.StatusNoContent || len(killed) != 0 {
			t.Fatalf("kill -s %s (stop signal %q) = %v, HTTP %d, %d signals sent", tc.signal, tc.stopSignal, err, w.Code, len(killed))
		}
		if cancelled := c.restartPending == nil && c.manualStop; cancelled != tc.cancelled {
			t.Errorf("kill -s %s (stop signal %q): restart cancelled %v, want %v", tc.signal, tc.stopSignal, cancelled, tc.cancelled)
		}
		c.cancelRestartLocked()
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
