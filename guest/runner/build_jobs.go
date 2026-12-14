package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// BuildJobPhase captures the authoritative durable lifecycle state of an owned build job.
type BuildJobPhase string

const (
	BuildPhaseQueued         BuildJobPhase = "queued"
	BuildPhaseResolving      BuildJobPhase = "resolving"
	BuildPhaseRunning        BuildJobPhase = "running"
	BuildPhaseExporting      BuildJobPhase = "exporting"
	BuildPhaseCompleted      BuildJobPhase = "completed"
	BuildPhaseFailed         BuildJobPhase = "failed"
	BuildPhaseCancelling     BuildJobPhase = "cancelling"
	BuildPhaseCancelled      BuildJobPhase = "cancelled"
	BuildPhaseOutcomeUnknown BuildJobPhase = "outcome_unknown"
)

// IsTerminal reports whether a build job phase will no longer transition under normal execution.
func (p BuildJobPhase) IsTerminal() bool {
	switch p {
	case BuildPhaseCompleted, BuildPhaseFailed, BuildPhaseCancelled, BuildPhaseOutcomeUnknown:
		return true
	default:
		return false
	}
}

// BuildDisconnectPolicy governs what happens when the submitting client disconnects mid-build.
type BuildDisconnectPolicy string

const (
	BuildDisconnectCancel BuildDisconnectPolicy = "cancel"
	BuildDisconnectDetach BuildDisconnectPolicy = "detach"
)

// BuildClientOrigin distinguishes native Micropod submissions from Docker/Buildx adapters.
type BuildClientOrigin string

const (
	BuildOriginNativeAPI     BuildClientOrigin = "api-native"
	BuildOriginBuildxAdapter BuildClientOrigin = "buildx-adapter"
	BuildOriginCLI           BuildClientOrigin = "cli"
	BuildOriginMCP           BuildClientOrigin = "mcp"
)

// BuilderInventory is the verifiable inventory artifact proving single builder ownership,
// pinned component versions, supported interfaces, and migration policy.
type BuilderInventory struct {
	SchemaVersion             string   `json:"schemaVersion"`
	Owner                     string   `json:"owner"`
	BuilderID                 string   `json:"builderID"`
	BinaryPath                string   `json:"binaryPath"`
	ConfigPath                string   `json:"configPath"`
	ControlSocket             string   `json:"controlSocket"`
	PublicSocket              string   `json:"publicSocket"`
	BuildKitVersion           string   `json:"buildkitVersion"`
	ContainerdVersion         string   `json:"containerdVersion"`
	RuncVersion               string   `json:"runcVersion"`
	CacheStorePath            string   `json:"cacheStorePath"`
	ImageStoreHandoff         string   `json:"imageStoreHandoff"`
	SupportedProtocols        []string `json:"supportedProtocols"`
	SupportedExporters        []string `json:"supportedExporters"`
	SupportedPlatforms        []string `json:"supportedPlatforms"`
	MaxBuilderInstances       int      `json:"maxBuilderInstances"`
	ActiveBuilderInstances    int      `json:"activeBuilderInstances"`
	DuplicateBuildersDetected int      `json:"duplicateBuildersDetected"`
	LegacyBuilderMigration    string   `json:"legacyBuilderMigration"`
}

// Validate enforces the single-owner invariant and rejects duplicate builder instances.
func (inv BuilderInventory) Validate() error {
	if inv.Owner == "" || inv.BuilderID == "" {
		return errors.New("builder inventory missing owner or builderID")
	}
	if inv.MaxBuilderInstances != 1 {
		return fmt.Errorf("builder inventory maxBuilderInstances=%d, want 1", inv.MaxBuilderInstances)
	}
	if inv.DuplicateBuildersDetected > 0 || inv.ActiveBuilderInstances > inv.MaxBuilderInstances {
		return fmt.Errorf("duplicate builder instances detected: active=%d dup=%d", inv.ActiveBuilderInstances, inv.DuplicateBuildersDetected)
	}
	if !slices.Contains(inv.SupportedProtocols, "grpc-h2c") || !slices.Contains(inv.SupportedProtocols, "session-hijack") {
		return errors.New("builder inventory must advertise grpc-h2c and session-hijack")
	}
	return nil
}

// BuildResourceLimits defines requested CPU, memory, and execution bounds for a single build job.
type BuildResourceLimits struct {
	MaxCPUs        float64       `json:"maxCPUs"`
	MaxMemoryBytes uint64        `json:"maxMemoryBytes"`
	Timeout        time.Duration `json:"timeout"`
}

// BuildCacheDescriptor describes an external or local cache import/export reference.
type BuildCacheDescriptor struct {
	Type string            `json:"type"`
	Ref  string            `json:"ref,omitempty"`
	Mode string            `json:"mode,omitempty"`
	Attr map[string]string `json:"attr,omitempty"`
}

// BuildOutputSpec requests a build exporter destination.
type BuildOutputSpec struct {
	Type        string            `json:"type"`
	Name        string            `json:"name,omitempty"`
	Dest        string            `json:"dest,omitempty"`
	Push        bool              `json:"push,omitempty"`
	Load        bool              `json:"load,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// BuildSessionGrant authorizes named secret or SSH agent IDs without storing secret values.
type BuildSessionGrant struct {
	SecretIDs []string `json:"secretIDs,omitempty"`
	SSHIDs    []string `json:"sshIDs,omitempty"`
}

// NativeBuildRequest is the versioned build contract shared across native API, CLI, UI, MCP,
// and Docker/Buildx compatibility adapters.
type NativeBuildRequest struct {
	APIVersion       string                 `json:"apiVersion"`
	JobID            string                 `json:"jobID"`
	CallerID         string                 `json:"callerID"`
	ClientOrigin     BuildClientOrigin      `json:"clientOrigin"`
	SourceDigest     string                 `json:"sourceDigest"`
	Frontend         string                 `json:"frontend"`
	Target           string                 `json:"target,omitempty"`
	Platforms        []string               `json:"platforms"`
	BuildArgs        map[string]string      `json:"buildArgs,omitempty"`
	Labels           map[string]string      `json:"labels,omitempty"`
	CacheImports     []BuildCacheDescriptor `json:"cacheImports,omitempty"`
	CacheExports     []BuildCacheDescriptor `json:"cacheExports,omitempty"`
	Outputs          []BuildOutputSpec      `json:"outputs"`
	Limits           BuildResourceLimits    `json:"limits"`
	SessionGrants    BuildSessionGrant      `json:"sessionGrants,omitempty"`
	Entitlements     []string               `json:"entitlements,omitempty"`
	DisconnectPolicy BuildDisconnectPolicy  `json:"disconnectPolicy"`

	// SecretValues are transiently held in memory for execution only and MUST NEVER be persisted.
	SecretValues map[string]string `json:"-"`
}

// Validate checks structural validity and defaults missing required fields safely.
func (r *NativeBuildRequest) Validate() error {
	if r.APIVersion == "" {
		r.APIVersion = "micropod.build/v1"
	}
	if r.APIVersion != "micropod.build/v1" {
		return fmt.Errorf("unsupported build request apiVersion %q", r.APIVersion)
	}
	if strings.TrimSpace(r.JobID) == "" {
		return errors.New("jobID is required")
	}
	if strings.TrimSpace(r.SourceDigest) == "" {
		return errors.New("immutable sourceDigest is required")
	}
	if r.Frontend == "" {
		r.Frontend = "dockerfile.v0"
	}
	if len(r.Platforms) == 0 {
		r.Platforms = []string{"linux/arm64"}
	}
	if len(r.Outputs) == 0 {
		return errors.New("at least one output spec is required")
	}
	if r.DisconnectPolicy == "" {
		r.DisconnectPolicy = BuildDisconnectCancel
	}
	if r.DisconnectPolicy != BuildDisconnectCancel && r.DisconnectPolicy != BuildDisconnectDetach {
		return fmt.Errorf("invalid disconnectPolicy %q", r.DisconnectPolicy)
	}
	if r.Limits.MaxCPUs <= 0 {
		r.Limits.MaxCPUs = 2
	}
	if r.Limits.MaxMemoryBytes == 0 {
		r.Limits.MaxMemoryBytes = 1 << 30
	}
	// Every supplied transient secret value must correspond to an authorized SecretID.
	for k := range r.SecretValues {
		if !slices.Contains(r.SessionGrants.SecretIDs, k) {
			return fmt.Errorf("transient secret %q is not declared in sessionGrants.secretIDs", k)
		}
	}
	return nil
}

// SanitizedCopy returns a persistence-safe clone with SecretValues stripped.
func (r NativeBuildRequest) SanitizedCopy() NativeBuildRequest {
	cp := r
	cp.SecretValues = nil
	cp.Platforms = slices.Clone(r.Platforms)
	cp.Entitlements = slices.Clone(r.Entitlements)
	cp.SessionGrants.SecretIDs = slices.Clone(r.SessionGrants.SecretIDs)
	cp.SessionGrants.SSHIDs = slices.Clone(r.SessionGrants.SSHIDs)
	if r.BuildArgs != nil {
		cp.BuildArgs = make(map[string]string, len(r.BuildArgs))
		for k, v := range r.BuildArgs {
			cp.BuildArgs[k] = v
		}
	}
	if r.Labels != nil {
		cp.Labels = make(map[string]string, len(r.Labels))
		for k, v := range r.Labels {
			cp.Labels[k] = v
		}
	}
	return cp
}

// BuildOutputDescriptor is the immutable result emitted upon successful export/load.
type BuildOutputDescriptor struct {
	Digest         string `json:"digest"`
	ConfigDigest   string `json:"configDigest"`
	MediaType      string `json:"mediaType"`
	Size           int64  `json:"size"`
	Platform       string `json:"platform"`
	LoadedImageRef string `json:"loadedImageRef,omitempty"`
	ExportedTo     string `json:"exportedTo,omitempty"`
}

// BuildProgressEvent is a structured BuildKit vertex/status/warning/result event.
type BuildProgressEvent struct {
	Seq       uint64    `json:"seq"`
	JobID     string    `json:"jobID"`
	Kind      string    `json:"kind"` // "vertex", "status", "warning", "result"
	Phase     string    `json:"phase"`
	VertexID  string    `json:"vertexID,omitempty"`
	Name      string    `json:"name,omitempty"`
	Percent   int       `json:"percent,omitempty"`
	Message   string    `json:"message,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// BuildJobRecord is the durable, secret-free state stored for each build job.
type BuildJobRecord struct {
	JobID               string                  `json:"jobID"`
	WorkerID            string                  `json:"workerID"`
	Request             NativeBuildRequest      `json:"request"`
	Phase               BuildJobPhase           `json:"phase"`
	CreatedAt           time.Time               `json:"createdAt"`
	StartedAt           *time.Time              `json:"startedAt,omitempty"`
	FinishedAt          *time.Time              `json:"finishedAt,omitempty"`
	Outputs             []BuildOutputDescriptor `json:"outputs,omitempty"`
	ExitCode            int                     `json:"exitCode"`
	Error               string                  `json:"error,omitempty"`
	NeedsReconciliation bool                    `json:"needsReconciliation,omitempty"`
	ReconcileNote       string                  `json:"reconcileNote,omitempty"`
	HeldCacheRefs       []string                `json:"heldCacheRefs,omitempty"`
	LiveSessions        []string                `json:"liveSessions,omitempty"`
}

// BuildAdmissionPolicy governs concurrent build execution, memory/CPU budgets, and subscriber bounds.
type BuildAdmissionPolicy struct {
	MaxConcurrentBuilds int
	MaxTotalMemoryBytes uint64
	MaxTotalCPUs        float64
	MaxSubscriberBuffer int
	MaxRetainedLogs     int
}

func (p *BuildAdmissionPolicy) applyDefaults() {
	if p.MaxConcurrentBuilds <= 0 {
		p.MaxConcurrentBuilds = 4
	}
	if p.MaxTotalMemoryBytes == 0 {
		p.MaxTotalMemoryBytes = 4 << 30
	}
	if p.MaxTotalCPUs <= 0 {
		p.MaxTotalCPUs = 8
	}
	if p.MaxSubscriberBuffer <= 0 {
		p.MaxSubscriberBuffer = 64
	}
	if p.MaxRetainedLogs <= 0 {
		p.MaxRetainedLogs = 256
	}
}

// BuildExecutionCallbacks provides the executor seam for lifecycle transitions, structured
// progress emission, cache-ref/session accounting, and immutable output creation.
type BuildExecutionCallbacks struct {
	SetPhase        func(phase BuildJobPhase)
	EmitProgress    func(ev BuildProgressEvent)
	AcquireSource   func(sourceDigest string) (sharedHit bool)
	HoldCacheRef    func(ref string)
	ReleaseCacheRef func(ref string)
	RegisterSession func(sessionID string)
	ReleaseSession  func(sessionID string)
}

// BuildExecutionResult captures the authoritative result of a single build execution.
type BuildExecutionResult struct {
	Outputs  []BuildOutputDescriptor
	ExitCode int
	Err      error
}

// BuildExecutor runs a build request under context cancellation and reports structured events.
type BuildExecutor interface {
	Execute(ctx context.Context, req NativeBuildRequest, cb BuildExecutionCallbacks) BuildExecutionResult
}

// BuildSubscriber receives structured progress events through a strictly bounded buffer.
type BuildSubscriber struct {
	Events  <-chan BuildProgressEvent
	dropped atomic.Uint64
	cancel  func()
}

// DroppedEvents reports how many progress events were shed because this subscriber fell behind.
func (s *BuildSubscriber) DroppedEvents() uint64 { return s.dropped.Load() }

// Close unsubscribes and releases subscriber resources.
func (s *BuildSubscriber) Close() {
	if s.cancel != nil {
		s.cancel()
	}
}

type buildSubEntry struct {
	id  uint64
	ch  chan BuildProgressEvent
	sub *BuildSubscriber
}

// BuildBaselineSummary captures measured operational metrics for #195 / #182 evidence.
type BuildBaselineSummary struct {
	TotalSubmitted            uint64
	TotalCompleted            uint64
	TotalFailed               uint64
	TotalCancelled            uint64
	TotalOutcomeUnknown       uint64
	ActiveJobs                int
	ActiveSessions            int
	ActiveCacheRefs           int
	SharedSourceAcquisitions  uint64
	UniqueSourceAcquisitions  uint64
	TotalDroppedSubEvents     uint64
	PeakConcurrentJobs        int
	PeakAllocatedMemoryBytes  uint64
	LastCancellationCleanupMs float64
}

// BuildJobManager owns native and Buildx-submitted build jobs, fair admission, bounded
// progress fan-out, cancel-vs-detach semantics, and crash/restart reconciliation.
type BuildJobManager struct {
	mu           sync.Mutex
	cond         *sync.Cond
	statePath    string
	inventory    BuilderInventory
	policy       BuildAdmissionPolicy
	executor     BuildExecutor
	jobs         map[string]*BuildJobRecord
	cancels      map[string]context.CancelFunc
	doneChans    map[string]chan struct{}
	subscribers  map[string][]*buildSubEntry
	nextSubID    uint64
	eventSeq     map[string]uint64
	eventHistory map[string][]BuildProgressEvent

	// Admission & live resource tracking.
	activeJobs      int
	activeMemBytes  uint64
	activeCPUs      float64
	peakJobs        int
	peakMemBytes    uint64
	activeCacheRefs map[string]int
	activeSessions  map[string]string // sessionID -> jobID
	immutableSource map[string]int    // sourceDigest -> pin count

	// Counters for baseline summary.
	totalSubmitted      uint64
	sharedSourceHits    uint64
	uniqueSourceLoads   uint64
	totalDroppedEvents  uint64
	lastCancelCleanupNs int64
}

// NewBuildJobManager initializes a durable build job manager and reconciles any persisted jobs.
func NewBuildJobManager(
	stateDir string,
	inventory BuilderInventory,
	policy BuildAdmissionPolicy,
	executor BuildExecutor,
) (*BuildJobManager, error) {
	if err := inventory.Validate(); err != nil {
		return nil, err
	}
	policy.applyDefaults()
	if executor == nil {
		return nil, errors.New("build executor is required")
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	m := &BuildJobManager{
		statePath:       filepath.Join(stateDir, "build-jobs.json"),
		inventory:       inventory,
		policy:          policy,
		executor:        executor,
		jobs:            make(map[string]*BuildJobRecord),
		cancels:         make(map[string]context.CancelFunc),
		doneChans:       make(map[string]chan struct{}),
		subscribers:     make(map[string][]*buildSubEntry),
		eventSeq:        make(map[string]uint64),
		eventHistory:    make(map[string][]BuildProgressEvent),
		activeCacheRefs: make(map[string]int),
		activeSessions:  make(map[string]string),
		immutableSource: make(map[string]int),
	}
	m.cond = sync.NewCond(&m.mu)
	if err := m.reconcileOnLoadLocked(); err != nil {
		return nil, err
	}
	return m, nil
}

// Inventory returns the verified builder inventory artifact.
func (m *BuildJobManager) Inventory() BuilderInventory { return m.inventory }

// Submit queues and starts an owned build job idempotently by JobID.
func (m *BuildJobManager) Submit(req NativeBuildRequest) (*BuildJobRecord, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	if existing, ok := m.jobs[req.JobID]; ok {
		cp := cloneBuildJobRecord(existing)
		m.mu.Unlock()
		return &cp, nil
	}
	if req.Limits.MaxMemoryBytes > m.policy.MaxTotalMemoryBytes {
		m.mu.Unlock()
		return nil, fmt.Errorf("requested memory %d exceeds policy cap %d", req.Limits.MaxMemoryBytes, m.policy.MaxTotalMemoryBytes)
	}
	if req.Limits.MaxCPUs > m.policy.MaxTotalCPUs {
		m.mu.Unlock()
		return nil, fmt.Errorf("requested CPUs %.2f exceeds policy cap %.2f", req.Limits.MaxCPUs, m.policy.MaxTotalCPUs)
	}

	now := time.Now().UTC()
	rec := &BuildJobRecord{
		JobID:     req.JobID,
		WorkerID:  m.inventory.BuilderID,
		Request:   req.SanitizedCopy(),
		Phase:     BuildPhaseQueued,
		CreatedAt: now,
	}
	m.jobs[req.JobID] = rec
	done := make(chan struct{})
	m.doneChans[req.JobID] = done
	m.totalSubmitted++
	if err := m.persistLocked(); err != nil {
		delete(m.jobs, req.JobID)
		delete(m.doneChans, req.JobID)
		m.mu.Unlock()
		return nil, err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	if req.Limits.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(context.Background(), req.Limits.Timeout)
	}
	m.cancels[req.JobID] = cancel
	cp := cloneBuildJobRecord(rec)
	m.mu.Unlock()

	go m.runJob(runCtx, cancel, req, done)
	return &cp, nil
}

// Subscribe attaches a bounded progress event subscriber to jobID.
func (m *BuildJobManager) Subscribe(jobID string, bufferSize int) (*BuildSubscriber, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.jobs[jobID]; !ok {
		return nil, fmt.Errorf("build job %q not found", jobID)
	}
	if bufferSize <= 0 || bufferSize > m.policy.MaxSubscriberBuffer {
		bufferSize = m.policy.MaxSubscriberBuffer
	}
	ch := make(chan BuildProgressEvent, bufferSize)
	m.nextSubID++
	subID := m.nextSubID
	sub := &BuildSubscriber{Events: ch}
	sub.cancel = func() {
		m.mu.Lock()
		subs := m.subscribers[jobID]
		for i, e := range subs {
			if e.id == subID {
				m.subscribers[jobID] = append(subs[:i], subs[i+1:]...)
				close(e.ch)
				break
			}
		}
		m.mu.Unlock()
	}

	// Replay bounded retained events without blocking.
	for _, past := range m.eventHistory[jobID] {
		select {
		case ch <- past:
		default:
			sub.dropped.Add(1)
			m.totalDroppedEvents++
		}
	}

	if m.jobs[jobID].Phase.IsTerminal() {
		close(ch)
		sub.cancel = nil
		return sub, nil
	}
	m.subscribers[jobID] = append(m.subscribers[jobID], &buildSubEntry{id: subID, ch: ch, sub: sub})
	return sub, nil
}

// Cancel explicitly cancels a build job and transitions it through cancelling -> cancelled.
func (m *BuildJobManager) Cancel(jobID string) error {
	m.mu.Lock()
	rec, ok := m.jobs[jobID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("build job %q not found", jobID)
	}
	if rec.Phase.IsTerminal() {
		m.mu.Unlock()
		return nil
	}
	rec.Phase = BuildPhaseCancelling
	cancel := m.cancels[jobID]
	_ = m.persistLocked()
	m.cond.Broadcast()
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return nil
}

// ClientDisconnect applies the job's declared disconnectPolicy (cancel vs detach).
func (m *BuildJobManager) ClientDisconnect(jobID string) (BuildDisconnectPolicy, error) {
	m.mu.Lock()
	rec, ok := m.jobs[jobID]
	if !ok {
		m.mu.Unlock()
		return "", fmt.Errorf("build job %q not found", jobID)
	}
	policy := rec.Request.DisconnectPolicy
	m.mu.Unlock()

	if policy == BuildDisconnectCancel {
		if err := m.Cancel(jobID); err != nil {
			return policy, err
		}
	}
	return policy, nil
}

// Wait blocks until the build job finishes terminal state transition AND resource cleanup, or ctx expires.
func (m *BuildJobManager) Wait(ctx context.Context, jobID string) (*BuildJobRecord, error) {
	m.mu.Lock()
	rec, ok := m.jobs[jobID]
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("build job %q not found", jobID)
	}
	done := m.doneChans[jobID]
	if done == nil && rec.Phase.IsTerminal() {
		cp := cloneBuildJobRecord(rec)
		m.mu.Unlock()
		return &cp, nil
	}
	m.mu.Unlock()

	select {
	case <-done:
		return m.Get(jobID)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Get returns a snapshot of a build job record.
func (m *BuildJobManager) Get(jobID string) (*BuildJobRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.jobs[jobID]
	if !ok {
		return nil, fmt.Errorf("build job %q not found", jobID)
	}
	cp := cloneBuildJobRecord(rec)
	return &cp, nil
}

// BaselineSummary returns current resource usage and baseline metrics.
func (m *BuildJobManager) BaselineSummary() BuildBaselineSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	sum := BuildBaselineSummary{
		TotalSubmitted:            m.totalSubmitted,
		ActiveJobs:                m.activeJobs,
		ActiveSessions:            len(m.activeSessions),
		ActiveCacheRefs:           len(m.activeCacheRefs),
		SharedSourceAcquisitions:  m.sharedSourceHits,
		UniqueSourceAcquisitions:  m.uniqueSourceLoads,
		TotalDroppedSubEvents:     m.totalDroppedEvents,
		PeakConcurrentJobs:        m.peakJobs,
		PeakAllocatedMemoryBytes:  m.peakMemBytes,
		LastCancellationCleanupMs: float64(m.lastCancelCleanupNs) / 1e6,
	}
	for _, j := range m.jobs {
		switch j.Phase {
		case BuildPhaseCompleted:
			sum.TotalCompleted++
		case BuildPhaseFailed:
			sum.TotalFailed++
		case BuildPhaseCancelled:
			sum.TotalCancelled++
		case BuildPhaseOutcomeUnknown:
			sum.TotalOutcomeUnknown++
		}
	}
	return sum
}

func (m *BuildJobManager) runJob(ctx context.Context, cancel context.CancelFunc, req NativeBuildRequest, done chan struct{}) {
	defer close(done)
	defer cancel()

	// Wait for admission under fair concurrency/memory/CPU limits.
	m.mu.Lock()
	for {
		if ctx.Err() != nil {
			m.finishJobLocked(req.JobID, BuildPhaseCancelled, nil, 130, "cancelled while queued", time.Now())
			m.mu.Unlock()
			return
		}
		canAdmit := m.activeJobs < m.policy.MaxConcurrentBuilds &&
			m.activeMemBytes+req.Limits.MaxMemoryBytes <= m.policy.MaxTotalMemoryBytes &&
			m.activeCPUs+req.Limits.MaxCPUs <= m.policy.MaxTotalCPUs
		if canAdmit {
			m.activeJobs++
			m.activeMemBytes += req.Limits.MaxMemoryBytes
			m.activeCPUs += req.Limits.MaxCPUs
			if m.activeJobs > m.peakJobs {
				m.peakJobs = m.activeJobs
			}
			if m.activeMemBytes > m.peakMemBytes {
				m.peakMemBytes = m.activeMemBytes
			}
			now := time.Now().UTC()
			m.jobs[req.JobID].StartedAt = &now
			m.jobs[req.JobID].Phase = BuildPhaseResolving
			_ = m.persistLocked()
			break
		}
		m.cond.Wait()
	}
	m.mu.Unlock()

	var jobHeldRefs []string
	var jobSessions []string
	var jobSources []string
	var localMu sync.Mutex

	defer func() {
		// Release all held refs, sessions, immutable source pins, and admission budget.
		cleanStart := time.Now()
		localMu.Lock()
		refs := slices.Clone(jobHeldRefs)
		sessions := slices.Clone(jobSessions)
		sources := slices.Clone(jobSources)
		localMu.Unlock()

		m.mu.Lock()
		for _, r := range refs {
			m.releaseCacheRefLocked(req.JobID, r)
		}
		for _, sid := range sessions {
			m.releaseSessionLocked(req.JobID, sid)
		}
		for _, src := range sources {
			if m.immutableSource[src] > 1 {
				m.immutableSource[src]--
			} else {
				delete(m.immutableSource, src)
			}
		}
		m.activeJobs--
		m.activeMemBytes -= req.Limits.MaxMemoryBytes
		m.activeCPUs -= req.Limits.MaxCPUs
		delete(m.cancels, req.JobID)
		if m.jobs[req.JobID].Phase == BuildPhaseCancelled {
			m.lastCancelCleanupNs = time.Since(cleanStart).Nanoseconds()
		}
		m.cond.Broadcast()
		m.mu.Unlock()
	}()

	cb := BuildExecutionCallbacks{
		SetPhase: func(phase BuildJobPhase) {
			m.mu.Lock()
			if rec, ok := m.jobs[req.JobID]; ok && !rec.Phase.IsTerminal() && rec.Phase != BuildPhaseCancelling {
				rec.Phase = phase
				_ = m.persistLocked()
			}
			m.mu.Unlock()
		},
		EmitProgress: func(ev BuildProgressEvent) {
			m.publishEvent(req.JobID, ev)
		},
		AcquireSource: func(sourceDigest string) bool {
			localMu.Lock()
			jobSources = append(jobSources, sourceDigest)
			localMu.Unlock()
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.immutableSource[sourceDigest] > 0 {
				m.immutableSource[sourceDigest]++
				m.sharedSourceHits++
				return true
			}
			m.immutableSource[sourceDigest] = 1
			m.uniqueSourceLoads++
			return false
		},
		HoldCacheRef: func(ref string) {
			localMu.Lock()
			jobHeldRefs = append(jobHeldRefs, ref)
			localMu.Unlock()
			m.mu.Lock()
			m.activeCacheRefs[ref]++
			if rec, ok := m.jobs[req.JobID]; ok && !slices.Contains(rec.HeldCacheRefs, ref) {
				rec.HeldCacheRefs = append(rec.HeldCacheRefs, ref)
			}
			m.mu.Unlock()
		},
		ReleaseCacheRef: func(ref string) {
			m.mu.Lock()
			m.releaseCacheRefLocked(req.JobID, ref)
			m.mu.Unlock()
		},
		RegisterSession: func(sessionID string) {
			localMu.Lock()
			jobSessions = append(jobSessions, sessionID)
			localMu.Unlock()
			m.mu.Lock()
			m.activeSessions[sessionID] = req.JobID
			if rec, ok := m.jobs[req.JobID]; ok && !slices.Contains(rec.LiveSessions, sessionID) {
				rec.LiveSessions = append(rec.LiveSessions, sessionID)
			}
			m.mu.Unlock()
		},
		ReleaseSession: func(sessionID string) {
			m.mu.Lock()
			m.releaseSessionLocked(req.JobID, sessionID)
			m.mu.Unlock()
		},
	}

	res := m.executor.Execute(ctx, req, cb)

	m.mu.Lock()
	defer m.mu.Unlock()
	// Enforce strict invariant: nonzero exit or error can NEVER be reported as completed.
	if ctx.Err() != nil || m.jobs[req.JobID].Phase == BuildPhaseCancelling {
		msg := "build cancelled"
		if res.Err != nil {
			msg = res.Err.Error()
		}
		m.finishJobLocked(req.JobID, BuildPhaseCancelled, nil, 130, msg, time.Now())
		return
	}
	if res.Err != nil || res.ExitCode != 0 {
		code := res.ExitCode
		if code == 0 {
			code = 1
		}
		errMsg := "executor/exporter returned non-zero status"
		if res.Err != nil {
			errMsg = res.Err.Error()
		}
		m.finishJobLocked(req.JobID, BuildPhaseFailed, nil, code, errMsg, time.Now())
		return
	}
	if len(res.Outputs) == 0 {
		m.finishJobLocked(req.JobID, BuildPhaseFailed, nil, 1, "build produced zero immutable output descriptors", time.Now())
		return
	}
	m.finishJobLocked(req.JobID, BuildPhaseCompleted, res.Outputs, 0, "", time.Now())
}

func (m *BuildJobManager) publishEvent(jobID string, ev BuildProgressEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.eventSeq[jobID]++
	ev.Seq = m.eventSeq[jobID]
	ev.JobID = jobID
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	hist := append(m.eventHistory[jobID], ev)
	if len(hist) > m.policy.MaxRetainedLogs {
		hist = hist[len(hist)-m.policy.MaxRetainedLogs:]
	}
	m.eventHistory[jobID] = hist

	for _, entry := range m.subscribers[jobID] {
		select {
		case entry.ch <- ev:
		default:
			entry.sub.dropped.Add(1)
			m.totalDroppedEvents++
		}
	}
}

func (m *BuildJobManager) finishJobLocked(
	jobID string,
	phase BuildJobPhase,
	outputs []BuildOutputDescriptor,
	exitCode int,
	errMsg string,
	when time.Time,
) {
	rec, ok := m.jobs[jobID]
	if !ok {
		return
	}
	ts := when.UTC()
	rec.Phase = phase
	rec.FinishedAt = &ts
	rec.Outputs = slices.Clone(outputs)
	rec.ExitCode = exitCode
	rec.Error = errMsg
	rec.HeldCacheRefs = nil
	rec.LiveSessions = nil
	_ = m.persistLocked()

	for _, entry := range m.subscribers[jobID] {
		close(entry.ch)
	}
	delete(m.subscribers, jobID)
}

func (m *BuildJobManager) releaseCacheRefLocked(jobID, ref string) {
	if n := m.activeCacheRefs[ref]; n > 1 {
		m.activeCacheRefs[ref] = n - 1
	} else {
		delete(m.activeCacheRefs, ref)
	}
	if rec, ok := m.jobs[jobID]; ok {
		rec.HeldCacheRefs = slices.DeleteFunc(rec.HeldCacheRefs, func(s string) bool { return s == ref })
	}
}

func (m *BuildJobManager) releaseSessionLocked(jobID, sessionID string) {
	if owner, ok := m.activeSessions[sessionID]; ok && owner == jobID {
		delete(m.activeSessions, sessionID)
	}
	if rec, ok := m.jobs[jobID]; ok {
		rec.LiveSessions = slices.DeleteFunc(rec.LiveSessions, func(s string) bool { return s == sessionID })
	}
}

func (m *BuildJobManager) persistLocked() error {
	list := make([]*BuildJobRecord, 0, len(m.jobs))
	for _, rec := range m.jobs {
		cp := cloneBuildJobRecord(rec)
		cp.Request.SecretValues = nil
		list = append(list, &cp)
	}
	slices.SortFunc(list, func(a, b *BuildJobRecord) int {
		return strings.Compare(a.JobID, b.JobID)
	})
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", m.statePath, time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, m.statePath)
}

func (m *BuildJobManager) reconcileOnLoadLocked() error {
	raw, err := os.ReadFile(m.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []*BuildJobRecord
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("corrupt build job state %s: %w", m.statePath, err)
	}
	dirty := false
	now := time.Now().UTC()
	for _, rec := range list {
		if !rec.Phase.IsTerminal() {
			prev := rec.Phase
			rec.Phase = BuildPhaseOutcomeUnknown
			rec.NeedsReconciliation = true
			rec.ReconcileNote = fmt.Sprintf("builder restarted while job was %s; publication not repeated automatically", prev)
			rec.FinishedAt = &now
			rec.HeldCacheRefs = nil
			rec.LiveSessions = nil
			dirty = true
		}
		m.jobs[rec.JobID] = rec
		ch := make(chan struct{})
		close(ch)
		m.doneChans[rec.JobID] = ch
	}
	if dirty {
		return m.persistLocked()
	}
	return nil
}

func cloneBuildJobRecord(rec *BuildJobRecord) BuildJobRecord {
	cp := *rec
	cp.Request = rec.Request.SanitizedCopy()
	cp.Outputs = slices.Clone(rec.Outputs)
	cp.HeldCacheRefs = slices.Clone(rec.HeldCacheRefs)
	cp.LiveSessions = slices.Clone(rec.LiveSessions)
	if rec.StartedAt != nil {
		t := *rec.StartedAt
		cp.StartedAt = &t
	}
	if rec.FinishedAt != nil {
		t := *rec.FinishedAt
		cp.FinishedAt = &t
	}
	return cp
}

// ComputeImmutableOutputDigest computes a deterministic OCI manifest digest from immutable
// build inputs (source digest, frontend, target, platform, args) independent of ClientOrigin.
func ComputeImmutableOutputDigest(req NativeBuildRequest, platform string) string {
	h := sha256.New()
	fmt.Fprintf(h, "src=%s\nfrontend=%s\ntarget=%s\nplatform=%s\n", req.SourceDigest, req.Frontend, req.Target, platform)
	keys := make([]string, 0, len(req.BuildArgs))
	for k := range req.BuildArgs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "arg:%s=%s\n", k, req.BuildArgs[k])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
