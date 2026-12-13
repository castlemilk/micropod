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
	"syscall"
	"time"
)

// ExecutionTrustDomain declares the isolation boundary of a Linux runc/containerd VM profile.
type ExecutionTrustDomain string

const (
	TrustDomainPerJob       ExecutionTrustDomain = "per-job"
	TrustDomainPerProject   ExecutionTrustDomain = "per-project"
	TrustDomainTrustedDev   ExecutionTrustDomain = "trusted-dev"
	TrustDomainSharedEngine ExecutionTrustDomain = "shared-engine"
)

// OCIProfileMode distinguishes rootful and declared rootless runc/containerd execution profiles.
type OCIProfileMode string

const (
	OCIProfileRootful  OCIProfileMode = "rootful"
	OCIProfileRootless OCIProfileMode = "rootless"
)

// PinnedComponentProvenance pins a guest runtime component version, SHA-256 digest, license, and SBOM ref.
type PinnedComponentProvenance struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	License string `json:"license"`
	SBOMRef string `json:"sbomRef"`
}

// LinuxExecutionProfileManifest pins guest kernel/init/containerd/runc artifacts, shim protocol,
// and explicit trust-domain rules.
type LinuxExecutionProfileManifest struct {
	SchemaVersion         string                      `json:"schemaVersion"`
	ProfileID             string                      `json:"profileID"`
	ShimProtocolVersion   string                      `json:"shimProtocolVersion"` // "io.containerd.runc.v2"
	TrustDomain           ExecutionTrustDomain        `json:"trustDomain"`
	Mode                  OCIProfileMode              `json:"mode"`
	HostNamespaceBoundary string                      `json:"hostNamespaceBoundary"` // must be "linux-guest-vm-only"
	InterpretsHostAsMacOS bool                        `json:"interpretsHostAsMacOS"` // must be false
	RequiresKubernetes    bool                        `json:"requiresKubernetes"`    // must be false
	WorkloadsSupported    []string                    `json:"workloadsSupported"`
	Components            []PinnedComponentProvenance `json:"components"`
}

// DefaultLinuxExecutionProfileManifest returns Micropod's pinned Linux containerd/runc profile manifest.
func DefaultLinuxExecutionProfileManifest(domain ExecutionTrustDomain, mode OCIProfileMode) LinuxExecutionProfileManifest {
	return LinuxExecutionProfileManifest{
		SchemaVersion:         "micropod.oci-profile/v1",
		ProfileID:             fmt.Sprintf("hvf-linux-%s-%s", domain, mode),
		ShimProtocolVersion:   "io.containerd.runc.v2",
		TrustDomain:           domain,
		Mode:                  mode,
		HostNamespaceBoundary: "linux-guest-vm-only",
		InterpretsHostAsMacOS: false,
		RequiresKubernetes:    false,
		WorkloadsSupported:    []string{"docker", "containerd", "buildkit-executor"},
		Components: []PinnedComponentProvenance{
			{Name: "linux-kernel", Version: "6.12.28-micropod", SHA256: "sha256:a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f60001", License: "GPL-2.0-only", SBOMRef: "sbom/kernel-6.12.28.spdx.json"},
			{Name: "micropod-init", Version: "1.0.0", SHA256: "sha256:a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f60002", License: "Apache-2.0", SBOMRef: "sbom/init-1.0.0.spdx.json"},
			{Name: "containerd", Version: "2.0.5", SHA256: "sha256:a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f60003", License: "Apache-2.0", SBOMRef: "sbom/containerd-2.0.5.spdx.json"},
			{Name: "runc", Version: "1.2.6", SHA256: "sha256:a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f60004", License: "Apache-2.0", SBOMRef: "sbom/runc-1.2.6.spdx.json"},
		},
	}
}

// Validate checks manifest provenance, shim protocol pinning, and trust-domain safety invariants.
func (m LinuxExecutionProfileManifest) Validate() error {
	if m.ShimProtocolVersion != "io.containerd.runc.v2" {
		return fmt.Errorf("unsupported containerd shim protocol %q (want io.containerd.runc.v2)", m.ShimProtocolVersion)
	}
	if m.InterpretsHostAsMacOS || m.HostNamespaceBoundary != "linux-guest-vm-only" {
		return errors.New("Linux host namespaces must be confined strictly to linux-guest-vm-only (never macOS)")
	}
	if m.RequiresKubernetes {
		return errors.New("OCI runc/containerd execution profile must not require Kubernetes")
	}
	required := map[string]bool{"linux-kernel": false, "micropod-init": false, "containerd": false, "runc": false}
	for _, c := range m.Components {
		if c.Version == "" || !strings.HasPrefix(c.SHA256, "sha256:") || c.SBOMRef == "" {
			return fmt.Errorf("component %q missing pinned version, sha256, or sbomRef", c.Name)
		}
		if _, ok := required[c.Name]; ok {
			required[c.Name] = true
		}
	}
	for name, seen := range required {
		if !seen {
			return fmt.Errorf("missing pinned provenance for required component %q", name)
		}
	}
	return nil
}

// OCIBundleConfig models the core OCI runtime-spec config.json fields validated by Create.
type OCIBundleConfig struct {
	OCIVersion  string            `json:"ociVersion"`
	Root        OCIRootSpec       `json:"root"`
	Process     OCIProcessSpec    `json:"process"`
	Mounts      []OCIMountSpec    `json:"mounts,omitempty"`
	Linux       *OCILinuxSpec     `json:"linux,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type OCIRootSpec struct {
	Path     string `json:"path"`
	Readonly bool   `json:"readonly,omitempty"`
}

type OCIUserSpec struct {
	UID            uint32   `json:"uid"`
	GID            uint32   `json:"gid"`
	AdditionalGids []uint32 `json:"additionalGids,omitempty"`
}

type OCIProcessSpec struct {
	Terminal bool        `json:"terminal,omitempty"`
	User     OCIUserSpec `json:"user"`
	Args     []string    `json:"args"`
	Env      []string    `json:"env,omitempty"`
	Cwd      string      `json:"cwd"`
}

type OCIMountSpec struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type,omitempty"`
	Source      string   `json:"source,omitempty"`
	Options     []string `json:"options,omitempty"`
}

type OCINamespaceSpec struct {
	Type string `json:"type"`
	Path string `json:"path,omitempty"`
}

type OCIIDMapping struct {
	ContainerID uint32 `json:"containerID"`
	HostID      uint32 `json:"hostID"`
	Size        uint32 `json:"size"`
}

type OCILinuxSpec struct {
	Namespaces  []OCINamespaceSpec `json:"namespaces,omitempty"`
	UIDMappings []OCIIDMapping     `json:"uidMappings,omitempty"`
	GIDMappings []OCIIDMapping     `json:"gidMappings,omitempty"`
	Privileged  bool               `json:"privileged,omitempty"`
	Devices     []string           `json:"devices,omitempty"`
	CgroupsPath string             `json:"cgroupsPath,omitempty"`
}

// OCITaskStatus matches containerd Runtime v2 task lifecycle states.
type OCITaskStatus string

const (
	OCITaskCreated OCITaskStatus = "created"
	OCITaskRunning OCITaskStatus = "running"
	OCITaskStopped OCITaskStatus = "stopped"
)

// OCITaskState is the persisted containerd Runtime v2 task descriptor surviving shim reconnection.
type OCITaskState struct {
	Namespace           string               `json:"namespace"`
	ID                  string               `json:"id"`
	BundleDir           string               `json:"bundleDir"`
	ConfigDigest        string               `json:"configDigest"`
	ShimProtocolVersion string               `json:"shimProtocolVersion"`
	ShimAddress         string               `json:"shimAddress"`
	TrustDomain         ExecutionTrustDomain `json:"trustDomain"`
	TenantJobID         string               `json:"tenantJobID,omitempty"`
	WorkloadClass       string               `json:"workloadClass"` // "docker", "containerd", "buildkit-executor"
	Mode                OCIProfileMode       `json:"mode"`
	Status              OCITaskStatus        `json:"status"`
	PID                 int                  `json:"pid"`
	ExitCode            int                  `json:"exitCode"`
	Signal              int                  `json:"signal,omitempty"`
	CreatedAt           time.Time            `json:"createdAt"`
	StartedAt           *time.Time           `json:"startedAt,omitempty"`
	ExitedAt            *time.Time           `json:"exitedAt,omitempty"`
	StartCount          int                  `json:"startCount"`
}

// CreateOCITaskRequest submits an OCI bundle for creation without starting execution.
type CreateOCITaskRequest struct {
	Namespace     string
	ID            string
	BundleDir     string
	TenantJobID   string
	WorkloadClass string
}

// OCIExecRequest runs an additional process inside a running OCI task.
type OCIExecRequest struct {
	ExecID  string
	Process OCIProcessSpec
}

// OCIExecResult reports authoritative exit status and output from an exec process.
type OCIExecResult struct {
	ExecID   string
	ExitCode int
	Stdout   string
	Stderr   string
}

// OCIProcessHandle represents a live task process managed by the shim backend.
type OCIProcessHandle interface {
	PID() int
	Kill(sig syscall.Signal) error
	Wait() (exitCode int, sig int)
}

// OCIShimBackend abstracts low-level runc process launch and exec inside the Linux guest VM.
type OCIShimBackend interface {
	StartTask(ctx context.Context, namespace, id string, cfg OCIBundleConfig) (OCIProcessHandle, error)
	ExecProcess(ctx context.Context, namespace, id, execID string, proc OCIProcessSpec) (OCIExecResult, error)
	ReattachTask(namespace, id string, pid int) (OCIProcessHandle, bool)
}

// OCITaskService implements containerd Runtime v2 task creation, execution, signal handling,
// rootful/rootless validation, tenant isolation, and shim control-plane reconnection.
type OCITaskService struct {
	mu          sync.Mutex
	stateDir    string
	statePath   string
	manifest    LinuxExecutionProfileManifest
	backend     OCIShimBackend
	tasks       map[string]*OCITaskState
	handles     map[string]OCIProcessHandle
	doneChans   map[string]chan struct{}
	activeJobID string // enforced when TrustDomain == TrustDomainPerJob
}

func taskKey(namespace, id string) string { return namespace + "/" + id }

// NewOCITaskService creates or reconnects an OCI Runtime v2 task service against stateDir.
func NewOCITaskService(
	stateDir string,
	manifest LinuxExecutionProfileManifest,
	backend OCIShimBackend,
) (*OCITaskService, error) {
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	if backend == nil {
		return nil, errors.New("OCI shim backend is required")
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	svc := &OCITaskService{
		stateDir:  stateDir,
		statePath: filepath.Join(stateDir, "oci-tasks.json"),
		manifest:  manifest,
		backend:   backend,
		tasks:     make(map[string]*OCITaskState),
		handles:   make(map[string]OCIProcessHandle),
		doneChans: make(map[string]chan struct{}),
	}
	if err := svc.reconnectPersistedTasks(); err != nil {
		return nil, err
	}
	return svc, nil
}

// Manifest returns the pinned Linux guest runtime profile manifest.
func (s *OCITaskService) Manifest() LinuxExecutionProfileManifest { return s.manifest }

// LoadAndValidateOCIBundle parses config.json, verifies rootfs presence, and enforces profile rules.
func LoadAndValidateOCIBundle(bundleDir string, mode OCIProfileMode) (OCIBundleConfig, string, error) {
	cfgPath := filepath.Join(bundleDir, "config.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return OCIBundleConfig{}, "", fmt.Errorf("read OCI config.json: %w", err)
	}
	var cfg OCIBundleConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return OCIBundleConfig{}, "", fmt.Errorf("parse OCI config.json: %w", err)
	}
	if !strings.HasPrefix(cfg.OCIVersion, "1.") {
		return OCIBundleConfig{}, "", fmt.Errorf("unsupported ociVersion %q", cfg.OCIVersion)
	}
	if len(cfg.Process.Args) == 0 {
		return OCIBundleConfig{}, "", errors.New("OCI process.args must not be empty")
	}
	if cfg.Process.Cwd == "" || !strings.HasPrefix(cfg.Process.Cwd, "/") {
		return OCIBundleConfig{}, "", fmt.Errorf("OCI process.cwd %q must be an absolute path", cfg.Process.Cwd)
	}
	rootfsPath := cfg.Root.Path
	if rootfsPath == "" {
		return OCIBundleConfig{}, "", errors.New("OCI root.path is required")
	}
	if !filepath.IsAbs(rootfsPath) {
		rootfsPath = filepath.Join(bundleDir, rootfsPath)
	}
	st, err := os.Stat(rootfsPath)
	if err != nil || !st.IsDir() {
		return OCIBundleConfig{}, "", fmt.Errorf("OCI rootfs %q does not exist or is not a directory", rootfsPath)
	}

	if mode == OCIProfileRootless {
		if cfg.Linux == nil {
			return OCIBundleConfig{}, "", errors.New("rootless profile requires linux user namespace configuration")
		}
		if cfg.Linux.Privileged {
			return OCIBundleConfig{}, "", errors.New("rootless profile forbids privileged execution")
		}
		if len(cfg.Linux.Devices) > 0 {
			return OCIBundleConfig{}, "", errors.New("rootless profile forbids raw host device passthrough")
		}
		hasUserNS := false
		for _, ns := range cfg.Linux.Namespaces {
			if ns.Type == "user" {
				hasUserNS = true
			}
		}
		if !hasUserNS || len(cfg.Linux.UIDMappings) == 0 || len(cfg.Linux.GIDMappings) == 0 {
			return OCIBundleConfig{}, "", errors.New("rootless profile requires user namespace with UID and GID mappings")
		}
	}

	sum := sha256.Sum256(raw)
	return cfg, "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Create validates the OCI bundle and prepares task state WITHOUT running the workload.
// Any validation or setup failure atomically removes partial state directories.
func (s *OCITaskService) Create(req CreateOCITaskRequest) (*OCITaskState, error) {
	if req.Namespace == "" {
		req.Namespace = "default"
	}
	if strings.TrimSpace(req.ID) == "" {
		return nil, errors.New("task ID is required")
	}
	if req.WorkloadClass == "" {
		req.WorkloadClass = "containerd"
	}
	if !slices.Contains(s.manifest.WorkloadsSupported, req.WorkloadClass) {
		return nil, fmt.Errorf("unsupported workload class %q", req.WorkloadClass)
	}

	taskDir := filepath.Join(s.stateDir, "tasks", req.Namespace, req.ID)
	cleanupOnErr := true
	if err := os.MkdirAll(taskDir, 0700); err != nil {
		return nil, err
	}
	defer func() {
		if cleanupOnErr {
			_ = os.RemoveAll(taskDir)
		}
	}()

	_, cfgDigest, err := LoadAndValidateOCIBundle(req.BundleDir, s.manifest.Mode)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Enforce per-job CI isolation: independent CI jobs cannot silently pool a per-job VM.
	if s.manifest.TrustDomain == TrustDomainPerJob {
		if req.TenantJobID == "" {
			return nil, errors.New("per-job trust domain requires explicit tenantJobID")
		}
		if s.activeJobID != "" && s.activeJobID != req.TenantJobID {
			return nil, fmt.Errorf("per-job VM already bound to job %q; refusing cross-job pooling for %q", s.activeJobID, req.TenantJobID)
		}
		s.activeJobID = req.TenantJobID
	}

	key := taskKey(req.Namespace, req.ID)
	if _, exists := s.tasks[key]; exists {
		return nil, fmt.Errorf("task %s already exists", key)
	}

	st := &OCITaskState{
		Namespace:           req.Namespace,
		ID:                  req.ID,
		BundleDir:           req.BundleDir,
		ConfigDigest:        cfgDigest,
		ShimProtocolVersion: s.manifest.ShimProtocolVersion,
		ShimAddress:         fmt.Sprintf("unix://%s/shim.sock", taskDir),
		TrustDomain:         s.manifest.TrustDomain,
		TenantJobID:         req.TenantJobID,
		WorkloadClass:       req.WorkloadClass,
		Mode:                s.manifest.Mode,
		Status:              OCITaskCreated,
		CreatedAt:           time.Now().UTC(),
	}
	s.tasks[key] = st
	if err := s.persistLocked(); err != nil {
		delete(s.tasks, key)
		return nil, err
	}
	cleanupOnErr = false
	cp := *st
	return &cp, nil
}

// Start begins executing a previously created OCI task.
func (s *OCITaskService) Start(ctx context.Context, namespace, id string) (*OCITaskState, error) {
	if namespace == "" {
		namespace = "default"
	}
	key := taskKey(namespace, id)

	s.mu.Lock()
	st, ok := s.tasks[key]
	if !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("task %s not found", key)
	}
	if st.Status != OCITaskCreated {
		s.mu.Unlock()
		return nil, fmt.Errorf("cannot start task %s in status %s", key, st.Status)
	}
	bundleDir := st.BundleDir
	s.mu.Unlock()

	cfg, _, err := LoadAndValidateOCIBundle(bundleDir, s.manifest.Mode)
	if err != nil {
		return nil, err
	}
	handle, err := s.backend.StartTask(ctx, namespace, id, cfg)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	now := time.Now().UTC()
	st.Status = OCITaskRunning
	st.PID = handle.PID()
	st.StartedAt = &now
	st.StartCount++
	done := make(chan struct{})
	s.handles[key] = handle
	s.doneChans[key] = done
	_ = s.persistLocked()
	cp := *st
	s.mu.Unlock()

	go s.watchHandle(key, handle, done)
	return &cp, nil
}

func (s *OCITaskService) watchHandle(key string, handle OCIProcessHandle, done chan struct{}) {
	defer close(done)
	code, sig := handle.Wait()
	s.mu.Lock()
	if st, ok := s.tasks[key]; ok {
		now := time.Now().UTC()
		st.Status = OCITaskStopped
		st.ExitCode = code
		st.Signal = sig
		st.ExitedAt = &now
		_ = s.persistLocked()
	}
	delete(s.handles, key)
	s.mu.Unlock()
}

// Exec executes an additional process inside a running task.
func (s *OCITaskService) Exec(ctx context.Context, namespace, id string, req OCIExecRequest) (OCIExecResult, error) {
	if namespace == "" {
		namespace = "default"
	}
	key := taskKey(namespace, id)
	s.mu.Lock()
	st, ok := s.tasks[key]
	if !ok {
		s.mu.Unlock()
		return OCIExecResult{}, fmt.Errorf("task %s not found", key)
	}
	if st.Status != OCITaskRunning {
		s.mu.Unlock()
		return OCIExecResult{}, fmt.Errorf("cannot exec in task %s with status %s", key, st.Status)
	}
	s.mu.Unlock()

	if len(req.Process.Args) == 0 {
		return OCIExecResult{}, errors.New("exec process.args cannot be empty")
	}
	return s.backend.ExecProcess(ctx, namespace, id, req.ExecID, req.Process)
}

// Kill delivers sig to a running task.
func (s *OCITaskService) Kill(namespace, id string, sig syscall.Signal) error {
	if namespace == "" {
		namespace = "default"
	}
	key := taskKey(namespace, id)
	s.mu.Lock()
	handle, ok := s.handles[key]
	st, exists := s.tasks[key]
	s.mu.Unlock()
	if !exists {
		return fmt.Errorf("task %s not found", key)
	}
	if !ok || st.Status != OCITaskRunning {
		return fmt.Errorf("task %s is not running", key)
	}
	return handle.Kill(sig)
}

// Wait blocks until task reaches OCITaskStopped.
func (s *OCITaskService) Wait(ctx context.Context, namespace, id string) (*OCITaskState, error) {
	if namespace == "" {
		namespace = "default"
	}
	key := taskKey(namespace, id)
	s.mu.Lock()
	st, ok := s.tasks[key]
	if !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("task %s not found", key)
	}
	if st.Status == OCITaskStopped {
		cp := *st
		s.mu.Unlock()
		return &cp, nil
	}
	done := s.doneChans[key]
	s.mu.Unlock()

	if done == nil {
		return nil, fmt.Errorf("task %s is not started (status %s)", key, st.Status)
	}
	select {
	case <-done:
		return s.State(namespace, id)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// State returns a snapshot of the task's current OCI state.
func (s *OCITaskService) State(namespace, id string) (*OCITaskState, error) {
	if namespace == "" {
		namespace = "default"
	}
	key := taskKey(namespace, id)
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.tasks[key]
	if !ok {
		return nil, fmt.Errorf("task %s not found", key)
	}
	cp := *st
	return &cp, nil
}

// Delete removes a created or stopped task (or kills first when force == true) and cleans up state.
func (s *OCITaskService) Delete(namespace, id string, force bool) error {
	if namespace == "" {
		namespace = "default"
	}
	key := taskKey(namespace, id)
	s.mu.Lock()
	st, ok := s.tasks[key]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("task %s not found", key)
	}
	handle := s.handles[key]
	done := s.doneChans[key]
	if st.Status == OCITaskRunning && !force {
		s.mu.Unlock()
		return fmt.Errorf("cannot delete running task %s without force", key)
	}
	s.mu.Unlock()

	if handle != nil {
		_ = handle.Kill(syscall.SIGKILL)
		if done != nil {
			<-done
		}
	}

	s.mu.Lock()
	delete(s.tasks, key)
	delete(s.handles, key)
	delete(s.doneChans, key)
	_ = os.RemoveAll(filepath.Join(s.stateDir, "tasks", namespace, id))
	err := s.persistLocked()
	s.mu.Unlock()
	return err
}

// List returns all tracked tasks sorted stably by namespace/id.
func (s *OCITaskService) List() []OCITaskState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]OCITaskState, 0, len(s.tasks))
	for _, st := range s.tasks {
		out = append(out, *st)
	}
	slices.SortFunc(out, func(a, b OCITaskState) int {
		return strings.Compare(taskKey(a.Namespace, a.ID), taskKey(b.Namespace, b.ID))
	})
	return out
}

func (s *OCITaskService) persistLocked() error {
	list := make([]*OCITaskState, 0, len(s.tasks))
	for _, st := range s.tasks {
		cp := *st
		list = append(list, &cp)
	}
	slices.SortFunc(list, func(a, b *OCITaskState) int {
		return strings.Compare(taskKey(a.Namespace, a.ID), taskKey(b.Namespace, b.ID))
	})
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", s.statePath, time.Now().UnixNano())
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, s.statePath)
}

func (s *OCITaskService) reconnectPersistedTasks() error {
	raw, err := os.ReadFile(s.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []*OCITaskState
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	for _, st := range list {
		if st.ShimProtocolVersion != s.manifest.ShimProtocolVersion {
			return fmt.Errorf("task %s/%s shim protocol %q incompatible with service protocol %q",
				st.Namespace, st.ID, st.ShimProtocolVersion, s.manifest.ShimProtocolVersion)
		}
		key := taskKey(st.Namespace, st.ID)
		s.tasks[key] = st
		if st.TrustDomain == TrustDomainPerJob && st.TenantJobID != "" {
			s.activeJobID = st.TenantJobID
		}
		if st.Status == OCITaskRunning {
			if handle, ok := s.backend.ReattachTask(st.Namespace, st.ID, st.PID); ok {
				done := make(chan struct{})
				s.handles[key] = handle
				s.doneChans[key] = done
				go s.watchHandle(key, handle, done)
			} else {
				now := time.Now().UTC()
				st.Status = OCITaskStopped
				st.ExitCode = 137
				st.ExitedAt = &now
			}
		}
	}
	return s.persistLocked()
}
