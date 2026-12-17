package micropod

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"

	"connectrpc.com/connect"
	micropodv1 "github.com/castlemilk/micropod/sdk/go/gen/micropod/v1"
	"github.com/castlemilk/micropod/sdk/go/gen/micropod/v1/micropodv1connect"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// controlPlane answers every CacheService, RigService and TelemetryService
// RPC with a message that carries what it was asked, and records each call.
type controlPlane struct {
	micropodv1connect.UnimplementedCacheServiceHandler
	micropodv1connect.UnimplementedRigServiceHandler
	micropodv1connect.UnimplementedTelemetryServiceHandler
	mu     sync.Mutex
	called []string
}

func (c *controlPlane) saw(procedure string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.called = append(c.called, procedure)
}

func (c *controlPlane) GetCacheStatus(_ context.Context, r *connect.Request[micropodv1.GetCacheStatusRequest]) (*connect.Response[micropodv1.CacheStatus], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.CacheStatus{PolicyDigest: "75abc5e1efc67ade", Units: []*micropodv1.CacheUnit{{Scope: "s", Unit: "gomod", Bytes: 1 << 40}}}), nil
}

func (c *controlPlane) ListCacheUnits(_ context.Context, r *connect.Request[micropodv1.ListCacheUnitsRequest]) (*connect.Response[micropodv1.ListCacheUnitsResponse], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.ListCacheUnitsResponse{Units: []*micropodv1.CacheUnit{{Scope: r.Msg.GetScope()}}}), nil
}

func (c *controlPlane) ExplainContainerCache(_ context.Context, r *connect.Request[micropodv1.ContainerRef]) (*connect.Response[micropodv1.ContainerCacheExplain], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.ContainerCacheExplain{ContainerName: r.Msg.GetId()}), nil
}

func (c *controlPlane) SampleCacheDedupe(_ context.Context, r *connect.Request[micropodv1.SampleCacheDedupeRequest]) (*connect.Response[micropodv1.CacheDedupeSample], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.CacheDedupeSample{BucketsSampled: int32(r.Msg.GetBuckets())}), nil
}

func (c *controlPlane) PruneCaches(_ context.Context, r *connect.Request[micropodv1.PruneCachesRequest]) (*connect.Response[micropodv1.PruneCachesResponse], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.PruneCachesResponse{DryRun: !r.Msg.GetApply()}), nil
}

func (c *controlPlane) GetCachePolicy(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.CachePolicy], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.CachePolicy{Mode: "auto"}), nil
}

func (c *controlPlane) SetCachePolicy(_ context.Context, r *connect.Request[micropodv1.SetCachePolicyRequest]) (*connect.Response[micropodv1.SetCachePolicyResponse], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.SetCachePolicyResponse{Policy: &micropodv1.CachePolicy{MaxAgeDays: proto32(int32(r.Msg.GetMaxAgeDays()))}}), nil
}

func (c *controlPlane) GetCachePressure(_ context.Context, r *connect.Request[micropodv1.GetCachePressureRequest]) (*connect.Response[micropodv1.CachePressure], error) {
	c.saw(r.Spec().Procedure)
	state := "ok"
	if r.Msg.GetMeasure() {
		state = "critical"
	}
	return connect.NewResponse(&micropodv1.CachePressure{State: state, ReclaimableBytes: 1 << 30}), nil
}

func (c *controlPlane) TrimCaches(_ context.Context, r *connect.Request[micropodv1.TrimCachesRequest]) (*connect.Response[micropodv1.PruneCachesResponse], error) {
	c.saw(r.Spec().Procedure)
	reached := r.Msg.GetTargetFreeBytes() > 0
	return connect.NewResponse(&micropodv1.PruneCachesResponse{DryRun: !r.Msg.GetApply(), TargetReached: &reached}), nil
}

func (c *controlPlane) ReclaimCacheDisks(_ context.Context, r *connect.Request[micropodv1.ReclaimCacheDisksRequest]) (*connect.Response[micropodv1.ReclaimCacheDisksResponse], error) {
	c.saw(r.Spec().Procedure)
	disks := []*micropodv1.CacheDiskReclaim{{Disk: "cache", Ranges: int32(r.Msg.GetBudgetSeconds()), Complete: true}}
	if r.Msg.GetSystem() {
		disks = append(disks, &micropodv1.CacheDiskReclaim{Disk: "system"})
	}
	return connect.NewResponse(&micropodv1.ReclaimCacheDisksResponse{DiscardedBytes: 1 << 30, Disks: disks}), nil
}

func (c *controlPlane) ExplainCacheUnit(_ context.Context, r *connect.Request[micropodv1.ExplainCacheUnitRequest]) (*connect.Response[micropodv1.CacheUnitExplain], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.CacheUnitExplain{Usage: &micropodv1.CacheUnit{Scope: r.Msg.GetScope(), Unit: r.Msg.GetUnit()}, Evictable: "live-trim"}), nil
}

func (c *controlPlane) GetCacheRecommendations(_ context.Context, r *connect.Request[micropodv1.GetCacheRecommendationsRequest]) (*connect.Response[micropodv1.CacheRecommendations], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.CacheRecommendations{
		Score: 84,
		Recommendations: []*micropodv1.AccelerationRecommendation{{
			Id:       "align-go-versions",
			Category: r.Msg.GetCategory(),
			Impact:   r.Msg.GetImpact(),
		}},
	}), nil
}

func (c *controlPlane) GetStaleVolumes(_ context.Context, r *connect.Request[micropodv1.GetStaleVolumesRequest]) (*connect.Response[micropodv1.StaleVolumesReport], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.StaleVolumesReport{
		StaleCount:         1,
		ReusableCacheCount: 2,
		Stale:              []*micropodv1.StaleVolumeRow{{Name: "tel-old", SizeBytes: 4096}},
	}), nil
}

func (c *controlPlane) PruneStaleVolumes(_ context.Context, r *connect.Request[micropodv1.PruneStaleVolumesRequest]) (*connect.Response[micropodv1.PruneStaleVolumesResponse], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.PruneStaleVolumesResponse{
		DryRun:             !r.Msg.GetApply(),
		KeepCaches:         r.Msg.GetKeepCaches(),
		ReclaimedBytes:     4096,
		KeptReusableCaches: 2,
	}), nil
}

func (c *controlPlane) GetRigHealth(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.RigHealth], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.RigHealth{Hvf: &micropodv1.RigHVFHealth{Phase: "running"}}), nil
}

func (c *controlPlane) GetRigMode(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.RigMode], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.RigMode{Mode: "container"}), nil
}

func (c *controlPlane) SetRigMode(_ context.Context, r *connect.Request[micropodv1.SetRigModeRequest]) (*connect.Response[micropodv1.RigMode], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.RigMode{Mode: r.Msg.GetMode()}), nil
}

func (c *controlPlane) GetHVFUpdateStatus(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.HVFUpdateStatus], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.HVFUpdateStatus{AvailableVersions: []string{"0.15.0"}}), nil
}

func (c *controlPlane) ApplyHVFUpdate(_ context.Context, r *connect.Request[micropodv1.HVFUpdateRequest]) (*connect.Response[micropodv1.HVFUpdateResult], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.HVFUpdateResult{Action: "noop"}), nil
}

func (c *controlPlane) RollbackHVFUpdate(_ context.Context, r *connect.Request[micropodv1.HVFUpdateRequest]) (*connect.Response[micropodv1.HVFUpdateResult], error) {
	c.saw(r.Spec().Procedure)
	if !r.Msg.GetForce() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, nil)
	}
	return connect.NewResponse(&micropodv1.HVFUpdateResult{Action: "rolled_back"}), nil
}

func (c *controlPlane) GetMachineStatus(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.HVFMachineStatus], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.HVFMachineStatus{Phase: "running"}), nil
}

func (c *controlPlane) GetMachineCapacity(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.MachineCapacity], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.MachineCapacity{Cpus: 16, Headroom: &micropodv1.MachineHeadroom{Containers: 28, LimitedBy: "cpu"}}), nil
}

func (c *controlPlane) ControlMachine(_ context.Context, r *connect.Request[micropodv1.ControlMachineRequest]) (*connect.Response[micropodv1.HVFMachineStatus], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.HVFMachineStatus{Phase: map[string]string{"stop": "stopped"}[r.Msg.GetAction()], StoppedOnRequest: r.Msg.GetAction() == "stop"}), nil
}

func (c *controlPlane) SetMachineAutostart(_ context.Context, r *connect.Request[micropodv1.SetMachineAutostartRequest]) (*connect.Response[micropodv1.HVFMachineStatus], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.HVFMachineStatus{Autostart: &micropodv1.HVFMachineAutostart{Enabled: r.Msg.GetEnabled()}}), nil
}

func (c *controlPlane) SetupMachine(_ context.Context, r *connect.Request[micropodv1.SetupMachineRequest]) (*connect.Response[micropodv1.SetupMachineResult], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.SetupMachineResult{Ok: true, Steps: []*micropodv1.SetupMachineStep{{Id: "disk", State: "kept", Detail: r.Msg.GetDiskFrom()}}}), nil
}

func (c *controlPlane) GetMachineResources(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.MachineResources], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.MachineResources{Phase: "running", Resources: []*micropodv1.MachineResource{{Name: "cpus", Unit: "vcpus", Configured: 16, Min: 1, Max: 18, Applies: "restart"}}}), nil
}

func (c *controlPlane) SetMachineResources(_ context.Context, r *connect.Request[micropodv1.SetMachineResourcesRequest]) (*connect.Response[micropodv1.SetMachineResourcesResult], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.SetMachineResourcesResult{Changes: []string{fmt.Sprintf("vCPUs 16 → %d at the next restart", r.Msg.GetCpus())}}), nil
}

func (c *controlPlane) GetMachineVolumes(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.MachineVolumes], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.MachineVolumes{Version: 1, Live: true, Shares: []*micropodv1.MachineVolumeShare{{Name: "gamma-1", Status: "mounted", Mounted: true}}}), nil
}

func (c *controlPlane) UpsertMachineVolumeShare(_ context.Context, r *connect.Request[micropodv1.UpsertMachineVolumeShareRequest]) (*connect.Response[micropodv1.UpsertMachineVolumeShareResult], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.UpsertMachineVolumeShareResult{Share: &micropodv1.MachineVolumeShare{Name: r.Msg.GetName(), HostPath: r.Msg.GetHostPath()}, RestartRequired: true}), nil
}

func (c *controlPlane) RemoveMachineVolumeShare(_ context.Context, r *connect.Request[micropodv1.RemoveMachineVolumeShareRequest]) (*connect.Response[micropodv1.RemoveMachineVolumeShareResult], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.RemoveMachineVolumeShareResult{RemovedShare: r.Msg.GetName()}), nil
}

func (c *controlPlane) UpsertMachineVolumeGrant(_ context.Context, r *connect.Request[micropodv1.UpsertMachineVolumeGrantRequest]) (*connect.Response[micropodv1.UpsertMachineVolumeGrantResult], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.UpsertMachineVolumeGrantResult{Grant: &micropodv1.MachineVolumeGrant{Id: r.Msg.GetId(), Source: r.Msg.GetSource()}, HotReloaded: true}), nil
}

func (c *controlPlane) RevokeMachineVolumeGrant(_ context.Context, r *connect.Request[micropodv1.RevokeMachineVolumeGrantRequest]) (*connect.Response[micropodv1.RevokeMachineVolumeGrantResult], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.RevokeMachineVolumeGrantResult{RevokedId: r.Msg.GetId(), HotReloaded: true}), nil
}

func (c *controlPlane) ExplainMachineVolumes(_ context.Context, r *connect.Request[micropodv1.ExplainMachineVolumesRequest]) (*connect.Response[micropodv1.ExplainMachineVolumesResult], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.ExplainMachineVolumesResult{Trusted: r.Msg.GetTrusted(), Matches: []*micropodv1.MatchedMachineVolumeGrant{{Id: "sfh-datasets", EffectiveReadOnly: !r.Msg.GetTrusted()}}}), nil
}

func (c *controlPlane) GetRigDrain(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.RigDrainStatus], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.RigDrainStatus{Draining: false, Drained: true, Summary: "active"}), nil
}

func (c *controlPlane) DrainRig(_ context.Context, r *connect.Request[micropodv1.DrainRigRequest]) (*connect.Response[micropodv1.RigDrainStatus], error) {
	c.saw(r.Spec().Procedure)
	reason := r.Msg.GetReason()
	return connect.NewResponse(&micropodv1.RigDrainStatus{Draining: true, Drained: true, Reason: &reason, Summary: "drained"}), nil
}

func (c *controlPlane) ReleaseRigDrain(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.RigDrainStatus], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.RigDrainStatus{Draining: false, Drained: true, Summary: "active"}), nil
}

func (c *controlPlane) GetMachineProfile(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.MachineProfile], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.MachineProfile{SchemaVersion: 1, RequiredHostPorts: &micropodv1.MachineProfilePorts{Configured: []uint32{7000}}}), nil
}

func (c *controlPlane) ApplyMachineProfile(_ context.Context, r *connect.Request[micropodv1.ApplyMachineProfileRequest]) (*connect.Response[micropodv1.MachineProfile], error) {
	c.saw(r.Spec().Procedure)
	names := r.Msg.GetProfile().GetImageNames()
	return connect.NewResponse(&micropodv1.MachineProfile{
		SchemaVersion: 1, Changed: true,
		ImageNames: &micropodv1.MachineProfileSetting{Desired: &names, Configured: names, Changed: true},
		Restart:    &micropodv1.MachineProfileRestart{Requested: r.Msg.GetRestartIfNeeded(), IfIdle: r.Msg.GetIfIdle()},
	}), nil
}

func (c *controlPlane) ListEngineContainerStats(_ context.Context, r *connect.Request[micropodv1.EngineStatsQuery]) (*connect.Response[micropodv1.EngineContainerStatsList], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.EngineContainerStatsList{Containers: []*micropodv1.EngineContainerStats{{Id: "c1", Family: r.Msg.GetFamily()}}}), nil
}

func (c *controlPlane) GetEngineContainerStats(_ context.Context, r *connect.Request[micropodv1.GetEngineContainerStatsRequest]) (*connect.Response[micropodv1.EngineContainerStatsReply], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.EngineContainerStatsReply{IntervalSeconds: float64(r.Msg.GetQuery().GetStepSeconds()), Container: &micropodv1.EngineContainerStats{Id: r.Msg.GetId()}}), nil
}

func (c *controlPlane) ListEngineFamilyStats(_ context.Context, r *connect.Request[micropodv1.EngineStatsQuery]) (*connect.Response[micropodv1.EngineFamilyStatsList], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.EngineFamilyStatsList{Families: []*micropodv1.EngineFamilyStats{{Name: r.Msg.GetFamily(), Running: 2}}}), nil
}

func (c *controlPlane) GetEngineMachineStats(_ context.Context, r *connect.Request[micropodv1.EngineStatsQuery]) (*connect.Response[micropodv1.EngineMachineStatsReply], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.EngineMachineStatsReply{SampledUnixMs: r.Msg.GetAfterUnixMs() + 1}), nil
}

func (c *controlPlane) GetTelemetryHealth(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.TelemetryHealth], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.TelemetryHealth{Verdict: "healthy"}), nil
}

func (c *controlPlane) ListTelemetryIssues(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.TelemetryIssues], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.TelemetryIssues{Issues: []*micropodv1.TelemetryIssue{{Status: 500}}}), nil
}

func (c *controlPlane) GetTraces(_ context.Context, r *connect.Request[micropodv1.Empty]) (*connect.Response[micropodv1.TelemetryTraces], error) {
	c.saw(r.Spec().Procedure)
	return connect.NewResponse(&micropodv1.TelemetryTraces{OtlpJson: []byte(`{"resourceSpans":[]}`)}), nil
}

func proto32(v int32) *int32 { return &v }

func declared(t *testing.T, files ...protoreflect.FileDescriptor) []string {
	t.Helper()
	var out []string
	for _, f := range files {
		for i := 0; i < f.Services().Len(); i++ {
			s := f.Services().Get(i)
			for j := 0; j < s.Methods().Len(); j++ {
				out = append(out, "/"+string(s.FullName())+"/"+string(s.Methods().Get(j).Name()))
			}
		}
	}
	sort.Strings(out)
	return out
}

// Every CacheService, RigService and TelemetryService RPC the protos declare
// is reachable through the SDK's Client, in binary protobuf and proto-JSON,
// and carries its request and reply intact (backlog B38).
func TestClientReachesEveryControlPlaneRPC(t *testing.T) {
	for _, codec := range []struct {
		name string
		opts []connect.ClientOption
	}{{"proto", nil}, {"json", []connect.ClientOption{connect.WithProtoJSON()}}} {
		t.Run(codec.name, func(t *testing.T) {
			impl := &controlPlane{}
			mux := http.NewServeMux()
			for _, mount := range []func() (string, http.Handler){
				func() (string, http.Handler) { return micropodv1connect.NewCacheServiceHandler(impl) },
				func() (string, http.Handler) { return micropodv1connect.NewRigServiceHandler(impl) },
				func() (string, http.Handler) { return micropodv1connect.NewTelemetryServiceHandler(impl) },
			} {
				path, handler := mount()
				mux.Handle(path, handler)
			}
			server := httptest.NewServer(mux)
			defer server.Close()
			c := NewClient(server.URL, WithConnectOptions(codec.opts...))
			ctx := context.Background()
			empty := func() *connect.Request[micropodv1.Empty] { return connect.NewRequest(&micropodv1.Empty{}) }
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}

			status, err := c.GetCacheStatus(ctx, connect.NewRequest(&micropodv1.GetCacheStatusRequest{}))
			must(err)
			if status.Msg.GetPolicyDigest() != "75abc5e1efc67ade" || status.Msg.GetUnits()[0].GetBytes() != 1<<40 {
				t.Fatalf("GetCacheStatus: %v", status.Msg)
			}
			units, err := c.ListCacheUnits(ctx, connect.NewRequest(&micropodv1.ListCacheUnitsRequest{Scope: "proj"}))
			must(err)
			if units.Msg.GetUnits()[0].GetScope() != "proj" {
				t.Fatalf("ListCacheUnits: %v", units.Msg)
			}
			explain, err := c.ExplainContainerCache(ctx, connect.NewRequest(&micropodv1.ContainerRef{Id: "web-1"}))
			must(err)
			if explain.Msg.GetContainerName() != "web-1" {
				t.Fatalf("ExplainContainerCache: %v", explain.Msg)
			}
			dedupe, err := c.SampleCacheDedupe(ctx, connect.NewRequest(&micropodv1.SampleCacheDedupeRequest{Buckets: 4}))
			must(err)
			if dedupe.Msg.GetBucketsSampled() != 4 {
				t.Fatalf("SampleCacheDedupe: %v", dedupe.Msg)
			}
			pruned, err := c.PruneCaches(ctx, connect.NewRequest(&micropodv1.PruneCachesRequest{}))
			must(err)
			if !pruned.Msg.GetDryRun() {
				t.Fatal("PruneCaches: an empty request must be a dry run")
			}
			_, err = c.GetCachePolicy(ctx, empty())
			must(err)
			days := uint32(41)
			saved, err := c.SetCachePolicy(ctx, connect.NewRequest(&micropodv1.SetCachePolicyRequest{MaxAgeDays: &days}))
			must(err)
			if saved.Msg.GetPolicy().GetMaxAgeDays() != 41 {
				t.Fatalf("SetCachePolicy: %v", saved.Msg)
			}
			pressure, err := c.GetCachePressure(ctx, connect.NewRequest(&micropodv1.GetCachePressureRequest{Measure: true}))
			must(err)
			if pressure.Msg.GetState() != "critical" || pressure.Msg.GetReclaimableBytes() != 1<<30 {
				t.Fatalf("GetCachePressure: %v", pressure.Msg)
			}
			free := uint64(12 << 30)
			trimmed, err := c.TrimCaches(ctx, connect.NewRequest(&micropodv1.TrimCachesRequest{TargetFreeBytes: &free}))
			must(err)
			if !trimmed.Msg.GetDryRun() || !trimmed.Msg.GetTargetReached() {
				t.Fatalf("TrimCaches: %v", trimmed.Msg)
			}
			system, budget := true, int64(90)
			reclaimed, err := c.ReclaimCacheDisks(ctx, connect.NewRequest(&micropodv1.ReclaimCacheDisksRequest{System: &system, BudgetSeconds: &budget}))
			must(err)
			if reclaimed.Msg.GetDiscardedBytes() != 1<<30 || len(reclaimed.Msg.GetDisks()) != 2 || reclaimed.Msg.GetDisks()[0].GetRanges() != 90 {
				t.Fatalf("ReclaimCacheDisks: %v", reclaimed.Msg)
			}
			unitExplain, err := c.ExplainCacheUnit(ctx, connect.NewRequest(&micropodv1.ExplainCacheUnitRequest{Scope: "ci", Unit: "gobuild"}))
			must(err)
			if unitExplain.Msg.GetUsage().GetUnit() != "gobuild" || unitExplain.Msg.GetEvictable() != "live-trim" {
				t.Fatalf("ExplainCacheUnit: %v", unitExplain.Msg)
			}
			cat, imp := "toolchains", "high"
			recs, err := c.GetCacheRecommendations(ctx, connect.NewRequest(&micropodv1.GetCacheRecommendationsRequest{Category: &cat, Impact: &imp}))
			must(err)
			if recs.Msg.GetScore() != 84 || len(recs.Msg.GetRecommendations()) != 1 || recs.Msg.GetRecommendations()[0].GetCategory() != "toolchains" {
				t.Fatalf("GetCacheRecommendations: %v", recs.Msg)
			}
			unusedFor := "72h"
			stale, err := c.GetStaleVolumes(ctx, connect.NewRequest(&micropodv1.GetStaleVolumesRequest{UnusedFor: &unusedFor, Measure: true}))
			must(err)
			if stale.Msg.GetStaleCount() != 1 || stale.Msg.GetReusableCacheCount() != 2 {
				t.Fatalf("GetStaleVolumes: %v", stale.Msg)
			}
			keepCaches := true
			prunedStale, err := c.PruneStaleVolumes(ctx, connect.NewRequest(&micropodv1.PruneStaleVolumesRequest{UnusedFor: &unusedFor, KeepCaches: &keepCaches}))
			must(err)
			if !prunedStale.Msg.GetDryRun() || !prunedStale.Msg.GetKeepCaches() || prunedStale.Msg.GetReclaimedBytes() != 4096 {
				t.Fatalf("PruneStaleVolumes: %v", prunedStale.Msg)
			}

			_, err = c.GetRigHealth(ctx, empty())
			must(err)
			_, err = c.GetRigMode(ctx, empty())
			must(err)
			mode, err := c.SetRigMode(ctx, connect.NewRequest(&micropodv1.SetRigModeRequest{Mode: "sandbox"}))
			must(err)
			if mode.Msg.GetMode() != "sandbox" {
				t.Fatalf("SetRigMode: %v", mode.Msg)
			}
			_, err = c.GetHVFUpdateStatus(ctx, empty())
			must(err)
			_, err = c.ApplyHVFUpdate(ctx, connect.NewRequest(&micropodv1.HVFUpdateRequest{}))
			must(err)
			if _, err = c.RollbackHVFUpdate(ctx, connect.NewRequest(&micropodv1.HVFUpdateRequest{})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("RollbackHVFUpdate without force: %v", err)
			}
			_, err = c.GetMachineStatus(ctx, empty())
			must(err)
			capacity, err := c.GetMachineCapacity(ctx, empty())
			must(err)
			if capacity.Msg.GetCpus() != 16 || capacity.Msg.GetHeadroom().GetContainers() != 28 {
				t.Fatalf("GetMachineCapacity: %v", capacity.Msg)
			}
			stopped, err := c.ControlMachine(ctx, connect.NewRequest(&micropodv1.ControlMachineRequest{Action: "stop"}))
			must(err)
			if !stopped.Msg.GetStoppedOnRequest() {
				t.Fatalf("ControlMachine: %v", stopped.Msg)
			}
			autostart, err := c.SetMachineAutostart(ctx, connect.NewRequest(&micropodv1.SetMachineAutostartRequest{Enabled: true}))
			must(err)
			if !autostart.Msg.GetAutostart().GetEnabled() {
				t.Fatalf("SetMachineAutostart: %v", autostart.Msg)
			}
			setup, err := c.SetupMachine(ctx, connect.NewRequest(&micropodv1.SetupMachineRequest{DiskFrom: "/base.ext4"}))
			must(err)
			if !setup.Msg.GetOk() || setup.Msg.GetSteps()[0].GetDetail() != "/base.ext4" {
				t.Fatalf("SetupMachine: %v", setup.Msg)
			}
			sizing, err := c.GetMachineResources(ctx, empty())
			must(err)
			if sizing.Msg.GetResources()[0].GetMax() != 18 {
				t.Fatalf("GetMachineResources: %v", sizing.Msg)
			}
			cpus := uint32(12)
			resized, err := c.SetMachineResources(ctx, connect.NewRequest(&micropodv1.SetMachineResourcesRequest{Cpus: &cpus, DryRun: true}))
			must(err)
			if resized.Msg.GetChanges()[0] != "vCPUs 16 → 12 at the next restart" {
				t.Fatalf("SetMachineResources: %v", resized.Msg)
			}
			vols, err := c.GetMachineVolumes(ctx, empty())
			must(err)
			if len(vols.Msg.GetShares()) != 1 || vols.Msg.GetShares()[0].GetName() != "gamma-1" {
				t.Fatalf("GetMachineVolumes: %v", vols.Msg)
			}
			upShare, err := c.UpsertMachineVolumeShare(ctx, connect.NewRequest(&micropodv1.UpsertMachineVolumeShareRequest{Name: "gamma-1", HostPath: "/Volumes/gamma-systems-1"}))
			must(err)
			if !upShare.Msg.GetRestartRequired() {
				t.Fatalf("UpsertMachineVolumeShare: %v", upShare.Msg)
			}
			upGrant, err := c.UpsertMachineVolumeGrant(ctx, connect.NewRequest(&micropodv1.UpsertMachineVolumeGrantRequest{Id: "sfh-datasets", Source: "share:gamma-1/sfh-next"}))
			must(err)
			if !upGrant.Msg.GetHotReloaded() {
				t.Fatalf("UpsertMachineVolumeGrant: %v", upGrant.Msg)
			}
			expVols, err := c.ExplainMachineVolumes(ctx, connect.NewRequest(&micropodv1.ExplainMachineVolumesRequest{Runner: "dorja-labs/sfh-next"}))
			must(err)
			if len(expVols.Msg.GetMatches()) != 1 || !expVols.Msg.GetMatches()[0].GetEffectiveReadOnly() {
				t.Fatalf("ExplainMachineVolumes: %v", expVols.Msg)
			}
			revGrant, err := c.RevokeMachineVolumeGrant(ctx, connect.NewRequest(&micropodv1.RevokeMachineVolumeGrantRequest{Id: "sfh-datasets"}))
			must(err)
			if revGrant.Msg.GetRevokedId() != "sfh-datasets" {
				t.Fatalf("RevokeMachineVolumeGrant: %v", revGrant.Msg)
			}
			rmShare, err := c.RemoveMachineVolumeShare(ctx, connect.NewRequest(&micropodv1.RemoveMachineVolumeShareRequest{Name: "gamma-1", Force: true}))
			must(err)
			if rmShare.Msg.GetRemovedShare() != "gamma-1" {
				t.Fatalf("RemoveMachineVolumeShare: %v", rmShare.Msg)
			}
			drSt, err := c.GetRigDrain(ctx, connect.NewRequest(&micropodv1.Empty{}))
			must(err)
			if drSt.Msg.GetDraining() {
				t.Fatalf("GetRigDrain: %v", drSt.Msg)
			}
			drStart, err := c.DrainRig(ctx, connect.NewRequest(&micropodv1.DrainRigRequest{Reason: "maintenance", TimeoutSeconds: 10}))
			must(err)
			if !drStart.Msg.GetDraining() || drStart.Msg.GetReason() != "maintenance" {
				t.Fatalf("DrainRig: %v", drStart.Msg)
			}
			drRel, err := c.ReleaseRigDrain(ctx, connect.NewRequest(&micropodv1.Empty{}))
			must(err)
			if drRel.Msg.GetDraining() {
				t.Fatalf("ReleaseRigDrain: %v", drRel.Msg)
			}

			profile, err := c.GetMachineProfile(ctx, connect.NewRequest(&micropodv1.Empty{}))
			must(err)
			if profile.Msg.GetSchemaVersion() != 1 || len(profile.Msg.GetRequiredHostPorts().GetConfigured()) != 1 {
				t.Fatalf("GetMachineProfile: %v", profile.Msg)
			}
			family := "family"
			applied, err := c.ApplyMachineProfile(ctx, connect.NewRequest(&micropodv1.ApplyMachineProfileRequest{
				Profile: &micropodv1.MachineProfileSpec{ImageNames: &family, RequiredHostPorts: []uint32{8080}}, RestartIfNeeded: true, IfIdle: true,
			}))
			must(err)
			if !applied.Msg.GetChanged() || applied.Msg.GetImageNames().GetConfigured() != "family" || !applied.Msg.GetRestart().GetIfIdle() {
				t.Fatalf("ApplyMachineProfile: %v", applied.Msg)
			}

			list, err := c.ListEngineContainerStats(ctx, connect.NewRequest(&micropodv1.EngineStatsQuery{Family: "job-1"}))
			must(err)
			if list.Msg.GetContainers()[0].GetFamily() != "job-1" {
				t.Fatalf("ListEngineContainerStats: %v", list.Msg)
			}
			one, err := c.GetEngineContainerStats(ctx, connect.NewRequest(&micropodv1.GetEngineContainerStatsRequest{Id: "web-1", Query: &micropodv1.EngineStatsQuery{StepSeconds: 30}}))
			must(err)
			if one.Msg.GetContainer().GetId() != "web-1" || one.Msg.GetIntervalSeconds() != 30 {
				t.Fatalf("GetEngineContainerStats: %v", one.Msg)
			}
			families, err := c.ListEngineFamilyStats(ctx, connect.NewRequest(&micropodv1.EngineStatsQuery{Family: "job-1"}))
			must(err)
			if families.Msg.GetFamilies()[0].GetName() != "job-1" || families.Msg.GetFamilies()[0].GetRunning() != 2 {
				t.Fatalf("ListEngineFamilyStats: %v", families.Msg)
			}
			machine, err := c.GetEngineMachineStats(ctx, connect.NewRequest(&micropodv1.EngineStatsQuery{AfterUnixMs: 1 << 40}))
			must(err)
			if machine.Msg.GetSampledUnixMs() != 1<<40+1 {
				t.Fatalf("GetEngineMachineStats: %v", machine.Msg)
			}

			_, err = c.GetTelemetryHealth(ctx, empty())
			must(err)
			_, err = c.ListTelemetryIssues(ctx, empty())
			must(err)
			traces, err := c.GetTraces(ctx, empty())
			must(err)
			if string(traces.Msg.GetOtlpJson()) != `{"resourceSpans":[]}` {
				t.Fatalf("GetTraces: %v", traces.Msg)
			}

			impl.mu.Lock()
			called := map[string]bool{}
			for _, p := range impl.called {
				called[p] = true
			}
			impl.mu.Unlock()
			var exercised []string
			for p := range called {
				exercised = append(exercised, p)
			}
			sort.Strings(exercised)
			want := declared(t, micropodv1.File_micropod_v1_cache_proto, micropodv1.File_micropod_v1_rig_proto,
				micropodv1.File_micropod_v1_telemetry_proto)
			if len(exercised) != len(want) {
				t.Fatalf("exercised %d RPCs, the protos declare %d:\n got %v\nwant %v", len(exercised), len(want), exercised, want)
			}
			for i := range want {
				if exercised[i] != want[i] {
					t.Fatalf("exercised %v, declared %v", exercised, want)
				}
			}
		})
	}
}
