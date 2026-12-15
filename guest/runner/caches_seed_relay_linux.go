package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
	"golang.org/x/sys/unix"
)

// The relay is the only way a modules seed reaches anything: the engine
// listens on 127.0.0.1:7677 inside the seed pod's network namespace (which
// has loopback alone) and forwards nothing but the GOPROXY protocol's GETs
// for modules, and the checksum database's, to the rig's dependency proxy,
// and only to its cache-only path: the seed's /go/<rest> goes to
// <root>/cache-only/go/<rest>, where <root> is the policy's goProxy without
// its final /go (cacheOnlyGoBase). Under that path the proxy (Cuttlefish
// depproxy, internal/runner/depproxy/cacheonly.go) answers a module request
// from its store alone, which holds only what jobs of the rig fetched
// anonymously from public upstreams and it verified against the checksum
// database, or 404, and never asks an upstream: a separate path cannot reach
// one even if a header is dropped on the way. So a seed never sends a module
// path to the internet that a job of the rig had not already fetched
// publicly through the proxy. A checksum database lookup is forwarded only
// for a module version the relay served from that store during this seed.
//
// The contract asked of the dependency proxy:
//   - GET <root>/cache-only/healthz answers 200 with the header
//     X-Cuttle-Depproxy-Cache-Only listing "go" (probeCacheOnly, before each
//     modules batch);
//   - GET <root>/cache-only/go/<module request> answers 200 from the store or
//     404 with that header, and contacts no upstream;
//   - GET <root>/cache-only/go/sumdb/<name>/... is the checksum database, as
//     under /go/sumdb/.
// A module answer that is neither (a 404 without the header, which is what a
// proxy without the mode answers for an unknown path, a 401, a 5xx) is a
// miss and marks the proxy as not serving the mode.

const (
	depproxyCacheOnlyHeader = "X-Cuttle-Depproxy-Cache-Only"
	depproxyCacheOnlyGo     = "go"
	depproxyCacheOnlyPath   = "/cache-only/go"
	depproxyCacheOnlyProbe  = "/cache-only/healthz"
)

// cacheOnlyGoBase is the cache-only GOPROXY base of the dependency proxy
// whose ordinary GOPROXY base is base (the policy's goProxy, its first URL):
// base must end in the path element /go (http://10.42.0.1:7677/go, or
// .../t/<token>/go), which is replaced by /cache-only/go; root is what is
// left, where the probe is. ok is false for any other shape: such a proxy is
// not one that serves the mode.
func cacheOnlyGoBase(base string) (goBase, root string, ok bool) {
	u, err := url.Parse(strings.TrimSuffix(base, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", "", false
	}
	prefix, found := strings.CutSuffix(u.EscapedPath(), "/go")
	if !found {
		return "", "", false
	}
	root = u.Scheme + "://" + u.Host + prefix
	return root + depproxyCacheOnlyPath, root, true
}

// servesCacheOnlyGo reports whether a dependency proxy's answer says it
// serves Go cache-only: the header lists "go".
func servesCacheOnlyGo(h http.Header) bool {
	for _, v := range h.Values(depproxyCacheOnlyHeader) {
		for _, eco := range strings.Split(v, ",") {
			if strings.TrimSpace(eco) == depproxyCacheOnlyGo {
				return true
			}
		}
	}
	return false
}

var (
	sumdbPath = regexp.MustCompile(`^sumdb/sum\.golang\.org/(supported|latest|tile/[0-9]+/([0-9]+|data)/(x[0-9]{3}/)*[0-9]{3}(\.p/[0-9]+)?)$`)
	sumdbLook = regexp.MustCompile(`^sumdb/sum\.golang\.org/lookup/(.+)@([^@/]+)$`)
)

type seedRelay struct {
	base         string
	fallbackBase string
	client       *http.Client
	ln           net.Listener
	srv          *http.Server
	mu           sync.Mutex
	served       map[string]bool
	missed       map[string]bool
	bytes        atomic.Int64
	limit        int64
	misses       atomic.Int64
	noCacheOnly  atomic.Bool
	over         atomic.Bool
}

// startSeedRelay listens inside the network namespace ns and serves the
// relay until close; base is the proxy's cache-only GOPROXY base
// (cacheOnlyGoBase).
func startSeedRelay(ns *os.File, base string, limit int64) (*seedRelay, error) {
	return startSeedRelayWithFallback(ns, base, "", limit)
}

func startSeedRelayWithFallback(ns *os.File, base, fallbackBase string, limit int64) (*seedRelay, error) {
	var lf *os.File
	err := inDockerNetworkNamespace(ns, func() error {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(fd), "seed relay")
		if err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err == nil {
			err = unix.Bind(fd, &unix.SockaddrInet4{Port: 7677, Addr: [4]byte{127, 0, 0, 1}})
		}
		if err == nil {
			err = unix.Listen(fd, 64)
		}
		if err != nil {
			f.Close()
			return err
		}
		lf = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	ln, err := net.FileListener(lf)
	lf.Close()
	if err != nil {
		return nil, err
	}
	r := newSeedRelayWithFallback(base, fallbackBase, limit)
	r.ln = ln
	r.srv = &http.Server{Handler: r, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	go r.srv.Serve(ln)
	return r, nil
}

func newSeedRelay(base string, limit int64) *seedRelay {
	return newSeedRelayWithFallback(base, "", limit)
}

func newSeedRelayWithFallback(base, fallbackBase string, limit int64) *seedRelay {
	base = strings.TrimSuffix(base, "/")
	fallbackBase = strings.TrimSuffix(fallbackBase, "/")
	if fallbackBase == base {
		fallbackBase = ""
	}
	return &seedRelay{base: base, fallbackBase: fallbackBase, limit: limit, served: map[string]bool{}, missed: map[string]bool{},
		client: &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (r *seedRelay) close() {
	if r.srv != nil {
		r.srv.Close()
	}
}

func (r *seedRelay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	rest, ok := strings.CutPrefix(req.URL.Path, "/go/")
	if !ok || req.URL.RawQuery != "" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if sumdbPath.MatchString(rest) {
		r.forward(w, req.Context(), rest, false, "")
		return
	}
	if m := sumdbLook.FindStringSubmatch(rest); m != nil {
		// The lookup names the module and version escaped, as the proxy
		// protocol does.
		p, err1 := module.UnescapePath(m[1])
		v, err2 := module.UnescapeVersion(m[2])
		r.mu.Lock()
		ok := err1 == nil && err2 == nil && r.served[p+"@"+v]
		r.mu.Unlock()
		if !ok {
			http.NotFound(w, req)
			return
		}
		r.forward(w, req.Context(), rest, false, "")
		return
	}
	modPath, version, ok := parseRelayModule(rest)
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	served := ""
	if version != "" {
		served = modPath + "@" + version
	}
	r.forward(w, req.Context(), rest, true, served)
}

// parseRelayModule accepts <escaped module>/@v/list, /@v/<version>.info,
// .mod, .zip and /@latest; version is "" for list and latest.
func parseRelayModule(rest string) (path, version string, ok bool) {
	var escaped, file string
	if e, found := strings.CutSuffix(rest, "/@latest"); found {
		escaped = e
	} else {
		var found bool
		escaped, file, found = strings.Cut(rest, "/@v/")
		if !found || file == "" || strings.Contains(file, "/") {
			return "", "", false
		}
	}
	p, err := module.UnescapePath(escaped)
	if err != nil || module.CheckPath(p) != nil {
		return "", "", false
	}
	if file == "" || file == "list" {
		return p, "", true
	}
	var ext string
	for _, e := range []string{".info", ".mod", ".zip"} {
		if strings.HasSuffix(file, e) {
			ext = e
		}
	}
	if ext == "" {
		return "", "", false
	}
	v, err := module.UnescapeVersion(strings.TrimSuffix(file, ext))
	if err != nil || !semver.IsValid(v) || module.Check(p, v) != nil {
		return "", "", false
	}
	return p, v, true
}

const seedRelayMaxMissedCache = 8192

func (r *seedRelay) tryFallback(ctx context.Context, rest string) (resp *http.Response, confirmedMiss bool) {
	if r.fallbackBase == "" {
		return nil, true
	}
	fbReq, fbErr := http.NewRequestWithContext(ctx, http.MethodGet, r.fallbackBase+"/"+rest, nil)
	if fbErr != nil {
		return nil, false
	}
	fbResp, fbErr := r.client.Do(fbReq)
	if fbErr != nil {
		return nil, false
	}
	if fbResp.StatusCode == http.StatusOK {
		return fbResp, false
	}
	miss := fbResp.StatusCode == http.StatusNotFound && servesCacheOnlyGo(fbResp.Header)
	_, _ = io.Copy(io.Discard, io.LimitReader(fbResp.Body, 1<<16))
	fbResp.Body.Close()
	return nil, miss
}

func (r *seedRelay) forward(w http.ResponseWriter, ctx context.Context, rest string, module bool, served string) {
	if module {
		r.mu.Lock()
		alreadyMissed := r.missed[rest]
		r.mu.Unlock()
		if alreadyMissed {
			r.misses.Add(1)
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base+"/"+rest, nil)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if fbResp, _ := r.tryFallback(ctx, rest); fbResp != nil {
			resp = fbResp
			defer resp.Body.Close()
			goto serveOK
		}
		r.misses.Add(1)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		// A module the store does not hold is a 404 that says so; any other
		// answer to a module request is not the cache-only mode's.
		cacheOnlyMiss := resp.StatusCode == http.StatusNotFound && servesCacheOnlyGo(resp.Header)
		if module && !cacheOnlyMiss {
			r.noCacheOnly.Store(true)
		} else if !module || cacheOnlyMiss {
			fbResp, fbConfirmedMiss := r.tryFallback(ctx, rest)
			if fbResp != nil {
				resp.Body.Close()
				resp = fbResp
				defer resp.Body.Close()
				goto serveOK
			}
			if module && cacheOnlyMiss && fbConfirmedMiss {
				r.mu.Lock()
				if len(r.missed) < seedRelayMaxMissedCache {
					r.missed[rest] = true
				}
				r.mu.Unlock()
			}
		}
		r.misses.Add(1)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
serveOK:
	if served != "" {
		r.mu.Lock()
		r.served[served] = true
		r.mu.Unlock()
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(http.StatusOK)
	left := r.limit - r.bytes.Load()
	if left <= 0 {
		r.over.Store(true)
		return
	}
	n, _ := io.Copy(w, io.LimitReader(resp.Body, left))
	if r.bytes.Add(n) >= r.limit {
		r.over.Store(true)
	}
}

// probeCacheOnly asks the dependency proxy whose ordinary GOPROXY base is
// base whether it serves Go cache-only: GET <root>/cache-only/healthz must
// answer 200 with X-Cuttle-Depproxy-Cache-Only listing "go". A proxy without
// the mode answers 401 (a token is required for an unknown path) or 404.
func probeCacheOnly(ctx context.Context, base string) bool {
	_, root, ok := cacheOnlyGoBase(base)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+depproxyCacheOnlyProbe, nil)
	if err != nil {
		return false
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode == http.StatusOK && servesCacheOnlyGo(resp.Header)
}

// precheckRequires keeps the requirements whose go.mod the dependency proxy
// holds, asked under its cache-only base (cacheOnlyGoBase): one the proxy
// does not have (a private module a job fetched directly, a module no reader
// fetched through the proxy) would stop the seed's module graph from loading,
// and the packages that need it are dropped by the seed's select step anyway.
func precheckRequires(ctx context.Context, base string, requires []modRequire) ([]modRequire, error) {
	return precheckRequiresWithFallback(ctx, base, "", requires)
}

func precheckRequiresWithFallback(ctx context.Context, base, fallbackBase string, requires []modRequire) ([]modRequire, error) {
	base = strings.TrimSuffix(base, "/")
	fallbackBase = strings.TrimSuffix(fallbackBase, "/")
	if fallbackBase == base {
		fallbackBase = ""
	}
	type res struct {
		i  int
		ok bool
	}
	out := make(chan res, len(requires))
	sem := make(chan struct{}, 8)
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var transport atomic.Int64
	check := func(b, modPath string) (ok bool, transportErr bool) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, b+"/"+modPath, nil)
		if err != nil {
			return false, false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false, true
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK, false
	}
	for i, r := range requires {
		go func(i int, r modRequire) {
			sem <- struct{}{}
			defer func() { <-sem }()
			ep, err1 := module.EscapePath(r.Path)
			ev, err2 := module.EscapeVersion(r.Version)
			if err1 != nil || err2 != nil {
				out <- res{i, false}
				return
			}
			rel := ep + "/@v/" + ev + ".mod"
			ok, terr := check(base, rel)
			if !ok && fallbackBase != "" {
				fbOK, fbTerr := check(fallbackBase, rel)
				if fbOK {
					ok = true
					terr = false
				} else if !fbTerr {
					terr = false
				}
			}
			if terr {
				transport.Add(1)
			}
			out <- res{i, ok}
		}(i, r)
	}
	keep := make([]bool, len(requires))
	for range requires {
		r := <-out
		keep[r.i] = r.ok
	}
	if n := transport.Load(); n > 0 && int(n) == len(requires) {
		return nil, errors.New("the dependency proxy does not answer")
	}
	var kept []modRequire
	for i, r := range requires {
		if keep[i] {
			kept = append(kept, r)
		}
	}
	if len(kept) == 0 && len(requires) > 0 {
		return nil, fmt.Errorf("the dependency proxy holds none of the %d required modules", len(requires))
	}
	return kept, nil
}
