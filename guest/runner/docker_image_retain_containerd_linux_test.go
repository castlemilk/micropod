package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	contentapi "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// What containerd's own collector does with an image a family pulled once the
// family's names are gone, against the bundle's containerd:
//
//	MICROPOD_TEST_CONTAINERD=/path/to/containerd go test -run RetainedPull
//
// Each image is stored as a pull stores it: an index, its linux/arm64
// manifest, config and layer, labelled with the references containerd's
// fetch and unpack write (gc.ref.content.*, gc.ref.snapshot.*), the layer's
// snapshot committed under its chain ID, and a record naming the index. With
// the record gone, an image retention holds keeps every blob and its
// snapshot through a collection, and one it does not hold is collected, as
// before; released, or past its expiry, the held one is collected too.
func TestARetainedPullOutlivesItsNamesInContainerd(t *testing.T) {
	bin := os.Getenv("MICROPOD_TEST_CONTAINERD")
	if bin == "" {
		t.Skip("MICROPOD_TEST_CONTAINERD names no containerd binary")
	}
	cd := startTestContainerd(t, bin)
	ctx := imageMetadataContext(context.Background())
	n := node{content: cd.content, pulledLeases: cd.leases, storeLeases: cd.leases}
	collect := func() {
		t.Helper()
		if err := n.collectGarbage(ctx); err != nil {
			t.Fatalf("collect: %v", err)
		}
	}

	kept := storePulledImage(t, cd, "kept")
	dropped := storePulledImage(t, cd, "dropped")
	collect()
	for _, img := range []*pulledFixture{kept, dropped} {
		if missing := img.missing(t, cd); len(missing) != 0 {
			t.Fatalf("%s: a collection while its record names it took %v", img.name, missing)
		}
	}
	// Retain one, then the family goes: both records are deleted.
	noFetch := func(context.Context, ocispec.Descriptor) ([]byte, error) {
		return nil, errors.New("the registry was asked for a blob the store has")
	}
	if err := n.retainPulled(ctx, "kept:1", kept.root, kept.manifest, n.storedFirst(noFetch)); err != nil {
		t.Fatal(err)
	}
	kept.deleteRecord(t, cd)
	dropped.deleteRecord(t, cd)
	collect()
	if missing := kept.missing(t, cd); len(missing) != 0 {
		t.Fatalf("the retained image lost %v at the collection after its names went", missing)
	}
	if missing := dropped.missing(t, cd); len(missing) != len(dropped.all()) {
		t.Fatalf("the image nothing holds kept %d of its %d blobs and snapshot (missing %v)", len(dropped.all())-len(missing), len(dropped.all()), missing)
	}

	// Released (a machine-wide prune -a): collected.
	if got := n.releasePulled(ctx); got != 1 {
		t.Fatalf("released %d retained images, want 1", got)
	}
	collect()
	if missing := kept.missing(t, cd); len(missing) != len(kept.all()) {
		t.Fatalf("a released image kept %v", kept.all())
	}

	// Expired: a lease dated 25 hours ago is past its gc.expire, and the
	// collection takes the lease and what it held.
	old := storePulledImage(t, cd, "old")
	withRetainClock(t, time.Now().Add(-25*time.Hour))
	if err := n.retainPulled(ctx, "old:1", old.root, old.manifest, n.storedFirst(noFetch)); err != nil {
		t.Fatal(err)
	}
	old.deleteRecord(t, cd)
	collect()
	if missing := old.missing(t, cd); len(missing) != len(old.all()) {
		t.Fatalf("an expired retention kept %d of %d", len(old.all())-len(missing), len(old.all()))
	}
	if listed, err := cd.leases.List(ctx, &leases.ListRequest{}); err != nil || len(listed.GetLeases()) != 0 {
		t.Fatalf("leases after the expired one was collected: %v %v", listed.GetLeases(), err)
	}

	// A short OS disk: the engine's check releases a held image and its
	// collection takes what it held.
	withRetainClock(t, time.Now())
	pressed := storePulledImage(t, cd, "pressed")
	if err := n.retainPulled(ctx, "pressed:1", pressed.root, pressed.manifest, n.storedFirst(noFetch)); err != nil {
		t.Fatal(err)
	}
	pressed.deleteRecord(t, cd)
	collect()
	if missing := pressed.missing(t, cd); len(missing) != 0 {
		t.Fatalf("the retained image lost %v before the disk was short", missing)
	}
	oldLow := pulledDiskLow
	pulledDiskLow = func() bool { return true }
	t.Cleanup(func() { pulledDiskLow = oldLow })
	if got := n.relievePulledPressure(ctx); got != 1 {
		t.Fatalf("released %d retained images on a short disk, want 1", got)
	}
	if missing := pressed.missing(t, cd); len(missing) != len(pressed.all()) {
		t.Fatalf("a retained image released on a short disk kept %d of %d", len(pressed.all())-len(missing), len(pressed.all()))
	}
}

type pulledFixture struct {
	name                   string
	root, manifest, config ocispec.Descriptor
	layer                  ocispec.Descriptor
	chain                  string
	record                 string
}

func (p *pulledFixture) all() []string {
	return []string{p.root.Digest.String(), p.manifest.Digest.String(), p.config.Digest.String(), p.layer.Digest.String(), "snapshot " + p.chain}
}

// missing names what of p the store no longer has.
func (p *pulledFixture) missing(t *testing.T, cd *testContainerd) []string {
	t.Helper()
	ctx := imageMetadataContext(context.Background())
	var out []string
	for _, d := range []ocispec.Descriptor{p.root, p.manifest, p.config, p.layer} {
		if _, err := cd.content.Info(ctx, &contentapi.InfoRequest{Digest: d.Digest.String()}); status.Code(err) == codes.NotFound {
			out = append(out, d.Digest.String())
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cd.snaps.Stat(ctx, &snapshots.StatSnapshotRequest{Snapshotter: imageStoreSnapshotter, Key: p.chain}); status.Code(err) == codes.NotFound {
		out = append(out, "snapshot "+p.chain)
	} else if err != nil {
		t.Fatal(err)
	}
	return out
}

func (p *pulledFixture) deleteRecord(t *testing.T, cd *testContainerd) {
	t.Helper()
	if _, err := cd.images.Delete(imageMetadataContext(context.Background()), &images.DeleteImageRequest{Name: p.record}); err != nil {
		t.Fatal(err)
	}
}

// storePulledImage stores an image named after name as a family's pull
// leaves it, under a lease of its own that it drops once the record holds it.
func storePulledImage(t *testing.T, cd *testContainerd, name string) *pulledFixture {
	t.Helper()
	ctx := imageMetadataContext(context.Background())
	leaseID := "fixture-" + name
	if _, err := cd.leases.Create(ctx, &leases.CreateRequest{ID: leaseID}); err != nil {
		t.Fatal(err)
	}
	lctx := metadata.AppendToOutgoingContext(ctx, "containerd-lease", leaseID)
	p := &pulledFixture{name: name, record: "micropod.invalid/s" + fmt.Sprintf("%032x", len(name)) + "/docker.io/library/" + name + ":1"}
	// The layer, as an uncompressed tar is its own diff ID.
	layer := []byte("layer of " + name + " " + time.Now().String())
	p.layer = writeTestBlob(t, cd, lctx, ocispec.MediaTypeImageLayer, layer, nil)
	diff := p.layer.Digest
	p.chain = diff.String() // the chain ID of a one-layer image
	snapLabels := map[string]string{"containerd.io/gc.ref.snapshot." + imageStoreSnapshotter: p.chain}
	configJSON, _ := json.Marshal(ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "arm64"}, RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{diff}}})
	p.config = writeTestBlob(t, cd, lctx, ocispec.MediaTypeImageConfig, configJSON, snapLabels)
	manifestJSON, _ := json.Marshal(ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: p.config, Layers: []ocispec.Descriptor{p.layer}})
	p.manifest = writeTestBlob(t, cd, lctx, ocispec.MediaTypeImageManifest, manifestJSON, map[string]string{
		"containerd.io/gc.ref.content.config": p.config.Digest.String(),
		"containerd.io/gc.ref.content.l.0":    p.layer.Digest.String(),
	})
	platform := ocispec.Platform{OS: "linux", Architecture: "arm64"}
	m := p.manifest
	m.Platform = &platform
	indexJSON, _ := json.Marshal(ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{m}})
	p.root = writeTestBlob(t, cd, lctx, ocispec.MediaTypeImageIndex, indexJSON, map[string]string{
		"containerd.io/gc.ref.content.m.0": p.manifest.Digest.String(),
	})
	// The unpacked snapshot.
	key := "extract-" + name
	if _, err := cd.snaps.Prepare(lctx, &snapshots.PrepareSnapshotRequest{Snapshotter: imageStoreSnapshotter, Key: key}); err != nil {
		t.Fatalf("prepare %s: %v", key, err)
	}
	if _, err := cd.snaps.Commit(lctx, &snapshots.CommitSnapshotRequest{Snapshotter: imageStoreSnapshotter, Name: p.chain, Key: key}); err != nil {
		t.Fatalf("commit %s: %v", p.chain, err)
	}
	if _, err := cd.images.Create(ctx, &images.CreateImageRequest{Image: &images.Image{Name: p.record,
		Target: &types.Descriptor{MediaType: p.root.MediaType, Digest: p.root.Digest.String(), Size: p.root.Size}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cd.leases.Delete(ctx, &leases.DeleteRequest{ID: leaseID}); err != nil {
		t.Fatal(err)
	}
	return p
}

// writeTestBlob commits data to the content store with labels.
func writeTestBlob(t *testing.T, cd *testContainerd, ctx context.Context, mediaType string, data []byte, labels map[string]string) ocispec.Descriptor {
	t.Helper()
	d := digest.FromBytes(data)
	w, err := cd.content.Write(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Send(&contentapi.WriteContentRequest{Action: contentapi.WriteAction_COMMIT, Ref: "fixture-" + d.Encoded()[:16],
		Total: int64(len(data)), Expected: d.String(), Data: data, Labels: labels}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Recv(); err != nil && !errors.Is(err, io.EOF) && status.Code(err) != codes.AlreadyExists {
		t.Fatalf("commit %s: %v", d, err)
	}
	_ = w.CloseSend()
	return ocispec.Descriptor{MediaType: mediaType, Digest: d, Size: int64(len(data))}
}
