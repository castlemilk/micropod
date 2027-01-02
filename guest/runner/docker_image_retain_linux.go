package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
// The lease names content and the unpacked snapshots only: no image record,
// no name. No family lists, resolves or runs the image by it: a later pull
// still asks the registry what its tag names, with the puller's own
// credentials, and only the bytes of that digest come from the store
// (storedFirst, verified against their digests), as for an image another
// family holds at that moment. Only an anonymous pull is retained, so what
// the store keeps is what anyone may pull from that registry without
// credentials; an image pulled with a job's credentials goes with its family
// as before.
//
// Bounded, and the first thing to go:
//   - the newest pulledRetainMax images and pulledRetainBytes of the disk
//     they take (their blobs and their unpacked layer snapshots), each for
//     pulledRetainFor after its last pull (containerd's gc.expire);
//   - none while the OS disk is short of free space (pulledRetentionYields:
//     twice the reserve under which /micropod/capacity refuses starts):
//     a pull then keeps nothing and releases what is held, and so does a
//     check every pulledPressureEvery, so speculative retention never holds
//     the disk a job needs to start;
//   - a machine-wide `docker image prune -a` releases the ones its filters
//     take (they carry no labels; until dates each by its last pull).
//
// GET /system/df on the machine's socket counts what only retention holds in
// LayersSize, so a budget read from it (the Cuttlefish HVF groom's) sees it.
const (
	pulledLeasePrefix  = "mp-pulled-"
	pulledRetainFor    = 24 * time.Hour
	pulledRetainMax    = 32
	pulledRetainBytes  = int64(4 << 30)
	pulledLeaseName    = "io.micropod.pulled"
	pulledLeaseBytes   = "io.micropod.pulled.bytes"
	containerdGCExpire = "containerd.io/gc.expire"
	// pulledPressureEvery is how often the engine checks the OS disk for
	// pressure that retention must yield to: one statfs, as often as the
	// cache janitor reads the cache disk (janitorPressurePoll), so both
	// disks' speculative holders give their space back within seconds.
	pulledPressureEvery = 2 * time.Second
)

// pulledLeaseClient is the part of containerd's leases client retention needs.
type pulledLeaseClient interface {
	Create(context.Context, *leases.CreateRequest, ...grpc.CallOption) (*leases.CreateResponse, error)
	AddResource(context.Context, *leases.AddResourceRequest, ...grpc.CallOption) (*emptypb.Empty, error)
	Delete(context.Context, *leases.DeleteRequest, ...grpc.CallOption) (*emptypb.Empty, error)
	List(context.Context, *leases.ListRequest, ...grpc.CallOption) (*leases.ListResponse, error)
	ListResources(context.Context, *leases.ListResourcesRequest, ...grpc.CallOption) (*leases.ListResourcesResponse, error)
}

// retainNow is the clock retention dates its leases by (tests set it).
var retainNow = time.Now

// retainedPullGen advances whenever a retained pull lease is created, trimmed,
// or released so GET /system/df's image cache invalidates immediately.
var retainedPullGen atomic.Uint64

// pulledRetainRenewAfter skips deleting and rebuilding an already-complete
// retention lease when it was renewed within this window (out of 24 hours).
// Warm CI bursts that reuse the same service image seconds apart then avoid
// 20-30 sequential BoltDB fdatasync() transactions per pull.
var pulledRetainRenewAfter = 15 * time.Minute

// pulledLeaseMu serialises every change to the retention leases. Family
// pulls of one image answer together (containerd fetches its blobs once and
// the waiters find them), and each then renews the image's one lease by
// deleting, creating and filling it: two at once deleted each other's lease
// while it was being filled, and a third's cleanup after its failed fill
// deleted the next one's. On a throwaway machine 32 families' pulls of one
// image logged 40 "lease ... not found" and kept it under no lease, and the
// next family's pull fetched 81 % of the image again (scripts/gates/battle.sh
// --only pulls). A renewal takes milliseconds, so one at a time costs a
// burst of pulls nothing it would notice.
var pulledLeaseMu sync.Mutex

// pulledDiskLow reports whether the OS disk (the image store's) is short
// enough of free space that retention yields (tests set it).
var pulledDiskLow = func() bool {
	total, free, ok := statfsBytes(engineRoot)
	return ok && pulledRetentionYields(total, free)
}

// pulledRetentionYields reports whether free bytes of a disk of total are
// under twice the reserve a start needs (diskReserveBytes): retention gives
// its space back before the capacity report would refuse starts for it.
func pulledRetentionYields(total, free uint64) bool {
	return total > 0 && float64(free) < 2*diskReserveBytes(total)
}

// pulledLeaseID is the lease that keeps what the root descriptor names.
func pulledLeaseID(root digest.Digest) string { return pulledLeasePrefix + root.Encoded() }

// hasFreshPulledLeaseLocked reports whether lease id already exists in
// containerd for the same image name with a remaining expiry inside the
// pulledRetainRenewAfter window, so a warm burst need not delete and re-add
// every blob and snapshot resource in BoltDB. Caller holds pulledLeaseMu.
func (n node) hasFreshPulledLeaseLocked(ctx context.Context, id, name string) bool {
	if pulledRetainRenewAfter <= 0 {
		return false
	}
	listed, err := n.pulledLeases.List(ctx, &leases.ListRequest{Filters: []string{"id==" + id}})
	if err != nil {
		return false
	}
	wantName := truncateLabel(name)
	freshCutoff := retainNow().UTC().Add(pulledRetainFor - pulledRetainRenewAfter)
	for _, l := range listed.GetLeases() {
		if l.GetID() != id {
			continue
		}
		lbl := l.GetLabels()
		if lbl[pulledLeaseName] != wantName || lbl[pulledLeaseBytes] == "" {
			return false
		}
		exp, err := time.Parse(time.RFC3339, lbl[containerdGCExpire])
		return err == nil && exp.After(freshCutoff)
	}
	return false
}

// retainPulled keeps what a family's anonymous pull of name stored, from
// root (an index or a manifest) down to the platform manifest it pulled, its
// config, its layers and the snapshots they unpack to, for pulledRetainFor.
// fetch reads the manifest and config (from the store, where the pull just
// put them). A pull of the same root again renews the lease. Anything that
// cannot be read retains nothing: the pull itself has succeeded either way.
func (n node) retainPulled(ctx context.Context, name string, root, manifest ocispec.Descriptor, fetch registryFetch) error {
	if n.pulledLeases == nil || fetch == nil {
		return nil
	}
	if pulledDiskLow() {
		// The family's record holds what this pull stored until the family
		// goes; nothing more is kept, and what is held goes.
		if released := n.releasePulled(ctx); released > 0 {
			log.Printf("retained pulls: the OS disk is short of space: released %d, keeping none of %s", released, name)
		}
		return nil
	}
	storeCtx := imageMetadataContext(ctx)
	id := pulledLeaseID(root.Digest)
	pulledLeaseMu.Lock()
	if n.hasFreshPulledLeaseLocked(storeCtx, id, name) {
		pulledLeaseMu.Unlock()
		return nil
	}
	pulledLeaseMu.Unlock()

	raw, err := fetch(ctx, manifest)
	if err != nil {
		return fmt.Errorf("read the manifest: %w", err)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil || m.Config.Digest == "" {
		return fmt.Errorf("read the manifest: %v", err)
	}
	resources := []*leases.Resource{{Type: "content", ID: root.Digest.String()}}
	bytes := max(root.Size, 0)
	if manifest.Digest != root.Digest {
		resources = append(resources, &leases.Resource{Type: "content", ID: manifest.Digest.String()})
		bytes += max(manifest.Size, 0)
	}
	resources = append(resources, &leases.Resource{Type: "content", ID: m.Config.Digest.String()})
	bytes += max(m.Config.Size, 0)
	for _, l := range m.Layers {
		resources = append(resources, &leases.Resource{Type: "content", ID: l.Digest.String()})
		bytes += max(l.Size, 0)
	}
	if bytes > pulledRetainBytes {
		return nil // larger than everything retention may hold
	}
	// The snapshots the layers unpacked to, so a later pull does not unpack
	// them again either: every chain of the image, which is what its
	// unpacked files take on the disk (the top one alone would hold the
	// others, as each snapshot holds its parent, but the disk report and the
	// budget count each).
	if raw, err := fetch(ctx, m.Config); err == nil {
		var config ocispec.Image
		if json.Unmarshal(raw, &config) == nil && len(config.RootFS.DiffIDs) > 0 {
			layers := newLayerUsage(n)
			for _, chain := range identity.ChainIDs(slices.Clone(config.RootFS.DiffIDs)) {
				resources = append(resources, &leases.Resource{Type: snapshotLeaseType(), ID: chain.String()})
				if n.imageUsage != nil {
					size, _ := layers.snapshot(ctx, chain.String())
					bytes += size
				}
			}
		}
	}
	if bytes > pulledRetainBytes {
		return nil
	}
	pulledLeaseMu.Lock()
	defer pulledLeaseMu.Unlock()
	if n.hasFreshPulledLeaseLocked(storeCtx, id, name) {
		return nil
	}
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
	retainedPullGen.Add(1)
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
// images or pulledRetainBytes of disk. What they held goes at containerd's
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
		} else {
			retainedPullGen.Add(1)
		}
	}
}

// pulledPrunable lists the retained images a machine-wide prune of every
// unused image with filters f takes: a retained image carries no labels (so
// a label filter takes none, and label! takes every one), and until dates it
// by its last pull, the lease's creation.
func (n node) pulledPrunable(ctx context.Context, f pruneFilters) []*leases.Lease {
	if n.pulledLeases == nil {
		return nil
	}
	held, err := n.pulledRetained(imageMetadataContext(ctx))
	if err != nil {
		log.Printf("retained pulls: list leases: %v", err)
		return nil
	}
	return slices.DeleteFunc(held, func(l *leases.Lease) bool {
		return !f.keeps(nil, l.GetCreatedAt().AsTime())
	})
}

// pulledResources lists what a retention lease holds (nil when it cannot
// tell).
func (n node) pulledResources(ctx context.Context, id string) []*leases.Resource {
	res, err := n.pulledLeases.ListResources(imageMetadataContext(ctx), &leases.ListResourcesRequest{ID: id})
	if err != nil {
		return nil
	}
	return res.GetResources()
}

// releasePulled releases every retained image and says how many it released.
func (n node) releasePulled(ctx context.Context) int {
	if n.pulledLeases == nil {
		return 0
	}
	held, err := n.pulledRetained(imageMetadataContext(ctx))
	if err != nil {
		log.Printf("retained pulls: list leases: %v", err)
		return 0
	}
	return n.releasePulledLeases(ctx, held)
}

// releasePulledLeases releases the retention leases given and says how many
// it released.
func (n node) releasePulledLeases(ctx context.Context, held []*leases.Lease) int {
	ctx = imageMetadataContext(ctx)
	pulledLeaseMu.Lock()
	defer pulledLeaseMu.Unlock()
	released := 0
	for _, l := range held {
		if _, err := n.pulledLeases.Delete(ctx, &leases.DeleteRequest{ID: l.GetID()}); err != nil && status.Code(err) != codes.NotFound {
			log.Printf("retained pulls: release %s: %v", l.GetLabels()[pulledLeaseName], err)
			continue
		}
		released++
	}
	if released > 0 {
		retainedPullGen.Add(1)
	}
	return released
}

// retainedLayersSize is the disk retained images take beyond what layers
// has already measured (the images of the same report): each blob and
// snapshot a retention lease holds, once.
func (n node) retainedLayersSize(ctx context.Context, layers *layerUsage) int64 {
	if n.pulledLeases == nil || n.content == nil || n.imageUsage == nil {
		return 0
	}
	held, err := n.pulledRetained(imageMetadataContext(ctx))
	if err != nil || len(held) == 0 {
		return 0
	}
	allRes := make([][]*leases.Resource, len(held))
	if len(held) == 1 {
		allRes[0] = n.pulledResources(ctx, held[0].GetID())
	} else {
		workers := min(len(held), dfConcurrency)
		jobs := make(chan int, len(held))
		for i := range held {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for i := range jobs {
					if ctx.Err() != nil {
						return
					}
					allRes[i] = n.pulledResources(ctx, held[i].GetID())
				}
			})
		}
		wg.Wait()
	}
	seenBlob, seenSnapshot := map[string]bool{}, map[string]bool{}
	layers.mu.Lock()
	for d := range layers.blobs {
		seenBlob[d] = true
	}
	for key := range layers.snapshots {
		seenSnapshot[key] = true
	}
	layers.mu.Unlock()
	snapType := snapshotLeaseType()
	var missingBlobs, missingSnaps []string
	for _, resources := range allRes {
		for _, r := range resources {
			switch id := r.GetID(); {
			case r.GetType() == "content" && !seenBlob[id]:
				seenBlob[id] = true
				missingBlobs = append(missingBlobs, id)
			case r.GetType() == snapType && !seenSnapshot[id]:
				seenSnapshot[id] = true
				missingSnaps = append(missingSnaps, id)
			}
		}
	}
	if len(missingSnaps) > 0 {
		_ = layers.prefetchSnapshots(ctx, missingSnaps)
	}
	if len(missingBlobs) > 0 {
		layers.loadBlobCatalog(ctx)
	}
	var total int64
	for _, id := range missingBlobs {
		if size, err := layers.blob(ctx, id); err == nil {
			total += max(size, 0)
		}
	}
	for _, id := range missingSnaps {
		if size, err := layers.snapshot(ctx, id); err == nil {
			total += size
		}
	}
	return total
}

// relievePulledPressure releases every retained image and collects what
// they held when the OS disk is short of space, and says how many it
// released.
func (n node) relievePulledPressure(ctx context.Context) int {
	if n.pulledLeases == nil || !pulledDiskLow() {
		return 0
	}
	released := n.releasePulled(ctx)
	if released == 0 {
		return 0
	}
	if err := n.collectGarbage(ctx); err != nil {
		log.Printf("retained pulls: collect what the %d released held: %v", released, err)
	}
	log.Printf("retained pulls: the OS disk is short of space: released %d", released)
	return released
}

// runPulledPressure checks the OS disk now and every pulledPressureEvery
// until ctx ends (relievePulledPressure).
func (n node) runPulledPressure(ctx context.Context) {
	if n.pulledLeases == nil {
		return
	}
	tick := time.NewTicker(pulledPressureEvery)
	defer tick.Stop()
	for {
		n.relievePulledPressure(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
