package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func hostPortFromURL(t *testing.T, raw string) (string, int) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url %q: %v", raw, err)
	}
	h, pStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host:port %q: %v", u.Host, err)
	}
	p, err := strconv.Atoi(pStr)
	if err != nil {
		t.Fatalf("atoi port %q: %v", pStr, err)
	}
	return h, p
}

func TestPodProbesDistrolessHTTPAndTCPAndExecAndUnsupportedAction(t *testing.T) {
	if ExternalPodGuestRestartPolicy != "no" {
		t.Fatalf("guest Docker restart policy for externally managed Pods must be disabled (\"no\")")
	}
	supported := SupportedProbeActions()
	if strings.Join(supported, ",") != "httpGet,tcpSocket,exec" {
		t.Fatalf("unexpected supported probe actions: %v", supported)
	}

	// Real distroless-style HTTP server (zero shell/wget needed inside container!).
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && r.Header.Get("X-Probe") == "micropod" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer httpSrv.Close()
	httpHost, httpPort := hostPortFromURL(t, httpSrv.URL)

	// Real TCP listener.
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("tcp listen: %v", err)
	}
	defer tcpLn.Close()
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	tcpPort := tcpLn.Addr().(*net.TCPAddr).Port

	// Exec probe honoring exact argv and truncating oversized output to 4096 bytes.
	var lastArgv []string
	mgr := NewPodProbeManager(8, func(_ context.Context, _ PodContainerProbes, argv []string) (int32, string, error) {
		lastArgv = append([]string(nil), argv...)
		return 0, strings.Repeat("A", 10000), nil
	}, nil)

	// Unsupported action returns explicit ErrUnsupportedProbeAction.
	err = mgr.RegisterAttempt(PodContainerProbes{
		Owner: "o1", PodUID: "u-bad", ContainerName: "c", Attempt: 1,
		Readiness: &ProbeSpec{ActionKind: ProbeActionKind("grpc")},
	})
	if !errors.Is(err, ErrUnsupportedProbeAction) {
		t.Fatalf("expected ErrUnsupportedProbeAction for grpc, got %v", err)
	}

	// Register container with HTTP readiness + TCP liveness.
	err = mgr.RegisterAttempt(PodContainerProbes{
		Owner: "o1", PodUID: "u-distroless", ContainerName: "app", Attempt: 1, PodIP: httpHost,
		Readiness: &ProbeSpec{
			ActionKind: ProbeActionHTTPGet,
			HTTPGet:    &ProbeHTTPGetAction{Port: httpPort, Path: "/healthz", Headers: map[string]string{"X-Probe": "micropod"}},
			Timeout:    2 * time.Second,
		},
		Liveness: &ProbeSpec{
			ActionKind: ProbeActionTCPSocket,
			TCPSocket:  &ProbeTCPSocketAction{Port: tcpPort},
			Timeout:    2 * time.Second,
		},
	})
	if err != nil {
		t.Fatalf("RegisterAttempt: %v", err)
	}
	outcomes, err := mgr.EvaluateDueProbes(context.Background(), "o1", "u-distroless", "app")
	if err != nil || len(outcomes) != 2 {
		t.Fatalf("EvaluateDueProbes: outcomes=%+v err=%v", outcomes, err)
	}
	for _, out := range outcomes {
		if !out.Succeeded {
			t.Fatalf("expected %s probe success, got %+v", out.Kind, out)
		}
	}
	st, _ := mgr.State("o1", "u-distroless", "app")
	if !st.Ready || st.RestartRequested {
		t.Fatalf("expected Ready=true without restart, got %+v", st)
	}

	// Exec probe verifies argv and caps output at 4096 bytes.
	execCfg := PodContainerProbes{
		Owner: "o1", PodUID: "u-exec", ContainerName: "worker", Attempt: 1,
		Readiness: &ProbeSpec{
			ActionKind: ProbeActionExec,
			Exec:       &ProbeExecAction{Command: []string{"/bin/check", "--fast"}},
			Timeout:    time.Second,
		},
	}
	if err := mgr.RegisterAttempt(execCfg); err != nil {
		t.Fatalf("RegisterAttempt exec: %v", err)
	}
	execOut, err := mgr.EvaluateDueProbes(context.Background(), "o1", "u-exec", "worker")
	if err != nil || len(execOut) != 1 || !execOut[0].Succeeded {
		t.Fatalf("exec probe failed: %+v err=%v", execOut, err)
	}
	if strings.Join(lastArgv, " ") != "/bin/check --fast" {
		t.Fatalf("exec argv mismatch: %v", lastArgv)
	}
	if len(execOut[0].Output) != maxProbeOutputBytes {
		t.Fatalf("expected output capped at %d bytes, got %d", maxProbeOutputBytes, len(execOut[0].Output))
	}
}

func TestPodProbesSlowStarterGatesLivenessAndReadiness(t *testing.T) {
	var startupHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/startup":
			if startupHits.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/ready", "/live":
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()
	host, port := hostPortFromURL(t, srv.URL)

	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	now := base
	mgr := NewPodProbeManager(8, nil, nil)
	mgr.now = func() time.Time { return now }

	err := mgr.RegisterAttempt(PodContainerProbes{
		Owner: "o1", PodUID: "u-slow", ContainerName: "slow", Attempt: 1, PodIP: host, StartedAt: base,
		Startup: &ProbeSpec{
			ActionKind:       ProbeActionHTTPGet,
			HTTPGet:          &ProbeHTTPGetAction{Port: port, Path: "/startup"},
			InitialDelay:     2 * time.Second,
			Timeout:          time.Second,
			FailureThreshold: 4,
		},
		Readiness: &ProbeSpec{
			ActionKind: ProbeActionHTTPGet,
			HTTPGet:    &ProbeHTTPGetAction{Port: port, Path: "/ready"},
			Timeout:    time.Second,
		},
		Liveness: &ProbeSpec{
			ActionKind: ProbeActionHTTPGet,
			HTTPGet:    &ProbeHTTPGetAction{Port: port, Path: "/live"},
			Timeout:    time.Second,
		},
	})
	if err != nil {
		t.Fatalf("RegisterAttempt: %v", err)
	}

	// Before InitialDelay: nothing runs.
	out0, _ := mgr.EvaluateDueProbes(context.Background(), "o1", "u-slow", "slow")
	if len(out0) != 0 {
		t.Fatalf("expected 0 probes before initialDelay, got %d", len(out0))
	}

	// First two startup probes fail: liveness and readiness stay gated!
	now = base.Add(3 * time.Second)
	for i := 0; i < 2; i++ {
		outs, _ := mgr.EvaluateDueProbes(context.Background(), "o1", "u-slow", "slow")
		if len(outs) != 1 || outs[0].Kind != ProbeKindStartup || outs[0].Succeeded {
			t.Fatalf("tick %d: expected only failing startup probe, got %+v", i, outs)
		}
		st, _ := mgr.State("o1", "u-slow", "slow")
		if st.StartupCompleted || st.Ready || st.RestartRequested {
			t.Fatalf("tick %d: unexpected state while starting: %+v", i, st)
		}
	}

	// Third startup probe succeeds -> ungates readiness & liveness on next evaluation.
	outs3, _ := mgr.EvaluateDueProbes(context.Background(), "o1", "u-slow", "slow")
	if len(outs3) != 1 || !outs3[0].Succeeded {
		t.Fatalf("expected 3rd startup probe to succeed, got %+v", outs3)
	}
	st3, _ := mgr.State("o1", "u-slow", "slow")
	if !st3.StartupCompleted || st3.Ready {
		t.Fatalf("expected StartupCompleted=true and Ready=false until readiness passes, got %+v", st3)
	}

	outs4, _ := mgr.EvaluateDueProbes(context.Background(), "o1", "u-slow", "slow")
	if len(outs4) != 2 {
		t.Fatalf("expected readiness + liveness after startup completed, got %+v", outs4)
	}
	st4, _ := mgr.State("o1", "u-slow", "slow")
	if !st4.Ready {
		t.Fatalf("expected Ready=true after readiness passed, got %+v", st4)
	}
}

func TestPodProbesFailingReadinessAlongsideHealthySiblingAndSingleLivenessRestart(t *testing.T) {
	var readyOK atomic.Bool
	var liveOK atomic.Bool
	readyOK.Store(true)
	liveOK.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a-ready":
			if readyOK.Load() {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/a-live":
			if liveOK.Load() {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusInternalServerError)
			}
		case "/b-ready":
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()
	host, port := hostPortFromURL(t, srv.URL)

	var restartsMu sync.Mutex
	var callbackDecisions []ProbeRestartDecision
	mgr := NewPodProbeManager(8, nil, func(d ProbeRestartDecision) {
		restartsMu.Lock()
		callbackDecisions = append(callbackDecisions, d)
		restartsMu.Unlock()
	})

	_ = mgr.RegisterAttempt(PodContainerProbes{
		Owner: "o1", PodUID: "u-pair", ContainerName: "a", Attempt: 1, PodIP: host,
		Readiness: &ProbeSpec{ActionKind: ProbeActionHTTPGet, HTTPGet: &ProbeHTTPGetAction{Port: port, Path: "/a-ready"}, FailureThreshold: 2},
		Liveness:  &ProbeSpec{ActionKind: ProbeActionHTTPGet, HTTPGet: &ProbeHTTPGetAction{Port: port, Path: "/a-live"}, FailureThreshold: 3},
	})
	_ = mgr.RegisterAttempt(PodContainerProbes{
		Owner: "o1", PodUID: "u-pair", ContainerName: "b", Attempt: 1, PodIP: host,
		Readiness: &ProbeSpec{ActionKind: ProbeActionHTTPGet, HTTPGet: &ProbeHTTPGetAction{Port: port, Path: "/b-ready"}, FailureThreshold: 2},
	})

	// Both start healthy.
	_, _ = mgr.EvaluateDueProbes(context.Background(), "o1", "u-pair", "a")
	_, _ = mgr.EvaluateDueProbes(context.Background(), "o1", "u-pair", "b")

	// Container A fails readiness twice: Ready becomes false WITHOUT restarting; sibling B stays Ready.
	readyOK.Store(false)
	_, _ = mgr.EvaluateDueProbes(context.Background(), "o1", "u-pair", "a")
	_, _ = mgr.EvaluateDueProbes(context.Background(), "o1", "u-pair", "a")
	_, _ = mgr.EvaluateDueProbes(context.Background(), "o1", "u-pair", "b")

	stA, _ := mgr.State("o1", "u-pair", "a")
	stB, _ := mgr.State("o1", "u-pair", "b")
	if stA.Ready || stA.RestartRequested {
		t.Fatalf("readiness failure must clear Ready without restarting A, got %+v", stA)
	}
	if !stB.Ready {
		t.Fatalf("healthy sibling B must remain Ready, got %+v", stB)
	}

	// Sustained liveness failure on A produces EXACTLY ONE restart decision for external controller.
	liveOK.Store(false)
	for i := 0; i < 5; i++ {
		_, _ = mgr.EvaluateDueProbes(context.Background(), "o1", "u-pair", "a")
	}
	restartsMu.Lock()
	gotDecisions := append([]ProbeRestartDecision(nil), callbackDecisions...)
	restartsMu.Unlock()
	if len(gotDecisions) != 1 || gotDecisions[0].Reason != "LivenessProbeFailed" || gotDecisions[0].PolicyOwner != "external" {
		t.Fatalf("expected exactly one external LivenessProbeFailed restart decision, got %+v", gotDecisions)
	}
}

func TestPodProbesHungProbeCancellationStaleResultRejectionAndBoundedConcurrency(t *testing.T) {
	// Hung HTTP probe handler unblocks ONLY when its request context is cancelled.
	handlerStarted := make(chan struct{}, 4)
	handlerCancelled := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerStarted <- struct{}{}
		<-r.Context().Done()
		handlerCancelled <- struct{}{}
	}))
	defer srv.Close()
	host, port := hostPortFromURL(t, srv.URL)

	mgr := NewPodProbeManager(2, nil, nil)
	_ = mgr.RegisterAttempt(PodContainerProbes{
		Owner: "o1", PodUID: "u-hung", ContainerName: "app", Attempt: 1, PodIP: host,
		Readiness: &ProbeSpec{
			ActionKind: ProbeActionHTTPGet,
			HTTPGet:    &ProbeHTTPGetAction{Port: port, Path: "/hang"},
			Timeout:    30 * time.Second,
		},
	})

	done := make(chan []ProbeExecutionOutcome, 1)
	go func() {
		outs, _ := mgr.EvaluateDueProbes(context.Background(), "o1", "u-hung", "app")
		done <- outs
	}()

	select {
	case <-handlerStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("hung probe handler never started")
	}

	// Replacing/stopping the attempt cancels the hung probe immediately!
	mgr.StopAttempt("o1", "u-hung", "app")
	select {
	case <-handlerCancelled:
	case <-time.After(2 * time.Second):
		t.Fatalf("hung probe was not cancelled on StopAttempt")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("EvaluateDueProbes did not return after cancellation")
	}

	// Register replacement Attempt 2 (initially NotReady) and verify delayed Attempt 1 results are ignored.
	_ = mgr.RegisterAttempt(PodContainerProbes{
		Owner: "o1", PodUID: "u-hung", ContainerName: "app", Attempt: 2, PodIP: host,
		Readiness: &ProbeSpec{ActionKind: ProbeActionTCPSocket, TCPSocket: &ProbeTCPSocketAction{Port: port}},
		Liveness:  &ProbeSpec{ActionKind: ProbeActionTCPSocket, TCPSocket: &ProbeTCPSocketAction{Port: port}, FailureThreshold: 1},
	})

	// Stale Attempt 1 Ready=true cannot make Attempt 2 Ready!
	if applied := mgr.ApplyOutcome(ProbeExecutionOutcome{
		Owner: "o1", PodUID: "u-hung", ContainerName: "app", Attempt: 1,
		Kind: ProbeKindReadiness, Succeeded: true, ObservedAt: time.Now().UTC(),
	}); applied {
		t.Fatalf("stale attempt 1 readiness result must be rejected")
	}
	// Stale Attempt 1 Liveness=false cannot trigger restart of Attempt 2!
	if applied := mgr.ApplyOutcome(ProbeExecutionOutcome{
		Owner: "o1", PodUID: "u-hung", ContainerName: "app", Attempt: 1,
		Kind: ProbeKindLiveness, Succeeded: false, ObservedAt: time.Now().UTC(),
	}); applied {
		t.Fatalf("stale attempt 1 liveness failure must be rejected")
	}
	st2, _ := mgr.State("o1", "u-hung", "app")
	if st2.Attempt != 2 || st2.Ready || st2.RestartRequested {
		t.Fatalf("attempt 2 state polluted by stale attempt 1 outcomes: %+v", st2)
	}

	// Verify bounded concurrency semaphore (maxConcurrent = 2) across 6 simultaneous exec probes.
	var active atomic.Int32
	var maxActive atomic.Int32
	concMgr := NewPodProbeManager(2, func(_ context.Context, _ PodContainerProbes, _ []string) (int32, string, error) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		active.Add(-1)
		return 0, "ok", nil
	}, nil)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		uid := "u-c-" + strconv.Itoa(i)
		_ = concMgr.RegisterAttempt(PodContainerProbes{
			Owner: "o1", PodUID: uid, ContainerName: "c", Attempt: 1,
			Readiness: &ProbeSpec{ActionKind: ProbeActionExec, Exec: &ProbeExecAction{Command: []string{"true"}}, Timeout: 2 * time.Second},
		})
		wg.Add(1)
		go func(podUID string) {
			defer wg.Done()
			_, _ = concMgr.EvaluateDueProbes(context.Background(), "o1", podUID, "c")
		}(uid)
	}
	wg.Wait()
	if got := maxActive.Load(); got > 2 {
		t.Fatalf("probe concurrency exceeded bound 2: observed %d", got)
	}
}
