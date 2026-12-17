//go:build linux

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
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
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestReclaimRouteDefaultsToMinExtentAndHonorsOverride(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{}`)
	calls := useFitrim(t, 2<<20, nil)
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		t.Fatal(err)
	}
	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		rr := httptest.NewRecorder()
		_, err := cachePressureRoutes(r.eng, rr, httptest.NewRequest(http.MethodPost, "/micropod/caches/reclaim", strings.NewReader(body)), "POST", "micropod/caches/reclaim")
		if err != nil {
			rr.Code = 500
			if ae, ok := err.(apiError); ok {
				rr.Code = ae.code
			}
			rr.Body.WriteString(err.Error())
		}
		return rr
	}

	// Default manual/API reclaim must use reclaimMinExtent (1 MiB) so it avoids
	// emitting tens of thousands of tiny 4 KiB F_PUNCHHOLE syscalls to APFS.
	rr := post(`{"system":true}`)
	if rr.Code != 200 {
		t.Fatalf("default reclaim failed: %d %s", rr.Code, rr.Body)
	}
	if len(*calls) == 0 {
		t.Fatal("expected FITRIM calls for default reclaim")
	}
	for _, c := range *calls {
		if c.minlen != reclaimMinExtent {
			t.Fatalf("default requested reclaim minlen = %d, want %d (call=%+v)", c.minlen, reclaimMinExtent, c)
		}
	}

	// Explicit minExtentBytes override (including 0 for deep offline trims).
	before := len(*calls)
	rr = post(`{"minExtentBytes":4096}`)
	if rr.Code != 200 {
		t.Fatalf("minExtentBytes=4096 failed: %d %s", rr.Code, rr.Body)
	}
	if len(*calls) <= before || (*calls)[before].minlen != 4096 {
		t.Fatalf("expected minlen=4096 override, got calls=%+v", (*calls)[before:])
	}

	before = len(*calls)
	rr = post(`{"minExtentBytes":0}`)
	if rr.Code != 200 {
		t.Fatalf("minExtentBytes=0 failed: %d %s", rr.Code, rr.Body)
	}
	if len(*calls) <= before || (*calls)[before].minlen != 0 {
		t.Fatalf("expected minlen=0 override, got calls=%+v", (*calls)[before:])
	}
}

func TestImportedRefsFromCtrOutput(t *testing.T) {
	out := strings.Join([]string{
		"unpacking docker.io/library/alpine:3.21 (sha256:1111111111111111111111111111111111111111111111111111111111111111)...done",
		"unpacking docker.io/library/app:dev (sha256:2222222222222222222222222222222222222222222222222222222222222222)...done",
		"unpacking docker.io/library/alpine:3.21 (sha256:1111111111111111111111111111111111111111111111111111111111111111)...done",
		"some other informational line",
	}, "\n")
	got := importedRefsFromCtrOutput(out)
	want := []string{"docker.io/library/alpine:3.21", "docker.io/library/app:dev"}
	if !slices.Equal(got, want) {
		t.Fatalf("importedRefsFromCtrOutput = %q, want %q", got, want)
	}
	if got := importedRefsFromCtrOutput("loaded image without ctr unpacking line\n"); len(got) != 0 {
		t.Fatalf("expected empty refs for unrecognized output, got %q", got)
	}
}

func TestImportImagesSkipsSyncfsWhenAlreadyDurable(t *testing.T) {
	oldImport := runImageImport
	oldSync := imageSync
	t.Cleanup(func() {
		runImageImport = oldImport
		imageSync = oldSync
	})

	var syncCalls atomic.Int32
	testSync := newImageSyncer(func() error {
		syncCalls.Add(1)
		return nil
	})
	durableCutoff := time.Unix(1_700_000_000, 0)
	beforeCutoff := durableCutoff.Add(-5 * time.Minute)
	afterCutoff := durableCutoff.Add(5 * time.Second)
	testSync.durableBefore.Store(durableCutoff.UnixNano())
	imageSync = testSync

	nativePlat := platforms.DefaultSpec()
	layerData := []byte("v02411-layer-payload")
	layerDigest := digest.FromBytes(layerData)
	diffID := digest.FromString("v02411-diff-1")
	chainID := identity.ChainID([]digest.Digest{diffID}).String()

	cfgBytes, _ := json.Marshal(ocispec.Image{
		Platform: ocispec.Platform{OS: nativePlat.OS, Architecture: nativePlat.Architecture},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{diffID}},
	})
	cfgDigest := digest.FromBytes(cfgBytes)
	manifestBytes, _ := json.Marshal(ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: cfgDigest, Size: int64(len(cfgBytes))},
		Layers:    []ocispec.Descriptor{{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: layerDigest, Size: int64(len(layerData))}},
	})
	manifestDigest := digest.FromBytes(manifestBytes)

	target := &types.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    manifestDigest.String(),
		Size:      int64(len(manifestBytes)),
	}
	store := &wave2AutoIndexStore{
		records: map[string]*images.Image{
			"docker.io/library/app:dev": {Name: "docker.io/library/app:dev", Target: target},
		},
		config: cfgDigest.String(),
	}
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
	snaps := &wave2Snapshots{infos: map[string]*snapshots.Info{
		chainID: {
			Name:      chainID,
			Kind:      snapshots.Kind_COMMITTED,
			CreatedAt: timestamppb.New(beforeCutoff),
		},
	}}

	eng := &dockerEngine{
		node: node{
			imageStore: store,
			content:    content,
			snapshots:  snaps,
		},
	}

	runImageImport = func(_ context.Context, _ []string, _ io.Reader, out io.Writer) error {
		_, _ = io.WriteString(out, "unpacking docker.io/library/app:dev ("+manifestDigest.String()+")...done\n")
		return nil
	}

	// 1. All imported blobs + committed snapshot predate durableCutoff -> skip syncfs.
	skippedBefore := imageSyncsSkipped.Load()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/images/load", strings.NewReader(""))
	if err := eng.importImages(rec, req, imageScope{}); err != nil {
		t.Fatalf("importImages durable hit failed: %v", err)
	}
	if syncCalls.Load() != 0 {
		t.Fatalf("expected 0 syncfs calls for already-durable load, got %d", syncCalls.Load())
	}
	if imageSyncsSkipped.Load() != skippedBefore+1 {
		t.Fatalf("expected imageSyncsSkipped to increment by 1, got delta=%d", imageSyncsSkipped.Load()-skippedBefore)
	}

	// 2. Snapshot newer than durableCutoff -> must run syncfs.
	snaps.infos[chainID].CreatedAt = timestamppb.New(afterCutoff)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/images/load", strings.NewReader(""))
	if err := eng.importImages(rec, req, imageScope{}); err != nil {
		t.Fatalf("importImages fresh layer failed: %v", err)
	}
	if syncCalls.Load() != 1 {
		t.Fatalf("expected 1 syncfs call when snapshot is newer than durableBefore, got %d", syncCalls.Load())
	}

	// 3. Unrecognized ctr output -> conservatively runs syncfs even if snapshots are old.
	snaps.infos[chainID].CreatedAt = timestamppb.New(beforeCutoff)
	runImageImport = func(_ context.Context, _ []string, _ io.Reader, out io.Writer) error {
		_, _ = io.WriteString(out, "imported custom archive\n")
		return nil
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/images/load", strings.NewReader(""))
	if err := eng.importImages(rec, req, imageScope{}); err != nil {
		t.Fatalf("importImages unknown ctr output failed: %v", err)
	}
	if syncCalls.Load() != 2 {
		t.Fatalf("expected 2nd syncfs call on unrecognized ctr output, got %d", syncCalls.Load())
	}
}
