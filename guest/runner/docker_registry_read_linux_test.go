package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/errdefs"
	"github.com/containerd/containerd/remotes/docker"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// readRegistry is a registry as containerd's resolver presents it: roots by
// reference, content by digest (checked as fetchRegistryBlob checks it), and
// the login each read carried. A read waits for block, when set.
type readRegistry struct {
	roots map[string]ocispec.Descriptor
	blobs map[digest.Digest][]byte
	err   error
	block chan struct{}

	mu    sync.Mutex
	auths []*cri.AuthConfig
	refs  []string
}

func (r *readRegistry) asked(ref string, auth *cri.AuthConfig) {
	r.mu.Lock()
	r.auths, r.refs = append(r.auths, auth), append(r.refs, ref)
	r.mu.Unlock()
	if r.block != nil {
		<-r.block
	}
}

// resolve is a pull's; the reads use readResolve.
func (r *readRegistry) resolve(ctx context.Context, ref string, auth *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error) {
	return r.readResolve(ctx, ref, auth)
}

func (r *readRegistry) readResolve(_ context.Context, ref string, auth *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error) {
	r.asked(ref, auth)
	if r.err != nil {
		return ocispec.Descriptor{}, nil, r.err
	}
	root, ok := r.roots[ref]
	if !ok {
		return ocispec.Descriptor{}, nil, fmt.Errorf("%s: %w", ref, errdefs.ErrNotFound)
	}
	return root, r.fetch, nil
}

func (r *readRegistry) readFetcher(_ context.Context, ref string, auth *cri.AuthConfig) (registryFetch, error) {
	r.asked(ref, auth)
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
	reg.put("registry.example/team/bare:1", "", []byte(`{"schemaVersion":2,"manifests":[]}`))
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
		// Docker Hub's answer for a repository that is private or missing.
		{fmt.Errorf("pull access denied, repository does not exist or may require authorization: server message: "+
			"insufficient_scope: authorization failed: %w", docker.ErrInvalidAuthorization), http.StatusUnauthorized},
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

// The manifest route answers only an image manifest or index: by media
// type, or, for a registry that names application/json or nothing, by what
// the bytes are. Anything else (a web page a redirect led to) is a 502.
func TestTheManifestRouteAnswersOnlyManifests(t *testing.T) {
	reg := newReadRegistry()
	reg.put("registry.example/team/page:1", "text/html", []byte("<html>a sign-in page</html>"))
	reg.put("registry.example/team/json:1", "application/json", []byte(`{"hello":"world"}`))
	reg.put("registry.example/team/bare:1", "", []byte(`not json`))
	plain := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	reg.put("registry.example/team/plain:1", "application/json", []byte(plain))
	s := &dockerEngine{node: node{registry: reg}}
	for _, ref := range []string{"registry.example/team/page:1", "registry.example/team/json:1", "registry.example/team/bare:1"} {
		rec := registryRead(s, "manifest", url.Values{"ref": {ref}}, "")
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "not an image manifest or index") {
			t.Fatalf("%s: %d %s", ref, rec.Code, rec.Body)
		}
	}
	rec := registryRead(s, "manifest", url.Values{"ref": {"registry.example/team/plain:1"}}, "")
	if rec.Code != http.StatusOK || rec.Body.String() != plain || rec.Result().Header.Get("Content-Type") != "application/json" {
		t.Fatalf("an index named application/json: %d %s %v", rec.Code, rec.Body, rec.Result().Header)
	}
}

func waitForReads(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

// Reads in flight are bounded on the engine and per socket owner; a waiter
// is turned away with a status that says which, and nothing is held after.
func TestRegistryReadsInFlightAreBounded(t *testing.T) {
	old := registryReads
	registryReads = newRegistryReadSlots(2, 1, 100*time.Millisecond)
	t.Cleanup(func() { registryReads = old })
	reg := newReadRegistry()
	reg.block = make(chan struct{})
	reg.put("registry.example/team/app:1", ocispec.MediaTypeImageIndex, []byte(`{"schemaVersion":2,"manifests":[]}`))
	s := &dockerEngine{node: node{registry: reg}}
	read := func(viewer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1.47/micropod/registry/manifest?ref=registry.example%2Fteam%2Fapp%3A1", nil)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req.WithContext(withViewer(context.Background(), viewer)))
		return rec
	}
	done := make(chan *httptest.ResponseRecorder, 2)
	go func() { done <- read("a") }()
	go func() { done <- read("b") }()
	waitForReads(t, func() bool { return registryReads.inFlight() == 2 })
	if rec := read("a"); rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "already in flight") {
		t.Fatalf("a second read of one owner: %d %s", rec.Code, rec.Body)
	}
	if rec := read("c"); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "serving 2 registry reads") {
		t.Fatalf("a read past the engine's bound: %d %s", rec.Code, rec.Body)
	}
	close(reg.block)
	for i := 0; i < 2; i++ {
		if rec := <-done; rec.Code != http.StatusOK {
			t.Fatalf("a read that held a slot: %d %s", rec.Code, rec.Body)
		}
	}
	if n := registryReads.inFlight(); n != 0 || len(registryReads.keys) != 0 {
		t.Fatalf("%d reads and %d owners still held", n, len(registryReads.keys))
	}
}

// A client that asks and never reads is cut off once writing its answer
// takes registryWriteTimeout, and its slot serves the next read.
func TestARegistryReadWhoseClientStopsReadingFreesItsSlot(t *testing.T) {
	oldSlots, oldTimeout := registryReads, registryWriteTimeout
	registryReads, registryWriteTimeout = newRegistryReadSlots(1, 1, 100*time.Millisecond), 200*time.Millisecond
	t.Cleanup(func() { registryReads, registryWriteTimeout = oldSlots, oldTimeout })
	reg := newReadRegistry()
	big := make([]byte, registryManifestLimit)
	reg.put("registry.example/team/big:1", ocispec.MediaTypeImageIndex, big)
	s := &dockerEngine{node: node{registry: reg}}
	dir, err := os.MkdirTemp("", "rr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: s}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	stalled, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close()
	if _, err := io.WriteString(stalled, "GET /v1.47/micropod/registry/manifest?ref=registry.example%2Fteam%2Fbig%3A1 HTTP/1.1\r\n"+
		"Host: d\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	waitForReads(t, func() bool { return registryReads.inFlight() == 1 })
	waitForReads(t, func() bool { return registryReads.inFlight() == 0 })
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	resp, err := client.Get("http://d/v1.47/micropod/registry/manifest?ref=registry.example%2Fteam%2Fbig%3A1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || len(body) != len(big) {
		t.Fatalf("the next read: %d, %d bytes, %v", resp.StatusCode, len(body), err)
	}
}

// What a registry read's redirects may do: never from HTTPS to anything
// else, never to a loopback, link-local or unspecified address off the
// registry's own host, never with credentials, at most 10. A login's stay
// on its origin, as before.
func TestRegistryReadRedirects(t *testing.T) {
	req := func(u string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	via := []*http.Request{req("https://registry.example/v2/team/app/blobs/sha256:00")}
	for _, tc := range []struct {
		to string
		ok bool
	}{
		{"https://cdn.example/blob", true},
		{"https://registry.example/v2/other", true},
		{"http://cdn.example/blob", false},
		{"https://127.0.0.1/x", false},
		{"https://[::1]/x", false},
		{"https://169.254.169.254/latest/meta-data", false},
		{"https://[fe80::1]/x", false},
		{"https://0.0.0.0/x", false},
		{"https://localhost:5000/x", false},
		{"https://user:pw@cdn.example/x", false},
	} {
		if err := registryReadRedirects.check(req(tc.to), via); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.to, err)
		}
	}
	hops := make([]*http.Request, 10)
	for i := range hops {
		hops[i] = via[0]
	}
	if registryReadRedirects.check(req("https://cdn.example/x"), hops) == nil {
		t.Error("an eleventh redirect followed")
	}
	// A registry configured for plain HTTP may redirect within it; one on
	// loopback (the user's own) may redirect on its own host.
	if err := registryReadRedirects.check(req("http://cdn.example/x"), []*http.Request{req("http://registry.example/v2/")}); err != nil {
		t.Error(err)
	}
	if err := registryReadRedirects.check(req("http://localhost:5000/v2/x"), []*http.Request{req("http://localhost:5000/v2/")}); err != nil {
		t.Error(err)
	}
	login := []*http.Request{req("https://registry.example/v2/")}
	if loginRedirects.check(req("https://registry.example/v2/x"), login) != nil ||
		loginRedirects.check(req("https://cdn.example/x"), login) == nil ||
		loginRedirects.check(req("http://registry.example/v2/"), login) == nil {
		t.Error("a login's redirects left its origin")
	}

	// The hardened client refuses before it connects.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := "http://cdn.example/blob"
		if r.URL.Path == "/metadata" {
			target = "https://169.254.169.254/latest/meta-data"
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	client := srv.Client()
	if err := hardenRegistryReadClient(client); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"/blob": "refused a redirect from HTTPS", "/metadata": "an address a registry read does not reach"} {
		resp, err := client.Get(srv.URL + path)
		if err == nil {
			resp.Body.Close()
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", path, err)
		}
	}
}

type registryReadRoundTrip func(*http.Request) (*http.Response, error)

func (f registryReadRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// No answer is read beyond the limit, an error body included: one byte
// more is an error, never a cut answer.
func TestRegistryReadAnswersAreCapped(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
	}{{"0123456789", true}, {strings.Repeat("x", 11), false}, {strings.Repeat("{", 1<<20), false}} {
		transport := cappedTransport{base: registryReadRoundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		}), limit: 10}
		resp, err := transport.RoundTrip(httptest.NewRequest(http.MethodGet, "https://registry.example/v2/", nil))
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		if tc.ok != (err == nil) || len(got) > 10 {
			t.Errorf("%d bytes: read %d, %v", len(tc.body), len(got), err)
		}
	}
	client := &http.Client{Transport: registryReadRoundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})}
	if err := hardenRegistryReadClient(client); err != nil {
		t.Fatal(err)
	}
	if _, ok := client.Transport.(cappedTransport); !ok || client.CheckRedirect == nil {
		t.Fatalf("the read client is not hardened: %T", client.Transport)
	}
}
