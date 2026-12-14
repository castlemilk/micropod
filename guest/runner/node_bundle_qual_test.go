package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func createTestHeadlessBundle(t *testing.T, arch string) (string, HeadlessNodeBundleManifest) {
	t.Helper()
	dir := t.TempDir()
	files := map[string][]byte{
		"bin/micropod-node-runner":    []byte("elf-runner-" + arch),
		"bin/containerd":              []byte("elf-containerd-" + arch),
		"bin/containerd-shim-runc-v2": []byte("elf-shim-" + arch),
		"bin/crun":                    []byte("elf-crun-" + arch),
		"cni/bridge":                  []byte("elf-cni-bridge-" + arch),
	}
	var arts []BundleArtifactSpec
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, content, 0755); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(content)
		arts = append(arts, BundleArtifactSpec{
			Name:     filepath.Base(rel),
			Version:  "pinned",
			RelPath:  rel,
			SHA256:   "sha256:" + hex.EncodeToString(sum[:]),
			Required: true,
		})
	}
	manifest := HeadlessNodeBundleManifest{
		SchemaVersion:  "micropod.headless-node-bundle/v1",
		BundleVersion:  "0.23.3",
		Arch:           arch,
		Platform:       "linux/" + arch,
		EngineVersion:  "0.23.3",
		APIVersion:     "1.47",
		MinKernelMajor: 6,
		MinKernelMinor: 6,
		Artifacts:      arts,
		SupportedPodFeatures: []string{
			"multi-container-sandbox", "attempt-scoped-metrics", "probes", "drain", "streams", "volumes",
		},
	}
	return dir, manifest
}

func TestHeadlessNodeBundleArm64AndAmd64InstallStatsAndRestartReattach(t *testing.T) {
	for _, arch := range []string{"arm64", "amd64"} {
		t.Run(arch, func(t *testing.T) {
			bundleDir, manifest := createTestHeadlessBundle(t, arch)
			stateDir := t.TempDir()

			svc, err := InstallOrRestartHeadlessNode(stateDir, bundleDir, arch, "boot-"+arch+"-1", manifest, true, true)
			if err != nil {
				t.Fatalf("install %s: %v", arch, err)
			}
			health := svc.Health()
			if health.Phase != NodePhaseReady || !health.AdmitsWorkloads || !health.StatsAvailable || health.NativeArch != arch || health.ImagePlatform != "linux/"+arch {
				t.Fatalf("unexpected %s health: %+v", arch, health)
			}
			if health.BundleDigest == "" || health.BootToReadyMs <= 0 {
				t.Fatalf("missing bundle digest or bootToReadyMs: %+v", health)
			}

			// Launch native digest-pinned workload and read stats.
			task, err := svc.AssignDigestWorkload("pod-uid-1", "app", "ghcr.io/org/app@sha256:1234", "linux/"+arch)
			if err != nil || task.LaunchCount != 1 || task.AssignToReadyMs <= 0 {
				t.Fatalf("AssignDigestWorkload: task=%+v err=%v", task, err)
			}
			cpu, ws, err := svc.ReadTaskStats("pod-uid-1", "app")
			if err != nil || cpu == 0 || ws == 0 {
				t.Fatalf("ReadTaskStats: cpu=%d ws=%d err=%v", cpu, ws, err)
			}

			// Repeat install + restart service with owned workload present: reattach by stable identity keeping EXACTLY 1 task!
			restarted, err := InstallOrRestartHeadlessNode(stateDir, bundleDir, arch, "boot-"+arch+"-2", manifest, true, true)
			if err != nil {
				t.Fatalf("restart %s: %v", arch, err)
			}
			reattached, err := restarted.AssignDigestWorkload("pod-uid-1", "app", "ghcr.io/org/app@sha256:1234", "linux/"+arch)
			if err != nil {
				t.Fatalf("reattach: %v", err)
			}
			if reattached.TaskPID != task.TaskPID || reattached.LaunchCount != 1 || restarted.OwnedTaskCount() != 1 {
				t.Fatalf("restart duplicated or orphaned task: before=%+v after=%+v count=%d", task, reattached, restarted.OwnedTaskCount())
			}
		})
	}
}

func TestHeadlessNodeBundleFaultDiscriminationAndIncompatibleRefusal(t *testing.T) {
	// 1. Delayed containerd startup -> NodePhaseStarting (refuses admission until containerd ready).
	bundleDir, manifest := createTestHeadlessBundle(t, "amd64")
	svcDelay, err := InstallOrRestartHeadlessNode(t.TempDir(), bundleDir, "amd64", "boot-delay", manifest, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if h := svcDelay.Health(); h.Phase != NodePhaseStarting || h.AdmitsWorkloads {
		t.Fatalf("delayed containerd = %+v, want starting + no admission", h)
	}
	if _, err := svcDelay.AssignDigestWorkload("p1", "c1", "img@sha256:aaa", "linux/amd64"); err == nil {
		t.Fatal("accepted Pod while containerd still starting")
	}
	if h := svcDelay.MarkContainerdReady(); h.Phase != NodePhaseReady || !h.AdmitsWorkloads {
		t.Fatalf("after MarkContainerdReady = %+v, want ready", h)
	}

	// 2. Removed required runtime component (crun) -> NodePhaseIncompatible (refuses Pods).
	missingDir, missingManifest := createTestHeadlessBundle(t, "arm64")
	if err := os.Remove(filepath.Join(missingDir, "bin/crun")); err != nil {
		t.Fatal(err)
	}
	svcMissing, err := InstallOrRestartHeadlessNode(t.TempDir(), missingDir, "arm64", "boot-missing", missingManifest, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if h := svcMissing.Health(); h.Phase != NodePhaseIncompatible || h.AdmitsWorkloads || len(h.MissingComponents) != 1 {
		t.Fatalf("missing crun = %+v, want incompatible + MissingComponents=[crun]", h)
	}
	if _, err := svcMissing.AssignDigestWorkload("p1", "c1", "img@sha256:aaa", "linux/arm64"); err == nil {
		t.Fatal("incompatible bundle accepted Pod")
	}

	// 3. Optional stats sampler disabled -> NodePhaseDegradedTelemetry (admits Pods, stats report unavailable).
	svcDegraded, err := InstallOrRestartHeadlessNode(t.TempDir(), bundleDir, "amd64", "boot-nosampler", manifest, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if h := svcDegraded.Health(); h.Phase != NodePhaseDegradedTelemetry || !h.AdmitsWorkloads || h.StatsAvailable {
		t.Fatalf("disabled sampler = %+v, want degraded-telemetry + admits + stats=false", h)
	}
	if _, err := svcDegraded.AssignDigestWorkload("p2", "c1", "img@sha256:bbb", "linux/amd64"); err != nil {
		t.Fatalf("degraded-telemetry should still admit Pods: %v", err)
	}
	if _, _, err := svcDegraded.ReadTaskStats("p2", "c1"); err == nil {
		t.Fatal("expected error reading stats when optional sampler is disabled")
	}

	// 4. Cross-architecture bundle mismatch (arm64 bundle on amd64 host) -> incompatible!
	_, armManifest := createTestHeadlessBundle(t, "arm64")
	svcArchMismatch, err := InstallOrRestartHeadlessNode(t.TempDir(), bundleDir, "amd64", "boot-mismatch", armManifest, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if h := svcArchMismatch.Health(); h.Phase != NodePhaseIncompatible || h.AdmitsWorkloads {
		t.Fatalf("arch-mismatched bundle = %+v, want incompatible", h)
	}
}
