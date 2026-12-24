package main

import (
	"context"
	"io"
	"testing"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestWave6AEffectiveMaxBytesClampsAndExpandsWithDiskSize(t *testing.T) {
	pol, err := parseCachePolicy([]byte(`{"maxBytes":21474836480,"minFreeBytes":6442450944}`)) // 20 GiB ceiling, 6 GiB reserve
	if err != nil {
		t.Fatalf("parse policy: %v", err)
	}
	// On a 31.5 GiB disk (Gamma-64GB), targetFree = 6 GiB + 3.15 GiB = 9.15 GiB.
	// With 4 GiB sealed Go store, headroom = 31.5 - 9.15 - 4.0 = 18.35 GiB < 20 GiB.
	total31 := uint64(31500) << 20
	sealed4 := uint64(4) << 30
	eff := cacheEffectiveMaxBytes(pol, total31, sealed4)
	want := total31 - cacheTargetFree(pol, total31) - sealed4
	if eff != want {
		t.Fatalf("effectiveMax on 31.5 GiB disk = %d, want %d (< 20 GiB static ceiling)", eff, want)
	}
	if eff >= pol.MaxBytes {
		t.Fatalf("expected effectiveMax (%d) < static maxBytes (%d)", eff, pol.MaxBytes)
	}

	// Once the disk grows to 64 GiB, headroom = 64 - 12 - 4 = 48 GiB >= 20 GiB:
	// effectiveMax automatically expands back to the full 20 GiB ceiling.
	total64 := uint64(64) << 30
	if got := cacheEffectiveMaxBytes(pol, total64, sealed4); got != pol.MaxBytes {
		t.Fatalf("effectiveMax after grow to 64 GiB = %d, want full policy maxBytes %d", got, pol.MaxBytes)
	}
}

func TestWave6AWarnZoneProactivelyTrimsIdleStoresWithoutCriticalShortfall(t *testing.T) {
	// 64 MiB disk, 4 MiB reserve -> targetFree = 8 MiB.
	// Put 57 MiB of stores on disk -> 7 MiB free: ABOVE reserve (4 MiB) but BELOW
	// warn targetFree (8 MiB). Use "global" for the large held L0 store (matching
	// real shared-L0 rigs where global/gomod+npm+pnpm exceeds 50% of budget):
	// Wave 6A must not let held "global" block trimming idle project stores, and
	// must proactively bring free space >= 8 MiB without a critical shortfall.
	r := newJanitorRig(t, 64*mib, 4*mib, `{}`)
	r.store("idle-old", "gomod", 6*mib, 2*time.Hour)
	r.store("global", "npm", 51*mib, time.Minute)
	pin, err := unitLock("global", "npm", false)
	if err != nil {
		t.Fatalf("lock global/npm: %v", err)
	}
	defer pin.Close()

	pol := r.eng.cachePolicy.get()
	total, free, ok := cacheDiskSpace()
	if !ok || free < cacheDiskReserve(pol, total) || free >= cacheTargetFree(pol, total) {
		t.Fatalf("setup invalid: total=%d free=%d reserve=%d target=%d",
			total, free, cacheDiskReserve(pol, total), cacheTargetFree(pol, total))
	}
	if !r.eng.janitorHasWork(pol, total, free, true) {
		t.Fatal("janitorHasWork = false in warn zone (reserve <= free < target), want true")
	}

	out := r.eng.runCacheJanitorPass(context.Background(), janitorTriggerTimer)
	if !out.ran {
		t.Fatal("expected warn-zone timer pass to run")
	}
	if out.freedBytes < 1*mib {
		t.Fatalf("expected warn-zone pass to trim idle store, freed=%d bytes", out.freedBytes)
	}
	if r.free() < cacheTargetFree(pol, total) {
		t.Fatalf("expected free space %d >= warn target %d after pass", r.free(), cacheTargetFree(pol, total))
	}
	if out.short {
		t.Fatalf("warn-zone pass must not record a critical shortfall when disk is above reserve")
	}
}

func TestWave6AOSDiskGCPolicyWatermarks(t *testing.T) {
	const gib = uint64(1 << 30)

	// 128 GiB OS disk (Gamma-128GB): soft < 19.2 GiB (15%), hard < 12.8 GiB (10%), target = 32 GiB (25%).
	if p := osDiskGCPolicy(128*gib, 40*gib); p.level != osDiskGCOK {
		t.Fatalf("128 GiB with 40 GiB free: level=%v, want ok", p.level)
	}
	pSoft := osDiskGCPolicy(128*gib, 16*gib)
	if pSoft.level != osDiskGCSoft || pSoft.targetFree != 32*gib || pSoft.buildPruneAll {
		t.Fatalf("128 GiB with 16 GiB free: got %+v, want soft target=32GiB buildPruneAll=false", pSoft)
	}
	pHard := osDiskGCPolicy(128*gib, 10*gib)
	if pHard.level != osDiskGCHard || !pHard.buildPruneAll || pHard.imageGraceAge != 5*time.Minute {
		t.Fatalf("128 GiB with 10 GiB free: got %+v, want hard buildPruneAll=true grace=5m", pHard)
	}

	// 64 GiB OS disk (Gamma-64GB): soft floor = max(9.6 GiB, 12 GiB) = 12 GiB.
	if p := osDiskGCPolicy(64*gib, 11*gib); p.level != osDiskGCSoft {
		t.Fatalf("64 GiB with 11 GiB free: level=%v, want soft", p.level)
	}
	if p := osDiskGCPolicy(64*gib, 5*gib); p.level != osDiskGCHard {
		t.Fatalf("64 GiB with 5 GiB free: level=%v, want hard", p.level)
	}
}

type fakeOSGCPruneStream struct {
	records []*control.UsageRecord
	idx     int
}

func (f *fakeOSGCPruneStream) Recv() (*control.UsageRecord, error) {
	if f.idx >= len(f.records) {
		return nil, io.EOF
	}
	r := f.records[f.idx]
	f.idx++
	return r, nil
}
func (f *fakeOSGCPruneStream) Header() (metadata.MD, error) { return nil, nil }
func (f *fakeOSGCPruneStream) Trailer() metadata.MD         { return nil }
func (f *fakeOSGCPruneStream) CloseSend() error             { return nil }
func (f *fakeOSGCPruneStream) Context() context.Context     { return context.Background() }
func (f *fakeOSGCPruneStream) SendMsg(any) error            { return nil }
func (f *fakeOSGCPruneStream) RecvMsg(any) error            { return nil }

type fakeOSGCBuildKit struct {
	gotReq  *control.PruneRequest
	records []*control.UsageRecord
}

func (f *fakeOSGCBuildKit) Prune(_ context.Context, req *control.PruneRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[control.UsageRecord], error) {
	f.gotReq = req
	return &fakeOSGCPruneStream{records: f.records}, nil
}

func TestWave6AOSDiskPressureGCPrunesBuildCacheAndTriggersTrim(t *testing.T) {
	const gib = uint64(1 << 30)
	var free uint64 = 10 * gib
	oldSpace := osDiskGCSpace
	osDiskGCSpace = func() (uint64, uint64, bool) { return 64 * gib, free, true }
	t.Cleanup(func() { osDiskGCSpace = oldSpace })

	fbk := &fakeOSGCBuildKit{
		records: []*control.UsageRecord{
			{ID: "layer-1", Size: int64(4 * gib)},
			{ID: "layer-2", Size: int64(5 * gib)},
		},
	}
	oldDial := dialBuildKitPrune
	dialBuildKitPrune = func(context.Context) (interface {
		Prune(context.Context, *control.PruneRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[control.UsageRecord], error)
	}, func(), error) {
		return fbk, func() {}, nil
	}
	t.Cleanup(func() { dialBuildKitPrune = oldDial })

	eng := &dockerEngine{buildkitSocket: "/tmp/fake-buildkit.sock"}
	plan := osDiskGCPolicy(64*gib, free)
	if plan.level != osDiskGCSoft {
		t.Fatalf("expected soft level, got %v", plan.level)
	}
	res := eng.runOSDiskPressureGCPass(context.Background(), plan)
	if res.buildReclaimed != 9*gib {
		t.Fatalf("buildReclaimed = %d, want %d", res.buildReclaimed, 9*gib)
	}
	if fbk.gotReq == nil || fbk.gotReq.All || fbk.gotReq.KeepDuration != int64(time.Hour) {
		t.Fatalf("unexpected BuildKit prune request: %+v", fbk.gotReq)
	}
}
