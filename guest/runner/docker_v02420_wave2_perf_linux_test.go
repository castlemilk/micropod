package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestFilteredImageListPreservesCachedMachineImageConfigs(t *testing.T) {
	engine, runtime := imageListLabelFixture(t)

	// 1. Initial unfiltered full listing warms all 4 immutable sha256 configs.
	resp := listImagesV147(engine, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("initial unfiltered list = %d %s", resp.Code, resp.Body)
	}
	if len(runtime.requests) != 4 {
		t.Fatalf("initial ImageStatus count = %d, want 4", len(runtime.requests))
	}

	// 2. Filtered listing matching only ci:alpha must NOT evict ci:beta/ci:gamma/ci:unlabeled.
	runtime.requests = nil
	filtered := listImagesV147(engine, `{"reference":["ci:alpha"]}`)
	if filtered.Code != http.StatusOK || !strings.Contains(filtered.Body.String(), "ci:alpha") || strings.Contains(filtered.Body.String(), "ci:beta") {
		t.Fatalf("filtered list = %d %s", filtered.Code, filtered.Body)
	}
	if len(runtime.requests) != 0 {
		t.Fatalf("filtered list unexpectedly re-queried ImageStatus: %v", runtime.requests)
	}

	// 3. Subsequent full listing must hit warm cache for ALL 4 images (0 ImageStatus RPCs).
	again := listImagesV147(engine, "")
	if again.Code != http.StatusOK {
		t.Fatalf("second full list = %d %s", again.Code, again.Body)
	}
	if len(runtime.requests) != 0 {
		t.Fatalf("second full list had cache thrash after filtered query: %d ImageStatus RPCs (%v)", len(runtime.requests), runtime.requests)
	}

	// 4. Removing an image and running an unfiltered machine listing prunes the deleted ID.
	droppedID := runtime.list[3].GetId()
	runtime.list = runtime.list[:3]
	delete(runtime.catalog.rows, droppedID)
	delete(runtime.catalog.rows, "ci:unlabeled")
	afterDrop := listImagesV147(engine, "")
	if afterDrop.Code != http.StatusOK {
		t.Fatalf("post-drop full list = %d %s", afterDrop.Code, afterDrop.Body)
	}
	if _, stillCached := engine.imageConfigs.configs.Load(droppedID); stillCached {
		t.Fatalf("deleted image %s remained in imageConfigs after unfiltered full listing", droppedID)
	}
}

func TestSystemDFCallsImageStoreListOnlyOnce(t *testing.T) {
	f := newDFFixture(t)
	catalog, ok := f.engine.node.imageStore.(*imageListTestCatalog)
	if !ok {
		t.Fatalf("unexpected imageStore type %T", f.engine.node.imageStore)
	}
	catalog.lists = 0

	w, _ := f.df(t, "?type=image")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /system/df?type=image = %d %s", w.Code, w.Body)
	}
	if catalog.lists != 1 {
		t.Fatalf("imageStore.List calls = %d, want 1 (eliminating duplicate catalog scan)", catalog.lists)
	}
}

func TestSweepAndPruneEmptyCargoSkeletonUnits(t *testing.T) {
	prevRoot := cacheRoot
	cacheRoot = t.TempDir()
	t.Cleanup(func() { cacheRoot = prevRoot })

	now := time.Now().Truncate(time.Second)
	staleTime := now.Add(-(emptyIdleUnitRetention + 10*time.Minute))
	freshTime := now.Add(-5 * time.Minute)

	makeCargoUnit := func(scope string, mod time.Time) string {
		t.Helper()
		unitDir := filepath.Join(cacheRoot, "scopes", scope, "cargo")
		for _, sub := range []string{"registry/src", "git", "src"} {
			p := filepath.Join(unitDir, sub)
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, lockFile := range []string{".package-cache", ".package-cache-mutate"} {
			p := filepath.Join(unitDir, lockFile)
			if err := os.WriteFile(p, nil, 0o666); err != nil {
				t.Fatal(err)
			}
			_ = os.Chtimes(p, mod, mod)
		}
		metaUsed := filepath.Join(cacheRoot, ".meta", scope, "cargo.used")
		if err := os.MkdirAll(filepath.Dir(metaUsed), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(metaUsed, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(metaUsed, mod, mod)
		_ = os.Chtimes(unitDir, mod, mod)
		_ = os.Chtimes(filepath.Dir(unitDir), mod, mod)
		return unitDir
	}

	// 1. Stale empty cargo skeleton (2 zero-byte lock files + empty subdirs) -> reaped.
	staleEmpty := makeCargoUnit("cf-empty-cargo", staleTime)
	// 2. Fresh empty cargo skeleton (< 15m idle) -> preserved.
	freshEmpty := makeCargoUnit("cf-fresh-cargo", freshTime)
	// 3. Stale cargo with a real cached crate file -> preserved (including lock files).
	usedCargo := makeCargoUnit("cf-used-cargo", staleTime)
	if err := os.MkdirAll(filepath.Join(usedCargo, "registry/cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	crateFile := filepath.Join(usedCargo, "registry/cache/serde-1.0.crate")
	if err := os.WriteFile(crateFile, []byte("crate-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 4. Stale cargo with a 0-byte non-skeleton marker file in registry/ -> preserved.
	zeroMarkerCargo := makeCargoUnit("cf-marker-cargo", staleTime)
	markerFile := filepath.Join(zeroMarkerCargo, "registry/index-marker")
	if err := os.WriteFile(markerFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	removed := sweepIdleEmptyCacheUnits(now, emptyIdleUnitRetention)
	if removed < 2 {
		t.Fatalf("sweepIdleEmptyCacheUnits removed = %d, want >= 2 (cargo unit + empty scope)", removed)
	}
	if _, err := os.Stat(staleEmpty); !os.IsNotExist(err) {
		t.Fatalf("stale empty cargo unit should be reaped, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Dir(staleEmpty)); !os.IsNotExist(err) {
		t.Fatalf("empty scope cf-empty-cargo should be reaped, stat err=%v", err)
	}
	if _, err := os.Stat(freshEmpty); err != nil {
		t.Fatalf("fresh empty cargo unit (<15m) should be preserved: %v", err)
	}
	if _, err := os.Stat(crateFile); err != nil {
		t.Fatalf("populated cargo crate must stay intact: %v", err)
	}
	if _, err := os.Stat(filepath.Join(usedCargo, ".package-cache")); err != nil {
		t.Fatalf("populated cargo lock file must stay intact: %v", err)
	}
	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("cargo unit with non-skeleton 0-byte file must stay intact: %v", err)
	}
	if _, err := os.Stat(filepath.Join(zeroMarkerCargo, ".package-cache")); err != nil {
		t.Fatalf("cargo unit with non-skeleton file must keep its lock files intact: %v", err)
	}
}

func TestCopyUpIsDirEmptyAndExactSizeCopyFileBytes(t *testing.T) {
	dir := t.TempDir()
	if !isDirEmpty(dir) {
		t.Fatal("fresh TempDir should be empty")
	}
	if isDirEmpty(filepath.Join(dir, "does-not-exist")) {
		t.Fatal("non-existent path must return false")
	}
	srcPath := filepath.Join(dir, "src.bin")
	payload := bytes.Repeat([]byte("micropod-copyup-"), 4096) // 64 KiB
	if err := os.WriteFile(srcPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if isDirEmpty(dir) {
		t.Fatal("dir containing src.bin must not be reported empty")
	}

	dstPath := filepath.Join(dir, "dst.bin")
	in, err := os.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()

	n, err := copyFileBytes(out, in, int64(len(payload)), make([]byte, 32<<10))
	if err != nil {
		t.Fatalf("copyFileBytes: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("copied %d bytes, want %d", n, len(payload))
	}
	got, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("copied payload mismatch")
	}
}

type countingDeleteImageStore struct {
	imageMetadataClient
	mu       sync.Mutex
	rows     map[string]*images.Image
	getCalls map[string]int
}

func (s *countingDeleteImageStore) Get(_ context.Context, req *images.GetImageRequest, _ ...grpc.CallOption) (*images.GetImageResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getCalls == nil {
		s.getCalls = map[string]int{}
	}
	s.getCalls[req.GetName()]++
	if img, ok := s.rows[req.GetName()]; ok {
		return &images.GetImageResponse{Image: img}, nil
	}
	return nil, status.Error(codes.NotFound, "not found")
}

func (s *countingDeleteImageStore) List(_ context.Context, _ *images.ListImagesRequest, _ ...grpc.CallOption) (*images.ListImagesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*images.Image, 0, len(s.rows))
	for _, img := range s.rows {
		out = append(out, img)
	}
	return &images.ListImagesResponse{Images: out}, nil
}

func (s *countingDeleteImageStore) Delete(_ context.Context, req *images.DeleteImageRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rows[req.GetName()]; !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	delete(s.rows, req.GetName())
	return &emptypb.Empty{}, nil
}

func TestDeleteImageReusesPreloadedTagRecord(t *testing.T) {
	const (
		tagName = "docker.io/library/app:1"
		imgID   = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		digest  = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	target := &types.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest, Size: 128}
	store := &countingDeleteImageStore{
		rows: map[string]*images.Image{
			tagName: {Name: tagName, Target: target},
			imgID:   {Name: imgID, Target: target},
		},
	}
	criClient := &dfCRI{
		status: map[string]*cri.ImageStatusResponse{
			tagName: {Image: &cri.Image{Id: imgID, RepoTags: []string{tagName}}},
			imgID:   {Image: &cri.Image{Id: imgID, RepoTags: []string{tagName}}},
		},
	}
	engine := &dockerEngine{
		node:       node{images: criClient, imageStore: store},
		containers: map[string]*dockerContainer{},
	}

	req := httptest.NewRequest(http.MethodDelete, "/v1.47/images/app:1", nil)
	w := httptest.NewRecorder()
	if err := engine.deleteImage(w, req, "app:1"); err != nil {
		t.Fatalf("deleteImage: %v", err)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", w.Code, w.Body)
	}
	if got := store.getCalls[tagName]; got != 1 {
		t.Fatalf("imageStore.Get(%q) calls = %d, want 1 (reusing preloaded record under drop lock)", tagName, got)
	}
	if got := store.getCalls[imgID]; got > 2 {
		t.Fatalf("imageStore.Get(%q) calls = %d, expected reuse of config-ID record", imgID, got)
	}
}

func TestFactsLoaderInMemoryCacheSkipsDiskReReads(t *testing.T) {
	prevDir := imageFactsDir
	imageFactsDir = t.TempDir()
	t.Cleanup(func() { imageFactsDir = prevDir })

	id := "sha256:" + strings.Repeat("f", 64)
	orig := imageFacts{
		Version:    factsVersion,
		ImageID:    id,
		Env:        []string{"PATH=/usr/local/go/bin:/usr/bin"},
		WorkingDir: "/workspace",
		Binaries:   map[string]bool{"go": true},
		Paths:      map[string]pathFact{"/root": {Exists: true, Dir: true}},
		OK:         true,
	}
	if err := writeCachedFacts(orig); err != nil {
		t.Fatal(err)
	}

	var loader factsLoader
	got, probed := loader.load(context.Background(), nil, id)
	if probed || !got.OK || !got.Binaries["go"] {
		t.Fatalf("first load = %+v (probed=%v), want warm disk hit", got, probed)
	}

	// Remove the on-disk file: second load must hit the in-memory cache without touching disk.
	file, ok := factsFile(id)
	if !ok {
		t.Fatal("factsFile rejected valid sha256 ID")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	got2, probed2 := loader.load(context.Background(), nil, id)
	if probed2 || !got2.OK || !got2.Binaries["go"] {
		t.Fatalf("second load = %+v (probed=%v), want in-memory cache hit", got2, probed2)
	}

	// Mutating returned maps must not corrupt the cached copy.
	got2.Binaries["go"] = false
	got3, _ := loader.load(context.Background(), nil, id)
	if !got3.Binaries["go"] {
		t.Fatal("mutating returned facts corrupted factsLoader in-memory cache")
	}
}

type factsProbeCRI struct {
	cri.ImageServiceClient
	id       string
	chainID  string
	requests atomic.Int32
}

func (c *factsProbeCRI) ImageStatus(_ context.Context, req *cri.ImageStatusRequest, _ ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	c.requests.Add(1)
	if req.GetImage().GetImage() != c.id {
		return &cri.ImageStatusResponse{}, nil
	}
	return &cri.ImageStatusResponse{
		Image: &cri.Image{Id: c.id},
		Info: map[string]string{
			"info": `{"chainID":"` + c.chainID + `","imageSpec":{"config":{"Env":["PATH=/usr/bin"],"WorkingDir":"/work"}}}`,
		},
	}, nil
}

type factsProbeSnapshots struct {
	dockerSnapshotClient
	parent       string
	rootfsDir    string
	viewCalls    atomic.Int32
	removeCalls  atomic.Int32
	leaseDeleted atomic.Int32
	mu           sync.Mutex
	viewInfo     *snapshots.Info
	lease        *leases.Lease
}

func (s *factsProbeSnapshots) Stat(_ context.Context, r *snapshots.StatSnapshotRequest, _ ...grpc.CallOption) (*snapshots.StatSnapshotResponse, error) {
	if r.GetKey() == s.parent {
		return &snapshots.StatSnapshotResponse{Info: &snapshots.Info{Name: s.parent, Kind: snapshots.Kind_COMMITTED}}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viewInfo == nil || s.viewInfo.Name != r.GetKey() {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return &snapshots.StatSnapshotResponse{Info: s.viewInfo}, nil
}

func (s *factsProbeSnapshots) View(_ context.Context, r *snapshots.ViewSnapshotRequest, _ ...grpc.CallOption) (*snapshots.ViewSnapshotResponse, error) {
	s.viewCalls.Add(1)
	s.mu.Lock()
	s.viewInfo = &snapshots.Info{Name: r.GetKey(), Kind: snapshots.Kind_VIEW, Parent: r.GetParent(), Labels: r.GetLabels()}
	s.mu.Unlock()
	return &snapshots.ViewSnapshotResponse{
		Mounts: []*types.Mount{{Type: "bind", Source: s.rootfsDir, Options: []string{"ro", "rbind"}}},
	}, nil
}

func (s *factsProbeSnapshots) Remove(_ context.Context, r *snapshots.RemoveSnapshotRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	s.removeCalls.Add(1)
	s.mu.Lock()
	if s.viewInfo != nil && s.viewInfo.Name == r.GetKey() {
		s.viewInfo = nil
	}
	s.mu.Unlock()
	return &emptypb.Empty{}, nil
}

func (s *factsProbeSnapshots) Create(_ context.Context, r *leases.CreateRequest, _ ...grpc.CallOption) (*leases.CreateResponse, error) {
	s.mu.Lock()
	s.lease = &leases.Lease{ID: r.GetID(), Labels: r.GetLabels()}
	s.mu.Unlock()
	return &leases.CreateResponse{Lease: s.lease}, nil
}

func (s *factsProbeSnapshots) AddResource(_ context.Context, _ *leases.AddResourceRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func (s *factsProbeSnapshots) Delete(_ context.Context, _ *leases.DeleteRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	s.leaseDeleted.Add(1)
	s.mu.Lock()
	s.lease = nil
	s.mu.Unlock()
	return &emptypb.Empty{}, nil
}

func TestFactsLoaderInProcessProbeAndNoDeadlockBehindDrop(t *testing.T) {
	prevDir := imageFactsDir
	imageFactsDir = t.TempDir()
	t.Cleanup(func() { imageFactsDir = prevDir })

	rootfs := t.TempDir()
	for _, d := range []string{"etc", "usr/bin", "root"} {
		if err := os.MkdirAll(filepath.Join(rootfs, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(rootfs, "etc/passwd"), []byte("root:x:0:0:root:/root:/bin/sh\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "usr/bin/go"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}

	imgID := "sha256:" + strings.Repeat("c", 64)
	parent := "sha256:" + strings.Repeat("d", 64)
	criFake := &factsProbeCRI{id: imgID, chainID: parent}
	snapFake := &factsProbeSnapshots{parent: parent, rootfsDir: rootfs}
	engine := &dockerEngine{
		node: node{
			images:    criFake,
			snapshots: snapFake,
			leases:    snapFake,
		},
	}

	// Simulate createContainer holding imageLock as a use while a concurrent
	// image drop enters dropDrainUses. loadForEngineLocked must NEVER deadlock
	// re-acquiring imageLock, and must probe via the in-process detached view
	// with a single ImageStatus RPC (zero ctr subprocesses).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	releaseUse, err := engine.useImages(ctx, "create test")
	if err != nil {
		t.Fatal(err)
	}
	dropDone := make(chan error, 1)
	go func() {
		rel, dErr := engine.imageLock.drop(ctx, "concurrent rmi", "")
		if dErr == nil {
			rel()
		}
		dropDone <- dErr
	}()
	deadline := time.Now().Add(2 * time.Second)
	for engine.imageLock.snapshot().Drop != dropDrainUses.String() {
		if time.Now().After(deadline) {
			releaseUse()
			t.Fatalf("drop never entered %s: %+v", dropDrainUses, engine.imageLock.snapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}

	facts, probed := engine.imageFacts.loadForEngineLocked(ctx, engine, imgID)
	releaseUse()
	if err := <-dropDone; err != nil {
		t.Fatalf("concurrent drop failed: %v", err)
	}
	if !probed || !facts.OK {
		t.Fatalf("loadForEngineLocked = %+v (probed=%v), want probed OK", facts, probed)
	}
	if !facts.Binaries["go"] || facts.passwdByName("root") == nil {
		t.Fatalf("in-process rootfs probe missed expected facts: binaries=%v passwd=%v", facts.Binaries, facts.Passwd)
	}
	if got := criFake.requests.Load(); got != 1 {
		t.Fatalf("ImageStatus RPC count = %d, want 1 (reused ChainID from single status call)", got)
	}
	if snapFake.viewCalls.Load() != 1 || snapFake.removeCalls.Load() != 1 || snapFake.leaseDeleted.Load() != 1 {
		t.Fatalf("expected 1 View + 1 Remove + 1 lease Delete, got view=%d remove=%d leaseDel=%d",
			snapFake.viewCalls.Load(), snapFake.removeCalls.Load(), snapFake.leaseDeleted.Load())
	}
}
