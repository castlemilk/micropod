//go:build linux

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestArchiveHeaderAndUpperGoVersion(t *testing.T) {
	arch := runtime.GOARCH
	otherArch := "amd64"
	if arch == "amd64" {
		otherArch = "arm64"
	}

	makeArchive := func(goarch, ver string) []byte {
		return []byte("!<arch>\n__.PKGDEF       0           0     0     644     128       `\ngo object linux " + goarch + " " + ver + " X:nodwarf5\npackage p\n")
	}

	if got := archiveHeaderGoVersion(makeArchive(arch, "go1.27.4"), arch); got != "go1.27.4" {
		t.Fatalf("native archive version = %q, want go1.27.4", got)
	}
	if got := archiveHeaderGoVersion(makeArchive(arch, "go1.28beta1"), arch); got != "go1.28beta1" {
		t.Fatalf("beta archive version = %q, want go1.28beta1", got)
	}
	if got := archiveHeaderGoVersion(makeArchive(otherArch, "go1.27.4"), arch); got != "" {
		t.Fatalf("cross-arch archive version = %q, want empty", got)
	}
	if got := archiveHeaderGoVersion([]byte("not an archive go object linux "+arch+" go1.27.4\n"), arch); got != "" {
		t.Fatalf("non-archive header = %q, want empty", got)
	}
	if got := archiveHeaderGoVersion(makeArchive(arch, "go1.27;bad"), arch); got != "" {
		t.Fatalf("malformed version = %q, want empty", got)
	}

	upper := t.TempDir()
	shard := filepath.Join(upper, "ab")
	if err := os.MkdirAll(shard, 0755); err != nil {
		t.Fatal(err)
	}
	// Non-archive -d file should be skipped without consuming sample budget.
	if err := os.WriteFile(filepath.Join(shard, strings.Repeat("0", 64)+"-d"), []byte("plain stdout text"), 0644); err != nil {
		t.Fatal(err)
	}
	// Symlink must be ignored (O_NOFOLLOW).
	target := filepath.Join(t.TempDir(), "outside-d")
	if err := os.WriteFile(target, makeArchive(arch, "go1.99.0"), 0644); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(target, filepath.Join(shard, strings.Repeat("1", 64)+"-d"))

	// Valid native archive in another shard.
	shard2 := filepath.Join(upper, "cd")
	if err := os.MkdirAll(shard2, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shard2, strings.Repeat("2", 64)+"-d"), makeArchive(arch, "go1.27.4"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := upperGoArchiveVersion(upper); got != "go1.27.4" {
		t.Fatalf("upperGoArchiveVersion = %q, want go1.27.4", got)
	}
}

func TestSealedReaderExitMatchesUnpinnedRunnerByGoVersion(t *testing.T) {
	useSealed(t)
	q, _ := testSeeder(t, `{"goProxy":"http://127.0.0.1:1/go","proxyUntrusted":true,"sealedGo":{"mode":"modules","toolchains":["docker.io/library/golang@sha256:abababababababababababababababababababababababababababababababab"]}}`, nil)
	q.cacheOnly.ok, q.cacheOnly.at = true, time.Now()
	q.mu.Lock()
	info := q.keys[testKey]
	info.goVersion = "go1.27.4"
	q.keys[testKey] = info
	q.mu.Unlock()

	ws := t.TempDir()
	q.engine.workspace = ws
	proj := filepath.Join(ws, "proj")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	goMod := "module example.com/p\n\ngo 1.26.0\n\nrequire github.com/google/uuid v1.6.0\n"
	if err := os.WriteFile(filepath.Join(proj, "go.mod"), []byte(goMod), 0644); err != nil {
		t.Fatal(err)
	}
	gm, _ := parseHarvestGoMod([]byte(goMod), "go1.27.4")
	saveSealedState(testKey, sealedKeyState{Batches: map[string]*sealedBatch{
		"m1": {Kind: "modules", Status: "published", RequireDigest: gm.digest, Modules: []string{"github.com/google/uuid@v1.6.0"}},
	}})

	// Unpinned CI runner image (e.g. cuttlefish/gha-job installing Go into hostedtoolcache).
	unpinnedID := "sha256:" + strings.Repeat("9", 64)
	c := &dockerContainer{dockerRecord: dockerRecord{
		ID:      strings.Repeat("d", 64),
		ImageID: unpinnedID,
		Config:  dockerConfig{WorkingDir: "/workspace", HostConfig: dockerHost{Binds: []string{proj + ":/workspace"}}},
		Cache:   &cachePlan{Scope: "cf-ci"},
	}}
	held := startHeld(t, q.engine, c)

	makeUpper := func(goarch, ver string) string {
		u := filepath.Join(t.TempDir(), "upper")
		if err := os.MkdirAll(u, 0777); err != nil {
			t.Fatal(err)
		}
		body := "!<arch>\n__.PKGDEF       0           0     0     644     128       `\ngo object linux " + goarch + " " + ver + " X:nodwarf5\ngithub.com/google/uuid@v1.6.0/dce.go"
		writeEntries(t, u, goEntry{action: hexOf("uuid-" + ver + "-" + goarch), output: hexOf(body), body: []byte(body)})
		return u
	}

	arch := runtime.GOARCH
	otherArch := "amd64"
	if arch == "amd64" {
		otherArch = "arm64"
	}

	// 1. Warm unpinned runner with matching native go1.27.4 stamps lastUse and returns below-threshold.
	few := uint64(20)
	vWarm := &goViewState{Lowers: []string{"sealed:" + testKey[:12] + "/std@gen-000001"}, UpperEntries: &few, upper: makeUpper(arch, "go1.27.4")}
	if got := q.readerExit(c, held, vWarm); got != harvestBelowThreshold {
		t.Fatalf("warm matched unpinned runner: got %q, want %q", got, harvestBelowThreshold)
	}
	if q.lastUse[testKey]["m1"] == 0 {
		t.Fatal("warm matched unpinned runner did not stamp lastUse on pinned key's batch")
	}

	// 2. Unpinned runner with unmatched Go version (go1.27.5) stays not-pinned and records version metric.
	many := uint64(400)
	vUnmatched := &goViewState{Lowers: []string{"sealed:" + testKey[:12] + "/std@gen-000001"}, UpperEntries: &many, upper: makeUpper(arch, "go1.27.5")}
	if got := q.readerExit(c, held, vUnmatched); got != harvestNotPinned {
		t.Fatalf("unmatched version runner: got %q, want %q", got, harvestNotPinned)
	}

	// 3. Unpinned runner with cross-arch archive stays not-pinned (never misrouted to native toolchain).
	vCross := &goViewState{Lowers: []string{"sealed:" + testKey[:12] + "/std@gen-000001"}, UpperEntries: &many, upper: makeUpper(otherArch, "go1.27.4")}
	if got := q.readerExit(c, held, vCross); got != harvestNotPinned {
		t.Fatalf("cross-arch runner: got %q, want %q", got, harvestNotPinned)
	}

	// 4. Cold miss on unpinned runner with matching native go1.27.4 queues harvest against owner-pinned key.
	vMiss := &goViewState{Lowers: []string{"sealed:" + testKey[:12] + "/std@gen-000001"}, UpperEntries: &many, upper: makeUpper(arch, "go1.27.4")}
	if got := q.readerExit(c, held, vMiss); got != harvestQueued {
		t.Fatalf("cold matched unpinned runner: got %q, want %q", got, harvestQueued)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		q.mu.Lock()
		p := q.pending
		q.mu.Unlock()
		if p == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	snap := q.metrics.snapshot()
	unpinnedVers, _ := snap["cache_sealed_unpinned_go_versions"].(map[string]uint64)
	matchedVers, _ := snap["cache_sealed_unpinned_matched_go_versions"].(map[string]uint64)
	if unpinnedVers["go1.27.5"] != 1 {
		t.Fatalf("cache_sealed_unpinned_go_versions = %v, want go1.27.5=1", unpinnedVers)
	}
	if matchedVers["go1.27.4"] != 2 {
		t.Fatalf("cache_sealed_unpinned_matched_go_versions = %v, want go1.27.4=2", matchedVers)
	}
}

type v0249PullCRI struct {
	wave2CRI
	imageRef string
}

func (c *v0249PullCRI) PullImage(_ context.Context, _ *cri.PullImageRequest, _ ...grpc.CallOption) (*cri.PullImageResponse, error) {
	return &cri.PullImageResponse{ImageRef: c.imageRef}, nil
}

func TestHostPullSkipsSyncFSWhenImageAlreadyDurable(t *testing.T) {
	nativePlat := platforms.DefaultSpec()
	layerData := []byte("host-pull-layer")
	layerDigest := digest.FromBytes(layerData)
	diffID := digest.FromString("host-pull-diff-1")
	chainID := identity.ChainID([]digest.Digest{diffID}).String()

	cfgBytes, _ := json.Marshal(ocispec.Image{
		Platform: ocispec.Platform{OS: nativePlat.OS, Architecture: nativePlat.Architecture},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{diffID}},
	})
	cfgDigest := digest.FromBytes(cfgBytes)
	manifestBytes, _ := json.Marshal(ocispec.Manifest{
		Config: ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: cfgDigest, Size: int64(len(cfgBytes))},
		Layers: []ocispec.Descriptor{{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: layerDigest, Size: int64(len(layerData))}},
	})
	manifestDigest := digest.FromBytes(manifestBytes)

	idxBytes, _ := json.Marshal(ocispec.Index{
		Manifests: []ocispec.Descriptor{{
			MediaType: ocispec.MediaTypeImageManifest,
			Digest:    manifestDigest,
			Size:      int64(len(manifestBytes)),
			Platform:  &ocispec.Platform{OS: nativePlat.OS, Architecture: nativePlat.Architecture},
		}},
	})
	idxDigest := digest.FromBytes(idxBytes)

	durableCutoff := time.Unix(1_700_000_000, 0)
	beforeCutoff := durableCutoff.Add(-time.Minute)
	afterCutoff := durableCutoff.Add(time.Minute)

	runPull := func(t *testing.T, useIndex bool, snapTime time.Time) (syncCalls int32, skippedDelta int64) {
		t.Helper()
		var syncs atomic.Int32
		oldSync := imageSync
		t.Cleanup(func() { imageSync = oldSync })
		imageSync = newImageSyncer(func() error {
			syncs.Add(1)
			return nil
		})
		imageSync.durableBefore.Store(durableCutoff.UnixNano())

		blobs := map[string][]byte{
			manifestDigest.String(): manifestBytes,
			cfgDigest.String():      cfgBytes,
			layerDigest.String():    layerData,
		}
		created := map[string]time.Time{
			manifestDigest.String(): beforeCutoff,
			cfgDigest.String():      beforeCutoff,
			layerDigest.String():    beforeCutoff,
		}
		target := &types.Descriptor{
			MediaType: ocispec.MediaTypeImageManifest,
			Digest:    manifestDigest.String(),
			Size:      int64(len(manifestBytes)),
		}
		if useIndex {
			blobs[idxDigest.String()] = idxBytes
			created[idxDigest.String()] = beforeCutoff
			target = &types.Descriptor{
				MediaType: ocispec.MediaTypeImageIndex,
				Digest:    idxDigest.String(),
				Size:      int64(len(idxBytes)),
			}
		}

		store := &wave2AutoIndexStore{
			records: map[string]*images.Image{
				"docker.io/library/alpine:3.23": {
					Name:   "docker.io/library/alpine:3.23",
					Target: target,
				},
			},
			config: cfgDigest.String(),
		}
		snaps := &wave2Snapshots{infos: map[string]*snapshots.Info{
			chainID: {
				Name:      chainID,
				Kind:      snapshots.Kind_COMMITTED,
				CreatedAt: timestamppb.New(snapTime),
			},
		}}
		criImg := &v0249PullCRI{wave2CRI: wave2CRI{store: store}, imageRef: cfgDigest.String()}
		s := &dockerEngine{
			node: node{
				images:     criImg,
				imageStore: store,
				content:    &wave2ContentStore{blobs: blobs, created: created},
				snapshots:  snaps,
			},
		}

		beforeSkipped := imageSyncsSkipped.Load()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1.47/images/create?fromImage=alpine&tag=3.23", nil)
		req = req.WithContext(withCacheOrigin(req.Context(), cacheOrigin{hostFacing: true}))
		if err := s.images(rec, req, "create"); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("host pull: err=%v code=%d body=%s", err, rec.Code, rec.Body)
		}
		return syncs.Load(), imageSyncsSkipped.Load() - beforeSkipped
	}

	// Case A: direct manifest, all blobs & snapshots predate DurableBefore -> 0 syncfs, +1 skipped.
	if syncs, skipped := runPull(t, false, beforeCutoff); syncs != 0 || skipped != 1 {
		t.Fatalf("durable direct manifest pull: syncs=%d skipped=%d, want 0 and 1", syncs, skipped)
	}
	// Case B: OCI image index, all blobs & snapshots predate DurableBefore -> 0 syncfs, +1 skipped.
	if syncs, skipped := runPull(t, true, beforeCutoff); syncs != 0 || skipped != 1 {
		t.Fatalf("durable OCI index pull: syncs=%d skipped=%d, want 0 and 1", syncs, skipped)
	}
	// Case C: snapshot committed after DurableBefore -> 1 syncfs, +0 skipped.
	if syncs, skipped := runPull(t, false, afterCutoff); syncs != 1 || skipped != 0 {
		t.Fatalf("fresh snapshot pull: syncs=%d skipped=%d, want 1 and 0", syncs, skipped)
	}
}

func TestRWLayerSizeCacheStaleWhileRevalidateAndUpperReuse(t *testing.T) {
	f := newDFFixture(t)
	upper := t.TempDir()
	if err := os.WriteFile(filepath.Join(upper, "a.bin"), make([]byte, 32<<10), 0644); err != nil {
		t.Fatal(err)
	}
	cid := strings.Repeat("a", 64)
	layerKey := dockerRootFSKey(cid)
	snapClient := &dfMountSnapshots{uppers: map[string]string{layerKey: upper}}
	f.engine.node.snapshots = snapClient

	oldWalk := rwLayerWalkFn
	t.Cleanup(func() { rwLayerWalkFn = oldWalk })
	var walks atomic.Int32
	walkDone := make(chan struct{}, 8)
	rwLayerWalkFn = func(dir string, workers int) int64 {
		walks.Add(1)
		sz := treeDiskBytesWorkers(dir, workers)
		select {
		case walkDone <- struct{}{}:
		default:
		}
		return sz
	}

	layers := map[string]string{cid: layerKey}
	// 1. Cold pass: 1 Mounts RPC, 1 walk.
	rows1 := []dockerContainerListRow{{ID: cid, ImageID: f.base}}
	f.engine.containerListSizes(context.Background(), rows1, layers)
	<-walkDone
	if walks.Load() != 1 || snapClient.mounts.Load() != 1 {
		t.Fatalf("cold pass: walks=%d mounts=%d, want 1 and 1", walks.Load(), snapClient.mounts.Load())
	}

	// 2. Age cached entry into the stale window (15s..60s): returns cached value
	//    immediately with 0 extra Mounts RPCs and schedules exactly one async refresh.
	raw, ok := f.engine.rwLayerSizes.entries.Load(layerKey)
	if !ok {
		t.Fatal("missing rwLayerSizes entry after cold pass")
	}
	entry := *raw.(*rwLayerSizeEntry)
	entry.measuredAt = time.Now().Add(-30 * time.Second)
	f.engine.rwLayerSizes.entries.Store(layerKey, &entry)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := []dockerContainerListRow{{ID: cid, ImageID: f.base}}
			f.engine.containerListSizes(context.Background(), r, layers)
			if r[0].SizeRw != rows1[0].SizeRw {
				t.Errorf("stale pass returned %d, want %d", r[0].SizeRw, rows1[0].SizeRw)
			}
		}()
	}
	wg.Wait()
	select {
	case <-walkDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async stale-while-revalidate refresh")
	}
	// Wait briefly for refreshing flag to clear.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, busy := f.engine.rwLayerSizes.refreshing.Load(layerKey); !busy {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if walks.Load() != 2 || snapClient.mounts.Load() != 1 {
		t.Fatalf("stale-while-revalidate: walks=%d mounts=%d, want 2 and 1", walks.Load(), snapClient.mounts.Load())
	}

	// 3. Mutate upperdir mtime: forces synchronous walk while STILL reusing cached
	//    upperdir path (0 extra Mounts RPCs!).
	if err := os.WriteFile(filepath.Join(upper, "b.bin"), make([]byte, 64<<10), 0644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(upper, future, future)

	rows3 := []dockerContainerListRow{{ID: cid, ImageID: f.base}}
	f.engine.containerListSizes(context.Background(), rows3, layers)
	<-walkDone
	if walks.Load() != 3 || snapClient.mounts.Load() != 1 || rows3[0].SizeRw <= rows1[0].SizeRw {
		t.Fatalf("mtime-change pass: walks=%d mounts=%d sizeRw=%d (prev %d)", walks.Load(), snapClient.mounts.Load(), rows3[0].SizeRw, rows1[0].SizeRw)
	}
}

func TestVolumeDeleteAsyncFastAndAccurateReclaimHint(t *testing.T) {
	oldStore := volumeStore
	volumeStore = t.TempDir()
	t.Cleanup(func() { volumeStore = oldStore })
	for _, d := range []string{"volumes", "volume-meta", "volume-trash"} {
		if err := os.MkdirAll(filepath.Join(volumeStore, d), 0755); err != nil {
			t.Fatal(err)
		}
	}

	prevOS := osDiskReclaim
	osDiskReclaim = &reclaimer{next: map[string]uint64{}}
	t.Cleanup(func() { osDiskReclaim = prevOS })

	const volName = "fast-rm-vol"
	if err := ensureVolume(volName, nil); err != nil {
		t.Fatal(err)
	}
	// Write 6 MiB (> 4 MiB fallback) so we can verify osDiskReclaim receives the
	// accurate cached volume size hint rather than the default 4 MiB constant.
	payload := make([]byte, 6<<20)
	if err := os.WriteFile(filepath.Join(volumePath(volName), "blob.bin"), payload, 0644); err != nil {
		t.Fatal(err)
	}

	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	// Populate volCache with the volume's exact measured size.
	_ = s.volumeDiskUsage("")
	cachedSz, exact := lookupCachedVolumeSizeHint(volName)
	if !exact || cachedSz < 6<<20 {
		t.Fatalf("lookupCachedVolumeSizeHint = (%d, %v), want (>=6MiB, true)", cachedSz, exact)
	}

	startedDiscard := make(chan struct{})
	releaseDiscard := make(chan struct{})
	finishedDiscard := make(chan struct{})
	oldDiscard := deleteVolumeData
	t.Cleanup(func() { deleteVolumeData = oldDiscard })
	deleteVolumeData = func(path string) error {
		close(startedDiscard)
		<-releaseDiscard
		err := oldDiscard(path)
		close(finishedDiscard)
		return err
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/volumes/"+volName, nil)
	if err := s.volumes(rec, req, volName); err != nil || rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /volumes/%s: err=%v code=%d", volName, err, rec.Code)
	}
	// DELETE returned HTTP 204 BEFORE discardVolumeData was released!
	select {
	case <-startedDiscard:
	case <-time.After(2 * time.Second):
		t.Fatal("background discardVolumeData did not start")
	}
	if _, err := os.Stat(volumePath(volName)); !os.IsNotExist(err) {
		t.Fatalf("volume path still exists after HTTP 204: %v", err)
	}

	close(releaseDiscard)
	select {
	case <-finishedDiscard:
	case <-time.After(2 * time.Second):
		t.Fatal("background discardVolumeData did not finish")
	}
	// Wait briefly for osDiskReclaim.noteFreed right after discardVolumeData returns.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if osDiskReclaim.since.Load() >= uint64(cachedSz) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := osDiskReclaim.since.Load(); got < uint64(cachedSz) {
		t.Fatalf("osDiskReclaim.since = %d, want >= %d (accurate volume hint)", got, cachedSz)
	}
}

func TestStaleVolumeClassificationAndReuseAwarePrune(t *testing.T) {
	oldStore := volumeStore
	volumeStore = t.TempDir()
	t.Cleanup(func() { volumeStore = oldStore })
	for _, d := range []string{"volumes", "volume-meta", "volume-trash"} {
		if err := os.MkdirAll(filepath.Join(volumeStore, d), 0755); err != nil {
			t.Fatal(err)
		}
	}

	oldTime := time.Now().Add(-100 * time.Hour).UTC()
	ageVolume := func(name string, labels map[string]string, size int) {
		t.Helper()
		noteVolumeDeleted(name)
		if err := ensureVolume(name, labels); err != nil {
			t.Fatal(err)
		}
		if size > 0 {
			if err := os.WriteFile(filepath.Join(volumePath(name), "data.bin"), make([]byte, size), 0644); err != nil {
				t.Fatal(err)
			}
		}
		// Backdate metadata CreatedAt and root directory mtime to 100h ago.
		metaPath := volumeMeta(name)
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			t.Fatal(err)
		}
		var meta volumeMetadata
		if err := json.Unmarshal(raw, &meta); err != nil {
			t.Fatal(err)
		}
		meta.CreatedAt = oldTime.Format(time.RFC3339)
		b, _ := json.Marshal(meta)
		if err := os.WriteFile(metaPath, b, 0600); err != nil {
			t.Fatal(err)
		}
		volCacheCurrent().meta.Delete(name)
		_ = os.Chtimes(volumePath(name), oldTime, oldTime)
	}

	ageVolume("tel-abandoned-old", nil, 64<<10)
	ageVolume("cf-cache-trusted-go", map[string]string{"cuttle.kind": "cache"}, 128<<10)
	ageVolume("custom-keep-vol", map[string]string{volumeKeepLabel: "true"}, 32<<10)
	ageVolume("recent-mounted-vol", nil, 32<<10)
	ageVolume("active-mounted-vol", nil, 32<<10)

	// Mark recent-mounted-vol as used 1h ago via lock-free reuse tracker.
	noteVolumeUsed("recent-mounted-vol", time.Now().Add(-1*time.Hour))
	t.Cleanup(func() {
		for _, n := range []string{"tel-abandoned-old", "cf-cache-trusted-go", "custom-keep-vol", "recent-mounted-vol", "active-mounted-vol"} {
			noteVolumeDeleted(n)
		}
	})

	s := &dockerEngine{
		containers: map[string]*dockerContainer{
			strings.Repeat("1", 64): {
				dockerRecord: dockerRecord{
					ID: strings.Repeat("1", 64),
					Config: dockerConfig{
						HostConfig: dockerHost{Binds: []string{"active-mounted-vol:/data"}},
					},
				},
			},
		},
	}

	// Non-host-facing request must be refused (403).
	rec403 := httptest.NewRecorder()
	req403 := httptest.NewRequest(http.MethodGet, "/micropod/volumes/stale", nil)
	if err := s.staleVolumesRoute(rec403, req403); err == nil {
		t.Fatal("expected non-host-facing GET /micropod/volumes/stale to fail")
	}

	hostCtx := withCacheOrigin(context.Background(), cacheOrigin{hostFacing: true})

	// GET /micropod/volumes/stale?unused_for=72h&measure=1
	recStale := httptest.NewRecorder()
	reqStale := httptest.NewRequest(http.MethodGet, "/micropod/volumes/stale?unused_for=72h&measure=1", nil).WithContext(hostCtx)
	if err := s.staleVolumesRoute(recStale, reqStale); err != nil || recStale.Code != http.StatusOK {
		t.Fatalf("GET /micropod/volumes/stale: err=%v code=%d", err, recStale.Code)
	}
	var rep volumeStaleReport
	if err := json.Unmarshal(recStale.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.UnreferencedNamed != 4 || rep.StaleCount != 1 || rep.ReusableCacheCount != 2 || rep.RecentCount != 1 {
		t.Fatalf("unexpected stale report counts: %+v", rep)
	}
	if len(rep.Stale) != 1 || rep.Stale[0].Name != "tel-abandoned-old" || rep.Stale[0].SizeBytes < 64<<10 {
		t.Fatalf("unexpected stale list: %+v", rep.Stale)
	}

	// Zero-walk metrics report should match counts and cached bytes (populated by measure=1 above).
	m := s.volumeReuseMetrics(time.Now())
	if m.UnreferencedNamed != 4 || m.StaleNamed72h != 1 || m.ReusableCacheCount != 2 || m.StaleCachedBytes72h < 64<<10 {
		t.Fatalf("unexpected volumeReuseMetrics: %+v", m)
	}

	// POST /micropod/volumes/prune defaults to dry_run=true and deletes nothing.
	recDry := httptest.NewRecorder()
	reqDry := httptest.NewRequest(http.MethodPost, "/micropod/volumes/prune?unused_for=72h", nil).WithContext(hostCtx)
	if err := s.pruneStaleVolumesRoute(recDry, reqDry); err != nil || recDry.Code != http.StatusOK {
		t.Fatalf("dry-run prune: err=%v code=%d", err, recDry.Code)
	}
	if _, err := os.Stat(volumePath("tel-abandoned-old")); err != nil {
		t.Fatalf("dry-run prune deleted tel-abandoned-old: %v", err)
	}

	// POST /micropod/volumes/prune?unused_for=72h&apply=1 deletes ONLY tel-abandoned-old.
	recApply := httptest.NewRecorder()
	reqApply := httptest.NewRequest(http.MethodPost, "/micropod/volumes/prune?unused_for=72h&apply=1", nil).WithContext(hostCtx)
	if err := s.pruneStaleVolumesRoute(recApply, reqApply); err != nil || recApply.Code != http.StatusOK {
		t.Fatalf("apply prune: err=%v code=%d", err, recApply.Code)
	}
	if _, err := os.Stat(volumePath("tel-abandoned-old")); !os.IsNotExist(err) {
		t.Fatalf("apply prune did not delete tel-abandoned-old: %v", err)
	}
	for _, kept := range []string{"cf-cache-trusted-go", "custom-keep-vol", "recent-mounted-vol", "active-mounted-vol"} {
		if _, err := os.Stat(volumePath(kept)); err != nil {
			t.Fatalf("apply prune unexpectedly deleted %s: %v", kept, err)
		}
	}
	// Wait for background volume-trash cleanup so t.TempDir() cleanup never races with it.
	trashDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(trashDeadline) {
		entries, _ := os.ReadDir(volumeTrash())
		if len(entries) == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
}
