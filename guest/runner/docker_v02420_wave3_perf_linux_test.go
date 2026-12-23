package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestStandbyPoolLowWaterAllowsEmergencyRefillWithoutBreakingHeadroom(t *testing.T) {
	s := &dockerEngine{}
	s.capacity.mu.Lock()
	s.capacity.sample = kernelSample{at: time.Now(), cpus: 16, cpuBusyFraction: 0.40}
	s.capacity.mu.Unlock()

	// Idle engine refills to full target.
	if got := s.standbyPoolTargetForLoad(2, 8); got != 8 {
		t.Fatalf("idle refill target = %d, want 8", got)
	}

	// Active start pauses refill when ready > 0, but permits emergency low-water
	// refill (2 pods) when the pool is completely empty so bursts don't starve it.
	s.capacity.starting.Add(1)
	if got := s.standbyPoolTargetForLoad(1, 8); got != 0 {
		t.Fatalf("non-empty pool during start = %d, want 0", got)
	}
	if got := s.standbyPoolTargetForLoad(0, 8); got != standbyLowWaterTarget {
		t.Fatalf("empty pool low-water target during 1 start = %d, want %d", got, standbyLowWaterTarget)
	}

	// Heavy concurrent start storm (>= max(4, cpus/4)) pauses even low-water refill.
	s.capacity.starting.Add(3) // total 4 == cpus/4
	if got := s.standbyPoolTargetForLoad(0, 8); got != 0 {
		t.Fatalf("empty pool during heavy start storm = %d, want 0", got)
	}
	s.capacity.starting.Add(-4)

	// High CPU (90% >= 85% normal threshold, < 95% low-water threshold):
	// pauses normal refill when ready > 0, allows low-water when empty.
	s.capacity.mu.Lock()
	s.capacity.sample = kernelSample{at: time.Now(), cpus: 16, cpuBusyFraction: 0.90}
	s.capacity.mu.Unlock()
	if got := s.standbyPoolTargetForLoad(1, 8); got != 0 {
		t.Fatalf("non-empty pool at 90%% CPU = %d, want 0", got)
	}
	if got := s.standbyPoolTargetForLoad(0, 8); got != standbyLowWaterTarget {
		t.Fatalf("empty pool at 90%% CPU = %d, want %d", got, standbyLowWaterTarget)
	}

	// Saturated CPU (>= 95%) pauses even low-water refill.
	s.capacity.mu.Lock()
	s.capacity.sample = kernelSample{at: time.Now(), cpus: 16, cpuBusyFraction: 0.96}
	s.capacity.mu.Unlock()
	if got := s.standbyPoolTargetForLoad(0, 8); got != 0 {
		t.Fatalf("empty pool at 96%% CPU = %d, want 0", got)
	}

	// Stopping engine never refills even when empty.
	s.capacity.mu.Lock()
	s.capacity.sample = kernelSample{at: time.Now(), cpus: 16, cpuBusyFraction: 0.10}
	s.capacity.mu.Unlock()
	s.mu.Lock()
	s.machineStopping = true
	s.mu.Unlock()
	if got := s.standbyPoolTargetForLoad(0, 8); got != 0 {
		t.Fatalf("stopping engine refill target = %d, want 0", got)
	}
}

func TestCacheDirtyMarkElidesRedundantSyncForConcurrentWritersAndResetsOnClear(t *testing.T) {
	needRoot(t)
	useCacheRoot(t)
	useBoot(t, "boot-wave3")
	old, oldDir := cacheDirty, syncMarkDir
	cacheDirty = newCacheDirtyTracker()
	t.Cleanup(func() { cacheDirty, syncMarkDir = old, oldDir })

	var syncCalls atomic.Int32
	syncMarkDir = func(dir string) error {
		syncCalls.Add(1)
		return syncDir(dir)
	}

	plan := decide(t, defaultCachePolicy(), dockerConfig{}, testFacts(golangEnv, nil))

	// Writer 1: clean unit -> must sync marks once.
	a := openCacheMounts(&plan, "")
	if len(a.units) == 0 {
		t.Fatalf("writer 1 attached no units (skipped=%v)", a.skipped)
	}
	if got := syncCalls.Load(); got != 1 {
		t.Fatalf("writer 1 syncMarkDir calls = %d, want 1", got)
	}
	marker := dirtyMarker("default", a.units[0])
	var st1 unix.Stat_t
	if err := unix.Lstat(marker, &st1); err != nil {
		t.Fatalf("stat marker after writer 1: %v", err)
	}

	// Writer 2 arriving while Writer 1 holds the dirty units: must rotate the
	// marker inode (defeating paused clearers) WITHOUT paying a second barrier fsync.
	b := openCacheMounts(&plan, "")
	if len(b.units) == 0 {
		t.Fatalf("writer 2 attached no units (skipped=%v)", b.skipped)
	}
	if got := syncCalls.Load(); got != 1 {
		t.Fatalf("writer 2 syncMarkDir calls = %d, want 1 (elided redundant barrier fsync)", got)
	}
	var st2 unix.Stat_t
	if err := unix.Lstat(marker, &st2); err != nil {
		t.Fatalf("stat marker after writer 2: %v", err)
	}
	if st2.Ino == st1.Ino {
		t.Fatalf("writer 2 did not rotate marker inode (%d == %d); paused clearer could race", st2.Ino, st1.Ino)
	}

	// Release both writers and clear marks: Writer 3 must sync fresh marks again.
	a.release()
	closeMounts(a.files)
	b.release()
	closeMounts(b.files)
	if err := cacheDirty.syncOnce(); err != nil {
		t.Fatal(err)
	}

	c := openCacheMounts(&plan, "")
	defer func() {
		c.release()
		closeMounts(c.files)
	}()
	if got := syncCalls.Load(); got != 2 {
		t.Fatalf("writer 3 after clear syncMarkDir calls = %d, want 2", got)
	}
}

type pruneLockCheckLeases struct {
	leases.LeasesClient
	onSyncDelete func(context.Context)
}

func (l *pruneLockCheckLeases) Create(_ context.Context, req *leases.CreateRequest, _ ...grpc.CallOption) (*leases.CreateResponse, error) {
	return &leases.CreateResponse{Lease: &leases.Lease{ID: req.GetID()}}, nil
}

func (l *pruneLockCheckLeases) Delete(ctx context.Context, req *leases.DeleteRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	if req.GetSync() && l.onSyncDelete != nil {
		l.onSyncDelete(ctx)
	}
	return &emptypb.Empty{}, nil
}

func (l *pruneLockCheckLeases) List(_ context.Context, _ *leases.ListRequest, _ ...grpc.CallOption) (*leases.ListResponse, error) {
	return &leases.ListResponse{}, nil
}

type pruneLockCheckCRI struct {
	*dfCRI
}

func (*pruneLockCheckCRI) RemoveImage(_ context.Context, _ *cri.RemoveImageRequest, _ ...grpc.CallOption) (*cri.RemoveImageResponse, error) {
	return &cri.RemoveImageResponse{}, nil
}

type pruneLockCheckRuntime struct {
	cri.RuntimeServiceClient
}

func (*pruneLockCheckRuntime) ListContainers(_ context.Context, _ *cri.ListContainersRequest, _ ...grpc.CallOption) (*cri.ListContainersResponse, error) {
	return &cri.ListContainersResponse{}, nil
}

func TestPruneImagesReleasesImageLockBeforeCollectGarbage(t *testing.T) {
	const (
		imgID  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		digest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)
	target := &types.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest, Size: 64}
	store := &countingDeleteImageStore{
		rows: map[string]*images.Image{
			imgID: {Name: imgID, Target: target},
		},
	}
	criClient := &pruneLockCheckCRI{
		dfCRI: &dfCRI{
			list: []*cri.Image{{Id: imgID}},
			status: map[string]*cri.ImageStatusResponse{
				imgID: {
					Image: &cri.Image{Id: imgID},
					Info:  map[string]string{"info": `{"imageSpec":{"created":"2026-01-01T00:00:00Z"}}`},
				},
			},
		},
	}
	snapStore := emptySnaps{}
	contentStore := emptyContent{}

	var engine *dockerEngine
	var lockFreeDuringGC atomic.Bool
	leaseFake := &pruneLockCheckLeases{
		onSyncDelete: func(ctx context.Context) {
			// Verify a concurrent image use (e.g. docker inspect / create)
			// acquires imageLock immediately WITHOUT waiting for collectGarbage.
			checkCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			rel, err := engine.useImages(checkCtx, "inspect during gc")
			if err == nil {
				rel()
				lockFreeDuringGC.Store(true)
			}
		},
	}
	engine = &dockerEngine{
		node: node{
			runtime:     &pruneLockCheckRuntime{},
			images:      criClient,
			imageStore:  store,
			storeLeases: leaseFake,
			content:     contentStore,
			snapStore:   snapStore,
		},
		containers: map[string]*dockerContainer{},
	}

	req := httptest.NewRequest(http.MethodPost, "/v1.47/images/prune", nil)
	w := httptest.NewRecorder()
	if err := engine.pruneImages(w, req); err != nil {
		t.Fatalf("pruneImages: %v", err)
	}
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", w.Code, w.Body)
	}
	if !lockFreeDuringGC.Load() {
		t.Fatal("imageLock was still held exclusively during collectGarbage")
	}
}

func TestPrepareDirectDockerRootFSVerifiedParentCacheSkipsStatRPCsOnWarmStarts(t *testing.T) {
	oldWrite := writeRecord
	oldElide := canElideRootFSPrepareCommit
	t.Cleanup(func() {
		writeRecord = oldWrite
		canElideRootFSPrepareCommit = oldElide
	})
	writeRecord = func(dockerRecord, string, bool) (bool, error) { return true, nil }
	canElideRootFSPrepareCommit = func(string) bool { return true }

	imgID := "sha256:" + strings.Repeat("3", 64)
	parent := "sha256:" + strings.Repeat("4", 64)
	snaps := &countingStatSnapshots{
		keyedRootFSSnapshots: keyedRootFSSnapshots{infos: map[string]*snapshots.Info{
			parent: {Name: parent, Kind: snapshots.Kind_COMMITTED},
		}},
	}
	s := &dockerEngine{node: node{snapshots: snaps}}
	s.directRetainedRootFS.Store(1)
	s.imageConfigs.store(imgID, dockerImageConfig{chains: []string{parent}})

	// 1. Cold start of parent: runs 2 overlapped Stat RPCs (parent + own) and caches parent.
	c1 := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("a", 64), ImageID: imgID, Name: "c1", Phase: "starting"}, changed: make(chan struct{})}
	if _, ok, err := s.prepareDirectDockerRootFS(t.Context(), c1); err != nil || !ok {
		t.Fatalf("cold start: ok=%v err=%v", ok, err)
	}
	if got := snaps.statCalls.Load(); got != 2 {
		t.Fatalf("cold start statCalls = %d, want 2", got)
	}

	// 2. Warm start of same parent image: 0 Stat RPCs!
	snaps.statCalls.Store(0)
	c2 := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("b", 64), ImageID: imgID, Name: "c2", Phase: "starting"}, changed: make(chan struct{})}
	if _, ok, err := s.prepareDirectDockerRootFS(t.Context(), c2); err != nil || !ok {
		t.Fatalf("warm start: ok=%v err=%v", ok, err)
	}
	if got := snaps.statCalls.Load(); got != 0 {
		t.Fatalf("warm start statCalls = %d, want 0", got)
	}

	// 3. After an imageLock drop advances dropGeneration, cache invalidates and re-verifies.
	rel, err := s.imageLock.drop(t.Context(), "test drop", "")
	if err != nil {
		t.Fatal(err)
	}
	rel()
	snaps.statCalls.Store(0)
	c3 := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("c", 64), ImageID: imgID, Name: "c3", Phase: "starting"}, changed: make(chan struct{})}
	if _, ok, err := s.prepareDirectDockerRootFS(t.Context(), c3); err != nil || !ok {
		t.Fatalf("post-drop start: ok=%v err=%v", ok, err)
	}
	if got := snaps.statCalls.Load(); got != 2 {
		t.Fatalf("post-drop start statCalls = %d, want 2", got)
	}
}

func TestRetireContainerDefersSyncToRootFSReclaimCommit(t *testing.T) {
	oldStateRoot := dockerStateRoot
	oldElide := canElideRootFSRetireCommit
	dockerStateRoot = t.TempDir()
	t.Cleanup(func() {
		dockerStateRoot = oldStateRoot
		canElideRootFSRetireCommit = oldElide
	})
	for _, sub := range []string{"containers", "retired"} {
		if err := os.MkdirAll(filepath.Join(dockerStateRoot, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	canElideRootFSRetireCommit = func(string) bool { return true }

	id := strings.Repeat("d", 64)
	key := dockerRootFSKey(id)
	parent := "sha256:" + strings.Repeat("e", 64)
	snaps := &keyedRootFSSnapshots{infos: map[string]*snapshots.Info{
		key: {
			Name:   key,
			Kind:   snapshots.Kind_ACTIVE,
			Parent: parent,
			Labels: map[string]string{
				dockerRootFSOwner: id,
				snapshotGCRoot:    "2026-01-01T00:00:00Z",
			},
		},
	}}
	s := &dockerEngine{
		node:       node{snapshots: snaps},
		containers: map[string]*dockerContainer{},
	}
	c := &dockerContainer{
		dockerRecord: dockerRecord{
			ID:     id,
			Name:   "retire-fast",
			Phase:  "exited",
			RootFS: &dockerRootFS{Parent: parent, Ready: true},
		},
		changed: make(chan struct{}),
	}
	if err := os.MkdirAll(c.dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	s.containers[id] = c

	s.mu.Lock()
	finalize, afterReclaim, err := s.retireContainerForReclaimLocked(c, true)
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("retireContainerForReclaimLocked: %v", err)
	}
	if finalize != nil || afterReclaim == nil {
		t.Fatalf("expected deferred finalizeAfterReclaim when elision is enabled, got finalize=%v after=%v", finalize != nil, afterReclaim != nil)
	}
	// finalized must not be closed yet until reclaim commits.
	select {
	case <-c.finalized:
		t.Fatal("c.finalized closed before reclaimDockerRootFSWithCommit ran")
	default:
	}

	retired := filepath.Join(dockerStateRoot, "retired", id)
	committed, err := s.reclaimDockerRootFSWithCommit(t.Context(), c, retired, afterReclaim)
	if err != nil || !committed {
		t.Fatalf("reclaimDockerRootFSWithCommit = (%v, %v), want (true, nil)", committed, err)
	}
	select {
	case <-c.finalized:
	default:
		t.Fatal("c.finalized was not closed after reclaimDockerRootFSWithCommit")
	}
	if _, err := os.Stat(retired); !os.IsNotExist(err) {
		t.Fatalf("retired dir %s still exists after reclaim", retired)
	}
}

func TestHarvestWriterUpperParallelMovesNewEntriesAndSkipsSealed(t *testing.T) {
	upper := t.TempDir()
	storeDir := t.TempDir()
	sealedDir := t.TempDir()

	// Create 16 shards x 8 entries: half already exist in sealedDir, half are new.
	wantMoved := uint64(1) // trim.txt
	if err := os.WriteFile(filepath.Join(upper, "trim.txt"), []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	for s := 0; s < 16; s++ {
		for j := 0; j < 8; j++ {
			sum := sha256.Sum256([]byte{byte(s), byte(j), 42})
			hexStr := hex.EncodeToString(sum[:])
			shard := hexStr[:2]
			name := hexStr + "-a"
			if err := os.MkdirAll(filepath.Join(upper, shard), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(upper, shard, name), []byte("payload"), 0o600); err != nil {
				t.Fatal(err)
			}
			if j%2 == 0 {
				if err := os.MkdirAll(filepath.Join(sealedDir, shard), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(sealedDir, shard, name), []byte("sealed"), 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				wantMoved++
			}
		}
	}

	storeFD, err := os.Open(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer storeFD.Close()
	sealedFD, err := os.Open(sealedDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sealedFD.Close()

	moved, err := harvestWriterUpper(upper, storeFD, []*os.File{sealedFD})
	if err != nil {
		t.Fatalf("harvestWriterUpper: %v", err)
	}
	if moved != wantMoved {
		t.Fatalf("moved = %d, want %d", moved, wantMoved)
	}
	if _, err := os.Stat(filepath.Join(storeDir, "trim.txt")); err != nil {
		t.Fatalf("trim.txt not moved to store: %v", err)
	}
}
