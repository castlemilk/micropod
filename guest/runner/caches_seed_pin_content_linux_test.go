package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	content "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// namespacedContent is containerd's content service as the engine meets it:
// every request names the namespace (as containerd answers one that does
// not: FailedPrecondition, namespace is required), and a blob is read by
// its digest.
type namespacedContent struct {
	content.ContentClient
	blobs map[string][]byte
}

func (c *namespacedContent) Read(ctx context.Context, r *content.ReadContentRequest, _ ...grpc.CallOption) (content.Content_ReadClient, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	if ns := md.Get("containerd-namespace"); len(ns) != 1 || ns[0] != dockerRuntimeNamespace {
		return nil, status.Error(codes.FailedPrecondition, "namespace is required: failed precondition")
	}
	data, ok := c.blobs[r.GetDigest()]
	if !ok {
		return nil, status.Error(codes.NotFound, "content "+r.GetDigest()+" not found")
	}
	return &deleteImageIDManifestStream{data: data}, nil
}

func (c *namespacedContent) put(t *testing.T, mediaType string, v any) *types.Descriptor {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	d := digest.FromBytes(data)
	c.blobs[d.String()] = data
	return &types.Descriptor{MediaType: mediaType, Digest: d.String(), Size: int64(len(data))}
}

// descStore is the image service holding one record per name, by its full
// target.
type descStore struct {
	pinStore
	records map[string]*types.Descriptor
}

func (s *descStore) Get(_ context.Context, r *images.GetImageRequest, _ ...grpc.CallOption) (*images.GetImageResponse, error) {
	d, ok := s.records[r.GetName()]
	if !ok {
		return nil, status.Error(codes.NotFound, "image "+r.GetName()+" not found")
	}
	return &images.GetImageResponse{Image: &images.Image{Name: r.GetName(), Labels: map[string]string{}, Target: d}}, nil
}

// The pinned toolchain's image is the one its digest's own content runs: the
// index's linux/arm64 manifest's config, read from the content store in the
// engine's namespace, and CRI's answer for the name must be that image.
func TestSealedToolchainIDIsTheOneItsDigestsContentRuns(t *testing.T) {
	store := &namespacedContent{blobs: map[string][]byte{}}
	config := store.put(t, ocispec.MediaTypeImageConfig, ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "arm64"},
		RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromString("go toolchain layer")}}})
	manifest := store.put(t, ocispec.MediaTypeImageManifest, ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		Config: ocispec.Descriptor{MediaType: config.MediaType, Digest: digest.Digest(config.Digest), Size: config.Size},
		Layers: []ocispec.Descriptor{{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("compressed"), Size: 100}}})
	index := store.put(t, ocispec.MediaTypeImageIndex, ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{{MediaType: manifest.MediaType, Digest: digest.Digest(manifest.Digest), Size: manifest.Size, Platform: &ocispec.Platform{OS: "linux", Architecture: "arm64"}}}})
	ref := "docker.io/library/golang@" + index.Digest
	imgs := &pinImages{images: map[string]*cri.Image{ref: {Id: config.Digest, RepoDigests: []string{ref}}}}
	records := &descStore{records: map[string]*types.Descriptor{ref: index}}
	n := node{images: imgs, imageStore: records, content: store}
	id, err := n.resolvePinnedToolchain(context.Background(), ref, false)
	if err != nil || id != config.Digest {
		t.Fatalf("resolved %q (%v), want the config of the digest's linux/arm64 manifest %s", id, err, config.Digest)
	}
	if len(records.updated) != 1 || records.updated[0].Image.Labels["io.cri-containerd.pinned"] != "pinned" {
		t.Fatalf("the toolchain is not held: %+v", records.updated)
	}
	// CRI's index of the name says another image (it lags a record that just
	// moved, or a record of the name pointed elsewhere a moment ago): refused.
	records.updated = nil
	imgs.images[ref] = &cri.Image{Id: "sha256:" + strings.Repeat("9", 64), RepoDigests: []string{ref}}
	if id, err := n.resolvePinnedToolchain(context.Background(), ref, false); err == nil || id != "" || len(records.updated) != 0 {
		t.Fatalf("CRI's other image for the pinned name resolved %q (%v), held %d", id, err, len(records.updated))
	}
}

// repairingImages is CRI's image service whose pull by digest writes the
// record of that reference again at the digest's own content, and indexes
// it (CRI's createOrUpdateImageReference), as a pull of golang@sha256:<pin>
// does over a record a load moved.
type repairingImages struct {
	pinImages
	records *descStore
	real    *types.Descriptor
	realID  string
}

func (r *repairingImages) PullImage(_ context.Context, req *cri.PullImageRequest, _ ...grpc.CallOption) (*cri.PullImageResponse, error) {
	ref := req.GetImage().GetImage()
	r.pulled = append(r.pulled, ref)
	if r.offline {
		return nil, status.Error(codes.Unavailable, "offline")
	}
	r.records.records[ref] = r.real
	r.images[ref] = &cri.Image{Id: r.realID, RepoDigests: []string{ref}}
	return &cri.PullImageResponse{ImageRef: r.realID}, nil
}

// A job's docker load under imageNames shared wrote the record of the pinned
// name (golang@sha256:<pin>) over the machine's, pointing at its own image:
// the pinned label stops a removal, not a load, and CRI's index then says the
// name carries the digest, so the seeder never pulled and only refused, and
// the key stayed unpinned until its store went. With pulls on, the seeder
// pulls the pin by digest again, which writes the record back at the pinned
// content, checks it again and holds it.
func TestSealedToolchainRecordAJobsLoadMovedIsPulledBackByDigest(t *testing.T) {
	store := &namespacedContent{blobs: map[string][]byte{}}
	image := func(what string) (*types.Descriptor, string) {
		config := store.put(t, ocispec.MediaTypeImageConfig, ocispec.Image{Author: what, Platform: ocispec.Platform{OS: "linux", Architecture: "arm64"}})
		manifest := store.put(t, ocispec.MediaTypeImageManifest, ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
			Config: ocispec.Descriptor{MediaType: config.MediaType, Digest: digest.Digest(config.Digest), Size: config.Size}})
		index := store.put(t, ocispec.MediaTypeImageIndex, ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{{MediaType: manifest.MediaType, Digest: digest.Digest(manifest.Digest), Size: manifest.Size, Platform: &ocispec.Platform{OS: "linux", Architecture: "arm64"}}}})
		return index, config.Digest
	}
	toolchain, toolchainID := image("the pinned go toolchain")
	forged, forgedID := image("a job's busybox")
	ref := "docker.io/library/golang@" + toolchain.Digest
	records := &descStore{records: map[string]*types.Descriptor{ref: forged}}
	imgs := &repairingImages{
		pinImages: pinImages{images: map[string]*cri.Image{ref: {Id: forgedID, RepoDigests: []string{ref}}}},
		records:   records, real: toolchain, realID: toolchainID,
	}
	n := node{images: imgs, imageStore: records, content: store}
	ctx := context.Background()

	// Pulls off (sealedGo off): refused, nothing pulled or held.
	if id, err := n.resolvePinnedToolchain(ctx, ref, false); err == nil || id != "" || len(imgs.pulled) != 0 || len(records.updated) != 0 {
		t.Fatalf("without pulls the moved record resolved %q (%v), pulled %v, held %d", id, err, imgs.pulled, len(records.updated))
	}
	// The registry unreachable: refused after one pull.
	imgs.offline = true
	if id, err := n.resolvePinnedToolchain(ctx, ref, true); err == nil || id != "" || len(imgs.pulled) != 1 || len(records.updated) != 0 {
		t.Fatalf("with the registry down the moved record resolved %q (%v), pulled %v, held %d", id, err, imgs.pulled, len(records.updated))
	}
	// Pulled back by digest: the pinned toolchain, held.
	imgs.offline, imgs.pulled = false, nil
	id, err := n.resolvePinnedToolchain(ctx, ref, true)
	if err != nil || id != toolchainID {
		t.Fatalf("after a pull by digest the toolchain resolved %q (%v), want %s", id, err, toolchainID)
	}
	if len(imgs.pulled) != 1 || imgs.pulled[0] != ref {
		t.Errorf("pulled %v, want %s once", imgs.pulled, ref)
	}
	if records.records[ref].Digest != toolchain.Digest {
		t.Errorf("the record of %s points at %s, want its own digest", ref, records.records[ref].Digest)
	}
	if len(records.updated) != 1 || records.updated[0].Image.Labels["io.cri-containerd.pinned"] != "pinned" {
		t.Errorf("the toolchain is not held again: %+v", records.updated)
	}
	// The next pass finds it in place and pulls nothing.
	imgs.pulled = nil
	if id, err := n.resolvePinnedToolchain(ctx, ref, true); err != nil || id != toolchainID || len(imgs.pulled) != 0 {
		t.Errorf("the next pass resolved %q (%v) and pulled %v", id, err, imgs.pulled)
	}
}
