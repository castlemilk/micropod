package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	contentapi "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Image names by job family.
//
// The machine has one image store, and as shipped one set of names in it:
// a job that tags, builds, loads or pulls an image under a name changes what
// that name means for every job, and a later job that runs the name gets
// it. On a rig that hands untrusted jobs a Docker socket (dockerSocket: any)
// or the machine's socket through a per-job proxy (X-Micropod-Family), an
// untrusted job could put its own image under golang:1, or under a pipeline
// image the rig runs, and a trusted job that runs that tag next would run it
// with its secrets.
//
// With imageNames: family in the policy, a job family's names are its own:
//
//   - A request has the image names of its family: a delegated socket's
//     (viewerOf), or on the machine's socket the X-Micropod-Family header's.
//     A request on the machine's socket with no header (the operator, the
//     Cuttlefish agent, Micropod's own API) has the machine's names.
//   - What a family writes under a tag (docker tag, a build's names, docker
//     load, docker pull) is a record of its own, privateImageName: the same
//     name under micropod.invalid/<family key>/. A family never writes a tag
//     of the machine's, so the machine's tags are only what the machine's
//     own socket wrote: the agent's and the operator's pulls, and the images
//     an operator loaded, built or tagged there.
//   - A family's reference to a tag resolves to its own record when it has
//     one, else to the machine's (resolveImageRef). Another family's records
//     are not there: never listed, never resolved by any name, never
//     removed, and a family that names one directly is answered as for an
//     image that does not exist.
//   - A digest reference names its own content, so it resolves as before for
//     every family: what a family pulls by digest is the machine's, and
//     anyone who names that digest gets those bytes.
//   - An image ID, or a prefix of one, resolves only among the images the
//     family may list (seesImageIDs): those a name of its own or of the
//     machine's names, and those a container of its own holds. CRI writes a
//     config-ID record (sha256:<id>) for every image it indexes, a family's
//     pull, build or load included, so without this a family that walked ID
//     prefixes (404 for none, 200 for one, 409 for several) found, ran and
//     tagged what another family pulled with its own registry credentials.
//     An image only another family names, or one nothing names, is not there
//     by its ID (404), and is never one of the candidates that make a prefix
//     ambiguous (409).
//   - A family's names go with the family: when a delegated socket's owner
//     is removed, an engine start finds its owner gone, or the host prunes a
//     header family (POST /micropod/families/prune). When the family's
//     names were the last to name an image, its config-ID record goes too
//     (dropUnnamedImageID), unless a container holds it, so the image does
//     not stay behind as an untagged one.
//
// So the image a job runs for a tag is the one its registry published, as
// the machine's socket pulled it, or one its own family put there; never
// one another job, family or tier did. Jobs that push and pull through a
// registry keep sharing images exactly as before.

// privateImageDomain is the registry part of every family's own names: a
// name no registry has (RFC 2606), so a family name is never pulled or
// pushed, and BuildKit's registry lookup of one fails at once.
const privateImageDomain = "micropod.invalid"

// imageScope is whose image names a request has.
type imageScope struct {
	// key names a family's records: "s" and 32 hex digits for a delegated
	// socket's family, "h" and 32 hex digits for a header family; "" for a
	// request with the machine's names.
	key string
	// own: the policy says the family's writes are its own and its tags
	// resolve to its own records first. A family request without it
	// (imageNames shared) still never sees or names another family's.
	own bool
}

// family reports whether the request is a job family's.
func (sc imageScope) family() bool { return sc.key != "" }

// prefix is the repository prefix of every record the family owns.
func (sc imageScope) prefix() string { return privateImageDomain + "/" + sc.key }

// imageScopeOf is the request's image names.
func (s *dockerEngine) imageScopeOf(ctx context.Context) imageScope {
	var sc imageScope
	if viewer := viewerOf(ctx); viewer != "" {
		sc.key = socketImageKey(viewer)
	} else if name, _ := ctx.Value(requestFamilyKey{}).(string); name != "" {
		sc.key = headerImageKey(name)
	} else {
		return sc
	}
	sc.own = s.cachePolicy.get().familyImageNames()
	return sc
}

var lowerHex = regexp.MustCompile(`^[0-9a-f]+$`)

// socketImageKey is a delegated socket family's key: its owner's ID, whose
// first 128 bits are random and seen by no other family.
func socketImageKey(owner string) string {
	if len(owner) >= 32 && lowerHex.MatchString(owner[:32]) {
		return "s" + owner[:32]
	}
	sum := sha256.Sum256([]byte("socket\x00" + owner))
	return "s" + hex.EncodeToString(sum[:16])
}

// headerImageKey is a header family's key. A header family's name is often
// guessable (a runner and a job number), so the key is keyed by a secret of
// the engine's: no other family can name the records it holds.
func headerImageKey(name string) string {
	mac := hmac.New(sha256.New, imageScopeSecret())
	mac.Write([]byte(name))
	return "h" + hex.EncodeToString(mac.Sum(nil)[:16])
}

// imageScopeSecretPath keeps headerImageKey's secret across engine starts,
// so a header family's records keep their key. A variable for tests.
var imageScopeSecretPath = filepath.Join(engineRoot, "image-scope.key")

var imageScopeSecretCache struct {
	sync.Mutex
	path string
	key  []byte
}

func imageScopeSecret() []byte {
	imageScopeSecretCache.Lock()
	defer imageScopeSecretCache.Unlock()
	path := imageScopeSecretPath
	if imageScopeSecretCache.path == path && imageScopeSecretCache.key != nil {
		return imageScopeSecretCache.key
	}
	key, err := os.ReadFile(path)
	if err != nil || len(key) != 32 {
		key = make([]byte, 32)
		rand.Read(key)
		if err := writeImageScopeSecret(path, key); err != nil {
			if existing, readErr := os.ReadFile(path); readErr == nil && len(existing) == 32 {
				key = existing // another request wrote it first
			} else {
				// The key lives as long as this engine: a header family's
				// records outlive it under a key nothing derives again, and
				// the host's prune of the family misses them.
				log.Printf("image names: keep the header family key: %v (it lasts until the engine stops)", err)
			}
		}
	}
	imageScopeSecretCache.path, imageScopeSecretCache.key = path, key
	return key
}

func writeImageScopeSecret(path string, key []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// pathComponent is a repository path component (distribution/reference).
var pathComponent = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|[-]+)[a-z0-9]+)*$`)

// encodeImageDomain is a registry as one repository path component: as it
// is when it is one (docker.io, ghcr.io, localhost), else "x-" and its hex
// (a port, an upper-case or IPv6 host). A registry that is a component and
// starts with "x-" has a dot (only localhost has none), and the hex has
// none, so the two never meet.
func encodeImageDomain(domain string) string {
	if pathComponent.MatchString(domain) && (strings.Contains(domain, ".") || !strings.HasPrefix(domain, "x-")) {
		return domain
	}
	return "x-" + hex.EncodeToString([]byte(domain))
}

func decodeImageDomain(component string) (string, bool) {
	if h, ok := strings.CutPrefix(component, "x-"); ok && !strings.Contains(component, ".") {
		b, err := hex.DecodeString(h)
		return string(b), err == nil && len(b) > 0
	}
	return component, component != ""
}

// privateImageName is the record name ref has in sc's own names: the same
// repository, tag and digest under sc.prefix().
func (sc imageScope) privateImageName(ref reference.Named) (string, error) {
	name := sc.prefix() + "/" + encodeImageDomain(reference.Domain(ref)) + "/" + reference.Path(ref)
	if tagged, ok := ref.(reference.Tagged); ok {
		name += ":" + tagged.Tag()
	}
	if digested, ok := ref.(reference.Digested); ok {
		name += "@" + digested.Digest().String()
	}
	// The family key and the registry join the repository path, which may
	// hold 255 characters: a path near that limit has no own form.
	parsed, err := reference.ParseNormalizedNamed(name)
	if err != nil {
		return "", fail(http.StatusBadRequest, "the image name "+reference.FamiliarString(ref)+" is too long to keep as this job's own")
	}
	return parsed.String(), nil
}

// The kinds of record name publicImageName tells apart.
type imageNameKind int

const (
	machineImageName imageNameKind = iota // the machine's own name
	ownImageName                          // the request's family's, under its original name
	hiddenImageName                       // another family's, or the family's with no original (a digest-only load)
)

// publicImageName is what a record name is to sc: the machine's (as it is),
// its family's own (the original name), or nothing it may see.
func (sc imageScope) publicImageName(record string) (string, imageNameKind) {
	rest, private := strings.CutPrefix(record, privateImageDomain+"/")
	if !private {
		return record, machineImageName
	}
	if !sc.family() {
		return record, machineImageName // the host sees every record as it is
	}
	key, rest, _ := strings.Cut(rest, "/")
	if key != sc.key {
		return "", hiddenImageName
	}
	encoded, path, ok := strings.Cut(rest, "/")
	if !ok {
		return "", hiddenImageName
	}
	domain, ok := decodeImageDomain(encoded)
	if !ok {
		return "", hiddenImageName
	}
	named, err := reference.ParseNormalizedNamed(domain + "/" + path)
	if err != nil {
		return "", hiddenImageName
	}
	return named.String(), ownImageName
}

// refuseForeignImageName answers a family's reference to a name of the
// engine's (micropod.invalid) that is not its own, as Docker answers an
// image that does not exist: a family cannot tell another's names exist.
func (sc imageScope) refuseForeignImageName(raw string) error {
	if !sc.family() || !strings.Contains(raw, privateImageDomain) {
		return nil
	}
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil || reference.Domain(named) != privateImageDomain {
		return nil
	}
	if _, kind := sc.publicImageName(named.String()); kind == ownImageName {
		return nil
	}
	return fail(http.StatusNotFound, "No such image: "+raw)
}

// resolveImageRef is the record name raw means to the request: for a tag,
// its family's own record when it has one, else the machine's name; a digest
// as it is; for a family, an image ID or a prefix of one only among the
// images it may see (familyImageID). A family's reference to another
// family's name is refused (refuseForeignImageName).
func (s *dockerEngine) resolveImageRef(ctx context.Context, raw string) (string, imageScope, error) {
	sc := s.imageScopeOf(ctx)
	if !sc.family() {
		return raw, sc, nil
	}
	if err := sc.refuseForeignImageName(raw); err != nil {
		return "", sc, err
	}
	if possibleImageID.MatchString(raw) {
		// A short bare hex string is a tag first, as dockerImageStatus reads
		// it (the family's own, else the machine's), and an ID only when no
		// such tag is there. The tag comes back by its full name, so that no
		// later lookup reads the string as an ID again.
		if tag := bareHexImageTag(raw); tag != nil {
			if sc.own {
				if private, ok, err := s.ownTagRecord(ctx, sc, tag); err != nil || ok {
					return private, sc, err
				}
			}
			if ok, err := s.node.imageRecordExists(ctx, tag.String()); err != nil || ok {
				return tag.String(), sc, err
			}
		}
		id, err := s.familyImageID(ctx, sc, raw)
		return id, sc, err
	}
	if !sc.own {
		return raw, sc, nil
	}
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return raw, sc, nil // the caller reports it
	}
	if _, digested := named.(reference.Digested); digested || reference.Domain(named) == privateImageDomain {
		return raw, sc, nil
	}
	if private, ok, err := s.ownTagRecord(ctx, sc, named); err != nil || ok {
		return private, sc, err
	}
	return raw, sc, nil
}

// ownTagRecord is the family's own record of the tag named, when it has one.
func (s *dockerEngine) ownTagRecord(ctx context.Context, sc imageScope, named reference.Named) (string, bool, error) {
	private, err := sc.privateImageName(reference.TagNameOnly(named))
	if err != nil || s.node.imageStore == nil {
		return "", false, nil // never written: the machine's name is all there is
	}
	_, err = s.node.imageStore.Get(imageMetadataContext(ctx), &images.GetImageRequest{Name: private})
	switch {
	case err == nil:
		return private, true, nil
	case status.Code(err) == codes.NotFound:
		return "", false, nil
	default:
		return "", false, fmt.Errorf("look up this job's image %s: %w", reference.FamiliarString(named), err)
	}
}

// imageRecordExists reports whether the image store has a record of name.
func (n node) imageRecordExists(ctx context.Context, name string) (bool, error) {
	if n.imageStore == nil {
		return false, nil
	}
	_, err := n.imageStore.Get(imageMetadataContext(ctx), &images.GetImageRequest{Name: name})
	switch {
	case err == nil:
		return true, nil
	case status.Code(err) == codes.NotFound:
		return false, nil
	default:
		return false, fmt.Errorf("read image %s: %w", name, err)
	}
}

// familyImageID is the image an image ID, or a prefix of one, names for the
// family sc, among the images it may see (seesImageIDs) only: 404 when it
// sees none, 409 only when it sees several. A full ID comes back as it was
// asked, a prefix as the full ID it names, so no lookup after this one meets
// an image the family cannot see.
func (s *dockerEngine) familyImageID(ctx context.Context, sc imageScope, raw string) (string, error) {
	missing := fail(http.StatusNotFound, "No such image: "+raw)
	if s.node.imageStore == nil {
		return "", missing
	}
	storeCtx := imageMetadataContext(ctx)
	prefix := "sha256:" + strings.TrimPrefix(raw, "sha256:")
	var candidates []string
	if fullDockerImageID(prefix) {
		record, err := s.node.findDockerImageID(storeCtx, prefix)
		if err != nil {
			return "", err
		}
		if record == nil {
			// A manifest or index digest (buildx's --iidfile) names the image
			// whose config-ID record targets it, as dockerImageIDStatus reads it.
			record, err = s.node.dockerConfigRecordForTarget(storeCtx, prefix)
			var problem apiError
			if errors.As(err, &problem) && problem.code == http.StatusConflict {
				return "", missing
			}
			if err != nil {
				return "", err
			}
		}
		if record != nil {
			candidates = append(candidates, record.GetName())
		}
	} else {
		records, err := s.node.imageIDRecordsWithPrefix(storeCtx, prefix)
		if err != nil {
			return "", err
		}
		for _, record := range records {
			candidates = append(candidates, record.GetName())
		}
	}
	if len(candidates) == 0 {
		return "", missing
	}
	seen, err := s.seesImageIDs(ctx, sc, candidates)
	if err != nil {
		return "", err
	}
	visible := slices.DeleteFunc(candidates, func(id string) bool { return !seen[id] })
	switch {
	case len(visible) == 0:
		return "", missing
	case len(visible) > 1:
		return "", fail(http.StatusConflict, "ambiguous image ID")
	case fullDockerImageID(prefix):
		return raw, nil
	}
	return visible[0], nil
}

// seesImageIDs reports which of the images ids (config IDs) the family sc may
// see, and so list and name by its ID: those a name of its own or of the
// machine's names, read as the listing reads them (visibleDockerImageNames),
// and those a container of its own holds (familyHeldImages).
func (s *dockerEngine) seesImageIDs(ctx context.Context, sc imageScope, ids []string) (map[string]bool, error) {
	seen := make(map[string]bool, len(ids))
	if !sc.family() {
		for _, id := range ids {
			seen[id] = true
		}
		return seen, nil
	}
	held := s.familyHeldImages(ctx)
	var rows []*cri.Image
	for _, id := range ids {
		if held[id] {
			seen[id] = true
			continue
		}
		st, err := s.node.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: id}})
		if err != nil {
			return nil, fmt.Errorf("read image %s: %w", id, err)
		}
		if img := st.GetImage(); img.GetId() == id {
			rows = append(rows, img)
		}
	}
	if len(rows) == 0 {
		return seen, nil
	}
	named, pulled, err := s.node.visibleDockerImageNames(ctx, rows)
	if err != nil {
		return nil, err
	}
	for _, row := range named {
		if sc.namesImage(row.GetRepoTags(), row.GetRepoDigests(), pulled[row.GetId()]) {
			seen[row.GetId()] = true
		}
	}
	return seen, nil
}

// familyHeldImages are the images (config IDs) the request's family's own
// containers hold: on a delegated socket the containers it sees (its owner
// and what it created), for a header family those the host created with its
// label. The machine's socket has no family, and holds none this way.
func (s *dockerEngine) familyHeldImages(ctx context.Context) map[string]bool {
	viewer, header := viewerOf(ctx), requestFamilyOf(ctx)
	held := map[string]bool{}
	if viewer == "" && header == "" {
		return held
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.containers {
		if viewer != "" && seesContainer(viewer, c) || viewer == "" && c.CreatedBy == "" && c.Config.Labels[familyLabel] == header {
			held[c.ImageID] = true
		}
	}
	return held
}

// namesImage reports whether one of names (an image's tags, its repo digests
// and the names it was pulled as) is the machine's or sc's own: an image sc
// may list and name by its ID. Any record under sc's key is its own, one
// with no original name (a digest-only load) included.
func (sc imageScope) namesImage(lists ...[]string) bool {
	if !sc.family() {
		return true
	}
	for _, names := range lists {
		for _, name := range names {
			if fullDockerImageID(name) {
				continue
			}
			if key := imageRecordKey(name); key == "" || key == sc.key {
				return true
			}
		}
	}
	return false
}

// createImage is the image a create of ref for platform runs: the one the
// request's own name of ref means (resolveImageRef).
func (s *dockerEngine) createImage(ctx context.Context, ref string, platform *ocispec.Platform) (*cri.ImageStatusResponse, error) {
	resolved, _, err := s.resolveImageRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	return s.node.dockerPlatformImageStatus(ctx, resolved, platform)
}

// imageWriteName is the record name a write by sc of the tag raw goes to:
// its own when the family's names are its own, else raw normalized. A family
// never writes a name of the engine's.
func (sc imageScope) imageWriteName(named reference.Named) (string, error) {
	if sc.family() && reference.Domain(named) == privateImageDomain {
		return "", fail(http.StatusBadRequest, "names under "+privateImageDomain+" are the engine's own: give the image a name of yours")
	}
	if !sc.own {
		return named.String(), nil
	}
	return sc.privateImageName(named)
}

// familiarImageName is name as a Docker client of sc writes it.
func (sc imageScope) familiarImageName(record string) string {
	name, kind := sc.publicImageName(record)
	if kind == hiddenImageName {
		name = record
	}
	if named, err := reference.ParseNormalizedNamed(name); err == nil {
		return reference.FamiliarString(named)
	}
	return name
}

// ownImageTags is every tag record sc owns, by the original name it stands
// for; nil for the machine's names.
func (n node) ownImageTags(ctx context.Context, sc imageScope) (map[string]string, error) {
	if !sc.family() || n.imageStore == nil {
		return nil, nil
	}
	listed, err := n.imageStore.List(imageMetadataContext(ctx), &images.ListImagesRequest{})
	if err != nil {
		return nil, fmt.Errorf("list image records: %w", err)
	}
	return sc.ownTagsFromCatalog(listed.GetImages()), nil
}

// ownTagsFromCatalog uses the same snapshot for tag shadowing as for tag
// visibility. publicImageName checks the family key before decoding a name.
func (sc imageScope) ownTagsFromCatalog(records []*images.Image) map[string]string {
	own := map[string]string{}
	for _, record := range records {
		name, kind := sc.publicImageName(record.GetName())
		if kind != ownImageName {
			continue
		}
		if named, err := reference.ParseNormalizedNamed(name); err == nil {
			if _, digested := named.(reference.Digested); !digested {
				own[name] = record.GetName()
			}
		}
	}
	return own
}

// scopeImageRecords are the records of the family with key.
func (n node) scopeImageRecords(ctx context.Context, key string) ([]*images.Image, error) {
	listed, err := n.imageStore.List(imageMetadataContext(ctx), &images.ListImagesRequest{})
	if err != nil {
		return nil, fmt.Errorf("list image records: %w", err)
	}
	var out []*images.Image
	for _, record := range listed.GetImages() {
		if imageRecordKey(record.GetName()) == key {
			out = append(out, record)
		}
	}
	return out, nil
}

// imageRecordKey is the family key of a record of the engine's names ("" for
// a name of the machine's).
func imageRecordKey(name string) string {
	rest, private := strings.CutPrefix(name, privateImageDomain+"/")
	if !private {
		return ""
	}
	end := strings.IndexAny(rest, "/:@")
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

// viewImageNames is names as sc sees them: its own under their original
// names, the machine's unless the family has a name of its own for one
// (own, by original name), and nothing of another family's.
func (sc imageScope) viewImageNames(names []string, own map[string]string) []string {
	if !sc.family() || len(names) == 0 {
		return names
	}
	view := make([]string, 0, len(names))
	for _, raw := range names {
		name, kind := sc.publicImageName(raw)
		if kind == hiddenImageName {
			continue
		}
		if _, shadowed := own[name]; shadowed && kind == machineImageName {
			continue // the family's own name of this tag is its own image
		}
		if !slices.Contains(view, name) {
			view = append(view, name)
		}
	}
	return view
}

// viewImage is img as sc sees it (viewImageNames on its tags and digests).
func (sc imageScope) viewImage(img *cri.Image, own map[string]string) *cri.Image {
	if !sc.family() || img == nil {
		return img
	}
	view := proto.Clone(img).(*cri.Image)
	view.RepoTags = sc.viewImageNames(img.GetRepoTags(), own)
	view.RepoDigests = sc.viewImageNames(img.GetRepoDigests(), nil)
	return view
}

// viewOneImage is img as the request's family sees it.
func (s *dockerEngine) viewOneImage(ctx context.Context, sc imageScope, img *cri.Image) (*cri.Image, error) {
	if !sc.family() {
		return img, nil
	}
	own, err := s.node.ownImageTags(ctx, sc)
	if err != nil {
		return nil, err
	}
	return sc.viewImage(img, own), nil
}

// viewImageRows is a listing as sc sees it: each image under the names the
// family has for it, and only the images it may see (as seesImageIDs): one
// a name of its own or of the machine's names, or one a container of its
// own holds. Not an image only other families name, nor one nothing names.
// pulled (by image ID, pulledAs) is translated the same way.
func (s *dockerEngine) viewImageRows(ctx context.Context, sc imageScope, rows []*cri.Image, pulled map[string][]string, records []*images.Image) ([]*cri.Image, map[string][]string) {
	if !sc.family() || len(rows) == 0 {
		return rows, pulled
	}
	own := sc.ownTagsFromCatalog(records)
	held := s.familyHeldImages(ctx)
	out := make([]*cri.Image, 0, len(rows))
	views := make(map[string][]string, len(pulled))
	for _, row := range rows {
		if !held[row.GetId()] && !sc.namesImage(row.GetRepoTags(), row.GetRepoDigests(), pulled[row.GetId()]) {
			continue
		}
		out = append(out, sc.viewImage(row, own))
		if as := sc.viewImageNames(pulled[row.GetId()], nil); len(as) > 0 {
			views[row.GetId()] = as
		}
	}
	return out, views
}

// pullFamilyImage serves a job family's `docker pull` of a tag when its
// names are its own. The tag is resolved at its registry, and what it names
// (an index, or one manifest) is pulled by that digest straight into the
// family's own record of the tag, unpacked for this engine: containerd's
// transfer service, as for a linux/amd64 pull. Nothing of the machine's is
// written, so no registry a family reaches (one it runs itself, on
// localhost:5000) names anything for another job, and an image a family
// pulled with its own credentials gets no name another family sees.
func (s *dockerEngine) pullFamilyImage(w http.ResponseWriter, r *http.Request, sc imageScope, tag reference.NamedTagged, auth *cri.AuthConfig) error {
	if s.node.registry == nil || s.node.platformPull == nil {
		return fail(http.StatusServiceUnavailable, "the engine cannot pull an image under this job's own name: containerd's transfer service is unavailable")
	}
	name, err := sc.imageWriteName(tag)
	if err != nil {
		return err
	}
	ctx := r.Context()
	familiar := reference.FamiliarString(tag)
	root, fetch, err := s.node.registry.resolve(ctx, tag.String(), auth)
	if err != nil {
		return registryPullError(familiar, err)
	}
	// Docker's answer for an image without this engine's platform, before
	// anything is stored. What the tag names is read from the store when
	// the store has it, and from the registry only when not: a registry
	// counts each manifest it serves (Docker Hub's pull limit), and a rig's
	// jobs each pull their service images. The transfer pull below fetches
	// nothing the store has either, so a pull of an image the machine has
	// costs the registry the two lookups (HEAD) of the tag and the digest.
	native := platforms.Normalize(platforms.MustParse(enginePlatform))
	manifest, err := selectPlatformManifest(ctx, familiar, root, native, s.node.storedFirst(fetch))
	if err != nil {
		return err
	}
	source := tag.Name() + "@" + root.Digest.String()
	// A transfer: other jobs' creates, inspects and pulls go on while it
	// fetches and unpacks, and a drop waits for it without stopping them
	// (image_lock.go).
	release, err := s.transferImages(ctx, "pull "+familiar)
	if err != nil {
		return err
	}
	releaseImage := sync.OnceFunc(release)
	defer releaseImage()
	// The record is stored without CRI's managed label, as a build's or a
	// load's is, so CRI indexes it: it writes the image's config-ID record
	// (sha256:<id>) and then labels the record (containerd's
	// CRIImageService.UpdateImage). Every lookup of a container's image goes
	// by that ID: docker cp into a created container and docker export (the
	// snapshot parent), docker image inspect, run, tag, save and rmi by ID,
	// and rmi's check of the containers that hold the image. A record that
	// arrives labelled gets no config-ID record, and the family's image then
	// had a tag but no ID: buildx's bootstrap copies its buildkitd.toml into
	// the builder before the start, and was refused "the container image is
	// unavailable" for any builder image the machine had not pulled itself.
	// The config-ID record names the image's content, so it gives no other
	// family a tag (an image ID resolves for every family, as before).
	// Fast path: when another family (or a retention lease) already holds every
	// content blob and committed layer snapshot locally, create/update the
	// scoped image record directly without invoking containerd's transfer
	// service. If every blob and snapshot also predates imageSync.DurableBefore,
	// recovery already keeps this image across a crash, so we skip syncfs too.
	reused, allDurable, reuseErr := s.node.tryReuseLocalFamilyImage(ctx, name, root, manifest, imageSync.DurableBefore())
	if reuseErr != nil {
		return reuseErr
	}
	if reused {
		log.Printf("reused local image %s as %s (durable=%t)", source, name, allDurable)
	} else {
		if err := s.node.platformPull.pullPlatform(ctx, source, name, native, auth, nil); err != nil {
			return registryPullError(familiar, err)
		}
	}
	// CRI labels the record once the config-ID record is there.
	if err := s.node.awaitEmulatedImage(ctx, name); err != nil {
		return err
	}
	// What an anonymous pull stored outlives the family's names, so the next
	// job's pull of the tag fetches nothing (docker_image_retain_linux.go).
	// Attach the retention lease while the image lock is still held so a
	// concurrent delete/prune cannot collect the layers before the lease
	// lands.
	if auth == nil {
		if err := s.node.retainPulled(ctx, familiar, root, manifest, s.node.storedFirst(fetch)); err != nil {
			log.Printf("pull %s: keep its content for the next job: %v", familiar, err)
		}
	}
	s.notePulledImage(ctx, name)
	releaseImage()
	// The unpacked files are on the disk before the pull answers
	// (image_durability_linux.go). imageSync.Sync only flushes the OS
	// filesystem and updates image-sync, so it must not hold the image lock
	// across a multi-second syncfs and keep drops waiting for it. When every
	// blob and snapshot was already durable before the last sync, the newly
	// written boltdb image record alone needs no OS-disk syncfs.
	if !reused || !allDurable {
		if err := imageSync.Sync(); err != nil {
			return err
		}
	} else {
		imageSyncsSkipped.Add(1)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "Downloaded " + familiar})
	return nil
}

// pulledImageAlreadyDurable reports whether the image named by rawRef (or its
// CRI imageRef) already had its root/manifest/config/layer blobs and committed
// native layer snapshots on disk strictly before durableBefore. When true,
// PullImage wrote no new content blobs or unpacked snapshot files, so the
// ~1 s full-OS-disk unix.Syncfs can be safely skipped.
func (n node) pulledImageAlreadyDurable(ctx context.Context, rawRef, imageRef string, durableBefore int64) bool {
	_, durable := n.verifyLocalImageState(ctx, rawRef, imageRef, durableBefore)
	return durable
}

// isAnonymousDigestImage reports whether the canonical digest record for rawRef
// was previously verified by a live anonymous (credential-free) pull. Private
// digest images pulled with credentials never carry pulledAnonymousLabel, so
// unauthenticated job-family sockets still go to the registry for auth checks.
func (n node) isAnonymousDigestImage(ctx context.Context, rawRef string) bool {
	if n.imageStore == nil {
		return false
	}
	named, err := reference.ParseNormalizedNamed(rawRef)
	if err != nil {
		return false
	}
	canonical, ok := named.(reference.Canonical)
	if !ok {
		return false
	}
	canonicalName := named.Name() + "@" + canonical.Digest().String()
	got, err := n.imageStore.Get(imageMetadataContext(ctx), &images.GetImageRequest{Name: canonicalName})
	if err != nil {
		return false
	}
	return got.GetImage().GetLabels()[pulledAnonymousLabel] == "1"
}

// localDigestImageReady reports whether a digest-pinned reference (e.g.
// repo@sha256:... or repo:tag@sha256:...) is already completely present,
// content-verified, unpacked into committed native snapshots, and indexed in
// CRI, along with whether every blob and snapshot predates durableBefore.
// Because digest-pinned images are cryptographically immutable, a host-socket
// pull can answer immediately without a remote registry round-trip.
func (n node) localDigestImageReady(ctx context.Context, rawRef string, durableBefore int64) (ready, durable bool) {
	if n.images == nil {
		return false, false
	}
	named, err := reference.ParseNormalizedNamed(rawRef)
	if err != nil {
		return false, false
	}
	canonical, ok := named.(reference.Canonical)
	if !ok {
		return false, false
	}
	canonicalName := named.Name() + "@" + canonical.Digest().String()
	present, allDurable := n.verifyLocalImageState(ctx, canonicalName, "", durableBefore)
	if !present {
		return false, false
	}
	st, err := n.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: canonicalName}})
	if err != nil || st.GetImage().GetId() == "" {
		return false, false
	}
	return true, allDurable
}

// verifyLocalImageState verifies that the image named by rawRef (or imageRef)
// has its root descriptor, native manifest (normalizing arm64/v8 variants and
// skipping attestation manifests), config, every layer blob (matching digest
// and size), and every committed native layer snapshot present in containerd,
// and reports whether every blob and snapshot also predates durableBefore.
func (n node) verifyLocalImageState(ctx context.Context, rawRef, imageRef string, durableBefore int64) (present, durable bool) {
	if n.content == nil || n.snapshots == nil || n.imageStore == nil {
		return false, false
	}
	storeCtx := imageMetadataContext(ctx)
	var names []string
	if named, err := reference.ParseNormalizedNamed(rawRef); err == nil {
		if canonical, ok := named.(reference.Canonical); ok {
			names = append(names, named.Name()+"@"+canonical.Digest().String())
		}
		if tagged, ok := reference.TagNameOnly(named).(reference.NamedTagged); ok {
			names = append(names, tagged.Name()+":"+tagged.Tag())
		}
	}
	if imageRef != "" {
		names = append(names, imageRef)
	}
	var root *types.Descriptor
	for _, name := range names {
		got, err := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: name})
		if err == nil && got.GetImage().GetTarget() != nil {
			root = got.GetImage().GetTarget()
			break
		}
	}
	if root == nil || root.GetDigest() == "" {
		return false, false
	}
	allDurable := durableBefore > 0
	checkBlob := func(digest string, size int64) bool {
		if digest == "" {
			return false
		}
		info, err := n.content.Info(storeCtx, &contentapi.InfoRequest{Digest: digest})
		if err != nil || info.GetInfo() == nil {
			return false
		}
		if size > 0 && info.GetInfo().GetSize() != size {
			return false
		}
		created := info.GetInfo().GetCreatedAt()
		if created == nil || created.AsTime().UnixNano() >= durableBefore {
			allDurable = false
		}
		return true
	}
	if !checkBlob(root.GetDigest(), root.GetSize()) {
		return false, false
	}
	manifestDesc := root
	switch root.GetMediaType() {
	case ocispec.MediaTypeImageIndex, "application/vnd.docker.distribution.manifest.list.v2+json":
		rawIdx, err := n.readVerifiedImageBlob(storeCtx, root, "image index")
		if err != nil {
			return false, false
		}
		var idx ocispec.Index
		if json.Unmarshal(rawIdx, &idx) != nil {
			return false, false
		}
		matcher := platforms.Only(platforms.DefaultSpec())
		var picked *ocispec.Descriptor
		var fallback *ocispec.Descriptor
		for i := range idx.Manifests {
			m := &idx.Manifests[i]
			if !isManifestDescriptor(m.MediaType) {
				continue
			}
			if m.Platform == nil {
				if fallback == nil {
					fallback = m
				}
				continue
			}
			norm := platforms.Normalize(*m.Platform)
			if matcher.Match(norm) && (picked == nil || matcher.Less(norm, platforms.Normalize(*picked.Platform))) {
				picked = m
			}
		}
		if picked == nil {
			picked = fallback
		}
		if picked == nil || picked.Digest == "" {
			return false, false
		}
		if !checkBlob(picked.Digest.String(), picked.Size) {
			return false, false
		}
		manifestDesc = &types.Descriptor{MediaType: picked.MediaType, Digest: picked.Digest.String(), Size: picked.Size}
	}
	rawManifest, err := n.readVerifiedImageBlob(storeCtx, manifestDesc, "image manifest")
	if err != nil {
		return false, false
	}
	var parsed ocispec.Manifest
	if json.Unmarshal(rawManifest, &parsed) != nil || parsed.Config.Digest == "" {
		return false, false
	}
	if !checkBlob(parsed.Config.Digest.String(), parsed.Config.Size) {
		return false, false
	}
	for _, layer := range parsed.Layers {
		if !checkBlob(layer.Digest.String(), layer.Size) {
			return false, false
		}
	}
	configDesc := &types.Descriptor{
		MediaType: parsed.Config.MediaType,
		Digest:    parsed.Config.Digest.String(),
		Size:      parsed.Config.Size,
	}
	rawCfg, err := n.readVerifiedImageBlob(storeCtx, configDesc, "image config")
	if err != nil {
		return false, false
	}
	var cfg ocispec.Image
	if json.Unmarshal(rawCfg, &cfg) != nil {
		return false, false
	}
	snapCtx := dockerRootFSContext(ctx)
	for _, chain := range identity.ChainIDs(slices.Clone(cfg.RootFS.DiffIDs)) {
		st, err := n.snapshots.Stat(snapCtx, &snapshots.StatSnapshotRequest{
			Snapshotter: dockerRootFSSnapshotter,
			Key:         chain.String(),
		})
		if err != nil || st.GetInfo() == nil || st.GetInfo().GetKind() != snapshots.Kind_COMMITTED {
			return false, false
		}
		created := st.GetInfo().GetCreatedAt()
		if created == nil || created.AsTime().UnixNano() >= durableBefore {
			allDurable = false
		}
	}
	return true, allDurable
}

// tryReuseLocalFamilyImage checks whether root, manifest, config, every layer
// blob and every committed layer snapshot already exist in containerd. When
// they do, it writes (or updates) the family's image record directly without
// CRI's managed label so CRI indexes it, and reports whether every blob and
// snapshot was already committed strictly before durableBefore.
//
// Two things make what the record names outlast whatever else held it:
//
//   - containerd's collector follows the gc.ref labels on the blobs, from the
//     record's target down. A pull writes them, but BuildKit does not: a
//     build's `FROM alpine:3.19` stores the same index, manifest and config
//     with no label, under leases of its own (five minutes for an image it
//     only resolved, its cache record for one it unpacked). A record written
//     over those held the index alone, and the first collection after the
//     leases went took the manifest, the config, the layers and the snapshots
//     from under it: every later create failed with "error unpacking image:
//     content digest ... not found" (Gamma-64GB, 24 Dec 2026: alpine:3.19 ran
//     at 08:17 and was gone by 08:23, on a disk too short for retainPulled to
//     hold it). So the labels a pull would have written are written first.
//   - A collection between the check and the record (retention yields to a
//     short disk without the image lock) takes what nothing named yet. So the
//     store is checked again once the record holds it, and an image found
//     short is left to the transfer pull, which fetches what is missing.
func (n node) tryReuseLocalFamilyImage(ctx context.Context, name string, root, manifest ocispec.Descriptor, durableBefore int64) (reused, allDurable bool, err error) {
	if n.content == nil || n.snapshots == nil || n.imageStore == nil || n.images == nil {
		return false, false, nil
	}
	stored, allDurable, ok := n.storedImageWhole(ctx, root, manifest, durableBefore)
	if !ok {
		return false, false, nil
	}
	if lerr := n.referenceStoredImage(ctx, stored); lerr != nil {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		log.Printf("reuse local image as %s: reference its content: %v", name, lerr)
		return false, false, nil
	}
	if reused, err = n.recordStoredImage(ctx, name, root); !reused || err != nil {
		return false, false, err
	}
	return n.reusedImageStays(ctx, name, root, manifest, allDurable)
}

// reusedImageStays checks, once name's record holds root, that no collection
// took part of the image before it did. One that is short is not reused: the
// transfer pull that follows fetches what is missing.
func (n node) reusedImageStays(ctx context.Context, name string, root, manifest ocispec.Descriptor, allDurable bool) (reused, durable bool, err error) {
	if _, _, ok := n.storedImageWhole(ctx, root, manifest, 0); ok {
		return true, allDurable, nil
	}
	if ctx.Err() != nil {
		return false, false, ctx.Err()
	}
	log.Printf("reuse local image as %s: a collection took part of it before its record held it; pulling it", name)
	return false, false, nil
}

// storedImageRefs is what one stored blob must name for containerd's
// collector to keep what is below it: the gc.ref labels it does not carry.
type storedImageRefs struct {
	digest  string
	missing map[string]string
}

// storedImageWhole reports whether root, manifest, its config, every layer
// blob and every committed layer snapshot are in containerd, whether each was
// committed before durableBefore, and which references between them the
// collector would not see.
func (n node) storedImageWhole(ctx context.Context, root, manifest ocispec.Descriptor, durableBefore int64) (refs []storedImageRefs, allDurable, ok bool) {
	storeCtx := imageMetadataContext(ctx)
	allDurable = true
	labels := map[digest.Digest]map[string]string{}
	checkBlob := func(desc ocispec.Descriptor) bool {
		if desc.Digest == "" {
			return false
		}
		info, err := n.content.Info(storeCtx, &contentapi.InfoRequest{Digest: desc.Digest.String()})
		if err != nil || info.GetInfo() == nil {
			return false
		}
		if desc.Size > 0 && info.GetInfo().GetSize() != desc.Size {
			return false
		}
		created := info.GetInfo().GetCreatedAt()
		allDurable = allDurable && durableBefore > 0 && created != nil && created.AsTime().UnixNano() < durableBefore
		labels[desc.Digest] = info.GetInfo().GetLabels()
		return true
	}
	read := func(desc ocispec.Descriptor, what string, into any) bool {
		raw, err := n.readVerifiedImageBlob(storeCtx, &types.Descriptor{MediaType: desc.MediaType, Digest: desc.Digest.String(), Size: desc.Size}, what)
		return err == nil && json.Unmarshal(raw, into) == nil
	}
	need := func(of digest.Digest, want map[string]string) {
		for key, value := range want {
			if labels[of][key] == value {
				delete(want, key)
			}
		}
		if len(want) != 0 {
			refs = append(refs, storedImageRefs{digest: of.String(), missing: want})
		}
	}
	if !checkBlob(root) {
		return nil, false, false
	}
	var parsedManifest ocispec.Manifest
	if manifest.Digest != root.Digest && !checkBlob(manifest) {
		return nil, false, false
	}
	if !read(manifest, "image manifest", &parsedManifest) || !checkBlob(parsedManifest.Config) {
		return nil, false, false
	}
	for _, layer := range parsedManifest.Layers {
		if !checkBlob(layer) {
			return nil, false, false
		}
	}
	var cfg ocispec.Image
	if !read(parsedManifest.Config, "image config", &cfg) {
		return nil, false, false
	}
	snapCtx := dockerRootFSContext(ctx)
	chains := identity.ChainIDs(slices.Clone(cfg.RootFS.DiffIDs))
	for _, chain := range chains {
		st, err := n.snapshots.Stat(snapCtx, &snapshots.StatSnapshotRequest{
			Snapshotter: dockerRootFSSnapshotter,
			Key:         chain.String(),
		})
		if err != nil || st.GetInfo() == nil || st.GetInfo().GetKind() != snapshots.Kind_COMMITTED {
			return nil, false, false
		}
		created := st.GetInfo().GetCreatedAt()
		allDurable = allDurable && durableBefore > 0 && created != nil && created.AsTime().UnixNano() < durableBefore
	}

	// The keys are the ones containerd's own pull writes
	// (images.ChildGCLabels: m.<n>, config, l.<n>, counted per kind), so a
	// blob a pull stored misses none.
	if manifest.Digest != root.Digest {
		var idx ocispec.Index
		if !read(root, "image index", &idx) {
			return nil, false, false
		}
		at := slices.IndexFunc(idx.Manifests, func(m ocispec.Descriptor) bool { return m.Digest == manifest.Digest })
		if at < 0 {
			return nil, false, false
		}
		if !slices.Contains(gcReferenced(labels[root.Digest]), manifest.Digest.String()) {
			need(root.Digest, map[string]string{gcContentLabel + "m." + strconv.Itoa(at): manifest.Digest.String()})
		}
	}
	children := map[string]string{}
	held := gcReferenced(labels[manifest.Digest])
	if !slices.Contains(held, parsedManifest.Config.Digest.String()) {
		children[gcContentLabel+"config"] = parsedManifest.Config.Digest.String()
	}
	for i, layer := range parsedManifest.Layers {
		if !slices.Contains(held, layer.Digest.String()) {
			children[gcContentLabel+"l."+strconv.Itoa(i)] = layer.Digest.String()
		}
	}
	need(manifest.Digest, children)
	if len(chains) != 0 {
		// The top snapshot holds the ones under it.
		need(parsedManifest.Config.Digest, map[string]string{gcSnapshotLabel: chains[len(chains)-1].String()})
	}
	return refs, allDurable, true
}

// gcContentLabel starts the labels by which containerd's collector goes from
// one blob to the blobs it names.
const gcContentLabel = "containerd.io/gc.ref.content."

// gcReferenced are the blobs that labels name for the collector.
func gcReferenced(labels map[string]string) []string {
	var out []string
	for key, value := range labels {
		if strings.HasPrefix(key, gcContentLabel) {
			out = append(out, value)
		}
	}
	return out
}

// referenceStoredImage writes the references the blobs do not carry; a blob
// that has them all costs nothing.
func (n node) referenceStoredImage(ctx context.Context, refs []storedImageRefs) error {
	storeCtx := imageMetadataContext(ctx)
	for _, r := range refs {
		paths := make([]string, 0, len(r.missing))
		for key := range r.missing {
			paths = append(paths, "labels."+key)
		}
		slices.Sort(paths)
		if _, err := n.content.Update(storeCtx, &contentapi.UpdateRequest{
			Info:       &contentapi.Info{Digest: r.digest, Labels: r.missing},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: paths},
		}); err != nil {
			return fmt.Errorf("label %s: %w", r.digest, err)
		}
	}
	return nil
}

// recordStoredImage writes name's record over root, whose content is stored,
// without CRI's managed label so that CRI indexes it. It leaves a record CRI
// has already indexed for root as it is. False with no error: the record
// could not be written, and the pull does it.
func (n node) recordStoredImage(ctx context.Context, name string, root ocispec.Descriptor) (bool, error) {
	storeCtx := imageMetadataContext(ctx)
	target := &types.Descriptor{MediaType: root.MediaType, Digest: root.Digest.String(), Size: root.Size}
	existing, gerr := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: name})
	if gerr == nil {
		img := existing.GetImage()
		t := img.GetTarget()
		if t.GetDigest() == target.Digest && t.GetMediaType() == target.MediaType && t.GetSize() == target.Size &&
			img.GetLabels()[criManagedImage] == "managed" {
			if lookup, lerr := n.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: name}}); lerr == nil && lookup.GetImage().GetId() != "" {
				return true, nil
			}
		}
		// Replace target and clear labels so CRI re-indexes and writes the config-ID record.
		if _, uerr := n.imageStore.Update(storeCtx, &images.UpdateImageRequest{
			Image:      &images.Image{Name: name, Target: target, Labels: nil},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"target", "labels"}},
		}); uerr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, nil
		}
		return true, nil
	}
	if status.Code(gerr) != codes.NotFound {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}
	if _, cerr := n.imageStore.Create(storeCtx, &images.CreateImageRequest{
		Image: &images.Image{Name: name, Target: target},
	}); cerr != nil {
		if status.Code(cerr) == codes.AlreadyExists {
			if _, uerr := n.imageStore.Update(storeCtx, &images.UpdateImageRequest{
				Image:      &images.Image{Name: name, Target: target, Labels: nil},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"target", "labels"}},
			}); uerr == nil {
				return true, nil
			}
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}
	return true, nil
}

// storedFirst is fetch that reads a blob from the content store when it is
// there (verified against its digest), and from the registry when not.
func (n node) storedFirst(fetch registryFetch) registryFetch {
	if n.content == nil {
		return fetch
	}
	return func(ctx context.Context, desc ocispec.Descriptor) ([]byte, error) {
		stored := &types.Descriptor{MediaType: desc.MediaType, Digest: desc.Digest.String(), Size: desc.Size}
		if data, err := n.readVerifiedImageBlob(imageMetadataContext(ctx), stored, "image blob"); err == nil {
			return data, nil
		}
		return fetch(ctx, desc)
	}
}

// removeScopeImages removes every record of the family with key: its names
// go with it, and so does each image they were the last names of
// (dropUnnamedImageID). An image stays while another name or a container
// holds it.
func (s *dockerEngine) removeScopeImages(ctx context.Context, key string, dryRun bool) ([]string, error) {
	if key == "" || s.node.imageStore == nil {
		return nil, nil
	}
	// Most job families create no image records of their own: they take no
	// drop at all. A family that has some waits, as any drop, for the pulls
	// in flight without stopping anyone else's create, inspect or pull
	// (image_lock.go).
	records, err := s.node.scopeImageRecords(ctx, key)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, nil
	}
	if dryRun {
		removed := make([]string, 0, len(records))
		for _, record := range records {
			removed = append(removed, record.GetName())
		}
		slices.Sort(removed)
		return removed, nil
	}
	release, err := s.dropImageNames(ctx, "remove the image names of family "+key[:min(len(key), 13)])
	if err != nil {
		return nil, err
	}
	defer release()
	records, err = s.node.scopeImageRecords(ctx, key)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	gone := map[string][]string{} // image ID -> the names of it removed
	for _, record := range records {
		if !dryRun {
			id := s.node.imageIDOfRecord(ctx, record.GetName())
			_, err := s.node.imageStore.Delete(imageMetadataContext(ctx), &images.DeleteImageRequest{Name: record.GetName()})
			if err != nil && status.Code(err) != codes.NotFound {
				errs = append(errs, fmt.Errorf("image %s: %w", record.GetName(), err))
				continue
			}
			if id != "" {
				gone[id] = append(gone[id], goneImageNames(record)...)
			}
		}
		removed = append(removed, record.GetName())
	}
	for _, id := range slices.Sorted(maps.Keys(gone)) {
		if _, err := s.dropUnnamedImageID(ctx, id, gone[id]); err != nil {
			errs = append(errs, fmt.Errorf("image %s: %w", id, err))
		}
	}
	slices.Sort(removed)
	return removed, errors.Join(errs...)
}

// imageIDOfRecord is the image (config ID) CRI runs for the record name, ""
// when it knows none.
func (n node) imageIDOfRecord(ctx context.Context, name string) string {
	if n.images == nil {
		return ""
	}
	st, err := n.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: name}})
	if err != nil || !fullDockerImageID(st.GetImage().GetId()) {
		return ""
	}
	return st.GetImage().GetId()
}

// goneImageNames are the names CRI may still list for an image after record
// went (it learns of a removal from containerd's events): the record's name
// and, for a tag, its repository at the tag's target.
func goneImageNames(record *images.Image) []string {
	names := []string{record.GetName()}
	if named, err := reference.ParseNormalizedNamed(record.GetName()); err == nil {
		if _, digested := named.(reference.Digested); !digested && fullDockerImageID(record.GetTarget().GetDigest()) {
			names = append(names, named.Name()+"@"+record.GetTarget().GetDigest())
		}
	}
	return names
}

// dropUnnamedImageID removes the config-ID record of the image id once gone,
// the names of it just removed, were the last that named it: no other record
// targets what that record targets, CRI's index of the image (which names
// it by every record that runs it, an index or its manifest) lists no other
// name, and no container holds it. CRI writes that record for a family's
// pull, build and load as for any image it indexes; left behind, it kept the
// image as an untagged one, on the disk and listed on the machine's socket,
// until a machine-wide image prune. The caller holds the image lock alone (a
// drop), so no write of the engine's names the image meanwhile. Whatever
// cannot be checked keeps the record (false).
func (s *dockerEngine) dropUnnamedImageID(ctx context.Context, id string, gone []string) (bool, error) {
	if !fullDockerImageID(id) || s.node.imageStore == nil || s.node.images == nil || s.node.runtime == nil {
		return false, nil
	}
	storeCtx := imageMetadataContext(ctx)
	record, err := s.node.findDockerImageID(storeCtx, id)
	if err != nil || record == nil {
		return false, err
	}
	target := record.GetTarget()
	if checkImageIDRemovalRecord(record, target) != nil {
		return false, nil // pinned, not CRI's, or kept by a retention policy
	}
	refs, err := s.node.imageIDTargetRecords(storeCtx, target.GetDigest())
	if err != nil {
		return false, err
	}
	for _, ref := range refs {
		if ref.GetName() != id {
			return false, nil
		}
	}
	st, err := s.node.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: id}})
	if err != nil {
		return false, fmt.Errorf("read the image's names: %w", err)
	}
	img := st.GetImage()
	if img.GetId() != id || img.GetPinned() {
		return false, nil
	}
	for _, name := range append(slices.Clone(img.GetRepoTags()), img.GetRepoDigests()...) {
		if !slices.Contains(gone, name) {
			return false, nil
		}
	}
	var problem apiError
	if _, err := s.imageIDRemovalUsage(ctx, id, false, target.GetDigest()); err != nil {
		if errors.As(err, &problem) && problem.code == http.StatusConflict {
			return false, nil // a container holds it
		}
		return false, err
	}
	if err := s.node.deleteImageIDRecord(storeCtx, id, target); err != nil {
		if errors.As(err, &problem) && problem.code == http.StatusConflict {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// removeHeaderScopeImages is removeScopeImages for the header family name.
func (s *dockerEngine) removeHeaderScopeImages(ctx context.Context, name string, dryRun bool) ([]string, error) {
	if s.node.imageStore == nil {
		return []string{}, nil
	}
	removed, err := s.removeScopeImages(ctx, headerImageKey(name), dryRun)
	if removed == nil {
		removed = []string{}
	}
	return removed, err
}

// reapOrphanScopeImages removes the records of every delegated socket
// family whose owner the engine does not have (one removed by an engine
// that stopped before it reaped). A family whose children are still there
// is left to its own reap (reapFamily), which removes its names once the
// children are gone, and with them the images only those children held. A
// header family's records go with the host's prune of it.
func (s *dockerEngine) reapOrphanScopeImages(ctx context.Context) {
	if s.node.imageStore == nil {
		return
	}
	listed, err := s.node.imageStore.List(imageMetadataContext(ctx), &images.ListImagesRequest{})
	if err != nil {
		log.Printf("image names of removed Docker sockets: %v", err)
		return
	}
	live := s.socketFamilies()
	orphans := map[string]bool{}
	for _, record := range listed.GetImages() {
		if key := imageRecordKey(record.GetName()); (strings.HasPrefix(key, "s") && !live[key]) || strings.HasPrefix(key, "p") {
			orphans[key] = true
		}
	}
	for key := range orphans {
		if removed, err := s.removeScopeImages(ctx, key, false); err != nil {
			log.Printf("image names of a removed Docker socket (%s): %v", key, err)
		} else if len(removed) > 0 {
			log.Printf("removed %d image names of a removed Docker socket (%s)", len(removed), key)
		}
	}
}
