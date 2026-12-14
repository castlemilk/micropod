package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
)

// WorkerFaultKind enumerates the four required fault-injection failure modes from #208.
type WorkerFaultKind string

const (
	WorkerFaultNone               WorkerFaultKind = ""
	WorkerFaultCancel             WorkerFaultKind = "cancel"
	WorkerFaultGuestCrash         WorkerFaultKind = "guest-crash"
	WorkerFaultHostServiceRestart WorkerFaultKind = "host-service-restart"
	WorkerFaultDiskFull           WorkerFaultKind = "disk-full"
)

// BuildKitWorkerCapability lists worker capabilities explicitly (never fabricated or approximated).
type BuildKitWorkerCapability string

const (
	WorkerCapContainerdSnapshotter BuildKitWorkerCapability = "containerd-snapshotter"
	WorkerCapRuncExecutor          BuildKitWorkerCapability = "runc-executor"
	WorkerCapCacheMount            BuildKitWorkerCapability = "cache-mount"
	WorkerCapSecretMount           BuildKitWorkerCapability = "secret-mount"
	WorkerCapMultiPlatformEmul     BuildKitWorkerCapability = "multi-platform-binfmt"
	WorkerCapPrivilegedEntitlement BuildKitWorkerCapability = "entitlement-security-insecure"
)

// WorkerCompatibilityWindow defines the pinned BuildKit & Go interface version window plus fallback.
type WorkerCompatibilityWindow struct {
	PinnedBuildKitMinor string                     `json:"pinnedBuildKitMinor"` // e.g. "0.21"
	MinSupportedMinor   int                        `json:"minSupportedMinor"`
	MaxSupportedMinor   int                        `json:"maxSupportedMinor"`
	UpstreamFallbackID  string                     `json:"upstreamFallbackID"`
	AdvertisedCaps      []BuildKitWorkerCapability `json:"advertisedCaps"`
}

// ValidateVersion checks whether a candidate BuildKit minor version (e.g. "0.21.1") fits the window.
func (w WorkerCompatibilityWindow) ValidateVersion(version string) error {
	clean := strings.TrimPrefix(strings.TrimSpace(version), "v")
	parts := strings.Split(clean, ".")
	if len(parts) < 2 {
		return fmt.Errorf("invalid BuildKit version %q", version)
	}
	var major, minor int
	if _, err := fmt.Sscanf(parts[0]+"."+parts[1], "%d.%d", &major, &minor); err != nil {
		return fmt.Errorf("parse BuildKit version %q: %w", version, err)
	}
	if major != 0 || minor < w.MinSupportedMinor || minor > w.MaxSupportedMinor {
		return fmt.Errorf("BuildKit %q outside pinned compatibility window 0.%d..0.%d (fallback: %s)",
			version, w.MinSupportedMinor, w.MaxSupportedMinor, w.UpstreamFallbackID)
	}
	return nil
}

// RequireCapability verifies an explicitly advertised worker capability (never silently approximating).
func (w WorkerCompatibilityWindow) RequireCapability(cap BuildKitWorkerCapability) error {
	if !slices.Contains(w.AdvertisedCaps, cap) {
		return fmt.Errorf("worker capability %q is not advertised or supported", cap)
	}
	return nil
}

// BuildKitRunSpec captures runtime-equivalence fields for BuildKit RUN and Exec steps.
type BuildKitRunSpec struct {
	User           string            `json:"user"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	Mounts         []string          `json:"mounts"` // e.g. "type=cache,target=/root/.cache", "type=bind,ro"
	NetworkMode    string            `json:"networkMode"`
	ReadOnlyRootfs bool              `json:"readOnlyRootfs"`
	TTY            bool              `json:"tty"`
	MemoryLimitMB  int               `json:"memoryLimitMB"`
	SeccompProfile string            `json:"seccompProfile"`
	Command        []string          `json:"command"`
	ExpectedExit   int               `json:"expectedExit"`
}

// Validate checks that RUN/Exec specifications preserve required runtime-equivalence invariants.
func (r BuildKitRunSpec) Validate() error {
	if len(r.Command) == 0 {
		return errors.New("RUN/Exec command cannot be empty")
	}
	if r.Cwd == "" || !strings.HasPrefix(r.Cwd, "/") {
		return fmt.Errorf("RUN/Exec cwd %q must be absolute", r.Cwd)
	}
	if r.NetworkMode == "" {
		return errors.New("RUN/Exec networkMode must be explicit")
	}
	return nil
}

// WorkerSnapshotStore is a single authoritative snapshot/lease/content manager proving
// transactional commit, diff, cache import/export, and leak-free fault cleanup.
type WorkerSnapshotStore struct {
	mu               sync.Mutex
	leases           map[string]string // leaseID -> owner
	mutableRefs      map[string]*mutableSnapshot
	published        map[string]ImmutableSnapshot
	activeProcesses  map[string]string
	activeNetAllocs  map[string]string
	cacheExports     map[string]string // cacheKey -> immutable digest
	diskFullInjected bool
}

type mutableSnapshot struct {
	RefID     string
	LeaseID   string
	ParentID  string
	Files     map[string][]byte
	Committed bool
}

// ImmutableSnapshot is a verified, content-addressed committed snapshot safe for cache reuse.
type ImmutableSnapshot struct {
	Digest   string            `json:"digest"`
	ParentID string            `json:"parentID,omitempty"`
	Files    map[string]string `json:"files"` // path -> sha256
}

// WorkerResourceAudit reports live mutable refs, leases, processes, and networks after operations.
type WorkerResourceAudit struct {
	ActiveMutableRefs int
	ActiveLeases      int
	ActiveProcesses   int
	ActiveNetAllocs   int
	PublishedCount    int
}

// NewWorkerSnapshotStore creates an authoritative single-database snapshot/lease store.
func NewWorkerSnapshotStore() *WorkerSnapshotStore {
	return &WorkerSnapshotStore{
		leases:          make(map[string]string),
		mutableRefs:     make(map[string]*mutableSnapshot),
		published:       make(map[string]ImmutableSnapshot),
		activeProcesses: make(map[string]string),
		activeNetAllocs: make(map[string]string),
		cacheExports:    make(map[string]string),
	}
}

// ExecuteStepAndCommit runs a full Prepare -> Mutate/RUN -> Commit/Diff -> Optional Cache Export
// cycle under a lease, injecting optional faults to verify zero leaks and zero partial publications.
func (s *WorkerSnapshotStore) ExecuteStepAndCommit(
	leaseID string,
	refID string,
	parentDigest string,
	runSpec BuildKitRunSpec,
	mutations map[string][]byte,
	exportCacheKey string,
	fault WorkerFaultKind,
) (ImmutableSnapshot, int, error) {
	if err := runSpec.Validate(); err != nil {
		return ImmutableSnapshot{}, 1, err
	}

	s.mu.Lock()
	s.leases[leaseID] = refID
	snap := &mutableSnapshot{
		RefID:    refID,
		LeaseID:  leaseID,
		ParentID: parentDigest,
		Files:    make(map[string][]byte),
	}
	if parent, ok := s.published[parentDigest]; ok {
		for k, v := range parent.Files {
			snap.Files[k] = []byte(v)
		}
	}
	s.mutableRefs[refID] = snap
	s.activeProcesses["proc-"+refID] = leaseID
	s.activeNetAllocs["net-"+refID] = leaseID
	s.mu.Unlock()

	cleanup := func() {
		s.mu.Lock()
		delete(s.activeProcesses, "proc-"+refID)
		delete(s.activeNetAllocs, "net-"+refID)
		delete(s.mutableRefs, refID)
		delete(s.leases, leaseID)
		s.mu.Unlock()
	}
	defer cleanup()

	// Apply mutations and inject execution/commit faults before any immutable publication!
	for path, content := range mutations {
		if fault == WorkerFaultCancel {
			return ImmutableSnapshot{}, 130, errors.New("step cancelled during snapshot mutation")
		}
		if fault == WorkerFaultGuestCrash {
			return ImmutableSnapshot{}, 137, errors.New("guest VM crashed during RUN execution")
		}
		if fault == WorkerFaultDiskFull {
			return ImmutableSnapshot{}, 1, errors.New("ENOSPC: disk full while mutating snapshot")
		}
		snap.Files[path] = slices.Clone(content)
	}

	if runSpec.ExpectedExit != 0 {
		return ImmutableSnapshot{}, runSpec.ExpectedExit, fmt.Errorf("RUN exited %d", runSpec.ExpectedExit)
	}
	if fault == WorkerFaultHostServiceRestart {
		return ImmutableSnapshot{}, 1, errors.New("host service restarted before snapshot commit")
	}

	// Deterministic content-addressed commit & diff.
	fileHashes := make(map[string]string, len(snap.Files))
	keys := make([]string, 0, len(snap.Files))
	for k := range snap.Files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	fmt.Fprintf(h, "parent=%s\nuser=%s\ncwd=%s\n", parentDigest, runSpec.User, runSpec.Cwd)
	for _, k := range keys {
		fh := sha256.Sum256(snap.Files[k])
		fhHex := hex.EncodeToString(fh[:])
		fileHashes[k] = fhHex
		fmt.Fprintf(h, "%s:%s\n", k, fhHex)
	}
	digest := "sha256:" + hex.EncodeToString(h.Sum(nil))
	imm := ImmutableSnapshot{
		Digest:   digest,
		ParentID: parentDigest,
		Files:    fileHashes,
	}

	s.mu.Lock()
	snap.Committed = true
	s.published[digest] = imm
	if exportCacheKey != "" {
		s.cacheExports[exportCacheKey] = digest
	}
	s.mu.Unlock()
	return imm, 0, nil
}

// ImportCache retrieves a previously exported immutable snapshot digest.
func (s *WorkerSnapshotStore) ImportCache(cacheKey string) (ImmutableSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	digest, ok := s.cacheExports[cacheKey]
	if !ok {
		return ImmutableSnapshot{}, false
	}
	imm, ok := s.published[digest]
	return imm, ok
}

// Audit inspects all live mutable references, leases, processes, and networks.
func (s *WorkerSnapshotStore) Audit() WorkerResourceAudit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return WorkerResourceAudit{
		ActiveMutableRefs: len(s.mutableRefs),
		ActiveLeases:      len(s.leases),
		ActiveProcesses:   len(s.activeProcesses),
		ActiveNetAllocs:   len(s.activeNetAllocs),
		PublishedCount:    len(s.published),
	}
}

// ScenarioCostSamples holds paired latency/cost samples (ms) for one controlled scenario.
type ScenarioCostSamples struct {
	Scenario         string    `json:"scenario"` // cold, no-change, incremental, concurrent, post-burst-idle
	UpstreamSamples  []float64 `json:"upstreamSamples"`
	CandidateSamples []float64 `json:"candidateSamples"`
}

// ScenarioPairedSummary reports paired mean delta and 95% confidence interval (t-approx 1.96).
type ScenarioPairedSummary struct {
	Scenario       string  `json:"scenario"`
	UpstreamMean   float64 `json:"upstreamMean"`
	CandidateMean  float64 `json:"candidateMean"`
	MeanDeltaMs    float64 `json:"meanDeltaMs"`    // candidate - upstream (negative = faster)
	CI95HalfWidth  float64 `json:"ci95HalfWidth"`  // 95% CI half-width around MeanDeltaMs
	RelImprovement float64 `json:"relImprovement"` // (upstream - candidate) / upstream
	StatSignifGain bool    `json:"statSignifGain"` // true iff upper CI bound < 0
}

// WorkerADRDecision captures the evidence-driven ADR outcome required by #208.
type WorkerADRDecision struct {
	UpstreamVersion    string                  `json:"upstreamVersion"`
	CandidateVersion   string                  `json:"candidateVersion"`
	IsolationPreserved bool                    `json:"isolationPreserved"`
	MinGainThreshold   float64                 `json:"minGainThreshold"`
	Scenarios          []ScenarioPairedSummary `json:"scenarios"`
	Decision           string                  `json:"decision"` // "retain-upstream" or "adopt-candidate"
	Rationale          string                  `json:"rationale"`
}

// EvaluateWorkerPairedComparison computes paired 95% CIs across all five required scenarios and
// defaults to retaining upstream BuildKit execution whenever benefit is absent or below threshold.
func EvaluateWorkerPairedComparison(
	upstreamVersion, candidateVersion string,
	isolationPreserved bool,
	minGainThreshold float64,
	inputs []ScenarioCostSamples,
) (WorkerADRDecision, error) {
	required := map[string]bool{
		"cold": false, "no-change": false, "incremental": false, "concurrent": false, "post-burst-idle": false,
	}
	summaries := make([]ScenarioPairedSummary, 0, len(inputs))
	significantWins := 0
	anyRegression := false

	for _, sc := range inputs {
		if len(sc.UpstreamSamples) < 2 || len(sc.UpstreamSamples) != len(sc.CandidateSamples) {
			return WorkerADRDecision{}, fmt.Errorf("scenario %q requires >=2 matched paired samples", sc.Scenario)
		}
		if _, ok := required[sc.Scenario]; ok {
			required[sc.Scenario] = true
		}
		n := float64(len(sc.UpstreamSamples))
		var sumU, sumC, sumD float64
		diffs := make([]float64, len(sc.UpstreamSamples))
		for i := range sc.UpstreamSamples {
			u := sc.UpstreamSamples[i]
			c := sc.CandidateSamples[i]
			d := c - u
			diffs[i] = d
			sumU += u
			sumC += c
			sumD += d
		}
		meanU := sumU / n
		meanC := sumC / n
		meanD := sumD / n

		var varSum float64
		for _, d := range diffs {
			delta := d - meanD
			varSum += delta * delta
		}
		stdErr := math.Sqrt((varSum / (n - 1)) / n)
		ci95 := 1.96 * stdErr

		relImp := 0.0
		if meanU > 0 {
			relImp = (meanU - meanC) / meanU
		}
		sigGain := (meanD+ci95) < 0 && relImp >= minGainThreshold
		if sigGain {
			significantWins++
		}
		if (meanD - ci95) > 0 {
			anyRegression = true
		}

		summaries = append(summaries, ScenarioPairedSummary{
			Scenario:       sc.Scenario,
			UpstreamMean:   meanU,
			CandidateMean:  meanC,
			MeanDeltaMs:    meanD,
			CI95HalfWidth:  ci95,
			RelImprovement: relImp,
			StatSignifGain: sigGain,
		})
	}

	for name, seen := range required {
		if !seen {
			return WorkerADRDecision{}, fmt.Errorf("missing required comparison scenario %q", name)
		}
	}

	decision := "retain-upstream"
	rationale := "candidate did not achieve statistically significant gain above threshold without regressions; retain upstream BuildKit worker/executor"
	if isolationPreserved && !anyRegression && significantWins >= 3 {
		decision = "adopt-candidate"
		rationale = fmt.Sprintf("candidate beat upstream across %d/5 scenarios above %.1f%% threshold with zero regressions and preserved isolation", significantWins, minGainThreshold*100)
	}
	return WorkerADRDecision{
		UpstreamVersion:    upstreamVersion,
		CandidateVersion:   candidateVersion,
		IsolationPreserved: isolationPreserved,
		MinGainThreshold:   minGainThreshold,
		Scenarios:          summaries,
		Decision:           decision,
		Rationale:          rationale,
	}, nil
}
