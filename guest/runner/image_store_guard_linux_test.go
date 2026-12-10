package main

import (
	"context"
	"testing"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// containerdImageRefusal is what containerd 2.4's image service does first
// with the image of a create or an update: it dereferences the target, field
// mask or not. On a nil one the release binary panics (the machine's, with
// ci/patches/containerd/0004, answers InvalidArgument). The image stores the
// tests use answer that error, so a test of a path that sends such a request
// fails rather than passes.
func containerdImageRefusal(img *images.Image) error {
	if img.GetTarget() == nil {
		return status.Errorf(codes.InvalidArgument, "Image.Target required: containerd 2.4 without the patch panics on an image %q with no target", img.GetName())
	}
	return nil
}

// sentImageStore records what reaches containerd.
type sentImageStore struct {
	imageMetadataClient
	sent []string
}

func (s *sentImageStore) Create(_ context.Context, req *images.CreateImageRequest, _ ...grpc.CallOption) (*images.CreateImageResponse, error) {
	s.sent = append(s.sent, "create "+req.GetImage().GetName())
	return &images.CreateImageResponse{Image: req.GetImage()}, nil
}

func (s *sentImageStore) Update(_ context.Context, req *images.UpdateImageRequest, _ ...grpc.CallOption) (*images.UpdateImageResponse, error) {
	s.sent = append(s.sent, "update "+req.GetImage().GetName())
	return &images.UpdateImageResponse{Image: req.GetImage()}, nil
}

// A create or an update whose image or target is nil never reaches
// containerd: it is the requester's InvalidArgument. One with a target, a
// label update included, is sent as it is.
func TestCheckedImageStoreSendsNoImageWithoutATarget(t *testing.T) {
	inner := &sentImageStore{}
	store := checkedImageStore{inner}
	ctx := context.Background()
	name := "docker.io/library/app@sha256:0123"
	target := &types.Descriptor{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: "sha256:0123", Size: 10}
	labelsOnly := &fieldmaskpb.FieldMask{Paths: []string{"labels.k"}}
	for what, call := range map[string]func() error{
		"create with no image": func() error {
			_, err := store.Create(ctx, &images.CreateImageRequest{})
			return err
		},
		"create with no target": func() error {
			_, err := store.Create(ctx, &images.CreateImageRequest{Image: &images.Image{Name: name}})
			return err
		},
		"update with no image": func() error {
			_, err := store.Update(ctx, &images.UpdateImageRequest{UpdateMask: labelsOnly})
			return err
		},
		"label update with no target": func() error {
			_, err := store.Update(ctx, &images.UpdateImageRequest{Image: &images.Image{Name: name}, UpdateMask: labelsOnly})
			return err
		},
	} {
		if err := call(); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", what, err)
		}
	}
	if len(inner.sent) != 0 {
		t.Fatalf("sent containerd %q", inner.sent)
	}
	if _, err := store.Create(ctx, &images.CreateImageRequest{Image: &images.Image{Name: name, Target: target}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(ctx, &images.UpdateImageRequest{Image: &images.Image{Name: name, Target: target}, UpdateMask: labelsOnly}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"create " + name, "update " + name}; len(inner.sent) != 2 || inner.sent[0] != want[0] || inner.sent[1] != want[1] {
		t.Fatalf("sent %q, want %q", inner.sent, want)
	}
}

// The engine's own image store is the checked one: every path that writes a
// record goes through the check.
func TestTheEngineWritesImagesThroughTheCheck(t *testing.T) {
	conn, n, err := connect()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, ok := n.imageStore.(checkedImageStore); !ok {
		t.Fatalf("the engine's image store is a %T, not a checkedImageStore", n.imageStore)
	}
	if u, ok := n.unpacker.(grpcLayerUnpacker); !ok {
		t.Fatalf("the engine's unpacker is a %T", n.unpacker)
	} else if _, ok := u.node.imageStore.(checkedImageStore); !ok {
		t.Fatalf("the unpacker's image store is a %T, not a checkedImageStore", u.node.imageStore)
	}
}
