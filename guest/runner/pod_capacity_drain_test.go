package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type fakeDrainExecutor struct {
	mu               sync.Mutex
	hookDelay        time.Duration
	termExits        map[string]bool
	failKillOnce     map[string]bool
	failCleanupOnce  map[string]bool
	hookDeadlines    map[string]time.Time
	termDeadlines    map[string]time.Time
	killCalled       map[string]int
	tasksByOwner     map[string][]string
	mountsByOwner    map[string][]string
	netsByOwner      map[string][]string
	protectedImages  []string
	protectedVolumes []string
}

func newFakeDrainExecutor() *fakeDrainExecutor {
	return &fakeDrainExecutor{
		termExits:        make(map[string]bool),
		failKillOnce:     make(map[string]bool),
		failCleanupOnce:  make(map[string]bool),
		hookDeadlines:    make(map[string]time.Time),
		termDeadlines:    make(map[string]time.Time),
		killCalled:       make(map[string]int),
		tasksByOwner:     make(map[string][]string),
		mountsByOwner:    make(map[string][]string),
		netsByOwner:      make(map[string][]string),
		protectedImages:  []string{"ghcr.io/org/base:pinned"},
		protectedVolumes: []string{"vol-shared-cache-golden"},
	}
}

func (e *fakeDrainExecutor) RunPreStopHook(ctx context.Context, pod DrainablePod) error {
	e.mu.Lock()
	if dl, ok := ctx.Deadline(); ok {
		e.hookDeadlines[pod.PodUID] = dl
	}
	delay := e.hookDelay
	e.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (e *fakeDrainExecutor) SendSIGTERM(ctx context.Context, pod DrainablePod) (bool, error) {
	e.mu.Lock()
	if dl, ok := ctx.Deadline(); ok {
		e.termDeadlines[pod.PodUID] = dl
	}
	exits := e.termExits[pod.PodUID]
	e.mu.Unlock()
	if exits {
		return true, nil
	}
	<-ctx.Done()
	return false, ctx.Err()
}

func (e *fakeDrainExecutor) ForceSIGKILL(_ context.Context, pod DrainablePod) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.killCalled[pod.PodUID]++
	if e.failKillOnce[pod.PodUID] {
		delete(e.failKillOnce, pod.PodUID)
		return errors.New("containerd task kill reply lost")
	}
	return nil
}

func (e *fakeDrainExecutor) CleanupPodResources(_ context.Context, pod DrainablePod) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.failCleanupOnce[pod.PodUID] {
		delete(e.failCleanupOnce, pod.PodUID)
		return errors.New("unmount response lost")
	}
	e.tasksByOwner[pod.Owner] = removeStrings(e.tasksByOwner[pod.Owner], pod.Tasks)
	e.mountsByOwner[pod.Owner] = removeStrings(e.mountsByOwner[pod.Owner], pod.Mounts)
	e.netsByOwner[pod.Owner] = removeStrings(e.netsByOwner[pod.Owner], pod.NetworkRefs)
	return nil
}

func (e *fakeDrainExecutor) InspectOwnerInventory(_ context.Context, owner string) (OwnerInventorySnapshot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return OwnerInventorySnapshot{
		RemainingTasks:       append([]string(nil), e.tasksByOwner[owner]...),
		RemainingMounts:      append([]string(nil), e.mountsByOwner[owner]...),
		RemainingNetworkRefs: append([]string(nil), e.netsByOwner[owner]...),
		ProtectedImages:      append([]string(nil), e.protectedImages...),
		ProtectedVolumes:     append([]string(nil), e.protectedVolumes...),
	}, nil
}

func removeStrings(src, drop []string) []string {
	dropSet := make(map[string]struct{}, len(drop))
	for _, d := range drop {
		dropSet[d] = struct{}{}
	}
	var out []string
	for _, s := range src {
		if _, rm := dropSet[s]; !rm {
			out = append(out, s)
		}
	}
	return out
}

func TestCapacityReportUnitsPressureStaleTelemetryAndEnforcementDistinction(t *testing.T) {
	exec := newFakeDrainExecutor()
	reserved := NodeResourceQuantities{
		CPUMillicores:         500,
		MemoryBytes:           512 << 20,
		EphemeralStorageBytes: 2 << 30,
		PIDs:                  256,
	}
	mgr, err := NewNodeCapacityDrainManager("node-1", t.TempDir(), reserved, exec)
	if err != nil {
		t.Fatalf("NewNodeCapacityDrainManager: %v", err)
	}
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	now := t0
	mgr.now = func() time.Time { return now }

	mgr.UpdateTelemetry(capacityTelemetrySnapshot{
		Capacity: NodeResourceQuantities{
			CPUMillicores:         4000,
			MemoryBytes:           8 << 30,
			EphemeralStorageBytes: 40 << 30,
			PIDs:                  4096,
		},
		MemoryPressure:     true,
		MemoryPressureWhy:  "memory.pressure full avg10=62%",
		EnforcementActions: []string{"oom-thrash-kill:ctr-runaway"},
		ObservedAt:         t0,
	})

	_ = mgr.AdmitPod(DrainablePod{
		Owner:   "owner-a",
		PodUID:  "uid-1",
		PodName: "web",
		Resources: NodeResourceQuantities{
			CPUMillicores:         1000,
			MemoryBytes:           1 << 30,
			EphemeralStorageBytes: 1 << 30,
			PIDs:                  100,
		},
	})

	rep := mgr.ReportCapacity()
	if rep.Units["cpu"] != "millicores" || rep.Units["memory"] != "bytes" || rep.Units["ephemeralStorage"] != "bytes" || rep.Units["pids"] != "count" {
		t.Fatalf("missing units in capacity report: %+v", rep.Units)
	}
	if rep.Allocatable.CPUMillicores != 3500 || rep.Available.CPUMillicores != 2500 {
		t.Fatalf("unexpected CPU allocatable/available: %+v / %+v", rep.Allocatable, rep.Available)
	}
	if rep.TelemetryStale {
		t.Fatalf("fresh telemetry should not be marked stale")
	}
	if rep.PressureSignals[0].Type != "MemoryPressure" || !rep.PressureSignals[0].Active || rep.PressureSignals[0].Kind != PressureKindSignal {
		t.Fatalf("expected active MemoryPressure signal, got %+v", rep.PressureSignals[0])
	}
	if len(rep.EnforcementActions) != 1 {
		t.Fatalf("expected enforcement action separated from pressure signal, got %+v", rep.EnforcementActions)
	}

	// Advancing clock past staleThreshold distinguishes stale telemetry explicitly.
	now = t0.Add(60 * time.Second)
	staleRep := mgr.ReportCapacity()
	if !staleRep.TelemetryStale || staleRep.PressureSignals[0].Kind != PressureKindStaleTelemetry {
		t.Fatalf("expected stale telemetry classification, got %+v", staleRep)
	}
}

func TestCordonSharedGraceDeadlineReplayPreventionUnknownOutcomeAndRetry(t *testing.T) {
	stateDir := t.TempDir()
	exec := newFakeDrainExecutor()
	exec.hookDelay = 45 * time.Millisecond
	exec.failKillOnce["uid-slow"] = true

	mgr, err := NewNodeCapacityDrainManager("node-drain", stateDir, NodeResourceQuantities{}, exec)
	if err != nil {
		t.Fatalf("NewNodeCapacityDrainManager: %v", err)
	}

	pod := DrainablePod{
		Owner:       "owner-a",
		PodUID:      "uid-slow",
		PodName:     "slow-stop",
		GracePeriod: 90 * time.Millisecond,
		Tasks:       []string{"task-slow"},
		Mounts:      []string{"/mnt/uid-slow"},
		NetworkRefs: []string{"netns-uid-slow"},
	}
	if err := mgr.AdmitPod(pod); err != nil {
		t.Fatalf("AdmitPod: %v", err)
	}
	exec.tasksByOwner["owner-a"] = []string{"task-slow"}
	exec.mountsByOwner["owner-a"] = []string{"/mnt/uid-slow"}
	exec.netsByOwner["owner-a"] = []string{"netns-uid-slow"}

	// Cordoning closes new Pod admission while listing exact blocking Pod/resources.
	if err := mgr.CordonOwner("owner-a", "maintenance"); err != nil {
		t.Fatalf("CordonOwner: %v", err)
	}
	if err := mgr.AdmitPod(DrainablePod{Owner: "owner-a", PodUID: "uid-new", PodName: "new"}); !errors.Is(err, ErrNodeCordoned) {
		t.Fatalf("expected ErrNodeCordoned, got %v", err)
	}
	rep := mgr.ReportCapacity()
	if len(rep.BlockingResources) != 1 || rep.BlockingResources[0].PodUID != "uid-slow" {
		t.Fatalf("expected uid-slow reported as drain blocker, got %+v", rep.BlockingResources)
	}

	// First drain attempt hits lost SIGKILL reply -> explicit OutcomeUnknown & Reclaimable=false.
	receipt1, err := mgr.DrainOwner(context.Background(), "owner-a")
	if err != nil {
		t.Fatalf("DrainOwner attempt 1: %v", err)
	}
	if receipt1.Reclaimable || !receipt1.OutcomeUnknown {
		t.Fatalf("expected OutcomeUnknown and Reclaimable=false, got %+v", receipt1)
	}
	// Verify preStop hook and SIGTERM shared ONE exact grace deadline!
	hookDL := exec.hookDeadlines["uid-slow"]
	termDL := exec.termDeadlines["uid-slow"]
	if hookDL.IsZero() || !hookDL.Equal(termDL) {
		t.Fatalf("preStop hook and SIGTERM did not share one grace deadline: hook=%v term=%v", hookDL, termDL)
	}

	// Safe retry completes force kill and cleanup, issuing Reclaimable=true after inventory verification.
	receipt2, err := mgr.DrainOwner(context.Background(), "owner-a")
	if err != nil {
		t.Fatalf("DrainOwner retry: %v", err)
	}
	if !receipt2.Reclaimable || receipt2.OutcomeUnknown || len(receipt2.Blockers) != 0 {
		t.Fatalf("expected clean Reclaimable=true on retry, got %+v", receipt2)
	}

	// Desired-state replay AND engine restart cannot resurrect the drained Pod!
	if err := mgr.AdmitPod(pod); !errors.Is(err, ErrPodDrained) {
		t.Fatalf("expected ErrPodDrained on replay, got %v", err)
	}
	restarted, err := NewNodeCapacityDrainManager("node-drain", stateDir, NodeResourceQuantities{}, exec)
	if err != nil {
		t.Fatalf("restart manager: %v", err)
	}
	if err := restarted.AdmitPod(pod); !errors.Is(err, ErrPodDrained) {
		t.Fatalf("expected ErrPodDrained after engine restart, got %v", err)
	}
	if err := restarted.AdmitPod(DrainablePod{Owner: "owner-a", PodUID: "uid-fresh"}); !errors.Is(err, ErrNodeCordoned) {
		t.Fatalf("expected cordon to persist across engine restart, got %v", err)
	}
}

func TestMultiOwnerPressureDrainPreservesNeighborHTTPAndProtectedStorage(t *testing.T) {
	// Owner B serves live HTTP throughout Owner A's drain under memory and disk pressure.
	ownerBServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("owner-b-healthy"))
	}))
	defer ownerBServer.Close()

	exec := newFakeDrainExecutor()
	exec.termExits["uid-a1"] = true
	exec.tasksByOwner["owner-a"] = []string{"task-a1"}
	exec.mountsByOwner["owner-a"] = []string{"/mnt/a1"}
	exec.netsByOwner["owner-a"] = []string{"net-a1"}
	exec.tasksByOwner["owner-b"] = []string{"task-b1"}
	exec.mountsByOwner["owner-b"] = []string{"/mnt/b1"}
	exec.netsByOwner["owner-b"] = []string{"net-b1"}

	mgr, err := NewNodeCapacityDrainManager("node-multi", t.TempDir(), NodeResourceQuantities{}, exec)
	if err != nil {
		t.Fatalf("NewNodeCapacityDrainManager: %v", err)
	}
	mgr.UpdateTelemetry(capacityTelemetrySnapshot{
		Capacity:          NodeResourceQuantities{CPUMillicores: 4000, MemoryBytes: 4 << 30, EphemeralStorageBytes: 20 << 30, PIDs: 2048},
		MemoryPressure:    true,
		MemoryPressureWhy: "high memory usage",
		DiskPressure:      true,
		DiskPressureWhy:   "ephemeral storage > 85%",
		ObservedAt:        time.Now().UTC(),
	})

	_ = mgr.AdmitPod(DrainablePod{Owner: "owner-a", PodUID: "uid-a1", PodName: "job-a", GracePeriod: time.Second, Tasks: []string{"task-a1"}, Mounts: []string{"/mnt/a1"}, NetworkRefs: []string{"net-a1"}})
	_ = mgr.AdmitPod(DrainablePod{Owner: "owner-b", PodUID: "uid-b1", PodName: "http-b", GracePeriod: time.Second, Tasks: []string{"task-b1"}, Mounts: []string{"/mnt/b1"}, NetworkRefs: []string{"net-b1"}})

	r1, err := mgr.DrainOwner(context.Background(), "owner-a")
	if err != nil {
		t.Fatalf("DrainOwner owner-a: %v", err)
	}
	if !r1.Reclaimable || len(r1.Inventory.RemainingTasks) != 0 || len(r1.Inventory.RemainingMounts) != 0 || len(r1.Inventory.RemainingNetworkRefs) != 0 {
		t.Fatalf("expected verified clean inventory for owner-a, got %+v", r1)
	}
	if len(r1.Inventory.ProtectedImages) != 1 || len(r1.Inventory.ProtectedVolumes) != 1 {
		t.Fatalf("protected images/volumes must remain intact, got %+v", r1.Inventory)
	}

	// Repeated drain is idempotent and yields the same Reclaimable=true result.
	r2, err := mgr.DrainOwner(context.Background(), "owner-a")
	if err != nil || !r2.Reclaimable {
		t.Fatalf("repeated drain must give same Reclaimable=true result, got %+v err=%v", r2, err)
	}

	// Owner B's inventory is untouched and HTTP keeps serving cleanly!
	invB, _ := exec.InspectOwnerInventory(context.Background(), "owner-b")
	if len(invB.RemainingTasks) != 1 || len(invB.RemainingMounts) != 1 || len(invB.RemainingNetworkRefs) != 1 {
		t.Fatalf("owner-b resources were disrupted during owner-a drain: %+v", invB)
	}
	resp, err := http.Get(ownerBServer.URL)
	if err != nil {
		t.Fatalf("owner-b HTTP disrupted: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "owner-b-healthy" {
		t.Fatalf("unexpected owner-b HTTP response: %d %q", resp.StatusCode, string(body))
	}
}
