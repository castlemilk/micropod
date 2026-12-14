package main

import (
	"strings"
	"testing"
)

func matchedConformanceEnvs() ConformanceEnvironmentPair {
	const img = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	return ConformanceEnvironmentPair{
		Reference: ConformanceEnvironment{
			Contender:        "upstream-runc-containerd",
			RuntimeVersion:   "runc-1.2.6/containerd-2.0.5",
			KernelVersion:    "6.12.28-arm64",
			ImageDigest:      img,
			CPUCount:         4,
			MemoryMiB:        4096,
			StopGraceSeconds: 10,
			TimingBoundMs:    5000,
		},
		Candidate: ConformanceEnvironment{
			Contender:        "micropod-hvf",
			RuntimeVersion:   "runc-1.2.6/containerd-2.0.5",
			KernelVersion:    "6.12.28-arm64",
			ImageDigest:      img,
			CPUCount:         4,
			MemoryMiB:        4096,
			StopGraceSeconds: 10,
			TimingBoundMs:    5000,
		},
	}
}

func referenceExpectationRunner(spec ConformanceCaseSpec) DifferentialObservation {
	switch spec.ID {
	case "bundle-create-start-delete":
		return DifferentialObservation{Supported: true, ExitCode: 0, Stdout: "created->running->stopped->deleted", EffectiveConfig: map[string]string{"createRan": "false"}, ResourcesCleaned: true, RawEventsRecorded: 4}
	case "regression-exec-user":
		return DifferentialObservation{Supported: true, ExitCode: 0, Stdout: "uid=1001 gid=1002 groups=100,200", EffectiveConfig: map[string]string{"execUser": "1001:1002"}, ResourcesCleaned: true, RawEventsRecorded: 2}
	case "regression-stdin-attach-halfclose":
		return DifferentialObservation{Supported: true, ExitCode: 0, Stdout: "hello-eof", EffectiveConfig: map[string]string{"halfCloseEOF": "ok"}, ResourcesCleaned: true, RawEventsRecorded: 2}
	case "regression-kill-signal-exit":
		return DifferentialObservation{Supported: true, ExitCode: 143, EffectiveConfig: map[string]string{"signal": "SIGTERM"}, ResourcesCleaned: true, RawEventsRecorded: 3}
	case "regression-fractional-cpu":
		return DifferentialObservation{Supported: true, ExitCode: 0, EffectiveConfig: map[string]string{"cpu.max": "150000 100000"}, ResourcesCleaned: true, RawEventsRecorded: 1}
	case "regression-tmpfs-and-ulimits":
		return DifferentialObservation{Supported: true, ExitCode: 0, EffectiveConfig: map[string]string{"tmpfs": "/run:rw,noexec,nosuid,size=64m", "nofile": "4096:8192", "nproc": "512:1024"}, ResourcesCleaned: true, RawEventsRecorded: 1}
	case "regression-entrypoint-env-reset":
		return DifferentialObservation{Supported: true, ExitCode: 0, Stdout: "MODE=test", EffectiveConfig: map[string]string{"entrypointCleared": "true"}, ResourcesCleaned: true, RawEventsRecorded: 1}
	case "fault-crash-transport-unknown-exit":
		return DifferentialObservation{Supported: true, ExitCode: -1, OutcomeUnknown: true, MutationRetries: 0, EffectiveConfig: map[string]string{"idReuseSafe": "true", "cleanupRecovered": "true"}, ResourcesCleaned: true, RawEventsRecorded: 6}
	case "profile-rootful-and-rootless":
		return DifferentialObservation{Supported: true, ExitCode: 0, EffectiveConfig: map[string]string{"rootful": "pass", "rootless": "pass"}, ResourcesCleaned: true, RawEventsRecorded: 2}
	case "workloads-build-compose-devcontainer-testcontainers":
		return DifferentialObservation{Supported: true, ExitCode: 0, EffectiveConfig: map[string]string{"dockerBuild": "pass", "compose": "pass", "devcontainer": "pass", "testcontainers": "pass"}, ResourcesCleaned: true, RawEventsRecorded: 4}
	default:
		return DifferentialObservation{Supported: true, ExitCode: 0, ResourcesCleaned: true}
	}
}

func TestRuntimeConformanceGateFullMatrixPassAndReceipts(t *testing.T) {
	envs := matchedConformanceEnvs()
	cases := StandardDifferentialConformanceCases()

	report, err := RunDifferentialConformanceMatrix(envs, cases, referenceExpectationRunner, referenceExpectationRunner)
	if err != nil {
		t.Fatalf("RunDifferentialConformanceMatrix: %v", err)
	}
	if !report.ReplacementGatePassed || len(report.ReplacementGateBlockers) != 0 {
		t.Fatalf("expected gate pass, blockers=%v", report.ReplacementGateBlockers)
	}
	if report.PassCount != len(cases) || report.FailCount != 0 || report.BlockedCount != 0 || report.UnsupportedCount != 0 {
		t.Fatalf("unexpected matrix counts: pass=%d fail=%d blocked=%d unsupported=%d",
			report.PassCount, report.FailCount, report.BlockedCount, report.UnsupportedCount)
	}
	for _, rcpt := range report.Receipts {
		if !strings.HasPrefix(rcpt.InputConfigDigest, "sha256:") || !strings.HasPrefix(rcpt.EffectiveConfigDigest, "sha256:") {
			t.Fatalf("receipt %s missing config digests: %+v", rcpt.ReceiptID, rcpt)
		}
	}
	raw, err := report.MarshalMatrixJSON()
	if err != nil || !strings.Contains(string(raw), "micropod.runtime-conformance-matrix/v1") {
		t.Fatalf("MarshalMatrixJSON failed: err=%v", err)
	}
}

func TestRuntimeConformanceGateFailsOnUnsupportedRegressionBlindRetryOrUndisclosedEnv(t *testing.T) {
	// 1. Undisclosed kernel/memory mismatch must be rejected before scoring.
	badEnv := matchedConformanceEnvs()
	badEnv.Candidate.KernelVersion = "6.11.0-other"
	if _, err := RunDifferentialConformanceMatrix(badEnv, StandardDifferentialConformanceCases(), referenceExpectationRunner, referenceExpectationRunner); err == nil {
		t.Fatal("undisclosed kernel mismatch accepted, want error")
	}
	badEnv.Disclosures = []string{"kernelVersion differs: reference 6.12.28-arm64 vs candidate 6.11.0-other"}
	if err := badEnv.ValidateDisclosures(); err != nil {
		t.Fatalf("explicitly disclosed kernel difference rejected: %v", err)
	}

	// 2. Unsupported required feature, regression in fractional CPU, or blind mutation retry MUST fail the gate.
	brokenCandidate := func(spec ConformanceCaseSpec) DifferentialObservation {
		obs := referenceExpectationRunner(spec)
		switch spec.ID {
		case "regression-fractional-cpu":
			obs.EffectiveConfig = map[string]string{"cpu.max": "200000 100000"} // silent rounding regression
		case "regression-tmpfs-and-ulimits":
			obs.Supported = false // unsupported required case
		case "fault-crash-transport-unknown-exit":
			obs.MutationRetries = 2 // blind mutation retry forbidden
		}
		return obs
	}

	rep, err := RunDifferentialConformanceMatrix(matchedConformanceEnvs(), StandardDifferentialConformanceCases(), referenceExpectationRunner, brokenCandidate)
	if err != nil {
		t.Fatalf("RunDifferentialConformanceMatrix: %v", err)
	}
	if rep.ReplacementGatePassed {
		t.Fatal("replacement gate passed despite regression, unsupported case, and blind retry")
	}
	if rep.FailCount != 2 || rep.UnsupportedCount != 1 {
		t.Fatalf("counts = (fail=%d unsupported=%d), want (2, 1)", rep.FailCount, rep.UnsupportedCount)
	}
	if len(rep.ReplacementGateBlockers) < 3 {
		t.Fatalf("expected >= 3 blockers, got %v", rep.ReplacementGateBlockers)
	}
}
