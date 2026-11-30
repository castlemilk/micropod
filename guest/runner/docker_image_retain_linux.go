package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	leases "github.com/containerd/containerd/api/services/leases/v1"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// What a job family pulled without credentials stays on the machine's disk
// for a day after the family's names for it go, under a containerd lease of
// the engine's own. Under `imageNames: family` every job pulls its service
// images (Testcontainers' ryuk, setup-buildx-action's moby/buildkit, a
// workflow's `services:`) under its own names, and when the job's family
// went its names went, the image's last ones, and containerd collected the
// layers. The next job's pull then downloaded the whole image again and,
// because the index and manifest were gone too, fetched the manifest from
// the registry, which Docker Hub counts as a pull: on the rig on 30 Nov 2026
// twelve such pulls of two images (testcontainers/ryuk:0.14.0 in 4.2-4.6 s,
// moby/buildkit:buildx-stable-1 in 8.3-8.8 s), each the same digest as the
// pull before it.
//
// The lease names content and the unpacked snapshot only: no image record,
// no name. No family lists, resolves or runs the image by it: a later pull
// still asks the registry what its tag names, with the puller's own
// credentials, and only the bytes of that digest come from the store
// (storedFirst, verified against their digests), as for an image another
// family holds at that moment. Only an anonymous pull is retained, so what
// the store keeps is what anyone may pull from that registry without
// credentials; an image pulled with a job's credentials goes with its family
// as before.
//
// Bounded: the newest pulledRetainMax images and pulledRetainBytes of their
// compressed layers, each for pulledRetainFor after its last pull
// (containerd's gc.expire); a machine-wide `docker image prune -a` releases
// them all.
const (
	pulledLeasePrefix  = "mp-pulled-"
	pulledRetainFor    = 24 * time.Hour
	pulledRetainMax    = 32
	pulledRetainBytes  = int64(4 << 30)
	pulledLeaseName    = "io.micropod.pulled"
	pulledLeaseBytes   = "io.micropod.pulled.bytes"
	containerdGCExpire = "containerd.io/gc.expire"
)

// pulledLeaseClient is the part of containerd's leases client retention needs.
type pulledLeaseClient interface {
	Create(context.Context, *leases.CreateRequest, ...grpc.CallOption) (*leases.CreateResponse, error)
	AddResource(context.Context, *leases.AddResourceRequest, ...grpc.CallOption) (*emptypb.Empty, error)
	Delete(context.Context, *leases.DeleteRequest, ...grpc.CallOption) (*emptypb.Empty, error)
	List(context.Context, *leases.ListRequest, ...grpc.CallOption) (*leases.ListResponse, error)
}

// retainNow is the clock retention dates its leases by (tests set it).
var retainNow = time.Now

// pulledLeaseID is the lease that keeps what the root descriptor names.
func pulledLeaseID(root digest.Digest) string { return pulledLeasePrefix + root.Encoded() }

// retainPulled keeps what a family's anonymous pull of name stored, from
// root (an index or a manifest) down to the platform manifest it pulled, its
// config, its layers and the snapshot they unpack to, for pulledRetainFor.
// fetch reads the manifest and config (from the store, where the pull just
// put them). A pull of the same root again renews the lease. Anything that
// cannot be read retains nothing: the pull itself has succeeded either way.
func (n node) retainPulled(ctx context.Context, name string, root, manifest ocispec.Descriptor, fetch registryFetch) error {
	if n.pulledLeases == nil || fetch == nil {
		return nil
	}
	raw, err := fetch(ctx, manifest)
	if err != nil {
		return fmt.Errorf("read the manifest: %w", err)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil || m.Config.Digest == "" {
		return fmt.Errorf("read the manifest: %v", err)
	}
	resources := []*leases.Resource{{Type: "content", ID: root.Digest.String()}}
	if manifest.Digest != root.Digest {
		resources = append(resources, &leases.Resource{Type: "content", ID: manifest.Digest.String()})
	}
	resources = append(resources, &leases.Resource{Type: "content", ID: m.Config.Digest.String()})
	bytes := m.Config.Size
	for _, l := range m.Layers {
		resources = append(resources, &leases.Resource{Type: "content", ID: l.Digest.String()})
		bytes += l.Size
	}
	if bytes > pulledRetainBytes {
		return nil // larger than everything retention may hold
	}
	// The snapshot the layers unpacked to, so a later pull does not unpack
	// them again either.
	if raw, err := fetch(ctx, m.Config); err == nil {
		var config ocispec.Image
		if json.Unmarshal(raw, &config) == nil && len(config.RootFS.DiffIDs) > 0 {
			resources = append(resources, &leases.Resource{Type: snapshotLeaseType(), ID: identity.ChainID(config.RootFS.DiffIDs).String()})
		}
	}
	storeCtx := imageMetadataContext(ctx)
	id := pulledLeaseID(root.Digest)
	// The family's record holds everything until the pull's answer, so the
	// moment between the old lease and the new one loses nothing.
	if _, err := n.pulledLeases.Delete(storeCtx, &leases.DeleteRequest{ID: id}); err != nil && status.Code(err) != codes.NotFound {
		return err
	}
	labels := map[string]string{
		containerdGCExpire: retainNow().UTC().Add(pulledRetainFor).Format(time.RFC3339),
		pulledLeaseName:    truncateLabel(name),
		pulledLeaseBytes:   strconv.FormatInt(bytes, 10),
	}
	if _, err := n.pulledLeases.Create(storeCtx, &leases.CreateRequest{ID: id, Labels: labels}); err != nil {
		return err
	}
	for _, r := range resources {
		if _, err := n.pulledLeases.AddResource(storeCtx, &leases.AddResourceRequest{ID: id, Resource: r}); err != nil {
			_, _ = n.pulledLeases.Delete(storeCtx, &leases.DeleteRequest{ID: id})
			return fmt.Errorf("lease %s %s: %w", r.GetType(), r.GetID(), err)
		}
	}
	n.trimPulled(storeCtx)
	return nil
}

// truncateLabel keeps a label value within containerd's limit.
func truncateLabel(v string) string {
	if len(v) > 255 {
		return v[:255]
	}
	return v
}

// pulledRetained lists the retention leases, newest first.
func (n node) pulledRetained(ctx context.Context) ([]*leases.Lease, error) {
	listed, err := n.pulledLeases.List(ctx, &leases.ListRequest{})
	if err != nil {
		return nil, err
	}
	var out []*leases.Lease
	for _, l := range listed.GetLeases() {
		if strings.HasPrefix(l.GetID(), pulledLeasePrefix) {
			out = append(out, l)
		}
	}
	slices.SortStableFunc(out, func(a, b *leases.Lease) int {
		return b.GetCreatedAt().AsTime().Compare(a.GetCreatedAt().AsTime())
	})
	return out, nil
}

// trimPulled releases the oldest retained images beyond pulledRetainMax
// images or pulledRetainBytes of layers. What they held goes at containerd's
// next collection, unless a name or another lease still holds it.
func (n node) trimPulled(ctx context.Context) {
	held, err := n.pulledRetained(ctx)
	if err != nil {
		log.Printf("retained pulls: list leases: %v", err)
		return
	}
	var total int64
	for i, l := range held {
		b, _ := strconv.ParseInt(l.GetLabels()[pulledLeaseBytes], 10, 64)
		total += b
		if i < pulledRetainMax && total <= pulledRetainBytes {
			continue
		}
		if _, err := n.pulledLeases.Delete(ctx, &leases.DeleteRequest{ID: l.GetID()}); err != nil && status.Code(err) != codes.NotFound {
			log.Printf("retained pulls: release %s: %v", l.GetLabels()[pulledLeaseName], err)
		}
	}
}

// pulledRetainedCount is how many images retention holds (0 when it cannot
// tell).
func (n node) pulledRetainedCount(ctx context.Context) int {
	if n.pulledLeases == nil {
		return 0
	}
	held, err := n.pulledRetained(imageMetadataContext(ctx))
	if err != nil {
		return 0
	}
	return len(held)
}

// releasePulled releases every retained image (a machine-wide image prune
// of every unused image), and says how many it released.
func (n node) releasePulled(ctx context.Context) int {
	if n.pulledLeases == nil {
		return 0
	}
	ctx = imageMetadataContext(ctx)
	held, err := n.pulledRetained(ctx)
	if err != nil {
		log.Printf("retained pulls: list leases: %v", err)
		return 0
	}
	released := 0
	for _, l := range held {
		if _, err := n.pulledLeases.Delete(ctx, &leases.DeleteRequest{ID: l.GetID()}); err != nil && status.Code(err) != codes.NotFound {
			log.Printf("retained pulls: release %s: %v", l.GetLabels()[pulledLeaseName], err)
			continue
		}
		released++
	}
	return released
}
