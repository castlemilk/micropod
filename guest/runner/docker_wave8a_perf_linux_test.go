package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	contentapi "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type countingDFImages struct {
	cri.ImageServiceClient
	calls atomic.Int64
}

func (c *countingDFImages) ListImages(ctx context.Context, req *cri.ListImagesRequest, opts ...grpc.CallOption) (*cri.ListImagesResponse, error) {
	c.calls.Add(1)
	return c.ImageServiceClient.ListImages(ctx, req, opts...)
}

type countingDFImageStore struct {
	images.ImagesClient
	calls atomic.Int64
}

func (c *countingDFImageStore) List(ctx context.Context, req *images.ListImagesRequest, opts ...grpc.CallOption) (*images.ListImagesResponse, error) {
	c.calls.Add(1)
	return c.ImagesClient.List(ctx, req, opts...)
}

type listableDFContent struct {
	contentapi.ContentClient
}

func (l *listableDFContent) List(context.Context, *contentapi.ListContentRequest, ...grpc.CallOption) (contentapi.Content_ListClient, error) {
	return nil, status.Error(codes.Unimplemented, "mock")
}

func TestWave8ADFImageUsageCacheHitLiveContainerCountsAndInvalidation(t *testing.T) {
	f := newDFFixture(t)
	// Wire snapStore so the full-containerd dfImageUsageCache path is active.
	f.engine.node.snapStore = &dfSnapListStore{}
	f.engine.node.content = &listableDFContent{ContentClient: f.engine.node.content}
	imgCounter := &countingDFImages{ImageServiceClient: f.engine.node.images}
	storeCounter := &countingDFImageStore{ImagesClient: f.engine.node.imageStore}
	f.engine.node.images = imgCounter
	f.engine.node.imageStore = storeCounter

	f.engine.containers["c1"] = &dockerContainer{dockerRecord: dockerRecord{ID: "c1", Name: "one", ImageID: f.app, Phase: "running"}}

	// 1. Cold call queries containerd once and populates dfImages cache.
	w1, body1 := f.df(t, "?type=image")
	if w1.Code != http.StatusOK {
		t.Fatalf("cold df = %d %s", w1.Code, w1.Body)
	}
	if got := imgCounter.calls.Load(); got != 1 {
		t.Fatalf("cold ListImages calls = %d, want 1", got)
	}
	if got := storeCounter.calls.Load(); got != 1 {
		t.Fatalf("cold imageStore.List calls = %d, want 1", got)
	}

	// 2. Add a second container referencing f.app without mutating images.
	// Warm call must hit dfImages cache (0 extra containerd calls) AND still
	// reflect the live container count (Containers == 2).
	f.engine.containers["c2"] = &dockerContainer{dockerRecord: dockerRecord{ID: "c2", Name: "two", ImageID: f.app, Phase: "running"}}
	w2, body2 := f.df(t, "?type=image")
	if w2.Code != http.StatusOK {
		t.Fatalf("warm df = %d %s", w2.Code, w2.Body)
	}
	if got := imgCounter.calls.Load(); got != 1 {
		t.Fatalf("warm ListImages calls = %d, want 1 (cached)", got)
	}
	if got := storeCounter.calls.Load(); got != 1 {
		t.Fatalf("warm imageStore.List calls = %d, want 1 (cached)", got)
	}
	var rows1, rows2 []dfImageRow
	if err := json.Unmarshal(body1["Images"], &rows1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body2["Images"], &rows2); err != nil {
		t.Fatal(err)
	}
	appCount := func(rows []dfImageRow) int64 {
		for _, r := range rows {
			if r.ID == f.app {
				return r.Containers
			}
		}
		return -1
	}
	if got := appCount(rows1); got != 1 {
		t.Fatalf("cold app Containers = %d, want 1", got)
	}
	if got := appCount(rows2); got != 2 {
		t.Fatalf("warm cached app Containers = %d, want 2 (live container count)", got)
	}

	// 3. Bumping imageLock.noteChange() immediately invalidates dfImages cache.
	f.engine.imageLock.noteChange()
	w3, _ := f.df(t, "?type=image")
	if w3.Code != http.StatusOK {
		t.Fatalf("post-imageChange df = %d %s", w3.Code, w3.Body)
	}
	if got := imgCounter.calls.Load(); got != 2 {
		t.Fatalf("post-imageChange ListImages calls = %d, want 2", got)
	}

	// 4. Bumping retainedPullGen immediately invalidates dfImages cache too.
	retainedPullGen.Add(1)
	w4, _ := f.df(t, "?type=image")
	if w4.Code != http.StatusOK {
		t.Fatalf("post-retainChange df = %d %s", w4.Code, w4.Body)
	}
	if got := imgCounter.calls.Load(); got != 3 {
		t.Fatalf("post-retainChange ListImages calls = %d, want 3", got)
	}
}

func TestWave8ASystemDFIsLifecycleTraced(t *testing.T) {
	if !isLifecycleRoute(http.MethodGet, "/system/df") {
		t.Fatal("expected GET /system/df to be a lifecycle-traced route")
	}
	eng := &dockerEngine{}
	req := httptest.NewRequest(http.MethodGet, "/v1.47/system/df", nil)
	_, rec := eng.startPhaseRecorder(req)
	if rec == nil {
		t.Fatal("expected startPhaseRecorder to attach a phaseRecorder for GET /system/df")
	}
}

func TestWave8ACacheInspectSharedStaleWhileRevalidate(t *testing.T) {
	oldRoot := cacheRoot
	cacheRoot = t.TempDir()
	t.Cleanup(func() { cacheRoot = oldRoot })

	eng := &dockerEngine{
		containers: map[string]*dockerContainer{},
	}

	// 1. First call populates the cache synchronously.
	beforeWalks := cacheWalks.Load()
	_ = eng.inspectCachesShared(true, false)
	if got := cacheWalks.Load() - beforeWalks; got != 1 {
		t.Fatalf("cold inspectCachesShared walks = %d, want 1", got)
	}

	// 2. Age cachedAt into the stale-while-revalidate window (between 5s and 2m).
	eng.cacheInspectFlight.mu.Lock()
	eng.cacheInspectFlight.cachedAt = time.Now().Add(-30 * time.Second)
	eng.cacheInspectFlight.mu.Unlock()

	// Next non-fresh call returns immediately and triggers one async refresh.
	_ = eng.inspectCachesShared(true, false)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		eng.cacheInspectFlight.mu.Lock()
		refreshing := eng.cacheInspectFlight.refreshing
		age := time.Since(eng.cacheInspectFlight.cachedAt)
		eng.cacheInspectFlight.mu.Unlock()
		if !refreshing && age < 5*time.Second {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := cacheWalks.Load() - beforeWalks; got != 2 {
		t.Fatalf("after SWR refresh walks = %d, want 2", got)
	}

	// 3. Explicit fresh=1 always walks synchronously.
	_ = eng.inspectCachesShared(true, true)
	if got := cacheWalks.Load() - beforeWalks; got != 3 {
		t.Fatalf("after fresh=1 walks = %d, want 3", got)
	}

	// 4. invalidateCacheInspect clears cachedAt so the next call walks synchronously.
	eng.invalidateCacheInspect()
	_ = eng.inspectCachesShared(true, false)
	if got := cacheWalks.Load() - beforeWalks; got != 4 {
		t.Fatalf("after invalidateCacheInspect walks = %d, want 4", got)
	}
}
