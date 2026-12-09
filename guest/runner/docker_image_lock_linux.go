package main

import (
	"context"
	"errors"
	"net/http"
)

// The engine's holds on its image lock (image_lock.go), named for the logs
// and the metrics by what they do and whose request they serve.

// imageLockOwner is whose request ctx is: a job's (its delegated socket), a
// header family's, or the machine's own.
func imageLockOwner(ctx context.Context) string {
	if viewer := viewerOf(ctx); viewer != "" {
		return "job " + viewer[:min(len(viewer), 12)]
	}
	if family := requestFamilyOf(ctx); family != "" {
		return "family " + family
	}
	return "machine"
}

// useImages holds the image lock to read an image (a create, an inspect).
func (s *dockerEngine) useImages(ctx context.Context, op string) (func(), error) {
	return s.imageLock.use(ctx, op, imageLockOwner(ctx))
}

// transferImages holds the image lock to write names while what they name
// is fetched and unpacked (a pull, a load).
func (s *dockerEngine) transferImages(ctx context.Context, op string) (func(), error) {
	return s.imageLock.transfer(ctx, op, imageLockOwner(ctx))
}

// dropImageNames holds the image lock alone, to remove names (rmi, a tag
// that moves one, a prune, a family's names). A drop that pulls kept from
// running within imageDropGiveUp is refused with 503: the request may be
// made again, and no job's pull waited on it for longer.
func (s *dockerEngine) dropImageNames(ctx context.Context, op string) (func(), error) {
	release, err := s.imageLock.drop(ctx, op, imageLockOwner(ctx))
	if busy := (*imageStoreBusyError)(nil); errors.As(err, &busy) {
		return nil, fail(http.StatusServiceUnavailable, busy.Error())
	}
	return release, err
}
