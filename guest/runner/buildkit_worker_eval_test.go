package main

import (
	"testing"
)

func TestBuildKitWorkerSnapshotCommitCacheAndFaultInjectionZeroLeaks(t *testing.T) {
	store := NewWorkerSnapshotStore()

	baseSpec := BuildKitRunSpec{
		User:           "1000:1000",
		Cwd:            "/src",
		Env:            map[string]string{"CGO_ENABLED": "0"},
		Mounts:         []string{"type=cache,target=/root/.cache/go-build", "type=bind,source=/src,ro"},
		NetworkMode:    "default",
		ReadOnlyRootfs: false,
		TTY:            false,
		MemoryLimitMB:  1024,
		SeccompProfile: "runtime/default",
		Command:        []string{"/bin/sh", "-c", "go build ./..."},
		ExpectedExit:   0,
	}

	// 1. Successful commit + diff + cache export/import round-trip.
	snap1, code, err := store.ExecuteStepAndCommit(
		"lease-1", "ref-1", "", baseSpec,
		map[string][]byte{"/app/bin": []byte("elf-v1")},
		"cache:app:v1",
		WorkerFaultNone,
	)
	if err != nil || code != 0 || snap1.Digest == "" {
		t.Fatalf("step 1 failed: snap=%+v code=%d err=%v", snap1, code, err)
	}
	imported, ok := store.ImportCache("cache:app:v1")
	if !ok || imported.Digest != snap1.Digest {
		t.Fatalf("cache import mismatch: ok=%v imported=%+v", ok, imported)
	}

	// 2. Nonzero RUN exit propagates exact exit status and never publishes partial snapshot.
	failSpec := baseSpec
	failSpec.ExpectedExit = 42
	_, exitCode, err := store.ExecuteStepAndCommit(
		"lease-exit42", "ref-exit42", snap1.Digest, failSpec,
		map[string][]byte{"/app/partial": []byte("broken")},
		"cache:app:broken",
		WorkerFaultNone,
	)
	if err == nil || exitCode != 42 {
		t.Fatalf("expected exit 42, got code=%d err=%v", exitCode, err)
	}
	if _, found := store.ImportCache("cache:app:broken"); found {
		t.Fatal("failed RUN published partial snapshot into cache")
	}

	// 3. Inject all 4 required faults: cancel, guest crash, host-service restart, disk-full.
	publishedBefore := store.Audit().PublishedCount
	for _, fault := range []WorkerFaultKind{
		WorkerFaultCancel,
		WorkerFaultGuestCrash,
		WorkerFaultHostServiceRestart,
		WorkerFaultDiskFull,
	} {
		_, _, ferr := store.ExecuteStepAndCommit(
			"lease-"+string(fault), "ref-"+string(fault), snap1.Digest, baseSpec,
			map[string][]byte{"/app/tmp": []byte("partial-" + string(fault))},
			"cache:fault:"+string(fault),
			fault,
		)
		if ferr == nil {
			t.Fatalf("fault %s unexpectedly succeeded", fault)
		}
		if _, leaked := store.ImportCache("cache:fault:" + string(fault)); leaked {
			t.Fatalf("fault %s published incomplete cache entry", fault)
		}
	}

	// Zero dangling mutable refs, leases, processes, or network allocations, and zero extra publications.
	audit := store.Audit()
	if audit.ActiveMutableRefs != 0 || audit.ActiveLeases != 0 || audit.ActiveProcesses != 0 || audit.ActiveNetAllocs != 0 {
		t.Fatalf("fault injection leaked resources: %+v", audit)
	}
	if audit.PublishedCount != publishedBefore {
		t.Fatalf("faults published %d incomplete snapshots", audit.PublishedCount-publishedBefore)
	}
}

func TestBuildKitWorkerCompatibilityWindowAndPairedADRDecision(t *testing.T) {
	win := WorkerCompatibilityWindow{
		PinnedBuildKitMinor: "0.21",
		MinSupportedMinor:   20,
		MaxSupportedMinor:   22,
		UpstreamFallbackID:  "upstream-containerd-runc-worker",
		AdvertisedCaps: []BuildKitWorkerCapability{
			WorkerCapContainerdSnapshotter,
			WorkerCapRuncExecutor,
			WorkerCapCacheMount,
			WorkerCapSecretMount,
			WorkerCapMultiPlatformEmul,
		},
	}

	if err := win.ValidateVersion("v0.21.1"); err != nil {
		t.Fatalf("pinned version rejected: %v", err)
	}
	if err := win.ValidateVersion("v0.25.0"); err == nil {
		t.Fatal("out-of-window BuildKit version accepted")
	}
	if err := win.RequireCapability(WorkerCapCacheMount); err != nil {
		t.Fatalf("supported cap rejected: %v", err)
	}
	if err := win.RequireCapability(WorkerCapPrivilegedEntitlement); err == nil {
		t.Fatal("unadvertised capability silently approximated")
	}

	// Controlled paired comparison where custom executor shows negligible/inconclusive gain -> ADR retains upstream!
	neutralSamples := []ScenarioCostSamples{
		{Scenario: "cold", UpstreamSamples: []float64{1200, 1210, 1195, 1205}, CandidateSamples: []float64{1198, 1209, 1196, 1202}},
		{Scenario: "no-change", UpstreamSamples: []float64{45, 46, 44, 45}, CandidateSamples: []float64{45, 45, 46, 44}},
		{Scenario: "incremental", UpstreamSamples: []float64{320, 318, 322, 319}, CandidateSamples: []float64{319, 320, 321, 318}},
		{Scenario: "concurrent", UpstreamSamples: []float64{910, 920, 905, 915}, CandidateSamples: []float64{912, 918, 908, 914}},
		{Scenario: "post-burst-idle", UpstreamSamples: []float64{120, 118, 122, 119}, CandidateSamples: []float64{119, 120, 121, 118}},
	}
	adr, err := EvaluateWorkerPairedComparison("buildkit-v0.21.1-runc", "custom-exec-proto", true, 0.10, neutralSamples)
	if err != nil {
		t.Fatalf("EvaluateWorkerPairedComparison: %v", err)
	}
	if adr.Decision != "retain-upstream" {
		t.Fatalf("decision = %q, want retain-upstream when benefit is absent", adr.Decision)
	}

	// Verify clear significant improvement above 10% across >=3 scenarios with isolation preserved allows adoption.
	fastSamples := []ScenarioCostSamples{
		{Scenario: "cold", UpstreamSamples: []float64{1200, 1210, 1195, 1205}, CandidateSamples: []float64{950, 960, 945, 955}},
		{Scenario: "no-change", UpstreamSamples: []float64{45, 46, 44, 45}, CandidateSamples: []float64{30, 31, 29, 30}},
		{Scenario: "incremental", UpstreamSamples: []float64{320, 318, 322, 319}, CandidateSamples: []float64{240, 238, 242, 239}},
		{Scenario: "concurrent", UpstreamSamples: []float64{910, 920, 905, 915}, CandidateSamples: []float64{720, 725, 718, 722}},
		{Scenario: "post-burst-idle", UpstreamSamples: []float64{120, 118, 122, 119}, CandidateSamples: []float64{118, 117, 120, 118}},
	}
	adrFast, err := EvaluateWorkerPairedComparison("buildkit-v0.21.1-runc", "custom-exec-v2", true, 0.10, fastSamples)
	if err != nil || adrFast.Decision != "adopt-candidate" {
		t.Fatalf("expected adopt-candidate on statistically significant >=10%% win: adr=%+v err=%v", adrFast, err)
	}
}
