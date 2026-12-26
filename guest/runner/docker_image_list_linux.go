package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// dockerImageListFilters is what GET /images/json filters on, as Docker:
// label predicates, dangling (no tag names the image), reference patterns
// (matched against the image's familiar tags and digests), and before and
// since (images created before or after the one named).
type dockerImageListFilters struct {
	labels        []string
	dangling      *bool
	references    []string
	before, since []string
}

func parseDockerImageListFilters(raw string) (dockerImageListFilters, error) {
	var f dockerImageListFilters
	if raw == "" {
		return f, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return f, fail(http.StatusBadRequest, "invalid image list filters")
	}
	other := map[string]json.RawMessage{}
	for key, value := range fields {
		switch key {
		case "label":
		case "dangling", "reference", "before", "since":
			other[key] = value
		default:
			return f, fail(http.StatusBadRequest, "unsupported image list filter: "+key)
		}
	}
	labels, err := dockerImageLabelFilters(fields["label"])
	if err != nil {
		return f, err
	}
	f.labels = labels
	if len(other) == 0 {
		return f, nil
	}
	b, _ := json.Marshal(other)
	values, err := dockerFilterValues(string(b), nil, []string{"dangling", "reference", "before", "since"})
	if err != nil {
		return f, fail(http.StatusBadRequest, "invalid image list filter values")
	}
	for _, v := range values["dangling"] {
		d, err := strconv.ParseBool(v)
		if err != nil {
			return f, fail(http.StatusBadRequest, "invalid dangling filter "+strconv.Quote(v))
		}
		f.dangling = &d
	}
	for _, pattern := range values["reference"] {
		if _, err := path.Match(pattern, ""); err != nil {
			return f, fail(http.StatusBadRequest, "invalid reference filter "+strconv.Quote(pattern))
		}
	}
	f.references, f.before, f.since = values["reference"], values["before"], values["since"]
	return f, nil
}

// danglingImage reports whether no name was given to an image: no tag names
// it, and no pull named it by repo:tag@digest (pulledAs). Docker counts a
// digest-only image as dangling; one a client pulled by tag and digest (a
// pinned warm image) it named, and a prune of dangling images keeps it.
func danglingImage(image *cri.Image, pulledAs []string) bool {
	return len(image.GetRepoTags()) == 0 && len(pulledAs) == 0
}

// keepsRow reports whether an image passes dangling and reference.
func (f dockerImageListFilters) keepsRow(image *cri.Image, pulledAs []string) bool {
	if f.dangling != nil && *f.dangling != danglingImage(image, pulledAs) {
		return false
	}
	if len(f.references) == 0 {
		return true
	}
	for _, name := range append(append(slices.Clone(image.GetRepoTags()), pulledAs...), image.GetRepoDigests()...) {
		ref, err := reference.ParseNormalizedNamed(name)
		if err != nil {
			continue
		}
		refs := []reference.Named{ref}
		if tagged, ok := ref.(reference.NamedTagged); ok {
			if _, digested := ref.(reference.Digested); digested {
				// A repo:tag@digest it was pulled as matches as repo:tag too.
				if bare, err := reference.WithTag(reference.TrimNamed(ref), tagged.Tag()); err == nil {
					refs = append(refs, bare)
				}
			}
		}
		for _, pattern := range f.references {
			for _, r := range refs {
				if ok, _ := reference.FamiliarMatch(pattern, r); ok {
					return true
				}
			}
		}
	}
	return false
}

// createdBounds resolves before and since to creation times (Unix seconds)
// by the images they name in rows: an ID, an ID prefix of 12 or more, or a
// tag.
func (f dockerImageListFilters) createdBounds(rows []*cri.Image, configs map[string]dockerImageConfig) (before, since int64, err error) {
	find := func(name string) (int64, error) {
		tag, _ := namedImageTag(name)
		short := strings.TrimPrefix(name, "sha256:")
		for _, row := range rows {
			id := strings.TrimPrefix(row.GetId(), "sha256:")
			if id == short || len(short) >= 12 && strings.HasPrefix(id, short) || tag != nil && slices.ContainsFunc(row.GetRepoTags(), func(t string) bool {
				listed, err := namedImageTag(t)
				return err == nil && listed.String() == tag.String()
			}) {
				return configs[row.GetId()].created, nil
			}
		}
		return 0, fail(http.StatusNotFound, "No such image: "+name)
	}
	before, since = math.MaxInt64, math.MinInt64
	for _, name := range f.before {
		t, err := find(name)
		if err != nil {
			return 0, 0, err
		}
		before = min(before, t)
	}
	for _, name := range f.since {
		t, err := find(name)
		if err != nil {
			return 0, 0, err
		}
		since = max(since, t)
	}
	return before, since, nil
}

func dockerImageLabelFilters(wire json.RawMessage) ([]string, error) {
	if wire == nil {
		return nil, nil
	}
	var predicates []string
	var array []*string
	if json.Unmarshal(wire, &array) == nil {
		for _, value := range array {
			if value == nil {
				return nil, fail(http.StatusBadRequest, "invalid image label filter values")
			}
			predicates = append(predicates, *value)
		}
	} else {
		var set map[string]*bool
		if json.Unmarshal(wire, &set) != nil {
			return nil, fail(http.StatusBadRequest, "invalid image label filter values")
		}
		for value, enabled := range set {
			if enabled == nil {
				return nil, fail(http.StatusBadRequest, "invalid image label filter values")
			}
			// Docker's label filter treats all keys in this object as predicates.
			predicates = append(predicates, value)
		}
	}
	for _, predicate := range predicates {
		key, value, _ := strings.Cut(predicate, "=")
		if strings.HasSuffix(key, "!") {
			return nil, fail(http.StatusBadRequest, "negative image label filters are unsupported")
		}
		// Containerd limits the combined key and value to 4 KiB.
		if len(key)+len(value) > 4096 {
			return nil, fail(http.StatusBadRequest, "image label key and value exceed 4096 bytes")
		}
	}
	return predicates, nil
}

type dockerImageLabelResult struct {
	labels  map[string]string
	present bool
	// config is what the same read says of the image's creation and layers.
	config dockerImageConfig
}

// dockerImageConfigSpec is the part of CRI's verbose image status (the
// image's OCI config, as `docker image inspect` decodes it) that listings use.
type dockerImageConfigSpec struct {
	ImageSpec *struct {
		Created *time.Time `json:"created"`
		Config  *struct {
			Labels       map[string]string
			Entrypoint   []string
			Cmd          []string
			Env          []string
			ExposedPorts map[string]struct{}
			Volumes      map[string]struct{}
		}
		RootFS       ocispec.RootFS `json:"rootfs"`
		OS           string         `json:"os"`
		Architecture string         `json:"architecture"`
		Variant      string         `json:"variant"`
	} `json:"imageSpec"`
}

func (spec dockerImageConfigSpec) config() dockerImageConfig {
	var c dockerImageConfig
	if spec.ImageSpec == nil {
		return c
	}
	if created := spec.ImageSpec.Created; created != nil && !created.IsZero() && created.Unix() > 0 {
		c.created = created.Unix()
	}
	for _, chain := range identity.ChainIDs(slices.Clone(spec.ImageSpec.RootFS.DiffIDs)) {
		c.chains = append(c.chains, chain.String())
	}
	if spec.ImageSpec.Config != nil {
		c.hasConfig = true
		if len(spec.ImageSpec.Config.Labels) > 0 {
			c.labels = maps.Clone(spec.ImageSpec.Config.Labels)
		}
		if len(spec.ImageSpec.Config.Entrypoint) > 0 {
			c.entrypoint = slices.Clone(spec.ImageSpec.Config.Entrypoint)
		}
		if len(spec.ImageSpec.Config.Cmd) > 0 {
			c.cmd = slices.Clone(spec.ImageSpec.Config.Cmd)
		}
		if len(spec.ImageSpec.Config.Env) > 0 {
			c.env = slices.Clone(spec.ImageSpec.Config.Env)
		}
	}
	if spec.ImageSpec.Architecture != "" {
		os := spec.ImageSpec.OS
		if os == "" {
			os = "linux"
		}
		c.platform = platforms.Normalize(ocispec.Platform{OS: os, Architecture: spec.ImageSpec.Architecture, Variant: spec.ImageSpec.Variant})
	}
	return c
}

func (n node) dockerImageListLabels(ctx context.Context, id string) (dockerImageLabelResult, error) {
	if !fullDockerImageID(id) {
		return dockerImageLabelResult{}, fail(http.StatusConflict, "image label lookup requires a full config ID")
	}
	status, err := n.dockerConfigImageStatus(ctx, id, true)
	if err != nil || status.GetImage() == nil {
		return dockerImageLabelResult{}, err
	}
	var details dockerImageConfigSpec
	if json.Unmarshal([]byte(status.GetInfo()["info"]), &details) != nil ||
		details.ImageSpec == nil {
		return dockerImageLabelResult{}, fail(http.StatusServiceUnavailable, "runtime image labels could not be verified")
	}
	result := dockerImageLabelResult{present: true, config: details.config()}
	if details.ImageSpec.Config != nil {
		result.labels = details.ImageSpec.Config.Labels
	}
	return result, nil
}

// dockerImageConfig is what an image's config says of its creation time and
// layers. An image ID is the digest of that config, so neither ever changes
// for an ID.
type dockerImageConfig struct {
	created    int64             // Unix seconds; 0 when the config records no time
	chains     []string          // the layers' chain IDs (their snapshot keys), base first
	labels     map[string]string // image config labels (cached alongside created & platform)
	hasConfig  bool              // whether ImageSpec.Config was decoded
	entrypoint []string          // image OCI Config.Entrypoint
	cmd        []string          // image OCI Config.Cmd
	env        []string          // image OCI Config.Env
	// platform is the config's; zero when it names none.
	platform ocispec.Platform
	// Only a create populates these additional, immutable image defaults.
	create *dockerImageCreateExtras
}

// setPlatform reports the config's platform in a listing row, as `docker
// image inspect` does; a row whose config was not read keeps linux/arm64.
func (c dockerImageConfig) setPlatform(row map[string]any) {
	if c.platform.Architecture == "" {
		return
	}
	row["Os"], row["Architecture"] = c.platform.OS, c.platform.Architecture
	if c.platform.Variant != "" {
		row["Variant"] = c.platform.Variant
	}
}

const maxImageConfigCache = 4096

// dockerImageConfigCache keeps dockerImageConfig per image ID in a lock-free
// sync.Map, so a listing reads only the configs of images it has not seen
// before (one verbose CRI status each) and the steady state costs no runtime
// call or mutex acquisition per image.
type dockerImageConfigCache struct {
	count   atomic.Int32
	configs sync.Map // string -> dockerImageConfig
}

func (c *dockerImageConfigCache) store(id string, config dockerImageConfig) {
	if c.count.Load() >= maxImageConfigCache {
		c.configs.Clear()
		c.count.Store(0)
	}
	if _, existed := c.configs.Swap(id, config); !existed {
		c.count.Add(1)
	}
}

// dockerImageConfigs returns the config facts of every image in ids, reading
// the ones not yet known concurrently, and forgets IDs no longer listed (ids
// is a whole machine listing). An image whose config cannot be read now is
// left out, not remembered: the next listing tries again.
func (s *dockerEngine) dockerImageConfigs(ctx context.Context, ids []string) map[string]dockerImageConfig {
	return s.dockerImageConfigsWithPrune(ctx, ids, true)
}

// dockerImageConfigsWithPrune is dockerImageConfigs where pruneUnlisted
// controls whether cached IDs absent from ids are evicted. Filtered or
// family-scoped listings pass pruneUnlisted=false so they never thrash
// immutable sha256 config entries for the rest of the machine's images.
func (s *dockerEngine) dockerImageConfigsWithPrune(ctx context.Context, ids []string, pruneUnlisted bool) map[string]dockerImageConfig {
	out := make(map[string]dockerImageConfig, len(ids))
	listed := make(map[string]bool, len(ids))
	var missing []string
	for _, id := range ids {
		if listed[id] {
			continue
		}
		listed[id] = true
		if raw, ok := s.imageConfigs.configs.Load(id); ok {
			out[id] = raw.(dockerImageConfig)
		} else {
			missing = append(missing, id)
		}
	}
	if pruneUnlisted {
		s.imageConfigs.configs.Range(func(k, _ any) bool {
			id := k.(string)
			if !listed[id] {
				if _, deleted := s.imageConfigs.configs.LoadAndDelete(id); deleted {
					s.imageConfigs.count.Add(-1)
				}
			}
			return true
		})
	}
	if len(missing) <= 1 {
		for _, id := range missing {
			if config, ok := s.readDockerImageConfig(ctx, id); ok {
				out[id] = config
			}
		}
		return out
	}
	type configResult struct {
		cfg dockerImageConfig
		ok  bool
	}
	results := make([]configResult, len(missing))
	workers := min(len(missing), dfConcurrency)
	jobs := make(chan int, len(missing))
	for i := range missing {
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
				cfg, ok := s.readDockerImageConfig(ctx, missing[i])
				results[i] = configResult{cfg: cfg, ok: ok}
			}
		})
	}
	wg.Wait()
	for i, res := range results {
		if res.ok {
			out[missing[i]] = res.cfg
		}
	}
	return out
}

// imageConfigFor is one image's config facts, remembered or read now;
// false when its config cannot be read. It forgets nothing (unlike
// dockerImageConfigs, it is not given a whole listing).
func (s *dockerEngine) imageConfigFor(ctx context.Context, id string) (dockerImageConfig, bool) {
	if raw, ok := s.imageConfigs.configs.Load(id); ok {
		return raw.(dockerImageConfig), true
	}
	return s.readDockerImageConfig(ctx, id)
}

func (s *dockerEngine) readDockerImageConfig(ctx context.Context, id string) (dockerImageConfig, bool) {
	if !fullDockerImageID(id) {
		return dockerImageConfig{}, false
	}
	status, err := s.node.dockerConfigImageStatus(ctx, id, true)
	if err != nil || status.GetImage() == nil {
		return dockerImageConfig{}, false
	}
	var details dockerImageConfigSpec
	if json.Unmarshal([]byte(status.GetInfo()["info"]), &details) != nil || details.ImageSpec == nil {
		return dockerImageConfig{}, false
	}
	config := details.config()
	s.imageConfigs.store(id, config)
	return config, true
}

func (s *dockerEngine) listDockerImages(w http.ResponseWriter, r *http.Request, summary func(*cri.Image) map[string]any) error {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return fail(http.StatusBadRequest, "invalid image list query")
	}
	filters, err := parseDockerImageListFilters(query.Get("filters"))
	if err != nil {
		return err
	}
	predicates := filters.labels

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var (
		listed      *cri.ListImagesResponse
		listErr     error
		catalogRows *images.ListImagesResponse
		catalogErr  error
	)
	if s.node.imageStore != nil {
		var wg sync.WaitGroup
		wg.Go(func() {
			listed, listErr = s.node.images.ListImages(ctx, &cri.ListImagesRequest{})
		})
		wg.Go(func() {
			catalogRows, catalogErr = s.node.imageStore.List(imageMetadataContext(ctx), &images.ListImagesRequest{})
		})
		wg.Wait()
	} else {
		listed, listErr = s.node.images.ListImages(ctx, &cri.ListImagesRequest{})
	}
	if listErr != nil {
		return listErr
	}
	var all []*cri.Image
	var pulled map[string][]string
	if len(listed.GetImages()) > 0 {
		if catalogErr != nil || catalogRows == nil {
			return fail(http.StatusServiceUnavailable, "containerd image inventory could not be verified")
		}
		all, pulled, err = s.node.visibleDockerImageNamesWithCatalog(ctx, listed.GetImages(), catalogRows)
		if err != nil {
			return err
		}
	}
	sc := s.imageScopeOf(ctx)
	// A job family sees its own names under the names it gave, and none of
	// another family's (docker_image_scope_linux.go).
	all, pulled = s.viewImageRows(ctx, sc, all, pulled, catalogRows.GetImages())
	// MicropodPulledAs (not Docker's) names the repo:tag@digest references
	// the image was pulled as (pulledTagLabel); Docker clients ignore it.
	withPulled := func(image *cri.Image, row map[string]any) map[string]any {
		if names := pulled[image.GetId()]; len(names) != 0 {
			row["MicropodPulledAs"] = names
		}
		return row
	}
	rows := make([]*cri.Image, 0, len(all))
	for _, image := range all {
		if filters.keepsRow(image, pulled[image.GetId()]) {
			rows = append(rows, image)
		}
	}
	created := func(int64) bool { return true }
	if len(filters.before)+len(filters.since) != 0 {
		ids := make([]string, 0, len(all))
		for _, image := range all {
			ids = append(ids, image.GetId())
		}
		before, since, err := filters.createdBounds(all, s.dockerImageConfigsWithPrune(ctx, ids, !sc.family()))
		if err != nil {
			return err
		}
		created = func(t int64) bool { return t < before && t > since }
	}
	list := make([]map[string]any, 0, len(rows))
	if len(predicates) == 0 {
		// Created is the config's time, as Docker reports it: what an
		// age-based groom (`docker image prune --filter until=…`, a
		// runner's own sweep) sorts by. 0 when the config records none.
		ids := make([]string, 0, len(rows))
		for _, image := range rows {
			ids = append(ids, image.GetId())
		}
		pruneUnlisted := !sc.family() && len(rows) == len(all)
		configs := s.dockerImageConfigsWithPrune(ctx, ids, pruneUnlisted)
		for _, image := range rows {
			if !created(configs[image.GetId()].created) {
				continue
			}
			row := withPulled(image, summary(image))
			cfg := configs[image.GetId()]
			row["Created"] = cfg.created
			if cfg.labels != nil {
				row["Labels"] = cfg.labels
			} else {
				row["Labels"] = map[string]string{}
			}
			cfg.setPlatform(row)
			filters.trimTags(row)
			list = append(list, row)
		}
		writeJSON(w, http.StatusOK, list)
		return nil
	}

	// CRI summaries omit image config labels. Read each distinct config once
	// for a filtered request and keep tag/size fields from the same inventory.
	checked := make(map[string]dockerImageLabelResult)
	for _, image := range rows {
		id := image.GetId()
		result, ok := checked[id]
		if !ok {
			result, err = s.node.dockerImageListLabels(ctx, id)
			if err != nil {
				return err
			}
			checked[id] = result
			s.imageConfigs.store(id, result.config)
		}
		if result.present && matchesLabels(result.labels, predicates) && created(result.config.created) {
			row := withPulled(image, summary(image))
			row["Labels"] = result.labels
			row["Created"] = result.config.created
			result.config.setPlatform(row)
			filters.trimTags(row)
			list = append(list, row)
		}
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

type dockerImageCatalog struct {
	exact      map[string]*types.Descriptor
	normalized map[string]*types.Descriptor
	targetIDs  map[string]string
	repoTarget map[[2]string]bool
	managedIDs map[string]bool
}

func dockerImageCatalogReference(name string) string {
	ref, err := reference.ParseNormalizedNamed(name)
	if err != nil {
		return ""
	}
	return reference.TagNameOnly(ref).String()
}

func (catalog dockerImageCatalog) target(ref string) *types.Descriptor {
	if target, ok := catalog.exact[ref]; ok {
		return target
	}
	return catalog.normalized[dockerImageCatalogReference(ref)]
}

// pulledTagLabel prefixes the labels that keep, on a digest reference's
// record (repo@digest), each tag a pull named with it (repo:tag@digest). CRI
// stores such a pull under repo@digest only, as Docker does, so the listing
// lost the name the client pulled by and a client that checks for its image
// by that name (Cuttlefish's warmer) pulled it again at every start. The tag
// is not made a tag of the image: a pinned pull of an older digest must not
// move the tag a newer pull set. The label goes with the record.
const (
	pulledTagLabel       = "io.micropod.pulled-tag."
	pulledAnonymousLabel = "io.micropod.pulled-anonymous"
)

// rememberPulledTag labels the record a pull of raw made when raw names a tag
// and a digest; any other reference needs nothing.
func (n node) rememberPulledTag(ctx context.Context, raw string) error {
	return n.rememberPulledMetadata(ctx, raw, false)
}

// rememberPulledMetadata labels a canonical digest record with any tag named
// alongside the digest and, when anonymous is true (a live registry pull
// succeeded with no credentials), records that the immutable digest is
// publicly pullable so later unauthenticated job-family pulls may hit the
// local digest fast-path without leaking private images.
func (n node) rememberPulledMetadata(ctx context.Context, raw string, anonymous bool) error {
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return nil
	}
	canonical, isCanonical := named.(reference.Canonical)
	if !isCanonical || n.imageStore == nil {
		return nil
	}
	tagged, isTagged := named.(reference.NamedTagged)
	if !isTagged && !anonymous {
		return nil
	}
	ctx = imageMetadataContext(ctx)
	name := named.Name() + "@" + canonical.Digest().String()
	got, err := n.imageStore.Get(ctx, &images.GetImageRequest{Name: name})
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	img := got.GetImage()
	existing := img.GetLabels()
	var paths []string
	var labels map[string]string
	addLabel := func(key, value string) {
		if existing[key] == value {
			return
		}
		if labels == nil {
			labels = maps.Clone(existing)
			if labels == nil {
				labels = map[string]string{}
			}
		}
		labels[key] = value
		paths = append(paths, "labels."+key)
	}
	if isTagged {
		addLabel(pulledTagLabel+tagged.Tag(), "1")
	}
	if anonymous {
		addLabel(pulledAnonymousLabel, "1")
	}
	if len(paths) == 0 {
		return nil
	}
	img.Labels = labels
	_, err = n.imageStore.Update(ctx, &images.UpdateImageRequest{Image: img, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}})
	return err
}

// pulledAs is every repo:tag@digest a record's pulled-tag labels name, and
// on an image pulled for another platform (docker_image_emulated_linux.go)
// the tag its emulated tag label says it was last pulled by. Such an image
// keeps its own repo@digest record while the tag stays on the native image,
// so without the label's name it would read as dangling and a plain image
// prune would remove it.
func pulledAs(record *images.Image) []string {
	// Only a labelled repo@digest record can yield a pulled name. Avoid
	// parsing ordinary tags and config IDs for every inventory request.
	if len(record.GetLabels()) == 0 || !strings.Contains(record.GetName(), "@") {
		return nil
	}
	var out []string
	named, err := reference.ParseNormalizedNamed(record.GetName())
	canonical, ok := named.(reference.Canonical)
	if err != nil || !ok {
		return nil
	}
	if _, tagged := named.(reference.Tagged); tagged {
		return nil
	}
	for key, value := range record.GetLabels() {
		var withTag reference.NamedTagged
		if tag, ok := strings.CutPrefix(key, pulledTagLabel); ok {
			if withTag, err = reference.WithTag(reference.TrimNamed(named), tag); err != nil {
				continue
			}
		} else if strings.HasPrefix(key, emulatedTagLabelPrefix) {
			ref, err := reference.ParseNormalizedNamed(value)
			tagged, isTagged := ref.(reference.NamedTagged)
			if err != nil || !isTagged || ref.Name() != named.Name() {
				continue
			}
			withTag = tagged
		} else {
			continue
		}
		if full, err := reference.WithDigest(withTag, canonical.Digest()); err == nil {
			out = append(out, full.String())
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// CRI uses an asynchronous inventory for readiness, size and labels. Join it
// with the live containerd catalog so a deleted alias cannot keep a row visible.
func (n node) visibleDockerImageRows(ctx context.Context, rows []*cri.Image) ([]*cri.Image, error) {
	visible, _, err := n.visibleDockerImageNames(ctx, rows)
	return visible, err
}

// visibleDockerImageNames is visibleDockerImageRows with, per image ID, the
// repo:tag@digest names its digest references were pulled as (pulledAs).
func (n node) visibleDockerImageNames(ctx context.Context, rows []*cri.Image) ([]*cri.Image, map[string][]string, error) {
	if len(rows) == 0 {
		return nil, nil, nil
	}
	catalogRows, err := n.imageStore.List(imageMetadataContext(ctx), &images.ListImagesRequest{})
	if err != nil || catalogRows == nil {
		return nil, nil, fail(http.StatusServiceUnavailable, "containerd image inventory could not be verified")
	}
	return n.visibleDockerImageNamesWithCatalog(ctx, rows, catalogRows)
}

func (n node) visibleDockerImageNamesWithCatalog(ctx context.Context, rows []*cri.Image, catalogRows *images.ListImagesResponse) ([]*cri.Image, map[string][]string, error) {
	if len(rows) == 0 {
		return nil, nil, nil
	}
	if catalogRows == nil {
		return nil, nil, fail(http.StatusServiceUnavailable, "containerd image inventory could not be verified")
	}
	ctx = imageMetadataContext(ctx)
	pulled := map[string][]string{}
	for _, record := range catalogRows.GetImages() {
		if names := pulledAs(record); len(names) != 0 {
			pulled[record.GetName()] = names
		}
	}
	extra := map[string][]string{}
	catalog := dockerImageCatalog{
		exact:      make(map[string]*types.Descriptor, len(catalogRows.GetImages())),
		normalized: make(map[string]*types.Descriptor),
		targetIDs:  make(map[string]string),
		repoTarget: make(map[[2]string]bool),
		managedIDs: make(map[string]bool),
	}
	for _, record := range catalogRows.GetImages() {
		name, target := record.GetName(), record.GetTarget()
		digest := target.GetDigest()
		if name == "" || !fullDockerImageID(digest) || target.GetSize() <= 0 || target.GetMediaType() == "" {
			continue
		}
		catalog.exact[name] = target
		if fullDockerImageID(name) {
			catalog.managedIDs[name] = record.GetLabels()[criManagedImage] == "managed"
			if prior, known := catalog.targetIDs[digest]; known && prior != name {
				catalog.targetIDs[digest] = ""
			} else {
				catalog.targetIDs[digest] = name
			}
			continue
		}
		ref, err := reference.ParseNormalizedNamed(name)
		if err != nil {
			continue
		}
		if digested, ok := ref.(reference.Digested); !ok || digested.Digest().String() == digest {
			catalog.repoTarget[[2]string{ref.Name(), digest}] = true
		}
		normalized := reference.TagNameOnly(ref).String()
		if prior, exists := catalog.normalized[normalized]; exists &&
			(prior.GetDigest() != digest || prior.GetSize() != target.GetSize() || prior.GetMediaType() != target.GetMediaType()) {
			catalog.normalized[normalized] = nil
		} else {
			catalog.normalized[normalized] = target
		}
	}

	visible := make([]*cri.Image, 0, len(rows))
	aliasConfigs := make(map[string]string)
	for _, row := range rows {
		id := row.GetId()
		if !fullDockerImageID(id) {
			continue
		}
		image := &cri.Image{Id: id, Size: row.GetSize()}
		config := catalog.exact[id]
		matchingTargets := make(map[string]bool)
		if config != nil {
			matchingTargets[config.GetDigest()] = true
		}
		for _, name := range row.GetRepoDigests() {
			parsed, err := reference.ParseNormalizedNamed(name)
			ref, canonical := parsed.(reference.Canonical)
			if err != nil || !canonical {
				continue
			}
			digest := ref.Digest().String()
			if targetID, known := catalog.targetIDs[digest]; known && targetID != id && !matchingTargets[digest] {
				continue
			}
			if catalog.repoTarget[[2]string{ref.Name(), digest}] {
				matchingTargets[digest] = true
				image.RepoDigests = append(image.RepoDigests, name)
				extra[id] = append(extra[id], pulled[name]...)
			}
		}
		for _, name := range row.GetRepoTags() {
			target := catalog.target(name)
			if target == nil {
				continue
			}
			digest := target.GetDigest()
			if matchingTargets[digest] || catalog.targetIDs[digest] == id {
				image.RepoTags = append(image.RepoTags, name)
				if catalog.targetIDs[digest] == id && catalog.managedIDs[id] {
					image.RepoDigests = appendDockerTagDigest(image.RepoDigests, dockerTagReference(name), digest)
				}
				continue
			}
			if _, known := catalog.targetIDs[digest]; known {
				continue
			}
			// The tag names a target no config-ID record names: a legacy
			// tag-only import that lacks a generated config record, or one of
			// several indexes that run this config (builds that differ only in
			// provenance; CRI's one config-ID record targets the last). The
			// target's current content supplies the binding before using that
			// tag (targetConfigID).
			configID, known := aliasConfigs[digest]
			if !known {
				var targetErr error
				configID, targetErr = n.targetConfigID(ctx, target)
				var problem apiError
				if targetErr != nil && (!errors.As(targetErr, &problem) || problem.code != http.StatusConflict) {
					return nil, nil, fail(http.StatusServiceUnavailable, "containerd image alias could not be verified")
				}
				aliasConfigs[digest] = configID
			}
			if configID == id {
				image.RepoTags = append(image.RepoTags, name)
			}
		}
		if config != nil || len(image.RepoTags) != 0 || len(image.RepoDigests) != 0 {
			visible = append(visible, image)
		}
	}
	return visible, extra, nil
}

// trimTags leaves in a row's RepoTags only those a reference filter
// matches, as dockerd does: `docker images -q --filter reference=app` prints
// an image once, not once for each of its other tags.
func (f dockerImageListFilters) trimTags(row map[string]any) {
	if len(f.references) == 0 {
		return
	}
	for _, field := range []string{"RepoTags", "RepoDigests"} {
		if names, ok := row[field].([]string); ok {
			if kept := f.matchingNames(names); len(kept) > 0 || field == "RepoDigests" {
				row[field] = kept
			}
		}
	}
}

// matchingNames are the names a reference filter matches.
func (f dockerImageListFilters) matchingNames(tags []string) []string {
	kept := []string{}
	for _, tag := range tags {
		ref, err := reference.ParseNormalizedNamed(tag)
		if err != nil {
			continue
		}
		for _, pattern := range f.references {
			if ok, _ := reference.FamiliarMatch(pattern, ref); ok {
				kept = append(kept, tag)
				break
			}
		}
	}
	return kept
}
