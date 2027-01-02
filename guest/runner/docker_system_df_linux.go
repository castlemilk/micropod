package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	contentapi "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/platforms"
	control "github.com/moby/buildkit/api/services/control"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// GET /system/df: Docker's disk usage report in the shape API 1.44-1.51
// clients decode (`docker system df [-v]`, the SDKs' DiskUsage): LayersSize
// and the Images, Containers, Volumes and BuildCache lists. Each list is
// computed only when the `type` query names it (`container`, `image`,
// `volume`, `build-cache`; all four when it names none); an unrequested one
// is null, as Docker sends it. Sizes are measured as Docker's containerd
// image store measures them:
//
//   - an image is its present content blobs (index, manifest, config,
//     compressed layers) plus its unpacked layer snapshots; SharedSize is the
//     part other images also hold, Containers the containers made from it;
//     LayersSize counts each blob and snapshot once.
//   - a container is its writable layer (SizeRw) and that plus its image's
//     unpacked layers (SizeRootFs).
//   - a volume is the disk its files take (hard links counted once), with the
//     number of containers that mount it.
//   - the build cache is BuildKit's own records. BuildKit is asked only when
//     it runs or has state on the disk: a machine that never built does not
//     start it to report an empty cache.
//
// The report reads the stores without the engine lock except for the moments
// it lists containers and volumes, so a slow walk of a large volume never
// holds up other requests.
func init() {
	extraRoutes = append(extraRoutes, func(s *dockerEngine, w http.ResponseWriter, r *http.Request, method, path string) (bool, error) {
		if path != "system/df" || method != http.MethodGet {
			return false, nil
		}
		return true, s.systemDiskUsage(w, r)
	})
}

type dockerDiskUsage struct {
	LayersSize int64
	Images     []dockerDiskUsageImage
	Containers []dockerDiskUsageContainer
	Volumes    []dockerDiskUsageVolume
	BuildCache []dockerBuildCacheRecord
}

type dockerDiskUsageImage struct {
	ID          string `json:"Id"`
	ParentID    string `json:"ParentId"`
	RepoTags    []string
	RepoDigests []string
	Created     int64
	Size        int64
	SharedSize  int64
	Labels      map[string]string
	Containers  int64
}

type dockerDiskUsageContainer struct {
	dockerContainerListRow
	SizeRw     int64
	SizeRootFs int64
}

type dockerDiskUsageVolume struct {
	volumeInfo
	UsageData dockerVolumeUsage
}

type dockerVolumeUsage struct {
	Size     int64
	RefCount int64
}

type dockerBuildCacheRecord struct {
	ID          string
	Parents     []string `json:",omitempty"`
	Type        string
	Description string
	InUse       bool
	Shared      bool
	Size        int64
	CreatedAt   time.Time
	LastUsedAt  *time.Time
	UsageCount  int64
}

// diskUsageTypes are the `type` values Docker defines for /system/df.
var diskUsageTypes = []string{"container", "image", "volume", "build-cache"}

// dfSingleFlight coalesces concurrent GET /system/df requests that share the
// same (viewer, familyScoped, type-mask) key into a single computation. It
// holds no post-completion TTL cache so sequential calls after mutations are
// always fresh.
type dfSingleFlight struct {
	mu       sync.Mutex
	inFlight map[dfFlightKey]*dfFlightCall
}

type dfFlightKey struct {
	viewer       string
	familyScoped bool
	wantMask     uint8
}

type dfFlightCall struct {
	done chan struct{}
	body []byte
	err  error
}

func dfWantMask(want map[string]bool) uint8 {
	var m uint8
	for i, k := range diskUsageTypes {
		if want[k] {
			m |= 1 << uint(i)
		}
	}
	return m
}

func (s *dockerEngine) systemDiskUsage(w http.ResponseWriter, r *http.Request) error {
	want := map[string]bool{}
	for _, t := range r.URL.Query()["type"] {
		known := false
		for _, k := range diskUsageTypes {
			known = known || t == k
		}
		if !known {
			return fail(http.StatusBadRequest, "unknown object type: "+t)
		}
		want[t] = true
	}
	if len(want) == 0 {
		for _, k := range diskUsageTypes {
			want[k] = true
		}
	}
	ctx := r.Context()
	viewer := viewerOf(ctx)
	key := dfFlightKey{
		viewer:       viewer,
		familyScoped: familyScoped(ctx),
		wantMask:     dfWantMask(want),
	}

	s.dfFlight.mu.Lock()
	if call := s.dfFlight.inFlight[key]; call != nil {
		s.dfFlight.mu.Unlock()
		select {
		case <-call.done:
			if call.err != nil {
				return call.err
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(call.body)
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	call := &dfFlightCall{done: make(chan struct{})}
	if s.dfFlight.inFlight == nil {
		s.dfFlight.inFlight = make(map[dfFlightKey]*dfFlightCall)
	}
	s.dfFlight.inFlight[key] = call
	s.dfFlight.mu.Unlock()

	go func() {
		// Detach from the leader's cancelation so a single timed-out caller
		// does not abort coalesced peers, bounded by a generous safety timeout.
		runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		report, err := s.computeSystemDiskUsage(runCtx, viewer, key.familyScoped, want)
		if err == nil {
			call.body, err = json.Marshal(report)
		}
		call.err = err
		s.dfFlight.mu.Lock()
		delete(s.dfFlight.inFlight, key)
		s.dfFlight.mu.Unlock()
		close(call.done)
	}()

	select {
	case <-call.done:
		if call.err != nil {
			return call.err
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(call.body)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *dockerEngine) computeSystemDiskUsage(ctx context.Context, viewer string, isFamilyScoped bool, want map[string]bool) (dockerDiskUsage, error) {
	report := dockerDiskUsage{}
	layers := newLayerUsageWithCache(s.node, &s.layerSizes, s.imageLock.dropGeneration())

	var (
		wg          sync.WaitGroup
		imgDone     chan struct{}
		imgDoneOnce sync.Once
		imgErr      error
		buildErr    error
		imagesOut   []dockerDiskUsageImage
		layersTotal int64
		ctrsOut     []dockerDiskUsageContainer
		volsOut     []dockerDiskUsageVolume
		buildOut    []dockerBuildCacheRecord
	)
	closeImgDone := func() {
		if imgDone != nil {
			imgDoneOnce.Do(func() { close(imgDone) })
		}
	}
	if want["image"] || want["container"] {
		imgDone = make(chan struct{})
		wg.Go(func() {
			defer closeImgDone()
			useCache := s.node.snapStore != nil
			var imgGen, retainGen uint64
			if useCache {
				imgGen = s.imageLock.generation()
				retainGen = retainedPullGen.Load()
				if cached, ok := s.dfImages.get(viewer, isFamilyScoped, imgGen, retainGen, time.Now()); ok {
					layers.mu.Lock()
					for id, sz := range cached.unpacked {
						layers.unpacked[id] = sz
					}
					layers.mu.Unlock()
					closeImgDone()
					if want["image"] {
						imagesOut = s.refreshDFImageContainerCounts(viewer, cached.images)
						layersTotal = cached.layersTotal
					}
					return
				}
			}
			imgCtx, imgSpan := lifecycleStep(ctx, "df.images")
			imgs, total, err := s.imageDiskUsage(imgCtx, viewer, layers)
			endStep(imgSpan, err)
			if err != nil {
				imgErr = err
				return
			}
			// Release df.containers immediately once layers.unpacked is
			// populated so retained-layer accounting overlaps container sizing.
			closeImgDone()
			if want["image"] {
				imagesOut, layersTotal = imgs, total
				// On the machine's socket, the disk also holds what the engine
				// keeps of families' pulls for the next one
				// (docker_image_retain_linux.go): no image, but the space is
				// taken, and prune -a gives it back. A job's report does not
				// learn what other jobs pulled.
				if !isFamilyScoped {
					retCtx, retSpan := lifecycleStep(ctx, "df.retained_layers")
					layersTotal += s.node.retainedLayersSize(retCtx, layers)
					endStep(retSpan, nil)
				}
				if useCache && s.imageLock.generation() == imgGen && retainedPullGen.Load() == retainGen {
					layers.mu.Lock()
					unpackedCopy := make(map[string]int64, len(layers.unpacked))
					for id, sz := range layers.unpacked {
						unpackedCopy[id] = sz
					}
					layers.mu.Unlock()
					s.dfImages.put(viewer, isFamilyScoped, imgGen, retainGen, imagesOut, layersTotal, unpackedCopy, time.Now())
				}
			}
		})
	}
	if want["container"] {
		wg.Go(func() {
			ctrCtx, ctrSpan := lifecycleStep(ctx, "df.containers")
			ctrsOut = s.containerDiskUsage(ctrCtx, viewer, layers, imgDone)
			endStep(ctrSpan, nil)
		})
	}
	if want["volume"] {
		wg.Go(func() {
			_, volSpan := lifecycleStep(ctx, "df.volumes")
			volsOut = s.volumeDiskUsage(viewer)
			endStep(volSpan, nil)
		})
	}
	if want["build-cache"] {
		wg.Go(func() {
			bcCtx, bcSpan := lifecycleStep(ctx, "df.build_cache")
			records, err := s.buildCacheDiskUsage(bcCtx)
			endStep(bcSpan, err)
			if err != nil {
				buildErr = err
				return
			}
			buildOut = records
		})
	}
	wg.Wait()
	if imgErr != nil {
		return dockerDiskUsage{}, imgErr
	}
	if buildErr != nil {
		return dockerDiskUsage{}, buildErr
	}
	if want["image"] {
		report.Images, report.LayersSize = imagesOut, layersTotal
	}
	if want["container"] {
		report.Containers = ctrsOut
	}
	if want["volume"] {
		report.Volumes = volsOut
	}
	if want["build-cache"] {
		report.BuildCache = buildOut
	}
	return report, nil
}

const (
	dfImageUsageCacheTTL = 15 * time.Second
	maxDFImageCache      = 128
)

type dfImageCacheKey struct {
	viewer       string
	familyScoped bool
}

type dfImageCacheEntry struct {
	imgGen      uint64
	retainGen   uint64
	at          time.Time
	images      []dockerDiskUsageImage
	layersTotal int64
	unpacked    map[string]int64
}

// dfImageUsageCache memoizes containerd image + retained-layer disk usage for
// a short TTL on full containerd stores. Any imageLock.generation() or
// retainedPullGen bump invalidates cached entries immediately, and callers
// refresh per-image Containers counts live from s.containers on read.
type dfImageUsageCache struct {
	mu      sync.Mutex
	entries map[dfImageCacheKey]*dfImageCacheEntry
}

func cloneDFImages(src []dockerDiskUsageImage) []dockerDiskUsageImage {
	if len(src) == 0 {
		return []dockerDiskUsageImage{}
	}
	out := make([]dockerDiskUsageImage, len(src))
	copy(out, src)
	return out
}

func (c *dfImageUsageCache) get(viewer string, familyScoped bool, imgGen, retainGen uint64, now time.Time) (*dfImageCacheEntry, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return nil, false
	}
	e, ok := c.entries[dfImageCacheKey{viewer: viewer, familyScoped: familyScoped}]
	if !ok || e.imgGen != imgGen || e.retainGen != retainGen || now.Sub(e.at) >= dfImageUsageCacheTTL {
		return nil, false
	}
	return e, true
}

func (c *dfImageUsageCache) put(viewer string, familyScoped bool, imgGen, retainGen uint64, imgs []dockerDiskUsageImage, layersTotal int64, unpacked map[string]int64, now time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[dfImageCacheKey]*dfImageCacheEntry)
	}
	if len(c.entries) >= maxDFImageCache {
		clear(c.entries)
	}
	c.entries[dfImageCacheKey{viewer: viewer, familyScoped: familyScoped}] = &dfImageCacheEntry{
		imgGen:      imgGen,
		retainGen:   retainGen,
		at:          now,
		images:      cloneDFImages(imgs),
		layersTotal: layersTotal,
		unpacked:    unpacked,
	}
}

func (s *dockerEngine) refreshDFImageContainerCounts(viewer string, imgs []dockerDiskUsageImage) []dockerDiskUsageImage {
	out := cloneDFImages(imgs)
	s.mu.RLock()
	using := map[string]int64{}
	for _, c := range s.containers {
		if !c.removed && seesContainer(viewer, c) {
			using[c.ImageID]++
		}
	}
	s.mu.RUnlock()
	for i := range out {
		out[i].Containers = using[out[i].ID]
	}
	return out
}

const maxImmutableLayerSizeCache = 4096

type layerSizeTable struct {
	dropGen uint64
	count   atomic.Int32
	sizes   sync.Map // string -> int64
}

// immutableLayerSizeCache memoizes positive containerd snapshot Usage() sizes
// for immutable content-addressed image layer chainIDs ("sha256:...") across
// GET /containers/json?size=1 and GET /system/df calls.
//
// Two lookup modes:
//   - dropGen-scoped (get/put): invalidated whenever imageLock completes a drop
//     (used when snapshot existence is not catalog-verified).
//   - verified-persistent (getPersistent/putPersistent): retained across drops
//     up to maxImmutableLayerSizeCache for callers that verify the committed
//     snapshot still exists in containerd's snapshot catalog (1 fast List RPC),
//     preventing single-image drops or job reaps from re-walking all untouched
//     base image layers in containerd.
type immutableLayerSizeCache struct {
	table           atomic.Pointer[layerSizeTable]
	persistentCount atomic.Int32
	persistent      sync.Map // string ("sha256:...") -> int64
}

func (c *immutableLayerSizeCache) get(dropGen uint64, key string) (int64, bool) {
	if c == nil || !strings.HasPrefix(key, "sha256:") {
		return 0, false
	}
	t := c.table.Load()
	if t == nil || t.dropGen != dropGen {
		return 0, false
	}
	v, ok := t.sizes.Load(key)
	if !ok {
		return 0, false
	}
	return v.(int64), true
}

func (c *immutableLayerSizeCache) put(dropGen uint64, key string, size int64) {
	if c == nil || size <= 0 || !strings.HasPrefix(key, "sha256:") {
		return
	}
	var t *layerSizeTable
	for {
		cur := c.table.Load()
		if cur != nil && cur.dropGen == dropGen && cur.count.Load() < maxImmutableLayerSizeCache {
			t = cur
			break
		}
		next := &layerSizeTable{dropGen: dropGen}
		if c.table.CompareAndSwap(cur, next) {
			t = next
			break
		}
	}
	if _, existed := t.sizes.Swap(key, size); !existed {
		t.count.Add(1)
	}
	c.putPersistent(key, size)
}

func (c *immutableLayerSizeCache) getPersistent(key string) (int64, bool) {
	if c == nil || !strings.HasPrefix(key, "sha256:") {
		return 0, false
	}
	v, ok := c.persistent.Load(key)
	if !ok {
		return 0, false
	}
	return v.(int64), true
}

func (c *immutableLayerSizeCache) putPersistent(key string, size int64) {
	if c == nil || size <= 0 || !strings.HasPrefix(key, "sha256:") {
		return
	}
	if c.persistentCount.Load() >= maxImmutableLayerSizeCache {
		c.persistent.Clear()
		c.persistentCount.Store(0)
	}
	if _, existed := c.persistent.Swap(key, size); !existed {
		c.persistentCount.Add(1)
	}
}

// layerUsage measures layer snapshots and content blobs, each once per
// report, and remembers each image's unpacked size for SizeRootFs.
type layerUsage struct {
	node                  node
	cache                 *immutableLayerSizeCache
	dropGen               uint64
	mu                    sync.Mutex
	snapshots             map[string]int64
	snapshotCatalog       map[string]struct{} // committed "sha256:..." snapshots currently in containerd
	snapshotCatalogLoaded bool
	blobs                 map[string]int64
	blobCatalog           map[string]int64
	blobCatalogLoaded     bool
	unpacked              map[string]int64
}

func newLayerUsage(n node) *layerUsage {
	return newLayerUsageWithCache(n, nil, 0)
}

func newLayerUsageWithCache(n node, cache *immutableLayerSizeCache, dropGen uint64) *layerUsage {
	return &layerUsage{node: n, cache: cache, dropGen: dropGen, snapshots: map[string]int64{}, blobs: map[string]int64{}, unpacked: map[string]int64{}}
}

const dfConcurrency = 8

// loadSnapshotCatalog populates snapshotCatalog with all committed snapshots
// currently present in containerd via one streaming List RPC so verified
// immutable "sha256:..." layer sizes stay cached across unrelated image drops
// and absent layers avoid Usage RPC roundtrips.
func (u *layerUsage) loadSnapshotCatalog(ctx context.Context) {
	u.mu.Lock()
	if u.snapshotCatalogLoaded {
		u.mu.Unlock()
		return
	}
	u.snapshotCatalogLoaded = true
	u.mu.Unlock()
	if u.node.snapStore == nil {
		return
	}
	infos, err := (imageStoreClients{snapshots: u.node.snapStore}).snapshotInfos(dockerRootFSContext(ctx))
	if err != nil || len(infos) == 0 {
		return
	}
	cat := make(map[string]struct{}, len(infos))
	for _, info := range infos {
		if info.GetKind() == snapshots.Kind_COMMITTED {
			if name := info.GetName(); name != "" {
				cat[name] = struct{}{}
			}
		}
	}
	if len(cat) == 0 {
		return
	}
	u.mu.Lock()
	u.snapshotCatalog = cat
	u.mu.Unlock()
}

// snapshot is the disk a layer snapshot (or a container's writable layer)
// takes; 0 when there is none (a layer not unpacked here).
func (u *layerUsage) snapshot(ctx context.Context, key string) (int64, error) {
	u.mu.Lock()
	if size, ok := u.snapshots[key]; ok {
		u.mu.Unlock()
		return size, nil
	}
	snapCat := u.snapshotCatalog
	u.mu.Unlock()
	if snapCat != nil && strings.HasPrefix(key, "sha256:") {
		if _, exists := snapCat[key]; !exists {
			u.mu.Lock()
			u.snapshots[key] = 0
			u.mu.Unlock()
			return 0, nil
		}
		if size, ok := u.cache.getPersistent(key); ok {
			u.mu.Lock()
			u.snapshots[key] = size
			u.mu.Unlock()
			return size, nil
		}
	} else if size, ok := u.cache.get(u.dropGen, key); ok {
		u.mu.Lock()
		u.snapshots[key] = size
		u.mu.Unlock()
		return size, nil
	}
	usage, err := u.node.imageUsage.Usage(dockerRootFSContext(ctx), &snapshots.UsageRequest{Snapshotter: dockerRootFSSnapshotter, Key: key})
	if status.Code(err) == codes.NotFound {
		usage, err = &snapshots.UsageResponse{}, nil
	}
	if err != nil {
		return 0, err
	}
	size := max(usage.GetSize(), 0)
	u.cache.put(u.dropGen, key, size)
	u.mu.Lock()
	u.snapshots[key] = size
	u.mu.Unlock()
	return size, nil
}

// prefetchSnapshots measures uncached snapshot keys with bounded concurrency.
func (u *layerUsage) prefetchSnapshots(ctx context.Context, keys []string) error {
	if len(keys) > 0 {
		u.loadSnapshotCatalog(ctx)
	}
	var missing []string
	u.mu.Lock()
	snapCat := u.snapshotCatalog
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, ok := u.snapshots[k]; ok {
			continue
		}
		if snapCat != nil && strings.HasPrefix(k, "sha256:") {
			if _, exists := snapCat[k]; !exists {
				u.snapshots[k] = 0
				continue
			}
			if size, ok := u.cache.getPersistent(k); ok {
				u.snapshots[k] = size
				continue
			}
		} else if size, ok := u.cache.get(u.dropGen, k); ok {
			u.snapshots[k] = size
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		missing = append(missing, k)
	}
	u.mu.Unlock()
	if len(missing) <= 1 {
		for _, k := range missing {
			if _, err := u.snapshot(ctx, k); err != nil {
				return err
			}
		}
		return nil
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	workers := min(len(missing), dfConcurrency)
	jobs := make(chan string, len(missing))
	for _, k := range missing {
		jobs <- k
	}
	close(jobs)
	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	for range workers {
		wg.Go(func() {
			for k := range jobs {
				if workCtx.Err() != nil {
					return
				}
				if _, err := u.snapshot(workCtx, k); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		})
	}
	wg.Wait()
	return firstErr
}

// loadBlobCatalog populates blobCatalog in one streaming content.List RPC when
// backed by a full containerd store (node.snapStore != nil), avoiding hundreds
// of serial content.Info roundtrips without pre-populating u.blobs (which
// retainedLayersSize reads as the set of already-counted blobs).
func (u *layerUsage) loadBlobCatalog(ctx context.Context) {
	u.mu.Lock()
	if u.blobCatalogLoaded {
		u.mu.Unlock()
		return
	}
	u.blobCatalogLoaded = true
	u.mu.Unlock()
	if u.node.content == nil || u.node.snapStore == nil {
		return
	}
	infos, err := (imageStoreClients{content: u.node.content}).contentInfos(imageMetadataContext(ctx))
	if err != nil {
		return
	}
	cat := make(map[string]int64, len(infos))
	for _, info := range infos {
		if d := info.GetDigest(); d != "" {
			cat[d] = max(info.GetSize(), 0)
		}
	}
	u.mu.Lock()
	u.blobCatalog = cat
	u.mu.Unlock()
}

// blob is the size of a content blob the store holds; -1 when it holds none.
func (u *layerUsage) blob(ctx context.Context, digest string) (int64, error) {
	u.mu.Lock()
	if size, ok := u.blobs[digest]; ok {
		u.mu.Unlock()
		return size, nil
	}
	cat := u.blobCatalog
	u.mu.Unlock()
	if cat != nil {
		size := int64(-1)
		if n, ok := cat[digest]; ok {
			size = n
		}
		u.mu.Lock()
		u.blobs[digest] = size
		u.mu.Unlock()
		return size, nil
	}
	info, err := u.node.content.Info(imageMetadataContext(ctx), &contentapi.InfoRequest{Digest: digest})
	size := int64(-1)
	switch {
	case status.Code(err) == codes.NotFound:
	case err != nil:
		return 0, err
	default:
		size = max(info.GetInfo().GetSize(), 0)
	}
	u.mu.Lock()
	u.blobs[digest] = size
	u.mu.Unlock()
	return size, nil
}

type imageBlobDigestKey struct {
	digest    string
	mediaType string
}

// imageBlobDigestCache memoizes resolved arm64 manifest + config + layer blob
// digest lists per content-addressed target descriptor ("sha256:...") across
// GET /system/df calls so warm df polls skip reading and SHA-256 verifying
// every image's OCI index and manifest blobs on disk. Because the digest list
// is a pure function of the target SHA-256 and live blob presence is checked
// against content.List on every report, entries persist across unrelated image
// drops up to maxImmutableLayerSizeCache.
type imageBlobDigestCache struct {
	count   atomic.Int32
	entries sync.Map // imageBlobDigestKey -> []string
}

func (c *imageBlobDigestCache) get(_ uint64, target *types.Descriptor) ([]string, bool) {
	if c == nil || target == nil || !strings.HasPrefix(target.GetDigest(), "sha256:") {
		return nil, false
	}
	v, ok := c.entries.Load(imageBlobDigestKey{digest: target.GetDigest(), mediaType: target.GetMediaType()})
	if !ok {
		return nil, false
	}
	return v.([]string), true
}

func (c *imageBlobDigestCache) put(_ uint64, target *types.Descriptor, digests []string) {
	if c == nil || target == nil || len(digests) == 0 || !strings.HasPrefix(target.GetDigest(), "sha256:") {
		return
	}
	if c.count.Load() >= maxImmutableLayerSizeCache {
		c.entries.Clear()
		c.count.Store(0)
	}
	key := imageBlobDigestKey{digest: target.GetDigest(), mediaType: target.GetMediaType()}
	if _, existed := c.entries.Swap(key, digests); !existed {
		c.count.Add(1)
	}
}

// imageBlobs lists the content an image's record reaches for linux/arm64:
// the record's target (an index or a manifest), the arm64 manifest an index
// names, that manifest's config and layers. A blob that cannot be read ends
// the walk there: what was reached is still counted.
func (n node) imageBlobs(ctx context.Context, target *types.Descriptor) []string {
	digests, _ := n.imageBlobsResolved(ctx, target)
	return digests
}

func (n node) imageBlobsResolved(ctx context.Context, target *types.Descriptor) ([]string, bool) {
	if target == nil {
		return nil, false
	}
	ctx = imageMetadataContext(ctx)
	digests := []string{target.GetDigest()}
	manifest := target
	if isIndexMediaType(target.GetMediaType()) {
		raw, err := n.readVerifiedImageBlob(ctx, target, "image index")
		if err != nil {
			return digests, false
		}
		var index ocispec.Index
		if json.Unmarshal(raw, &index) != nil {
			return digests, false
		}
		match := platforms.Only(platforms.MustParse(enginePlatform))
		var pick *ocispec.Descriptor
		for i := range index.Manifests {
			m := &index.Manifests[i]
			if m.Platform != nil && match.Match(*m.Platform) && (pick == nil || match.Less(*m.Platform, *pick.Platform)) {
				pick = m
			}
		}
		if pick == nil {
			return digests, false
		}
		manifest = &types.Descriptor{MediaType: pick.MediaType, Digest: pick.Digest.String(), Size: pick.Size}
		digests = append(digests, manifest.GetDigest())
	}
	raw, err := n.readVerifiedImageBlob(ctx, manifest, "image manifest")
	if err != nil {
		return digests, false
	}
	var parsed ocispec.Manifest
	if json.Unmarshal(raw, &parsed) != nil {
		return digests, false
	}
	if parsed.Config.Digest != "" {
		digests = append(digests, parsed.Config.Digest.String())
	}
	for _, layer := range parsed.Layers {
		digests = append(digests, layer.Digest.String())
	}
	return digests, parsed.Config.Digest != "" || len(parsed.Layers) > 0
}

func (s *dockerEngine) cachedImageBlobs(ctx context.Context, dropGen uint64, target *types.Descriptor) []string {
	if cached, ok := s.imageBlobDigests.get(dropGen, target); ok {
		return cached
	}
	digests, complete := s.node.imageBlobsResolved(ctx, target)
	if complete {
		s.imageBlobDigests.put(dropGen, target, digests)
	}
	return digests
}

// diskImage is one image of the report before its shared part is known.
type diskImage struct {
	row     dockerDiskUsageImage
	chains  []string
	digests []string
}

// imageDiskUsage lists every image (images are the machine's, whoever asks)
// with its sizes; Containers counts only the containers viewer sees, so a
// delegated socket does not learn how many containers other jobs run.
func (s *dockerEngine) imageDiskUsage(ctx context.Context, viewer string, layers *layerUsage) ([]dockerDiskUsageImage, int64, error) {
	listCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Run CRI ListImages, the single containerd imageStore.List, and the
	// snapshot/blob catalog prefetches concurrently in one RTT instead of
	// scanning imageStore twice serially.
	var (
		listed     *cri.ListImagesResponse
		listErr    error
		catalog    *images.ListImagesResponse
		catalogErr error
		catWG      sync.WaitGroup
	)
	catWG.Go(func() {
		listed, listErr = s.node.images.ListImages(listCtx, &cri.ListImagesRequest{})
	})
	if s.node.imageStore != nil {
		catWG.Go(func() {
			catalog, catalogErr = s.node.imageStore.List(imageMetadataContext(listCtx), &images.ListImagesRequest{})
		})
	}
	if layers != nil {
		catWG.Go(func() {
			layers.loadSnapshotCatalog(listCtx)
		})
		catWG.Go(func() {
			layers.loadBlobCatalog(listCtx)
		})
	}
	catWG.Wait()
	if listErr != nil {
		return nil, 0, listErr
	}
	if catalogErr != nil || catalog == nil {
		return nil, 0, fail(http.StatusServiceUnavailable, "containerd image inventory could not be verified")
	}
	rows, _, err := s.node.visibleDockerImageNamesWithCatalog(listCtx, listed.GetImages(), catalog)
	if err != nil {
		return nil, 0, err
	}
	// Each image's own ID record names its target (CRI writes one per
	// image); the tags and digests are aliases of it.
	targets := map[string]*types.Descriptor{}
	for _, record := range catalog.GetImages() {
		if t := record.GetTarget(); fullDockerImageID(record.GetName()) && t != nil {
			targets[record.GetName()] = t
		}
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.GetId())
	}
	configs := s.dockerImageConfigs(listCtx, ids)

	s.mu.Lock()
	using := map[string]int64{}
	for _, c := range s.containers {
		if !c.removed && seesContainer(viewer, c) {
			using[c.ImageID]++
		}
	}
	s.mu.Unlock()

	measured := make([]diskImage, len(rows))
	for i, row := range rows {
		id := row.GetId()
		config := configs[id]
		image := diskImage{
			row: dockerDiskUsageImage{ID: id, RepoTags: row.GetRepoTags(), RepoDigests: row.GetRepoDigests(),
				Created: config.created, Containers: using[id]},
			chains: config.chains,
		}
		if image.row.RepoTags == nil {
			image.row.RepoTags = []string{}
		}
		if image.row.RepoDigests == nil {
			image.row.RepoDigests = []string{}
		}
		measured[i] = image
	}
	dropGen := layers.dropGen
	if len(rows) <= 1 {
		for i, row := range rows {
			measured[i].digests = s.cachedImageBlobs(ctx, dropGen, targets[row.GetId()])
		}
	} else {
		workers := min(len(rows), dfConcurrency)
		jobs := make(chan int, len(rows))
		for i := range rows {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for i := range jobs {
					measured[i].digests = s.cachedImageBlobs(ctx, dropGen, targets[rows[i].GetId()])
				}
			})
		}
		wg.Wait()
	}
	total, err := sizeImages(ctx, measured, layers)
	if err != nil {
		return nil, 0, err
	}
	out := make([]dockerDiskUsageImage, 0, len(measured))
	for _, image := range measured {
		out = append(out, image.row)
	}
	return out, total, nil
}

// sizeImages fills each image's Size and SharedSize and returns LayersSize:
// every distinct blob and layer snapshot of the images, once.
func sizeImages(ctx context.Context, images []diskImage, layers *layerUsage) (int64, error) {
	chainHolders, blobHolders := map[string]int{}, map[string]int{}
	for _, image := range images {
		for _, chain := range distinct(image.chains) {
			chainHolders[chain]++
		}
		for _, d := range distinct(image.digests) {
			blobHolders[d]++
		}
	}
	chains := make([]string, 0, len(chainHolders))
	for chain := range chainHolders {
		chains = append(chains, chain)
	}
	if err := layers.prefetchSnapshots(ctx, chains); err != nil {
		return 0, err
	}
	if len(blobHolders) > 0 {
		layers.loadBlobCatalog(ctx)
	}
	var total int64
	for chain := range chainHolders {
		size, err := layers.snapshot(ctx, chain)
		if err != nil {
			return 0, err
		}
		total += size
	}
	if len(blobHolders) > 1 && layers.blobCatalog == nil {
		workCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		jobs := make(chan string, len(blobHolders))
		for d := range blobHolders {
			jobs <- d
		}
		close(jobs)
		workers := min(len(blobHolders), dfConcurrency)
		var (
			wg       sync.WaitGroup
			errOnce  sync.Once
			firstErr error
		)
		for range workers {
			wg.Go(func() {
				for d := range jobs {
					if workCtx.Err() != nil {
						return
					}
					if _, err := layers.blob(workCtx, d); err != nil {
						errOnce.Do(func() {
							firstErr = err
							cancel()
						})
						return
					}
				}
			})
		}
		wg.Wait()
		if firstErr != nil {
			return 0, firstErr
		}
	}
	for d := range blobHolders {
		size, err := layers.blob(ctx, d)
		if err != nil {
			return 0, err
		}
		total += max(size, 0)
	}
	layers.mu.Lock()
	for i := range images {
		image := &images[i]
		var size, shared, unpacked int64
		for _, chain := range distinct(image.chains) {
			n := layers.snapshots[chain]
			size, unpacked = size+n, unpacked+n
			if chainHolders[chain] > 1 {
				shared += n
			}
		}
		for _, d := range distinct(image.digests) {
			n := max(layers.blobs[d], 0)
			size += n
			if blobHolders[d] > 1 {
				shared += n
			}
		}
		image.row.Size, image.row.SharedSize = size, shared
		layers.unpacked[image.row.ID] = unpacked
	}
	layers.mu.Unlock()
	return total, nil
}

func distinct(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

const (
	rwLayerUsageCacheTTL = 15 * time.Second
	rwLayerUsageStaleTTL = 3 * time.Minute
	maxRWLayerSizeCache  = 2048
)

// rwLayerWalkFn measures a container overlay upperdir; tests may replace it to
// assert cache hits and singleflight coalescing.
var rwLayerWalkFn = treeDiskBytesWorkers

type rwLayerSizeEntry struct {
	upper      string
	bytes      int64
	dev        uint64
	ino        uint64
	mtimSec    int64
	mtimNsec   int64
	measuredAt time.Time
}

type rwLayerSizeCall struct {
	done chan struct{}
	size int64
	err  error
}

// rwLayerSizeCache memoizes active container writable upperdir sizes across
// GET /containers/json?size=1 and GET /system/df calls using lock-free
// sync.Maps with per-key singleflight coalescing, Lstat(upper) validation,
// cached upperdir path reuse (avoiding repeat Snapshots.Mounts RPCs), and
// stale-while-revalidate between rwLayerUsageCacheTTL (15s) and
// rwLayerUsageStaleTTL (60s).
type rwLayerSizeCache struct {
	count      atomic.Int32
	entries    sync.Map // string (snapshot key) -> *rwLayerSizeEntry
	flights    sync.Map // string (snapshot key) -> *rwLayerSizeCall
	refreshing sync.Map // string (snapshot key) -> struct{}
}

func (c *rwLayerSizeCache) lookup(key string, now time.Time) (size int64, upper string, fresh, stale bool) {
	if c == nil || key == "" {
		return 0, "", false, false
	}
	raw, ok := c.entries.Load(key)
	if !ok {
		return 0, "", false, false
	}
	e := raw.(*rwLayerSizeEntry)
	var st unix.Stat_t
	if unix.Lstat(e.upper, &st) != nil || st.Dev != e.dev || st.Ino != e.ino {
		return 0, "", false, false
	}
	sameMtim := st.Mtim.Sec == e.mtimSec && st.Mtim.Nsec == e.mtimNsec
	if !sameMtim {
		// Directory changed: caller should re-walk synchronously, but we can
		// still reuse e.upper to skip the containerd Snapshots.Mounts RPC.
		return 0, e.upper, false, false
	}
	age := now.Sub(e.measuredAt)
	if age < rwLayerUsageCacheTTL {
		return e.bytes, e.upper, true, false
	}
	if age < rwLayerUsageStaleTTL {
		return e.bytes, e.upper, false, true
	}
	return 0, e.upper, false, false
}

func (c *rwLayerSizeCache) get(key string, now time.Time) (int64, bool) {
	sz, _, fresh, _ := c.lookup(key, now)
	return sz, fresh
}

func (c *rwLayerSizeCache) refreshAsync(key, upper string, dirWorkers int) {
	if c == nil || key == "" || upper == "" {
		return
	}
	if _, busy := c.refreshing.LoadOrStore(key, struct{}{}); busy {
		return
	}
	// A concurrent caller may have already observed the stale entry before a
	// fast background refresh finished and cleared `refreshing`; re-check
	// freshness before spawning a duplicate walk.
	if _, _, fresh, _ := c.lookup(key, time.Now()); fresh {
		c.refreshing.Delete(key)
		return
	}
	go func() {
		defer c.refreshing.Delete(key)
		_, _ = c.measureOnce(key, func() (int64, error) {
			var st unix.Stat_t
			if unix.Lstat(upper, &st) != nil || (st.Mode&unix.S_IFMT) != unix.S_IFDIR {
				c.delete(key)
				return 0, nil
			}
			sz := rwLayerWalkFn(upper, dirWorkers)
			c.put(key, upper, st, sz, time.Now())
			return sz, nil
		})
	}()
}

func (c *rwLayerSizeCache) put(key, upper string, st unix.Stat_t, bytes int64, now time.Time) {
	if c == nil || key == "" || upper == "" {
		return
	}
	if c.count.Load() >= maxRWLayerSizeCache {
		c.entries.Range(func(k, _ any) bool {
			c.entries.Delete(k)
			return true
		})
		c.count.Store(0)
	}
	entry := &rwLayerSizeEntry{
		upper:      upper,
		bytes:      bytes,
		dev:        st.Dev,
		ino:        st.Ino,
		mtimSec:    st.Mtim.Sec,
		mtimNsec:   st.Mtim.Nsec,
		measuredAt: now,
	}
	if _, existed := c.entries.Swap(key, entry); !existed {
		c.count.Add(1)
	}
}

func (c *rwLayerSizeCache) delete(key string) {
	if c == nil || key == "" {
		return
	}
	if _, loaded := c.entries.LoadAndDelete(key); loaded {
		c.count.Add(-1)
	}
}

func (c *rwLayerSizeCache) measureOnce(key string, fn func() (int64, error)) (int64, error) {
	if c == nil || key == "" {
		return fn()
	}
	call := &rwLayerSizeCall{done: make(chan struct{})}
	if existing, loaded := c.flights.LoadOrStore(key, call); loaded {
		other := existing.(*rwLayerSizeCall)
		<-other.done
		return other.size, other.err
	}
	defer func() {
		c.flights.Delete(key)
		close(call.done)
	}()
	call.size, call.err = fn()
	return call.size, call.err
}

// containerWritableLayerSize measures an active container writable layer.
// On real containerd overlayfs, containerd's Usage RPC walks the upperdir
// single-threaded via filepath.Walk; resolving upperdir via Mounts, walking it
// with our parallel unsorted treeDiskBytesWorkers, and caching the verified
// upperdir stat+size for rwLayerUsageCacheTTL (15s) with per-key singleflight
// avoids both repeated containerd RPCs and redundant directory walks on polling
// GET /containers/json?size=1 and GET /system/df calls.
func (s *dockerEngine) containerWritableLayerSize(ctx context.Context, layers *layerUsage, key string, dirWorkers int) int64 {
	n, _ := s.containerWritableLayerSizeE(ctx, layers, key, dirWorkers)
	return n
}

func (s *dockerEngine) containerWritableLayerSizeE(ctx context.Context, layers *layerUsage, key string, dirWorkers int) (int64, error) {
	if key == "" {
		return 0, nil
	}
	now := time.Now()
	cached, knownUpper, fresh, stale := s.rwLayerSizes.lookup(key, now)
	if fresh {
		return cached, nil
	}
	if stale {
		s.rwLayerSizes.refreshAsync(key, knownUpper, dirWorkers)
		return cached, nil
	}
	if client, ok := s.node.snapshots.(archiveSnapshotMountClient); ok {
		return s.rwLayerSizes.measureOnce(key, func() (int64, error) {
			cached, upper, fresh, stale := s.rwLayerSizes.lookup(key, time.Now())
			if fresh {
				return cached, nil
			}
			if stale {
				s.rwLayerSizes.refreshAsync(key, upper, dirWorkers)
				return cached, nil
			}
			if upper == "" {
				upper = knownUpper
			}
			if upper != "" {
				var st unix.Stat_t
				if unix.Lstat(upper, &st) == nil && (st.Mode&unix.S_IFMT) == unix.S_IFDIR {
					sz := rwLayerWalkFn(upper, dirWorkers)
					s.rwLayerSizes.put(key, upper, st, sz, time.Now())
					return sz, nil
				}
			}
			res, err := client.Mounts(dockerRootFSContext(ctx), &snapshotsMountsRequest{Snapshotter: dockerRootFSSnapshotter, Key: key})
			if err == nil {
				for _, m := range res.GetMounts() {
					for _, opt := range m.GetOptions() {
						if upper, found := strings.CutPrefix(opt, "upperdir="); found && upper != "" {
							var st unix.Stat_t
							if unix.Lstat(upper, &st) == nil && (st.Mode&unix.S_IFMT) == unix.S_IFDIR {
								sz := rwLayerWalkFn(upper, dirWorkers)
								s.rwLayerSizes.put(key, upper, st, sz, time.Now())
								return sz, nil
							}
						}
					}
				}
			} else if status.Code(err) == codes.NotFound {
				s.rwLayerSizes.delete(key)
				return 0, nil
			}
			if layers == nil {
				return 0, err
			}
			return layers.snapshot(ctx, key)
		})
	}
	if layers == nil {
		return 0, nil
	}
	return layers.snapshot(ctx, key)
}

// containerDiskUsage lists the containers viewer sees with their writable
// layer: the retained rootfs snapshot of a container that keeps one, else
// the runtime's own snapshot while it runs (an --rm or read-only container),
// else nothing. When imgDone is non-nil, writable layer sizing runs in
// parallel with imageDiskUsage and waits on imgDone before reading
// layers.unpacked.
func (s *dockerEngine) containerDiskUsage(ctx context.Context, viewer string, layers *layerUsage, imgDone <-chan struct{}) []dockerDiskUsageContainer {
	type pending struct {
		row          dockerDiskUsageContainer
		layer, image string
	}
	s.mu.Lock()
	var rows []pending
	for _, c := range s.containers {
		if c.removed || !seesContainer(viewer, c) {
			continue
		}
		row := s.containerListRowLocked(c)
		rows = append(rows, pending{row: dockerDiskUsageContainer{dockerContainerListRow: row}, image: c.ImageID, layer: c.writableLayer()})
	}
	s.mu.Unlock()
	rwSizes := make([]int64, len(rows))
	if len(rows) == 1 {
		rwSizes[0] = s.containerWritableLayerSize(ctx, layers, rows[0].layer, dfConcurrency)
	} else if len(rows) > 1 {
		workers := min(len(rows), 4)
		dirWorkers := max(dfConcurrency/workers, 2)
		jobs := make(chan int, len(rows))
		for i := range rows {
			if rows[i].layer != "" {
				jobs <- i
			}
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for i := range jobs {
					rwSizes[i] = s.containerWritableLayerSize(ctx, layers, rows[i].layer, dirWorkers)
				}
			})
		}
		wg.Wait()
	}
	if imgDone != nil {
		<-imgDone
	}
	out := make([]dockerDiskUsageContainer, 0, len(rows))
	for i, p := range rows {
		p.row.SizeRw = rwSizes[i]
		layers.mu.Lock()
		unpacked := layers.unpacked[p.image]
		layers.mu.Unlock()
		p.row.SizeRootFs = p.row.SizeRw + unpacked
		out = append(out, p.row)
	}
	slices.SortFunc(out, func(a, b dockerDiskUsageContainer) int {
		if order := b.created.Compare(a.created); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

// writableLayer is the snapshot that holds c's writes: its retained rootfs,
// else the runtime's own snapshot while it runs (an --rm or read-only
// container); "" when it has none. Call with s.mu held.
func (c *dockerContainer) writableLayer() string {
	switch {
	case c.RootFS != nil && c.RootFS.Ready:
		return dockerRootFSKey(c.ID)
	case c.busy() && c.RuntimeID != "":
		return c.RuntimeID
	}
	return ""
}

// containerListSizes sets the SizeRw and SizeRootFs of rows (`docker ps -s`)
// as the report measures a container: its writable layer (layer, by ID),
// and that plus its image's unpacked layers. Only immutable image layer chains
// are prefetched via containerd Usage() (avoiding single-threaded containerd
// walks of container writable upperdirs that containerWritableLayerSize already
// walks in parallel and caches), and writable layers are measured concurrently.
func (s *dockerEngine) containerListSizes(ctx context.Context, rows []dockerContainerListRow, layer map[string]string) {
	layers := newLayerUsageWithCache(s.node, &s.layerSizes, s.imageLock.dropGeneration())
	chains := map[string][]string{}
	var imageKeys []string
	var activeIdx []int
	for i, row := range rows {
		if k := layer[row.ID]; k != "" {
			activeIdx = append(activeIdx, i)
		}
		if _, done := chains[row.ImageID]; !done {
			config, _ := s.imageConfigFor(ctx, row.ImageID)
			chains[row.ImageID] = distinct(config.chains)
			imageKeys = append(imageKeys, chains[row.ImageID]...)
		}
	}
	_ = layers.prefetchSnapshots(ctx, imageKeys)
	unpacked := map[string]int64{}
	for image, imageChains := range chains {
		for _, chain := range imageChains {
			n, _ := layers.snapshot(ctx, chain)
			unpacked[image] += n
		}
	}
	if len(activeIdx) == 1 {
		i := activeIdx[0]
		rows[i].SizeRw = s.containerWritableLayerSize(ctx, layers, layer[rows[i].ID], dfConcurrency)
	} else if len(activeIdx) > 1 {
		workers := min(len(activeIdx), 4)
		dirWorkers := max(dfConcurrency/workers, 2)
		jobs := make(chan int, len(activeIdx))
		for _, i := range activeIdx {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for i := range jobs {
					rows[i].SizeRw = s.containerWritableLayerSize(ctx, layers, layer[rows[i].ID], dirWorkers)
				}
			})
		}
		wg.Wait()
	}
	for i := range rows {
		rows[i].SizeRootFs = rows[i].SizeRw + unpacked[rows[i].ImageID]
	}
}

// volumeDiskUsage lists the volumes viewer sees with the disk their files
// take and how many of the containers viewer sees use each, counted as a
// removal finds a volume in use (volumeRefsLocked). Metadata reads run off
// s.mu via volCache. Idle (RefCount == 0) non-shared-cache volumes reuse their
// cached tree size for volUsageCacheTTL (1h) until mutated; active and
// shared-cache volumes reuse a short-TTL (15s) cached size validated against
// modGen and root dir mtime, with per-volume singleflight coalescing so
// polling or concurrent /system/df calls never repeatedly walk huge trees.
func (s *dockerEngine) volumeDiskUsage(viewer string) []dockerDiskUsageVolume {
	volNames, _ := allVolumeNames()
	candidates := make([]volumeInfo, 0, len(volNames))
	for _, name := range volNames {
		v, err := inspectVolumeDirEntry(name)
		if err != nil {
			continue
		}
		candidates = append(candidates, v)
	}
	type volWork struct {
		row      dockerDiskUsageVolume
		idle     bool
		modGen   uint64
		statOK   bool
		rootStat unix.Stat_t
	}
	s.mu.Lock()
	refs := s.volumeRefsLocked(viewer)
	allRefs := refs
	if viewer != "" {
		allRefs = s.volumeRefsLocked("")
	}
	work := make([]volWork, 0, len(candidates))
	for _, v := range candidates {
		if !s.seesVolumeLocked(viewer, v) {
			continue
		}
		_, shared := sharedCachePath(v.Name)
		work = append(work, volWork{
			row:  dockerDiskUsageVolume{volumeInfo: v, UsageData: dockerVolumeUsage{RefCount: int64(refs[v.Name])}},
			idle: allRefs[v.Name] == 0 && !shared,
		})
	}
	s.mu.Unlock()
	now := time.Now()
	out := make([]dockerDiskUsageVolume, len(work))
	var uncached []int
	for i := range work {
		w := &work[i]
		w.modGen = volumeModGen(w.row.Name)
		if unix.Lstat(w.row.Mountpoint, &w.rootStat) == nil {
			w.statOK = true
			ttl := volActiveUsageCacheTTL
			if w.idle {
				ttl = volUsageCacheTTL
			}
			if cached, ok := lookupCachedVolumeUsageTTL(w.row.Name, w.modGen, w.rootStat, now, ttl); ok {
				w.row.UsageData.Size = cached
				out[i] = w.row
				continue
			}
			if !w.idle {
				if cached, ok := lookupCachedVolumeUsageStale(w.row.Name, w.modGen, w.rootStat, now, volActiveUsageStaleTTL); ok {
					w.row.UsageData.Size = cached
					out[i] = w.row
					refreshCachedVolumeUsageAsync(w.row.Name, w.row.Mountpoint, w.modGen, w.rootStat, max(dfConcurrency/2, 2))
					continue
				}
			}
		}
		uncached = append(uncached, i)
	}
	measure := func(i, dirWorkers int) {
		w := work[i]
		size := measureVolumeUsageOnce(w.row.Name, w.row.Mountpoint, dirWorkers)
		w.row.UsageData.Size = size
		out[i] = w.row
		if w.statOK {
			storeCachedVolumeUsage(w.row.Name, w.modGen, w.rootStat, size, time.Now())
		}
	}
	if len(uncached) <= 1 {
		for _, i := range uncached {
			measure(i, dfConcurrency)
		}
		return out
	}
	volWorkers := min(len(uncached), 4)
	dirWorkers := max(dfConcurrency/volWorkers, 2)
	jobs := make(chan int, len(uncached))
	for _, i := range uncached {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range volWorkers {
		wg.Go(func() {
			for i := range jobs {
				measure(i, dirWorkers)
			}
		})
	}
	wg.Wait()
	return out
}

// treeDiskBytes is the disk the files below dir take, as du counts it: the
// blocks each file holds, a file with several links once. Unreadable entries
// are skipped.
func treeDiskBytes(dir string) int64 {
	return treeDiskBytesWorkers(dir, dfConcurrency)
}

func treeDiskBytesWorkers(dir string, workers int) int64 {
	var rootSt unix.Stat_t
	if unix.Lstat(dir, &rootSt) != nil {
		return 0
	}
	rootType := rootSt.Mode & unix.S_IFMT
	if rootType != unix.S_IFDIR {
		if rootType == unix.S_IFLNK {
			return 0
		}
		return rootSt.Blocks * 512
	}
	type inode struct{ dev, ino uint64 }
	var (
		total  atomic.Int64
		seenMu sync.Mutex
		seen   map[inode]struct{}
	)
	checkHardlink := func(dev, ino uint64) bool {
		key := inode{dev, ino}
		seenMu.Lock()
		if seen == nil {
			seen = map[inode]struct{}{}
		}
		if _, dup := seen[key]; dup {
			seenMu.Unlock()
			return true
		}
		seen[key] = struct{}{}
		seenMu.Unlock()
		return false
	}

	// Unsorted getdents64 + dirfd-relative openatRaw/fstatatRaw walk with
	// adaptive work-stealing: workers walk subtrees depth-first via openatRaw
	// (zero path string copies, zero unix.BytePtrFromString allocations) and
	// only materialize a subdirectory path onto the shared queue when another
	// worker is idle (waiting > 0) or the FD depth cap is reached.
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	var (
		qMu     sync.Mutex
		qCond   = sync.NewCond(&qMu)
		queue   = []string{dir}
		active  int
		waiting atomic.Int32
	)
	enqueuePath := func(p string) {
		qMu.Lock()
		queue = append(queue, p)
		qCond.Signal()
		qMu.Unlock()
	}

	if workers < 1 {
		workers = 1
	}
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			var (
				bufs       dirBufStack
				segs       [maxDirWalkFDDepth][]byte
				localTotal int64
			)
			defer func() {
				bufs.release()
				if localTotal > 0 {
					total.Add(localTotal)
				}
			}()
			var walkFD func(fd int, baseDir string, fdDepth int)
			walkFD = func(fd int, baseDir string, fdDepth int) {
				defer unix.Close(fd)
				var st unix.Stat_t
				buf := bufs.at(fdDepth)
				forEachDirent(fd, buf, func(name, nameNul []byte, dType uint8) {
					switch dType {
					case unix.DT_LNK:
						return
					case unix.DT_DIR:
						if workers > 1 && waiting.Load() > 0 {
							enqueuePath(joinPathSegs(baseDir, segs[:fdDepth], name))
							return
						}
						if fdDepth+1 < maxDirWalkFDDepth {
							cfd, errno := openatRaw(fd, nameNul, dirFlags)
							if errno == 0 {
								segs[fdDepth] = name
								walkFD(cfd, baseDir, fdDepth+1)
								return
							}
							if errno != unix.EMFILE && errno != unix.ENFILE {
								return
							}
						}
						enqueuePath(joinPathSegs(baseDir, segs[:fdDepth], name))
						return
					}
					if fstatatRaw(fd, nameNul, &st, unix.AT_SYMLINK_NOFOLLOW) != 0 {
						return
					}
					typ := st.Mode & unix.S_IFMT
					if typ == unix.S_IFLNK {
						return
					}
					if typ == unix.S_IFDIR {
						if workers > 1 && waiting.Load() > 0 {
							enqueuePath(joinPathSegs(baseDir, segs[:fdDepth], name))
							return
						}
						if fdDepth+1 < maxDirWalkFDDepth {
							cfd, errno := openatRaw(fd, nameNul, dirFlags)
							if errno == 0 {
								segs[fdDepth] = name
								walkFD(cfd, baseDir, fdDepth+1)
								return
							}
							if errno != unix.EMFILE && errno != unix.ENFILE {
								return
							}
						}
						enqueuePath(joinPathSegs(baseDir, segs[:fdDepth], name))
						return
					}
					if st.Nlink > 1 && checkHardlink(uint64(st.Dev), st.Ino) {
						return
					}
					localTotal += st.Blocks * 512
				})
			}

			for {
				qMu.Lock()
				for len(queue) == 0 && active > 0 {
					waiting.Add(1)
					qCond.Wait()
					waiting.Add(-1)
				}
				if len(queue) == 0 {
					qMu.Unlock()
					return
				}
				n := len(queue) - 1
				cur := queue[n]
				queue = queue[:n]
				active++
				qMu.Unlock()

				if fd, err := unix.Open(cur, dirFlags, 0); err == nil {
					walkFD(fd, cur, 0)
				}

				qMu.Lock()
				active--
				if len(queue) == 0 && active == 0 {
					qCond.Broadcast()
				}
				qMu.Unlock()
			}
		})
	}
	wg.Wait()
	return total.Load()
}

const (
	buildCacheUsageActiveTTL = 15 * time.Second
	buildCacheUsageIdleTTL   = 5 * time.Minute
)

type buildCacheFlight struct {
	done    chan struct{}
	records []dockerBuildCacheRecord
	err     error
}

// buildCacheUsageCache memoizes BuildKit DiskUsage records for a short TTL
// with singleflight deduplication, invalidated immediately whenever
// buildCacheUsageGen advances (build solve, cache prune, or buildkitd exit).
type buildCacheUsageCache struct {
	mu      sync.Mutex
	gen     uint64
	at      time.Time
	records []dockerBuildCacheRecord
	flight  *buildCacheFlight
}

func cloneBuildCacheRecords(src []dockerBuildCacheRecord) []dockerBuildCacheRecord {
	if len(src) == 0 {
		return []dockerBuildCacheRecord{}
	}
	out := make([]dockerBuildCacheRecord, len(src))
	copy(out, src)
	return out
}

// buildCacheDiskUsage is BuildKit's record list. A bundle without BuildKit
// has no build cache. BuildKit that is not running is started for the
// report only when its root holds state (it has built before); a machine
// that never built reports an empty cache without starting it.
func (s *dockerEngine) buildCacheDiskUsage(ctx context.Context) ([]dockerBuildCacheRecord, error) {
	if s.buildkitSocket == "" {
		return []dockerBuildCacheRecord{}, nil
	}
	if !sharedBuildkit.running() {
		entries, err := os.ReadDir(buildkitRoot)
		if errors.Is(err, os.ErrNotExist) || err == nil && len(entries) == 0 {
			return []dockerBuildCacheRecord{}, nil
		}
	}
	gen := buildCacheUsageGen.Load()
	now := time.Now()
	ttl := buildCacheUsageIdleTTL
	if activeBuildClients.Load() > 0 {
		ttl = buildCacheUsageActiveTTL
	}
	s.buildCacheUsage.mu.Lock()
	if s.buildCacheUsage.records != nil && s.buildCacheUsage.gen == gen && now.Sub(s.buildCacheUsage.at) < ttl {
		cached := cloneBuildCacheRecords(s.buildCacheUsage.records)
		s.buildCacheUsage.mu.Unlock()
		return cached, nil
	}
	if f := s.buildCacheUsage.flight; f != nil {
		s.buildCacheUsage.mu.Unlock()
		select {
		case <-f.done:
			if f.err != nil {
				return nil, f.err
			}
			return cloneBuildCacheRecords(f.records), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &buildCacheFlight{done: make(chan struct{})}
	s.buildCacheUsage.flight = f
	s.buildCacheUsage.mu.Unlock()

	du, err := buildkitDiskUsage(ctx)
	var records []dockerBuildCacheRecord
	var apiErr error
	if err != nil {
		apiErr = fail(http.StatusServiceUnavailable, "BuildKit cache usage is unavailable: "+err.Error())
	} else {
		records = make([]dockerBuildCacheRecord, 0, len(du))
		for _, r := range du {
			record := dockerBuildCacheRecord{ID: r.GetID(), Parents: r.GetParents(), Type: r.GetRecordType(),
				Description: r.GetDescription(), InUse: r.GetInUse(), Shared: r.GetShared(), Size: r.GetSize(),
				UsageCount: r.GetUsageCount()}
			if record.Parents == nil && r.GetParent() != "" {
				record.Parents = []string{r.GetParent()}
			}
			if t := r.GetCreatedAt(); t != nil {
				record.CreatedAt = t.AsTime()
			}
			if t := r.GetLastUsedAt(); t != nil {
				used := t.AsTime()
				record.LastUsedAt = &used
			}
			records = append(records, record)
		}
	}

	s.buildCacheUsage.mu.Lock()
	if apiErr == nil && buildCacheUsageGen.Load() == gen {
		s.buildCacheUsage.gen = gen
		s.buildCacheUsage.at = time.Now()
		s.buildCacheUsage.records = records
	}
	f.records = records
	f.err = apiErr
	close(f.done)
	if s.buildCacheUsage.flight == f {
		s.buildCacheUsage.flight = nil
	}
	s.buildCacheUsage.mu.Unlock()

	if apiErr != nil {
		return nil, apiErr
	}
	return cloneBuildCacheRecords(records), nil
}

// buildkitDiskUsage asks buildkitd (started if it is not running) for its
// cache records over a persistent gRPC client; a variable so tests can stand
// in for BuildKit.
var buildkitDiskUsage = func(ctx context.Context) ([]*control.UsageRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for attempt := range 2 {
		client, cc, err := sharedBuildkit.controlClient(ctx)
		if err != nil {
			return nil, err
		}
		du, err := client.DiskUsage(ctx, &control.DiskUsageRequest{})
		if err == nil {
			return du.GetRecord(), nil
		}
		sharedBuildkit.resetControlClient(cc)
		if attempt == 1 || ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, errors.New("BuildKit disk usage failed")
}
