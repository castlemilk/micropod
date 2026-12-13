package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Allocatable capacity reporting and clean owner Pod drain under pressure (#272).
//
// Separation of responsibilities:
//   - Micropod reports measured capacity, configured reservations, active allocations,
//     pressure signals vs stale telemetry vs enforcement actions, closes local admission
//     when cordoned, runs shared-deadline termination, and issues Reclaimable=true ONLY
//     after verifying zero remaining owned tasks, mounts, and network sandboxes.
//   - Kubernetes scheduling, eviction policy, and provider VM deletion remain with
//     their respective external owners.

var (
	ErrNodeCordoned = errors.New("node cordoned for owner: new pod admission closed")
	ErrPodDrained   = errors.New("pod UID was terminated during drain and cannot be resurrected")
)

type NodeResourceQuantities struct {
	CPUMillicores         int64 `json:"cpuMillicores"`
	MemoryBytes           int64 `json:"memoryBytes"`
	EphemeralStorageBytes int64 `json:"ephemeralStorageBytes"`
	PIDs                  int64 `json:"pids"`
}

type PressureConditionKind string

const (
	PressureKindSignal         PressureConditionKind = "signal"
	PressureKindStaleTelemetry PressureConditionKind = "stale-telemetry"
	PressureKindEnforcement    PressureConditionKind = "enforcement"
)

type NodePressureCondition struct {
	Type       string                `json:"type"` // MemoryPressure, DiskPressure, PIDPressure
	Active     bool                  `json:"active"`
	Kind       PressureConditionKind `json:"kind"`
	Reason     string                `json:"reason,omitempty"`
	ObservedAt time.Time             `json:"observedAt"`
}

type DrainBlocker struct {
	Owner       string   `json:"owner"`
	PodUID      string   `json:"podUID"`
	PodName     string   `json:"podName,omitempty"`
	Tasks       []string `json:"tasks,omitempty"`
	Mounts      []string `json:"mounts,omitempty"`
	NetworkRefs []string `json:"networkRefs,omitempty"`
	Reason      string   `json:"reason"`
}

type NodeCapacityReport struct {
	NodeName           string                  `json:"nodeName"`
	Units              map[string]string       `json:"units"`
	Capacity           NodeResourceQuantities  `json:"capacity"`
	Reserved           NodeResourceQuantities  `json:"reserved"`
	Allocated          NodeResourceQuantities  `json:"allocated"`
	Allocatable        NodeResourceQuantities  `json:"allocatable"`
	Available          NodeResourceQuantities  `json:"available"`
	SourceTime         time.Time               `json:"sourceTime"`
	TelemetryStale     bool                    `json:"telemetryStale"`
	PressureSignals    []NodePressureCondition `json:"pressureSignals"`
	EnforcementActions []string                `json:"enforcementActions,omitempty"`
	OwnershipBoundary  string                  `json:"ownershipBoundary"`
	CordonedOwners     []string                `json:"cordonedOwners,omitempty"`
	BlockingResources  []DrainBlocker          `json:"blockingResources,omitempty"`
}

// DrainablePod describes an owned Pod tracked by the capacity & drain manager.
type DrainablePod struct {
	Owner       string
	PodUID      string
	PodName     string
	GracePeriod time.Duration
	Resources   NodeResourceQuantities
	Tasks       []string
	Mounts      []string
	NetworkRefs []string
}

// OwnerInventorySnapshot is returned by inspecting live runtime resources for an owner.
type OwnerInventorySnapshot struct {
	RemainingTasks       []string
	RemainingMounts      []string
	RemainingNetworkRefs []string
	ProtectedImages      []string
	ProtectedVolumes     []string
}

// PodDrainExecutor performs actual runtime termination and verified inventory checks.
type PodDrainExecutor interface {
	RunPreStopHook(ctx context.Context, pod DrainablePod) error
	SendSIGTERM(ctx context.Context, pod DrainablePod) (exited bool, err error)
	ForceSIGKILL(ctx context.Context, pod DrainablePod) error
	CleanupPodResources(ctx context.Context, pod DrainablePod) error
	InspectOwnerInventory(ctx context.Context, owner string) (OwnerInventorySnapshot, error)
}

type PodDrainOutcome struct {
	PodUID         string `json:"podUID"`
	Terminated     bool   `json:"terminated"`
	ForcedKill     bool   `json:"forcedKill,omitempty"`
	OutcomeUnknown bool   `json:"outcomeUnknown,omitempty"`
	Error          string `json:"error,omitempty"`
}

type OwnerDrainReceipt struct {
	Owner          string                 `json:"owner"`
	Cordoned       bool                   `json:"cordoned"`
	Reclaimable    bool                   `json:"reclaimable"`
	OutcomeUnknown bool                   `json:"outcomeUnknown,omitempty"`
	PodOutcomes    []PodDrainOutcome      `json:"podOutcomes,omitempty"`
	Blockers       []DrainBlocker         `json:"blockers,omitempty"`
	Inventory      OwnerInventorySnapshot `json:"inventory"`
	CompletedAt    time.Time              `json:"completedAt"`
}

type capacityTelemetrySnapshot struct {
	Capacity           NodeResourceQuantities
	MemoryPressure     bool
	MemoryPressureWhy  string
	DiskPressure       bool
	DiskPressureWhy    string
	PIDPressure        bool
	PIDPressureWhy     string
	EnforcementActions []string
	ObservedAt         time.Time
}

type drainDiskState struct {
	Schema         int                 `json:"schema"`
	CordonedOwners map[string]string   `json:"cordonedOwners"`
	TerminatedUIDs map[string][]string `json:"terminatedUIDs"` // owner -> sorted podUIDs
}

// NodeCapacityDrainManager tracks allocatable node capacity, pressure/stale/enforcement
// distinctions, owner-scoped cordon admission gates, and durable Pod drain.
type NodeCapacityDrainManager struct {
	nodeName       string
	statePath      string
	reserved       NodeResourceQuantities
	staleThreshold time.Duration
	executor       PodDrainExecutor
	now            func() time.Time

	mu             sync.Mutex
	telemetry      capacityTelemetrySnapshot
	pods           map[string]DrainablePod // key: podUID
	cordonedOwners map[string]string       // owner -> reason
	terminatedUIDs map[string]map[string]struct{}
	inFlightOps    map[string]int // owner -> active non-admission ops
}

func NewNodeCapacityDrainManager(
	nodeName, stateDir string,
	reserved NodeResourceQuantities,
	executor PodDrainExecutor,
) (*NodeCapacityDrainManager, error) {
	if strings.TrimSpace(nodeName) == "" {
		return nil, errors.New("nodeName is required")
	}
	if executor == nil {
		return nil, errors.New("PodDrainExecutor is required")
	}
	if stateDir != "" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, fmt.Errorf("create drain state dir: %w", err)
		}
	}
	m := &NodeCapacityDrainManager{
		nodeName:       nodeName,
		reserved:       reserved,
		staleThreshold: 30 * time.Second,
		executor:       executor,
		now:            func() time.Time { return time.Now().UTC() },
		pods:           make(map[string]DrainablePod),
		cordonedOwners: make(map[string]string),
		terminatedUIDs: make(map[string]map[string]struct{}),
		inFlightOps:    make(map[string]int),
	}
	if stateDir != "" {
		m.statePath = filepath.Join(stateDir, "pod-drain-state.json")
		if err := m.loadStateLocked(); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *NodeCapacityDrainManager) UpdateTelemetry(snap capacityTelemetrySnapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if snap.ObservedAt.IsZero() {
		snap.ObservedAt = m.now()
	}
	m.telemetry = snap
}

// AdmitPod admits a new Pod if the owner is not cordoned and the Pod UID was not
// previously terminated by a drain (preventing resurrection on desired-state replay or restart).
func (m *NodeCapacityDrainManager) AdmitPod(pod DrainablePod) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if terminated := m.terminatedUIDs[pod.Owner]; terminated != nil {
		if _, dead := terminated[pod.PodUID]; dead {
			return fmt.Errorf("%w: pod %q for owner %q", ErrPodDrained, pod.PodUID, pod.Owner)
		}
	}
	if reason, cordoned := m.cordonedOwners[pod.Owner]; cordoned {
		return fmt.Errorf("%w (%s): owner %q", ErrNodeCordoned, reason, pod.Owner)
	}
	m.pods[pod.PodUID] = pod
	return nil
}

// TrackInFlight allows already-admitted in-flight operations to complete while cordoned.
func (m *NodeCapacityDrainManager) TrackInFlight(owner string, delta int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inFlightOps[owner] += delta
	if m.inFlightOps[owner] < 0 {
		m.inFlightOps[owner] = 0
	}
}

// CordonOwner closes local admission for new Pods belonging to owner while allowing
// observations, retries, and completion of already-running operations.
func (m *NodeCapacityDrainManager) CordonOwner(owner, reason string) error {
	if strings.TrimSpace(owner) == "" {
		return errors.New("owner is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if reason == "" {
		reason = "control-plane cordon"
	}
	m.cordonedOwners[owner] = reason
	return m.persistStateLocked()
}

// ReportCapacity computes measured capacity, reservations, allocations, allocatable/available
// resources, pressure signals vs stale telemetry vs enforcement actions, and drain blockers.
func (m *NodeCapacityDrainManager) ReportCapacity() NodeCapacityReport {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	stale := m.telemetry.ObservedAt.IsZero() || now.Sub(m.telemetry.ObservedAt) > m.staleThreshold

	var allocated NodeResourceQuantities
	var blockers []DrainBlocker
	for _, pod := range m.pods {
		allocated.CPUMillicores += pod.Resources.CPUMillicores
		allocated.MemoryBytes += pod.Resources.MemoryBytes
		allocated.EphemeralStorageBytes += pod.Resources.EphemeralStorageBytes
		allocated.PIDs += pod.Resources.PIDs
		if _, cordoned := m.cordonedOwners[pod.Owner]; cordoned {
			blockers = append(blockers, DrainBlocker{
				Owner:       pod.Owner,
				PodUID:      pod.PodUID,
				PodName:     pod.PodName,
				Tasks:       append([]string(nil), pod.Tasks...),
				Mounts:      append([]string(nil), pod.Mounts...),
				NetworkRefs: append([]string(nil), pod.NetworkRefs...),
				Reason:      "pod still running on cordoned node",
			})
		}
	}
	slices.SortFunc(blockers, func(a, b DrainBlocker) int { return strings.Compare(a.PodUID, b.PodUID) })

	allocatable := subtractQuantities(m.telemetry.Capacity, m.reserved)
	available := subtractQuantities(allocatable, allocated)

	condKind := PressureKindSignal
	if stale {
		condKind = PressureKindStaleTelemetry
	}
	conditions := []NodePressureCondition{
		{
			Type:       "MemoryPressure",
			Active:     m.telemetry.MemoryPressure,
			Kind:       condKind,
			Reason:     m.telemetry.MemoryPressureWhy,
			ObservedAt: m.telemetry.ObservedAt,
		},
		{
			Type:       "DiskPressure",
			Active:     m.telemetry.DiskPressure,
			Kind:       condKind,
			Reason:     m.telemetry.DiskPressureWhy,
			ObservedAt: m.telemetry.ObservedAt,
		},
		{
			Type:       "PIDPressure",
			Active:     m.telemetry.PIDPressure,
			Kind:       condKind,
			Reason:     m.telemetry.PIDPressureWhy,
			ObservedAt: m.telemetry.ObservedAt,
		},
	}

	cordoned := make([]string, 0, len(m.cordonedOwners))
	for owner := range m.cordonedOwners {
		cordoned = append(cordoned, owner)
	}
	slices.Sort(cordoned)

	return NodeCapacityReport{
		NodeName: m.nodeName,
		Units: map[string]string{
			"cpu":              "millicores",
			"memory":           "bytes",
			"ephemeralStorage": "bytes",
			"pids":             "count",
		},
		Capacity:           m.telemetry.Capacity,
		Reserved:           m.reserved,
		Allocated:          allocated,
		Allocatable:        allocatable,
		Available:          available,
		SourceTime:         m.telemetry.ObservedAt,
		TelemetryStale:     stale,
		PressureSignals:    conditions,
		EnforcementActions: append([]string(nil), m.telemetry.EnforcementActions...),
		OwnershipBoundary:  "scheduler-eviction-and-provider-vm-deletion-remain-external",
		CordonedOwners:     cordoned,
		BlockingResources:  blockers,
	}
}

// DrainOwner cordons owner, terminates all owned Pods using one shared grace deadline
// across preStop hook + SIGTERM before ForceSIGKILL, cleans owned tasks/mounts/network
// resources, persists drain tombstones so terminated Pods cannot resurrect, and sets
// Reclaimable=true ONLY after verifying inventory is clean.
func (m *NodeCapacityDrainManager) DrainOwner(ctx context.Context, owner string) (OwnerDrainReceipt, error) {
	if err := m.CordonOwner(owner, "drain requested"); err != nil {
		return OwnerDrainReceipt{}, err
	}

	m.mu.Lock()
	var ownedPods []DrainablePod
	for _, pod := range m.pods {
		if pod.Owner == owner {
			ownedPods = append(ownedPods, pod)
		}
	}
	slices.SortFunc(ownedPods, func(a, b DrainablePod) int { return strings.Compare(a.PodUID, b.PodUID) })
	m.mu.Unlock()

	outcomes := make([]PodDrainOutcome, 0, len(ownedPods))
	anyUnknown := false

	for _, pod := range ownedPods {
		grace := pod.GracePeriod
		if grace <= 0 {
			grace = 30 * time.Second
		}
		// One shared grace deadline covers BOTH preStop hook and SIGTERM handling.
		graceCtx, cancelGrace := context.WithTimeout(ctx, grace)
		hookErr := m.executor.RunPreStopHook(graceCtx, pod)
		exited, termErr := m.executor.SendSIGTERM(graceCtx, pod)
		cancelGrace()

		forcedKill := false
		if !exited {
			if err := m.executor.ForceSIGKILL(ctx, pod); err != nil {
				anyUnknown = true
				outcomes = append(outcomes, PodDrainOutcome{
					PodUID:         pod.PodUID,
					Terminated:     false,
					OutcomeUnknown: true,
					Error:          fmt.Sprintf("force stop uncertain (hook=%v, term=%v, kill=%v)", hookErr, termErr, err),
				})
				continue
			}
			forcedKill = true
		}

		if err := m.executor.CleanupPodResources(ctx, pod); err != nil {
			anyUnknown = true
			outcomes = append(outcomes, PodDrainOutcome{
				PodUID:         pod.PodUID,
				Terminated:     true,
				ForcedKill:     forcedKill,
				OutcomeUnknown: true,
				Error:          "cleanup uncertain: " + err.Error(),
			})
			continue
		}

		// Record durable tombstone BEFORE removing from active map so replay or restart cannot resurrect.
		m.mu.Lock()
		if m.terminatedUIDs[owner] == nil {
			m.terminatedUIDs[owner] = make(map[string]struct{})
		}
		m.terminatedUIDs[owner][pod.PodUID] = struct{}{}
		delete(m.pods, pod.PodUID)
		_ = m.persistStateLocked()
		m.mu.Unlock()

		outcomes = append(outcomes, PodDrainOutcome{
			PodUID:     pod.PodUID,
			Terminated: true,
			ForcedKill: forcedKill,
		})
	}

	inv, invErr := m.executor.InspectOwnerInventory(ctx, owner)
	var blockers []DrainBlocker
	if invErr != nil {
		anyUnknown = true
		blockers = append(blockers, DrainBlocker{
			Owner:  owner,
			Reason: "inventory verification failed: " + invErr.Error(),
		})
	} else if len(inv.RemainingTasks) > 0 || len(inv.RemainingMounts) > 0 || len(inv.RemainingNetworkRefs) > 0 {
		blockers = append(blockers, DrainBlocker{
			Owner:       owner,
			Tasks:       inv.RemainingTasks,
			Mounts:      inv.RemainingMounts,
			NetworkRefs: inv.RemainingNetworkRefs,
			Reason:      "owned resources still present in runtime inventory",
		})
	}

	m.mu.Lock()
	inFlight := m.inFlightOps[owner]
	for _, pod := range m.pods {
		if pod.Owner == owner {
			blockers = append(blockers, DrainBlocker{
				Owner:   owner,
				PodUID:  pod.PodUID,
				PodName: pod.PodName,
				Reason:  "pod termination did not confirm cleanup",
			})
		}
	}
	m.mu.Unlock()
	if inFlight > 0 {
		blockers = append(blockers, DrainBlocker{
			Owner:  owner,
			Reason: fmt.Sprintf("%d in-flight operations still completing", inFlight),
		})
	}

	// Reclaimable is true ONLY when no unknown outcomes and verified inventory has zero blockers.
	reclaimable := !anyUnknown && len(blockers) == 0 && invErr == nil
	return OwnerDrainReceipt{
		Owner:          owner,
		Cordoned:       true,
		Reclaimable:    reclaimable,
		OutcomeUnknown: anyUnknown,
		PodOutcomes:    outcomes,
		Blockers:       blockers,
		Inventory:      inv,
		CompletedAt:    m.now(),
	}, nil
}

func subtractQuantities(a, b NodeResourceQuantities) NodeResourceQuantities {
	clamp := func(v int64) int64 {
		if v < 0 {
			return 0
		}
		return v
	}
	return NodeResourceQuantities{
		CPUMillicores:         clamp(a.CPUMillicores - b.CPUMillicores),
		MemoryBytes:           clamp(a.MemoryBytes - b.MemoryBytes),
		EphemeralStorageBytes: clamp(a.EphemeralStorageBytes - b.EphemeralStorageBytes),
		PIDs:                  clamp(a.PIDs - b.PIDs),
	}
}

func (m *NodeCapacityDrainManager) loadStateLocked() error {
	raw, err := os.ReadFile(m.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var disk drainDiskState
	if err := json.Unmarshal(raw, &disk); err != nil {
		return err
	}
	if disk.CordonedOwners != nil {
		m.cordonedOwners = disk.CordonedOwners
	}
	for owner, uids := range disk.TerminatedUIDs {
		set := make(map[string]struct{}, len(uids))
		for _, uid := range uids {
			set[uid] = struct{}{}
		}
		m.terminatedUIDs[owner] = set
	}
	return nil
}

func (m *NodeCapacityDrainManager) persistStateLocked() error {
	if m.statePath == "" {
		return nil
	}
	disk := drainDiskState{
		Schema:         1,
		CordonedOwners: m.cordonedOwners,
		TerminatedUIDs: make(map[string][]string, len(m.terminatedUIDs)),
	}
	for owner, set := range m.terminatedUIDs {
		list := make([]string, 0, len(set))
		for uid := range set {
			list = append(list, uid)
		}
		slices.Sort(list)
		disk.TerminatedUIDs[owner] = list
	}
	data, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath)
}
