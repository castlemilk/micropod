package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type fakeOCIHandle struct {
	pid      int
	exitCh   chan struct{}
	once     sync.Once
	exitCode int
	sig      int
}

func (h *fakeOCIHandle) PID() int { return h.pid }

func (h *fakeOCIHandle) Kill(sig syscall.Signal) error {
	h.once.Do(func() {
		h.sig = int(sig)
		h.exitCode = 128 + int(sig)
		close(h.exitCh)
	})
	return nil
}

func (h *fakeOCIHandle) Wait() (int, int) {
	<-h.exitCh
	return h.exitCode, h.sig
}

type fakeOCIShimBackend struct {
	mu          sync.Mutex
	nextPID     atomic.Int32
	live        map[string]*fakeOCIHandle
	startCalled atomic.Int32
}

func newFakeOCIShimBackend() *fakeOCIShimBackend {
	b := &fakeOCIShimBackend{live: make(map[string]*fakeOCIHandle)}
	b.nextPID.Store(4000)
	return b
}

func (b *fakeOCIShimBackend) StartTask(ctx context.Context, namespace, id string, cfg OCIBundleConfig) (OCIProcessHandle, error) {
	b.startCalled.Add(1)
	h := &fakeOCIHandle{
		pid:    int(b.nextPID.Add(1)),
		exitCh: make(chan struct{}),
	}
	b.mu.Lock()
	b.live[taskKey(namespace, id)] = h
	b.mu.Unlock()
	return h, nil
}

func (b *fakeOCIShimBackend) ExecProcess(ctx context.Context, namespace, id, execID string, proc OCIProcessSpec) (OCIExecResult, error) {
	return OCIExecResult{
		ExecID:   execID,
		ExitCode: 0,
		Stdout:   fmt.Sprintf("uid=%d gid=%d cwd=%s args=%v", proc.User.UID, proc.User.GID, proc.Cwd, proc.Args),
	}, nil
}

func (b *fakeOCIShimBackend) ReattachTask(namespace, id string, pid int) (OCIProcessHandle, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	h, ok := b.live[taskKey(namespace, id)]
	if !ok || h.pid != pid {
		return nil, false
	}
	return h, true
}

func writeTestOCIBundle(t *testing.T, cfg OCIBundleConfig, createRootfs bool) string {
	t.Helper()
	dir := t.TempDir()
	if createRootfs {
		if err := os.MkdirAll(filepath.Join(dir, "rootfs"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOCIRuncProfileCreateDoesNotRunCleanupAndRootlessValidation(t *testing.T) {
	manifest := DefaultLinuxExecutionProfileManifest(TrustDomainPerJob, OCIProfileRootless)
	if err := manifest.Validate(); err != nil {
		t.Fatalf("manifest validate: %v", err)
	}

	stateDir := t.TempDir()
	backend := newFakeOCIShimBackend()
	svc, err := NewOCITaskService(stateDir, manifest, backend)
	if err != nil {
		t.Fatalf("NewOCITaskService: %v", err)
	}

	// 1. Invalid OCI bundle (privileged in rootless mode) MUST be rejected and cleaned cleanly.
	badBundle := writeTestOCIBundle(t, OCIBundleConfig{
		OCIVersion: "1.0.2",
		Root:       OCIRootSpec{Path: "rootfs"},
		Process:    OCIProcessSpec{Args: []string{"/bin/sh"}, Cwd: "/"},
		Linux:      &OCILinuxSpec{Privileged: true},
	}, true)
	if _, err := svc.Create(CreateOCITaskRequest{
		Namespace:   "moby",
		ID:          "bad-privileged",
		BundleDir:   badBundle,
		TenantJobID: "ci-job-1",
	}); err == nil {
		t.Fatal("privileged rootless bundle accepted, want error")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "tasks", "moby", "bad-privileged")); !os.IsNotExist(err) {
		t.Fatalf("failed create left partial task directory: %v", err)
	}

	// 2. Valid rootless OCI bundle: Create must NOT launch the workload!
	goodBundle := writeTestOCIBundle(t, OCIBundleConfig{
		OCIVersion: "1.1.0",
		Root:       OCIRootSpec{Path: "rootfs", Readonly: true},
		Process:    OCIProcessSpec{User: OCIUserSpec{UID: 1000, GID: 1000}, Args: []string{"/bin/sleep", "60"}, Cwd: "/app"},
		Linux: &OCILinuxSpec{
			Namespaces:  []OCINamespaceSpec{{Type: "pid"}, {Type: "mount"}, {Type: "user"}},
			UIDMappings: []OCIIDMapping{{ContainerID: 0, HostID: 100000, Size: 65536}},
			GIDMappings: []OCIIDMapping{{ContainerID: 0, HostID: 100000, Size: 65536}},
		},
	}, true)
	st, err := svc.Create(CreateOCITaskRequest{
		Namespace:     "moby",
		ID:            "rootless-web",
		BundleDir:     goodBundle,
		TenantJobID:   "ci-job-1",
		WorkloadClass: "docker",
	})
	if err != nil {
		t.Fatalf("Create valid rootless bundle: %v", err)
	}
	if st.Status != OCITaskCreated || st.StartCount != 0 || backend.startCalled.Load() != 0 {
		t.Fatalf("Create unexpectedly executed workload: st=%+v startCalls=%d", st, backend.startCalled.Load())
	}

	// 3. Per-job trust domain refuses silently pooling a different CI job onto the same VM.
	if _, err := svc.Create(CreateOCITaskRequest{
		Namespace:   "moby",
		ID:          "other-job-task",
		BundleDir:   goodBundle,
		TenantJobID: "ci-job-2",
	}); err == nil {
		t.Fatal("per-job VM silently pooled a second independent CI job")
	}
}

func TestOCIRuncProfileLifecycleExecKillAndShimReconnection(t *testing.T) {
	manifest := DefaultLinuxExecutionProfileManifest(TrustDomainTrustedDev, OCIProfileRootful)
	stateDir := t.TempDir()
	backend := newFakeOCIShimBackend()
	svc, err := NewOCITaskService(stateDir, manifest, backend)
	if err != nil {
		t.Fatalf("NewOCITaskService: %v", err)
	}

	bundle := writeTestOCIBundle(t, OCIBundleConfig{
		OCIVersion: "1.2.0",
		Root:       OCIRootSpec{Path: "rootfs"},
		Process:    OCIProcessSpec{User: OCIUserSpec{UID: 0, GID: 0}, Args: []string{"/usr/bin/buildkit-step"}, Cwd: "/src"},
		Linux:      &OCILinuxSpec{Namespaces: []OCINamespaceSpec{{Type: "pid"}, {Type: "mount"}, {Type: "network"}}},
	}, true)

	// Run a BuildKit executor workload directly on containerd/runc profile (no Kubernetes).
	if _, err := svc.Create(CreateOCITaskRequest{
		Namespace:     "buildkit",
		ID:            "bk-step-1",
		BundleDir:     bundle,
		WorkloadClass: "buildkit-executor",
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	started, err := svc.Start(context.Background(), "buildkit", "bk-step-1")
	if err != nil || started.Status != OCITaskRunning || started.PID <= 0 {
		t.Fatalf("Start: st=%+v err=%v", started, err)
	}

	// Exec preserves UID/GID/cwd.
	execRes, err := svc.Exec(context.Background(), "buildkit", "bk-step-1", OCIExecRequest{
		ExecID:  "exec-1",
		Process: OCIProcessSpec{User: OCIUserSpec{UID: 1001, GID: 1001}, Args: []string{"id"}, Cwd: "/src"},
	})
	if err != nil || execRes.ExitCode != 0 || execRes.Stdout != "uid=1001 gid=1001 cwd=/src args=[id]" {
		t.Fatalf("Exec mismatch: res=%+v err=%v", execRes, err)
	}

	// Simulate control-plane restart & shim reconnection against the same stateDir + live backend.
	reconnected, err := NewOCITaskService(stateDir, manifest, backend)
	if err != nil {
		t.Fatalf("reconnect service: %v", err)
	}
	if got := len(reconnected.List()); got != 1 {
		t.Fatalf("reconnected task count = %d, want 1 (zero orphan/dup)", got)
	}
	if backend.startCalled.Load() != 1 {
		t.Fatalf("reconnect duplicated task start: startCalled=%d", backend.startCalled.Load())
	}

	// Delete without force MUST fail while running.
	if err := reconnected.Delete("buildkit", "bk-step-1", false); err == nil {
		t.Fatal("Delete without force succeeded on running task")
	}

	// Kill with SIGTERM propagates exact 128+15=143 exit status through reattached shim handle!
	if err := reconnected.Kill("buildkit", "bk-step-1", syscall.SIGTERM); err != nil {
		t.Fatalf("Kill after reconnect: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stopped, err := reconnected.Wait(ctx, "buildkit", "bk-step-1")
	if err != nil || stopped.Status != OCITaskStopped || stopped.ExitCode != 143 {
		t.Fatalf("Wait after SIGTERM: st=%+v err=%v", stopped, err)
	}
	if err := reconnected.Delete("buildkit", "bk-step-1", false); err != nil {
		t.Fatalf("Delete stopped task: %v", err)
	}
	if len(reconnected.List()) != 0 {
		t.Fatalf("tasks left after Delete: %+v", reconnected.List())
	}
}
