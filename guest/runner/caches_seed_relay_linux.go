package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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
// for modules, and the checksum database's, to the rig's dependency proxy.
// Module requests go with Cache-Control: only-if-cached and must come back
// with X-Micropod-Depproxy: only-if-cached, the proxy's word that it served
// them from its store alone, which holds only what it fetched anonymously
// from public upstreams and verified against the checksum database; anything
// else is answered 404, so a seed never sends a module path to the internet
// that a job of the rig had not already fetched publicly through the proxy.
// A checksum database lookup is forwarded only for a module version the
// relay served from that store during this seed.
//
// The contract asked of the dependency proxy (Cuttlefish depproxy): on a
// /go/ request with Cache-Control: only-if-cached, never contact an
// upstream; answer from the store (200) or 504; and set the response header
// X-Micropod-Depproxy: only-if-cached either way.

const (
	depproxyCacheOnlyHeader = "X-Micropod-Depproxy"
	depproxyCacheOnlyValue  = "only-if-cached"
)

var (
	sumdbPath = regexp.MustCompile(`^sumdb/sum\.golang\.org/(supported|latest|tile/[0-9]+/([0-9]+|data)/(x[0-9]{3}/)*[0-9]{3}(\.p/[0-9]+)?)$`)
	sumdbLook = regexp.MustCompile(`^sumdb/sum\.golang\.org/lookup/(.+)@([^@/]+)$`)
)

type seedRelay struct {
	base        string
	client      *http.Client
	ln          net.Listener
	srv         *http.Server
	mu          sync.Mutex
	served      map[string]bool
	bytes       atomic.Int64
	limit       int64
	misses      atomic.Int64
	noCacheOnly atomic.Bool
	over        atomic.Bool
}

// startSeedRelay listens inside the network namespace ns and serves the
// relay until close.
func startSeedRelay(ns *os.File, base string, limit int64) (*seedRelay, error) {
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
	r := newSeedRelay(base, limit)
	r.ln = ln
	r.srv = &http.Server{Handler: r, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	go r.srv.Serve(ln)
	return r, nil
}

func newSeedRelay(base string, limit int64) *seedRelay {
	return &seedRelay{base: strings.TrimSuffix(base, "/"), limit: limit, served: map[string]bool{},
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

func (r *seedRelay) forward(w http.ResponseWriter, ctx context.Context, rest string, cacheOnly bool, served string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base+"/"+rest, nil)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	if cacheOnly {
		req.Header.Set("Cache-Control", depproxyCacheOnlyValue)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		r.misses.Add(1)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer resp.Body.Close()
	if cacheOnly && resp.Header.Get(depproxyCacheOnlyHeader) != depproxyCacheOnlyValue {
		r.noCacheOnly.Store(true)
		r.misses.Add(1)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if resp.StatusCode != http.StatusOK {
		r.misses.Add(1)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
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

// probeCacheOnly asks the dependency proxy for a module no proxy can hold,
// only-if-cached: it must answer 404 or 504 and say it served it from its
// store alone.
func probeCacheOnly(ctx context.Context, base string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(base, "/")+"/micropod.invalid/cache-only-probe/@v/list", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Cache-Control", depproxyCacheOnlyValue)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.Header.Get(depproxyCacheOnlyHeader) == depproxyCacheOnlyValue && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGatewayTimeout)
}

// precheckRequires keeps the requirements whose go.mod the dependency proxy
// holds (only-if-cached): one the proxy does not have (a private module a job
// fetched directly, a module no reader fetched through the proxy) would stop
// the seed's module graph from loading, and the packages that need it are
// dropped by the seed's select step anyway.
func precheckRequires(ctx context.Context, base string, requires []modRequire) ([]modRequire, error) {
	type res struct {
		i  int
		ok bool
	}
	out := make(chan res, len(requires))
	sem := make(chan struct{}, 8)
	client := &http.Client{Timeout: 30 * time.Second}
	var transport atomic.Int64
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
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(base, "/")+"/"+ep+"/@v/"+ev+".mod", nil)
			if err != nil {
				out <- res{i, false}
				return
			}
			req.Header.Set("Cache-Control", depproxyCacheOnlyValue)
			resp, err := client.Do(req)
			if err != nil {
				transport.Add(1)
				out <- res{i, false}
				return
			}
			io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<20))
			resp.Body.Close()
			out <- res{i, resp.StatusCode == http.StatusOK && resp.Header.Get(depproxyCacheOnlyHeader) == depproxyCacheOnlyValue}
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
