package main

import (
	images "github.com/containerd/containerd/api/services/images/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
