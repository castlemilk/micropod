package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakePodBackend simulates a real containerd/CRI runtime with per-sandbox loopback
// networking, ordered init tracking, controllable task exits, and lost-reply hooks.
type fakePodBackend struct {
	mu                 sync.Mutex
	nextIP             int
	sandboxes          map[string]SandboxHandle // key: owner + "/" + podUID
	sandboxesByID      map[string]string        // sandboxID -> owner/podUID
	initRuns           []string
	initExitCodes      map[string]int32
	initErrors         map[string]error
	containers         map[string]*fakeContainerTask // containerID -> task
	containerByAttempt map[string]string             // owner/podUID/name/attempt -> containerID
	createSandboxCalls atomic.Int32
	startAppCalls      atomic.Int32
	failNextStartFor   map[string]error // name -> err (simulates lost reply after creation)
	liveListeners      map[string]net.Listener
}

type fakeContainerTask struct {
	owner       string
	podUID      string
	sandboxID   string
	name        string
	attempt     uint32
	containerID string
	pid         int
	running     bool
	startedAt   time.Time
	exit        *ContainerExitEvidence
	removed     bool
}

func newFakePodBackend() *fakePodBackend {
	return &fakePodBackend{
		nextIP:             10,
		sandboxes:          make(map[string]SandboxHandle),
		sandboxesByID:      make(map[string]string),
		initExitCodes:      make(map[string]int32),
		initErrors:         make(map[string]error),
		containers:         make(map[string]*fakeContainerTask),
		containerByAttempt: make(map[string]string),
		failNextStartFor:   make(map[string]error),
		liveListeners:      make(map[string]net.Listener),
	}
}

func (b *fakePodBackend) closeAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, ln := range b.liveListeners {
		_ = ln.Close()
		delete(b.liveListeners, id)
	}
}

func (b *fakePodBackend) CreateSandbox(_ context.Context, owner, podUID, _, _ string) (SandboxHandle, error) {
	b.createSandboxCalls.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	key := owner + "/" + podUID
	if existing, ok := b.sandboxes[key]; ok {
		return existing, nil
	}
	ipOctet := b.nextIP
	b.nextIP++
	sb := SandboxHandle{
		SandboxID:    fmt.Sprintf("sb-%s-%s", owner, podUID),
		PodIP:        fmt.Sprintf("10.88.0.%d", ipOctet),
		NetNSPath:    fmt.Sprintf("/var/run/netns/%s-%s", owner, podUID),
		LoopbackAddr: "127.0.0.1",
	}
	b.sandboxes[key] = sb
	b.sandboxesByID[sb.SandboxID] = key
	return sb, nil
}

func (b *fakePodBackend) FindSandbox(_ context.Context, owner, podUID string) (SandboxHandle, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	sb, ok := b.sandboxes[owner+"/"+podUID]
	return sb, ok, nil
}

func (b *fakePodBackend) RunInitContainer(_ context.Context, sb SandboxHandle, owner, podUID string, spec PodContainerSpec, attempt uint32) (string, ContainerExitEvidence, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.initRuns = append(b.initRuns, spec.Name)
	cid := fmt.Sprintf("init-%s-%s-%d", podUID, spec.Name, attempt)
	if err, ok := b.initErrors[spec.Name]; ok && err != nil {
		return cid, ContainerExitEvidence{}, err
	}
	code := b.initExitCodes[spec.Name]
	reason := "Completed"
	if code != 0 {
		reason = "Error"
	}
	ev := ContainerExitEvidence{
		ExitCode:   code,
		Reason:     reason,
		FinishedAt: time.Now().UTC(),
	}
	b.containers[cid] = &fakeContainerTask{
		owner:       owner,
		podUID:      podUID,
		sandboxID:   sb.SandboxID,
		name:        spec.Name,
		attempt:     attempt,
		containerID: cid,
		running:     false,
		exit:        &ev,
	}
	return cid, ev, nil
}

func (b *fakePodBackend) StartAppContainer(_ context.Context, sb SandboxHandle, owner, podUID string, spec PodContainerSpec, attempt uint32) (RunningContainerHandle, error) {
	b.startAppCalls.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	cid := fmt.Sprintf("ctr-%s-%s-a%d", podUID, spec.Name, attempt)
	started := time.Now().UTC()
	task := &fakeContainerTask{
		owner:       owner,
		podUID:      podUID,
		sandboxID:   sb.SandboxID,
		name:        spec.Name,
		attempt:     attempt,
		containerID: cid,
		pid:         1000 + int(attempt)*10 + len(b.containers),
		running:     true,
		startedAt:   started,
	}
	b.containers[cid] = task
	b.containerByAttempt[fmt.Sprintf("%s/%s/%s/%d", owner, podUID, spec.Name, attempt)] = cid

	// If spec asks for a real loopback TCP server inside the shared Pod netns, bind one.
	if spec.Env["BIND_LOOPBACK"] == "1" {
		ln, err := net.Listen("tcp", sb.LoopbackAddr+":0")
		if err != nil {
			return RunningContainerHandle{}, err
		}
		b.liveListeners[cid] = ln
		go func(l net.Listener, podIP, containerID string) {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				_, _ = fmt.Fprintf(conn, "podIP=%s cid=%s\n", podIP, containerID)
				_ = conn.Close()
			}
		}(ln, sb.PodIP, cid)
	}

	// Simulate lost RPC reply AFTER the backend already started the container!
	if err, ok := b.failNextStartFor[spec.Name]; ok && err != nil {
		delete(b.failNextStartFor, spec.Name)
		return RunningContainerHandle{}, err
	}

	return RunningContainerHandle{
		ContainerID: cid,
		PID:         task.pid,
		StartedAt:   started,
	}, nil
}

func (b *fakePodBackend) FindExistingContainer(_ context.Context, owner, podUID, name string, attempt uint32) (RunningContainerHandle, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cid, ok := b.containerByAttempt[fmt.Sprintf("%s/%s/%s/%d", owner, podUID, name, attempt)]
	if !ok {
		return RunningContainerHandle{}, false, nil
	}
	t := b.containers[cid]
	if t == nil || !t.running {
		return RunningContainerHandle{}, false, nil
	}
	return RunningContainerHandle{
		ContainerID: t.containerID,
		PID:         t.pid,
		StartedAt:   t.startedAt,
	}, true, nil
}

func (b *fakePodBackend) InspectTask(_ context.Context, containerID string) (TaskInspection, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.containers[containerID]
	if !ok || t.removed {
		return TaskInspection{Exists: false, NotFound: true}, nil
	}
	return TaskInspection{
		Exists:  true,
		Running: t.running,
		PID:     t.pid,
		Exit:    t.exit,
	}, nil
}

func (b *fakePodBackend) StopContainer(_ context.Context, containerID string, _ time.Duration) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ln, ok := b.liveListeners[containerID]; ok {
		_ = ln.Close()
		delete(b.liveListeners, containerID)
	}
	if t, ok := b.containers[containerID]; ok && t.running {
		t.running = false
		t.exit = &ContainerExitEvidence{ExitCode: 143, Reason: "Terminated", FinishedAt: time.Now().UTC()}
	}
	return nil
}

func (b *fakePodBackend) RemoveContainer(_ context.Context, containerID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t, ok := b.containers[containerID]; ok {
		t.removed = true
		delete(b.containerByAttempt, fmt.Sprintf("%s/%s/%s/%d", t.owner, t.podUID, t.name, t.attempt))
	}
	return nil
}

func (b *fakePodBackend) StopSandbox(_ context.Context, _ string) error { return nil }

func (b *fakePodBackend) RemoveSandbox(_ context.Context, sandboxID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if key, ok := b.sandboxesByID[sandboxID]; ok {
		delete(b.sandboxes, key)
		delete(b.sandboxesByID, sandboxID)
	}
	return nil
}

func (b *fakePodBackend) listenerAddr(cid string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ln, ok := b.liveListeners[cid]; ok {
		return ln.Addr().String()
	}
	return ""
}

func TestPodSandboxIdentityConcurrentReplayAndDeleteByUID(t *testing.T) {
	backend := newFakePodBackend()
	defer backend.closeAll()

	rec, err := NewPodReconciler(t.TempDir(), "boot-node-1", backend)
	if err != nil {
		t.Fatalf("NewPodReconciler: %v", err)
	}
	ctx := context.Background()

	// Pre-create sandbox on backend to simulate timeout-after-create replay before first state save.
	preSB, err := backend.CreateSandbox(ctx, "owner-a", "uid-1", "default", "web")
	if err != nil {
		t.Fatalf("pre-create sandbox: %v", err)
	}

	spec := PodSpec{
		Owner:             "owner-a",
		Namespace:         "default",
		Name:              "web",
		UID:               "uid-1",
		DesiredGeneration: 1,
		InitContainers:    []PodContainerSpec{{Name: "init-cfg", Image: "busybox:1.36"}},
		Containers:        []PodContainerSpec{{Name: "app", Image: "nginx:1.27"}},
	}

	// 8 concurrent replays converge on exactly ONE sandbox and ONE container start.
	var wg sync.WaitGroup
	results := make([]PodStatus, 8)
	errs := make([]error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = rec.ReconcilePod(ctx, spec)
		}(i)
	}
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("goroutine %d error: %v", i, e)
		}
		if results[i].SandboxID != preSB.SandboxID {
			t.Fatalf("goroutine %d sandbox mismatch: got %q want %q", i, results[i].SandboxID, preSB.SandboxID)
		}
		if results[i].RestartOwner != "external" {
			t.Fatalf("expected RestartOwner=external, got %q", results[i].RestartOwner)
		}
	}
	if got := backend.createSandboxCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 CreateSandbox call (adopted pre-existing), got %d", got)
	}
	if got := backend.startAppCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 StartAppContainer call across 8 concurrent replays, got %d", got)
	}

	// Conflicting spec at same DesiredGeneration is refused.
	conflicting := spec
	conflicting.Containers = []PodContainerSpec{{Name: "app", Image: "nginx:1.28"}}
	if _, err := rec.ReconcilePod(ctx, conflicting); !errors.Is(err, ErrConflictingSpec) {
		t.Fatalf("expected ErrConflictingSpec, got %v", err)
	}

	// Advance to generation 2, then reject stale generation 1.
	gen2 := spec
	gen2.DesiredGeneration = 2
	if _, err := rec.ReconcilePod(ctx, gen2); err != nil {
		t.Fatalf("gen2 reconcile: %v", err)
	}
	if _, err := rec.ReconcilePod(ctx, spec); !errors.Is(err, ErrStaleDesiredState) {
		t.Fatalf("expected ErrStaleDesiredState, got %v", err)
	}

	// Cross-owner reconcile is refused.
	wrongOwner := gen2
	wrongOwner.Owner = "owner-b"
	if _, err := rec.ReconcilePod(ctx, wrongOwner); !errors.Is(err, ErrUnauthorizedOwner) {
		t.Fatalf("expected ErrUnauthorizedOwner, got %v", err)
	}

	// Recreate Pod with same name "web" under a new UID "uid-2"; deleting "uid-1" MUST NOT remove "uid-2".
	specUID2 := PodSpec{
		Owner:             "owner-a",
		Namespace:         "default",
		Name:              "web",
		UID:               "uid-2",
		DesiredGeneration: 1,
		Containers:        []PodContainerSpec{{Name: "app", Image: "nginx:1.27"}},
	}
	st2, err := rec.ReconcilePod(ctx, specUID2)
	if err != nil {
		t.Fatalf("reconcile uid-2: %v", err)
	}
	if err := rec.DeletePod(ctx, "owner-a", "uid-1", time.Second); err != nil {
		t.Fatalf("delete uid-1: %v", err)
	}
	// Deleting uid-1 a second time is idempotent and still preserves uid-2.
	if err := rec.DeletePod(ctx, "owner-a", "uid-1", time.Second); err != nil {
		t.Fatalf("second delete uid-1: %v", err)
	}
	stillAlive, err := rec.InspectPod("owner-a", "uid-2")
	if err != nil {
		t.Fatalf("uid-2 was unexpectedly removed when deleting uid-1: %v", err)
	}
	if stillAlive.SandboxID != st2.SandboxID || stillAlive.Phase != PodPhaseRunning {
		t.Fatalf("unexpected uid-2 status: %+v", stillAlive)
	}
}

func TestPodSandboxOrderedInitSharedNetNSAndSingleSiblingRestart(t *testing.T) {
	backend := newFakePodBackend()
	defer backend.closeAll()

	rec, err := NewPodReconciler(t.TempDir(), "boot-node-1", backend)
	if err != nil {
		t.Fatalf("NewPodReconciler: %v", err)
	}
	ctx := context.Background()

	// 1. Failed init prevents application container startup.
	backend.initExitCodes["init-fail"] = 17
	failSpec := PodSpec{
		Owner:             "owner-a",
		Namespace:         "default",
		Name:              "broken-init",
		UID:               "uid-init-fail",
		DesiredGeneration: 1,
		InitContainers: []PodContainerSpec{
			{Name: "init-ok", Image: "alpine:3.21"},
			{Name: "init-fail", Image: "alpine:3.21"},
			{Name: "init-never", Image: "alpine:3.21"},
		},
		Containers: []PodContainerSpec{
			{Name: "app", Image: "nginx:1.27"},
		},
	}
	failStatus, err := rec.ReconcilePod(ctx, failSpec)
	if err != nil {
		t.Fatalf("reconcile failed-init pod: %v", err)
	}
	if failStatus.Phase != PodPhaseFailed {
		t.Fatalf("expected PodPhaseFailed, got %s", failStatus.Phase)
	}
	if len(failStatus.ContainerStatuses) != 0 {
		t.Fatalf("application containers must not start after init failure, got %+v", failStatus.ContainerStatuses)
	}
	if got := failStatus.InitStatuses["init-fail"].LastExit; got == nil || got.ExitCode != 17 {
		t.Fatalf("expected init-fail exit code 17, got %+v", got)
	}

	// 2. Ordered init containers followed by two app containers sharing Pod loopback & IP.
	backend.initRuns = nil
	multiSpec := PodSpec{
		Owner:             "owner-a",
		Namespace:         "prod",
		Name:              "api-pair",
		UID:               "uid-multi",
		DesiredGeneration: 1,
		InitContainers: []PodContainerSpec{
			{Name: "init-1", Image: "alpine:3.21"},
			{Name: "init-2", Image: "alpine:3.21"},
		},
		Containers: []PodContainerSpec{
			{Name: "server", Image: "app:v1", Env: map[string]string{"BIND_LOOPBACK": "1"}},
			{Name: "sidecar", Image: "sidecar:v1"},
		},
	}
	st, err := rec.ReconcilePod(ctx, multiSpec)
	if err != nil {
		t.Fatalf("reconcile multi pod: %v", err)
	}
	if st.Phase != PodPhaseRunning {
		t.Fatalf("expected Running, got %s", st.Phase)
	}
	if len(backend.initRuns) != 2 || backend.initRuns[0] != "init-1" || backend.initRuns[1] != "init-2" {
		t.Fatalf("init containers ran out of order: %v", backend.initRuns)
	}

	serverCID := st.ContainerStatuses["server"].ContainerID
	sidecarCID := st.ContainerStatuses["sidecar"].ContainerID
	addr := backend.listenerAddr(serverCID)
	if addr == "" {
		t.Fatalf("expected live loopback listener for server container")
	}

	// Sidecar reaches server over shared Pod localhost and observes Pod IP identity.
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("localhost dial failed: %v", err)
	}
	banner, _ := io.ReadAll(conn)
	_ = conn.Close()
	expectedBanner := fmt.Sprintf("podIP=%s cid=%s\n", st.PodIP, serverCID)
	if string(banner) != expectedBanner {
		t.Fatalf("unexpected Pod localhost banner: got %q want %q", string(banner), expectedBanner)
	}

	// Restart sidecar ONLY: healthy sibling server keeps exact ContainerID, Attempt=1, and stays live!
	restarted, err := rec.RestartContainer(ctx, "owner-a", "uid-multi", "sidecar", time.Second)
	if err != nil {
		t.Fatalf("RestartContainer sidecar: %v", err)
	}
	if restarted.ContainerStatuses["sidecar"].Attempt != 2 || restarted.ContainerStatuses["sidecar"].ContainerID == sidecarCID {
		t.Fatalf("expected sidecar attempt 2 with new container ID, got %+v", restarted.ContainerStatuses["sidecar"])
	}
	if restarted.ContainerStatuses["server"].Attempt != 1 || restarted.ContainerStatuses["server"].ContainerID != serverCID {
		t.Fatalf("healthy sibling server was unexpectedly replaced: %+v", restarted.ContainerStatuses["server"])
	}
	// Verify server still accepts localhost connections uninterrupted.
	conn2, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("sibling server stopped serving after sidecar restart: %v", err)
	}
	_ = conn2.Close()
}

func TestPodSandboxRebootRecoveryLostStartReplyAndUnknownOutcome(t *testing.T) {
	stateDir := t.TempDir()
	backend := newFakePodBackend()
	defer backend.closeAll()
	ctx := context.Background()

	rec1, err := NewPodReconciler(stateDir, "boot-1", backend)
	if err != nil {
		t.Fatalf("NewPodReconciler boot-1: %v", err)
	}

	// 1. Pod with 3 containers: one survives reboot, one exits with code 137, one vanishes without evidence.
	spec := PodSpec{
		Owner:             "owner-a",
		Namespace:         "default",
		Name:              "recover-me",
		UID:               "uid-rec",
		DesiredGeneration: 1,
		Containers: []PodContainerSpec{
			{Name: "live", Image: "app:v1"},
			{Name: "oomed", Image: "app:v1"},
			{Name: "vanished", Image: "app:v1"},
		},
	}
	st, err := rec1.ReconcilePod(ctx, spec)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	liveCID := st.ContainerStatuses["live"].ContainerID
	oomCID := st.ContainerStatuses["oomed"].ContainerID
	vanishedCID := st.ContainerStatuses["vanished"].ContainerID

	// Simulate OOM exit with evidence on oomed, and abrupt disappearance without evidence on vanished.
	backend.mu.Lock()
	backend.containers[oomCID].running = false
	backend.containers[oomCID].exit = &ContainerExitEvidence{ExitCode: 137, Reason: "OOMKilled", FinishedAt: time.Now().UTC()}
	delete(backend.containers, vanishedCID)
	backend.mu.Unlock()

	// 2. Simulate lost start reply on a second Pod: backend starts container, RPC returns timeout.
	backend.failNextStartFor["web"] = errors.New("rpc timeout after start")
	lostSpec := PodSpec{
		Owner:             "owner-a",
		Namespace:         "default",
		Name:              "lost-reply",
		UID:               "uid-lost",
		DesiredGeneration: 1,
		Containers:        []PodContainerSpec{{Name: "web", Image: "nginx:1.27"}},
	}
	lostSt, err := rec1.ReconcilePod(ctx, lostSpec)
	if err != nil {
		t.Fatalf("reconcile lost-reply pod returned unexpected hard error: %v", err)
	}
	if !lostSt.ContainerStatuses["web"].OutcomeUnknown {
		t.Fatalf("expected OutcomeUnknown after lost start reply, got %+v", lostSt.ContainerStatuses["web"])
	}

	// Worker restarts under new boot ID "boot-2" and recovers persisted state.
	rec2, err := NewPodReconciler(stateDir, "boot-2", backend)
	if err != nil {
		t.Fatalf("NewPodReconciler boot-2: %v", err)
	}
	recovered, err := rec2.Recover(ctx)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(recovered) != 2 {
		t.Fatalf("expected 2 recovered pods, got %d", len(recovered))
	}

	recPod, err := rec2.InspectPod("owner-a", "uid-rec")
	if err != nil {
		t.Fatalf("InspectPod uid-rec: %v", err)
	}
	if recPod.BootID != "boot-2" {
		t.Fatalf("expected updated bootID boot-2, got %q", recPod.BootID)
	}
	if cs := recPod.ContainerStatuses["live"]; !cs.Recovered || cs.Phase != ContainerPhaseRunning || cs.ContainerID != liveCID {
		t.Fatalf("expected live container recovered running with same ID, got %+v", cs)
	}
	if cs := recPod.ContainerStatuses["oomed"]; cs.Phase != ContainerPhaseExited || cs.LastExit == nil || cs.LastExit.ExitCode != 137 {
		t.Fatalf("expected oomed container to retain exit 137, got %+v", cs)
	}
	if cs := recPod.ContainerStatuses["vanished"]; !cs.OutcomeUnknown || cs.Phase != ContainerPhaseUnknown {
		t.Fatalf("expected vanished container to record explicit unknown outcome, got %+v", cs)
	}

	// Replaying lostSpec after reboot reattaches cleanly to the already-running backend container (no duplicate!).
	startsBeforeReplay := backend.startAppCalls.Load()
	replayed, err := rec2.ReconcilePod(ctx, lostSpec)
	if err != nil {
		t.Fatalf("replay lostSpec: %v", err)
	}
	if !replayed.ContainerStatuses["web"].Recovered || replayed.ContainerStatuses["web"].Phase != ContainerPhaseRunning {
		t.Fatalf("expected lost-reply container to reattach with Recovered=true, got %+v", replayed.ContainerStatuses["web"])
	}
	if backend.startAppCalls.Load() != startsBeforeReplay {
		t.Fatalf("replay must reattach to existing attempt rather than starting a duplicate task")
	}
}

func TestPodSandboxPartialSetupIdempotentDeleteMultiOwnerAndHTTP(t *testing.T) {
	backend := newFakePodBackend()
	defer backend.closeAll()
	ctx := context.Background()

	rec, err := NewPodReconciler(t.TempDir(), "boot-http", backend)
	if err != nil {
		t.Fatalf("NewPodReconciler: %v", err)
	}

	// Owner B has a healthy running Pod.
	ownerBSpec := PodSpec{
		Owner:             "owner-b",
		Namespace:         "default",
		Name:              "keep-alive",
		UID:               "uid-b",
		DesiredGeneration: 1,
		Containers:        []PodContainerSpec{{Name: "srv", Image: "nginx:1.27"}},
	}
	stB, err := rec.ReconcilePod(ctx, ownerBSpec)
	if err != nil {
		t.Fatalf("reconcile owner-b: %v", err)
	}

	// Owner A fails during partial setup (sandbox created, init errors).
	backend.initErrors["init-boom"] = errors.New("image unpack io error")
	ownerASpec := PodSpec{
		Owner:             "owner-a",
		Namespace:         "default",
		Name:              "partial",
		UID:               "uid-a",
		DesiredGeneration: 1,
		InitContainers:    []PodContainerSpec{{Name: "init-boom", Image: "broken:v1"}},
		Containers:        []PodContainerSpec{{Name: "app", Image: "app:v1"}},
	}
	if _, err := rec.ReconcilePod(ctx, ownerASpec); err == nil {
		t.Fatalf("expected init error during partial setup")
	}

	// Stop/remove twice after partial setup reclaims owner-a's sandbox and preserves owner-b.
	if err := rec.DeletePod(ctx, "owner-a", "uid-a", time.Second); err != nil {
		t.Fatalf("first delete after partial setup: %v", err)
	}
	if err := rec.DeletePod(ctx, "owner-a", "uid-a", time.Second); err != nil {
		t.Fatalf("second delete must be idempotent: %v", err)
	}
	if _, found, _ := backend.FindSandbox(ctx, "owner-a", "uid-a"); found {
		t.Fatalf("owner-a sandbox was not reclaimed")
	}
	if sbB, found, _ := backend.FindSandbox(ctx, "owner-b", "uid-b"); !found || sbB.SandboxID != stB.SandboxID {
		t.Fatalf("owner-b sandbox was disrupted during owner-a cleanup")
	}

	// Verify HTTP handler authorization & lifecycle routes.
	srv := httptest.NewServer(newPodReconcilerHTTPHandler(rec))
	defer srv.Close()

	// Cross-owner inspect returns 403 Forbidden.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/micropod/pods/uid-b", nil)
	req.Header.Set("X-Micropod-Owner", "owner-a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http get cross-owner: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-owner inspect, got %d", resp.StatusCode)
	}

	// Owner-B can reconcile & restart via HTTP.
	body, _ := json.Marshal(ownerBSpec)
	reqRec, _ := http.NewRequest(http.MethodPost, srv.URL+"/micropod/pods/reconcile", bytes.NewReader(body))
	reqRec.Header.Set("X-Micropod-Owner", "owner-b")
	respRec, err := http.DefaultClient.Do(reqRec)
	if err != nil {
		t.Fatalf("http reconcile: %v", err)
	}
	_ = respRec.Body.Close()
	if respRec.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on owner-b reconcile, got %d", respRec.StatusCode)
	}

	reqRestart, _ := http.NewRequest(http.MethodPost, srv.URL+"/micropod/pods/uid-b/containers/srv/restart", nil)
	reqRestart.Header.Set("X-Micropod-Owner", "owner-b")
	respRestart, err := http.DefaultClient.Do(reqRestart)
	if err != nil {
		t.Fatalf("http restart: %v", err)
	}
	var restarted PodStatus
	_ = json.NewDecoder(respRestart.Body).Decode(&restarted)
	_ = respRestart.Body.Close()
	if respRestart.StatusCode != http.StatusOK || restarted.ContainerStatuses["srv"].Attempt != 2 {
		t.Fatalf("expected 200 and attempt 2, got status=%d pod=%+v", respRestart.StatusCode, restarted)
	}
}
