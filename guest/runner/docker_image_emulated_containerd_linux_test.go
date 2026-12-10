package main

import (
	"context"
	"os"
	"testing"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// The tag label's move between two builds' records, against the machine's
// containerd (ci/build-containerd.sh builds it):
//
//	MICROPOD_TEST_CONTAINERD=/path/to/containerd go test -run TagLabelMovesInContainerd
//
// Two linux/amd64 records carry a tag's label, as two builds of the tag
// leave them. The move takes the label off the older record and keeps both
// records' targets, and containerd stays up. A request with no target, which
// another client of the socket could still send, is then InvalidArgument:
// the release binary, without ci/patches/containerd/0004, panics on it, and
// the failure shows containerd's log.
func TestTheTagLabelMovesInContainerd(t *testing.T) {
	bin := os.Getenv("MICROPOD_TEST_CONTAINERD")
	if bin == "" {
		t.Skip("MICROPOD_TEST_CONTAINERD names no containerd binary")
	}
	cd := startTestContainerd(t, bin)
	ctx := imageMetadataContext(context.Background())
	n := node{imageStore: checkedImageStore{cd.images}}
	tag := "docker.io/library/app:local"
	key := emulatedTagLabel(tag)
	record := func(build string) string {
		t.Helper()
		d := digest.FromString("amd64 manifest of build " + build)
		name := "docker.io/library/app@" + d.String()
		_, err := cd.images.Create(ctx, &images.CreateImageRequest{Image: &images.Image{Name: name,
			Target: &types.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: d.String(), Size: 10},
			Labels: map[string]string{key: tag, emulatedPlatformLabel: "linux/amd64"}}})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return name
	}
	older, newer := record("1"), record("2")
	containerdLog := func() string {
		b, _ := os.ReadFile(cd.log)
		if len(b) > 4096 {
			b = b[len(b)-4096:]
		}
		return string(b)
	}
	if err := n.moveEmulatedTagLabel(ctx, tag, newer); err != nil {
		t.Fatalf("move the tag's label: %v\n%s", err, containerdLog())
	}
	for name, want := range map[string]string{older: "", newer: tag} {
		got, err := cd.images.Get(ctx, &images.GetImageRequest{Name: name})
		if err != nil {
			t.Fatalf("read %s: %v\n%s", name, err, containerdLog())
		}
		if got.GetImage().GetLabels()[key] != want || got.GetImage().GetTarget().GetDigest() == "" {
			t.Errorf("%s is %v, want the tag's label %q and its target", name, got.GetImage(), want)
		}
	}
	_, err := cd.images.Update(ctx, &images.UpdateImageRequest{Image: &images.Image{Name: older},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels." + key}}})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("an update with no target: %v, want InvalidArgument (containerd without ci/patches/containerd/0004 panics on it)\n%s", err, containerdLog())
	}
	if _, err := cd.images.Get(ctx, &images.GetImageRequest{Name: older}); err != nil {
		t.Fatalf("containerd after it refused the update: %v\n%s", err, containerdLog())
	}
}
