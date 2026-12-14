package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ConformanceStatus represents the deterministic outcome of a single differential fixture.
type ConformanceStatus string

const (
	ConformancePass        ConformanceStatus = "pass"
	ConformanceFail        ConformanceStatus = "fail"
	ConformanceBlocked     ConformanceStatus = "blocked"
	ConformanceUnsupported ConformanceStatus = "unsupported"
)

// RequiredConformanceDomains enumerates every required runtime parity domain for #207.
func RequiredConformanceDomains() []string {
	return []string{
		"bundle-lifecycle",
		"exec-user-identity",
		"stdin-attach-halfclose",
		"signals-kill-exit",
		"fractional-cpu-cgroups",
		"tmpfs-ulimits-mounts",
		"entrypoint-env-reset",
		"crash-transport-unknown-exits",
		"rootful-rootless-parity",
		"workloads-build-compose-devcontainer-testcontainers",
	}
}

// ConformanceEnvironment records pinned image, kernel, resource, and timing bounds for one contender.
type ConformanceEnvironment struct {
	Contender        string `json:"contender"`
	RuntimeVersion   string `json:"runtimeVersion"`
	KernelVersion    string `json:"kernelVersion"`
	ImageDigest      string `json:"imageDigest"`
	CPUCount         int    `json:"cpuCount"`
	MemoryMiB        int    `json:"memoryMiB"`
	StopGraceSeconds int    `json:"stopGraceSeconds"`
	TimingBoundMs    int    `json:"timingBoundMs"`
}

// ConformanceEnvironmentPair pairs reference and candidate environments and requires explicit
// disclosure whenever any dimension differs.
type ConformanceEnvironmentPair struct {
	Reference   ConformanceEnvironment `json:"reference"`
	Candidate   ConformanceEnvironment `json:"candidate"`
	Disclosures []string               `json:"disclosures,omitempty"`
}

// ValidateDisclosures verifies that reference and candidate environments either match or explicitly
// disclose every difference.
func (p ConformanceEnvironmentPair) ValidateDisclosures() error {
	if p.Reference.ImageDigest == "" || p.Candidate.ImageDigest == "" {
		return errors.New("reference and candidate image digests are required")
	}
	check := func(field, refVal, candVal string) error {
		if refVal == candVal {
			return nil
		}
		for _, d := range p.Disclosures {
			if strings.Contains(strings.ToLower(d), strings.ToLower(field)) {
				return nil
			}
		}
		return fmt.Errorf("undisclosed environment difference in %s: reference=%q candidate=%q", field, refVal, candVal)
	}
	if err := check("imageDigest", p.Reference.ImageDigest, p.Candidate.ImageDigest); err != nil {
		return err
	}
	if err := check("kernelVersion", p.Reference.KernelVersion, p.Candidate.KernelVersion); err != nil {
		return err
	}
	if err := check("cpuCount", fmt.Sprintf("%d", p.Reference.CPUCount), fmt.Sprintf("%d", p.Candidate.CPUCount)); err != nil {
		return err
	}
	if err := check("memoryMiB", fmt.Sprintf("%d", p.Reference.MemoryMiB), fmt.Sprintf("%d", p.Candidate.MemoryMiB)); err != nil {
		return err
	}
	if err := check("stopGraceSeconds", fmt.Sprintf("%d", p.Reference.StopGraceSeconds), fmt.Sprintf("%d", p.Candidate.StopGraceSeconds)); err != nil {
		return err
	}
	return nil
}

// DifferentialObservation captures normalized behavioral output from either reference or candidate.
type DifferentialObservation struct {
	Supported         bool              `json:"supported"`
	ExitCode          int               `json:"exitCode"`
	OutcomeUnknown    bool              `json:"outcomeUnknown,omitempty"`
	Stdout            string            `json:"stdout,omitempty"`
	Stderr            string            `json:"stderr,omitempty"`
	EffectiveConfig   map[string]string `json:"effectiveConfig,omitempty"`
	MutationRetries   int               `json:"mutationRetries"`
	ResourcesCleaned  bool              `json:"resourcesCleaned"`
	ErrorClass        string            `json:"errorClass,omitempty"`
	RawEventsRecorded int               `json:"rawEventsRecorded"`
}

// ConformanceCaseSpec defines a differential conformance test fixture.
type ConformanceCaseSpec struct {
	ID                       string            `json:"id"`
	Domain                   string            `json:"domain"`
	Required                 bool              `json:"required"`
	Description              string            `json:"description"`
	InputConfig              map[string]string `json:"inputConfig"`
	ForbidBlindMutationRetry bool              `json:"forbidBlindMutationRetry,omitempty"`
}

// ConformanceReceipt links a differential fixture run to immutable input/effective config digests.
type ConformanceReceipt struct {
	ReceiptID             string                  `json:"receiptID"`
	CaseID                string                  `json:"caseID"`
	Domain                string                  `json:"domain"`
	Required              bool                    `json:"required"`
	Status                ConformanceStatus       `json:"status"`
	InputConfigDigest     string                  `json:"inputConfigDigest"`
	EffectiveConfigDigest string                  `json:"effectiveConfigDigest"`
	Reference             DifferentialObservation `json:"reference"`
	Candidate             DifferentialObservation `json:"candidate"`
	DiffSummary           string                  `json:"diffSummary,omitempty"`
	RecordedAt            time.Time               `json:"recordedAt"`
}

// ConformanceMatrixReport is the generated replacement-gate matrix artifact.
type ConformanceMatrixReport struct {
	SchemaVersion           string                     `json:"schemaVersion"`
	GeneratedAt             time.Time                  `json:"generatedAt"`
	Environments            ConformanceEnvironmentPair `json:"environments"`
	RequiredDomains         []string                   `json:"requiredDomains"`
	Receipts                []ConformanceReceipt       `json:"receipts"`
	PassCount               int                        `json:"passCount"`
	FailCount               int                        `json:"failCount"`
	BlockedCount            int                        `json:"blockedCount"`
	UnsupportedCount        int                        `json:"unsupportedCount"`
	ReplacementGatePassed   bool                       `json:"replacementGatePassed"`
	ReplacementGateBlockers []string                   `json:"replacementGateBlockers,omitempty"`
}

// DifferentialRunner executes a single case against a runtime profile and returns its observation.
type DifferentialRunner func(spec ConformanceCaseSpec) DifferentialObservation

// RunDifferentialConformanceMatrix executes all cases against reference and candidate runners,
// computes immutable config digests, diffs outcomes, and evaluates the hard replacement gate.
func RunDifferentialConformanceMatrix(
	envs ConformanceEnvironmentPair,
	cases []ConformanceCaseSpec,
	referenceRunner DifferentialRunner,
	candidateRunner DifferentialRunner,
) (ConformanceMatrixReport, error) {
	if err := envs.ValidateDisclosures(); err != nil {
		return ConformanceMatrixReport{}, err
	}

	report := ConformanceMatrixReport{
		SchemaVersion:   "micropod.runtime-conformance-matrix/v1",
		GeneratedAt:     time.Now().UTC(),
		Environments:    envs,
		RequiredDomains: RequiredConformanceDomains(),
		Receipts:        make([]ConformanceReceipt, 0, len(cases)),
	}

	coveredRequiredDomains := make(map[string]bool)
	for i, c := range cases {
		refObs := referenceRunner(c)
		candObs := candidateRunner(c)
		inDigest := stableMapDigest(c.InputConfig)
		effDigest := stableMapDigest(candObs.EffectiveConfig)

		status, diff := evaluateDifferentialCase(c, refObs, candObs)
		receipt := ConformanceReceipt{
			ReceiptID:             fmt.Sprintf("rcpt-%03d-%s", i+1, c.ID),
			CaseID:                c.ID,
			Domain:                c.Domain,
			Required:              c.Required,
			Status:                status,
			InputConfigDigest:     inDigest,
			EffectiveConfigDigest: effDigest,
			Reference:             refObs,
			Candidate:             candObs,
			DiffSummary:           diff,
			RecordedAt:            time.Now().UTC(),
		}
		report.Receipts = append(report.Receipts, receipt)

		switch status {
		case ConformancePass:
			report.PassCount++
			if c.Required {
				coveredRequiredDomains[c.Domain] = true
			}
		case ConformanceFail:
			report.FailCount++
			if c.Required {
				report.ReplacementGateBlockers = append(report.ReplacementGateBlockers, fmt.Sprintf("%s (%s): %s", c.ID, c.Domain, diff))
			}
		case ConformanceBlocked:
			report.BlockedCount++
			if c.Required {
				report.ReplacementGateBlockers = append(report.ReplacementGateBlockers, fmt.Sprintf("%s (%s): blocked: %s", c.ID, c.Domain, diff))
			}
		case ConformanceUnsupported:
			report.UnsupportedCount++
			if c.Required {
				report.ReplacementGateBlockers = append(report.ReplacementGateBlockers, fmt.Sprintf("%s (%s): unsupported: %s", c.ID, c.Domain, diff))
			}
		}
	}

	for _, dom := range report.RequiredDomains {
		if !coveredRequiredDomains[dom] {
			report.ReplacementGateBlockers = append(report.ReplacementGateBlockers, fmt.Sprintf("required domain %q has no passing receipt", dom))
		}
	}
	report.ReplacementGatePassed = len(report.ReplacementGateBlockers) == 0
	return report, nil
}

func evaluateDifferentialCase(
	spec ConformanceCaseSpec,
	ref DifferentialObservation,
	cand DifferentialObservation,
) (ConformanceStatus, string) {
	if !cand.Supported {
		return ConformanceUnsupported, "candidate marks required capability unsupported"
	}
	if !ref.Supported {
		return ConformanceBlocked, "reference runner blocked/unavailable"
	}
	if spec.ForbidBlindMutationRetry && cand.MutationRetries > 0 {
		return ConformanceFail, fmt.Sprintf("blind mutation retry detected: retries=%d, want 0", cand.MutationRetries)
	}
	if !cand.ResourcesCleaned {
		return ConformanceFail, "candidate leaked resources on teardown"
	}
	if ref.OutcomeUnknown != cand.OutcomeUnknown {
		return ConformanceFail, fmt.Sprintf("outcomeUnknown mismatch: ref=%v cand=%v", ref.OutcomeUnknown, cand.OutcomeUnknown)
	}
	if ref.ExitCode != cand.ExitCode {
		return ConformanceFail, fmt.Sprintf("exitCode mismatch: ref=%d cand=%d", ref.ExitCode, cand.ExitCode)
	}
	if ref.ErrorClass != cand.ErrorClass {
		return ConformanceFail, fmt.Sprintf("errorClass mismatch: ref=%q cand=%q", ref.ErrorClass, cand.ErrorClass)
	}
	if ref.Stdout != cand.Stdout {
		return ConformanceFail, fmt.Sprintf("stdout mismatch: ref=%q cand=%q", ref.Stdout, cand.Stdout)
	}
	for k, want := range ref.EffectiveConfig {
		if got, ok := cand.EffectiveConfig[k]; !ok || got != want {
			return ConformanceFail, fmt.Sprintf("effectiveConfig[%s] mismatch: ref=%q cand=%q", k, want, got)
		}
	}
	return ConformancePass, ""
}

func stableMapDigest(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s\n", k, m[k])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// StandardDifferentialConformanceCases returns the full required corpus covering all 10 domains,
// all 7 named initial regressions from #207, crash/transport/ID-reuse faults, and real workloads.
func StandardDifferentialConformanceCases() []ConformanceCaseSpec {
	return []ConformanceCaseSpec{
		{
			ID:          "bundle-create-start-delete",
			Domain:      "bundle-lifecycle",
			Required:    true,
			Description: "OCI bundle create does not execute; start/wait/delete preserves exact state",
			InputConfig: map[string]string{"ociVersion": "1.2.0", "cmd": "/bin/true"},
		},
		{
			ID:          "regression-exec-user",
			Domain:      "exec-user-identity",
			Required:    true,
			Description: "exec --user 1001:1002 preserves UID, GID, and supplemental groups",
			InputConfig: map[string]string{"execUser": "1001:1002", "groups": "100,200"},
		},
		{
			ID:          "regression-stdin-attach-halfclose",
			Domain:      "stdin-attach-halfclose",
			Required:    true,
			Description: "attach stdin EOF half-close flushes stdout cleanly without hang",
			InputConfig: map[string]string{"stdinPayload": "hello-eof", "halfClose": "true"},
		},
		{
			ID:          "regression-kill-signal-exit",
			Domain:      "signals-kill-exit",
			Required:    true,
			Description: "kill SIGTERM/SIGKILL yields exact 128+sig exit status (143/137)",
			InputConfig: map[string]string{"signal": "SIGTERM", "expectedExit": "143"},
		},
		{
			ID:          "regression-fractional-cpu",
			Domain:      "fractional-cpu-cgroups",
			Required:    true,
			Description: "NanoCPUs=1500000000 maps to exact cgroup v2 cpu.max 150000 100000",
			InputConfig: map[string]string{"nanoCPUs": "1500000000"},
		},
		{
			ID:          "regression-tmpfs-and-ulimits",
			Domain:      "tmpfs-ulimits-mounts",
			Required:    true,
			Description: "tmpfs mount options and nofile/nproc ulimits enforced without silent drop",
			InputConfig: map[string]string{"tmpfs": "/run:rw,noexec,nosuid,size=64m", "ulimitNofile": "4096:8192", "ulimitNproc": "512:1024"},
		},
		{
			ID:          "regression-entrypoint-env-reset",
			Domain:      "entrypoint-env-reset",
			Required:    true,
			Description: "empty entrypoint override clears image ENTRYPOINT and preserves env precedence",
			InputConfig: map[string]string{"entrypoint": "", "cmd": "/bin/sh -c env", "envOverride": "MODE=test"},
		},
		{
			ID:                       "fault-crash-transport-unknown-exit",
			Domain:                   "crash-transport-unknown-exits",
			Required:                 true,
			Description:              "control-plane crash, transport loss, early exit, ID reuse, and cleanup interruption preserve unknown outcomes without blind mutation retry",
			InputConfig:              map[string]string{"faults": "crash,transport-loss,cancel,early-exit,id-reuse,cleanup-interrupt"},
			ForbidBlindMutationRetry: true,
		},
		{
			ID:          "profile-rootful-and-rootless",
			Domain:      "rootful-rootless-parity",
			Required:    true,
			Description: "both rootful and userns-mapped rootless bundles pass declared contracts",
			InputConfig: map[string]string{"profiles": "rootful,rootless"},
		},
		{
			ID:          "workloads-build-compose-devcontainer-testcontainers",
			Domain:      "workloads-build-compose-devcontainer-testcontainers",
			Required:    true,
			Description: "Docker build, Compose, devcontainer, and Testcontainers suites complete cleanly",
			InputConfig: map[string]string{"suites": "docker-build,compose,devcontainer,testcontainers"},
		},
	}
}

// MarshalMatrixJSON serializes the generated conformance matrix cleanly for CI artifacts.
func (r ConformanceMatrixReport) MarshalMatrixJSON() ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}
