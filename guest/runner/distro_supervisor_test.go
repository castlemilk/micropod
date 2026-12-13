package main

import (
	"context"
	"errors"
	"sync"
	"testing"
)

type fakeDistroBackend struct {
	mu                sync.Mutex
	nextPID           int
	running           map[string]int
	cgroups           map[string]map[string]string
	mounts            map[string]string
	netns             map[string]string
	snapshots         map[string]DistroRuntimeSnapshot
	supervisorHealthy bool
}

func newFakeDistroBackend() *fakeDistroBackend {
	return &fakeDistroBackend{
		nextPID:           2000,
		running:           make(map[string]int),
		cgroups:           make(map[string]map[string]string),
		mounts:            make(map[string]string),
		netns:             make(map[string]string),
		snapshots:         make(map[string]DistroRuntimeSnapshot),
		supervisorHealthy: true,
	}
}

func (b *fakeDistroBackend) BootDistro(_ context.Context, rec DistroRecord, cgroupFiles map[string]string) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextPID++
	pid := b.nextPID
	b.running[rec.Name] = pid
	cp := make(map[string]string, len(cgroupFiles))
	for k, v := range cgroupFiles {
		cp[k] = v
	}
	b.cgroups[rec.CgroupPath] = cp
	b.mounts[rec.Name] = rec.MountRoot
	b.netns[rec.Name] = rec.NetNSPath
	b.snapshots[rec.Name] = DistroRuntimeSnapshot{
		Name:                 rec.Name,
		GuestAccountingScope: "cgroup-v2-leaf",
		HostAccountingScope:  "shared-vm-rss",
		GuestMemoryCurrent:   24 << 20,
		GuestPIDsCurrent:     8,
		HostFootprintBytes:   28 << 20,
		SupervisorHealthy:    b.supervisorHealthy,
		AppliedLimits:        rec.Limits,
	}
	return pid, nil
}

func (b *fakeDistroBackend) ApplyCgroupLimits(_ context.Context, cgroupPath string, cgroupFiles map[string]string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := make(map[string]string, len(cgroupFiles))
	for k, v := range cgroupFiles {
		cp[k] = v
	}
	b.cgroups[cgroupPath] = cp
	return nil
}

func (b *fakeDistroBackend) IsDistroAlive(_ context.Context, name string, initPID int) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	pid, ok := b.running[name]
	return ok && pid == initPID, nil
}

func (b *fakeDistroBackend) StopDistro(_ context.Context, rec DistroRecord) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.running, rec.Name)
	delete(b.mounts, rec.Name)
	delete(b.netns, rec.Name)
	return nil
}

func (b *fakeDistroBackend) CleanupDistro(_ context.Context, rec DistroRecord) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.running, rec.Name)
	delete(b.mounts, rec.Name)
	delete(b.netns, rec.Name)
	delete(b.cgroups, rec.CgroupPath)
	delete(b.snapshots, rec.Name)
	return nil
}

func (b *fakeDistroBackend) ReadSnapshot(_ context.Context, rec DistroRecord) (DistroRuntimeSnapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	sn := b.snapshots[rec.Name]
	sn.SupervisorHealthy = b.supervisorHealthy
	sn.AppliedLimits = rec.Limits
	return sn, nil
}

func (b *fakeDistroBackend) VerifyNoLeaks(_ context.Context, name string) (DistroResourceLeakCheck, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out DistroResourceLeakCheck
	if pid, ok := b.running[name]; ok {
		out.RemainingPIDs = append(out.RemainingPIDs, pid)
	}
	if m, ok := b.mounts[name]; ok {
		out.RemainingMounts = append(out.RemainingMounts, m)
	}
	if n, ok := b.netns[name]; ok {
		out.RemainingNetNS = append(out.RemainingNetNS, n)
	}
	cgKey := "/sys/fs/cgroup/micropod-distros.slice/distro-" + name
	if _, ok := b.cgroups[cgKey]; ok {
		out.RemainingCgroup = append(out.RemainingCgroup, cgKey)
	}
	return out, nil
}

func TestSharedKernelDistroLifecycleRestartRecoveryAndZeroLeaks(t *testing.T) {
	stateDir := t.TempDir()
	backend := newFakeDistroBackend()
	ctx := context.Background()

	sup1, err := NewSharedKernelDistroSupervisor(stateDir, SharedKernelCapabilities(true), backend)
	if err != nil {
		t.Fatalf("NewSharedKernelDistroSupervisor: %v", err)
	}

	// Names colliding with supervisor slice are refused.
	if _, err := sup1.Create("supervisor", "ubuntu-24.04", DistroResourceLimits{}); !errors.Is(err, ErrSupervisorProtection) {
		t.Fatalf("expected ErrSupervisorProtection for reserved name, got %v", err)
	}

	limits := DistroResourceLimits{
		CPUMillicores:   1500,
		MemoryHighBytes: 512 << 20,
		MemoryMaxBytes:  768 << 20,
		PIDsMax:         256,
		IOMaxReadBPS:    50 << 20,
		IOMaxWriteBPS:   25 << 20,
	}
	rec, err := sup1.Create("ubuntu-dev", "ubuntu-24.04", limits)
	if err != nil {
		t.Fatalf("Create ubuntu-dev: %v", err)
	}
	if len(rec.DroppedHostCaps) == 0 {
		t.Fatalf("expected host-control capabilities stripped from shared-kernel distro")
	}

	booted, err := sup1.Boot(ctx, "ubuntu-dev")
	if err != nil || booted.State != DistroStateRunning || booted.InitPID == 0 {
		t.Fatalf("Boot ubuntu-dev: rec=%+v err=%v", booted, err)
	}

	// Verify exact cgroup v2 control files rendered.
	cg := backend.cgroups[booted.CgroupPath]
	if cg["cpu.max"] != "150000 100000" || cg["memory.high"] != "536870912" || cg["memory.max"] != "805306368" || cg["pids.max"] != "256" {
		t.Fatalf("unexpected cgroup v2 control files: %+v", cg)
	}

	// Supervisor restart recovers running ownership AND preserves configured resource policy.
	sup2, err := NewSharedKernelDistroSupervisor(stateDir, SharedKernelCapabilities(true), backend)
	if err != nil {
		t.Fatalf("restart supervisor: %v", err)
	}
	recovered, err := sup2.RecoverAfterSupervisorRestart(ctx)
	if err != nil || len(recovered) != 1 || !recovered[0].RecoveredOnRestart || recovered[0].Limits != limits {
		t.Fatalf("unexpected restart recovery: %+v err=%v", recovered, err)
	}

	// Stop & Delete confirm zero leaked processes, mounts, netns, or cgroups.
	if _, err := sup2.Stop(ctx, "ubuntu-dev"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	leaks, err := sup2.Delete(ctx, "ubuntu-dev")
	if err != nil || !leaks.Clean() {
		t.Fatalf("Delete reported leaks: %+v err=%v", leaks, err)
	}
	if _, exists := sup2.Get("ubuntu-dev"); exists {
		t.Fatalf("deleted distro still tracked in supervisor")
	}
}

func TestSharedKernelResourceContentionIsolationAndCapabilityErrors(t *testing.T) {
	backend := newFakeDistroBackend()
	ctx := context.Background()

	// Unsupported io.max fails explicitly instead of silently ignoring.
	noIOCaps := SharedKernelCapabilities(false)
	supNoIO, err := NewSharedKernelDistroSupervisor(t.TempDir(), noIOCaps, backend)
	if err != nil {
		t.Fatalf("NewSharedKernelDistroSupervisor: %v", err)
	}
	if _, err := supNoIO.Create("io-bad", "debian-12", DistroResourceLimits{IOMaxReadBPS: 10 << 20}); !errors.Is(err, ErrUnsupportedResourceControl) {
		t.Fatalf("expected ErrUnsupportedResourceControl for io.max when unsupported, got %v", err)
	}
	// Isolated VM mode rejects memory.high explicitly.
	if err := (DistroResourceLimits{MemoryHighBytes: 128 << 20}).Validate(IsolatedVMCapabilities()); !errors.Is(err, ErrUnsupportedResourceControl) {
		t.Fatalf("expected ErrUnsupportedResourceControl for memory.high on isolated-vm, got %v", err)
	}
	// memory.high > memory.max is invalid.
	if err := (DistroResourceLimits{MemoryHighBytes: 512 << 20, MemoryMaxBytes: 256 << 20}).Validate(noIOCaps); !errors.Is(err, ErrInvalidResourceLimits) {
		t.Fatalf("expected ErrInvalidResourceLimits for memory.high > memory.max, got %v", err)
	}

	// Contention test: noisy distro exhausts CPU, memory, and PIDs while supervisor & sibling stay healthy.
	_, _ = supNoIO.Create("noisy", "alpine-3.21", DistroResourceLimits{
		CPUMillicores: 500, MemoryHighBytes: 64 << 20, MemoryMaxBytes: 96 << 20, PIDsMax: 32,
	})
	_, _ = supNoIO.Create("sibling", "ubuntu-24.04", DistroResourceLimits{
		CPUMillicores: 1000, MemoryHighBytes: 256 << 20, MemoryMaxBytes: 512 << 20, PIDsMax: 128,
	})
	_, _ = supNoIO.Boot(ctx, "noisy")
	_, _ = supNoIO.Boot(ctx, "sibling")

	// Simulate noisy hitting cpu.max throttle, memory.high reclaim + OOM kill, and pids.max fork rejection.
	backend.mu.Lock()
	noisySnap := backend.snapshots["noisy"]
	noisySnap.GuestCPUThrottledCount = 42
	noisySnap.GuestMemoryCurrent = 96 << 20
	noisySnap.GuestMemoryHighEvents = 19
	noisySnap.GuestOOMKills = 1
	noisySnap.GuestPIDsCurrent = 32
	noisySnap.GuestPIDsRejected = 15
	backend.snapshots["noisy"] = noisySnap
	backend.mu.Unlock()

	measNoisy, err := supNoIO.Measure(ctx, "noisy")
	if err != nil {
		t.Fatalf("Measure noisy: %v", err)
	}
	measSibling, err := supNoIO.Measure(ctx, "sibling")
	if err != nil {
		t.Fatalf("Measure sibling: %v", err)
	}
	if !measNoisy.SupervisorHealthy || !measSibling.SupervisorHealthy {
		t.Fatalf("noisy distro contention must never break supervisor")
	}
	if measSibling.GuestOOMKills != 0 || measSibling.GuestPIDsRejected != 0 || measSibling.GuestAccountingScope != "cgroup-v2-leaf" || measSibling.HostAccountingScope != "shared-vm-rss" {
		t.Fatalf("sibling distro was impacted or accounting scope wrong: %+v", measSibling)
	}

	// Live resource-limit update persists and applies to cgroup v2 leaf.
	updatedLimits := DistroResourceLimits{CPUMillicores: 2000, MemoryHighBytes: 512 << 20, MemoryMaxBytes: 1024 << 20, PIDsMax: 256}
	updated, err := supNoIO.UpdateLimits(ctx, "sibling", updatedLimits)
	if err != nil || updated.Limits != updatedLimits {
		t.Fatalf("UpdateLimits failed: %+v err=%v", updated, err)
	}
	if backend.cgroups[updated.CgroupPath]["cpu.max"] != "200000 100000" {
		t.Fatalf("updated cpu.max not applied: %+v", backend.cgroups[updated.CgroupPath])
	}

	// Density comparison preserves isolated VM mode explicitly.
	cmp := CompareSharedKernelVsIsolatedVM(6)
	if !cmp.IsolatedVMPreserved || cmp.SharedKernelMemMiB >= cmp.IsolatedVMMemMiB || cmp.SharedKernelStartupMS >= cmp.IsolatedVMStartupMS {
		t.Fatalf("unexpected shared-kernel vs isolated-vm comparison: %+v", cmp)
	}
}
