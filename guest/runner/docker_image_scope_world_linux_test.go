package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// imageWorld is a containerd image store and CRI's index over it, as the
// engine meets them: every record (a tag, a repo@digest, CRI's config-ID
// record) targets a manifest, a manifest runs one image (its config ID), and
// CRI names an image by every record that targets it. A registry publishes
// manifests by tag; CRI's pull and the transfer service's pull store what it
// publishes. Records are kept in a map, as containerd keeps them by name.
type imageWorld struct {
	t        *testing.T
	mu       sync.Mutex
	records  map[string]*images.Image
	configOf map[string]string            // manifest digest -> image (config) ID
	registry map[string]*types.Descriptor // what a registry publishes: tag -> manifest
	pulls    []string
	writes   []string // record names created or updated, in order
}

func newImageWorld(t *testing.T) *imageWorld {
	return &imageWorld{t: t, records: map[string]*images.Image{}, configOf: map[string]string{}, registry: map[string]*types.Descriptor{}}
}

// image makes a manifest of its own for name ("golang:1 from the registry",
// "evil") and returns it with the image ID it runs.
func (w *imageWorld) image(name string) (*types.Descriptor, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	sum := sha256.Sum256([]byte("manifest " + name))
	id := sha256.Sum256([]byte("config " + name))
	desc := &types.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: "sha256:" + hex.EncodeToString(sum[:]), Size: 512}
	w.configOf[desc.Digest] = "sha256:" + hex.EncodeToString(id[:])
	return desc, w.configOf[desc.Digest]
}

// publish makes the registry serve a new image under tag and returns its ID.
func (w *imageWorld) publish(tag, what string) string {
	desc, id := w.image(what)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.registry[worldName(w.t, tag)] = desc
	return id
}

// put stores a record as a build or load would: BuildKit's exporter and
// ctr's import write no CRI label, so CRI indexes it (storeLocked).
func (w *imageWorld) put(name string, desc *types.Descriptor) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.storeLocked(&images.Image{Name: worldName(w.t, name), Target: proto.Clone(desc).(*types.Descriptor)})
}

// storeLocked writes a record and does what CRI does when containerd's event
// for it arrives (containerd v2.4 CRIImageService.UpdateImage): a record that
// does not yet carry CRI's managed label gets its image's config-ID record
// (created, or moved to this record's target), and then the label. A record
// written with the label already on it (a docker tag of an image CRI has
// indexed, or CRI's own pull, which writes the config-ID record itself) gets
// neither: CRI only indexes it, so its image has a config-ID record only if
// something else made one.
func (w *imageWorld) storeLocked(img *images.Image) {
	if img.GetLabels()[criManagedImage] != "managed" {
		if id := w.configOf[img.GetTarget().GetDigest()]; id != "" && !fullDockerImageID(img.GetName()) {
			if have := w.records[id]; have == nil || have.GetTarget().GetDigest() != img.GetTarget().GetDigest() {
				w.records[id] = &images.Image{Name: id, Target: proto.Clone(img.Target).(*types.Descriptor), Labels: map[string]string{criManagedImage: "managed"}}
			}
		}
		labels := maps.Clone(img.GetLabels())
		if labels == nil {
			labels = map[string]string{}
		}
		labels[criManagedImage] = "managed"
		img.Labels = labels
	}
	// containerd dates every write of a record itself.
	img.UpdatedAt = timestamppb.New(osDiskGCNow())
	w.records[img.Name] = img
	w.writes = append(w.writes, img.Name)
}

// criIDRecordLocked is the config-ID record CRI's own pull writes beside the
// tag and digest records (createOrUpdateImageReference of the image ID).
func (w *imageWorld) criIDRecordLocked(desc *types.Descriptor) {
	if id := w.configOf[desc.GetDigest()]; id != "" {
		w.records[id] = &images.Image{Name: id, Target: proto.Clone(desc).(*types.Descriptor), Labels: map[string]string{criManagedImage: "managed"}}
	}
}

func worldName(t *testing.T, raw string) string {
	t.Helper()
	if fullDockerImageID(raw) {
		return raw
	}
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		t.Fatalf("name %q: %v", raw, err)
	}
	if _, digested := named.(reference.Digested); digested {
		return named.String()
	}
	return reference.TagNameOnly(named).String()
}

// resolve is the image ID a record name runs, "" for none.
func (w *imageWorld) resolve(name string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r := w.records[name]; r != nil {
		return w.configOf[r.GetTarget().GetDigest()]
	}
	return ""
}

func (w *imageWorld) shared(t *testing.T, tag string) string { return w.resolve(worldName(t, tag)) }

// The containerd image service.

func (w *imageWorld) Create(_ context.Context, req *images.CreateImageRequest, _ ...grpc.CallOption) (*images.CreateImageResponse, error) {
	if err := containerdImageRefusal(req.GetImage()); err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	img := proto.Clone(req.GetImage()).(*images.Image)
	if w.records[img.Name] != nil {
		return nil, status.Error(codes.AlreadyExists, "image "+img.Name+" already exists")
	}
	w.storeLocked(img)
	return &images.CreateImageResponse{Image: img}, nil
}

func (w *imageWorld) Update(_ context.Context, req *images.UpdateImageRequest, _ ...grpc.CallOption) (*images.UpdateImageResponse, error) {
	if err := containerdImageRefusal(req.GetImage()); err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	in := req.GetImage()
	have := w.records[in.GetName()]
	if have == nil {
		return nil, status.Error(codes.NotFound, "image "+in.GetName()+" not found")
	}
	out := proto.Clone(have).(*images.Image)
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		out = proto.Clone(in).(*images.Image)
	}
	for _, p := range paths {
		switch {
		case p == "target":
			out.Target = proto.Clone(in.GetTarget()).(*types.Descriptor)
		case p == "labels":
			out.Labels = maps.Clone(in.GetLabels())
		case strings.HasPrefix(p, "labels."):
			key := strings.TrimPrefix(p, "labels.")
			if out.Labels == nil {
				out.Labels = map[string]string{}
			}
			if v, ok := in.GetLabels()[key]; ok {
				out.Labels[key] = v
			} else {
				delete(out.Labels, key)
			}
		}
	}
	w.storeLocked(out)
	return &images.UpdateImageResponse{Image: out}, nil
}

func (w *imageWorld) Get(_ context.Context, req *images.GetImageRequest, _ ...grpc.CallOption) (*images.GetImageResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r := w.records[req.GetName()]; r != nil {
		return &images.GetImageResponse{Image: proto.Clone(r).(*images.Image)}, nil
	}
	return nil, status.Error(codes.NotFound, "image "+req.GetName()+" not found")
}

func (w *imageWorld) List(_ context.Context, req *images.ListImagesRequest, _ ...grpc.CallOption) (*images.ListImagesResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := &images.ListImagesResponse{}
	names := slices.Sorted(maps.Keys(w.records))
	for _, name := range names {
		r := w.records[name]
		if matchesWorldFilters(r, req.GetFilters()) {
			out.Images = append(out.Images, proto.Clone(r).(*images.Image))
		}
	}
	return out, nil
}

// matchesWorldFilters knows the filters the engine sends: target.digest==,
// name~= (a regular expression, as containerd matches it: an image ID
// prefix's lookup) and labels."k" (present) or labels."k"=="v". Filters are
// alternatives.
func matchesWorldFilters(r *images.Image, filters []string) bool {
	if len(filters) == 0 {
		return true
	}
	for _, f := range filters {
		switch {
		case strings.HasPrefix(f, "name~="):
			if v, err := strconv.Unquote(strings.TrimPrefix(f, "name~=")); err == nil && regexp.MustCompile(v).MatchString(r.GetName()) {
				return true
			}
		case strings.HasPrefix(f, "target.digest=="):
			if v, err := strconv.Unquote(strings.TrimPrefix(f, "target.digest==")); err == nil && r.GetTarget().GetDigest() == v {
				return true
			}
		case strings.HasPrefix(f, "labels."):
			key, value, hasValue := strings.Cut(strings.TrimPrefix(f, "labels."), "==")
			k, err := strconv.Unquote(key)
			if err != nil {
				continue
			}
			have, ok := r.GetLabels()[k]
			if v, err := strconv.Unquote(value); ok && (!hasValue || err == nil && have == v) {
				return true
			}
		}
	}
	return false
}

func (w *imageWorld) Delete(_ context.Context, req *images.DeleteImageRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	r := w.records[req.GetName()]
	if r == nil || req.GetTarget() != nil && req.GetTarget().GetDigest() != r.GetTarget().GetDigest() {
		return nil, status.Error(codes.NotFound, "image "+req.GetName()+" not found")
	}
	delete(w.records, req.GetName())
	return &emptypb.Empty{}, nil
}

// CRI's image service, over the records.

type worldCRI struct {
	cri.ImageServiceClient
	w *imageWorld
}

func (c worldCRI) imageLocked(id string) *cri.Image {
	w := c.w
	img := &cri.Image{Id: id, Size: 1 << 20}
	for _, name := range slices.Sorted(maps.Keys(w.records)) {
		r := w.records[name]
		if w.configOf[r.GetTarget().GetDigest()] != id || fullDockerImageID(name) {
			continue
		}
		named, err := reference.ParseNormalizedNamed(name)
		if err != nil {
			continue
		}
		if _, digested := named.(reference.Digested); digested {
			img.RepoDigests = append(img.RepoDigests, name)
			continue
		}
		img.RepoTags = append(img.RepoTags, name)
		if d := named.Name() + "@" + r.GetTarget().GetDigest(); !slices.Contains(img.RepoDigests, d) {
			img.RepoDigests = append(img.RepoDigests, d)
		}
	}
	return img
}

func (c worldCRI) ImageStatus(_ context.Context, req *cri.ImageStatusRequest, _ ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	w := c.w
	w.mu.Lock()
	defer w.mu.Unlock()
	ref := req.GetImage().GetImage()
	id := ""
	if fullDockerImageID(ref) {
		// CRI's index knows an image by its ID while a record names it.
		for _, r := range w.records {
			if w.configOf[r.GetTarget().GetDigest()] == ref {
				id = ref
			}
		}
	} else if named, err := reference.ParseNormalizedNamed(ref); err == nil {
		key := named.String()
		if _, digested := named.(reference.Digested); !digested {
			key = reference.TagNameOnly(named).String()
		}
		if r := w.records[key]; r != nil {
			id = w.configOf[r.GetTarget().GetDigest()]
		}
	}
	if id == "" {
		return &cri.ImageStatusResponse{}, nil
	}
	// The image's snapshot parent (its chain ID), as CRI's verbose info has it.
	chain := sha256.Sum256([]byte("chain " + id))
	return &cri.ImageStatusResponse{Image: c.imageLocked(id), Info: map[string]string{
		"info": `{"chainID":"sha256:` + hex.EncodeToString(chain[:]) + `","imageSpec":{"os":"linux","architecture":"arm64"}}`}}, nil
}

func (c worldCRI) ListImages(context.Context, *cri.ListImagesRequest, ...grpc.CallOption) (*cri.ListImagesResponse, error) {
	w := c.w
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := map[string]bool{}
	for _, r := range w.records {
		if id := w.configOf[r.GetTarget().GetDigest()]; id != "" {
			ids[id] = true
		}
	}
	out := &cri.ListImagesResponse{}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		out.Images = append(out.Images, c.imageLocked(id))
	}
	return out, nil
}

// PullImage is CRI's pull: the registry's manifest for the tag, stored under
// the tag and its repo@digest, and the image's config-ID record.
func (c worldCRI) PullImage(_ context.Context, req *cri.PullImageRequest, _ ...grpc.CallOption) (*cri.PullImageResponse, error) {
	w := c.w
	w.mu.Lock()
	defer w.mu.Unlock()
	ref := req.GetImage().GetImage()
	w.pulls = append(w.pulls, "cri "+ref)
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	labels := map[string]string{criManagedImage: "managed"}
	if digested, ok := named.(reference.Digested); ok {
		// By digest: whatever the registry has with that digest, under
		// repo@digest only.
		for _, desc := range w.registry {
			if desc.Digest == digested.Digest().String() {
				w.criIDRecordLocked(desc)
				w.storeLocked(&images.Image{Name: named.String(), Target: proto.Clone(desc).(*types.Descriptor), Labels: labels})
				return &cri.PullImageResponse{ImageRef: w.configOf[desc.Digest]}, nil
			}
		}
		return nil, status.Error(codes.NotFound, "registry: "+named.String()+" not found")
	}
	tag := reference.TagNameOnly(named).String()
	desc := w.registry[tag]
	if desc == nil {
		return nil, status.Error(codes.NotFound, "registry: "+tag+" not found")
	}
	w.criIDRecordLocked(desc)
	w.storeLocked(&images.Image{Name: tag, Target: proto.Clone(desc).(*types.Descriptor), Labels: maps.Clone(labels)})
	w.storeLocked(&images.Image{Name: named.Name() + "@" + desc.Digest, Target: proto.Clone(desc).(*types.Descriptor), Labels: labels})
	return &cri.PullImageResponse{ImageRef: w.configOf[desc.Digest]}, nil
}

// worldRegistry resolves a tag as the registry publishes it now.
type worldRegistry struct{ w *imageWorld }

func (r worldRegistry) resolve(_ context.Context, ref string, _ *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error) {
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	r.w.pulls = append(r.w.pulls, "resolve "+ref)
	desc := r.w.registry[ref]
	if desc == nil {
		return ocispec.Descriptor{}, nil, status.Error(codes.NotFound, "registry: "+ref+" not found")
	}
	root := ocispec.Descriptor{MediaType: desc.MediaType, Digest: digest.Digest(desc.Digest), Size: desc.Size}
	// The manifest names a config of this engine's platform.
	return root, func(_ context.Context, d ocispec.Descriptor) ([]byte, error) {
		if d.Digest == root.Digest {
			return []byte(`{"schemaVersion":2,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":2}}`), nil
		}
		return []byte(`{"os":"linux","architecture":"arm64"}`), nil
	}, nil
}

// worldPuller is the transfer service's pull: what source names at the
// registry, stored under name.
type worldPuller struct{ w *imageWorld }

func (p worldPuller) pullPlatform(_ context.Context, source, name string, platform ocispec.Platform, _ *cri.AuthConfig, labels map[string]string) error {
	w := p.w
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pulls = append(w.pulls, fmt.Sprintf("transfer %s as %s for %s/%s", source, name, platform.OS, platform.Architecture))
	desc := w.registry[source]
	if _, by, ok := strings.Cut(source, "@"); ok {
		for _, published := range w.registry {
			if published.Digest == by {
				desc = published
			}
		}
	}
	if desc == nil {
		return status.Error(codes.NotFound, "registry: "+source+" not found")
	}
	// The transfer service stores the record with exactly the labels it was
	// given (an existing record's are replaced); CRI then indexes it.
	w.storeLocked(&images.Image{Name: name, Target: proto.Clone(desc).(*types.Descriptor), Labels: maps.Clone(labels)})
	return nil
}

// scopeEngine is an engine over w under policy (cache-policy.json).
func scopeEngine(t *testing.T, w *imageWorld, policy string) *dockerEngine {
	t.Helper()
	s := engineForPolicy(t, policy)
	s.node = node{images: worldCRI{w: w}, imageStore: w, registry: worldRegistry{w}, platformPull: worldPuller{w}}
	old := imageSync
	t.Cleanup(func() { imageSync = old })
	imageSync = newImageSyncer(func() error { return nil })
	oldKey := imageScopeSecretPath
	imageScopeSecretPath = t.TempDir() + "/image-scope.key"
	t.Cleanup(func() { imageScopeSecretPath = oldKey })
	return s
}

const familyNamesPolicy = `{"imageNames":"family","dockerSocket":"any"}`

// onSocket is a request context on owner's delegated socket; onHeader one
// on the machine's socket with X-Micropod-Family: name; the machine's own
// socket has none.
func onSocket(owner string) context.Context { return withViewer(context.Background(), owner) }
func onHeader(name string) context.Context {
	return withRequestFamily(context.Background(), name)
}
