package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/containerd/errdefs"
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
// Both only read: nothing is stored, each answer is checked against its
// digest and is at most registryManifestLimit bytes, and a family socket
// serves them as it serves a pull (delegatedRoute), with the request's own
// login.
const (
	registryManifestRoute = "micropod/registry/manifest"
	registryBlobRoute     = "micropod/registry/blob"
	// registryReadTimeout bounds one read, the registry's token exchange
	// included.
	registryReadTimeout = 2 * time.Minute
)

func init() { extraRoutes = append(extraRoutes, registryReadRoutes) }

// registryReadRoute reports whether path is one of the registry reads.
func registryReadRoute(path string) bool {
	return path == registryManifestRoute || path == registryBlobRoute
}

// registryBlobFetcher fetches a repository's content by descriptor, with no
// reference resolved first.
type registryBlobFetcher interface {
	fetcher(ctx context.Context, ref string, auth *cri.AuthConfig) (registryFetch, error)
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
	if s.node.registry == nil {
		return true, fail(http.StatusServiceUnavailable, "the engine cannot read registries: its registry client is unavailable")
	}
	ctx, cancel := context.WithTimeout(r.Context(), registryReadTimeout)
	defer cancel()
	if path == registryManifestRoute {
		return true, s.serveRegistryManifest(ctx, w, named, auth)
	}
	return true, s.serveRegistryBlob(ctx, w, r, named, auth)
}

func (s *dockerEngine) serveRegistryManifest(ctx context.Context, w http.ResponseWriter, named reference.Named, auth *cri.AuthConfig) error {
	root, fetch, err := s.node.registry.resolve(ctx, named.String(), auth)
	if err != nil {
		return registryReadError(err)
	}
	data, err := fetch(ctx, root)
	if err != nil {
		return registryReadError(err)
	}
	writeRegistryContent(w, root.MediaType, root.Digest.String(), data)
	return nil
}

func (s *dockerEngine) serveRegistryBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, named reference.Named, auth *cri.AuthConfig) error {
	digested, ok := named.(reference.Digested)
	if !ok {
		return fail(http.StatusBadRequest, "a blob is read by digest, and "+named.String()+" names none")
	}
	size, err := strconv.ParseInt(r.URL.Query().Get("size"), 10, 64)
	if err != nil || size <= 0 || size > registryManifestLimit {
		return fail(http.StatusBadRequest, fmt.Sprintf("size must be a blob's size, 1 to %d bytes", registryManifestLimit))
	}
	blobs, ok := s.node.registry.(registryBlobFetcher)
	if !ok {
		return fail(http.StatusServiceUnavailable, "the engine cannot read registry blobs: its registry client is unavailable")
	}
	fetch, err := blobs.fetcher(ctx, named.String(), auth)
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

// writeRegistryContent answers what the registry served, unchanged. A media
// type the registry left empty stays empty: net/http would otherwise guess
// one from the bytes.
func writeRegistryContent(w http.ResponseWriter, mediaType, digest string, data []byte) {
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
	case strings.Contains(msg, "401 Unauthorized"):
		return fail(http.StatusUnauthorized, msg)
	case strings.Contains(msg, "403 Forbidden"):
		return fail(http.StatusForbidden, msg)
	default:
		return err
	}
}
