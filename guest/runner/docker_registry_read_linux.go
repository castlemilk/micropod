package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/containerd/errdefs"
	"github.com/containerd/containerd/remotes/docker"
	"github.com/distribution/reference"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Registry reads for Micropod's docker command (`docker buildx imagetools
// inspect`). buildx reads a registry itself, with the logins of the docker
// configuration; Micropod's docker command sends a login Micropod keeps only
// to this engine (dockercli/internal/cli/registry.go), so it reads through
// the engine, with the X-Registry-Auth a pull sends, and the engine reads
// with the resolver, hosts directory and TLS rules its pulls use
// (newRegistryResolver). Dockerd has no such route: GET /distribution/{name}/json
// answers a descriptor and platforms, not the manifest's bytes, which
// `--raw` prints and its callers hash.
//
//   - GET /micropod/registry/manifest?ref=REF: the manifest or index REF
//     names (a tag, or a digest), byte for byte as the registry serves it.
//     Content-Type is the media type the registry named; Docker-Content-Digest
//     the digest.
//   - GET /micropod/registry/blob?ref=REPO@DIGEST&size=N: a blob of REPO (an
//     image config, an attestation's statement), by digest.
//
// Both only read and are no stronger than a pull: nothing is stored; each
// answer is checked against its digest and is at most registryManifestLimit
// bytes; the HTTP client follows no redirect from HTTPS to anything else or
// to a loopback, link-local or unspecified address, and reads no answer
// beyond the limit; the manifest route answers only a manifest or an index;
// reads in flight are bounded (registryReads), and so is writing an answer
// (registryWriteTimeout). A family socket serves them as it serves a pull
// (delegatedRoute), with the request's own login.
const (
	registryManifestRoute = "micropod/registry/manifest"
	registryBlobRoute     = "micropod/registry/blob"
	// registryReadTimeout bounds one read, the registry's token exchange
	// included.
	registryReadTimeout = 2 * time.Minute
)

var (
	// registryReads bounds the reads in flight, each holding up to
	// registryManifestLimit bytes until its answer is written: 8 on the
	// engine and 2 for each socket's owner (registryReadOwner); a waiter is
	// turned away after 5 s.
	registryReads = newRegistryReadSlots(8, 2, 5*time.Second)
	// registryWriteTimeout bounds writing one answer: a client that stops
	// reading frees its slot.
	registryWriteTimeout = 30 * time.Second
)

// A build's `ADD <url>` fetches any URL a job names today, so these reads
// give a job nothing new. If URL sources in builds are ever restricted for
// job sockets, restrict these routes the same way.
func init() { extraRoutes = append(extraRoutes, registryReadRoutes) }

// registryReadRoute reports whether path is one of the registry reads.
func registryReadRoute(path string) bool {
	return path == registryManifestRoute || path == registryBlobRoute
}

// registryReadResolver reads registries for the read routes with the
// hardened client (hardenRegistryReadClient); pulls do not use it.
type registryReadResolver interface {
	readResolve(ctx context.Context, ref string, auth *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error)
	// readFetcher fetches a repository's content by descriptor, with no
	// reference resolved first: an image config has no manifest.
	readFetcher(ctx context.Context, ref string, auth *cri.AuthConfig) (registryFetch, error)
}

func (dockerRegistryResolver) readResolve(ctx context.Context, ref string, auth *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ocispec.Descriptor{}, nil, err
	}
	resolver := newRegistryResolver(ctx, named, auth, hardenRegistryReadClient)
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

func (dockerRegistryResolver) readFetcher(ctx context.Context, ref string, auth *cri.AuthConfig) (registryFetch, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return nil, err
	}
	fetcher, err := newRegistryResolver(ctx, named, auth, hardenRegistryReadClient).Fetcher(ctx, named.String())
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, desc ocispec.Descriptor) ([]byte, error) {
		return fetchRegistryBlob(ctx, fetcher, desc)
	}, nil
}

// hardenRegistryReadClient is each HTTP client of a registry read: the
// redirects it follows (registryReadRedirects), and no answer read beyond
// the limit, an error body included (containerd decodes one whole).
func hardenRegistryReadClient(c *http.Client) error {
	c.CheckRedirect = registryReadRedirects.check
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	c.Transport = cappedTransport{base: base, limit: registryManifestLimit + 1}
	return nil
}

// redirectRule is what one of the engine's own registry exchanges follows:
// at most max redirects, none carrying credentials, none from HTTPS to
// anything else, none to a loopback, link-local or unspecified address that
// is not the host first asked, and with sameHost none off that host.
type redirectRule struct {
	max      int
	sameHost bool
}

var (
	// loginRedirects: a login's exchanges stay on their origin.
	loginRedirects = redirectRule{max: 5, sameHost: true}
	// registryReadRedirects: a read may follow a registry to its blob
	// store on another host, up to containerd's 10 redirects.
	registryReadRedirects = redirectRule{max: 10}
)

func (rule redirectRule) check(req *http.Request, via []*http.Request) error {
	first := via[0].URL
	switch {
	case len(via) >= rule.max:
		return fmt.Errorf("stopped after %d redirects", rule.max)
	case req.URL.User != nil:
		return errors.New("refused a redirect that carries credentials")
	case first.Scheme == "https" && req.URL.Scheme != "https":
		return fmt.Errorf("refused a redirect from HTTPS to %s", req.URL.Redacted())
	case strings.EqualFold(req.URL.Host, first.Host):
		return nil
	case rule.sameHost:
		return fmt.Errorf("refused a redirect off %s", first.Host)
	case internalHost(req.URL.Hostname()):
		return fmt.Errorf("refused a redirect to %s, an address a registry read does not reach", req.URL.Host)
	}
	return nil
}

// internalHost reports a loopback, link-local or unspecified address, or a
// name that is one by definition (localhost). A name that resolves to one
// is not caught here.
func internalHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsUnspecified())
}

// cappedTransport reads no answer beyond limit bytes.
type cappedTransport struct {
	base  http.RoundTripper
	limit int64
}

func (t cappedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err == nil {
		resp.Body = &cappedBody{ReadCloser: resp.Body, left: t.limit, limit: t.limit}
	}
	return resp, err
}

// cappedBody is an answer of at most limit bytes: one more is an error, so
// a cut answer never passes for a whole one.
type cappedBody struct {
	io.ReadCloser
	left, limit int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.left == 0 {
		var one [1]byte
		n, err := b.ReadCloser.Read(one[:])
		if n > 0 {
			return 0, fmt.Errorf("the registry's answer is more than %d bytes", b.limit)
		}
		return 0, err
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}

func registryReadRoutes(s *dockerEngine, w http.ResponseWriter, r *http.Request, method, path string) (bool, error) {
	if !registryReadRoute(path) {
		return false, nil
	}
	if method != http.MethodGet {
		return true, fail(http.StatusMethodNotAllowed, "the registry reads answer GET")
	}
	ref := r.URL.Query().Get("ref")
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return true, fail(http.StatusBadRequest, "invalid reference "+strconv.Quote(ref)+": "+err.Error())
	}
	named = reference.TagNameOnly(named)
	auth, err := registryPullCredentials(w, r, named.String())
	if err != nil {
		return true, err
	}
	reader, ok := s.node.registry.(registryReadResolver)
	if !ok {
		return true, fail(http.StatusServiceUnavailable, "the engine cannot read registries: its registry client is unavailable")
	}
	release, err := registryReads.acquire(r.Context(), registryReadOwner(r.Context()))
	if err != nil {
		return true, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), registryReadTimeout)
	defer cancel()
	if path == registryManifestRoute {
		return true, serveRegistryManifest(ctx, w, reader, named, auth)
	}
	return true, serveRegistryBlob(ctx, w, r, reader, named, auth)
}

// registryReadOwner is whom a read counts against: a family socket's
// container, else the family a request on the machine's socket names, else
// the machine's own requests ("").
func registryReadOwner(ctx context.Context) string {
	if v := viewerOf(ctx); v != "" {
		return "viewer " + v
	}
	if f := requestFamilyOf(ctx); f != "" {
		return "family " + f
	}
	return ""
}

func serveRegistryManifest(ctx context.Context, w http.ResponseWriter, reader registryReadResolver, named reference.Named,
	auth *cri.AuthConfig) error {
	root, fetch, err := reader.readResolve(ctx, named.String(), auth)
	if err != nil {
		return registryReadError(err)
	}
	data, err := fetch(ctx, root)
	if err != nil {
		return registryReadError(err)
	}
	if !registryManifest(root.MediaType, data) {
		mediaType := root.MediaType
		if mediaType == "" {
			mediaType = "no media type"
		}
		return fail(http.StatusBadGateway, fmt.Sprintf("the registry answered %s for %s, which is not an image manifest or index",
			mediaType, named))
	}
	writeRegistryContent(w, root.MediaType, root.Digest.String(), data)
	return nil
}

// registryManifest reports an image manifest or index: by its media type,
// or, when the registry named only application/json or nothing, by what the
// bytes are.
func registryManifest(mediaType string, data []byte) bool {
	if isIndexDescriptor(mediaType) || isManifestDescriptor(mediaType) {
		return true
	}
	if mediaType != "" && mediaType != "application/json" {
		return false
	}
	var body struct {
		SchemaVersion int             `json:"schemaVersion"`
		MediaType     string          `json:"mediaType"`
		Manifests     json.RawMessage `json:"manifests"`
		Config        json.RawMessage `json:"config"`
	}
	if json.Unmarshal(data, &body) != nil {
		return false
	}
	if body.MediaType != "" {
		return isIndexDescriptor(body.MediaType) || isManifestDescriptor(body.MediaType)
	}
	return body.SchemaVersion == 2 && (body.Manifests != nil || body.Config != nil)
}

func serveRegistryBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, reader registryReadResolver,
	named reference.Named, auth *cri.AuthConfig) error {
	digested, ok := named.(reference.Digested)
	if !ok {
		return fail(http.StatusBadRequest, "a blob is read by digest, and "+named.String()+" names none")
	}
	size, err := strconv.ParseInt(r.URL.Query().Get("size"), 10, 64)
	if err != nil || size <= 0 || size > registryManifestLimit {
		return fail(http.StatusBadRequest, fmt.Sprintf("size must be a blob's size, 1 to %d bytes", registryManifestLimit))
	}
	fetch, err := reader.readFetcher(ctx, named.String(), auth)
	if err != nil {
		return registryReadError(err)
	}
	// A media type that is no manifest's: containerd's fetcher then asks the
	// repository's blobs, where a config is.
	data, err := fetch(ctx, ocispec.Descriptor{MediaType: "application/octet-stream", Digest: digested.Digest(), Size: size})
	if err != nil {
		return registryReadError(err)
	}
	writeRegistryContent(w, "application/octet-stream", digested.Digest().String(), data)
	return nil
}

// writeRegistryContent answers what the registry served, unchanged, within
// registryWriteTimeout. A media type the registry left empty stays empty:
// net/http would otherwise guess one from the bytes.
func writeRegistryContent(w http.ResponseWriter, mediaType, digest string, data []byte) {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(registryWriteTimeout))
	defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	h := w.Header()
	h["Content-Type"] = []string{mediaType}
	h.Set("Docker-Content-Digest", digest)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// registryReadError keeps the registry's own words (`<ref>: not found`, as
// buildx prints them) under a status a client can act on.
func registryReadError(err error) error {
	var problem apiError
	msg := err.Error()
	switch {
	case errors.As(err, &problem):
		return err
	case errdefs.IsNotFound(err) || status.Code(err) == codes.NotFound:
		return fail(http.StatusNotFound, msg)
	case errors.Is(err, docker.ErrInvalidAuthorization) || strings.Contains(msg, "401 Unauthorized"):
		// Docker Hub's "pull access denied, repository does not exist or
		// may require authorization" among them.
		return fail(http.StatusUnauthorized, msg)
	case strings.Contains(msg, "403 Forbidden"):
		return fail(http.StatusForbidden, msg)
	default:
		return err
	}
}

// registryReadSlots bounds the registry reads in flight: on the engine, and
// per owner, so that no one socket takes every slot.
type registryReadSlots struct {
	global chan struct{}
	perKey int
	wait   time.Duration

	mu   sync.Mutex
	keys map[string]*registryReadKey
}

type registryReadKey struct {
	slots chan struct{}
	users int
}

func newRegistryReadSlots(global, perKey int, wait time.Duration) *registryReadSlots {
	return &registryReadSlots{global: make(chan struct{}, global), perKey: perKey, wait: wait,
		keys: map[string]*registryReadKey{}}
}

// acquire takes one of key's slots and one of the engine's, waiting at most
// s.wait in all and no longer than ctx; release gives both back.
func (s *registryReadSlots) acquire(ctx context.Context, key string) (release func(), err error) {
	s.mu.Lock()
	k := s.keys[key]
	if k == nil {
		k = &registryReadKey{slots: make(chan struct{}, s.perKey)}
		s.keys[key] = k
	}
	k.users++
	s.mu.Unlock()
	leave := func() {
		s.mu.Lock()
		if k.users--; k.users == 0 {
			delete(s.keys, key)
		}
		s.mu.Unlock()
	}
	timer := time.NewTimer(s.wait)
	defer timer.Stop()
	select {
	case k.slots <- struct{}{}:
	case <-timer.C:
		leave()
		return nil, fail(http.StatusTooManyRequests,
			fmt.Sprintf("%d registry reads of this socket are already in flight; try again", s.perKey))
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
	select {
	case s.global <- struct{}{}:
	case <-timer.C:
		<-k.slots
		leave()
		return nil, fail(http.StatusServiceUnavailable,
			fmt.Sprintf("the engine is serving %d registry reads, as many as it serves at once; try again", cap(s.global)))
	case <-ctx.Done():
		<-k.slots
		leave()
		return nil, ctx.Err()
	}
	return func() {
		<-s.global
		<-k.slots
		leave()
	}, nil
}

// inFlight is the number of reads holding a slot.
func (s *registryReadSlots) inFlight() int { return len(s.global) }
