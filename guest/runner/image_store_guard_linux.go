package main

import (
	"context"
	"log"

	images "github.com/containerd/containerd/api/services/images/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// checkedImageStore is the image store every engine path writes through
// (connect). containerd 2.4's image service decodes the whole image of a
// create or an update before it reads the field mask, and dereferences the
// image's target as it does (plugins/services/images, imageFromProto): a
// request whose image or target is nil panics containerd, start.sh then
// stops the engine, and every container on the machine goes with it. Such a
// request is refused here, before it is sent, as an error to the one request
// that made it; an update of labels alone sends the record's own target.
// The machine's containerd refuses one too
// (ci/patches/containerd/0004-images-require-target.patch), for any other
// client of its socket.
type checkedImageStore struct{ imageMetadataClient }

func (s checkedImageStore) Create(ctx context.Context, req *images.CreateImageRequest, opts ...grpc.CallOption) (*images.CreateImageResponse, error) {
	if err := checkImageRecord("create", req.GetImage()); err != nil {
		return nil, err
	}
	return s.imageMetadataClient.Create(ctx, req, opts...)
}

func (s checkedImageStore) Update(ctx context.Context, req *images.UpdateImageRequest, opts ...grpc.CallOption) (*images.UpdateImageResponse, error) {
	if err := checkImageRecord("update", req.GetImage()); err != nil {
		return nil, err
	}
	return s.imageMetadataClient.Update(ctx, req, opts...)
}

// checkImageRecord says what is wrong with an image a create or an update
// would send containerd: nothing, or no image or no target. Either is an
// engine bug, so it is logged as well as returned.
func checkImageRecord(op string, img *images.Image) error {
	var err error
	switch {
	case img == nil:
		err = status.Errorf(codes.InvalidArgument, "image %s with no image record", op)
	case img.GetTarget() == nil:
		err = status.Errorf(codes.InvalidArgument, "image %s of %s with no target", op, img.GetName())
	default:
		return nil
	}
	log.Printf("image store: refused an %v (containerd would have panicked on it)", status.Convert(err).Message())
	return err
}
