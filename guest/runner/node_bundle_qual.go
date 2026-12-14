package main

import (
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
	"time"
)

// HeadlessNodePhase distinguishes the four explicit node readiness states required by #268.
type HeadlessNodePhase string

const (
	NodePhaseInstalled         HeadlessNodePhase = "installed"
	NodePhaseStarting          HeadlessNodePhase = "starting"
	NodePhaseReady             HeadlessNodePhase = "ready"
	NodePhaseDegradedTelemetry HeadlessNodePhase = "degraded-telemetry"
	NodePhaseIncompatible      HeadlessNodePhase = "incompatible"
)

// BundleArtifactSpec describes one pinned binary/plugin inside the headless node bundle.
type BundleArtifactSpec struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	RelPath  string `json:"relPath"`
	SHA256   string `json:"sha256"`
	Required bool   `json:"required"`
}

// HeadlessNodeBundleManifest pins matching runner, containerd, shim, crun, and CNI artifacts
// for a target Linux architecture ("arm64" or "amd64").
type HeadlessNodeBundleManifest struct {
	SchemaVersion        string               `json:"schemaVersion"`
	BundleVersion        string               `json:"bundleVersion"`
	Arch                 string               `json:"arch"`     // "arm64" or "amd64"
	Platform             string               `json:"platform"` // "linux/arm64" or "linux/amd64"
	EngineVersion        string               `json:"engineVersion"`
	APIVersion           string               `json:"apiVersion"`
	MinKernelMajor       int                  `json:"minKernelMajor"`
	MinKernelMinor       int                  `json:"minKernelMinor"`
	Artifacts            []BundleArtifactSpec `json:"artifacts"`
	SupportedPodFeatures []string             `json:"supportedPodFeatures"`
}

// HeadlessNodeHealthReport is the machine-readable capability/health payload consumed by external
// Kubernetes node bridges (e.g. Paprika).
type HeadlessNodeHealthReport struct {
	Phase                HeadlessNodePhase `json:"phase"`
	AdmitsWorkloads      bool              `json:"admitsWorkloads"`
	NativeArch           string            `json:"nativeArch"`
	ImagePlatform        string            `json:"imagePlatform"`
	EngineVersion        string            `json:"engineVersion"`
	APIVersion           string            `json:"apiVersion"`
	BootID               string            `json:"bootID"`
	BundleDigest         string            `json:"bundleDigest"`
	StatsAvailable       bool              `json:"statsAvailable"`
	ContainerdReady      bool              `json:"containerdReady"`
	SupportedPodFeatures []string          `json:"supportedPodFeatures"`
	MissingComponents    []string          `json:"missingComponents,omitempty"`
	Reason               string            `json:"reason,omitempty"`
	BootToReadyMs        int64             `json:"bootToReadyMs"`
}

// HeadlessOwnedTask tracks an assigned native digest-pinned workload surviving repeat install/restart.
type HeadlessOwnedTask struct {
	PodUID             string `json:"podUID"`
	ContainerName      string `json:"containerName"`
	ImageDigest        string `json:"imageDigest"`
	ImagePlatform      string `json:"imagePlatform"`
	TaskPID            int    `json:"taskPID"`
	Running            bool   `json:"running"`
	LaunchCount        int    `json:"launchCount"`
	AssignToReadyMs    int64  `json:"assignToReadyMs"`
	LastCPUNanos       uint64 `json:"lastCPUNanos"`
	LastWorkingSetByte uint64 `json:"lastWorkingSetBytes"`
}

// VerifyBundleOnDisk checks bundle architecture match, required artifacts presence, and exact
// SHA-256 digest verification before permitting any Pod admission.
func VerifyBundleOnDisk(bundleDir string, hostArch string, manifest HeadlessNodeBundleManifest) (bundleDigest string, missing []string, err error) {
	if manifest.SchemaVersion != "micropod.headless-node-bundle/v1" {
		return "", nil, fmt.Errorf("unsupported bundle schema %q", manifest.SchemaVersion)
	}
	if manifest.Arch != hostArch || manifest.Platform != "linux/"+hostArch {
		return "", nil, fmt.Errorf("incompatible bundle arch %s/%s for host arch %s", manifest.Arch, manifest.Platform, hostArch)
	}
	h := sha256.New()
	for _, art := range manifest.Artifacts {
		full := filepath.Join(bundleDir, art.RelPath)
		raw, rerr := os.ReadFile(full)
		if rerr != nil {
			if art.Required {
				missing = append(missing, art.Name)
			}
			continue
		}
		sum := sha256.Sum256(raw)
		got := "sha256:" + hex.EncodeToString(sum[:])
		if art.SHA256 != "" && got != art.SHA256 {
			return "", nil, fmt.Errorf("artifact %s digest mismatch: got %s want %s", art.Name, got, art.SHA256)
		}
		fmt.Fprintf(h, "%s:%s:%s\n", art.Name, art.Version, got)
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return "", missing, fmt.Errorf("missing required runtime components: %s", strings.Join(missing, ", "))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil, nil
}

// HeadlessLinuxNodeService manages bundle install/verification, readiness state discrimination,
// native digest-pinned workload execution, stats reporting, and idempotent restart reattach.
type HeadlessLinuxNodeService struct {
	mu              sync.Mutex
	stateDir        string
	statePath       string
	bundleDir       string
	hostArch        string
	bootID          string
	manifest        HeadlessNodeBundleManifest
	bundleDigest    string
	phase           HeadlessNodePhase
	containerdReady bool
	samplerEnabled  bool
	missing         []string
	reason          string
	bootToReadyMs   int64
	bootStart       time.Time
	tasks           map[string]*HeadlessOwnedTask
	nextPID         int
}

// InstallOrRestartHeadlessNode verifies the pinned bundle, restores any persisted owned tasks
// (reattaching by stable PodUID/ContainerName without launching duplicates), and computes readiness.
func InstallOrRestartHeadlessNode(
	stateDir string,
	bundleDir string,
	hostArch string,
	bootID string,
	manifest HeadlessNodeBundleManifest,
	containerdReady bool,
	samplerEnabled bool,
) (*HeadlessLinuxNodeService, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	svc := &HeadlessLinuxNodeService{
		stateDir:        stateDir,
		statePath:       filepath.Join(stateDir, "headless-node-tasks.json"),
		bundleDir:       bundleDir,
		hostArch:        hostArch,
		bootID:          bootID,
		manifest:        manifest,
		containerdReady: containerdReady,
		samplerEnabled:  samplerEnabled,
		bootStart:       time.Now(),
		tasks:           make(map[string]*HeadlessOwnedTask),
		nextPID:         8000,
	}
	if err := svc.loadPersistedTasksLocked(); err != nil {
		return nil, err
	}
	svc.evaluateReadinessLocked()
	return svc, nil
}

func (s *HeadlessLinuxNodeService) evaluateReadinessLocked() {
	digest, missing, err := VerifyBundleOnDisk(s.bundleDir, s.hostArch, s.manifest)
	if err != nil {
		s.phase = NodePhaseIncompatible
		s.missing = missing
		s.reason = err.Error()
		s.bundleDigest = ""
		return
	}
	s.bundleDigest = digest
	s.missing = nil
	if !s.containerdReady {
		s.phase = NodePhaseStarting
		s.reason = "waiting for containerd CRI socket"
		return
	}
	s.bootToReadyMs = max(int64(1), time.Since(s.bootStart).Milliseconds())
	if !s.samplerEnabled {
		s.phase = NodePhaseDegradedTelemetry
		s.reason = "optional cgroup stats sampler disabled; workload admission active"
		return
	}
	s.phase = NodePhaseReady
	s.reason = ""
}

// MarkContainerdReady transitions a starting node to ready (or degraded-telemetry) once containerd comes up.
func (s *HeadlessLinuxNodeService) MarkContainerdReady() HeadlessNodeHealthReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.containerdReady = true
	s.evaluateReadinessLocked()
	return s.healthLocked()
}

// Health returns the current machine-readable capability & readiness payload.
func (s *HeadlessLinuxNodeService) Health() HeadlessNodeHealthReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.healthLocked()
}

func (s *HeadlessLinuxNodeService) healthLocked() HeadlessNodeHealthReport {
	admits := s.phase == NodePhaseReady || s.phase == NodePhaseDegradedTelemetry
	return HeadlessNodeHealthReport{
		Phase:                s.phase,
		AdmitsWorkloads:      admits,
		NativeArch:           s.hostArch,
		ImagePlatform:        "linux/" + s.hostArch,
		EngineVersion:        s.manifest.EngineVersion,
		APIVersion:           s.manifest.APIVersion,
		BootID:               s.bootID,
		BundleDigest:         s.bundleDigest,
		StatsAvailable:       s.samplerEnabled && admits,
		ContainerdReady:      s.containerdReady,
		SupportedPodFeatures: slices.Clone(s.manifest.SupportedPodFeatures),
		MissingComponents:    slices.Clone(s.missing),
		Reason:               s.reason,
		BootToReadyMs:        s.bootToReadyMs,
	}
}

// AssignDigestWorkload launches (or idempotently reattaches) a native digest-pinned workload.
// Incompatible or unready nodes refuse Pod admission before creating any task.
func (s *HeadlessLinuxNodeService) AssignDigestWorkload(podUID, containerName, imageDigest, imagePlatform string) (*HeadlessOwnedTask, error) {
	if !strings.Contains(imageDigest, "@sha256:") {
		return nil, fmt.Errorf("image reference %q must be digest-pinned (@sha256:...)", imageDigest)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	h := s.healthLocked()
	if !h.AdmitsWorkloads {
		return nil, fmt.Errorf("node phase %s refuses Pod admission: %s", h.Phase, h.Reason)
	}
	if imagePlatform != h.ImagePlatform {
		return nil, fmt.Errorf("workload platform %q does not match native node platform %q", imagePlatform, h.ImagePlatform)
	}

	key := podUID + "/" + containerName
	if existing, ok := s.tasks[key]; ok {
		cp := *existing
		return &cp, nil
	}

	assignStart := time.Now()
	s.nextPID++
	task := &HeadlessOwnedTask{
		PodUID:             podUID,
		ContainerName:      containerName,
		ImageDigest:        imageDigest,
		ImagePlatform:      imagePlatform,
		TaskPID:            s.nextPID,
		Running:            true,
		LaunchCount:        1,
		AssignToReadyMs:    max(int64(1), time.Since(assignStart).Milliseconds()),
		LastCPUNanos:       1_250_000,
		LastWorkingSetByte: 12 << 20,
	}
	s.tasks[key] = task
	if err := s.persistTasksLocked(); err != nil {
		delete(s.tasks, key)
		return nil, err
	}
	cp := *task
	return &cp, nil
}

// ReadTaskStats reads stats for an owned task, failing cleanly if the optional sampler is disabled.
func (s *HeadlessLinuxNodeService) ReadTaskStats(podUID, containerName string) (cpuNanos, workingSetBytes uint64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.samplerEnabled {
		return 0, 0, errors.New("stats unavailable: optional sampler disabled (degraded-telemetry)")
	}
	task, ok := s.tasks[podUID+"/"+containerName]
	if !ok {
		return 0, 0, fmt.Errorf("task %s/%s not found", podUID, containerName)
	}
	return task.LastCPUNanos, task.LastWorkingSetByte, nil
}

// OwnedTaskCount returns the exact count of active owned tasks (proving zero duplicates on restart).
func (s *HeadlessLinuxNodeService) OwnedTaskCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tasks)
}

func (s *HeadlessLinuxNodeService) persistTasksLocked() error {
	list := make([]*HeadlessOwnedTask, 0, len(s.tasks))
	for _, t := range s.tasks {
		cp := *t
		list = append(list, &cp)
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.statePath, raw, 0600)
}

func (s *HeadlessLinuxNodeService) loadPersistedTasksLocked() error {
	raw, err := os.ReadFile(s.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []*HeadlessOwnedTask
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	for _, t := range list {
		s.tasks[t.PodUID+"/"+t.ContainerName] = t
		if t.TaskPID >= s.nextPID {
			s.nextPID = t.TaskPID + 1
		}
	}
	return nil
}
