package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	containers "github.com/containerd/containerd/api/services/containers/v1"
	contentapi "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Concurrent directory syncs on the same journaled ext4 device must coalesce
// into one commit per wave while strictly preserving linearizability: callers
// that arrive after wave 1 began must wait for wave 2 (which begins after they
// arrived) and receive wave 2's exact error, never wave 1's or wave 3's.
func TestDeviceJournalSyncerCoalescesAndEnforcesBarrier(t *testing.T) {
	var syncer deviceJournalSyncer
	const dev uint64 = 42

	wave1Started := make(chan struct{})
	wave1Release := make(chan struct{})
	wave2Started := make(chan struct{})
	wave2Release := make(chan struct{})
	var commits atomic.Int32
	errWave2 := errors.New("wave-2-io-error")
	errWave3 := errors.New("wave-3-io-error")

	run := func(fn func() error) <-chan error {
		ch := make(chan error, 1)
		go func() { ch <- syncer.sync(dev, fn) }()
		return ch
	}

	// Wave 1 leader starts and blocks.
	c1 := run(func() error {
		commits.Add(1)
		close(wave1Started)
		<-wave1Release
		return nil
	})
	<-wave1Started

	// Three callers arrive while wave 1 is in flight; they must coalesce into ONE wave 2 commit.
	var wave2Once sync.Once
	wave2Commit := func() error {
		commits.Add(1)
		wave2Once.Do(func() { close(wave2Started) })
		<-wave2Release
		return errWave2
	}
	c2 := run(wave2Commit)
	c3 := run(wave2Commit)
	c4 := run(wave2Commit)
	// Give c2..c4 time to enqueue onto nextBatch.
	time.Sleep(15 * time.Millisecond)

	// Finishing wave 1 completes c1 ONLY; c2..c4 must wait for wave 2.
	close(wave1Release)
	if err := <-c1; err != nil {
		t.Fatalf("wave 1 caller err = %v, want nil", err)
	}
	<-wave2Started
	for i, ch := range []<-chan error{c2, c3, c4} {
		select {
		case err := <-ch:
			t.Fatalf("wave 2 caller %d returned prematurely before wave 2 completed: %v", i+2, err)
		default:
		}
	}

	// Caller 5 arrives during wave 2; it must run in wave 3 with its own error.
	c5 := run(func() error {
		commits.Add(1)
		return errWave3
	})
	time.Sleep(15 * time.Millisecond)

	close(wave2Release)
	for i, ch := range []<-chan error{c2, c3, c4} {
		if err := <-ch; !errors.Is(err, errWave2) {
			t.Fatalf("wave 2 caller %d err = %v, want %v", i+2, err, errWave2)
		}
	}
	if err := <-c5; !errors.Is(err, errWave3) {
		t.Fatalf("wave 3 caller err = %v, want %v", err, errWave3)
	}
	if got := commits.Load(); got != 3 {
		t.Fatalf("total commits = %d, want 3 (wave 1 + coalesced wave 2 + wave 3)", got)
	}
}

// Off-lock container record saves (bindDockerRootFS, renameContainer,
// updateContainer, saveArchiveRootFS) must never hold s.mu while writeRecord
// performs disk I/O and directory fsyncs.
func TestOffLockContainerSavesNeverHoldEngineMutex(t *testing.T) {
	useStateRoot(t)
	s := &dockerEngine{containers: map[string]*dockerContainer{}}

	oldWrite := writeRecord
	t.Cleanup(func() { writeRecord = oldWrite })
	var saves atomic.Int32
	writeRecord = func(r dockerRecord, dir string, durable bool) (bool, error) {
		saves.Add(1)
		if !s.mu.TryLock() {
			t.Errorf("s.mu was held during writeRecord(phase=%s, durable=%t)", r.Phase, durable)
			return true, nil
		}
		s.mu.Unlock()
		return true, nil
	}

	// 1. bindDockerRootFS (3 saves: prepare-intent, binding, ack)
	dockerID, criID := strings.Repeat("a", 64), strings.Repeat("d", 64)
	pod := ownedPod{id: strings.Repeat("b", 32), pod: strings.Repeat("c", 64)}
	parent := "sha256:" + strings.Repeat("e", 64)
	client := &rootFSRuntimeContainers{t: t, current: &containers.Container{
		ID: criID, Sandbox: pod.pod, Snapshotter: dockerRootFSSnapshotter,
		SnapshotKey: criID, Labels: map[string]string{owner: pod.id},
	}}
	snaps := &keyedRootFSSnapshots{infos: map[string]*snapshots.Info{
		criID: {Name: criID, Kind: snapshots.Kind_ACTIVE, Parent: parent},
	}}
	s.node = node{containers: client, snapshots: snaps}
	c := &dockerContainer{
		dockerRecord: dockerRecord{ID: dockerID, Name: "kept-1", Phase: "starting"},
		changed:      make(chan struct{}),
	}
	s.containers[dockerID] = c
	if _, err := s.bindDockerRootFS(t.Context(), c, pod, criID); err != nil {
		t.Fatalf("bindDockerRootFS: %v", err)
	}
	if saves.Load() != 3 {
		t.Fatalf("bindDockerRootFS saves = %d, want 3", saves.Load())
	}

	// 2. renameContainer
	c.Phase = "exited"
	c.RootFSBinding = nil
	saves.Store(0)
	rec := httptest.NewRecorder()
	if err := s.renameContainer(rec, httptest.NewRequest(http.MethodPost, "/containers/"+dockerID+"/rename?name=kept-renamed", nil), c); err != nil || rec.Code != http.StatusNoContent {
		t.Fatalf("renameContainer: err=%v code=%d", err, rec.Code)
	}
	if saves.Load() != 1 || c.Name != "kept-renamed" {
		t.Fatalf("renameContainer saves=%d name=%q", saves.Load(), c.Name)
	}

	// 3. updateContainer
	saves.Store(0)
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/containers/"+dockerID+"/update", strings.NewReader(`{"Memory":67108864}`))
	if err := s.updateContainer(rec, req, c); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("updateContainer: err=%v code=%d", err, rec.Code)
	}
	if saves.Load() != 1 || c.Config.HostConfig.Memory != 67108864 {
		t.Fatalf("updateContainer saves=%d memory=%d", saves.Load(), c.Config.HostConfig.Memory)
	}

	// 4. saveArchiveRootFS
	saves.Store(0)
	if err := s.saveArchiveRootFS(c, dockerRootFS{Parent: parent, Ready: true}); err != nil {
		t.Fatalf("saveArchiveRootFS: %v", err)
	}
	if saves.Load() != 1 {
		t.Fatalf("saveArchiveRootFS saves=%d, want 1", saves.Load())
	}

	// 5. failedStart
	saves.Store(0)
	_ = s.failedStart(c, errors.New("boom"))
	if saves.Load() != 1 {
		t.Fatalf("failedStart saves=%d, want 1", saves.Load())
	}

	// 6. restartFailed
	saves.Store(0)
	s.restartFailed(c, c.Exits, 42)
	if saves.Load() != 1 || c.Exit != 42 {
		t.Fatalf("restartFailed saves=%d exit=%d, want 1 and 42", saves.Load(), c.Exit)
	}

	// 7. beginMachineStop
	saves.Store(0)
	c.restartPending = heldRestart()
	s.beginMachineStop()
	if saves.Load() != 1 || !c.Interrupted {
		t.Fatalf("beginMachineStop saves=%d interrupted=%t, want 1 and true", saves.Load(), c.Interrupted)
	}
}

type wave2ContentStore struct {
	contentapi.ContentClient
	blobs   map[string][]byte
	created map[string]time.Time
	labels  map[string]map[string]string
	updates atomic.Int32
}

func (c *wave2ContentStore) Update(_ context.Context, req *contentapi.UpdateRequest, _ ...grpc.CallOption) (*contentapi.UpdateResponse, error) {
	d := req.GetInfo().GetDigest()
	if _, ok := c.blobs[d]; !ok {
		return nil, status.Error(codes.NotFound, "missing blob")
	}
	c.updates.Add(1)
	if c.labels == nil {
		c.labels = map[string]map[string]string{}
	}
	if c.labels[d] == nil {
		c.labels[d] = map[string]string{}
	}
	for _, path := range req.GetUpdateMask().GetPaths() {
		key := strings.TrimPrefix(path, "labels.")
		c.labels[d][key] = req.GetInfo().GetLabels()[key]
	}
	return &contentapi.UpdateResponse{Info: req.GetInfo()}, nil
}

func (c *wave2ContentStore) Info(_ context.Context, req *contentapi.InfoRequest, _ ...grpc.CallOption) (*contentapi.InfoResponse, error) {
	b, ok := c.blobs[req.GetDigest()]
	if !ok {
		return nil, status.Error(codes.NotFound, "missing blob")
	}
	ts := c.created[req.GetDigest()]
	return &contentapi.InfoResponse{Info: &contentapi.Info{
		Digest:    req.GetDigest(),
		Size:      int64(len(b)),
		CreatedAt: timestamppb.New(ts),
		Labels:    maps.Clone(c.labels[req.GetDigest()]),
	}}, nil
}

func (c *wave2ContentStore) Read(_ context.Context, req *contentapi.ReadContentRequest, _ ...grpc.CallOption) (contentapi.Content_ReadClient, error) {
	b, ok := c.blobs[req.GetDigest()]
	if !ok {
		return nil, status.Error(codes.NotFound, "missing blob")
	}
	return &wave2ReadStream{data: b}, nil
}

type wave2ReadStream struct {
	grpc.ClientStream
	data []byte
	done bool
}

func (s *wave2ReadStream) Recv() (*contentapi.ReadContentResponse, error) {
	if s.done {
		return nil, io.EOF
	}
	s.done = true
	return &contentapi.ReadContentResponse{Data: s.data}, nil
}

type wave2Snapshots struct {
	infos map[string]*snapshots.Info
}

func (s *wave2Snapshots) Stat(_ context.Context, req *snapshots.StatSnapshotRequest, _ ...grpc.CallOption) (*snapshots.StatSnapshotResponse, error) {
	if info := s.infos[req.GetKey()]; info != nil {
		return &snapshots.StatSnapshotResponse{Info: info}, nil
	}
	return nil, status.Error(codes.NotFound, "missing snapshot")
}

func (s *wave2Snapshots) Prepare(_ context.Context, _ *snapshots.PrepareSnapshotRequest, _ ...grpc.CallOption) (*snapshots.PrepareSnapshotResponse, error) {
	return &snapshots.PrepareSnapshotResponse{}, nil
}

func (s *wave2Snapshots) Remove(_ context.Context, _ *snapshots.RemoveSnapshotRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

type wave2AutoIndexStore struct {
	mu      sync.Mutex
	records map[string]*images.Image
	config  string
}

func (s *wave2AutoIndexStore) Create(_ context.Context, req *images.CreateImageRequest, _ ...grpc.CallOption) (*images.CreateImageResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	img := req.GetImage()
	if _, exists := s.records[img.GetName()]; exists {
		return nil, status.Error(codes.AlreadyExists, "exists")
	}
	stored := &images.Image{
		Name:   img.GetName(),
		Target: img.GetTarget(),
		Labels: map[string]string{criManagedImage: "managed"},
	}
	s.records[img.GetName()] = stored
	return &images.CreateImageResponse{Image: stored}, nil
}

func (s *wave2AutoIndexStore) Update(_ context.Context, req *images.UpdateImageRequest, _ ...grpc.CallOption) (*images.UpdateImageResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	img := req.GetImage()
	stored := &images.Image{
		Name:   img.GetName(),
		Target: img.GetTarget(),
		Labels: map[string]string{criManagedImage: "managed"},
	}
	s.records[img.GetName()] = stored
	return &images.UpdateImageResponse{Image: stored}, nil
}

func (s *wave2AutoIndexStore) Get(_ context.Context, req *images.GetImageRequest, _ ...grpc.CallOption) (*images.GetImageResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if img, ok := s.records[req.GetName()]; ok {
		return &images.GetImageResponse{Image: img}, nil
	}
	return nil, status.Error(codes.NotFound, "not found")
}

func (s *wave2AutoIndexStore) List(_ context.Context, _ *images.ListImagesRequest, _ ...grpc.CallOption) (*images.ListImagesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []*images.Image
	for _, img := range s.records {
		list = append(list, img)
	}
	return &images.ListImagesResponse{Images: list}, nil
}

func (s *wave2AutoIndexStore) Delete(_ context.Context, req *images.DeleteImageRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, req.GetName())
	return &emptypb.Empty{}, nil
}

type wave2CRI struct {
	cri.ImageServiceClient
	store *wave2AutoIndexStore
	calls atomic.Int32
}

func (c *wave2CRI) ImageStatus(_ context.Context, req *cri.ImageStatusRequest, _ ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	c.calls.Add(1)
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	if _, ok := c.store.records[req.GetImage().GetImage()]; ok {
		return &cri.ImageStatusResponse{Image: &cri.Image{Id: c.store.config}}, nil
	}
	return &cri.ImageStatusResponse{}, nil
}

type wave2Registry struct {
	root  ocispec.Descriptor
	blobs map[digest.Digest][]byte
}

func (r wave2Registry) resolve(_ context.Context, _ string, _ *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error) {
	return r.root, func(_ context.Context, d ocispec.Descriptor) ([]byte, error) {
		if b, ok := r.blobs[d.Digest]; ok {
			return b, nil
		}
		return nil, status.Error(codes.NotFound, "missing")
	}, nil
}

type wave2CountingPuller struct {
	calls atomic.Int32
	store *wave2AutoIndexStore
	root  ocispec.Descriptor
}

func (p *wave2CountingPuller) pullPlatform(_ context.Context, _, name string, _ ocispec.Platform, _ *cri.AuthConfig, _ map[string]string) error {
	p.calls.Add(1)
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	p.store.records[name] = &images.Image{
		Name:   name,
		Target: &types.Descriptor{MediaType: p.root.MediaType, Digest: p.root.Digest.String(), Size: p.root.Size},
		Labels: map[string]string{criManagedImage: "managed"},
	}
	return nil
}

// pullFamilyImage reuses local content blobs and committed layer snapshots
// directly without calling containerd's transfer service, and skips syncfs
// when every blob and snapshot predates imageSync.DurableBefore().
func TestPullFamilyImageReusesLocalStoreAndSkipsSyncFSWhenDurable(t *testing.T) {
	oldKey := imageScopeSecretPath
	imageScopeSecretPath = filepath.Join(t.TempDir(), "image-scope.key")
	t.Cleanup(func() { imageScopeSecretPath = oldKey })

	layerData := []byte("layer-payload")
	layerDigest := digest.FromBytes(layerData)
	diffID := digest.FromString("unpacked-diff-1")
	chainID := identity.ChainID([]digest.Digest{diffID}).String()

	cfgBytes, _ := json.Marshal(ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: "arm64"},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{diffID}},
	})
	cfgDigest := digest.FromBytes(cfgBytes)
	manifestBytes, _ := json.Marshal(ocispec.Manifest{
		Config: ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: cfgDigest, Size: int64(len(cfgBytes))},
		Layers: []ocispec.Descriptor{{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: layerDigest, Size: int64(len(layerData))}},
	})
	manifestDigest := digest.FromBytes(manifestBytes)
	rootDesc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: manifestDigest, Size: int64(len(manifestBytes))}

	durableCutoff := time.Unix(1_700_000_000, 0)
	beforeCutoff := durableCutoff.Add(-time.Minute)
	afterCutoff := durableCutoff.Add(time.Minute)

	makeEngine := func(snapCreated *time.Time) (*dockerEngine, *wave2CountingPuller, *atomic.Int32) {
		var syncCalls atomic.Int32
		oldSync := imageSync
		t.Cleanup(func() { imageSync = oldSync })
		imageSync = newImageSyncer(func() error {
			syncCalls.Add(1)
			return nil
		})
		imageSync.durableBefore.Store(durableCutoff.UnixNano())

		store := &wave2AutoIndexStore{records: map[string]*images.Image{}, config: cfgDigest.String()}
		puller := &wave2CountingPuller{store: store, root: rootDesc}
		content := &wave2ContentStore{
			blobs: map[string][]byte{
				manifestDigest.String(): manifestBytes,
				cfgDigest.String():      cfgBytes,
				layerDigest.String():    layerData,
			},
			created: map[string]time.Time{
				manifestDigest.String(): beforeCutoff,
				cfgDigest.String():      beforeCutoff,
				layerDigest.String():    beforeCutoff,
			},
		}
		snaps := &wave2Snapshots{infos: map[string]*snapshots.Info{}}
		if snapCreated != nil {
			snaps.infos[chainID] = &snapshots.Info{
				Name:      chainID,
				Kind:      snapshots.Kind_COMMITTED,
				CreatedAt: timestamppb.New(*snapCreated),
			}
		}
		s := engineForPolicy(t, familyNamesPolicy)
		s.node = node{
			images:       &wave2CRI{store: store},
			imageStore:   store,
			content:      content,
			snapshots:    snaps,
			registry:     wave2Registry{root: rootDesc, blobs: map[digest.Digest][]byte{manifestDigest: manifestBytes, cfgDigest: cfgBytes}},
			platformPull: puller,
		}
		return s, puller, &syncCalls
	}

	pull := func(t *testing.T, s *dockerEngine) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1.47/images/create?fromImage=alpine&tag=3.23", nil).WithContext(onHeader("job-1"))
		if err := s.images(rec, req, "create"); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("pullFamilyImage: err=%v code=%d body=%s", err, rec.Code, rec.Body)
		}
	}

	// Case A: local blobs + committed snapshot predating DurableBefore -> 0 pullPlatform, 0 syncfs.
	sA, pullerA, syncA := makeEngine(&beforeCutoff)
	pull(t, sA)
	if pullerA.calls.Load() != 0 || syncA.Load() != 0 {
		t.Fatalf("durable local reuse: pullPlatform=%d syncfs=%d, want 0 and 0", pullerA.calls.Load(), syncA.Load())
	}

	// Case B: local snapshot committed AFTER DurableBefore -> 0 pullPlatform, 1 syncfs.
	sB, pullerB, syncB := makeEngine(&afterCutoff)
	pull(t, sB)
	if pullerB.calls.Load() != 0 || syncB.Load() != 1 {
		t.Fatalf("recent local reuse: pullPlatform=%d syncfs=%d, want 0 and 1", pullerB.calls.Load(), syncB.Load())
	}

	// Case C: missing snapshot -> falls back to pullPlatform AND runs syncfs.
	sC, pullerC, syncC := makeEngine(nil)
	pull(t, sC)
	if pullerC.calls.Load() != 1 || syncC.Load() != 1 {
		t.Fatalf("missing snapshot fallback: pullPlatform=%d syncfs=%d, want 1 and 1", pullerC.calls.Load(), syncC.Load())
	}
}

// Repeated GET /images/{id}/json 404 misses (from `docker inspect <container>`)
// hit imageMissCache without querying containerd, and invalidate immediately
// when imageLock.noteChange() or a transfer completes.
func TestImageInspectNegativeCacheHitsAndInvalidates(t *testing.T) {
	store := &wave2AutoIndexStore{records: map[string]*images.Image{}, config: "sha256:" + strings.Repeat("1", 64)}
	criImages := &wave2CRI{store: store}
	s := &dockerEngine{node: node{images: criImages, imageStore: store}}

	inspect := func(ref string) int {
		rec := httptest.NewRecorder()
		err := s.images(rec, httptest.NewRequest(http.MethodGet, "/images/"+ref+"/json", nil), ref+"/json")
		if err != nil {
			var api apiError
			if errors.As(err, &api) {
				return api.code
			}
			t.Fatalf("unexpected error: %v", err)
		}
		return rec.Code
	}

	if code := inspect("my-container-name"); code != http.StatusNotFound {
		t.Fatalf("first miss code = %d, want 404", code)
	}
	if calls := criImages.calls.Load(); calls != 1 {
		t.Fatalf("CRI calls after first miss = %d, want 1", calls)
	}
	// Second inspect of the same missing name hits the negative cache (0 extra CRI calls).
	if code := inspect("my-container-name"); code != http.StatusNotFound {
		t.Fatalf("cached miss code = %d, want 404", code)
	}
	if calls := criImages.calls.Load(); calls != 1 {
		t.Fatalf("CRI calls after cached miss = %d, want 1", calls)
	}

	// After a build/pull populates the image and bumps imageLock.noteChange(),
	// the negative cache is immediately invalidated.
	store.mu.Lock()
	store.records["my-container-name"] = &images.Image{Name: "my-container-name"}
	store.records["docker.io/library/my-container-name:latest"] = &images.Image{Name: "docker.io/library/my-container-name:latest"}
	store.mu.Unlock()
	s.imageLock.noteChange()

	if code := inspect("my-container-name"); code != http.StatusOK {
		t.Fatalf("inspect after noteChange = %d, want 200", code)
	}
	if calls := criImages.calls.Load(); calls != 2 {
		t.Fatalf("CRI calls after invalidation = %d, want 2", calls)
	}
}

// GET /volumes caches immutable metadata and pre-filters by name; GET /system/df
// caches idle (RefCount == 0) volume disk usage and invalidates on writes or removal.
func TestVolumeMetaAndIdleUsageCaches(t *testing.T) {
	oldStore := volumeStore
	volumeStore = t.TempDir()
	t.Cleanup(func() { volumeStore = oldStore })
	for _, d := range []string{"volumes", "volume-meta", "volume-trash"} {
		if err := os.MkdirAll(filepath.Join(volumeStore, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := ensureVolume("alpha", map[string]string{"env": "ci"}); err != nil {
		t.Fatal(err)
	}
	if err := ensureVolume("beta", map[string]string{"env": "dev"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volumePath("alpha"), "data.bin"), make([]byte, 32<<10), 0644); err != nil {
		t.Fatal(err)
	}

	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	// GET /volumes with name filter must only return alpha and populate cache for alpha.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, `/volumes?filters={"name":["^alpha$"]}`, nil)
	if err := s.volumes(rec, req, ""); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET /volumes filtered: %v %d", err, rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"alpha"`) || strings.Contains(rec.Body.String(), `"beta"`) {
		t.Fatalf("filtered volume list = %s", rec.Body.String())
	}

	// First volumeDiskUsage populates idle usage cache for alpha (RefCount == 0).
	vols1 := s.volumeDiskUsage("")
	var alphaSize1 int64
	for _, v := range vols1 {
		if v.Name == "alpha" {
			alphaSize1 = v.UsageData.Size
		}
	}
	if alphaSize1 < 32<<10 {
		t.Fatalf("alpha size = %d, want >= 32 KiB", alphaSize1)
	}
	_, cached := volCacheCurrent().usage.Load("alpha")
	if !cached {
		t.Fatal("expected idle volume alpha to be stored in volCache.usage")
	}

	// Writing a new file into alpha updates root dir mtime (and noteVolumeWritten
	// bumps modGen); either invalidates the cached size immediately.
	if err := os.WriteFile(filepath.Join(volumePath("alpha"), "more.bin"), make([]byte, 64<<10), 0644); err != nil {
		t.Fatal(err)
	}
	noteVolumeWritten("alpha")
	vols2 := s.volumeDiskUsage("")
	var alphaSize2 int64
	for _, v := range vols2 {
		if v.Name == "alpha" {
			alphaSize2 = v.UsageData.Size
		}
	}
	if alphaSize2 <= alphaSize1 {
		t.Fatalf("alpha size did not refresh after write: %d -> %d", alphaSize1, alphaSize2)
	}
}

// Network firewall batching formats valid iptables-restore --noflush scripts
// and falls back cleanly to per-rule iptables invocations on failure or recovery.
func TestFirewallBatchFormatAndFallback(t *testing.T) {
	n := &workerNetwork{
		ID:     strings.Repeat("a", 64),
		Driver: "bridge",
		Subnet: netip.MustParsePrefix("10.90.1.0/24"),
	}
	oldRestore, oldRule := runIPTablesRestore, runIPTablesRule
	t.Cleanup(func() { runIPTablesRestore, runIPTablesRule = oldRestore, oldRule })

	var restoreScripts []string
	var ruleCalls int
	runIPTablesRestore = func(_ context.Context, script string) ([]byte, error) {
		restoreScripts = append(restoreScripts, script)
		return nil, nil
	}
	runIPTablesRule = func(_ context.Context, _, _ string, _ bool, _ ...string) error {
		ruleCalls++
		return nil
	}

	// Fresh create batches all 3 rules across *filter and *nat in 1 restore call.
	if err := n.firewallBatch(context.Background(), true, true); err != nil {
		t.Fatalf("firewallBatch add fresh: %v", err)
	}
	if len(restoreScripts) != 1 || ruleCalls != 0 {
		t.Fatalf("fresh add: restore=%d rule=%d, want 1 and 0", len(restoreScripts), ruleCalls)
	}
	if !strings.Contains(restoreScripts[0], "*filter\n-I FORWARD ") || !strings.Contains(restoreScripts[0], "*nat\n-I POSTROUTING ") || !strings.HasSuffix(restoreScripts[0], "COMMIT\n") {
		t.Fatalf("unexpected iptables-restore add script:\n%s", restoreScripts[0])
	}

	// Teardown batches -D rules in 1 restore call.
	restoreScripts = nil
	if err := n.firewall(context.Background(), false); err != nil {
		t.Fatalf("firewall delete: %v", err)
	}
	if len(restoreScripts) != 1 || !strings.Contains(restoreScripts[0], "-D FORWARD ") || !strings.Contains(restoreScripts[0], "-D POSTROUTING ") {
		t.Fatalf("unexpected iptables-restore delete script:\n%v", restoreScripts)
	}

	// On iptables-restore failure, fallback calls individual rule() for every rule.
	runIPTablesRestore = func(_ context.Context, _ string) ([]byte, error) {
		return []byte("rule missing"), errors.New("exit 1")
	}
	ruleCalls = 0
	if err := n.firewall(context.Background(), false); err != nil {
		t.Fatalf("firewall delete fallback: %v", err)
	}
	if ruleCalls != 3 {
		t.Fatalf("fallback rule calls = %d, want 3", ruleCalls)
	}

	// Recovery (batch=false) skips restore and runs idempotent per-rule checks.
	ruleCalls = 0
	if err := n.firewallBatch(context.Background(), true, false); err != nil {
		t.Fatalf("firewall recovery: %v", err)
	}
	if ruleCalls != 3 {
		t.Fatalf("recovery rule calls = %d, want 3", ruleCalls)
	}
}

// An untrusted reader whose env-mode non-gobuild store directory exists on disk
// but is completely empty gets an ephemeral writable directory without mounting
// or unmounting a kernel overlayfs. Populated stores and gobuild still mount.
func TestEmptyEnvReaderStoreSkipsKernelOverlayMount(t *testing.T) {
	useFence(t, "boot-a")
	oldMount, oldSkip := cacheOverlayMount, skipEmptyReaderOverlay
	t.Cleanup(func() { cacheOverlayMount, skipEmptyReaderOverlay = oldMount, oldSkip })
	skipEmptyReaderOverlay = func() bool { return true }
	var mounted []string
	cacheOverlayMount = func(lowers []string, baseDir string, _ cacheViewOptions) (string, error) {
		mounted = append(mounted, filepath.Base(baseDir))
		merged := filepath.Join(baseDir, "merged")
		if err := os.MkdirAll(merged, 0777); err != nil {
			return "", err
		}
		return merged, nil
	}

	// Populate gomod; leave npm (non-partitioned env-mode) and gobuild
	// directories existing on disk but completely empty.
	fillStore(t, "marker", "populated")
	if err := os.MkdirAll(filepath.Join(cacheRoot, "scopes/default/npm"), 0777); err != nil {
		t.Fatal(err)
	}

	plan := decide(t, defaultCachePolicy(), dockerConfig{Labels: map[string]string{
		"io.micropod.cache":       "gomod,gobuild,npm",
		"io.micropod.cache.trust": "untrusted",
	}}, nodeGoFacts())
	shim := filepath.Join(filepath.Dir(cacheRoot), "empty-env-reader", "shim")
	a := openCacheMounts(&plan, shim)
	defer a.close()

	if a.access["npm"] != accessCopyOnWrite || a.skipped["npm"] != "" {
		t.Fatalf("empty npm view: access=%q skipped=%q, want copy-on-write and unskipped", a.access["npm"], a.skipped["npm"])
	}
	for _, m := range mounted {
		if strings.Contains(m, "npm") {
			t.Fatalf("empty env-mode npm store unexpectedly called cacheOverlayMount: %v", mounted)
		}
	}
	if !slices.ContainsFunc(mounted, func(s string) bool { return strings.Contains(s, "gomod") }) {
		t.Fatalf("populated gomod did not mount overlay: %v", mounted)
	}
	if !slices.ContainsFunc(mounted, func(s string) bool { return strings.Contains(s, "gobuild") }) {
		t.Fatalf("gobuild did not mount overlay: %v", mounted)
	}
	// Ephemeral npm directory is writable and removed cleanly on release.
	_, npmSrc := mountAt(t, a, cacheMountRoot+"/npm")
	if err := os.WriteFile(filepath.Join(npmSrc, "tmp.txt"), []byte("ephemeral"), 0666); err != nil {
		t.Fatalf("write into ephemeral empty reader view: %v", err)
	}
	a.release()
	if exists(filepath.Dir(npmSrc)) {
		t.Fatalf("ephemeral reader view directory survived release: %s", filepath.Dir(npmSrc))
	}
}

// seedRelay and precheckRequiresWithFallback fall back to the local built-in
// depproxy cache-only endpoint when the external rig proxy answers with a
// cache-only 404, while preserving noCacheOnly detection for non-cache-only errors.
func TestSeedRelayAndPrecheckFallbackToLocalDepproxy(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(depproxyCacheOnlyHeader, depproxyCacheOnlyGo)
		switch r.URL.Path {
		case "/cache-only/go/example.com/a/@v/v1.0.0.mod":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "module example.com/a\n")
		case "/cache-only/go/example.com/b/@v/v1.0.0.mod":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer primary.Close()

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(depproxyCacheOnlyHeader, depproxyCacheOnlyGo)
		if r.URL.Path == "/cache-only/go/example.com/b/@v/v1.0.0.mod" {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "module example.com/b\n")
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fallback.Close()

	reqs := []modRequire{
		{Path: "example.com/a", Version: "v1.0.0"},
		{Path: "example.com/b", Version: "v1.0.0"},
		{Path: "example.com/missing", Version: "v1.0.0"},
	}
	kept, err := precheckRequiresWithFallback(context.Background(), primary.URL+"/cache-only/go", fallback.URL+"/cache-only/go", reqs)
	if err != nil {
		t.Fatalf("precheckRequiresWithFallback: %v", err)
	}
	if len(kept) != 2 || kept[0].Path != "example.com/a" || kept[1].Path != "example.com/b" {
		t.Fatalf("kept = %+v, want a and b", kept)
	}

	relay := newSeedRelayWithFallback(primary.URL+"/cache-only/go", fallback.URL+"/cache-only/go", 1<<20)
	rec := httptest.NewRecorder()
	relay.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/go/example.com/b/@v/v1.0.0.mod", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "module example.com/b" {
		t.Fatalf("fallback relay answered %d %q, want 200 module example.com/b", rec.Code, rec.Body.String())
	}
	if relay.noCacheOnly.Load() {
		t.Fatal("fallback unexpectedly marked primary as noCacheOnly")
	}

	// A primary answering 404 WITHOUT the cache-only header must still mark
	// noCacheOnly=true and NOT fall back.
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer broken.Close()
	relay2 := newSeedRelayWithFallback(broken.URL+"/cache-only/go", fallback.URL+"/cache-only/go", 1<<20)
	rec2 := httptest.NewRecorder()
	relay2.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/go/example.com/b/@v/v1.0.0.mod", nil))
	if rec2.Code != http.StatusNotFound || !relay2.noCacheOnly.Load() {
		t.Fatalf("non-cache-only primary: code=%d noCacheOnly=%v, want 404 and true", rec2.Code, relay2.noCacheOnly.Load())
	}
}

// Exercises the lock-free sync.Map / atomic.Pointer hot paths concurrently
// (apiMetrics.recordHTTP, imageMissCache, immutableLayerSizeCache,
// dockerImageConfigCache, and volCache).
func TestLockFreeSyncMapHotPaths(t *testing.T) {
	oldVolStore, oldCacheRoot := volumeStore, cacheRoot
	volumeStore, cacheRoot = t.TempDir(), t.TempDir()
	t.Cleanup(func() { volumeStore, cacheRoot = oldVolStore, oldCacheRoot })

	var metrics apiMetrics
	var misses imageMissCache
	var layers immutableLayerSizeCache
	var configs dockerImageConfigCache

	const workers = 16
	const iters = 100
	var wg sync.WaitGroup
	now := time.Now()
	st := unix.Stat_t{Dev: 1, Ino: 42}
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				metrics.recordHTTP("docker_api", http.MethodGet, "/v1.47/containers/json", http.StatusOK, now, 250*time.Microsecond, "")
				key := imageMissKey{raw: fmt.Sprintf("missing-%d", i%8)}
				misses.put(1, key, "No such image", now)
				if _, ok := misses.get(1, key, now); !ok {
					t.Errorf("worker %d iter %d: imageMissCache miss", id, i)
				}
				layerKey := fmt.Sprintf("sha256:%064x", i%16)
				layers.put(1, layerKey, int64(4096+i))
				if sz, ok := layers.get(1, layerKey); !ok || sz <= 0 {
					t.Errorf("worker %d iter %d: immutableLayerSizeCache miss (%d, %v)", id, i, sz, ok)
				}
				imgID := fmt.Sprintf("sha256:%064x", (id+i)%8)
				configs.store(imgID, dockerImageConfig{created: now.Unix()})
				if _, ok := configs.configs.Load(imgID); !ok {
					t.Errorf("worker %d iter %d: dockerImageConfigCache miss", id, i)
				}
				volName := fmt.Sprintf("vol-%d", i%4)
				gen := volumeModGen(volName)
				storeCachedVolumeUsage(volName, gen, st, 1024, now)
				_, _ = lookupCachedVolumeUsage(volName, gen, st, now)
				if i%10 == 0 {
					noteVolumeWritten(volName)
				}
			}
		}(w)
	}
	wg.Wait()

	summary, _ := metrics.snapshot()
	routes := summary["routes"].(map[string]routeStats)
	if got := routes["GET /containers/json"].Count; got != workers*iters {
		t.Fatalf("GET /containers/json count = %d, want %d", got, workers*iters)
	}
	// Verify apiMetrics.recordHTTP did not touch m.mu on healthy 200 requests.
	metrics.mu.Lock()
	metrics.recordHTTP("docker_api", http.MethodGet, "/v1.47/containers/json", http.StatusOK, now, 100*time.Microsecond, "")
	metrics.mu.Unlock()
	summary2, _ := metrics.snapshot()
	routes2 := summary2["routes"].(map[string]routeStats)
	if got := routes2["GET /containers/json"].Count; got != workers*iters+1 {
		t.Fatalf("healthy recordHTTP count = %d, want %d", got, workers*iters+1)
	}
}
