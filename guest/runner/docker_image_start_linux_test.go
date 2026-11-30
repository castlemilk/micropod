package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type importStartRuntime struct {
	cri.RuntimeServiceClient
	first error
	calls int
}

func (r *importStartRuntime) CreateContainer(_ context.Context, _ *cri.CreateContainerRequest, _ ...grpc.CallOption) (*cri.CreateContainerResponse, error) {
	r.calls++
	if r.calls == 1 && r.first != nil {
		return nil, r.first
	}
	return &cri.CreateContainerResponse{ContainerId: "created"}, nil
}

func TestDockerImportedDigestStart(t *testing.T) {
	id := "sha256:" + strings.Repeat("4", 64)
	digest := "sha256:" + strings.Repeat("5", 64)
	unqualified := "import-2026-11-25@" + digest
	qualified := "docker.io/library/" + unqualified
	target := &types.Descriptor{Digest: digest, MediaType: "application/vnd.oci.image.manifest.v1+json"}
	missing := status.Error(codes.NotFound, fmt.Sprintf("failed to get image from containerd %q: image %q: not found", id, qualified))
	for _, tc := range []struct {
		name                             string
		cause                            error
		includeRaw, advertised, idAgrees bool
		wantCalls                        int
		success                          bool
	}{
		{"normal start", nil, false, false, false, 1, true},
		{"restore actual imported alias", missing, true, true, true, 2, true},
		{"different repository", missing, false, true, true, 1, false},
		{"CRI does not advertise", missing, true, false, true, 1, false},
		{"unrelated ID descriptor", missing, true, true, false, 1, false},
		{"unrelated create failure", status.Error(codes.NotFound, "sandbox unavailable"), true, true, true, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := target
			if !tc.idAgrees {
				primary = &types.Descriptor{Digest: id}
			}
			f := &fakeImageMetadata{t: t, refs: map[string]*images.Image{
				id:                    {Name: id, Target: primary},
				"elsewhere@" + digest: {Name: "elsewhere@" + digest, Target: target},
			}}
			if tc.includeRaw {
				f.refs[unqualified] = &images.Image{Name: unqualified, Target: target}
			}
			idx := &tagCRI{sourceID: id}
			if tc.advertised {
				idx.repoDigests = []string{qualified}
			}
			run := &importStartRuntime{first: tc.cause}
			n := node{runtime: run, images: idx, imageStore: f}
			ctx := context.Background()
			req := &cri.CreateContainerRequest{Config: &cri.ContainerConfig{Image: &cri.ImageSpec{Image: id}}}
			c, err := n.createImageContainer(ctx, req)
			if (err == nil) != tc.success || run.calls != tc.wantCalls {
				t.Fatalf("result %v %v, %d calls", c, err, run.calls)
			}
			if tc.wantCalls == 2 {
				if f.refs[qualified].GetTarget() != target || f.refs[unqualified].GetTarget() != target {
					t.Fatal("matching canonical and original references were not retained")
				}
			} else if f.refs[qualified] != nil {
				t.Fatal("unrelated create mutated the image catalog")
			}
		})
	}
}

// staleRefRuntime fails its first failures creates with CRI's NotFound for a
// cached reference, then creates.
type staleRefRuntime struct {
	cri.RuntimeServiceClient
	failures int
	cause    error
	calls    int
}

func (r *staleRefRuntime) CreateContainer(_ context.Context, _ *cri.CreateContainerRequest, _ ...grpc.CallOption) (*cri.CreateContainerResponse, error) {
	r.calls++
	if r.calls <= r.failures {
		return nil, r.cause
	}
	return &cri.CreateContainerResponse{ContainerId: "created"}, nil
}

// Another family's prune removes its own name for an image a moment before
// this family's create, and CRI, which resolves the image by its first cached
// name, has not dropped that name yet: the create is asked again once CRI has
// caught up, and only then. A name containerd still has, or an image whose
// own record is gone, is answered at once as before; a cache that never
// catches up is asked a bounded number of times.
func TestACreateOutlivesAnotherFamilysPruneOfItsImageName(t *testing.T) {
	id := "sha256:" + strings.Repeat("e", 64)
	stale := "micropod.invalid/h" + strings.Repeat("b", 32) + "/mirror.gcr.io/library/redis:7-alpine"
	missing := status.Error(codes.NotFound, fmt.Sprintf("failed to get image from containerd %q: image %q: not found", id, stale))
	target := &types.Descriptor{Digest: "sha256:" + strings.Repeat("f", 64), MediaType: "application/vnd.oci.image.index.v1+json"}
	for _, tc := range []struct {
		name              string
		failures          int
		nameStays, idGone bool
		wantCalls         int
		success           bool
	}{
		{"the name went, CRI catches up", 1, false, false, 2, true},
		{"CRI catches up after a few tries", 3, false, false, 4, true},
		{"the name is still there", 1, true, false, 1, false},
		{"the image itself is gone", 1, false, true, 1, false},
		{"CRI never catches up", 100, false, false, 7, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeImageMetadata{t: t, refs: map[string]*images.Image{
				"mirror.gcr.io/library/redis:7-alpine": {Name: "mirror.gcr.io/library/redis:7-alpine", Target: target},
			}}
			if !tc.idGone {
				f.refs[id] = &images.Image{Name: id, Target: target}
			}
			if tc.nameStays {
				f.refs[stale] = &images.Image{Name: stale, Target: target}
			}
			run := &staleRefRuntime{failures: tc.failures, cause: missing}
			n := node{runtime: run, images: &tagCRI{sourceID: id}, imageStore: f}
			req := &cri.CreateContainerRequest{Config: &cri.ContainerConfig{Image: &cri.ImageSpec{Image: id}}}
			c, err := n.createImageContainer(context.Background(), req)
			if (err == nil) != tc.success || run.calls != tc.wantCalls {
				t.Fatalf("result %v %v after %d creates, want success %v after %d", c, err, run.calls, tc.success, tc.wantCalls)
			}
			if !tc.success && status.Code(err) != codes.NotFound {
				t.Fatalf("a create that still fails answers CRI's NotFound, got %v", err)
			}
		})
	}
}
