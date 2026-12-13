package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testBuilderInventory() BuilderInventory {
	return BuilderInventory{
		SchemaVersion:             "micropod.builder-inventory/v1",
		Owner:                     "micropod-hvf-buildkitd",
		BuilderID:                 "hvf-buildkit-default",
		BinaryPath:                "/opt/micropod-oci/runner/bin/buildkitd",
		ConfigPath:                "/opt/micropod-oci/runner/buildkitd.toml",
		ControlSocket:             "/run/containerd/buildkitd.sock",
		PublicSocket:              "/var/lib/micropod/buildkit.sock",
		BuildKitVersion:           "v0.21.1",
		ContainerdVersion:         "v2.0.5",
		RuncVersion:               "v1.2.6",
		CacheStorePath:            "/var/lib/buildkit/cache.db",
		ImageStoreHandoff:         "containerd-local-namespace:moby",
		SupportedProtocols:        []string{"grpc-h2c", "session-hijack", "buildkit-control-v1"},
		SupportedExporters:        []string{"docker", "oci", "image", "local", "tar"},
		SupportedPlatforms:        []string{"linux/arm64", "linux/amd64"},
		MaxBuilderInstances:       1,
		ActiveBuilderInstances:    1,
		DuplicateBuildersDetected: 0,
		LegacyBuilderMigration:    "reuse-single-hvf-buildkitd-no-duplicate-utility-vm",
	}
}

type mockBuildExecutor struct {
	runFn func(ctx context.Context, req NativeBuildRequest, cb BuildExecutionCallbacks) BuildExecutionResult
}

func (m *mockBuildExecutor) Execute(ctx context.Context, req NativeBuildRequest, cb BuildExecutionCallbacks) BuildExecutionResult {
	return m.runFn(ctx, req, cb)
}

func TestBuildJobsInventoryValidationAndNativeBuildxParity(t *testing.T) {
	inv := testBuilderInventory()
	if err := inv.Validate(); err != nil {
		t.Fatalf("valid inventory rejected: %v", err)
	}
	dupInv := inv
	dupInv.DuplicateBuildersDetected = 1
	if err := dupInv.Validate(); err == nil {
		t.Fatal("duplicate builder inventory accepted, want error")
	}

	exec := &mockBuildExecutor{
		runFn: func(ctx context.Context, req NativeBuildRequest, cb BuildExecutionCallbacks) BuildExecutionResult {
			cb.AcquireSource(req.SourceDigest)
			cb.HoldCacheRef("cache-ref-" + req.JobID)
			cb.RegisterSession("sess-" + req.JobID)
			cb.SetPhase(BuildPhaseRunning)
			cb.EmitProgress(BuildProgressEvent{Kind: "vertex", Phase: string(BuildPhaseRunning), VertexID: "v1", Name: "RUN build", Percent: 50})
			cb.SetPhase(BuildPhaseExporting)
			out := BuildOutputDescriptor{
				Digest:         ComputeImmutableOutputDigest(req, req.Platforms[0]),
				ConfigDigest:   "sha256:cfg-" + req.Platforms[0],
				MediaType:      "application/vnd.oci.image.manifest.v1+json",
				Size:           4096,
				Platform:       req.Platforms[0],
				LoadedImageRef: req.Outputs[0].Name,
			}
			cb.EmitProgress(BuildProgressEvent{Kind: "result", Phase: string(BuildPhaseExporting), Name: out.Digest, Percent: 100})
			return BuildExecutionResult{Outputs: []BuildOutputDescriptor{out}, ExitCode: 0}
		},
	}

	dir := t.TempDir()
	mgr, err := NewBuildJobManager(dir, inv, BuildAdmissionPolicy{}, exec)
	if err != nil {
		t.Fatalf("NewBuildJobManager: %v", err)
	}

	base := NativeBuildRequest{
		SourceDigest:     "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Frontend:         "dockerfile.v0",
		Target:           "release",
		Platforms:        []string{"linux/arm64"},
		BuildArgs:        map[string]string{"VERSION": "1.2.3"},
		Outputs:          []BuildOutputSpec{{Type: "docker", Name: "app:dev", Load: true}},
		SessionGrants:    BuildSessionGrant{SecretIDs: []string{"npmrc"}},
		SecretValues:     map[string]string{"npmrc": "super-secret-token-never-persist"},
		DisconnectPolicy: BuildDisconnectCancel,
	}

	nativeReq := base
	nativeReq.JobID = "job-native-1"
	nativeReq.ClientOrigin = BuildOriginNativeAPI

	buildxReq := base
	buildxReq.JobID = "job-buildx-1"
	buildxReq.ClientOrigin = BuildOriginBuildxAdapter

	if _, err := mgr.Submit(nativeReq); err != nil {
		t.Fatalf("submit native: %v", err)
	}
	if _, err := mgr.Submit(buildxReq); err != nil {
		t.Fatalf("submit buildx: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r1, err := mgr.Wait(ctx, nativeReq.JobID)
	if err != nil {
		t.Fatalf("wait native: %v", err)
	}
	r2, err := mgr.Wait(ctx, buildxReq.JobID)
	if err != nil {
		t.Fatalf("wait buildx: %v", err)
	}
	if r1.Phase != BuildPhaseCompleted || r2.Phase != BuildPhaseCompleted {
		t.Fatalf("phases = (%s, %s), want completed", r1.Phase, r2.Phase)
	}
	if len(r1.Outputs) != 1 || len(r2.Outputs) != 1 || r1.Outputs[0].Digest != r2.Outputs[0].Digest {
		t.Fatalf("native/buildx output mismatch: %+v vs %+v", r1.Outputs, r2.Outputs)
	}

	// Secret values MUST NOT appear anywhere in persisted build-jobs.json.
	persisted, err := os.ReadFile(filepath.Join(dir, "build-jobs.json"))
	if err != nil {
		t.Fatalf("read persisted jobs: %v", err)
	}
	if strings.Contains(string(persisted), "super-secret-token-never-persist") {
		t.Fatal("secret value leaked into persisted build-jobs.json")
	}

	// Verify zero active sessions or cache refs leaked after completion.
	sum := mgr.BaselineSummary()
	if sum.ActiveJobs != 0 || sum.ActiveSessions != 0 || sum.ActiveCacheRefs != 0 {
		t.Fatalf("leaked resources after completion: %+v", sum)
	}
}

func TestBuildJobsFairAdmissionAndBoundedStalledSubscriber(t *testing.T) {
	var inFlight atomic.Int32
	var maxSeen atomic.Int32
	release := make(chan struct{})
	started := make(chan string, 8)

	exec := &mockBuildExecutor{
		runFn: func(ctx context.Context, req NativeBuildRequest, cb BuildExecutionCallbacks) BuildExecutionResult {
			cur := inFlight.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			cb.AcquireSource(req.SourceDigest)
			started <- req.JobID
			// Emit 200 progress events while a subscriber with buffer=4 is completely stalled!
			for i := 0; i < 200; i++ {
				cb.EmitProgress(BuildProgressEvent{Kind: "vertex", Phase: string(BuildPhaseRunning), VertexID: fmt.Sprintf("v-%d", i), Percent: i % 100})
			}
			<-release
			return BuildExecutionResult{
				Outputs:  []BuildOutputDescriptor{{Digest: ComputeImmutableOutputDigest(req, "linux/arm64"), MediaType: "application/vnd.oci.image.manifest.v1+json", Size: 1024, Platform: "linux/arm64"}},
				ExitCode: 0,
			}
		},
	}

	policy := BuildAdmissionPolicy{
		MaxConcurrentBuilds: 2,
		MaxTotalMemoryBytes: 2 << 30,
		MaxTotalCPUs:        4,
		MaxSubscriberBuffer: 4,
	}
	mgr, err := NewBuildJobManager(t.TempDir(), testBuilderInventory(), policy, exec)
	if err != nil {
		t.Fatalf("NewBuildJobManager: %v", err)
	}

	// Submit 4 concurrent jobs sharing the same immutable source digest; admission must cap active <= 2.
	var stalledSub *BuildSubscriber
	for i := 0; i < 4; i++ {
		req := NativeBuildRequest{
			JobID:        fmt.Sprintf("concurrent-%d", i),
			ClientOrigin: BuildOriginNativeAPI,
			SourceDigest: "sha256:sharedsource0000000000000000000000000000000000000000000000000000",
			Platforms:    []string{"linux/arm64"},
			Outputs:      []BuildOutputSpec{{Type: "docker", Name: fmt.Sprintf("img:%d", i), Load: true}},
			Limits:       BuildResourceLimits{MaxCPUs: 1.5, MaxMemoryBytes: 512 << 20},
		}
		if _, err := mgr.Submit(req); err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
		if i == 0 {
			stalledSub, err = mgr.Subscribe(req.JobID, 4)
			if err != nil {
				t.Fatalf("subscribe: %v", err)
			}
		}
	}

	// Wait for first 2 jobs to start (and emit all 200 events without deadlocking stalledSub).
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for admitted build jobs to start (possible subscriber deadlock)")
		}
	}
	// Let any waiting goroutine settle, verify concurrency never exceeds 2.
	time.Sleep(40 * time.Millisecond)
	if got := maxSeen.Load(); got > 2 {
		t.Fatalf("max concurrent builds = %d, want <= 2", got)
	}

	// Unblock all builds and wait for completion.
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < 4; i++ {
		rec, err := mgr.Wait(ctx, fmt.Sprintf("concurrent-%d", i))
		if err != nil || rec.Phase != BuildPhaseCompleted {
			t.Fatalf("job %d: rec=%+v err=%v", i, rec, err)
		}
	}

	// Verify stalled subscriber shed excess events instead of growing memory unboundedly.
	if stalledSub.DroppedEvents() == 0 {
		t.Fatal("expected stalled subscriber with buffer=4 to drop events among 200 emitted")
	}
	sum := mgr.BaselineSummary()
	if sum.PeakConcurrentJobs > 2 {
		t.Fatalf("PeakConcurrentJobs = %d, want <= 2", sum.PeakConcurrentJobs)
	}
	if sum.SharedSourceAcquisitions == 0 {
		t.Fatalf("expected immutable source sharing hits across concurrent builds: %+v", sum)
	}
}

func TestBuildJobsCancelDetachAndRestartReconciliation(t *testing.T) {
	inRun := make(chan struct{}, 2)
	exec := &mockBuildExecutor{
		runFn: func(ctx context.Context, req NativeBuildRequest, cb BuildExecutionCallbacks) BuildExecutionResult {
			cb.HoldCacheRef("ref-" + req.JobID)
			cb.RegisterSession("sess-" + req.JobID)
			cb.SetPhase(BuildPhaseRunning)
			if req.JobID == "job-cancel" {
				inRun <- struct{}{}
				<-ctx.Done()
				return BuildExecutionResult{ExitCode: 130, Err: ctx.Err()}
			}
			if req.JobID == "job-detach" {
				time.Sleep(50 * time.Millisecond)
				return BuildExecutionResult{
					Outputs:  []BuildOutputDescriptor{{Digest: ComputeImmutableOutputDigest(req, "linux/arm64"), MediaType: "application/vnd.oci.image.manifest.v1+json", Size: 2048, Platform: "linux/arm64"}},
					ExitCode: 0,
				}
			}
			// Nonzero executor failure must NEVER become completed.
			return BuildExecutionResult{
				Outputs:  []BuildOutputDescriptor{{Digest: "sha256:partial"}},
				ExitCode: 2,
				Err:      errors.New("RUN step exited 2"),
			}
		},
	}

	dir := t.TempDir()
	mgr, err := NewBuildJobManager(dir, testBuilderInventory(), BuildAdmissionPolicy{}, exec)
	if err != nil {
		t.Fatalf("NewBuildJobManager: %v", err)
	}

	// 1. Cancel-on-disconnect during RUN cleans up sessions and cache refs completely.
	_, err = mgr.Submit(NativeBuildRequest{
		JobID:            "job-cancel",
		SourceDigest:     "sha256:aaa",
		Outputs:          []BuildOutputSpec{{Type: "docker", Name: "cancel:dev", Load: true}},
		DisconnectPolicy: BuildDisconnectCancel,
	})
	if err != nil {
		t.Fatal(err)
	}
	<-inRun
	pol, err := mgr.ClientDisconnect("job-cancel")
	if err != nil || pol != BuildDisconnectCancel {
		t.Fatalf("ClientDisconnect cancel: pol=%s err=%v", pol, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	recCancel, err := mgr.Wait(ctx, "job-cancel")
	if err != nil || recCancel.Phase != BuildPhaseCancelled {
		t.Fatalf("expected cancelled job, got %+v err=%v", recCancel, err)
	}

	// 2. Detach-on-disconnect completes durably in background.
	_, err = mgr.Submit(NativeBuildRequest{
		JobID:            "job-detach",
		SourceDigest:     "sha256:bbb",
		Outputs:          []BuildOutputSpec{{Type: "docker", Name: "detach:dev", Load: true}},
		DisconnectPolicy: BuildDisconnectDetach,
	})
	if err != nil {
		t.Fatal(err)
	}
	pol, err = mgr.ClientDisconnect("job-detach")
	if err != nil || pol != BuildDisconnectDetach {
		t.Fatalf("ClientDisconnect detach: pol=%s err=%v", pol, err)
	}
	recDetach, err := mgr.Wait(ctx, "job-detach")
	if err != nil || recDetach.Phase != BuildPhaseCompleted {
		t.Fatalf("expected detached job completed, got %+v err=%v", recDetach, err)
	}

	// 3. Nonzero executor exit cannot be reported as completed even if partial outputs returned.
	_, err = mgr.Submit(NativeBuildRequest{
		JobID:        "job-fail",
		SourceDigest: "sha256:ccc",
		Outputs:      []BuildOutputSpec{{Type: "docker", Name: "fail:dev", Load: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	recFail, err := mgr.Wait(ctx, "job-fail")
	if err != nil || recFail.Phase != BuildPhaseFailed || recFail.ExitCode != 2 || len(recFail.Outputs) != 0 {
		t.Fatalf("nonzero executor result mishandled: %+v err=%v", recFail, err)
	}

	// Verify zero active sessions or held cache refs remain.
	sum := mgr.BaselineSummary()
	if sum.ActiveSessions != 0 || sum.ActiveCacheRefs != 0 {
		t.Fatalf("leaked resources after cancel/fail: %+v", sum)
	}

	// 4. Simulate builder crash while an exporting job was persisted mid-flight.
	var persisted []*BuildJobRecord
	raw, err := os.ReadFile(filepath.Join(dir, "build-jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	persisted = append(persisted, &BuildJobRecord{
		JobID:         "job-crashed-export",
		WorkerID:      "hvf-buildkit-default",
		Phase:         BuildPhaseExporting,
		CreatedAt:     time.Now().UTC(),
		HeldCacheRefs: []string{"stale-ref-1"},
		LiveSessions:  []string{"stale-sess-1"},
		Request: NativeBuildRequest{
			APIVersion:   "micropod.build/v1",
			JobID:        "job-crashed-export",
			SourceDigest: "sha256:ddd",
			Outputs:      []BuildOutputSpec{{Type: "image", Name: "ghcr.io/org/app:v1", Push: true}},
		},
	})
	patched, _ := json.MarshalIndent(persisted, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "build-jobs.json"), patched, 0600); err != nil {
		t.Fatal(err)
	}

	// Restart manager: terminal history stays intact; crashed export becomes outcome_unknown without republishing.
	var executedAfterRestart atomic.Int32
	restartExec := &mockBuildExecutor{
		runFn: func(ctx context.Context, req NativeBuildRequest, cb BuildExecutionCallbacks) BuildExecutionResult {
			executedAfterRestart.Add(1)
			return BuildExecutionResult{ExitCode: 0}
		},
	}
	restarted, err := NewBuildJobManager(dir, testBuilderInventory(), BuildAdmissionPolicy{}, restartExec)
	if err != nil {
		t.Fatalf("restart manager: %v", err)
	}
	if executedAfterRestart.Load() != 0 {
		t.Fatalf("restart blindly re-executed %d jobs", executedAfterRestart.Load())
	}

	prevDetach, err := restarted.Get("job-detach")
	if err != nil || prevDetach.Phase != BuildPhaseCompleted {
		t.Fatalf("terminal history lost across restart: %+v err=%v", prevDetach, err)
	}
	crashed, err := restarted.Get("job-crashed-export")
	if err != nil {
		t.Fatalf("get crashed job: %v", err)
	}
	if crashed.Phase != BuildPhaseOutcomeUnknown || !crashed.NeedsReconciliation {
		t.Fatalf("crashed exporting job = %+v, want outcome_unknown + NeedsReconciliation", crashed)
	}
	if len(crashed.HeldCacheRefs) != 0 || len(crashed.LiveSessions) != 0 {
		t.Fatalf("stale refs/sessions not purged on restart: %+v", crashed)
	}
}
