package main

import (
	"bytes"
	"testing"
)

func TestEngineStudy233LinkDriverComparison(t *testing.T) {
	// Anchored to Gamma HVF Phase B3 paired receipts on kernel 7.3.5-micropod-sync.
	bridgeObs := LinkNamespaceObservation{
		Namespace:    "netns-bridge",
		LinkKind:     LinkDriverBridge,
		ParentDevice: "eth0",
		RouteMode:    "veth-bridge-l2",
		Policy:       "default-forward",
		Offloads:     []string{"tx-checksum-ip-generic", "tx-tcp-segmentation", "rx-gro"},
	}
	ipvlanObs := LinkNamespaceObservation{
		Namespace:    "netns-ipvlan",
		LinkKind:     LinkDriverIPvlanL2,
		ParentDevice: "eth0",
		RouteMode:    "ipvlan-l2-shared-mac",
		Policy:       "tenant-isolated",
		Offloads:     []string{"tx-checksum-ip-generic", "tx-tcp-segmentation", "rx-gro"},
	}
	bridgeSample := LinkPerfSample{
		Driver:               LinkDriverBridge,
		KernelRelease:        "7.3.5-micropod-sync",
		PacketRateKpps:       620.0,
		CPUPerGiBMillis:      142.0,
		IRQCount:             48100,
		PacketDrops:          0,
		MixedThroughputMiBps: 8699.0,
		SiblingBulkMiBps:     16828.0,
		Churn32x8Seconds:     1.094,
		DNS1ClientP50Micros:  20.0,
		DNS32ClientP95Micros: 314.0,
		QuietHTTPP50Micros:   24.54,
		FreshP95Ms:           3.041,
		FreshLosses:          0,
		BulkReopens:          0,
	}
	ipvlanSample := LinkPerfSample{
		Driver:               LinkDriverIPvlanL2,
		KernelRelease:        "7.3.5-micropod-sync",
		PacketRateKpps:       655.0,
		CPUPerGiBMillis:      134.0,
		IRQCount:             44900,
		PacketDrops:          0,
		MixedThroughputMiBps: 8740.0,
		SiblingBulkMiBps:     18272.0,
		Churn32x8Seconds:     1.018,
		DNS1ClientP50Micros:  19.0,
		DNS32ClientP95Micros: 297.0,
		QuietHTTPP50Micros:   22.71,
		FreshP95Ms:           3.010,
		FreshLosses:          0,
		BulkReopens:          0,
	}
	allClean := LinkFunctionalChecks{
		HostReachable:       true,
		SiblingCommunicates: true,
		TenantIsolated:      true,
		PortAllocClean:      true,
		TeardownClean:       true,
	}

	// 1. ipvlan-l2 advances over bridge on same kernel (faster churn + sibling bulk).
	vIPvlan := EvaluateLinkDriverComparison(bridgeObs, ipvlanObs, allClean, bridgeSample, ipvlanSample)
	if vIPvlan.Outcome != "advance" {
		t.Fatalf("expected ipvlan-l2 to advance, got %+v", vIPvlan)
	}
	if vIPvlan.ChurnSpeedupRatio < 1.07 || vIPvlan.SiblingBulkRatio < 1.08 {
		t.Fatalf("unexpected speedup ratios: %+v", vIPvlan)
	}

	// 2. macvlan without parent shim fails host reachability gate.
	macvlanObs := bridgeObs
	macvlanObs.LinkKind = LinkDriverMacvlan
	macvlanChecks := allClean
	macvlanChecks.HostReachable = false
	macvlanSample := bridgeSample
	macvlanSample.Driver = LinkDriverMacvlan
	vMacvlan := EvaluateLinkDriverComparison(bridgeObs, macvlanObs, macvlanChecks, bridgeSample, macvlanSample)
	if vMacvlan.Outcome != "failed-gate" {
		t.Fatalf("expected macvlan without host reachability to fail gate, got %+v", vMacvlan)
	}

	// 3. netkit reports explicit inapplicable when kernel/BPF attach unavailable.
	netkitObs := LinkNamespaceObservation{
		Namespace:      "netns-netkit",
		LinkKind:       LinkDriverNetkit,
		NetkitKernelOK: false,
		BPFAttachOK:    false,
	}
	netkitSample := bridgeSample
	netkitSample.Driver = LinkDriverNetkit
	vNetkit := EvaluateLinkDriverComparison(bridgeObs, netkitObs, allClean, bridgeSample, netkitSample)
	if vNetkit.Outcome != "inapplicable" {
		t.Fatalf("expected netkit to be inapplicable without kernel/BPF support, got %+v", vNetkit)
	}

	// 4. Mismatched kernel releases are rejected.
	mismatchSample := ipvlanSample
	mismatchSample.KernelRelease = "6.12.0-other"
	vMismatch := EvaluateLinkDriverComparison(bridgeObs, ipvlanObs, allClean, bridgeSample, mismatchSample)
	if vMismatch.Outcome != "failed-gate" {
		t.Fatalf("expected mismatched kernel comparison to fail gate, got %+v", vMismatch)
	}
}

func TestEngineStudy235KernelCompilerAndPGOVariants(t *testing.T) {
	fullMitigations := KernelMitigationInventory{
		KPTI:                 true,
		KASLR:                true,
		StackProtectorStrong: true,
		StrictKernelRWX:      true,
		SpectreBHB:           true,
	}
	allFunctional := KernelFunctionalChecks{
		BootOK:       true,
		OCILaunchOK:  true,
		NetworkingOK: true,
		CgroupsOK:    true,
		StorageOK:    true,
		RecoveryOK:   true,
	}
	control := KernelBuildArtifact{
		Variant:              KernelVariantControl,
		KernelRelease:        "7.3.5-micropod-sync",
		ImageSHA256:          "988bf8e5f360b04cb6c81b450f1eb616e71cfe4263850dc918d87367a917822d",
		ConfigSHA256:         "cfg-control-sha256",
		CompilerIdentity:     "clang 19.1.7",
		LinkerIdentity:       "lld 19.1.7",
		BootArgs:             "console=hvc0 cgroup.memory=nokmem,nosocket slab_min_order=2",
		BuildDurationSec:     142.0,
		ArtifactBytes:        14_800_000,
		Mitigations:          fullMitigations,
		FunctionalChecks:     allFunctional,
		BootReadySec:         0.283,
		MixedThroughputMiBps: 8699.0,
		FreshP95Ms:           3.041,
		CPUPerGiBMillis:      142.0,
	}

	// 1. AutoFDO & Propeller on virtualized ARM64 without PMU record profile-unavailable.
	autofdo := control
	autofdo.Variant = KernelVariantAutoFDO
	autofdo.PMUHardwareAvailable = false
	vAutoFDO := EvaluateKernelBuildVariant(control, autofdo)
	if vAutoFDO.Outcome != "profile-unavailable" {
		t.Fatalf("expected AutoFDO without PMU to be profile-unavailable, got %+v", vAutoFDO)
	}

	propeller := control
	propeller.Variant = KernelVariantPropeller
	propeller.PMUHardwareAvailable = false
	vProp := EvaluateKernelBuildVariant(control, propeller)
	if vProp.Outcome != "profile-unavailable" {
		t.Fatalf("expected Propeller without PMU to be profile-unavailable, got %+v", vProp)
	}

	// 2. ThinLTO dropping KASLR is rejected as mitigation-regressed.
	thinDropped := control
	thinDropped.Variant = KernelVariantThinLTO
	thinDropped.Mitigations.KASLR = false
	thinDropped.MixedThroughputMiBps = 9200.0
	vDropped := EvaluateKernelBuildVariant(control, thinDropped)
	if vDropped.Outcome != "mitigation-regressed" {
		t.Fatalf("expected KASLR drop to be rejected, got %+v", vDropped)
	}

	// 3. ThinLTO keeping all mitigations with neutral throughput retains control.
	thinNeutral := control
	thinNeutral.Variant = KernelVariantThinLTO
	thinNeutral.ImageSHA256 = "thinlto-sha256"
	thinNeutral.MixedThroughputMiBps = 8750.0 // +0.59%, below 2% threshold
	vNeutral := EvaluateKernelBuildVariant(control, thinNeutral)
	if vNeutral.Outcome != "retain-control" {
		t.Fatalf("expected neutral ThinLTO to retain control, got %+v", vNeutral)
	}

	// 4. ThinLTO keeping all mitigations with >=2% gain advances.
	thinGain := thinNeutral
	thinGain.MixedThroughputMiBps = 8980.0
	thinGain.CPUPerGiBMillis = 138.0
	vGain := EvaluateKernelBuildVariant(control, thinGain)
	if vGain.Outcome != "advance" {
		t.Fatalf("expected qualifying ThinLTO to advance, got %+v", vGain)
	}
}

func TestEngineStudy238StorageDurabilityAndReclaim(t *testing.T) {
	// 1. Real filesystem fsync + close + reopen SHA-256 durability probe.
	dir := t.TempDir()
	payload := bytes.Repeat([]byte("micropod-ext4-durable-block-"), 1024)
	receipt, err := RunDurableSyncReopenProbe(dir, "hot-vol.bin", payload)
	if err != nil {
		t.Fatalf("durable reopen probe failed: %v", err)
	}
	if !receipt.ContentVerified || receipt.PayloadBytes != len(payload) {
		t.Fatalf("expected verified durable payload, got %+v", receipt)
	}

	// 2. Storage placement: raw-ext4 durable control vs ASIF hot-data guardrail.
	ext4Control := StoragePlacementSample{
		Backend:               StorageRawExt4Durable,
		SyncMode:              "fsync",
		SyncLatencyMs:         0.04,
		MetadataOpsLatencyMs:  0.12,
		WarmBuildSeconds:      3.22,
		SustainedIOMiBps:      2450.0,
		AllocatedBytes:        2 * 1024 * 1024 * 1024,
		FreeBytes:             30 * 1024 * 1024 * 1024,
		DurableReopenVerified: true,
		CrashRecoveryVerified: true,
		HotContainerData:      true,
	}
	asifHot := ext4Control
	asifHot.Backend = StorageASIFLayered
	asifHot.SyncMode = "F_BARRIERFSYNC"
	asifHot.SyncLatencyMs = 24.5
	vASIF := EvaluateStoragePlacement(ext4Control, asifHot)
	if vASIF.Outcome != "rejected-guardrail" {
		t.Fatalf("expected ASIF hot-data barrier penalty to trip guardrail, got %+v", vASIF)
	}

	// 3. VirtioFS keep-cache + no-open vs direct-io (Gamma 21.3x FUSE reduction).
	vfsDirect := StoragePlacementSample{
		Backend:               StorageVirtioFSDirect,
		SyncMode:              "fsync",
		SyncLatencyMs:         0.05,
		WarmBuildSeconds:      1.43,
		FUSEExitCount:         132419,
		DurableReopenVerified: true,
		CrashRecoveryVerified: true,
	}
	vfsKeep := vfsDirect
	vfsKeep.Backend = StorageVirtioFSKeep
	vfsKeep.WarmBuildSeconds = 0.99
	vfsKeep.FUSEExitCount = 6207
	vVFS := EvaluateStoragePlacement(vfsDirect, vfsKeep)
	if vVFS.Outcome != "recommended" {
		t.Fatalf("expected VirtioFS keep-cache to be recommended, got %+v", vVFS)
	}

	// 4. Guest reclaim: HVF VIRTIO_BALLOON_F_REPORTING MADV_FREE vs stock VZ balloon.
	hvfBalloon := ReclaimObservation{
		Mechanism:               "virtio-balloon-madv-free",
		VMConfiguredMiB:         4096,
		IncompressibleAllocMiB:  2560,
		PeakHostPhysicalMiB:     2980,
		PostFreeHostPhysicalMiB: 412,
		GuestPSISomeFullMs:      0.0,
		OOMKills:                0,
		DiscardIssued:           true,
		ReclaimVerified:         true,
	}
	vReclaim := EvaluateGuestReclaim(hvfBalloon)
	if vReclaim.Outcome != "recommended" || vReclaim.ReclaimFraction < 0.95 {
		t.Fatalf("expected HVF MADV_FREE balloon to reclaim >95%%, got %+v", vReclaim)
	}

	stockVZ := ReclaimObservation{
		Mechanism:               "stock-vz-balloon",
		VMConfiguredMiB:         4096,
		IncompressibleAllocMiB:  2560,
		PeakHostPhysicalMiB:     3950,
		PostFreeHostPhysicalMiB: 3880,
		DiscardIssued:           true,
		ReclaimVerified:         false,
	}
	vVZ := EvaluateGuestReclaim(stockVZ)
	if vVZ.Outcome != "rejected-guardrail" {
		t.Fatalf("expected stock VZ balloon non-reclaim to trigger guardrail, got %+v", vVZ)
	}

	summary := SummarizeStudyOutcomes(map[string]string{
		"233-ipvlan":  "advance",
		"235-autofdo": "profile-unavailable",
		"238-balloon": vReclaim.Outcome,
	})
	if len(summary) != 3 || summary[0] != "233-ipvlan=advance" {
		t.Fatalf("unexpected sorted summary: %v", summary)
	}
}
