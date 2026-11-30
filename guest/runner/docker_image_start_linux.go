package main

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/distribution/reference"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// containerd 2.4 resolves its first cached reference before creating any
// container. An old ctr import can leave only the unnormalized spelling in
// metadata after the last tag moves. Every healthy start takes one CRI call.
//
// The request names its pod's lease (runtime_lease_linux.go), and is repeated
// without it if CRI finds no such lease.
func (n node) createImageContainer(ctx context.Context, req *cri.CreateContainerRequest) (*cri.CreateContainerResponse, error) {
	made, err := n.createContainer(ctx, req)
	for wait := staleReferenceFirstWait; status.Code(err) == codes.NotFound && wait <= staleReferenceLastWait; wait *= 2 {
		id := req.GetConfig().GetImage().GetImage()
		raw, ok := missingCachedReference(id, err)
		if !ok {
			return made, err
		}
		name, parseErr := reference.ParseNormalizedNamed(raw)
		if ref, canonical := name.(reference.Canonical); parseErr == nil && canonical && ref.String() == raw {
			repaired, repairErr := n.repairImportedDigest(ctx, id, ref)
			if repairErr != nil {
				return nil, repairErr
			}
			if !repaired {
				return made, err
			}
			return n.createContainer(ctx, req)
		}
		// A name CRI still caches first for the image that containerd no
		// longer has: another family's prune removed its own name for the
		// same image a moment ago (imageNames: family), and CRI drops it
		// from its cache when the delete's event reaches it. The image is
		// still there under its other names; ask again once CRI has caught
		// up. Seen on a throwaway machine as one failed job in about a
		// thousand: CreateContainer "failed to get image from containerd
		// \"sha256:eab78b...\": image \"micropod.invalid/<another
		// family>/...redis:7-alpine\": not found".
		if gone, goneErr := n.referenceGone(ctx, id, raw); goneErr != nil || !gone {
			return made, err
		}
		select {
		case <-ctx.Done():
			return made, err
		case <-time.After(wait):
		}
		made, err = n.createContainer(ctx, req)
	}
	return made, err
}

// The waits before each new create after a stale cached reference: 25 ms,
// doubling, at most 800 ms (1.6 s in all).
const (
	staleReferenceFirstWait = 25 * time.Millisecond
	staleReferenceLastWait  = 800 * time.Millisecond
)

// missingCachedReference is the reference CRI's NotFound for image id names:
// the cached reference it tried first.
func missingCachedReference(id string, err error) (string, bool) {
	prefix := fmt.Sprintf("failed to get image from containerd %q: image ", id)
	quoted, ok := strings.CutPrefix(status.Convert(err).Message(), prefix)
	if !ok {
		return "", false
	}
	quoted, ok = strings.CutSuffix(quoted, ": not found")
	raw, decodeErr := strconv.Unquote(quoted)
	if !ok || decodeErr != nil {
		return "", false
	}
	return raw, true
}

// referenceGone reports whether containerd has no image record named name
// while the image id still has its own (config-ID) record: CRI's cache, not
// the image, is behind.
func (n node) referenceGone(ctx context.Context, id, name string) (bool, error) {
	storeCtx := imageMetadataContext(ctx)
	if _, err := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: name}); status.Code(err) != codes.NotFound {
		return false, err
	}
	_, err := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: id})
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	return err == nil, err
}

func (n node) createContainer(ctx context.Context, req *cri.CreateContainerRequest) (*cri.CreateContainerResponse, error) {
	if req.GetPodSandboxId() == "" {
		return n.runtime.CreateContainer(ctx, req)
	}
	made, err := n.runtime.CreateContainer(withRuntimeLease(ctx, req.GetPodSandboxId()), req)
	if missingRuntimeLease(err) {
		return n.runtime.CreateContainer(ctx, req)
	}
	return made, err
}

func (n node) repairImportedDigest(ctx context.Context, id string, ref reference.Canonical) (bool, error) {
	cached, err := n.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: id}})
	if err != nil {
		return false, err
	}
	image := cached.GetImage()
	if image.GetId() != id || !slices.Contains(image.GetRepoDigests(), ref.String()) {
		return false, nil
	}
	storeCtx := imageMetadataContext(ctx)
	byID, err := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: id})
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	digest := ref.Digest().String()
	if byID.GetImage().GetTarget().GetDigest() != digest {
		return false, nil
	}
	records, err := n.imageStore.List(storeCtx, &images.ListImagesRequest{Filters: []string{"target.digest==" + strconv.Quote(digest)}})
	if err != nil {
		return false, err
	}
	for _, record := range records.GetImages() {
		if record.GetTarget().GetDigest() != digest {
			continue
		}
		if record.Name == ref.String() {
			return true, nil // A concurrent start already repaired this name.
		}
		raw, err := reference.ParseNormalizedNamed(record.Name)
		if err != nil || raw.String() != ref.String() {
			continue
		}
		// Materialize the immutable name that CRI already advertised. The raw
		// alias and every other reference keep their own names and labels.
		alias := &images.Image{Name: ref.String(), Target: record.Target,
			Labels: map[string]string{criManagedImage: "managed"}}
		_, err = n.imageStore.Create(storeCtx, &images.CreateImageRequest{Image: alias})
		if status.Code(err) == codes.AlreadyExists {
			present, checkErr := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: alias.Name})
			if checkErr != nil {
				return false, checkErr
			}
			return present.GetImage().GetTarget().GetDigest() == digest, nil
		}
		if err != nil {
			return false, fmt.Errorf("restore imported image digest record: %w", err)
		}
		return true, nil
	}
	return false, nil
}
