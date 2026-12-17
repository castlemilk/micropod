//go:build linux

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

type v02410CountingPullCRI struct {
	wave2CRI
	imageRef  string
	pullCalls atomic.Int32
}

func (c *v02410CountingPullCRI) PullImage(_ context.Context, _ *cri.PullImageRequest, _ ...grpc.CallOption) (*cri.PullImageResponse, error) {
	c.pullCalls.Add(1)
	return &cri.PullImageResponse{ImageRef: c.imageRef}, nil
}

func TestHostPullNormalizesArm64V8AndSkipsRegistryOnDigestHit(t *testing.T) {
	nativePlat := platforms.DefaultSpec()
	// Mirror Docker Hub multi-arch OCI index shape: arm64 with explicit variant "v8"
	// plus unknown/unknown attestation manifests.
	indexPlat := ocispec.Platform{OS: nativePlat.OS, Architecture: nativePlat.Architecture, Variant: nativePlat.Variant}
	if nativePlat.Architecture == "arm64" {
		indexPlat.Variant = "v8"
	}

	layerData := []byte("v02410-layer-payload")
	layerDigest := digest.FromBytes(layerData)
	diffID := digest.FromString("v02410-diff-1")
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
		Manifests: []ocispec.Descriptor{
			{
				MediaType: ocispec.MediaTypeImageManifest,
				Digest:    digest.FromString("other-arch-manifest"),
				Size:      512,
				Platform:  &ocispec.Platform{OS: "linux", Architecture: "s390x"},
			},
			{
				MediaType:   ocispec.MediaTypeImageManifest,
				Digest:      digest.FromString("attestation-manifest"),
				Size:        256,
				Platform:    &ocispec.Platform{OS: "unknown", Architecture: "unknown"},
				Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest"},
			},
			{
				MediaType: ocispec.MediaTypeImageManifest,
				Digest:    manifestDigest,
				Size:      int64(len(manifestBytes)),
				Platform:  &indexPlat,
			},
		},
	})
	idxDigest := digest.FromBytes(idxBytes)

	durableCutoff := time.Unix(1_700_000_000, 0)
	beforeCutoff := durableCutoff.Add(-time.Minute)

	var syncCalls atomic.Int32
	oldSync := imageSync
	t.Cleanup(func() { imageSync = oldSync })
	imageSync = newImageSyncer(func() error {
		syncCalls.Add(1)
		return nil
	})
	imageSync.durableBefore.Store(durableCutoff.UnixNano())

	target := &types.Descriptor{
		MediaType: ocispec.MediaTypeImageIndex,
		Digest:    idxDigest.String(),
		Size:      int64(len(idxBytes)),
	}
	canonRef := "docker.io/library/alpine@" + idxDigest.String()
	store := &wave2AutoIndexStore{
		records: map[string]*images.Image{
			"docker.io/library/alpine:3.21": {Name: "docker.io/library/alpine:3.21", Target: target},
			canonRef:                        {Name: canonRef, Target: target},
		},
		config: cfgDigest.String(),
	}
	content := &wave2ContentStore{
		blobs: map[string][]byte{
			idxDigest.String():      idxBytes,
			manifestDigest.String(): manifestBytes,
			cfgDigest.String():      cfgBytes,
			layerDigest.String():    layerData,
		},
		created: map[string]time.Time{
			idxDigest.String():      beforeCutoff,
			manifestDigest.String(): beforeCutoff,
			cfgDigest.String():      beforeCutoff,
			layerDigest.String():    beforeCutoff,
		},
	}
	snaps := &wave2Snapshots{infos: map[string]*snapshots.Info{
		chainID: {
			Name:      chainID,
			Kind:      snapshots.Kind_COMMITTED,
			CreatedAt: timestamppb.New(beforeCutoff),
		},
	}}
	criImg := &v02410CountingPullCRI{wave2CRI: wave2CRI{store: store}, imageRef: cfgDigest.String()}
	s := &dockerEngine{
		node: node{
			images:     criImg,
			imageStore: store,
			content:    content,
			snapshots:  snaps,
		},
	}

	hostCtx := withCacheOrigin(context.Background(), cacheOrigin{hostFacing: true})

	// 1. Tag pull on host socket: calls CRI PullImage once, then normalizes arm64/v8
	//    in the OCI index, skips attestation manifests, and skips unix.Syncfs.
	skippedBefore := imageSyncsSkipped.Load()
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/v1.47/images/create?fromImage=alpine&tag=3.21", nil).WithContext(hostCtx)
	if err := s.images(rec1, req1, "create"); err != nil || rec1.Code != http.StatusOK {
		t.Fatalf("tag pull: err=%v code=%d body=%s", err, rec1.Code, rec1.Body)
	}
	if criImg.pullCalls.Load() != 1 || syncCalls.Load() != 0 || imageSyncsSkipped.Load()-skippedBefore != 1 {
		t.Fatalf("tag pull: pullCalls=%d syncs=%d skipped=%d, want 1/0/1",
			criImg.pullCalls.Load(), syncCalls.Load(), imageSyncsSkipped.Load()-skippedBefore)
	}

	// 2. Digest-pinned pull on host socket: hits localDigestImageReady -> 0 extra PullImage
	//    RPCs, 0 syncfs, +1 image_pulls_local_digest_hits, +1 image_syncs_skipped.
	hitsBefore := imagePullsLocalDigestHits.Load()
	skippedBefore = imageSyncsSkipped.Load()
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1.47/images/create?fromImage=alpine&tag="+idxDigest.String(), nil).WithContext(hostCtx)
	if err := s.images(rec2, req2, "create"); err != nil || rec2.Code != http.StatusOK {
		t.Fatalf("digest pull: err=%v code=%d body=%s", err, rec2.Code, rec2.Body)
	}
	if criImg.pullCalls.Load() != 1 || syncCalls.Load() != 0 ||
		imagePullsLocalDigestHits.Load()-hitsBefore != 1 || imageSyncsSkipped.Load()-skippedBefore != 1 {
		t.Fatalf("digest pull: pullCalls=%d syncs=%d digestHits=%d skipped=%d, want 1/0/1/1",
			criImg.pullCalls.Load(), syncCalls.Load(),
			imagePullsLocalDigestHits.Load()-hitsBefore, imageSyncsSkipped.Load()-skippedBefore)
	}

	// 3. Non-host-facing delegated socket must NEVER bypass CRI PullImage on digest pull.
	delegatedCtx := withCacheOrigin(context.Background(), cacheOrigin{hostFacing: false, creator: "job-owner"})
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/v1.47/images/create?fromImage=alpine&tag="+idxDigest.String(), nil).WithContext(delegatedCtx)
	if err := s.images(rec3, req3, "create"); err != nil || rec3.Code != http.StatusOK {
		t.Fatalf("delegated digest pull: err=%v code=%d", err, rec3.Code)
	}
	if criImg.pullCalls.Load() != 2 {
		t.Fatalf("delegated digest pull skipped PullImage: pullCalls=%d, want 2", criImg.pullCalls.Load())
	}
}

func TestRecommendationsRouteDetectsFragmentationAndTuningOpportunities(t *testing.T) {
	oldStore := volumeStore
	volumeStore = t.TempDir()
	t.Cleanup(func() { volumeStore = oldStore })
	for _, d := range []string{"volumes", "volume-meta", "volume-trash"} {
		if err := os.MkdirAll(filepath.Join(volumeStore, d), 0755); err != nil {
			t.Fatal(err)
		}
	}

	// Create 1 stale non-cache named volume (100h old) and 1 reusable cache volume.
	oldTime := time.Now().Add(-100 * time.Hour).UTC()
	for name, labels := range map[string]map[string]string{
		"tel-old-fixture":    nil,
		"cf-cache-trusted-1": {"cuttle.kind": "cache"},
	} {
		noteVolumeDeleted(name)
		if err := ensureVolume(name, labels); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(volumePath(name), "data.bin"), make([]byte, 32<<10), 0644); err != nil {
			t.Fatal(err)
		}
		metaPath := volumeMeta(name)
		raw, _ := os.ReadFile(metaPath)
		var meta volumeMetadata
		_ = json.Unmarshal(raw, &meta)
		meta.CreatedAt = oldTime.Format(time.RFC3339)
		b, _ := json.Marshal(meta)
		_ = os.WriteFile(metaPath, b, 0600)
		volCacheCurrent().meta.Delete(name)
		_ = os.Chtimes(volumePath(name), oldTime, oldTime)
	}

	store := &wave2AutoIndexStore{
		records: map[string]*images.Image{
			"docker.io/library/postgres:15-alpine": {Name: "docker.io/library/postgres:15-alpine"},
			"docker.io/library/postgres:16-alpine": {Name: "docker.io/library/postgres:16-alpine"},
			"docker.io/library/postgres:17-alpine": {Name: "docker.io/library/postgres:17-alpine"},
			"docker.io/library/node:20-alpine":     {Name: "docker.io/library/node:20-alpine"},
			"docker.io/library/node:22-alpine":     {Name: "docker.io/library/node:22-alpine"},
		},
	}

	s := engineForPolicy(t, `{"mode":"auto","sharedL0":false,"goTrimpath":false,"sealedGo":{"mode":"modules","toolchains":["docker.io/library/golang@sha256:`+strings.Repeat("ab", 32)+`"]}}`)
	s.node.imageStore = store
	s.containers = map[string]*dockerContainer{
		strings.Repeat("1", 64): {dockerRecord: dockerRecord{ID: strings.Repeat("1", 64), Config: dockerConfig{Image: "postgres:16-alpine"}}},
		strings.Repeat("2", 64): {dockerRecord: dockerRecord{ID: strings.Repeat("2", 64), Config: dockerConfig{Image: "postgres:16-alpine"}}},
	}
	for i := 0; i < 6; i++ {
		s.metrics.cache.skip("cf-a", "gobuild", "user-mount")
	}
	for i := 0; i < 2; i++ {
		s.metrics.cache.skip("cf-a", "gobuild", "emulated-platform")
	}
	s.metrics.cache.recordPlan(&cachePlan{
		Scope: "cf-a",
		Tools: map[string]cacheToolState{"gobuild": {Mode: "ro", Scope: "cf-a"}},
	})
	s.metrics.cache.attached("cf-a", "gobuild", "ro")

	oldSeeder := sealedSeed
	t.Cleanup(func() { sealedSeed = oldSeeder })
	q := newSealedSeeder(s)
	q.keys["0123456789ab"] = sealedKeyInfo{ref: "golang@sha256:ab", goVersion: "go1.27.4"}
	q.metrics.unpinnedImage("sha256:deadbeef", "go1.27.5")
	q.metrics.unpinnedImage("sha256:deadbeef", "go1.27.5")
	sealedSeed = q

	// Non-host caller must receive 403.
	rec403 := httptest.NewRecorder()
	req403 := httptest.NewRequest(http.MethodGet, "/micropod/recommendations", nil)
	if err := s.recommendationsRoute(rec403, req403); err == nil {
		t.Fatal("expected non-host-facing GET /micropod/recommendations to fail")
	}

	hostCtx := withCacheOrigin(context.Background(), cacheOrigin{hostFacing: true})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/micropod/recommendations", nil).WithContext(hostCtx)
	if err := s.recommendationsRoute(rec, req); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET /micropod/recommendations: err=%v code=%d", err, rec.Code)
	}
	var rep recommendationsReport
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Score >= 100 || len(rep.ActiveAccelerators) < 5 {
		t.Fatalf("unexpected score/accelerators: score=%d acc=%d", rep.Score, len(rep.ActiveAccelerators))
	}

	gotIDs := map[string]string{}
	for _, r := range rep.Recommendations {
		gotIDs[r.ID] = r.Impact
	}
	for _, want := range []string{
		"unpinned-go-toolchain",
		"align-versions-go",
		"align-versions-postgres",
		"align-versions-node",
		"enable-service-tmpfs",
		"prune-stale-volumes",
		"remove-cache-bypasses",
		"avoid-emulated-amd64",
		"enable-shared-l0",
		"enable-go-trimpath",
	} {
		if _, ok := gotIDs[want]; !ok {
			t.Fatalf("missing expected recommendation %q; got %v", want, gotIDs)
		}
	}

	// Verify version_groups includes postgres with dominant_version = 16-alpine (3 uses: 2 containers + 1 image).
	foundPG := false
	for _, grp := range rep.VersionGroups {
		if grp.Ecosystem == "postgres" {
			foundPG = true
			if !grp.Fragmented || grp.DominantVersion != "16-alpine" || len(grp.Versions) != 3 {
				t.Fatalf("unexpected postgres version group: %+v", grp)
			}
		}
	}
	if !foundPG {
		t.Fatalf("missing postgres in version_groups: %+v", rep.VersionGroups)
	}
}

func TestSealedSeedDisablesOverlayIndexAndHealsStaleTwoLinkRefusal(t *testing.T) {
	useSealed(t)
	pinnedRef := "docker.io/library/golang@sha256:" + strings.Repeat("cc", 32)
	s := engineForPolicy(t, `{"mode":"auto","sealedGo":{"mode":"std","toolchains":["`+pinnedRef+`"]}}`)
	q := newSealedSeeder(s)
	q.keys[testKey] = sealedKeyInfo{ref: pinnedRef, imageID: "sha256:" + testKey}

	var sawOpts cacheViewOptions
	var sawUpperDir, sawWorkDir string
	oldMount := cacheOverlayMount
	t.Cleanup(func() { cacheOverlayMount = oldMount })
	cacheOverlayMount = func(lowers []string, base string, o cacheViewOptions) (string, error) {
		sawOpts = o
		sawUpperDir = o.upperDir
		sawWorkDir = o.workDir
		if err := os.MkdirAll(o.upperDir, 0777); err != nil {
			return "", err
		}
		return o.upperDir, nil
	}
	oldUnmount := unmountCacheView
	t.Cleanup(func() { unmountCacheView = oldUnmount })
	unmountCacheView = func(string) error { return nil }

	entry := newGoEntry("std/notrimpath")
	q.runner = func(_ context.Context, spec seedPodSpec, _ *seedMonitor) (seedPodResult, error) {
		writeEntries(t, sawUpperDir, entry)
		// Simulate an overlayfs index=Y work/index hardlink created on copy-up.
		idxDir := filepath.Join(sawWorkDir, "index")
		if err := os.MkdirAll(idxDir, 0700); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(sawUpperDir, entry.action[:2], entry.action+"-a")
		if err := os.Link(src, filepath.Join(idxDir, "fh-01")); err != nil {
			t.Fatal(err)
		}
		return seedPodResult{}, nil
	}

	// Simulate an older engine's deterministic "has 2 links" refusal with Future FailedUntil.
	id := seedBatchID("std", sealedConfigNoTrimpath, testKey, "", nil)
	st := loadSealedState(testKey)
	st.Batches[id] = &sealedBatch{
		ID:            id,
		Kind:          "std",
		Config:        sealedConfigNoTrimpath,
		Status:        "failed",
		Reason:        "staged batch refused: f3/f3cc-a has 2 links",
		Deterministic: true,
		Failures:      1,
		FailedUntil:   time.Now().Add(24 * time.Hour).Unix(),
	}
	if err := saveSealedState(testKey, st); err != nil {
		t.Fatal(err)
	}

	set := s.cachePolicy.get().sealed()
	q.queueStd(set)
	foundQueued := false
	for _, j := range q.queue {
		if j.id == id {
			foundQueued = true
		}
	}
	if !foundQueued {
		t.Fatalf("expected queueStd to heal prior single-failure 2-link refusal %s; queue=%d", id, len(q.queue))
	}

	// Executing the batch must request noIndexNoMetacopy and drop work/ before validation so it publishes cleanly.
	job := &seedJob{id: id, key: testKey, imageID: "sha256:" + testKey, ref: pinnedRef, kind: "std", config: sealedConfigNoTrimpath, series: sealedSeriesStd}
	q.execute(context.Background(), job, set)
	if !sawOpts.noIndexNoMetacopy {
		t.Fatalf("expected seed overlay mount to pass noIndexNoMetacopy=true, got %+v", sawOpts)
	}
	got := loadSealedState(testKey).Batches[id]
	if got == nil || got.Status != "published" {
		t.Fatalf("expected notrimpath batch to publish after dropping work/index link, got %+v", got)
	}
}
