package main

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// noCRIImages answers no image: a record a reuse writes is new to CRI.
type noCRIImages struct{ cri.ImageServiceClient }

func (noCRIImages) ImageStatus(context.Context, *cri.ImageStatusRequest, ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	return &cri.ImageStatusResponse{}, nil
}

// collectBeforeRecord lets everything else that held the content go, and
// runs a collection, in the moment before the image's record is written.
type collectBeforeRecord struct {
	images.ImagesClient
	before func()
}

func (c collectBeforeRecord) Create(ctx context.Context, req *images.CreateImageRequest, opts ...grpc.CallOption) (*images.CreateImageResponse, error) {
	c.before()
	return c.ImagesClient.Create(ctx, req, opts...)
}

// What a family's pull may reuse of an image BuildKit stored, against the
// bundle's containerd:
//
//	MICROPOD_TEST_CONTAINERD=/path/to/containerd go test -run ReusedImage
//
// A build's `FROM` leaves the image's blobs with none of the references the
// collector follows, under leases of BuildKit's own. On Gamma-64GB on
// 24 Dec 2026 a pull reused alpine:3.19 so, on a disk too short for its
// content to be retained; when BuildKit's leases went the collector took the
// manifest from under the record, and every later create failed with "error
// unpacking image: content digest sha256:5cd72f30...: not found".
func TestAReusedImageOutlivesTheBuildThatStoredIt(t *testing.T) {
	bin := os.Getenv("MICROPOD_TEST_CONTAINERD")
	if bin == "" {
		t.Skip("MICROPOD_TEST_CONTAINERD names no containerd binary")
	}
	cd := startTestContainerd(t, bin)
	if imageStoreSnapshotter != dockerRootFSSnapshotter {
		t.Skipf("the references name %s snapshots; this process can only use %s", dockerRootFSSnapshotter, imageStoreSnapshotter)
	}
	ctx := context.Background()
	n := node{content: cd.content, snapshots: cd.snaps, imageStore: cd.images, images: noCRIImages{}, storeLeases: cd.leases, pulledLeases: cd.leases}
	collect := func() {
		t.Helper()
		if err := n.collectGarbage(ctx); err != nil {
			t.Fatalf("collect: %v", err)
		}
	}

	t.Run("a tag's index", func(t *testing.T) {
		img, release := storeBuiltFrom(t, cd, "indexed")
		reused, _, err := n.tryReuseLocalFamilyImage(ctx, img.record, img.root, img.manifest, 0)
		if err != nil || !reused {
			t.Fatalf("reused=%t err=%v, want the stored image reused", reused, err)
		}
		release()
		collect()
		if missing := img.missing(t, cd); len(missing) != 0 {
			t.Fatalf("with the build's lease gone, the collection took %v from under the image's record", missing)
		}
		img.deleteRecord(t, cd)
		collect()
		if missing := img.missing(t, cd); len(missing) != len(img.all()) {
			t.Fatalf("with its record gone the image kept all but %v", missing)
		}
	})

	t.Run("one platform's manifest", func(t *testing.T) {
		img, release := storeBuiltFrom(t, cd, "platform")
		reused, _, err := n.tryReuseLocalEmulatedImage(ctx, img.record, img.manifest, map[string]string{"test": "1"}, 0)
		if err != nil || !reused {
			t.Fatalf("reused=%t err=%v, want the stored image reused", reused, err)
		}
		release()
		collect()
		// The record names the manifest: the index is nobody's.
		if missing := img.missing(t, cd); len(missing) != 1 || missing[0] != img.root.Digest.String() {
			t.Fatalf("with the build's lease gone, the collection took %v, want the index alone", missing)
		}
	})

	t.Run("a collection before the record", func(t *testing.T) {
		img, release := storeBuiltFrom(t, cd, "raced")
		raced := n
		raced.imageStore = collectBeforeRecord{ImagesClient: cd.images, before: func() { release(); collect() }}
		reused, _, err := raced.tryReuseLocalFamilyImage(ctx, img.record, img.root, img.manifest, 0)
		if err != nil || reused {
			t.Fatalf("reused=%t err=%v for an image a collection had taken; want the pull to fetch it", reused, err)
		}
	})
}

// storeBuiltFrom stores an image as BuildKit's pull of a build's `FROM`
// leaves it (util/pull and util/imageutil, v0.26 to v0.34): no reference
// between the blobs, and all of it held by a lease, which release drops.
func storeBuiltFrom(t *testing.T, cd *testContainerd, name string) (img *pulledFixture, release func()) {
	t.Helper()
	ctx := imageMetadataContext(context.Background())
	leaseID := "buildkit-" + name
	if _, err := cd.leases.Create(ctx, &leases.CreateRequest{ID: leaseID}); err != nil {
		t.Fatal(err)
	}
	lctx := metadata.AppendToOutgoingContext(ctx, "containerd-lease", leaseID)
	img = &pulledFixture{name: name, record: "micropod.invalid/built/docker.io/library/" + name + ":1"}
	img.layer = writeTestBlob(t, cd, lctx, ocispec.MediaTypeImageLayer, []byte("layer of built "+name), nil)
	img.chain = img.layer.Digest.String()
	platform := ocispec.Platform{OS: "linux", Architecture: "arm64"}
	raw, _ := json.Marshal(ocispec.Image{Platform: platform, RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{img.layer.Digest}}})
	img.config = writeTestBlob(t, cd, lctx, ocispec.MediaTypeImageConfig, raw, nil)
	raw, _ = json.Marshal(ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: img.config, Layers: []ocispec.Descriptor{img.layer}})
	img.manifest = writeTestBlob(t, cd, lctx, ocispec.MediaTypeImageManifest, raw, nil)
	other := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.FromString("another platform's " + name), Size: 7, Platform: &ocispec.Platform{OS: "linux", Architecture: "amd64"}}
	native := img.manifest
	native.Platform = &platform
	raw, _ = json.Marshal(ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{other, native}})
	img.root = writeTestBlob(t, cd, lctx, ocispec.MediaTypeImageIndex, raw, nil)
	key := "extract-built-" + name
	if _, err := cd.snaps.Prepare(lctx, &snapshots.PrepareSnapshotRequest{Snapshotter: imageStoreSnapshotter, Key: key}); err != nil {
		t.Fatalf("prepare %s: %v", key, err)
	}
	if _, err := cd.snaps.Commit(lctx, &snapshots.CommitSnapshotRequest{Snapshotter: imageStoreSnapshotter, Name: img.chain, Key: key}); err != nil {
		t.Fatalf("commit %s: %v", img.chain, err)
	}
	return img, func() {
		if _, err := cd.leases.Delete(ctx, &leases.DeleteRequest{ID: leaseID}); err != nil {
			t.Fatal(err)
		}
	}
}
