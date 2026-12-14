package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// =============================================================================
// #233 — Container Link Driver Qualification (bridge / macvlan / ipvlan / netkit)
// =============================================================================

// LinkDriverKind identifies the Linux container link mechanism under test.
type LinkDriverKind string

const (
	LinkDriverBridge   LinkDriverKind = "bridge"
	LinkDriverMacvlan  LinkDriverKind = "macvlan"
	LinkDriverIPvlanL2 LinkDriverKind = "ipvlan-l2"
	LinkDriverIPvlanL3 LinkDriverKind = "ipvlan-l3"
	LinkDriverNetkit   LinkDriverKind = "netkit"
)

// LinkNamespaceObservation records the actual resolved link kind, route, policy,
// and offloads inspected inside the host/root and container namespaces.
type LinkNamespaceObservation struct {
	Namespace      string
	LinkKind       LinkDriverKind
	ParentDevice   string
	RouteMode      string
	Policy         string
	Offloads       []string
	NetkitKernelOK bool
	BPFAttachOK    bool
}

// LinkFunctionalChecks captures required functional verification for #233.
type LinkFunctionalChecks struct {
	HostReachable       bool
	SiblingCommunicates bool
	TenantIsolated      bool
	PortAllocClean      bool
	TeardownClean       bool
}

// LinkPerfSample records paired performance measurements under the #227 protocol.
type LinkPerfSample struct {
	Driver               LinkDriverKind
	KernelRelease        string
	PacketRateKpps       float64
	CPUPerGiBMillis      float64
	IRQCount             uint64
	PacketDrops          uint64
	MixedThroughputMiBps float64
	SiblingBulkMiBps     float64
	Churn32x8Seconds     float64
	DNS1ClientP50Micros  float64
	DNS32ClientP95Micros float64
	QuietHTTPP50Micros   float64
	FreshP95Ms           float64
	FreshLosses          int
	BulkReopens          int
}

// LinkComparisonVerdict summarizes the decision for a candidate link driver
// compared against a same-kernel control.
type LinkComparisonVerdict struct {
	Control           LinkDriverKind
	Candidate         LinkDriverKind
	Outcome           string // "advance", "retain-control", "inapplicable", "failed-gate"
	ThroughputRatio   float64
	ChurnSpeedupRatio float64
	SiblingBulkRatio  float64
	Reasons           []string
}

const (
	// Shared #227 admission gate ceiling for published TCP fresh-request p95 latency.
	SharedProtocolMaxFreshP95Ms = 75.0
)

// EvaluateLinkDriverComparison verifies #233 functional checks, same-kernel matching,
// applicability (e.g. kernel netkit/BPF support), and #227 admission gates before
// scoring a candidate link driver against its same-kernel control.
func EvaluateLinkDriverComparison(
	controlObs LinkNamespaceObservation,
	candidateObs LinkNamespaceObservation,
	candidateChecks LinkFunctionalChecks,
	control LinkPerfSample,
	candidate LinkPerfSample,
) LinkComparisonVerdict {
	verdict := LinkComparisonVerdict{
		Control:   control.Driver,
		Candidate: candidate.Driver,
	}

	// Same-kernel requirement (#233): never compare across mismatched kernels.
	if control.KernelRelease == "" || control.KernelRelease != candidate.KernelRelease {
		verdict.Outcome = "failed-gate"
		verdict.Reasons = append(verdict.Reasons, fmt.Sprintf(
			"kernel mismatch: control=%q candidate=%q", control.KernelRelease, candidate.KernelRelease))
		return verdict
	}

	// Explicit applicability check for netkit + BPF peer redirect.
	if candidate.Driver == LinkDriverNetkit && (!candidateObs.NetkitKernelOK || !candidateObs.BPFAttachOK) {
		verdict.Outcome = "inapplicable"
		verdict.Reasons = append(verdict.Reasons, "netkit/BPF peer redirect unavailable in current kernel or privilege domain")
		return verdict
	}

	// Functional verification (#233 acceptance).
	if !candidateChecks.HostReachable {
		verdict.Reasons = append(verdict.Reasons, "host reachability failed (e.g. macvlan without parent shim)")
	}
	if !candidateChecks.SiblingCommunicates {
		verdict.Reasons = append(verdict.Reasons, "sibling communication failed")
	}
	if !candidateChecks.TenantIsolated {
		verdict.Reasons = append(verdict.Reasons, "tenant isolation check failed")
	}
	if !candidateChecks.PortAllocClean || !candidateChecks.TeardownClean {
		verdict.Reasons = append(verdict.Reasons, "port allocation or link teardown leaked state")
	}
	if len(verdict.Reasons) > 0 {
		verdict.Outcome = "failed-gate"
		return verdict
	}

	// Shared #227 admission gate: zero fresh losses, zero bulk reopens, fresh p95 <= 75 ms.
	if candidate.FreshLosses > 0 || candidate.BulkReopens > 0 {
		verdict.Outcome = "failed-gate"
		verdict.Reasons = append(verdict.Reasons, fmt.Sprintf(
			"reliability gate violated: fresh_losses=%d bulk_reopens=%d", candidate.FreshLosses, candidate.BulkReopens))
		return verdict
	}
	if candidate.FreshP95Ms > SharedProtocolMaxFreshP95Ms {
		verdict.Outcome = "failed-gate"
		verdict.Reasons = append(verdict.Reasons, fmt.Sprintf(
			"fresh p95 %.2fms exceeds #227 ceiling %.2fms", candidate.FreshP95Ms, SharedProtocolMaxFreshP95Ms))
		return verdict
	}

	if control.MixedThroughputMiBps > 0 {
		verdict.ThroughputRatio = candidate.MixedThroughputMiBps / control.MixedThroughputMiBps
	}
	if candidate.Churn32x8Seconds > 0 && control.Churn32x8Seconds > 0 {
		verdict.ChurnSpeedupRatio = control.Churn32x8Seconds / candidate.Churn32x8Seconds
	}
	if control.SiblingBulkMiBps > 0 {
		verdict.SiblingBulkRatio = candidate.SiblingBulkMiBps / control.SiblingBulkMiBps
	}

	improvedChurn := verdict.ChurnSpeedupRatio >= 1.03
	improvedSibling := verdict.SiblingBulkRatio >= 1.03
	improvedMixed := verdict.ThroughputRatio >= 1.02
	regressedMixed := verdict.ThroughputRatio > 0 && verdict.ThroughputRatio < 0.98

	if !regressedMixed && (improvedMixed || improvedChurn || improvedSibling) {
		verdict.Outcome = "advance"
		verdict.Reasons = append(verdict.Reasons, fmt.Sprintf(
			"%s passed all functional/#227 gates (mixed=%.3fx churn=%.3fx sibling=%.3fx)",
			candidate.Driver, verdict.ThroughputRatio, verdict.ChurnSpeedupRatio, verdict.SiblingBulkRatio))
		return verdict
	}

	verdict.Outcome = "retain-control"
	verdict.Reasons = append(verdict.Reasons, fmt.Sprintf(
		"%s did not beat %s beyond tolerance (mixed=%.3fx churn=%.3fx sibling=%.3fx)",
		candidate.Driver, control.Driver, verdict.ThroughputRatio, verdict.ChurnSpeedupRatio, verdict.SiblingBulkRatio))
	return verdict
}

// =============================================================================
// #235 — Reproducible ARM64 Kernel Compiler & Profile-Guided Build Matrix
// =============================================================================

// KernelVariantKind identifies independent kernel compiler/PGO build variants.
type KernelVariantKind string

const (
	KernelVariantControl   KernelVariantKind = "control"
	KernelVariantThinLTO   KernelVariantKind = "thinlto"
	KernelVariantAutoFDO   KernelVariantKind = "autofdo"
	KernelVariantPropeller KernelVariantKind = "propeller"
)

// KernelMitigationInventory tracks security mitigations that must NOT regress
// across compiler or profile-guided build variants (#235).
type KernelMitigationInventory struct {
	KPTI                 bool
	KASLR                bool
	StackProtectorStrong bool
	StrictKernelRWX      bool
	SpectreBHB           bool
}

// KernelBuildArtifact captures provenance, build reproducibility, and mitigation
// state for a single ARM64 kernel variant.
type KernelBuildArtifact struct {
	Variant              KernelVariantKind
	KernelRelease        string
	ImageSHA256          string
	ConfigSHA256         string
	CompilerIdentity     string
	LinkerIdentity       string
	BootArgs             string
	TrainingProfileRef   string
	PMUHardwareAvailable bool
	BuildDurationSec     float64
	ArtifactBytes        int64
	Mitigations          KernelMitigationInventory
	FunctionalChecks     KernelFunctionalChecks
	BootReadySec         float64
	MixedThroughputMiBps float64
	FreshP95Ms           float64
	CPUPerGiBMillis      float64
	FreshLosses          int
	BulkReopens          int
}

// KernelFunctionalChecks lists the required smoke/qualification gates that must
// pass before comparing startup or throughput (#235 acceptance).
type KernelFunctionalChecks struct {
	BootOK       bool
	OCILaunchOK  bool
	NetworkingOK bool
	CgroupsOK    bool
	StorageOK    bool
	RecoveryOK   bool
}

// KernelVariantVerdict reports qualification outcome for a kernel build variant.
type KernelVariantVerdict struct {
	Variant         KernelVariantKind
	Outcome         string // "advance", "retain-control", "profile-unavailable", "mitigation-regressed", "failed-gate"
	ThroughputRatio float64
	BootRatio       float64
	CPURatio        float64
	Reasons         []string
}

// EvaluateKernelBuildVariant validates #235 acceptance gates:
//  1. Explicit unavailable PMU profile recording for AutoFDO/Propeller on
//     virtualized Apple Silicon guests without hardware LBR/SPE/BRBE.
//  2. Strict retention of every kernel security mitigation from the control.
//  3. Complete functional qualification (boot, OCI, net, cgroups, storage, recovery).
//  4. #227 reliability & latency gates plus throughput/CPU/boot comparison.
func EvaluateKernelBuildVariant(control, candidate KernelBuildArtifact) KernelVariantVerdict {
	v := KernelVariantVerdict{Variant: candidate.Variant}

	// Profile-guided variants require real hardware PMU profile collection.
	if candidate.Variant == KernelVariantAutoFDO || candidate.Variant == KernelVariantPropeller {
		if !candidate.PMUHardwareAvailable || strings.TrimSpace(candidate.TrainingProfileRef) == "" {
			v.Outcome = "profile-unavailable"
			v.Reasons = append(v.Reasons, fmt.Sprintf(
				"%s requires hardware PMU branch/SPE profile sampling unavailable in virtualized ARM64 guest",
				candidate.Variant))
			return v
		}
	}

	// Mitigation retention check — never confound compiler gains with dropped protections.
	var dropped []string
	if control.Mitigations.KPTI && !candidate.Mitigations.KPTI {
		dropped = append(dropped, "KPTI")
	}
	if control.Mitigations.KASLR && !candidate.Mitigations.KASLR {
		dropped = append(dropped, "KASLR")
	}
	if control.Mitigations.StackProtectorStrong && !candidate.Mitigations.StackProtectorStrong {
		dropped = append(dropped, "STACKPROTECTOR_STRONG")
	}
	if control.Mitigations.StrictKernelRWX && !candidate.Mitigations.StrictKernelRWX {
		dropped = append(dropped, "STRICT_KERNEL_RWX")
	}
	if control.Mitigations.SpectreBHB && !candidate.Mitigations.SpectreBHB {
		dropped = append(dropped, "SPECTRE_BHB")
	}
	if len(dropped) > 0 {
		v.Outcome = "mitigation-regressed"
		v.Reasons = append(v.Reasons, "dropped control kernel mitigations: "+strings.Join(dropped, ", "))
		return v
	}

	// Provenance check.
	if candidate.ImageSHA256 == "" || candidate.ConfigSHA256 == "" || candidate.CompilerIdentity == "" {
		v.Outcome = "failed-gate"
		v.Reasons = append(v.Reasons, "incomplete artifact provenance (sha256/config/compiler required)")
		return v
	}

	// Functional checks before performance comparison.
	fc := candidate.FunctionalChecks
	if !fc.BootOK || !fc.OCILaunchOK || !fc.NetworkingOK || !fc.CgroupsOK || !fc.StorageOK || !fc.RecoveryOK {
		v.Outcome = "failed-gate"
		v.Reasons = append(v.Reasons, "kernel functional qualification incomplete (boot/oci/net/cgroups/storage/recovery)")
		return v
	}

	// #227 reliability & tail gates.
	if candidate.FreshLosses > 0 || candidate.BulkReopens > 0 || candidate.FreshP95Ms > SharedProtocolMaxFreshP95Ms {
		v.Outcome = "failed-gate"
		v.Reasons = append(v.Reasons, fmt.Sprintf(
			"failed #227 reliability/latency gate: losses=%d reopens=%d fresh_p95=%.2fms",
			candidate.FreshLosses, candidate.BulkReopens, candidate.FreshP95Ms))
		return v
	}

	if control.MixedThroughputMiBps > 0 {
		v.ThroughputRatio = candidate.MixedThroughputMiBps / control.MixedThroughputMiBps
	}
	if candidate.BootReadySec > 0 && control.BootReadySec > 0 {
		v.BootRatio = control.BootReadySec / candidate.BootReadySec
	}
	if control.CPUPerGiBMillis > 0 {
		v.CPURatio = candidate.CPUPerGiBMillis / control.CPUPerGiBMillis
	}

	if v.ThroughputRatio >= 1.02 && v.CPURatio <= 1.02 {
		v.Outcome = "advance"
		v.Reasons = append(v.Reasons, fmt.Sprintf(
			"%s improved throughput %.3fx while retaining all mitigations", candidate.Variant, v.ThroughputRatio))
		return v
	}
	v.Outcome = "retain-control"
	v.Reasons = append(v.Reasons, fmt.Sprintf(
		"%s within noise or neutral vs control (throughput=%.3fx boot=%.3fx cpu=%.3fx)",
		candidate.Variant, v.ThroughputRatio, v.BootRatio, v.CPURatio))
	return v
}

// =============================================================================
// #238 — Hot-Volume Placement, Shared Mounts & Guest Reclaim Qualification
// =============================================================================

// StorageBackendKind identifies storage and shared-mount variants under #238.
type StorageBackendKind string

const (
	StorageRawExt4Durable StorageBackendKind = "raw-ext4-durable"
	StorageRawBtrfs       StorageBackendKind = "raw-btrfs"
	StorageASIFLayered    StorageBackendKind = "asif-layered"
	StorageVirtioFSKeep   StorageBackendKind = "virtiofs-keep-cache"
	StorageVirtioFSDirect StorageBackendKind = "virtiofs-direct-io"
)

// DurabilityProbeReceipt proves content integrity after explicit fsync, close,
// and reopen on a real filesystem path.
type DurabilityProbeReceipt struct {
	Path            string
	PayloadBytes    int
	ExpectedSHA256  string
	ObservedSHA256  string
	ContentVerified bool
}

// RunDurableSyncReopenProbe writes payload bytes, fsyncs both the file and
// parent directory, closes, reopens, and verifies SHA-256 integrity.
func RunDurableSyncReopenProbe(dir string, name string, payload []byte) (DurabilityProbeReceipt, error) {
	if dir == "" || name == "" {
		return DurabilityProbeReceipt{}, errors.New("directory and file name are required")
	}
	cleanName := filepath.Base(name)
	fullPath := filepath.Join(dir, cleanName)
	expectedSum := sha256.Sum256(payload)
	expectedHex := hex.EncodeToString(expectedSum[:])

	f, err := os.OpenFile(fullPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return DurabilityProbeReceipt{}, err
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		return DurabilityProbeReceipt{}, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return DurabilityProbeReceipt{}, err
	}
	if err := f.Close(); err != nil {
		return DurabilityProbeReceipt{}, err
	}
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}

	reopened, err := os.ReadFile(fullPath)
	if err != nil {
		return DurabilityProbeReceipt{}, err
	}
	observedSum := sha256.Sum256(reopened)
	observedHex := hex.EncodeToString(observedSum[:])

	return DurabilityProbeReceipt{
		Path:            fullPath,
		PayloadBytes:    len(payload),
		ExpectedSHA256:  expectedHex,
		ObservedSHA256:  observedHex,
		ContentVerified: observedHex == expectedHex && len(reopened) == len(payload),
	}, nil
}

// StoragePlacementSample captures matched #238 storage and shared-mount metrics.
type StoragePlacementSample struct {
	Backend               StorageBackendKind
	SyncMode              string // e.g. "fsync", "F_BARRIERFSYNC"
	SyncLatencyMs         float64
	MetadataOpsLatencyMs  float64
	WarmBuildSeconds      float64
	SustainedIOMiBps      float64
	AllocatedBytes        uint64
	FreeBytes             uint64
	FUSEExitCount         uint64
	DurableReopenVerified bool
	CrashRecoveryVerified bool
	HotContainerData      bool
}

// ReclaimObservation captures guest memory pressure and host physical reclaim
// under incompressible allocation followed by discard/free (#238).
type ReclaimObservation struct {
	Mechanism               string // "virtio-balloon-madv-free", "zram", "mglru", "stock-vz-balloon"
	VMConfiguredMiB         int
	IncompressibleAllocMiB  int
	PeakHostPhysicalMiB     int
	PostFreeHostPhysicalMiB int
	GuestPSISomeFullMs      float64
	OOMKills                int
	DiscardIssued           bool
	ReclaimVerified         bool
}

// StorageAndReclaimVerdict evaluates a #238 storage placement or reclaim variant.
type StorageAndReclaimVerdict struct {
	Subject         string
	Outcome         string // "recommended", "retain-control", "rejected-guardrail", "failed-integrity"
	ReclaimFraction float64
	Reasons         []string
}

// EvaluateStoragePlacement scores a storage candidate against the matched
// raw/ext4 durable control under #238 acceptance rules.
func EvaluateStoragePlacement(control, candidate StoragePlacementSample) StorageAndReclaimVerdict {
	v := StorageAndReclaimVerdict{Subject: string(candidate.Backend)}

	if !candidate.DurableReopenVerified || !candidate.CrashRecoveryVerified {
		v.Outcome = "failed-integrity"
		v.Reasons = append(v.Reasons, "failed sync/reopen or crash-recovery integrity check")
		return v
	}

	// #227 guardrail 238.01-04: ASIF is rejected for hot mutable container data
	// when APFS F_BARRIERFSYNC or CoW write amplification degrades latency.
	if candidate.Backend == StorageASIFLayered && candidate.HotContainerData &&
		candidate.SyncLatencyMs > math.Max(1.0, control.SyncLatencyMs*5.0) {
		v.Outcome = "rejected-guardrail"
		v.Reasons = append(v.Reasons, fmt.Sprintf(
			"ASIF hot-data sync latency %.2fms exceeds control %.2fms (>5x CoW/barrier penalty)",
			candidate.SyncLatencyMs, control.SyncLatencyMs))
		return v
	}

	// VirtioFS direct-io triggers page-cache invalidations; keep-cache + no-open wins.
	if candidate.Backend == StorageVirtioFSKeep && control.Backend == StorageVirtioFSDirect &&
		candidate.FUSEExitCount > 0 && control.FUSEExitCount > 0 &&
		float64(control.FUSEExitCount)/float64(candidate.FUSEExitCount) >= 5.0 {
		v.Outcome = "recommended"
		v.Reasons = append(v.Reasons, fmt.Sprintf(
			"VirtioFS keep-cache + no-open cut FUSE exits %.1fx (%d -> %d) and warm-build %.2fs -> %.2fs",
			float64(control.FUSEExitCount)/float64(candidate.FUSEExitCount),
			control.FUSEExitCount, candidate.FUSEExitCount,
			control.WarmBuildSeconds, candidate.WarmBuildSeconds))
		return v
	}

	if candidate.WarmBuildSeconds > 0 && control.WarmBuildSeconds > 0 &&
		candidate.WarmBuildSeconds <= control.WarmBuildSeconds*0.97 &&
		candidate.SyncLatencyMs <= control.SyncLatencyMs*1.25 {
		v.Outcome = "recommended"
		v.Reasons = append(v.Reasons, fmt.Sprintf(
			"%s improved warm build (%.2fs vs %.2fs) while preserving durability",
			candidate.Backend, candidate.WarmBuildSeconds, control.WarmBuildSeconds))
		return v
	}

	v.Outcome = "retain-control"
	v.Reasons = append(v.Reasons, fmt.Sprintf(
		"retain %s control (sync=%.2fms warm=%.2fs vs candidate sync=%.2fms warm=%.2fs)",
		control.Backend, control.SyncLatencyMs, control.WarmBuildSeconds,
		candidate.SyncLatencyMs, candidate.WarmBuildSeconds))
	return v
}

// EvaluateGuestReclaim verifies physical memory reclaim after freeing an
// incompressible allocation without spurious OOM kills (#238).
func EvaluateGuestReclaim(obs ReclaimObservation) StorageAndReclaimVerdict {
	v := StorageAndReclaimVerdict{Subject: obs.Mechanism}
	if obs.OOMKills > 0 {
		v.Outcome = "failed-integrity"
		v.Reasons = append(v.Reasons, fmt.Sprintf("unexpected OOM kills during reclaim: %d", obs.OOMKills))
		return v
	}
	if obs.IncompressibleAllocMiB <= 0 || obs.PeakHostPhysicalMiB <= 0 {
		v.Outcome = "failed-integrity"
		v.Reasons = append(v.Reasons, "incompressible allocation and peak host physical footprint must be positive")
		return v
	}

	reclaimedMiB := obs.PeakHostPhysicalMiB - obs.PostFreeHostPhysicalMiB
	if reclaimedMiB < 0 {
		reclaimedMiB = 0
	}
	v.ReclaimFraction = float64(reclaimedMiB) / float64(obs.IncompressibleAllocMiB)

	if obs.Mechanism == "stock-vz-balloon" && !obs.ReclaimVerified {
		v.Outcome = "rejected-guardrail"
		v.Reasons = append(v.Reasons, "stock VZ balloon did not return freed incompressible pages to host physical RAM")
		return v
	}
	if obs.DiscardIssued && obs.ReclaimVerified && v.ReclaimFraction >= 0.70 {
		v.Outcome = "recommended"
		v.Reasons = append(v.Reasons, fmt.Sprintf(
			"%s reclaimed %.1f%% (%d MiB) of freed incompressible memory (post-free RSS %d MiB / %d MiB VM)",
			obs.Mechanism, v.ReclaimFraction*100.0, reclaimedMiB, obs.PostFreeHostPhysicalMiB, obs.VMConfiguredMiB))
		return v
	}
	v.Outcome = "retain-control"
	v.Reasons = append(v.Reasons, fmt.Sprintf(
		"%s reclaimed %.1f%% (<70%% target) without OOM kills", obs.Mechanism, v.ReclaimFraction*100.0))
	return v
}

// SummarizeStudyOutcomes sorts and formats a deterministic summary map for reports.
func SummarizeStudyOutcomes(verdicts map[string]string) []string {
	keys := make([]string, 0, len(verdicts))
	for k := range verdicts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, fmt.Sprintf("%s=%s", k, verdicts[k]))
	}
	return out
}
