package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	contentapi "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	streaming "github.com/containerd/containerd/api/services/streaming/v1"
	transferapi "github.com/containerd/containerd/api/services/transfer/v1"
	"github.com/containerd/containerd/api/types"
	transfer "github.com/containerd/containerd/api/types/transfer"
	"github.com/containerd/containerd/errdefs"
	"github.com/containerd/containerd/remotes"
	"github.com/containerd/containerd/remotes/docker"
	dockerconfig "github.com/containerd/containerd/remotes/docker/config"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Images for linux/amd64, beside the native ones.
//
// CRI pulls, resolves and creates for linux/arm64 only (containerd 2.4's CRI
// image store selects with platforms.Default(), and an index record whose
// arm64 image is not present fails every CRI lookup and image event). One
// shape works for any platform: an image record whose target is a single
// manifest. CRI resolves such a record without a platform check, and
// containerd's transfer service unpacks any linux image. So a pull for
// linux/amd64 stores the amd64 image under its own digest name and leaves the
// tag's native image alone:
//
//  1. The engine resolves the reference at the registry (one manifest GET of
//     the index, or of the manifest and its config for a single-platform
//     image) and picks the linux/amd64 manifest, as Docker does.
//  2. The transfer service pulls <repository>@<that manifest's digest>,
//     unpacked for linux/amd64, into a record of that name. The record is
//     labelled with the index it came from (emulatedIndexLabel) and the tag
//     it was pulled by (emulatedTagLabel), so a create by the index digest or
//     the tag finds it. CRI indexes it from containerd's image event and adds
//     its config-ID record, as for any image it did not pull itself.
//  3. A pull by tag points the tag at the amd64 image only when the tag names
//     nothing yet, or names an earlier amd64 image. A tag that names a
//     native image keeps it, so a create or pull with no platform still gets
//     linux/arm64; `--platform linux/amd64` gets the amd64 image.
//  4. imageSync.Sync makes what the pull stored durable before it answers,
//     as for a native pull (image_durability_linux.go).
//
// Both platforms of a multi-platform image then live side by side: the tag
// (and the index digest, once pulled natively) is the native image, and the
// amd64 image has its own config ID, its own digest name and its own layers.
const (
	emulatedIndexLabel     = "io.micropod.platform.index"
	emulatedPlatformLabel  = "io.micropod.platform"
	emulatedTagLabelPrefix = "io.micropod.platform.tag."
	// What a registry index or manifest may be; Docker's own limit is 4 MiB.
	registryManifestLimit = 4 << 20
)

// emulatedTagLabel is the label key that names a tag on the amd64 image last
// pulled by it. A key per tag lets one image carry several tags and a lookup
// filter by key; the value is the tag itself.
func emulatedTagLabel(tag string) string {
	sum := sha256.Sum256([]byte(tag))
	return emulatedTagLabelPrefix + hex.EncodeToString(sum[:12])
}

// registryResolver resolves a reference at its registry and fetches blobs of
// its repository.
type registryResolver interface {
	resolve(ctx context.Context, ref string, auth *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error)
}

type registryFetch func(context.Context, ocispec.Descriptor) ([]byte, error)

// platformPuller pulls the image source names at its registry (a manifest by
// digest, or a tag) into the record name, unpacked for a platform.
type platformPuller interface {
	pullPlatform(ctx context.Context, source, name string, platform ocispec.Platform, auth *cri.AuthConfig, labels map[string]string) error
}

// registryHostDir is where CRI reads registry host configuration
// (hosts.toml, certificates) by default; the emulated pull reads the same.
func registryHostDir() string {
	for _, dir := range []string{"/etc/containerd/certs.d", "/etc/docker/certs.d"} {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return dir
		}
	}
	return ""
}

// sharedRegistryTransport pools TCP/TLS/HTTP2 connections across registry
// resolves and reads (registry-1.docker.io, auth.docker.io, ghcr.io, etc.) so
// warm pulls do not pay fresh DNS + TCP + TLS handshakes on every request.
// Hosts with custom CA certs, client certs, or skipVerify keep their own
// cloned transport from containerd's ConfigureHosts.
var sharedRegistryTransport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
	DialContext: (&net.Dialer{
		Timeout:       30 * time.Second,
		KeepAlive:     30 * time.Second,
		FallbackDelay: 300 * time.Millisecond,
	}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          64,
	MaxIdleConnsPerHost:   16,
	IdleConnTimeout:       120 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 5 * time.Second,
}

func useSharedRegistryTransport(c *http.Client) error {
	if tr, ok := c.Transport.(*http.Transport); ok && (tr.TLSClientConfig == nil ||
		(tr.TLSClientConfig.RootCAs == nil && len(tr.TLSClientConfig.Certificates) == 0 && !tr.TLSClientConfig.InsecureSkipVerify)) {
		c.Transport = sharedRegistryTransport
	}
	return nil
}

const (
	// anonRegistryHostTTL bounds how long anonymous RegistryHost entries (and
	// their dockerAuthorizer bearer-token caches) stay cached before refreshing
	// hosts.toml and auth handlers. Shorter than Docker Hub's 5-minute token TTL.
	anonRegistryHostTTL = 4 * time.Minute
	anonRegistryHostMax = 32
	// anonResolveTimeout bounds a singleflight leader resolve so a canceled
	// waiter never aborts peers sharing the same in-flight HEAD.
	anonResolveTimeout = 30 * time.Second
)

type anonRegistryHostKey struct {
	hostDir string
	host    string
}

type anonRegistryHostEntry struct {
	hosts     []docker.RegistryHost
	expiresAt time.Time
}

type anonRegistryHostStore struct {
	mu      sync.Mutex
	entries map[anonRegistryHostKey]anonRegistryHostEntry
	now     func() time.Time
}

var anonRegistryHosts = &anonRegistryHostStore{
	entries: map[anonRegistryHostKey]anonRegistryHostEntry{},
	now:     time.Now,
}

func (c *anonRegistryHostStore) getOrBuild(hostDir, host string, build func(string) ([]docker.RegistryHost, error)) ([]docker.RegistryHost, error) {
	now := c.now()
	key := anonRegistryHostKey{hostDir: hostDir, host: host}
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && now.Before(entry.expiresAt) {
		c.mu.Unlock()
		return entry.hosts, nil
	}
	c.mu.Unlock()

	hosts, err := build(host)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && now.Before(entry.expiresAt) {
		c.mu.Unlock()
		return entry.hosts, nil
	}
	if len(c.entries) >= anonRegistryHostMax {
		for k, e := range c.entries {
			if !now.Before(e.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= anonRegistryHostMax {
			var oldestKey anonRegistryHostKey
			var oldestExp time.Time
			first := true
			for k, e := range c.entries {
				if first || e.expiresAt.Before(oldestExp) {
					oldestKey, oldestExp, first = k, e.expiresAt, false
				}
			}
			if !first {
				delete(c.entries, oldestKey)
			}
		}
	}
	c.entries[key] = anonRegistryHostEntry{hosts: hosts, expiresAt: now.Add(anonRegistryHostTTL)}
	c.mu.Unlock()
	return hosts, nil
}

func (c *anonRegistryHostStore) evict(hostDir, host string) {
	c.mu.Lock()
	delete(c.entries, anonRegistryHostKey{hostDir: hostDir, host: host})
	c.mu.Unlock()
}

type anonResolveKey struct {
	hostDir string
	ref     string
}

type anonResolveFlight struct {
	done  chan struct{}
	root  ocispec.Descriptor
	fetch registryFetch
	err   error
}

type anonResolveCoalescer struct {
	mu      sync.Mutex
	flights map[anonResolveKey]*anonResolveFlight
}

var anonResolveInFlight = &anonResolveCoalescer{
	flights: map[anonResolveKey]*anonResolveFlight{},
}

func (c *anonResolveCoalescer) do(ctx context.Context, key anonResolveKey, fn func(context.Context) (ocispec.Descriptor, registryFetch, error)) (ocispec.Descriptor, registryFetch, error) {
	c.mu.Lock()
	if flight, ok := c.flights[key]; ok {
		c.mu.Unlock()
		select {
		case <-flight.done:
			return flight.root, flight.fetch, flight.err
		case <-ctx.Done():
			return ocispec.Descriptor{}, nil, ctx.Err()
		}
	}
	flight := &anonResolveFlight{done: make(chan struct{})}
	c.flights[key] = flight
	c.mu.Unlock()

	go func() {
		runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), anonResolveTimeout)
		defer cancel()
		defer func() {
			c.mu.Lock()
			delete(c.flights, key)
			c.mu.Unlock()
			close(flight.done)
		}()
		flight.root, flight.fetch, flight.err = fn(runCtx)
	}()

	select {
	case <-flight.done:
		return flight.root, flight.fetch, flight.err
	case <-ctx.Done():
		return ocispec.Descriptor{}, nil, ctx.Err()
	}
}

// dockerRegistryResolver is containerd's own registry client, configured as
// CRI configures its pulls: the same hosts directory, Docker Hub's host
// mapping and the request's credentials for the reference's registry only.
type dockerRegistryResolver struct{}

func (dockerRegistryResolver) resolve(ctx context.Context, ref string, auth *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ocispec.Descriptor{}, nil, err
	}
	if auth == nil {
		hostDir := registryHostDir()
		domain := reference.Domain(named)
		return anonResolveInFlight.do(ctx, anonResolveKey{hostDir: hostDir, ref: named.String()}, func(runCtx context.Context) (ocispec.Descriptor, registryFetch, error) {
			return resolveAnonymousRegistry(runCtx, named, hostDir, domain)
		})
	}
	resolver := newRegistryResolver(ctx, named, auth, nil)
	name, root, err := resolver.Resolve(ctx, named.String())
	if err != nil {
		return ocispec.Descriptor{}, nil, err
	}
	fetcher, err := resolver.Fetcher(ctx, name)
	if err != nil {
		return ocispec.Descriptor{}, nil, err
	}
	return root, func(ctx context.Context, desc ocispec.Descriptor) ([]byte, error) {
		return fetchRegistryBlob(ctx, fetcher, desc)
	}, nil
}

func resolveAnonymousRegistry(ctx context.Context, named reference.Named, hostDir, domain string) (ocispec.Descriptor, registryFetch, error) {
	options := dockerconfig.HostOptions{
		UpdateClient: useSharedRegistryTransport,
	}
	if hostDir != "" {
		options.HostDir = dockerconfig.HostDirFromRoot(hostDir)
	}
	baseHosts := dockerconfig.ConfigureHosts(context.Background(), options)
	var touchedMu sync.Mutex
	touched := []string{domain}
	evictTouched := func() {
		touchedMu.Lock()
		hosts := append([]string(nil), touched...)
		touchedMu.Unlock()
		for _, h := range hosts {
			anonRegistryHosts.evict(hostDir, h)
		}
	}
	resolver := docker.NewResolver(docker.ResolverOptions{
		Hosts: func(host string) ([]docker.RegistryHost, error) {
			touchedMu.Lock()
			if host != domain {
				touched = append(touched, host)
			}
			touchedMu.Unlock()
			return anonRegistryHosts.getOrBuild(hostDir, host, baseHosts)
		},
	})
	name, root, err := resolver.Resolve(ctx, named.String())
	if err != nil {
		// Evict cached authorizer/hosts on error: containerd's dockerAuthorizer
		// caches failed bearer-token attempts without an expiration timestamp.
		evictTouched()
		return ocispec.Descriptor{}, nil, err
	}
	fetcher, err := resolver.Fetcher(ctx, name)
	if err != nil {
		evictTouched()
		return ocispec.Descriptor{}, nil, err
	}
	return root, func(ctx context.Context, desc ocispec.Descriptor) ([]byte, error) {
		data, ferr := fetchRegistryBlob(ctx, fetcher, desc)
		if ferr != nil {
			evictTouched()
		}
		return data, ferr
	}, nil
}

// newRegistryResolver is containerd's resolver for named's registry, the
// request's credentials sent to that registry alone. update, when set,
// changes each HTTP client the resolver makes (the registry reads harden
// theirs; pulls keep containerd's).
func newRegistryResolver(ctx context.Context, named reference.Named, auth *cri.AuthConfig,
	update func(*http.Client) error) remotes.Resolver {
	registry := pushRegistryHost(reference.Domain(named))
	options := dockerconfig.HostOptions{
		Credentials: func(host string) (string, string, error) {
			if auth == nil || pushRegistryHost(host) != registry {
				return "", "", nil
			}
			if auth.GetIdentityToken() != "" {
				return "", auth.GetIdentityToken(), nil
			}
			return auth.GetUsername(), auth.GetPassword(), nil
		},
	}
	if dir := registryHostDir(); dir != "" {
		options.HostDir = dockerconfig.HostDirFromRoot(dir)
	}
	options.UpdateClient = func(c *http.Client) error {
		if err := useSharedRegistryTransport(c); err != nil {
			return err
		}
		if update != nil {
			return update(c)
		}
		return nil
	}
	return docker.NewResolver(docker.ResolverOptions{Hosts: dockerconfig.ConfigureHosts(ctx, options)})
}

func fetchRegistryBlob(ctx context.Context, fetcher remotes.Fetcher, desc ocispec.Descriptor) ([]byte, error) {
	if desc.Size <= 0 || desc.Size > registryManifestLimit {
		return nil, fmt.Errorf("%s is %d bytes, more than an image manifest may be", desc.Digest, desc.Size)
	}
	rc, err := fetcher.Fetch(ctx, desc)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, desc.Size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != desc.Size || desc.Digest.Algorithm().FromBytes(data) != desc.Digest {
		return nil, fmt.Errorf("%s does not match the registry's descriptor", desc.Digest)
	}
	return data, nil
}

func isIndexDescriptor(mediaType string) bool {
	return mediaType == ocispec.MediaTypeImageIndex || mediaType == "application/vnd.docker.distribution.manifest.list.v2+json"
}

func isManifestDescriptor(mediaType string) bool {
	return mediaType == ocispec.MediaTypeImageManifest || mediaType == "application/vnd.docker.distribution.manifest.v2+json"
}

// selectPlatformManifest picks the manifest for want from what the reference
// resolved to: the best match of an index's entries (attestations, which name
// unknown/unknown, never match), or the single manifest itself when its
// config names that platform. The answers for an image without that platform
// are Docker's.
func selectPlatformManifest(ctx context.Context, ref string, root ocispec.Descriptor, want ocispec.Platform, fetch registryFetch) (ocispec.Descriptor, error) {
	matcher := platforms.Only(want)
	switch {
	case isIndexDescriptor(root.MediaType):
		raw, err := fetch(ctx, root)
		if err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("fetch the image index of %s: %w", ref, err)
		}
		var index ocispec.Index
		if err := json.Unmarshal(raw, &index); err != nil {
			return ocispec.Descriptor{}, fail(http.StatusConflict, "the image index of "+ref+" could not be read: "+err.Error())
		}
		var pick *ocispec.Descriptor
		for i := range index.Manifests {
			m := &index.Manifests[i]
			if m.Platform == nil || !isManifestDescriptor(m.MediaType) || !matcher.Match(platforms.Normalize(*m.Platform)) {
				continue
			}
			if pick == nil || matcher.Less(platforms.Normalize(*m.Platform), platforms.Normalize(*pick.Platform)) {
				pick = m
			}
		}
		if pick == nil {
			return ocispec.Descriptor{}, fail(http.StatusNotFound, "no matching manifest for "+platforms.Format(want)+
				" in the manifest list entries: "+ref+" has no "+platforms.Format(want)+" image")
		}
		return *pick, nil
	case isManifestDescriptor(root.MediaType):
		raw, err := fetch(ctx, root)
		if err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("fetch the image manifest of %s: %w", ref, err)
		}
		var manifest ocispec.Manifest
		if err := json.Unmarshal(raw, &manifest); err != nil || manifest.Config.Digest == "" {
			return ocispec.Descriptor{}, fail(http.StatusConflict, "the image manifest of "+ref+" could not be read")
		}
		raw, err = fetch(ctx, manifest.Config)
		if err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("fetch the image config of %s: %w", ref, err)
		}
		var config ocispec.Image
		if err := json.Unmarshal(raw, &config); err != nil {
			return ocispec.Descriptor{}, fail(http.StatusConflict, "the image config of "+ref+" could not be read")
		}
		have := platforms.Normalize(ocispec.Platform{OS: config.OS, Architecture: config.Architecture, Variant: config.Variant})
		if !matcher.Match(have) {
			return ocispec.Descriptor{}, fail(http.StatusNotFound, "image with reference "+ref+
				" was found but does not match the specified platform: wanted "+platforms.Format(want)+", actual: "+platforms.Format(have))
		}
		desc := root
		desc.Platform = &have
		return desc, nil
	default:
		return ocispec.Descriptor{}, fail(http.StatusConflict, ref+" is a "+root.MediaType+", not an image")
	}
}

// registryPullError says what a failed resolution means, as Docker does.
func registryPullError(ref string, err error) error {
	var problem apiError
	switch {
	case errors.As(err, &problem):
		return err
	case errdefs.IsNotFound(err) || status.Code(err) == codes.NotFound:
		return fail(http.StatusNotFound, "pull access denied for "+ref+", repository does not exist or may require 'docker login': "+err.Error())
	case strings.Contains(err.Error(), "401 Unauthorized") || strings.Contains(err.Error(), "403 Forbidden"):
		return fail(http.StatusForbidden, "pull access denied for "+ref+": "+err.Error())
	default:
		return err
	}
}

// pullEmulatedImage serves `docker pull --platform linux/amd64` (and any other
// platform requestedPlatform accepts that is not the engine's own).
func (s *dockerEngine) pullEmulatedImage(w http.ResponseWriter, r *http.Request, ref string, want ocispec.Platform, auth *cri.AuthConfig) error {
	if s.node.registry == nil || s.node.platformPull == nil {
		return fail(http.StatusServiceUnavailable, "the engine cannot pull "+platforms.Format(want)+" images: containerd's transfer service is unavailable")
	}
	parsed, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return fail(http.StatusBadRequest, "invalid pull reference")
	}
	named := reference.TagNameOnly(parsed)
	ctx := r.Context()
	root, fetch, err := s.node.registry.resolve(ctx, named.String(), auth)
	if err != nil {
		return registryPullError(ref, err)
	}
	manifest, err := selectPlatformManifest(ctx, ref, root, want, s.node.storedFirst(fetch))
	if err != nil {
		return err
	}
	pinned := named.Name() + "@" + manifest.Digest.String()
	source := pinned
	labels := map[string]string{emulatedPlatformLabel: platforms.Format(platforms.Normalize(*manifestPlatform(manifest, want)))}
	if isIndexDescriptor(root.MediaType) {
		labels[emulatedIndexLabel] = root.Digest.String()
	}
	tag, byTag := named.(reference.NamedTagged)
	if _, digested := named.(reference.Canonical); digested {
		byTag = false
		if tag != nil {
			// repo:tag@digest: the tag is kept on the record, as a native
			// pinned pull keeps it (rememberPulledTag), so the image is
			// named and a plain image prune keeps it.
			labels[pulledTagLabel+tag.Tag()] = "1"
		}
	}
	localTag := ""
	if byTag {
		localTag = tag.String()
		// A job family's pull by tag is its own: the image's record and the
		// tag are the family's names (docker_image_scope_linux.go), and the
		// machine's tag and its amd64 image stay as the machine pulled them.
		if sc := s.imageScopeOf(ctx); sc.own {
			pinnedRef, err := reference.WithDigest(reference.TrimNamed(named), manifest.Digest)
			if err != nil {
				return fail(http.StatusBadRequest, "invalid pull reference")
			}
			if pinned, err = sc.privateImageName(pinnedRef); err != nil {
				return err
			}
			if localTag, err = sc.imageWriteName(tag); err != nil {
				return err
			}
		}
		labels[emulatedTagLabel(localTag)] = localTag
	}
	// The same hold a native pull takes: a pull may store while other pulls
	// store, never while a tag or an ID is being removed (image_lock.go).
	release, err := s.transferImages(ctx, "pull "+ref+" for "+platforms.Format(want))
	if err != nil {
		return err
	}
	releaseImage := sync.OnceFunc(release)
	defer releaseImage()
	// The transfer replaces a record that exists: keep its labels (CRI's,
	// and the tags other pulls left on this image).
	stored := maps.Clone(labels)
	if existing, err := s.node.imageStore.Get(imageMetadataContext(ctx), &images.GetImageRequest{Name: pinned}); err == nil {
		for key, value := range existing.GetImage().GetLabels() {
			if _, ok := stored[key]; !ok {
				stored[key] = value
			}
		}
	} else if status.Code(err) != codes.NotFound {
		return fmt.Errorf("read the image record %s: %w", pinned, err)
	}
	// Fast path: when containerd already holds the manifest, config, every
	// layer blob and every committed layer snapshot locally, create/update the
	// pinned record directly without invoking containerd's transfer service.
	// When every blob and snapshot also predates imageSync.DurableBefore, skip
	// the full-OS-disk syncfs too.
	reused, allDurable, reuseErr := s.node.tryReuseLocalEmulatedImage(ctx, pinned, manifest, stored, imageSync.DurableBefore())
	if reuseErr != nil {
		return reuseErr
	}
	if reused {
		log.Printf("reused local image %s as %s for %s (durable=%t)", source, pinned, platforms.Format(want), allDurable)
	} else {
		if err := s.node.platformPull.pullPlatform(ctx, source, pinned, *manifestPlatform(manifest, want), auth, stored); err != nil {
			return registryPullError(ref, err)
		}
	}
	// A record from an earlier pull keeps its labels: merge this pull's in.
	if err := s.node.labelEmulatedImage(ctx, pinned, labels); err != nil {
		return err
	}
	tagMoved := false
	if byTag {
		if err := s.node.moveEmulatedTagLabel(ctx, localTag, pinned); err != nil {
			return err
		}
		if tagMoved, err = s.node.pointTagAtEmulated(ctx, localTag, manifest); err != nil {
			return err
		}
	}
	if err := s.node.awaitEmulatedImage(ctx, pinned); err != nil {
		return err
	}
	if tagMoved {
		// The next request may name the image by its tag alone.
		pulled, err := s.node.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: pinned}})
		if err != nil {
			return err
		}
		if err := s.node.waitForDockerImageTag(ctx, localTag, pulled.GetImage().GetId()); err != nil {
			return err
		}
	}
	s.notePulledImage(ctx, pinned)
	releaseImage()
	// The unpacked files are on the disk before the pull answers
	// (image_durability_linux.go). When every blob and snapshot was already
	// durable before the last sync, the boltdb image record update alone needs
	// no OS-disk syncfs.
	if !reused || !allDurable {
		if err := imageSync.Sync(); err != nil {
			return err
		}
	} else {
		imageSyncsSkipped.Add(1)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "Downloaded " + ref + " (" + platforms.Format(want) + ", " + manifest.Digest.String() + ")"})
	return nil
}

// tryReuseLocalEmulatedImage checks whether manifest, its config, every layer
// blob and every committed layer snapshot already exist in containerd. When
// they do, it ensures the pinned image record exists with its labels (letting
// CRI index it when newly created or not yet managed) and reports whether
// every blob and snapshot was already committed strictly before durableBefore.
func (n node) tryReuseLocalEmulatedImage(ctx context.Context, name string, manifest ocispec.Descriptor, labels map[string]string, durableBefore int64) (reused, allDurable bool, err error) {
	if n.content == nil || n.snapshots == nil || n.imageStore == nil || n.images == nil {
		return false, false, nil
	}
	storeCtx := imageMetadataContext(ctx)
	checkBlob := func(desc ocispec.Descriptor) (durable, ok bool) {
		if desc.Digest == "" {
			return false, false
		}
		info, ierr := n.content.Info(storeCtx, &contentapi.InfoRequest{Digest: desc.Digest.String()})
		if ierr != nil || info.GetInfo() == nil {
			return false, false
		}
		if desc.Size > 0 && info.GetInfo().GetSize() != desc.Size {
			return false, false
		}
		created := info.GetInfo().GetCreatedAt()
		return durableBefore > 0 && created != nil && created.AsTime().UnixNano() < durableBefore, true
	}
	allDurable, ok := checkBlob(manifest)
	if !ok {
		return false, false, nil
	}
	manifestDesc := &types.Descriptor{MediaType: manifest.MediaType, Digest: manifest.Digest.String(), Size: manifest.Size}
	rawManifest, rerr := n.readVerifiedImageBlob(storeCtx, manifestDesc, "image manifest")
	if rerr != nil {
		return false, false, nil
	}
	var parsedManifest ocispec.Manifest
	if json.Unmarshal(rawManifest, &parsedManifest) != nil || parsedManifest.Config.Digest == "" {
		return false, false, nil
	}
	if d, ok := checkBlob(parsedManifest.Config); !ok {
		return false, false, nil
	} else {
		allDurable = allDurable && d
	}
	for _, layer := range parsedManifest.Layers {
		if d, ok := checkBlob(layer); !ok {
			return false, false, nil
		} else {
			allDurable = allDurable && d
		}
	}
	configDesc := &types.Descriptor{
		MediaType: parsedManifest.Config.MediaType,
		Digest:    parsedManifest.Config.Digest.String(),
		Size:      parsedManifest.Config.Size,
	}
	rawConfig, rerr := n.readVerifiedImageBlob(storeCtx, configDesc, "image config")
	if rerr != nil {
		return false, false, nil
	}
	var cfg ocispec.Image
	if json.Unmarshal(rawConfig, &cfg) != nil {
		return false, false, nil
	}
	snapCtx := dockerRootFSContext(ctx)
	for _, chain := range identity.ChainIDs(slices.Clone(cfg.RootFS.DiffIDs)) {
		st, serr := n.snapshots.Stat(snapCtx, &snapshots.StatSnapshotRequest{
			Snapshotter: dockerRootFSSnapshotter,
			Key:         chain.String(),
		})
		if serr != nil || st.GetInfo() == nil || st.GetInfo().GetKind() != snapshots.Kind_COMMITTED {
			return false, false, nil
		}
		created := st.GetInfo().GetCreatedAt()
		allDurable = allDurable && durableBefore > 0 && created != nil && created.AsTime().UnixNano() < durableBefore
	}
	// Strip CRI's managed label when creating or forcing a re-index so CRI's
	// image event handler indexes the record and writes its config-ID record.
	createLabels := maps.Clone(labels)
	delete(createLabels, criManagedImage)
	updateRecord := func() error {
		paths := make([]string, 0, len(createLabels)+2)
		paths = append(paths, "target", "labels."+criManagedImage)
		for key := range createLabels {
			paths = append(paths, "labels."+key)
		}
		_, uerr := n.imageStore.Update(storeCtx, &images.UpdateImageRequest{
			Image:      &images.Image{Name: name, Target: manifestDesc, Labels: createLabels},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: paths},
		})
		return uerr
	}
	existing, gerr := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: name})
	if gerr == nil {
		img := existing.GetImage()
		t := img.GetTarget()
		if t.GetDigest() == manifestDesc.Digest && t.GetMediaType() == manifestDesc.MediaType && t.GetSize() == manifestDesc.Size &&
			img.GetLabels()[criManagedImage] == "managed" {
			if lookup, lerr := n.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: name}}); lerr == nil && lookup.GetImage().GetId() != "" {
				return true, allDurable, nil
			}
		}
		if uerr := updateRecord(); uerr != nil {
			if ctx.Err() != nil {
				return false, false, ctx.Err()
			}
			return false, false, nil
		}
		return true, allDurable, nil
	}
	if status.Code(gerr) != codes.NotFound {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		return false, false, nil
	}
	if _, cerr := n.imageStore.Create(storeCtx, &images.CreateImageRequest{
		Image: &images.Image{Name: name, Target: manifestDesc, Labels: createLabels},
	}); cerr != nil {
		if status.Code(cerr) == codes.AlreadyExists {
			if uerr := updateRecord(); uerr == nil {
				return true, allDurable, nil
			}
		}
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		return false, false, nil
	}
	return true, allDurable, nil
}

func manifestPlatform(manifest ocispec.Descriptor, want ocispec.Platform) *ocispec.Platform {
	if manifest.Platform != nil {
		p := platforms.Normalize(*manifest.Platform)
		return &p
	}
	return &want
}

func (n node) labelEmulatedImage(ctx context.Context, name string, labels map[string]string) error {
	storeCtx := imageMetadataContext(ctx)
	current, err := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: name})
	if err != nil {
		return fmt.Errorf("read the pulled image record %s: %w", name, err)
	}
	record := current.GetImage()
	var paths []string
	for key, value := range labels {
		if record.GetLabels()[key] != value {
			paths = append(paths, "labels."+key)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	// The record's own target goes with the labels: containerd decodes the
	// whole image before it applies the mask, and an update without a target
	// panics containerd 2 (a nil descriptor in imageFromProto; seen on a
	// throwaway machine, where it restarted the guest at every boot).
	_, err = n.imageStore.Update(storeCtx, &images.UpdateImageRequest{
		Image:      &images.Image{Name: name, Target: record.GetTarget(), Labels: labels},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: paths},
	})
	if err != nil {
		return fmt.Errorf("label the pulled image record %s: %w", name, err)
	}
	return nil
}

// moveEmulatedTagLabel leaves the tag's label on the image just pulled only:
// the tag means the image it was last pulled as.
func (n node) moveEmulatedTagLabel(ctx context.Context, tag, pinned string) error {
	storeCtx := imageMetadataContext(ctx)
	key := emulatedTagLabel(tag)
	rows, err := n.imageStore.List(storeCtx, &images.ListImagesRequest{Filters: []string{"labels." + strconv.Quote(key)}})
	if err != nil {
		return fmt.Errorf("list the images pulled as %s: %w", tag, err)
	}
	for _, row := range rows.GetImages() {
		if row.GetName() == pinned {
			continue
		}
		// The row's own target goes with the mask, as in labelEmulatedImage.
		// Without it containerd 2 panicked at the second build or pull of a
		// tag for linux/amd64 whose image had changed (the first one's record
		// still carries the tag's label), and every container went with it.
		_, err := n.imageStore.Update(storeCtx, &images.UpdateImageRequest{
			Image:      &images.Image{Name: row.GetName(), Target: row.GetTarget()},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels." + key}},
		})
		if err != nil && status.Code(err) != codes.NotFound {
			return fmt.Errorf("move %s from %s: %w", tag, row.GetName(), err)
		}
	}
	return nil
}

// pointTagAtEmulated names the pulled image by its tag when the tag names
// nothing else that runs natively: no record yet, or an earlier image of
// another platform. A tag naming a native image (a multi-platform index
// pulled with no platform, or an arm64 manifest) keeps it.
// It reports whether it named the image by the tag.
func (n node) pointTagAtEmulated(ctx context.Context, tag string, manifest ocispec.Descriptor) (bool, error) {
	storeCtx := imageMetadataContext(ctx)
	target := &types.Descriptor{MediaType: manifest.MediaType, Digest: manifest.Digest.String(), Size: manifest.Size}
	current, err := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: tag})
	if status.Code(err) == codes.NotFound {
		_, err = n.imageStore.Create(storeCtx, &images.CreateImageRequest{Image: &images.Image{Name: tag, Target: target}})
		if status.Code(err) == codes.AlreadyExists {
			return false, nil // a concurrent pull named it first
		}
		if err != nil {
			return false, fmt.Errorf("tag %s: %w", tag, err)
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read tag %s: %w", tag, err)
	}
	have := current.GetImage().GetTarget()
	if have.GetDigest() == manifest.Digest.String() {
		return false, nil
	}
	// The tag keeps a native image: an index CRI resolves for linux/arm64
	// (its arm64 manifest is here), or an arm64 manifest. An index with no
	// arm64 image here (the record a failed no-platform pull of an
	// amd64-only image leaves, which CRI cannot resolve) names nothing that
	// runs, so the tag takes the amd64 image.
	native, err := n.targetRunsNatively(ctx, have)
	if err != nil || native {
		return false, err
	}
	_, err = n.imageStore.Update(storeCtx, &images.UpdateImageRequest{
		Image:      &images.Image{Name: tag, Target: target},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"target"}},
	})
	if err != nil {
		return false, fmt.Errorf("move tag %s: %w", tag, err)
	}
	return true, nil
}

// targetRunsNatively reports whether a record's target resolves to a native
// image here: an index whose linux/arm64 manifest is in the content store,
// or a manifest whose config names linux/arm64.
func (n node) targetRunsNatively(ctx context.Context, target *types.Descriptor) (bool, error) {
	if !isIndexDescriptor(target.GetMediaType()) {
		return n.recordRunsNatively(ctx, target)
	}
	raw, err := n.readVerifiedImageBlob(imageMetadataContext(ctx), target, "image index")
	var problem apiError
	if errors.As(err, &problem) {
		return false, nil // the index itself is not here
	}
	if err != nil {
		return false, err
	}
	var index ocispec.Index
	if json.Unmarshal(raw, &index) != nil {
		return false, nil
	}
	native := platforms.OnlyStrict(nativePlatform)
	for _, m := range index.Manifests {
		if m.Platform == nil || !isManifestDescriptor(m.MediaType) || !native.Match(platforms.Normalize(*m.Platform)) {
			continue
		}
		_, err := n.readVerifiedImageBlob(imageMetadataContext(ctx), &types.Descriptor{MediaType: m.MediaType, Digest: m.Digest.String(), Size: m.Size}, "image manifest")
		if err == nil {
			return true, nil
		}
		if !errors.As(err, &problem) {
			return false, err
		}
	}
	return false, nil
}

// recordRunsNatively reads a single-manifest record's config platform.
func (n node) recordRunsNatively(ctx context.Context, target *types.Descriptor) (bool, error) {
	ctx = imageMetadataContext(ctx)
	raw, err := n.readVerifiedImageBlob(ctx, target, "image manifest")
	if err != nil {
		return false, err
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil || manifest.Config.Digest == "" {
		return false, fail(http.StatusConflict, "image manifest could not be read")
	}
	raw, err = n.readVerifiedImageBlob(ctx, &types.Descriptor{MediaType: manifest.Config.MediaType, Digest: manifest.Config.Digest.String(), Size: manifest.Config.Size}, "image config")
	if err != nil {
		return false, err
	}
	var config ocispec.Image
	if err := json.Unmarshal(raw, &config); err != nil {
		return false, fail(http.StatusConflict, "image config could not be read")
	}
	return platforms.OnlyStrict(nativePlatform).Match(platforms.Normalize(config.Platform)), nil
}

// awaitEmulatedImage waits for CRI to index the pulled record from
// containerd's image event (it then adds the config-ID record and its
// managed label), so the next request finds the image.
func (n node) awaitEmulatedImage(ctx context.Context, name string) error {
	return waitForDockerImageIndex(ctx, func(visible context.Context) (bool, error) {
		record, err := n.imageStore.Get(imageMetadataContext(visible), &images.GetImageRequest{Name: name})
		if err != nil {
			return false, err
		}
		if record.GetImage().GetLabels()[criManagedImage] != "managed" {
			return false, nil
		}
		lookup, err := n.images.ImageStatus(visible, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: name}})
		return lookup.GetImage().GetId() != "", err
	})
}

// pullPlatform is a transfer-service pull of what source names at its
// registry (one manifest by digest, or a tag) into a record named name,
// unpacked for platform. Credentials, when the request carries them, go to
// source's registry only.
func (p dockerRegistryPusher) pullPlatform(ctx context.Context, source, name string, platform ocispec.Platform, auth *cri.AuthConfig, labels map[string]string) error {
	if p.transfer == nil || p.streams == nil {
		return status.Error(codes.Unavailable, "containerd image transfer is unavailable")
	}
	named, err := reference.ParseNormalizedNamed(source)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(imageMetadataContext(ctx))
	defer cancel()
	resolver := &transfer.RegistryResolver{HostDir: registryHostDir()}
	credentials := registryPushCredentials{kind: transfer.AuthType_NONE}
	if auth != nil {
		switch {
		case auth.GetIdentityToken() != "":
			credentials = registryPushCredentials{kind: transfer.AuthType_REFRESH, secret: auth.GetIdentityToken()}
		case auth.GetUsername() != "" || auth.GetPassword() != "":
			credentials = registryPushCredentials{kind: transfer.AuthType_CREDENTIALS, username: auth.GetUsername(), secret: auth.GetPassword()}
		}
	}
	authDone := make(chan error, 1)
	if credentials.kind != transfer.AuthType_NONE {
		resolver.AuthStream = "docker-pull-auth-" + rand.Text()
		stream, err := p.openStream(ctx, resolver.AuthStream)
		if err != nil {
			return err
		}
		registry := pushRegistryHost(reference.Domain(named))
		go func() {
			err := serveRegistryCredentials(stream, registry, credentials)
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				err = nil
			}
			authDone <- err
		}()
	} else {
		authDone <- nil
	}
	from, err := registryPushAny(&transfer.OCIRegistry{Reference: named.String(), Resolver: resolver})
	if err != nil {
		return err
	}
	pl := &types.Platform{OS: platform.OS, Architecture: platform.Architecture, Variant: platform.Variant}
	destination, err := registryPushAny(&transfer.ImageStore{
		Name: name, Labels: labels, Platforms: []*types.Platform{pl},
		Unpacks: []*transfer.UnpackConfiguration{{Platform: pl, Snapshotter: dockerRootFSSnapshotter}},
	})
	if err != nil {
		return err
	}
	started := time.Now()
	_, err = p.transfer.Transfer(ctx, &transferapi.TransferRequest{Source: from, Destination: destination})
	cancel()
	if authErr := <-authDone; err == nil && authErr != nil {
		err = authErr
	}
	if err == nil {
		log.Printf("pulled %s as %s for %s in %s", named, name, platforms.Format(platform), time.Since(started).Round(time.Millisecond))
	}
	return err
}

// serveRegistryCredentials answers containerd's credential requests during a
// transfer with the request's credentials, for their registry only.
func serveRegistryCredentials(stream streaming.Streaming_StreamClient, registry string, credentials registryPushCredentials) error {
	for {
		message, err := stream.Recv()
		if err != nil {
			return err
		}
		var request transfer.AuthRequest
		if err := unmarshalRegistryPushAny(message, &request); err != nil {
			return err
		}
		response := &transfer.AuthResponse{}
		if pushRegistryHost(request.GetHost()) == registry {
			response.AuthType = credentials.kind
			response.Username = credentials.username
			response.Secret = credentials.secret
		}
		message, err = registryPushAny(response)
		if err != nil {
			return err
		}
		if err := stream.Send(message); err != nil {
			return err
		}
	}
}

// dockerPlatformImageStatus resolves a create's image for the platform it
// names (nil: none, and the reference resolves as it always has). An image of
// another platform under the same reference is looked up by what an emulated
// pull recorded (emulatedAlternative). A reference that names only an image of
// another platform is Docker's not-found, so `docker run --platform` pulls
// the right one and tries again.
func (n node) dockerPlatformImageStatus(ctx context.Context, ref string, want *ocispec.Platform) (*cri.ImageStatusResponse, error) {
	img, err := n.dockerImageStatus(ctx, ref, true)
	if err != nil || want == nil {
		return img, err
	}
	var found *ocispec.Platform
	if img.GetImage().GetId() != "" {
		have, ok := imagePlatform(img)
		if !ok || platformMatches(*want, have) {
			return img, nil
		}
		found = &have
	}
	alternative, err := n.emulatedAlternative(ctx, ref, *want)
	if err != nil {
		return nil, err
	}
	if alternative != "" {
		other, err := n.dockerImageStatus(ctx, alternative, true)
		if err != nil {
			return nil, err
		}
		if other.GetImage().GetId() != "" {
			if have, ok := imagePlatform(other); !ok || platformMatches(*want, have) {
				return other, nil
			}
		}
	}
	if found != nil {
		return nil, fail(http.StatusNotFound, "image with reference "+ref+" was found but does not match the specified platform: wanted "+
			platforms.Format(*want)+", actual: "+platforms.Format(*found))
	}
	return &cri.ImageStatusResponse{}, nil
}

// emulatedAlternative names the local image of platform want that ref means,
// "" when there is none: for a tag, the image last pulled by that tag for
// want, else want's entry of the index the tag names; for a digest, the image
// pulled for want from that index, else want's entry of that index when it
// is local. An image ID names one image and has no alternative.
func (n node) emulatedAlternative(ctx context.Context, ref string, want ocispec.Platform) (string, error) {
	if possibleImageID.MatchString(ref) || bareHexImageTag(ref) != nil {
		return "", nil
	}
	parsed, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", nil
	}
	named := reference.TagNameOnly(parsed)
	storeCtx := imageMetadataContext(ctx)
	var filter string
	if digested, ok := named.(reference.Canonical); ok {
		filter = "labels." + strconv.Quote(emulatedIndexLabel) + "==" + strconv.Quote(digested.Digest().String())
	} else if tagged, ok := named.(reference.NamedTagged); ok {
		filter = "labels." + strconv.Quote(emulatedTagLabel(tagged.String()))
	}
	if filter != "" {
		rows, err := n.imageStore.List(storeCtx, &images.ListImagesRequest{Filters: []string{filter}})
		if err != nil {
			return "", fmt.Errorf("look up the %s image of %s: %w", platforms.Format(want), ref, err)
		}
		for _, row := range rows.GetImages() {
			p, err := platforms.Parse(row.GetLabels()[emulatedPlatformLabel])
			if err != nil || !platformMatches(want, p) {
				continue
			}
			if candidate, err := reference.ParseNormalizedNamed(row.GetName()); err == nil && candidate.Name() == named.Name() {
				return row.GetName(), nil
			}
		}
	}
	// The index the reference names, when it is local, lists want's manifest.
	record, err := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: named.String()})
	if status.Code(err) == codes.NotFound {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the image record %s: %w", named, err)
	}
	target := record.GetImage().GetTarget()
	if !isIndexDescriptor(target.GetMediaType()) {
		return "", nil
	}
	raw, err := n.readVerifiedImageBlob(storeCtx, target, "image index")
	if err != nil {
		var problem apiError
		if errors.As(err, &problem) {
			return "", nil
		}
		return "", err
	}
	var index ocispec.Index
	if json.Unmarshal(raw, &index) != nil {
		return "", nil
	}
	matcher := platforms.Only(want)
	var pick *ocispec.Descriptor
	for i := range index.Manifests {
		m := &index.Manifests[i]
		if m.Platform != nil && isManifestDescriptor(m.MediaType) && matcher.Match(platforms.Normalize(*m.Platform)) &&
			(pick == nil || matcher.Less(platforms.Normalize(*m.Platform), platforms.Normalize(*pick.Platform))) {
			pick = m
		}
	}
	if pick == nil {
		return "", nil
	}
	name := named.Name() + "@" + pick.Digest.String()
	if _, err := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: name}); err != nil {
		if status.Code(err) == codes.NotFound {
			return "", nil
		}
		return "", fmt.Errorf("read the image record %s: %w", name, err)
	}
	return name, nil
}
