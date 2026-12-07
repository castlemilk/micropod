package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/containerd/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// readRegistry is a registry as containerd's resolver presents it: roots by
// reference, content by digest (checked as fetchRegistryBlob checks it), and
// the login each read carried.
type readRegistry struct {
	roots map[string]ocispec.Descriptor
	blobs map[digest.Digest][]byte
	err   error
	auths []*cri.AuthConfig
	refs  []string
}

func (r *readRegistry) resolve(_ context.Context, ref string, auth *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error) {
	r.auths, r.refs = append(r.auths, auth), append(r.refs, ref)
	if r.err != nil {
		return ocispec.Descriptor{}, nil, r.err
	}
	root, ok := r.roots[ref]
	if !ok {
		return ocispec.Descriptor{}, nil, fmt.Errorf("%s: %w", ref, errdefs.ErrNotFound)
	}
	return root, r.fetch, nil
}

func (r *readRegistry) fetcher(_ context.Context, ref string, auth *cri.AuthConfig) (registryFetch, error) {
	r.auths, r.refs = append(r.auths, auth), append(r.refs, ref)
	return r.fetch, nil
}

func (r *readRegistry) fetch(_ context.Context, d ocispec.Descriptor) ([]byte, error) {
	b, ok := r.blobs[d.Digest]
	if !ok {
		return nil, fmt.Errorf("%s: %w", d.Digest, errdefs.ErrNotFound)
	}
	if int64(len(b)) != d.Size {
		return nil, fmt.Errorf("%s does not match the registry's descriptor", d.Digest)
	}
	return b, nil
}

func (r *readRegistry) put(ref, mediaType string, b []byte) ocispec.Descriptor {
	d := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(b), Size: int64(len(b))}
	r.blobs[d.Digest] = b
	if ref != "" {
		r.roots[ref] = d
	}
	return d
}

func newReadRegistry() *readRegistry {
	return &readRegistry{roots: map[string]ocispec.Descriptor{}, blobs: map[digest.Digest][]byte{}}
}

func registryRead(s *dockerEngine, route string, query url.Values, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1.47/micropod/registry/"+route+"?"+query.Encode(), nil)
	if auth != "" {
		req.Header.Set("X-Registry-Auth", base64.URLEncoding.EncodeToString([]byte(auth)))
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// The manifest route answers what the registry served, byte for byte, with
// the media type the registry named (a Docker manifest list here, where a
// client might expect an OCI index) and its digest; a short name is read as
// docker reads it, and a digest reference by its digest.
func TestRegistryManifestReadIsTheRegistrysBytes(t *testing.T) {
	reg := newReadRegistry()
	list := []byte("{\n   \"schemaVersion\": 2,\n   \"mediaType\": \"application/vnd.docker.distribution.manifest.list.v2+json\",\n   \"manifests\": []\n}")
	root := reg.put("registry.example/team/app:1", "application/vnd.docker.distribution.manifest.list.v2+json", list)
	reg.roots["registry.example/team/app@"+root.Digest.String()] = root
	index := reg.put("docker.io/library/alpine:latest", ocispec.MediaTypeImageIndex, []byte(`{"schemaVersion":2,"manifests":[]}`))
	s := &dockerEngine{node: node{registry: reg}}
	for _, tc := range []struct {
		ref  string
		want ocispec.Descriptor
		body []byte
	}{
		{"registry.example/team/app:1", root, list},
		{"registry.example/team/app@" + root.Digest.String(), root, list},
		{"alpine", index, reg.blobs[index.Digest]},
	} {
		rec := registryRead(s, "manifest", url.Values{"ref": {tc.ref}}, "")
		if rec.Code != http.StatusOK || rec.Body.String() != string(tc.body) {
			t.Fatalf("%s: %d %q", tc.ref, rec.Code, rec.Body)
		}
		h := rec.Result().Header
		if h.Get("Content-Type") != tc.want.MediaType || h.Get("Docker-Content-Digest") != tc.want.Digest.String() ||
			h.Get("Content-Length") != strconv.Itoa(len(tc.body)) {
			t.Fatalf("%s: headers %v", tc.ref, h)
		}
	}
	if got := strings.Join(reg.refs, " "); got != "registry.example/team/app:1 registry.example/team/app@"+root.Digest.String()+
		" docker.io/library/alpine:latest" {
		t.Fatalf("resolved %s", got)
	}
	// A media type the registry left empty stays empty: nothing guesses one.
	reg.put("registry.example/team/bare:1", "", []byte(`{"schemaVersion":2}`))
	rec := registryRead(s, "manifest", url.Values{"ref": {"registry.example/team/bare:1"}}, "")
	if ct, ok := rec.Result().Header["Content-Type"]; rec.Code != http.StatusOK || !ok || ct[0] != "" {
		t.Fatalf("a bare answer: %d %v", rec.Code, rec.Result().Header)
	}
}

// A read carries the request's own login to the reference's registry, as a
// pull does; a login for another registry is refused, and the registry's
// refusals keep its words under a status the client can act on.
func TestRegistryReadsTakeThePullsLoginAndKeepTheRegistrysWords(t *testing.T) {
	reg := newReadRegistry()
	reg.put("registry.example/team/private:1", ocispec.MediaTypeImageManifest, []byte(`{"schemaVersion":2}`))
	s := &dockerEngine{node: node{registry: reg}}
	ref := url.Values{"ref": {"registry.example/team/private:1"}}
	rec := registryRead(s, "manifest", ref, `{"username":"ok-user","password":"ok-pass","serveraddress":"registry.example"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if a := reg.auths[len(reg.auths)-1]; a == nil || a.GetUsername() != "ok-user" || a.GetPassword() != "ok-pass" {
		t.Fatalf("the read carried %v", a)
	}
	registryRead(s, "manifest", ref, "")
	if a := reg.auths[len(reg.auths)-1]; a != nil {
		t.Fatalf("an anonymous read carried %v", a)
	}
	rec = registryRead(s, "manifest", ref, `{"username":"ok-user","password":"ok-pass","serveraddress":"other.example"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "does not match the image repository") {
		t.Fatalf("another registry's login: %d %s", rec.Code, rec.Body)
	}
	for _, tc := range []struct {
		err  error
		code int
	}{
		{nil, http.StatusNotFound},
		{errors.New("unexpected status from HEAD request to https://registry.example/v2/team/missing/manifests/1: 401 Unauthorized"), http.StatusUnauthorized},
		{errors.New("unexpected status from HEAD request to https://registry.example/v2/team/missing/manifests/1: 403 Forbidden"), http.StatusForbidden},
	} {
		reg.err = tc.err
		rec := registryRead(s, "manifest", url.Values{"ref": {"registry.example/team/missing:1"}}, "")
		want := "registry.example/team/missing:1: not found"
		if tc.err != nil {
			want = tc.err.Error()
		}
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%v: %d %s", tc.err, rec.Code, rec.Body)
		}
	}
	reg.err = nil
	if rec := registryRead(s, "manifest", url.Values{"ref": {"Not/A/Valid:Ref"}}, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("an invalid reference: %d %s", rec.Code, rec.Body)
	}
}

// The blob route reads a blob (an image config) by digest and size, bounded
// as a manifest is; it resolves nothing.
func TestRegistryBlobReadIsByDigestAndBounded(t *testing.T) {
	reg := newReadRegistry()
	config := reg.put("", ocispec.MediaTypeImageConfig, []byte(`{"architecture":"amd64","os":"linux"}`))
	s := &dockerEngine{node: node{registry: reg}}
	ref := "registry.example/team/app@" + config.Digest.String()
	rec := registryRead(s, "blob", url.Values{"ref": {ref}, "size": {strconv.FormatInt(config.Size, 10)}}, "")
	if rec.Code != http.StatusOK || rec.Body.String() != string(reg.blobs[config.Digest]) ||
		rec.Result().Header.Get("Docker-Content-Digest") != config.Digest.String() {
		t.Fatalf("%d %s %v", rec.Code, rec.Body, rec.Result().Header)
	}
	if strings.Join(reg.refs, " ") != ref {
		t.Fatalf("a blob read resolved %v", reg.refs)
	}
	for _, q := range []url.Values{
		{"ref": {"registry.example/team/app:1"}, "size": {"10"}},
		{"ref": {ref}},
		{"ref": {ref}, "size": {"0"}},
		{"ref": {ref}, "size": {strconv.Itoa(registryManifestLimit + 1)}},
	} {
		if rec := registryRead(s, "blob", q, ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("%v: %d %s", q, rec.Code, rec.Body)
		}
	}
	if rec := registryRead(s, "blob", url.Values{"ref": {ref}, "size": {"3"}}, ""); rec.Code == http.StatusOK {
		t.Fatalf("a size that is not the blob's: %d %s", rec.Code, rec.Body)
	}
}

// A family socket serves the reads as it serves a pull; they only read, so
// no other method reaches them.
func TestFamilySocketsServeRegistryReads(t *testing.T) {
	for _, path := range []string{"/v1.47/micropod/registry/manifest", "/micropod/registry/blob"} {
		if !delegatedRoute(http.MethodGet, path) || delegatedRoute(http.MethodPost, path) {
			t.Fatalf("%s: GET served %v, POST served %v", path, delegatedRoute(http.MethodGet, path),
				delegatedRoute(http.MethodPost, path))
		}
	}
	reg := newReadRegistry()
	reg.put("registry.example/team/app:1", ocispec.MediaTypeImageIndex, []byte(`{"schemaVersion":2,"manifests":[]}`))
	s := &dockerEngine{node: node{registry: reg}}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1.47/micropod/registry/manifest?ref=registry.example%2Fteam%2Fapp%3A1", nil)
	delegatedAPI{s}.ServeHTTP(rec, req.WithContext(withViewer(context.Background(), "owner")))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"schemaVersion":2,"manifests":[]}` {
		t.Fatalf("on a family socket: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	handled, err := registryReadRoutes(s, rec, httptest.NewRequest(http.MethodPost, "/micropod/registry/manifest?ref=alpine", nil),
		http.MethodPost, registryManifestRoute)
	var problem apiError
	if !handled || !errors.As(err, &problem) || problem.code != http.StatusMethodNotAllowed || len(reg.refs) != 1 {
		t.Fatalf("a POST: %v %v, resolved %v", handled, err, reg.refs)
	}
}
