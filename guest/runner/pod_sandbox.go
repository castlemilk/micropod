package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Durable multi-container CRI Pod sandbox reconciliation (#269).
//
// Evaluates CRI v1 PodSandbox/Container contracts and adds Micropod's explicit
// ownership, desired-generation replay fencing, boot-ID recovery, and
// external-restart-owner markers (docs/external-k8s-node.md).

var (
	ErrStaleDesiredState = errors.New("stale desired state generation")
	ErrConflictingSpec   = errors.New("conflicting pod spec for existing desired generation")
	ErrUnauthorizedOwner = errors.New("unauthorized pod owner")
	ErrPodNotFound       = errors.New("pod not found")
	ErrContainerNotFound = errors.New("container not found")
)

type PodPhase string

const (
	PodPhasePending   PodPhase = "Pending"
	PodPhaseRunning   PodPhase = "Running"
	PodPhaseSucceeded PodPhase = "Succeeded"
	PodPhaseFailed    PodPhase = "Failed"
	PodPhaseUnknown   PodPhase = "Unknown"
)

type ContainerPhase string

const (
	ContainerPhasePending ContainerPhase = "Pending"
	ContainerPhaseRunning ContainerPhase = "Running"
	ContainerPhaseExited  ContainerPhase = "Exited"
	ContainerPhaseUnknown ContainerPhase = "Unknown"
)

// PodContainerSpec describes one init or application container in a Pod.
type PodContainerSpec struct {
	Name    string            `json:"name"`
	Image   string            `json:"image"`
	Command []string          `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// PodSpec is the desired state assigned to this node by an external control plane.
type PodSpec struct {
	Owner             string             `json:"owner"`
	Namespace         string             `json:"namespace"`
	Name              string             `json:"name"`
	UID               string             `json:"uid"`
	DesiredGeneration uint64             `json:"desiredGeneration"`
	InitContainers    []PodContainerSpec `json:"initContainers,omitempty"`
	Containers        []PodContainerSpec `json:"containers"`
	Labels            map[string]string  `json:"labels,omitempty"`
}

// PodContainerAttemptID uniquely identifies a single execution attempt of a container.
type PodContainerAttemptID struct {
	Owner         string `json:"owner"`
	PodUID        string `json:"podUID"`
	ContainerName string `json:"containerName"`
	Attempt       uint32 `json:"attempt"`
}

type ContainerExitEvidence struct {
	ExitCode   int32     `json:"exitCode"`
	Reason     string    `json:"reason,omitempty"`
	FinishedAt time.Time `json:"finishedAt"`
}

type PodContainerStatus struct {
	Name           string                 `json:"name"`
	Init           bool                   `json:"init,omitempty"`
	Attempt        uint32                 `json:"attempt"`
	ContainerID    string                 `json:"containerID,omitempty"`
	PID            int                    `json:"pid,omitempty"`
	Phase          ContainerPhase         `json:"phase"`
	StartedAt      *time.Time             `json:"startedAt,omitempty"`
	LastExit       *ContainerExitEvidence `json:"lastExit,omitempty"`
	Recovered      bool                   `json:"recovered,omitempty"`
	OutcomeUnknown bool                   `json:"outcomeUnknown,omitempty"`
	UnknownReason  string                 `json:"unknownReason,omitempty"`
}

type PodStatus struct {
	Owner             string                        `json:"owner"`
	Namespace         string                        `json:"namespace"`
	Name              string                        `json:"name"`
	UID               string                        `json:"uid"`
	DesiredGeneration uint64                        `json:"desiredGeneration"`
	SpecDigest        string                        `json:"specDigest"`
	BootID            string                        `json:"bootID"`
	RestartOwner      string                        `json:"restartOwner"`
	SandboxID         string                        `json:"sandboxID,omitempty"`
	PodIP             string                        `json:"podIP,omitempty"`
	NetNSPath         string                        `json:"netNSPath,omitempty"`
	LoopbackAddr      string                        `json:"loopbackAddr,omitempty"`
	Phase             PodPhase                      `json:"phase"`
	InitStatuses      map[string]PodContainerStatus `json:"initStatuses,omitempty"`
	ContainerStatuses map[string]PodContainerStatus `json:"containerStatuses,omitempty"`
	UpdatedAt         time.Time                     `json:"updatedAt"`
}

// SandboxHandle is returned by the CRI backend when creating a Pod network/IPC sandbox.
type SandboxHandle struct {
	SandboxID    string
	PodIP        string
	NetNSPath    string
	LoopbackAddr string
}

// RunningContainerHandle is returned when an application container task starts.
type RunningContainerHandle struct {
	ContainerID string
	PID         int
	StartedAt   time.Time
}

// TaskInspection reports the actual runtime state observed on containerd/CRI.
type TaskInspection struct {
	Exists   bool
	Running  bool
	PID      int
	Exit     *ContainerExitEvidence
	BootID   string
	NotFound bool
}

// PodSandboxBackend abstracts containerd/CRI v1 operations for Pod sandboxes and tasks.
type PodSandboxBackend interface {
	CreateSandbox(ctx context.Context, owner, podUID, namespace, name string) (SandboxHandle, error)
	FindSandbox(ctx context.Context, owner, podUID string) (SandboxHandle, bool, error)
	RunInitContainer(ctx context.Context, sb SandboxHandle, owner, podUID string, spec PodContainerSpec, attempt uint32) (string, ContainerExitEvidence, error)
	StartAppContainer(ctx context.Context, sb SandboxHandle, owner, podUID string, spec PodContainerSpec, attempt uint32) (RunningContainerHandle, error)
	FindExistingContainer(ctx context.Context, owner, podUID, name string, attempt uint32) (RunningContainerHandle, bool, error)
	InspectTask(ctx context.Context, containerID string) (TaskInspection, error)
	StopContainer(ctx context.Context, containerID string, grace time.Duration) error
	RemoveContainer(ctx context.Context, containerID string) error
	StopSandbox(ctx context.Context, sandboxID string) error
	RemoveSandbox(ctx context.Context, sandboxID string) error
}

type podReconcilerDiskState struct {
	Schema int                   `json:"schema"`
	BootID string                `json:"bootID"`
	Pods   map[string]*PodStatus `json:"pods"`
}

type podEntry struct {
	spec   PodSpec
	status PodStatus
}

// PodReconciler reconciles externally assigned Pod UIDs into durable multi-container
// CRI sandboxes with per-owner isolation, ordered init execution, and reboot recovery.
type PodReconciler struct {
	statePath string
	bootID    string
	backend   PodSandboxBackend
	now       func() time.Time

	mu       sync.Mutex
	pods     map[string]*podEntry // key: podUID
	podLocks map[string]*sync.Mutex
}

// NewPodReconciler loads any durable state under stateDir and prepares reconciliation.
func NewPodReconciler(stateDir, bootID string, backend PodSandboxBackend) (*PodReconciler, error) {
	if strings.TrimSpace(bootID) == "" {
		return nil, errors.New("bootID is required")
	}
	if backend == nil {
		return nil, errors.New("PodSandboxBackend is required")
	}
	if stateDir != "" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, fmt.Errorf("create pod state dir: %w", err)
		}
	}
	r := &PodReconciler{
		bootID:   bootID,
		backend:  backend,
		now:      func() time.Time { return time.Now().UTC() },
		pods:     make(map[string]*podEntry),
		podLocks: make(map[string]*sync.Mutex),
	}
	if stateDir != "" {
		r.statePath = filepath.Join(stateDir, "pod-sandboxes.json")
		if err := r.loadStateLocked(); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *PodReconciler) podMutex(podUID string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.podLocks[podUID]
	if !ok {
		m = &sync.Mutex{}
		r.podLocks[podUID] = m
	}
	return m
}

func (spec PodSpec) validate() error {
	if strings.TrimSpace(spec.Owner) == "" {
		return errors.New("pod owner is required")
	}
	if strings.TrimSpace(spec.UID) == "" {
		return errors.New("pod UID is required")
	}
	if strings.TrimSpace(spec.Name) == "" {
		return errors.New("pod name is required")
	}
	if spec.DesiredGeneration == 0 {
		return errors.New("desiredGeneration must be >= 1")
	}
	if len(spec.Containers) == 0 {
		return errors.New("at least one application container is required")
	}
	seen := make(map[string]struct{}, len(spec.InitContainers)+len(spec.Containers))
	for _, c := range spec.InitContainers {
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Image) == "" {
			return errors.New("init container name and image are required")
		}
		if _, dup := seen[c.Name]; dup {
			return fmt.Errorf("duplicate container name %q", c.Name)
		}
		seen[c.Name] = struct{}{}
	}
	for _, c := range spec.Containers {
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Image) == "" {
			return errors.New("container name and image are required")
		}
		if _, dup := seen[c.Name]; dup {
			return fmt.Errorf("duplicate container name %q", c.Name)
		}
		seen[c.Name] = struct{}{}
	}
	return nil
}

func (spec PodSpec) digest() string {
	norm := spec
	norm.DesiredGeneration = 0
	raw, _ := json.Marshal(norm)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ReconcilePod converges the local CRI runtime to the desired PodSpec.
// Concurrent replays and retries after lost replies converge on one sandbox.
func (r *PodReconciler) ReconcilePod(ctx context.Context, spec PodSpec) (PodStatus, error) {
	if err := spec.validate(); err != nil {
		return PodStatus{}, err
	}
	digest := spec.digest()

	pm := r.podMutex(spec.UID)
	pm.Lock()
	defer pm.Unlock()

	r.mu.Lock()
	entry, exists := r.pods[spec.UID]
	if exists {
		if entry.status.Owner != spec.Owner {
			r.mu.Unlock()
			return PodStatus{}, fmt.Errorf("%w: pod %q is owned by %q", ErrUnauthorizedOwner, spec.UID, entry.status.Owner)
		}
		if spec.DesiredGeneration < entry.status.DesiredGeneration {
			r.mu.Unlock()
			return PodStatus{}, fmt.Errorf("%w: got %d < current %d", ErrStaleDesiredState, spec.DesiredGeneration, entry.status.DesiredGeneration)
		}
		if spec.DesiredGeneration == entry.status.DesiredGeneration && entry.status.SpecDigest != "" && entry.status.SpecDigest != digest {
			r.mu.Unlock()
			return PodStatus{}, fmt.Errorf("%w: generation %d already bound to digest %s", ErrConflictingSpec, spec.DesiredGeneration, entry.status.SpecDigest)
		}
		// Copy status for manipulation under per-pod lock.
		status := clonePodStatus(entry.status)
		status.DesiredGeneration = spec.DesiredGeneration
		status.SpecDigest = digest
		status.BootID = r.bootID
		r.mu.Unlock()
		return r.convergePodLocked(ctx, spec, status)
	}
	status := PodStatus{
		Owner:             spec.Owner,
		Namespace:         spec.Namespace,
		Name:              spec.Name,
		UID:               spec.UID,
		DesiredGeneration: spec.DesiredGeneration,
		SpecDigest:        digest,
		BootID:            r.bootID,
		RestartOwner:      "external", // Guest Docker restart manager must never race external control plane.
		Phase:             PodPhasePending,
		InitStatuses:      make(map[string]PodContainerStatus),
		ContainerStatuses: make(map[string]PodContainerStatus),
		UpdatedAt:         r.now(),
	}
	r.mu.Unlock()
	return r.convergePodLocked(ctx, spec, status)
}

func (r *PodReconciler) convergePodLocked(ctx context.Context, spec PodSpec, status PodStatus) (PodStatus, error) {
	// 1. Converge Pod sandbox (check backend first to survive timeout-after-create replay).
	var sb SandboxHandle
	if status.SandboxID != "" {
		sb = SandboxHandle{
			SandboxID:    status.SandboxID,
			PodIP:        status.PodIP,
			NetNSPath:    status.NetNSPath,
			LoopbackAddr: status.LoopbackAddr,
		}
	} else {
		existing, found, err := r.backend.FindSandbox(ctx, spec.Owner, spec.UID)
		if err != nil {
			return status, fmt.Errorf("find sandbox: %w", err)
		}
		if found {
			sb = existing
		} else {
			created, err := r.backend.CreateSandbox(ctx, spec.Owner, spec.UID, spec.Namespace, spec.Name)
			if err != nil {
				return status, fmt.Errorf("create sandbox: %w", err)
			}
			sb = created
		}
		status.SandboxID = sb.SandboxID
		status.PodIP = sb.PodIP
		status.NetNSPath = sb.NetNSPath
		status.LoopbackAddr = sb.LoopbackAddr
		status.UpdatedAt = r.now()
		if err := r.savePod(spec, status); err != nil {
			return status, err
		}
	}

	// 2. Run ordered init containers strictly sequentially before any app container starts.
	for _, initSpec := range spec.InitContainers {
		cur, ok := status.InitStatuses[initSpec.Name]
		if ok && cur.Phase == ContainerPhaseExited && cur.LastExit != nil && cur.LastExit.ExitCode == 0 {
			continue
		}
		attempt := cur.Attempt + 1
		cid, exitEv, err := r.backend.RunInitContainer(ctx, sb, spec.Owner, spec.UID, initSpec, attempt)
		now := r.now()
		if err != nil {
			status.InitStatuses[initSpec.Name] = PodContainerStatus{
				Name:           initSpec.Name,
				Init:           true,
				Attempt:        attempt,
				ContainerID:    cid,
				Phase:          ContainerPhaseUnknown,
				OutcomeUnknown: true,
				UnknownReason:  err.Error(),
			}
			status.Phase = PodPhaseFailed
			status.UpdatedAt = now
			_ = r.savePod(spec, status)
			return status, fmt.Errorf("init container %q failed: %w", initSpec.Name, err)
		}
		evCopy := exitEv
		status.InitStatuses[initSpec.Name] = PodContainerStatus{
			Name:        initSpec.Name,
			Init:        true,
			Attempt:     attempt,
			ContainerID: cid,
			Phase:       ContainerPhaseExited,
			LastExit:    &evCopy,
		}
		if exitEv.ExitCode != 0 {
			// Failed init prevents application container startup.
			status.Phase = PodPhaseFailed
			status.UpdatedAt = now
			if saveErr := r.savePod(spec, status); saveErr != nil {
				return status, saveErr
			}
			return status, nil
		}
		status.UpdatedAt = now
		if err := r.savePod(spec, status); err != nil {
			return status, err
		}
	}

	// 3. Converge application containers inside the shared Pod network namespace.
	allRunning := true
	anyFailed := false
	for _, cSpec := range spec.Containers {
		cur, ok := status.ContainerStatuses[cSpec.Name]
		if ok && cur.Phase == ContainerPhaseRunning && cur.ContainerID != "" {
			insp, err := r.backend.InspectTask(ctx, cur.ContainerID)
			if err == nil && insp.Exists && insp.Running {
				// Healthy sibling stays untouched!
				continue
			}
			if err == nil && insp.Exists && !insp.Running && insp.Exit != nil {
				evCopy := *insp.Exit
				cur.Phase = ContainerPhaseExited
				cur.LastExit = &evCopy
				status.ContainerStatuses[cSpec.Name] = cur
			}
		}

		// Check if a lost start reply already created the container for this attempt.
		nextAttempt := cur.Attempt + 1
		if cur.ContainerID == "" && (cur.Phase == ContainerPhasePending || cur.Phase == ContainerPhaseUnknown) && cur.Attempt > 0 {
			nextAttempt = cur.Attempt
		}
		if existing, found, err := r.backend.FindExistingContainer(ctx, spec.Owner, spec.UID, cSpec.Name, nextAttempt); err == nil && found {
			started := existing.StartedAt
			status.ContainerStatuses[cSpec.Name] = PodContainerStatus{
				Name:        cSpec.Name,
				Attempt:     nextAttempt,
				ContainerID: existing.ContainerID,
				PID:         existing.PID,
				Phase:       ContainerPhaseRunning,
				StartedAt:   &started,
				LastExit:    cur.LastExit,
				Recovered:   true,
			}
			status.UpdatedAt = r.now()
			if err := r.savePod(spec, status); err != nil {
				return status, err
			}
			continue
		}

		// Record pending attempt before start so an abrupt crash/lost reply can be reconciled.
		status.ContainerStatuses[cSpec.Name] = PodContainerStatus{
			Name:     cSpec.Name,
			Attempt:  nextAttempt,
			Phase:    ContainerPhasePending,
			LastExit: cur.LastExit,
		}
		if err := r.savePod(spec, status); err != nil {
			return status, err
		}

		handle, err := r.backend.StartAppContainer(ctx, sb, spec.Owner, spec.UID, cSpec, nextAttempt)
		if err != nil {
			allRunning = false
			anyFailed = true
			status.ContainerStatuses[cSpec.Name] = PodContainerStatus{
				Name:           cSpec.Name,
				Attempt:        nextAttempt,
				Phase:          ContainerPhaseUnknown,
				LastExit:       cur.LastExit,
				OutcomeUnknown: true,
				UnknownReason:  err.Error(),
			}
			status.UpdatedAt = r.now()
			_ = r.savePod(spec, status)
			continue
		}
		started := handle.StartedAt
		status.ContainerStatuses[cSpec.Name] = PodContainerStatus{
			Name:        cSpec.Name,
			Attempt:     nextAttempt,
			ContainerID: handle.ContainerID,
			PID:         handle.PID,
			Phase:       ContainerPhaseRunning,
			StartedAt:   &started,
			LastExit:    cur.LastExit,
			Recovered:   false,
		}
		status.UpdatedAt = r.now()
		if err := r.savePod(spec, status); err != nil {
			return status, err
		}
	}

	switch {
	case allRunning:
		status.Phase = PodPhaseRunning
	case anyFailed:
		status.Phase = PodPhaseUnknown
	default:
		status.Phase = PodPhasePending
	}
	status.UpdatedAt = r.now()
	if err := r.savePod(spec, status); err != nil {
		return status, err
	}
	return status, nil
}

// RestartContainer restarts a single application container inside an existing Pod
// without replacing or disrupting its healthy siblings or Pod sandbox.
func (r *PodReconciler) RestartContainer(ctx context.Context, owner, podUID, containerName string, grace time.Duration) (PodStatus, error) {
	pm := r.podMutex(podUID)
	pm.Lock()
	defer pm.Unlock()

	r.mu.Lock()
	entry, ok := r.pods[podUID]
	if !ok {
		r.mu.Unlock()
		return PodStatus{}, ErrPodNotFound
	}
	if entry.status.Owner != owner {
		r.mu.Unlock()
		return PodStatus{}, ErrUnauthorizedOwner
	}
	spec := entry.spec
	status := clonePodStatus(entry.status)
	r.mu.Unlock()

	idx := slices.IndexFunc(spec.Containers, func(c PodContainerSpec) bool { return c.Name == containerName })
	if idx < 0 {
		return PodStatus{}, fmt.Errorf("%w: %q in pod %q", ErrContainerNotFound, containerName, podUID)
	}
	cSpec := spec.Containers[idx]
	cur := status.ContainerStatuses[containerName]

	if cur.ContainerID != "" {
		if insp, err := r.backend.InspectTask(ctx, cur.ContainerID); err == nil && insp.Exit != nil {
			evCopy := *insp.Exit
			cur.LastExit = &evCopy
		}
		_ = r.backend.StopContainer(ctx, cur.ContainerID, grace)
		_ = r.backend.RemoveContainer(ctx, cur.ContainerID)
	}

	sb := SandboxHandle{
		SandboxID:    status.SandboxID,
		PodIP:        status.PodIP,
		NetNSPath:    status.NetNSPath,
		LoopbackAddr: status.LoopbackAddr,
	}
	nextAttempt := cur.Attempt + 1
	handle, err := r.backend.StartAppContainer(ctx, sb, owner, podUID, cSpec, nextAttempt)
	if err != nil {
		cur.Attempt = nextAttempt
		cur.Phase = ContainerPhaseUnknown
		cur.OutcomeUnknown = true
		cur.UnknownReason = err.Error()
		status.ContainerStatuses[containerName] = cur
		status.UpdatedAt = r.now()
		_ = r.savePod(spec, status)
		return status, err
	}
	started := handle.StartedAt
	status.ContainerStatuses[containerName] = PodContainerStatus{
		Name:        containerName,
		Attempt:     nextAttempt,
		ContainerID: handle.ContainerID,
		PID:         handle.PID,
		Phase:       ContainerPhaseRunning,
		StartedAt:   &started,
		LastExit:    cur.LastExit,
		Recovered:   false,
	}
	status.Phase = PodPhaseRunning
	status.UpdatedAt = r.now()
	if err := r.savePod(spec, status); err != nil {
		return status, err
	}
	return status, nil
}

// Recover reconciles persisted Pods against live backend tasks after worker restart
// or lost replies, preserving last known exits and recording explicit unknown outcomes
// wherever exit evidence is missing.
func (r *PodReconciler) Recover(ctx context.Context) ([]PodStatus, error) {
	r.mu.Lock()
	uids := make([]string, 0, len(r.pods))
	for uid := range r.pods {
		uids = append(uids, uid)
	}
	slices.Sort(uids)
	r.mu.Unlock()

	out := make([]PodStatus, 0, len(uids))
	for _, uid := range uids {
		pm := r.podMutex(uid)
		pm.Lock()
		r.mu.Lock()
		entry, ok := r.pods[uid]
		if !ok {
			r.mu.Unlock()
			pm.Unlock()
			continue
		}
		spec := entry.spec
		status := clonePodStatus(entry.status)
		r.mu.Unlock()

		anyUnknown := false
		allRunning := len(status.ContainerStatuses) > 0
		for name, cs := range status.ContainerStatuses {
			// Handle lost start reply where containerID was never recorded before crash.
			if cs.ContainerID == "" && (cs.Phase == ContainerPhasePending || cs.Phase == ContainerPhaseUnknown) && cs.Attempt > 0 {
				if existing, found, err := r.backend.FindExistingContainer(ctx, status.Owner, status.UID, name, cs.Attempt); err == nil && found {
					started := existing.StartedAt
					cs.ContainerID = existing.ContainerID
					cs.PID = existing.PID
					cs.Phase = ContainerPhaseRunning
					cs.StartedAt = &started
					cs.Recovered = true
					cs.OutcomeUnknown = false
					status.ContainerStatuses[name] = cs
					continue
				}
				cs.Phase = ContainerPhaseUnknown
				cs.OutcomeUnknown = true
				cs.UnknownReason = "lost start reply with no surviving task in runtime"
				status.ContainerStatuses[name] = cs
				anyUnknown = true
				allRunning = false
				continue
			}

			insp, err := r.backend.InspectTask(ctx, cs.ContainerID)
			if err != nil {
				cs.Phase = ContainerPhaseUnknown
				cs.OutcomeUnknown = true
				cs.UnknownReason = err.Error()
				status.ContainerStatuses[name] = cs
				anyUnknown = true
				allRunning = false
				continue
			}
			switch {
			case insp.Exists && insp.Running:
				cs.PID = insp.PID
				cs.Phase = ContainerPhaseRunning
				cs.Recovered = true
				cs.OutcomeUnknown = false
			case insp.Exists && !insp.Running && insp.Exit != nil:
				evCopy := *insp.Exit
				cs.Phase = ContainerPhaseExited
				cs.LastExit = &evCopy
				cs.OutcomeUnknown = false
				allRunning = false
			default:
				// Task disappeared across worker reboot without exit evidence: never fake exit 0.
				cs.Phase = ContainerPhaseUnknown
				cs.OutcomeUnknown = true
				if insp.Exit != nil {
					evCopy := *insp.Exit
					cs.LastExit = &evCopy
				}
				cs.UnknownReason = "task absent after worker restart; exit status unavailable"
				anyUnknown = true
				allRunning = false
			}
			status.ContainerStatuses[name] = cs
		}

		status.BootID = r.bootID
		switch {
		case anyUnknown:
			status.Phase = PodPhaseUnknown
		case allRunning:
			status.Phase = PodPhaseRunning
		default:
			if status.Phase == PodPhaseRunning {
				status.Phase = PodPhaseFailed
			}
		}
		status.UpdatedAt = r.now()
		if err := r.savePod(spec, status); err != nil {
			pm.Unlock()
			return nil, err
		}
		out = append(out, status)
		pm.Unlock()
	}
	return out, nil
}

// InspectPod returns the current status for (owner, podUID), refusing cross-owner inspection.
func (r *PodReconciler) InspectPod(owner, podUID string) (PodStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.pods[podUID]
	if !ok {
		return PodStatus{}, ErrPodNotFound
	}
	if entry.status.Owner != owner {
		return PodStatus{}, ErrUnauthorizedOwner
	}
	return clonePodStatus(entry.status), nil
}

// ListPods returns all Pods belonging to owner, sorted by UID.
func (r *PodReconciler) ListPods(owner string) []PodStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	var list []PodStatus
	for _, entry := range r.pods {
		if entry.status.Owner == owner {
			list = append(list, clonePodStatus(entry.status))
		}
	}
	slices.SortFunc(list, func(a, b PodStatus) int { return strings.Compare(a.UID, b.UID) })
	return list
}

// DeletePod stops and removes all containers and the sandbox owned by (owner, podUID).
// Safe to call repeatedly and after partial setup; delete by UID never removes a new Pod
// created under the same name with a different UID, and never affects another owner.
func (r *PodReconciler) DeletePod(ctx context.Context, owner, podUID string, grace time.Duration) error {
	pm := r.podMutex(podUID)
	pm.Lock()
	defer pm.Unlock()

	r.mu.Lock()
	entry, ok := r.pods[podUID]
	if !ok {
		r.mu.Unlock()
		// Even if not in memory, check backend for partial-setup orphan scoped strictly to (owner, podUID).
		if sb, found, err := r.backend.FindSandbox(ctx, owner, podUID); err == nil && found {
			_ = r.backend.StopSandbox(ctx, sb.SandboxID)
			_ = r.backend.RemoveSandbox(ctx, sb.SandboxID)
		}
		return nil
	}
	if entry.status.Owner != owner {
		r.mu.Unlock()
		return ErrUnauthorizedOwner
	}
	status := clonePodStatus(entry.status)
	r.mu.Unlock()

	var firstErr error
	for _, cs := range status.ContainerStatuses {
		if cs.ContainerID == "" {
			continue
		}
		if err := r.backend.StopContainer(ctx, cs.ContainerID, grace); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := r.backend.RemoveContainer(ctx, cs.ContainerID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, cs := range status.InitStatuses {
		if cs.ContainerID == "" {
			continue
		}
		if err := r.backend.RemoveContainer(ctx, cs.ContainerID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if status.SandboxID != "" {
		if err := r.backend.StopSandbox(ctx, status.SandboxID); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := r.backend.RemoveSandbox(ctx, status.SandboxID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return firstErr
	}

	r.mu.Lock()
	delete(r.pods, podUID)
	err := r.persistStateLocked()
	r.mu.Unlock()
	return err
}

func (r *PodReconciler) savePod(spec PodSpec, status PodStatus) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pods[spec.UID] = &podEntry{
		spec:   spec,
		status: clonePodStatus(status),
	}
	return r.persistStateLocked()
}

func (r *PodReconciler) loadStateLocked() error {
	raw, err := os.ReadFile(r.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read pod state: %w", err)
	}
	var disk podReconcilerDiskState
	if err := json.Unmarshal(raw, &disk); err != nil {
		return fmt.Errorf("decode pod state: %w", err)
	}
	for uid, st := range disk.Pods {
		if st == nil {
			continue
		}
		if st.InitStatuses == nil {
			st.InitStatuses = make(map[string]PodContainerStatus)
		}
		if st.ContainerStatuses == nil {
			st.ContainerStatuses = make(map[string]PodContainerStatus)
		}
		r.pods[uid] = &podEntry{
			spec: PodSpec{
				Owner:             st.Owner,
				Namespace:         st.Namespace,
				Name:              st.Name,
				UID:               st.UID,
				DesiredGeneration: st.DesiredGeneration,
			},
			status: clonePodStatus(*st),
		}
	}
	return nil
}

func (r *PodReconciler) persistStateLocked() error {
	if r.statePath == "" {
		return nil
	}
	disk := podReconcilerDiskState{
		Schema: 1,
		BootID: r.bootID,
		Pods:   make(map[string]*PodStatus, len(r.pods)),
	}
	for uid, entry := range r.pods {
		cp := clonePodStatus(entry.status)
		disk.Pods[uid] = &cp
	}
	data, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.statePath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, r.statePath)
}

func clonePodStatus(in PodStatus) PodStatus {
	out := in
	out.InitStatuses = make(map[string]PodContainerStatus, len(in.InitStatuses))
	for k, v := range in.InitStatuses {
		out.InitStatuses[k] = v
	}
	out.ContainerStatuses = make(map[string]PodContainerStatus, len(in.ContainerStatuses))
	for k, v := range in.ContainerStatuses {
		out.ContainerStatuses[k] = v
	}
	return out
}

// newPodReconcilerHTTPHandler exposes Pod reconcile, inspect, restart, and delete over HTTP.
func newPodReconcilerHTTPHandler(r *PodReconciler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/micropod/pods/reconcile", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var spec PodSpec
		if err := json.NewDecoder(req.Body).Decode(&spec); err != nil {
			http.Error(w, "invalid pod spec: "+err.Error(), http.StatusBadRequest)
			return
		}
		if hdr := strings.TrimSpace(req.Header.Get("X-Micropod-Owner")); hdr != "" && spec.Owner != hdr {
			http.Error(w, ErrUnauthorizedOwner.Error(), http.StatusForbidden)
			return
		}
		st, err := r.ReconcilePod(req.Context(), spec)
		if err != nil {
			writePodHTTPError(w, err)
			return
		}
		writePodJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("/micropod/pods", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		owner := strings.TrimSpace(req.Header.Get("X-Micropod-Owner"))
		if owner == "" {
			http.Error(w, "missing X-Micropod-Owner header", http.StatusBadRequest)
			return
		}
		writePodJSON(w, http.StatusOK, r.ListPods(owner))
	})
	mux.HandleFunc("/micropod/pods/", func(w http.ResponseWriter, req *http.Request) {
		owner := strings.TrimSpace(req.Header.Get("X-Micropod-Owner"))
		if owner == "" {
			http.Error(w, "missing X-Micropod-Owner header", http.StatusBadRequest)
			return
		}
		rest := strings.TrimPrefix(req.URL.Path, "/micropod/pods/")
		parts := strings.Split(strings.Trim(rest, "/"), "/")
		if len(parts) == 1 && parts[0] != "" {
			uid := parts[0]
			switch req.Method {
			case http.MethodGet:
				st, err := r.InspectPod(owner, uid)
				if err != nil {
					writePodHTTPError(w, err)
					return
				}
				writePodJSON(w, http.StatusOK, st)
			case http.MethodDelete:
				if err := r.DeletePod(req.Context(), owner, uid, 5*time.Second); err != nil {
					writePodHTTPError(w, err)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}
		if len(parts) == 4 && parts[1] == "containers" && parts[3] == "restart" && req.Method == http.MethodPost {
			st, err := r.RestartContainer(req.Context(), owner, parts[0], parts[2], 5*time.Second)
			if err != nil {
				writePodHTTPError(w, err)
				return
			}
			writePodJSON(w, http.StatusOK, st)
			return
		}
		http.NotFound(w, req)
	})
	return mux
}

func writePodHTTPError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUnauthorizedOwner):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, ErrPodNotFound), errors.Is(err, ErrContainerNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, ErrStaleDesiredState), errors.Is(err, ErrConflictingSpec):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func writePodJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
