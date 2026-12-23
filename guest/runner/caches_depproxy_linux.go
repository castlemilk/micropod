package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Built-in intelligent Go & npm caching proxy backed directly by caches.ext4.
//
// Runs inside guest/runner (zero VM exits for containers & BuildKit) and is
// bridged to the macOS host / sandboxes / Linux VMs via /var/lib/micropod/depproxy.sock
// (vsock port 2381).
//
// Key design properties:
//   - Points directly at existing caches.ext4 stores (read-through fallback into
//     scopes/{global,default}/gomod/cache/download and scopes/{global,default}/npm/_cacache)
//     so packages already downloaded by any container are served immediately with
//     zero duplicate downloads and zero double storage.
//   - Stores proxy-fetched immutable artifacts in root-owned caches/proxy/{go,npm,sumdb}
//     (outside container mounts, safe against untrusted PR tampering).
//   - Implements the exact /cache-only/healthz + /cache-only/go/... contract
//     (X-Cuttle-Depproxy-Cache-Only: go) so sealedGo.mode=modules works natively
//     without an external depproxy daemon.
//   - Singleflight deduplication prevents thundering-herd upstream fetches across
//     parallel builds.
//   - Strict security: GET/HEAD only, Authorization header completely bypasses
//     shared cache, zip magic & npm SHA-512 integrity verification, size caps,
//     and bounded LRU eviction under disk pressure.

const (
	depProxyListenPort          = 7677
	depProxyUnixSocket          = "/var/lib/micropod/depproxy.sock"
	defaultGoUpstream           = "https://proxy.golang.org"
	defaultNpmUpstream          = "https://registry.npmjs.org"
	defaultSumdbUpstream        = "https://sum.golang.org"
	depProxyPackumentTTL        = 180 * time.Second
	depProxyGoListTTL           = 60 * time.Second
	depProxySumdbLatestTTL      = 30 * time.Second
	depProxyMaxGoZip            = 512 << 20
	depProxyMaxNpmTarball       = 256 << 20
	depProxyMaxPackument        = 64 << 20
	depProxyDefaultMaxSize      = 4 << 30 // 4 GiB standing cap for proxy-owned dir
	depProxyMemPackumentMax     = 256
	depProxyMemPackumentBytes   = 32 << 20
	depProxyVerifiedSRIMax      = 16384
	depProxyRigFallbackCooldown = 60 * time.Second
	depProxyGoNegCacheTTL       = 30 * time.Second
	depProxyGoNegCacheMax       = 2048
	depProxyMetaFetchTimeout    = 90 * time.Second
	depProxyBlobFetchTimeout    = 5 * time.Minute
)

type depProxyStats struct {
	Requests          uint64 `json:"requests"`
	HealthProbes      uint64 `json:"healthProbes,omitempty"`
	GoHits            uint64 `json:"goHits"`
	GoExistingHits    uint64 `json:"goExistingCacheHits"`
	GoMisses          uint64 `json:"goMisses"`
	NpmHits           uint64 `json:"npmHits"`
	NpmExistingHits   uint64 `json:"npmExistingCacheHits"`
	NpmMisses         uint64 `json:"npmMisses"`
	NpmNotModified    uint64 `json:"npmNotModified"`
	AuthBypass        uint64 `json:"authBypass"`
	UpstreamErrors    uint64 `json:"upstreamErrors"`
	BytesServedCached uint64 `json:"bytesServedCached"`
	BytesFetched      uint64 `json:"bytesFetched"`
}

type depFlightCall struct {
	done chan struct{}
	err  error
}

type cachedPackumentEntry struct {
	key         string
	host        string
	upstream    string
	etag        string
	contentType string
	fetchedUnix int64
	raw         []byte
	gzipped     []byte
	lastUsed    int64
}

type verifiedSRIKey struct {
	dev       uint64
	ino       uint64
	size      int64
	mtimeSec  int64
	mtimeNsec int64
	integrity string
}

type goNegEntry struct {
	status  int
	expires int64 // unix nanos
}

type depProxyServer struct {
	proxyRoot            string // <cacheRoot>/proxy
	scopesRoot           string // <cacheRoot>/scopes (read-through into existing gomod/npm stores)
	goUpstream           string
	npmUpstream          string
	sumdbUpstream        string
	goFallbackUpstream   string
	npmFallbackUpstream  string
	rigFallbackCooldown  time.Duration
	allowFallbackForHost func(string) bool  // nil defaults to isRigHostProxyURL
	policy               func() cachePolicy // optional live policy reader for dynamic upstream updates
	client               *http.Client

	goRigFallbackUntil  atomic.Int64
	npmRigFallbackUntil atomic.Int64

	tcpLn  net.Listener
	unixLn net.Listener
	srv    *http.Server

	flightMu sync.Mutex
	flights  map[string]*depFlightCall

	// integrityByTarball records npm dist.integrity (sha512-...) learned from
	// packuments keyed by tarball URL path ("/<pkg>/-/<name>.tgz").
	integrityMu        sync.RWMutex
	integrityByTarball map[string]string

	// Bounded in-memory cache of pre-rewritten (and lazily gzipped) hot npm
	// packuments so concurrent npm/pnpm/yarn/bun installs skip repeated disk
	// reads and multi-MB bytes.ReplaceAll passes.
	packMemMu    sync.Mutex
	packMem      map[string]*cachedPackumentEntry
	packMemBytes int64
	packMemClock int64

	// Memoized SRI verifications for immutable npm _cacache blobs keyed by
	// (dev, ino, size, mtime, integrity) so repeat read-through hits avoid
	// re-hashing multi-MB tarballs on every request.
	verifiedSRIMu sync.RWMutex
	verifiedSRI   map[verifiedSRIKey]struct{}

	// Short negative TTL cache for authoritative Go 404/410 misses so repeated
	// cmd/go parent-path probes do not hammer the host depcache.
	goNegMu sync.RWMutex
	goNeg   map[string]goNegEntry

	// Atomic metrics.
	requests          atomic.Uint64
	healthProbes      atomic.Uint64
	goHits            atomic.Uint64
	goExistingHits    atomic.Uint64
	goMisses          atomic.Uint64
	npmHits           atomic.Uint64
	npmExistingHits   atomic.Uint64
	npmMisses         atomic.Uint64
	npmNotModified    atomic.Uint64
	authBypass        atomic.Uint64
	upstreamErrors    atomic.Uint64
	bytesServedCached atomic.Uint64
	bytesFetched      atomic.Uint64

	running atomic.Bool
}

var builtinDepproxy *depProxyServer

func newDepProxyServer(cacheBase, goUpstream, npmUpstream, sumdbUpstream string) *depProxyServer {
	if goUpstream == "" {
		goUpstream = defaultGoUpstream
	}
	if npmUpstream == "" {
		npmUpstream = defaultNpmUpstream
	}
	if sumdbUpstream == "" {
		sumdbUpstream = defaultSumdbUpstream
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &depProxyServer{
		proxyRoot:           filepath.Join(cacheBase, "proxy"),
		scopesRoot:          filepath.Join(cacheBase, "scopes"),
		goUpstream:          strings.TrimRight(goUpstream, "/"),
		npmUpstream:         strings.TrimRight(npmUpstream, "/"),
		sumdbUpstream:       strings.TrimRight(sumdbUpstream, "/"),
		goFallbackUpstream:  defaultGoUpstream,
		npmFallbackUpstream: defaultNpmUpstream,
		rigFallbackCooldown: depProxyRigFallbackCooldown,
		client: &http.Client{
			Transport: tr,
			Timeout:   5 * time.Minute,
		},
		flights:            map[string]*depFlightCall{},
		integrityByTarball: map[string]string{},
		packMem:            map[string]*cachedPackumentEntry{},
		verifiedSRI:        map[verifiedSRIKey]struct{}{},
	}
}

func (p *depProxyServer) start(ctx context.Context) error {
	if p == nil {
		return nil
	}
	for _, sub := range []string{"go", "npm/tarballs", "npm/packuments", "sumdb"} {
		if err := os.MkdirAll(filepath.Join(p.proxyRoot, sub), 0700); err != nil {
			return err
		}
	}
	tcpLn, err := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", depProxyListenPort))
	if err != nil {
		// Fall back to loopback only if another service holds 0.0.0.0:7677.
		tcpLn, err = net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", depProxyListenPort))
		if err != nil {
			return err
		}
	}
	p.tcpLn = tcpLn

	_ = os.Remove(depProxyUnixSocket)
	if err := os.MkdirAll(filepath.Dir(depProxyUnixSocket), 0755); err == nil {
		if uln, uerr := net.Listen("unix", depProxyUnixSocket); uerr == nil {
			_ = os.Chmod(depProxyUnixSocket, 0600)
			p.unixLn = uln
		}
	}

	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	p.running.Store(true)
	go func() {
		if err := p.srv.Serve(p.tcpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("depproxy tcp: %v", err)
		}
	}()
	if p.unixLn != nil {
		go func() {
			if err := p.srv.Serve(p.unixLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("depproxy unix: %v", err)
			}
		}()
	}
	go func() {
		<-ctx.Done()
		p.running.Store(false)
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = p.srv.Shutdown(shutCtx)
	}()
	return nil
}

func (p *depProxyServer) stats() depProxyStats {
	if p == nil {
		return depProxyStats{}
	}
	return depProxyStats{
		Requests:          p.requests.Load(),
		HealthProbes:      p.healthProbes.Load(),
		GoHits:            p.goHits.Load(),
		GoExistingHits:    p.goExistingHits.Load(),
		GoMisses:          p.goMisses.Load(),
		NpmHits:           p.npmHits.Load(),
		NpmExistingHits:   p.npmExistingHits.Load(),
		NpmMisses:         p.npmMisses.Load(),
		NpmNotModified:    p.npmNotModified.Load(),
		AuthBypass:        p.authBypass.Load(),
		UpstreamErrors:    p.upstreamErrors.Load(),
		BytesServedCached: p.bytesServedCached.Load(),
		BytesFetched:      p.bytesFetched.Load(),
	}
}

func (p *depProxyServer) doSingleFlight(key string, fn func() error) error {
	p.flightMu.Lock()
	if c, ok := p.flights[key]; ok {
		p.flightMu.Unlock()
		<-c.done
		return c.err
	}
	c := &depFlightCall{done: make(chan struct{})}
	p.flights[key] = c
	p.flightMu.Unlock()

	err := fn()
	c.err = err
	p.flightMu.Lock()
	delete(p.flights, key)
	p.flightMu.Unlock()
	close(c.done)
	return err
}

func (p *depProxyServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	reqPath := r.URL.EscapedPath()
	switch {
	case reqPath == "/healthz":
		p.healthProbes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	case reqPath == "/stats":
		p.healthProbes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.stats())
	case reqPath == depproxyCacheOnlyProbe:
		p.healthProbes.Add(1)
		w.Header().Set(depproxyCacheOnlyHeader, depproxyCacheOnlyGo)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	case strings.HasPrefix(reqPath, "/cache-only/go/"):
		p.requests.Add(1)
		p.serveGo(w, r, strings.TrimPrefix(reqPath, "/cache-only/go/"), true)
	case reqPath == "/go" || reqPath == "/go/":
		p.healthProbes.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("micropod go proxy\n"))
	case strings.HasPrefix(reqPath, "/go/"):
		p.requests.Add(1)
		p.serveGo(w, r, strings.TrimPrefix(reqPath, "/go/"), false)
	case reqPath == "/npm" || reqPath == "/npm/":
		p.healthProbes.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"micropod":"npm-proxy"}`))
	case strings.HasPrefix(reqPath, "/npm/"):
		p.requests.Add(1)
		p.serveNpm(w, r, strings.TrimPrefix(reqPath, "/npm"))
	default:
		p.requests.Add(1)
		http.NotFound(w, r)
	}
}

// ---- Go module proxy + sumdb ----

func validSafeRelPath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") || strings.Contains(rel, "\x00") {
		return false
	}
	cleaned := path.Clean("/" + rel)
	if cleaned == "/" || strings.Contains(cleaned, "/../") || strings.HasSuffix(cleaned, "/..") {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func isLocalDepProxyURL(raw string) bool {
	return strings.Contains(raw, "127.0.0.1:7677") || strings.Contains(raw, "10.42.0.2:7677")
}

// isRigHostProxyURL reports whether raw points at the Mac host's local rig
// caching proxy (10.42.0.1 / host.micropod.internal / host.docker.internal)
// rather than an external/private corporate registry.
func isRigHostProxyURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "10.42.0.1", "host.micropod.internal", "host.docker.internal":
		return true
	default:
		return false
	}
}

// shouldFallbackRigUpstream reports whether a primary rig-host proxy failure
// should fall back to the public default upstream. 404/410 are authoritative
// misses and client context.Canceled must never trip the shared circuit breaker;
// transport errors, 401/403 (e.g. an authenticated host depproxy requiring a
// proxy token), and 5xx fall back so containers stay cached and working.
func shouldFallbackRigUpstream(status int, err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if status == 0 {
		return true
	}
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status >= 500
}

func (p *depProxyServer) lookupGoNeg(key string) (int, bool) {
	p.goNegMu.RLock()
	e, ok := p.goNeg[key]
	p.goNegMu.RUnlock()
	if !ok || time.Now().UnixNano() >= e.expires {
		return 0, false
	}
	return e.status, true
}

func (p *depProxyServer) storeGoNeg(key string, status int) {
	now := time.Now()
	exp := now.Add(depProxyGoNegCacheTTL).UnixNano()
	p.goNegMu.Lock()
	if p.goNeg == nil {
		p.goNeg = make(map[string]goNegEntry, 64)
	}
	if len(p.goNeg) >= depProxyGoNegCacheMax {
		nowNs := now.UnixNano()
		for k, v := range p.goNeg {
			if nowNs >= v.expires {
				delete(p.goNeg, k)
			}
		}
		if len(p.goNeg) >= depProxyGoNegCacheMax {
			clear(p.goNeg)
		}
	}
	p.goNeg[key] = goNegEntry{status: status, expires: exp}
	p.goNegMu.Unlock()
}

// normalizeNpmRelPath canonicalizes scoped npm package path encoding
// (`/@scope%2Fpkg` -> `/@scope%2fpkg`) so npm, pnpm, yarn, and bun share
// identical cache keys and read-through _cacache hits.
func normalizeNpmRelPath(relPath string) string {
	if strings.HasPrefix(relPath, "/@") && strings.Contains(relPath, "%2F") {
		return strings.ReplaceAll(relPath, "%2F", "%2f")
	}
	return relPath
}

func (p *depProxyServer) canFallbackUpstream(primary, fallback string) bool {
	if fallback == "" || primary == "" || strings.TrimRight(primary, "/") == strings.TrimRight(fallback, "/") {
		return false
	}
	if p.allowFallbackForHost != nil {
		return p.allowFallbackForHost(primary)
	}
	return isRigHostProxyURL(primary)
}

func (p *depProxyServer) activeUpstream(primary, fallback string, until *atomic.Int64) (effective string, fallbackAllowed bool) {
	if !p.canFallbackUpstream(primary, fallback) {
		return primary, false
	}
	if until != nil && time.Now().UnixNano() < until.Load() {
		return fallback, false
	}
	return primary, true
}

func (p *depProxyServer) noteRigFallback(kind, primary, fallback string, until *atomic.Int64, status int, err error) {
	cd := p.rigFallbackCooldown
	if cd <= 0 {
		cd = depProxyRigFallbackCooldown
	}
	now := time.Now()
	prev := until.Swap(now.Add(cd).UnixNano())
	if now.UnixNano() >= prev {
		log.Printf("depproxy: %s rig upstream %s unusable (status=%d err=%v); falling back to %s for %s", kind, primary, status, err, fallback, cd)
	}
}

func (p *depProxyServer) currentGoUpstream() string {
	if p.policy != nil {
		if up := firstProxyURL(p.policy().GoProxy); up != "" && !isLocalDepProxyURL(up) {
			return strings.TrimRight(up, "/")
		}
	}
	return p.goUpstream
}

func (p *depProxyServer) currentNpmUpstream() string {
	if p.policy != nil {
		if up := strings.TrimSpace(p.policy().NpmRegistry); (strings.HasPrefix(up, "http://") || strings.HasPrefix(up, "https://")) && !isLocalDepProxyURL(up) {
			return strings.TrimRight(up, "/")
		}
	}
	return p.npmUpstream
}

func (p *depProxyServer) serveGo(w http.ResponseWriter, r *http.Request, rel string, cacheOnly bool) {
	if cacheOnly {
		w.Header().Set(depproxyCacheOnlyHeader, depproxyCacheOnlyGo)
	}
	if !validSafeRelPath(rel) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	// Sumdb endpoints (/go/sumdb/sum.golang.org/...)
	if strings.HasPrefix(rel, "sumdb/sum.golang.org/") {
		p.serveSumdb(w, r, strings.TrimPrefix(rel, "sumdb/sum.golang.org/"), cacheOnly)
		return
	}

	goUpstream := p.currentGoUpstream()
	// Never cache requests carrying credentials.
	if r.Header.Get("Authorization") != "" {
		if cacheOnly {
			http.NotFound(w, r)
			return
		}
		p.authBypass.Add(1)
		p.passthrough(w, r, goUpstream+"/"+rel, depProxyMaxGoZip)
		return
	}

	isImmutable := isGoImmutablePath(rel)
	isVolatile := strings.HasSuffix(rel, "/@v/list") || strings.HasSuffix(rel, "/@latest")
	if !isImmutable && !isVolatile {
		http.NotFound(w, r)
		return
	}

	canonRel := unescapeGoRelPath(rel)
	proxyPath := filepath.Join(p.proxyRoot, "go", filepath.FromSlash(canonRel))

	// 1. Check proxy-owned root cache first.
	if isImmutable {
		if p.serveFile(w, r, proxyPath, goContentType(canonRel), true) {
			p.goHits.Add(1)
			return
		}
		// 2. Read-through fallback into existing caches.ext4 gomod stores!
		if existing := p.findInExistingGoMod(canonRel); existing != "" {
			if p.serveFile(w, r, existing, goContentType(canonRel), true) {
				p.goExistingHits.Add(1)
				return
			}
		}
		if cacheOnly {
			http.NotFound(w, r)
			return
		}
	} else {
		if cacheOnly {
			http.NotFound(w, r)
			return
		}
		if info, err := os.Stat(proxyPath); err == nil && time.Since(info.ModTime()) < depProxyGoListTTL {
			if p.serveFile(w, r, proxyPath, goContentType(canonRel), false) {
				p.goHits.Add(1)
				return
			}
		}
	}

	if negStatus, ok := p.lookupGoNeg(canonRel); ok {
		http.Error(w, "not found", negStatus)
		return
	}

	// 3. Singleflight upstream fetch (detached context so one client disconnect
	// never aborts a shared upstream download or trips the rig circuit breaker).
	p.goMisses.Add(1)
	effectiveGo, canFallback := p.activeUpstream(goUpstream, p.goFallbackUpstream, &p.goRigFallbackUntil)
	var upstreamStatus int
	err := p.doSingleFlight("go:"+canonRel, func() error {
		// Re-check inside singleflight in case another caller just populated it.
		if isImmutable {
			if st, err := os.Stat(proxyPath); err == nil && st.Mode().IsRegular() {
				return nil
			}
		}
		timeout := depProxyMetaFetchTimeout
		if strings.HasSuffix(canonRel, ".zip") {
			timeout = depProxyBlobFetchTimeout
		}
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
		defer cancel()
		status, ferr := p.fetchAndStoreGo(sfCtx, effectiveGo+"/"+rel, proxyPath, canonRel)
		if ferr != nil && canFallback && shouldFallbackRigUpstream(status, ferr) {
			p.noteRigFallback("go", effectiveGo, p.goFallbackUpstream, &p.goRigFallbackUntil, status, ferr)
			status, ferr = p.fetchAndStoreGo(sfCtx, p.goFallbackUpstream+"/"+rel, proxyPath, canonRel)
		}
		upstreamStatus = status
		return ferr
	})
	if err != nil {
		if isVolatile {
			// Stale-if-error fallback for /@v/list and /@latest.
			if p.serveFile(w, r, proxyPath, goContentType(canonRel), false) {
				return
			}
		}
		if upstreamStatus == http.StatusNotFound || upstreamStatus == http.StatusGone {
			p.storeGoNeg(canonRel, upstreamStatus)
			http.Error(w, "not found", upstreamStatus)
			return
		}
		p.upstreamErrors.Add(1)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	if !p.serveFile(w, r, proxyPath, goContentType(canonRel), isImmutable) {
		http.Error(w, "cache read failed", http.StatusInternalServerError)
	}
}

func isGoImmutablePath(rel string) bool {
	if !strings.Contains(rel, "/@v/") {
		return false
	}
	return strings.HasSuffix(rel, ".info") ||
		strings.HasSuffix(rel, ".mod") ||
		strings.HasSuffix(rel, ".zip") ||
		strings.HasSuffix(rel, ".ziphash")
}

func goContentType(rel string) string {
	switch {
	case strings.HasSuffix(rel, ".info") || strings.HasSuffix(rel, "/@latest"):
		return "application/json; charset=utf-8"
	case strings.HasSuffix(rel, ".zip"):
		return "application/zip"
	default:
		return "text/plain; charset=utf-8"
	}
}

// unescapeGoRelPath normalizes percent-encoded non-slash characters in Go
// module proxy paths (such as %21 for '!' or %2B for '+incompatible') so they
// match the on-disk layout under GOMODCACHE/cache/download without ever
// permitting encoded path separators (%2F) or traversal segments.
func unescapeGoRelPath(rel string) string {
	if !strings.Contains(rel, "%") {
		return rel
	}
	unesc, err := url.PathUnescape(rel)
	if err != nil || strings.Count(unesc, "/") != strings.Count(rel, "/") || !validSafeRelPath(unesc) {
		return rel
	}
	return unesc
}

// findInExistingGoMod looks up an immutable Go module artifact directly inside
// existing caches.ext4 gomod stores (scopes/global/gomod/cache/download and
// scopes/default/gomod/cache/download), verifying sibling .ziphash presence,
// no .partial file, and no unrecovered prior-boot crash fence before serving.
func (p *depProxyServer) findInExistingGoMod(rel string) string {
	rel = unescapeGoRelPath(rel)
	idx := strings.LastIndex(rel, "/@v/")
	if idx < 0 {
		return ""
	}
	base := rel[idx+4:]
	var ver string
	switch {
	case strings.HasSuffix(base, ".zip"):
		ver = strings.TrimSuffix(base, ".zip")
	case strings.HasSuffix(base, ".mod"):
		ver = strings.TrimSuffix(base, ".mod")
	case strings.HasSuffix(base, ".info"):
		ver = strings.TrimSuffix(base, ".info")
	case strings.HasSuffix(base, ".ziphash"):
		ver = strings.TrimSuffix(base, ".ziphash")
	default:
		return ""
	}
	if ver == "" {
		return ""
	}
	for _, scope := range []string{cacheL0GlobalScope, "default"} {
		if hasUnrecoveredDirtyMark(scope, []string{"gomod"}) {
			continue
		}
		dl := filepath.Join(p.scopesRoot, scope, "gomod", "cache", "download")
		candidate := filepath.Join(dl, filepath.FromSlash(rel))
		st, err := os.Lstat(candidate)
		if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			continue
		}
		vDir := filepath.Dir(candidate)
		// Never serve a half-written download.
		if _, err := os.Lstat(filepath.Join(vDir, ver+".partial")); err == nil {
			continue
		}
		if strings.HasSuffix(base, ".zip") {
			// Require Go's completed .ziphash companion file.
			zh, err := os.Lstat(filepath.Join(vDir, ver+".ziphash"))
			if err != nil || !zh.Mode().IsRegular() || zh.Size() == 0 {
				continue
			}
		}
		return candidate
	}
	return ""
}

func (p *depProxyServer) fetchAndStoreGo(ctx context.Context, upstreamURL, dst, rel string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return resp.StatusCode, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".depproxy-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, depProxyMaxGoZip+1))
	if err != nil {
		return 0, err
	}
	if n > depProxyMaxGoZip {
		return 0, errors.New("module artifact exceeds size limit")
	}
	// Basic integrity sanity checks before promoting into shared cache.
	if strings.HasSuffix(rel, ".zip") {
		var magic [4]byte
		if n < 4 {
			return 0, errors.New("truncated zip")
		}
		if _, err := tmp.ReadAt(magic[:], 0); err != nil || !bytes.Equal(magic[:], []byte("PK\x03\x04")) {
			return 0, errors.New("invalid zip header")
		}
	} else if strings.HasSuffix(rel, ".info") {
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
		body, _ := io.ReadAll(io.LimitReader(tmp, 1<<20))
		if !json.Valid(body) {
			return 0, errors.New("invalid .info JSON")
		}
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return 0, err
	}
	cleanup = false
	p.bytesFetched.Add(uint64(n))
	return http.StatusOK, nil
}

func (p *depProxyServer) serveSumdb(w http.ResponseWriter, r *http.Request, rel string, cacheOnly bool) {
	if rel == "supported" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if !validSafeRelPath(rel) {
		http.Error(w, "invalid sumdb path", http.StatusBadRequest)
		return
	}
	dst := filepath.Join(p.proxyRoot, "sumdb", filepath.FromSlash(rel))
	immutable := strings.HasPrefix(rel, "lookup/") || strings.HasPrefix(rel, "tile/")
	if immutable {
		if p.serveFile(w, r, dst, "text/plain; charset=utf-8", true) {
			p.goHits.Add(1)
			return
		}
	} else if rel == "latest" {
		if st, err := os.Stat(dst); err == nil && (cacheOnly || time.Since(st.ModTime()) < depProxySumdbLatestTTL) {
			if p.serveFile(w, r, dst, "text/plain; charset=utf-8", false) {
				p.goHits.Add(1)
				return
			}
		}
	}
	if cacheOnly {
		http.NotFound(w, r)
		return
	}
	goUpstream := p.currentGoUpstream()
	effectiveGo, canRigSumdb := p.activeUpstream(goUpstream, p.goFallbackUpstream, &p.goRigFallbackUntil)
	var status int
	err := p.doSingleFlight("sumdb:"+rel, func() error {
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), depProxyMetaFetchTimeout)
		defer cancel()
		var ferr error
		if canRigSumdb && effectiveGo == goUpstream {
			status, ferr = p.fetchAndStoreRaw(sfCtx, effectiveGo+"/sumdb/sum.golang.org/"+rel, dst, 4<<20)
			if ferr == nil {
				return nil
			}
			// Rig proxy might not mirror sumdb (404/405/501) or be unreachable; fall back directly.
			if status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented || shouldFallbackRigUpstream(status, ferr) {
				status, ferr = p.fetchAndStoreRaw(sfCtx, p.sumdbUpstream+"/"+rel, dst, 4<<20)
			}
			return ferr
		}
		status, ferr = p.fetchAndStoreRaw(sfCtx, p.sumdbUpstream+"/"+rel, dst, 4<<20)
		return ferr
	})
	if err != nil {
		if rel == "latest" && p.serveFile(w, r, dst, "text/plain; charset=utf-8", false) {
			return
		}
		if status == http.StatusNotFound || status == http.StatusGone {
			http.Error(w, "not found", status)
			return
		}
		p.upstreamErrors.Add(1)
		http.Error(w, "sumdb upstream error", http.StatusBadGateway)
		return
	}
	if !p.serveFile(w, r, dst, "text/plain; charset=utf-8", immutable) {
		http.Error(w, "sumdb read failed", http.StatusInternalServerError)
	}
}

// ---- npm / pnpm / yarn / bun caching registry proxy ----

type npmPackumentMeta struct {
	ETag        string `json:"etag,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	FetchedUnix int64  `json:"fetchedUnix"`
}

func (p *depProxyServer) serveNpm(w http.ResponseWriter, r *http.Request, relPath string) {
	// relPath begins with "/" (e.g. "/lodash" or "/lodash/-/lodash-4.17.21.tgz"
	// or "/@types%2fnode" or "/@types/node/-/node-20.0.0.tgz").
	relPath = normalizeNpmRelPath(relPath)
	if !strings.HasPrefix(relPath, "/") || strings.Contains(relPath, "..") || strings.Contains(relPath, "\\") {
		http.Error(w, "invalid npm path", http.StatusBadRequest)
		return
	}
	// Credentials always bypass shared cache completely.
	if r.Header.Get("Authorization") != "" {
		p.authBypass.Add(1)
		p.passthrough(w, r, p.currentNpmUpstream()+relPath, depProxyMaxNpmTarball)
		return
	}
	if strings.Contains(relPath, "/-/") && strings.HasSuffix(relPath, ".tgz") {
		p.serveNpmTarball(w, r, relPath)
		return
	}
	p.serveNpmPackument(w, r, relPath)
}

func (p *depProxyServer) serveNpmTarball(w http.ResponseWriter, r *http.Request, relPath string) {
	keyHash := sha256.Sum256([]byte(relPath))
	hexKey := hex.EncodeToString(keyHash[:])
	dst := filepath.Join(p.proxyRoot, "npm", "tarballs", hexKey[:2], hexKey+".tgz")

	// 1. Proxy-owned tarball cache.
	if p.serveFile(w, r, dst, "application/octet-stream", true) {
		p.npmHits.Add(1)
		return
	}
	// 2. Read-through fallback directly into existing caches.ext4 npm _cacache!
	if existing := p.findInExistingNpmCacache(relPath); existing != "" {
		if p.serveFile(w, r, existing, "application/octet-stream", true) {
			p.npmExistingHits.Add(1)
			return
		}
	}
	// 3. Singleflight upstream fetch + SHA-512 integrity check.
	p.npmMisses.Add(1)
	p.integrityMu.RLock()
	expectedIntegrity := p.integrityByTarball[relPath]
	p.integrityMu.RUnlock()

	npmUpstream := p.currentNpmUpstream()
	effectiveNpm, canFallback := p.activeUpstream(npmUpstream, p.npmFallbackUpstream, &p.npmRigFallbackUntil)
	var status int
	err := p.doSingleFlight("npm-tgz:"+relPath, func() error {
		if st, err := os.Stat(dst); err == nil && st.Mode().IsRegular() {
			return nil
		}
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), depProxyBlobFetchTimeout)
		defer cancel()
		var ferr error
		status, ferr = p.fetchAndStoreNpmTarball(sfCtx, effectiveNpm+relPath, dst, expectedIntegrity)
		if ferr != nil && canFallback && shouldFallbackRigUpstream(status, ferr) {
			p.noteRigFallback("npm", effectiveNpm, p.npmFallbackUpstream, &p.npmRigFallbackUntil, status, ferr)
			status, ferr = p.fetchAndStoreNpmTarball(sfCtx, p.npmFallbackUpstream+relPath, dst, expectedIntegrity)
		}
		return ferr
	})
	if err != nil {
		if status == http.StatusNotFound || status == http.StatusGone {
			http.Error(w, "not found", status)
			return
		}
		p.upstreamErrors.Add(1)
		http.Error(w, "npm tarball upstream error", http.StatusBadGateway)
		return
	}
	if !p.serveFile(w, r, dst, "application/octet-stream", true) {
		http.Error(w, "tarball read failed", http.StatusInternalServerError)
	}
}

// findInExistingNpmCacache checks existing caches.ext4 npm _cacache stores
// (scopes/global/npm/_cacache and scopes/default/npm/_cacache) using npm's
// exact make-fetch-happen index-v5 key format, returning a verified content-v2
// blob path when present and integrity-checked.
func (p *depProxyServer) findInExistingNpmCacache(relPath string) string {
	npmUpstream := p.currentNpmUpstream()
	bases := []string{npmUpstream}
	for _, extra := range []string{
		defaultNpmUpstream,
		fmt.Sprintf("http://10.42.0.2:%d/npm", depProxyListenPort),
		fmt.Sprintf("http://127.0.0.1:%d/npm", depProxyListenPort),
	} {
		if extra != npmUpstream {
			bases = append(bases, extra)
		}
	}
	for _, scope := range []string{cacheL0GlobalScope, "default"} {
		if hasUnrecoveredDirtyMark(scope, []string{"npm"}) {
			continue
		}
		cacache := filepath.Join(p.scopesRoot, scope, "npm", "_cacache")
		idxRoot := filepath.Join(cacache, "index-v5")
		cntRoot := filepath.Join(cacache, "content-v2")
		if !realDir(idxRoot) || !realDir(cntRoot) {
			continue
		}
		for _, base := range bases {
			cacheKey := "make-fetch-happen:request-cache:" + base + relPath
			sum := sha256.Sum256([]byte(cacheKey))
			h := hex.EncodeToString(sum[:])
			idxPath := filepath.Join(idxRoot, h[:2], h[2:4], h[4:])
			integrity := lookupCacacheKeyIntegrity(idxPath, cacheKey)
			if integrity == "" {
				continue
			}
			blobPath, ok := cacacheContentPath(cntRoot, integrity)
			if !ok {
				continue
			}
			st, err := os.Lstat(blobPath)
			if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
				continue
			}
			if p.verifyFileSRICached(blobPath, st, integrity) {
				return blobPath
			}
		}
	}
	return ""
}

func lookupCacacheKeyIntegrity(idxPath, wantKey string) string {
	f, err := os.Open(idxPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16<<10), 2<<20)
	var found string
	for sc.Scan() {
		_, js, ok := strings.Cut(sc.Text(), "\t")
		if !ok {
			continue
		}
		var rec struct {
			Key       string `json:"key"`
			Integrity string `json:"integrity"`
		}
		if json.Unmarshal([]byte(js), &rec) == nil && rec.Key == wantKey && rec.Integrity != "" {
			found = rec.Integrity // last line wins in append-only cacache index
		}
	}
	return found
}

func (p *depProxyServer) verifyFileSRICached(filePath string, st os.FileInfo, integrity string) bool {
	var key verifiedSRIKey
	hasKey := false
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		key = verifiedSRIKey{
			dev:       uint64(sys.Dev),
			ino:       sys.Ino,
			size:      sys.Size,
			mtimeSec:  sys.Mtim.Sec,
			mtimeNsec: sys.Mtim.Nsec,
			integrity: integrity,
		}
		hasKey = true
		p.verifiedSRIMu.RLock()
		_, hit := p.verifiedSRI[key]
		p.verifiedSRIMu.RUnlock()
		if hit {
			return true
		}
	}
	if !verifyFileSRI(filePath, integrity) {
		return false
	}
	if hasKey {
		p.verifiedSRIMu.Lock()
		if len(p.verifiedSRI) >= depProxyVerifiedSRIMax {
			clear(p.verifiedSRI)
		}
		p.verifiedSRI[key] = struct{}{}
		p.verifiedSRIMu.Unlock()
	}
	return true
}

func verifyFileSRI(filePath, integrity string) bool {
	algo, b64, ok := strings.Cut(integrity, "-")
	if !ok {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return false
	}
	f, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer f.Close()
	switch algo {
	case "sha512":
		h := sha512.New()
		if _, err := io.Copy(h, f); err != nil {
			return false
		}
		return bytes.Equal(h.Sum(nil), want)
	case "sha256":
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return false
		}
		return bytes.Equal(h.Sum(nil), want)
	default:
		return false
	}
}

func (p *depProxyServer) fetchAndStoreNpmTarball(ctx context.Context, upstreamURL, dst, expectedIntegrity string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return resp.StatusCode, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tgz-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	h512 := sha512.New()
	n, err := io.Copy(io.MultiWriter(tmp, h512), io.LimitReader(resp.Body, depProxyMaxNpmTarball+1))
	if err != nil {
		return 0, err
	}
	if n > depProxyMaxNpmTarball || n == 0 {
		return 0, errors.New("tarball size out of bounds")
	}
	if strings.HasPrefix(expectedIntegrity, "sha512-") {
		got := "sha512-" + base64.StdEncoding.EncodeToString(h512.Sum(nil))
		if got != expectedIntegrity {
			return 0, fmt.Errorf("tarball sha512 mismatch: got %s want %s", got, expectedIntegrity)
		}
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return 0, err
	}
	cleanup = false
	p.bytesFetched.Add(uint64(n))
	return http.StatusOK, nil
}

func (p *depProxyServer) serveNpmPackument(w http.ResponseWriter, r *http.Request, relPath string) {
	accept := r.Header.Get("Accept")
	corgi := strings.Contains(accept, "application/vnd.npm.install-v1+json")
	variant := "full"
	if corgi {
		variant = "corgi"
	}
	memKey := variant + ":" + relPath
	keyHash := sha256.Sum256([]byte(memKey))
	hexKey := hex.EncodeToString(keyHash[:])
	bodyPath := filepath.Join(p.proxyRoot, "npm", "packuments", hexKey[:2], hexKey+".json")
	metaPath := bodyPath + ".meta"

	reqHost := r.Host
	if reqHost == "" {
		reqHost = fmt.Sprintf("127.0.0.1:%d", depProxyListenPort)
	}
	npmUpstream := p.currentNpmUpstream()

	// Fast path: check in-memory hot packument cache first (zero disk I/O,
	// pre-rewritten URLs, optional pre-gzipped body, instant 304 Not Modified).
	if entry := p.lookupMemPackument(memKey, reqHost, npmUpstream); entry != nil {
		if time.Since(time.Unix(entry.fetchedUnix, 0)) < depProxyPackumentTTL {
			p.npmHits.Add(1)
			if etagMatches(r.Header.Get("If-None-Match"), entry.etag) {
				p.npmNotModified.Add(1)
				w.Header().Set("ETag", entry.etag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			p.writeCachedPackument(w, r, entry)
			return
		}
	}

	var meta npmPackumentMeta
	hasCached := false
	if rawMeta, err := os.ReadFile(metaPath); err == nil {
		if json.Unmarshal(rawMeta, &meta) == nil {
			if st, err := os.Stat(bodyPath); err == nil && st.Mode().IsRegular() {
				hasCached = true
			}
		}
	}
	if hasCached && time.Since(time.Unix(meta.FetchedUnix, 0)) < depProxyPackumentTTL {
		if etagMatches(r.Header.Get("If-None-Match"), meta.ETag) {
			p.npmHits.Add(1)
			p.npmNotModified.Add(1)
			w.Header().Set("ETag", meta.ETag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if body, err := os.ReadFile(bodyPath); err == nil {
			p.npmHits.Add(1)
			entry := p.storeMemPackument(memKey, reqHost, npmUpstream, body, meta)
			p.writeCachedPackument(w, r, entry)
			return
		}
	}

	p.npmMisses.Add(1)
	effectiveNpm, canFallback := p.activeUpstream(npmUpstream, p.npmFallbackUpstream, &p.npmRigFallbackUntil)
	var status int
	err := p.doSingleFlight("npm-pkg:"+memKey, func() error {
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), depProxyMetaFetchTimeout)
		defer cancel()
		ifNoneMatch := ""
		if hasCached && meta.ETag != "" && !isSyntheticPackumentETag(meta.ETag) && effectiveNpm == npmUpstream {
			ifNoneMatch = meta.ETag
		}
		fetchOnce := func(base, inm string) (int, []byte, string, string, error) {
			req, err := http.NewRequestWithContext(sfCtx, http.MethodGet, base+relPath, nil)
			if err != nil {
				return 0, nil, "", "", err
			}
			if corgi {
				req.Header.Set("Accept", "application/vnd.npm.install-v1+json")
			} else {
				req.Header.Set("Accept", "application/json")
			}
			if inm != "" {
				req.Header.Set("If-None-Match", inm)
			}
			resp, err := p.client.Do(req)
			if err != nil {
				return 0, nil, "", "", err
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusNotModified {
				return resp.StatusCode, nil, "", "", nil
			}
			if resp.StatusCode != http.StatusOK {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
				return resp.StatusCode, nil, "", "", fmt.Errorf("upstream status %d", resp.StatusCode)
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, depProxyMaxPackument+1))
			if err != nil {
				return resp.StatusCode, nil, "", "", err
			}
			if len(body) > depProxyMaxPackument || !json.Valid(body) {
				return resp.StatusCode, nil, "", "", errors.New("invalid or oversized packument")
			}
			return resp.StatusCode, body, strings.TrimSpace(resp.Header.Get("ETag")), resp.Header.Get("Content-Type"), nil
		}
		var body []byte
		var etag, contentType string
		var ferr error
		status, body, etag, contentType, ferr = fetchOnce(effectiveNpm, ifNoneMatch)
		if ferr != nil && canFallback && shouldFallbackRigUpstream(status, ferr) {
			p.noteRigFallback("npm", effectiveNpm, p.npmFallbackUpstream, &p.npmRigFallbackUntil, status, ferr)
			status, body, etag, contentType, ferr = fetchOnce(p.npmFallbackUpstream, "")
		}
		if ferr != nil {
			return ferr
		}
		if status == http.StatusNotModified && hasCached {
			p.npmNotModified.Add(1)
			meta.FetchedUnix = time.Now().Unix()
			if raw, err := json.Marshal(meta); err == nil {
				_ = os.WriteFile(metaPath, raw, 0600)
			}
			p.refreshMemPackumentTime(memKey, meta.FetchedUnix)
			return nil
		}
		p.learnPackumentIntegrities(body)
		if err := os.MkdirAll(filepath.Dir(bodyPath), 0700); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(filepath.Dir(bodyPath), ".pkg-*")
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		if _, err := tmp.Write(body); err != nil {
			tmp.Close()
			_ = os.Remove(tmpName)
			return err
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		if err := os.Rename(tmpName, bodyPath); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		if etag == "" {
			etag = syntheticPackumentETag(body)
		}
		newMeta := npmPackumentMeta{
			ETag:        etag,
			ContentType: contentType,
			FetchedUnix: time.Now().Unix(),
		}
		if raw, err := json.Marshal(newMeta); err == nil {
			_ = os.WriteFile(metaPath, raw, 0600)
		}
		meta = newMeta
		p.storeMemPackument(memKey, reqHost, npmUpstream, body, newMeta)
		p.bytesFetched.Add(uint64(len(body)))
		return nil
	})
	if err != nil {
		// Stale-if-error: serve cached packument if upstream is temporarily down.
		if hasCached {
			if body, rerr := os.ReadFile(bodyPath); rerr == nil {
				p.writeRewrittenPackument(w, r, body, meta.ContentType, meta.ETag)
				return
			}
		}
		if status == http.StatusNotFound || status == http.StatusGone {
			http.Error(w, "not found", status)
			return
		}
		p.upstreamErrors.Add(1)
		http.Error(w, "npm registry upstream error", http.StatusBadGateway)
		return
	}
	if etagMatches(r.Header.Get("If-None-Match"), meta.ETag) {
		w.Header().Set("ETag", meta.ETag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if entry := p.lookupMemPackument(memKey, reqHost, npmUpstream); entry != nil {
		p.writeCachedPackument(w, r, entry)
		return
	}
	body, err := os.ReadFile(bodyPath)
	if err != nil {
		http.Error(w, "packument read failed", http.StatusInternalServerError)
		return
	}
	entry := p.storeMemPackument(memKey, reqHost, npmUpstream, body, meta)
	p.writeCachedPackument(w, r, entry)
}

const syntheticPackumentETagPrefix = `W/"mp-`

func syntheticPackumentETag(body []byte) string {
	sum := sha256.Sum256(body)
	return syntheticPackumentETagPrefix + hex.EncodeToString(sum[:12]) + `"`
}

func isSyntheticPackumentETag(etag string) bool {
	return strings.HasPrefix(strings.TrimSpace(etag), syntheticPackumentETagPrefix)
}

func etagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	norm := func(s string) string {
		s = strings.TrimSpace(s)
		return strings.TrimPrefix(s, "W/")
	}
	want := norm(etag)
	for _, part := range strings.Split(ifNoneMatch, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || norm(p) == want {
			return true
		}
	}
	return false
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		enc, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			return true
		}
	}
	return false
}

func rewritePackumentBody(body []byte, host, npmUpstream, fallbackUpstream string) []byte {
	proxyBase := "http://" + host + "/npm"
	rewritten := bytes.ReplaceAll(body, []byte(npmUpstream+"/"), []byte(proxyBase+"/"))
	if npmUpstream != defaultNpmUpstream {
		rewritten = bytes.ReplaceAll(rewritten, []byte(defaultNpmUpstream+"/"), []byte(proxyBase+"/"))
	}
	if fallbackUpstream != "" && fallbackUpstream != npmUpstream && fallbackUpstream != defaultNpmUpstream {
		rewritten = bytes.ReplaceAll(rewritten, []byte(fallbackUpstream+"/"), []byte(proxyBase+"/"))
	}
	return rewritten
}

func (p *depProxyServer) lookupMemPackument(key, host, upstream string) *cachedPackumentEntry {
	p.packMemMu.Lock()
	defer p.packMemMu.Unlock()
	e, ok := p.packMem[key]
	if !ok || e.host != host || e.upstream != upstream {
		return nil
	}
	p.packMemClock++
	e.lastUsed = p.packMemClock
	return e
}

func (p *depProxyServer) refreshMemPackumentTime(key string, fetchedUnix int64) {
	p.packMemMu.Lock()
	defer p.packMemMu.Unlock()
	if e, ok := p.packMem[key]; ok {
		e.fetchedUnix = fetchedUnix
	}
}

func (p *depProxyServer) storeMemPackument(key, host, upstream string, body []byte, meta npmPackumentMeta) *cachedPackumentEntry {
	rewritten := rewritePackumentBody(body, host, upstream, p.npmFallbackUpstream)
	ct := meta.ContentType
	if ct == "" {
		ct = "application/json"
	}
	etag := strings.TrimSpace(meta.ETag)
	if etag == "" {
		etag = syntheticPackumentETag(body)
	}
	entry := &cachedPackumentEntry{
		key:         key,
		host:        host,
		upstream:    upstream,
		etag:        etag,
		contentType: ct,
		fetchedUnix: meta.FetchedUnix,
		raw:         rewritten,
	}
	// Skip storing oversized packuments in RAM so one huge package cannot flush
	// the entire hot working set.
	if int64(len(rewritten)) > depProxyMemPackumentBytes/4 {
		return entry
	}
	p.packMemMu.Lock()
	defer p.packMemMu.Unlock()
	if old, ok := p.packMem[key]; ok {
		p.packMemBytes -= int64(len(old.raw) + len(old.gzipped))
		delete(p.packMem, key)
	}
	for len(p.packMem) >= depProxyMemPackumentMax || p.packMemBytes+int64(len(rewritten)) > depProxyMemPackumentBytes {
		var oldestKey string
		var oldestClock int64
		first := true
		for k, v := range p.packMem {
			if first || v.lastUsed < oldestClock {
				oldestKey, oldestClock, first = k, v.lastUsed, false
			}
		}
		if first {
			break
		}
		victim := p.packMem[oldestKey]
		p.packMemBytes -= int64(len(victim.raw) + len(victim.gzipped))
		delete(p.packMem, oldestKey)
	}
	p.packMemClock++
	entry.lastUsed = p.packMemClock
	p.packMem[key] = entry
	p.packMemBytes += int64(len(rewritten))
	return entry
}

func (p *depProxyServer) gzipForPackument(entry *cachedPackumentEntry) []byte {
	if len(entry.raw) < 1024 {
		return nil
	}
	p.packMemMu.Lock()
	if entry.gzipped != nil {
		gz := entry.gzipped
		p.packMemMu.Unlock()
		return gz
	}
	p.packMemMu.Unlock()

	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil
	}
	if _, err := gw.Write(entry.raw); err != nil {
		_ = gw.Close()
		return nil
	}
	if err := gw.Close(); err != nil {
		return nil
	}
	gz := buf.Bytes()
	if len(gz) >= len(entry.raw) {
		return nil
	}
	p.packMemMu.Lock()
	if cur, ok := p.packMem[entry.key]; ok && cur == entry && entry.gzipped == nil {
		entry.gzipped = gz
		p.packMemBytes += int64(len(gz))
	}
	p.packMemMu.Unlock()
	return gz
}

func (p *depProxyServer) writeCachedPackument(w http.ResponseWriter, r *http.Request, entry *cachedPackumentEntry) {
	w.Header().Set("Content-Type", entry.contentType)
	if entry.etag != "" {
		w.Header().Set("ETag", entry.etag)
	}
	w.Header().Add("Vary", "Accept-Encoding")
	payload := entry.raw
	if acceptsGzip(r) {
		if gz := p.gzipForPackument(entry); len(gz) > 0 {
			w.Header().Set("Content-Encoding", "gzip")
			payload = gz
		}
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(payload)
	}
	p.bytesServedCached.Add(uint64(len(payload)))
}

func (p *depProxyServer) learnPackumentIntegrities(body []byte) {
	var doc struct {
		Versions map[string]struct {
			Dist struct {
				Tarball   string `json:"tarball"`
				Integrity string `json:"integrity"`
			} `json:"dist"`
		} `json:"versions"`
	}
	if json.Unmarshal(body, &doc) != nil || len(doc.Versions) == 0 {
		return
	}
	p.integrityMu.Lock()
	defer p.integrityMu.Unlock()
	// Bound memory for long-lived machines.
	if len(p.integrityByTarball) > 100_000 {
		p.integrityByTarball = map[string]string{}
	}
	var prefixes []string
	for _, raw := range []string{p.currentNpmUpstream(), p.npmFallbackUpstream} {
		if raw == "" {
			continue
		}
		if uUp, err := url.Parse(raw); err == nil {
			if pref := strings.TrimRight(uUp.EscapedPath(), "/"); pref != "" {
				prefixes = append(prefixes, pref)
			}
		}
	}
	for _, v := range doc.Versions {
		if v.Dist.Tarball == "" || v.Dist.Integrity == "" {
			continue
		}
		if u, err := url.Parse(v.Dist.Tarball); err == nil && strings.Contains(u.EscapedPath(), "/-/") {
			ep := u.EscapedPath()
			for _, pref := range prefixes {
				if strings.HasPrefix(ep, pref+"/") {
					ep = strings.TrimPrefix(ep, pref)
					break
				}
			}
			p.integrityByTarball[ep] = v.Dist.Integrity
		}
	}
}

func (p *depProxyServer) writeRewrittenPackument(w http.ResponseWriter, r *http.Request, body []byte, contentType, etag string) {
	host := r.Host
	if host == "" {
		host = fmt.Sprintf("127.0.0.1:%d", depProxyListenPort)
	}
	npmUpstream := p.currentNpmUpstream()
	rewritten := rewritePackumentBody(body, host, npmUpstream, p.npmFallbackUpstream)
	if contentType == "" {
		contentType = "application/json"
	}
	w.Header().Set("Content-Type", contentType)
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(rewritten)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(rewritten)
	}
	p.bytesServedCached.Add(uint64(len(rewritten)))
}

// ---- Shared HTTP helpers + LRU eviction ----

func (p *depProxyServer) fetchAndStoreRaw(ctx context.Context, upstreamURL, dst string, maxBytes int64) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return resp.StatusCode, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".raw-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || n > maxBytes {
		return 0, errors.New("raw fetch failed or oversized")
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return 0, err
	}
	cleanup = false
	p.bytesFetched.Add(uint64(n))
	return http.StatusOK, nil
}

func (p *depProxyServer) passthrough(w http.ResponseWriter, r *http.Request, targetURL string, maxBytes int64) {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, nil)
	if err != nil {
		http.Error(w, "bad upstream request", http.StatusBadGateway)
		return
	}
	for _, h := range []string{"Authorization", "Accept", "Accept-Encoding", "If-None-Match", "User-Agent"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	resp, err := p.client.Do(req)
	if err != nil {
		p.upstreamErrors.Add(1)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Content-Length", "ETag", "Cache-Control", "WWW-Authenticate"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, io.LimitReader(resp.Body, maxBytes))
	}
}

func (p *depProxyServer) serveFile(w http.ResponseWriter, r *http.Request, filePath, contentType string, immutable bool) bool {
	f, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	// Refresh mtime lazily (at most once per hour) for LRU eviction ordering.
	if time.Since(st.ModTime()) > time.Hour && strings.HasPrefix(filePath, p.proxyRoot) {
		now := time.Now()
		_ = os.Chtimes(filePath, now, now)
	}
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if immutable {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", st.Size()))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		n, _ := io.Copy(w, f)
		p.bytesServedCached.Add(uint64(n))
	}
	return true
}

// pruneDepProxyCache removes oldest files under <cacheRoot>/proxy until total
// bytes are <= maxBytes (0 removes everything older than 10m). Called by the
// cache janitor under disk pressure or when proxy storage grows over cap.
func pruneDepProxyCache(proxyRoot string, maxBytes uint64) (freedBytes, freedFiles uint64) {
	if !realDir(proxyRoot) {
		return 0, 0
	}
	type entry struct {
		path  string
		mtime int64
		bytes uint64
	}
	var all []entry
	var total uint64
	_ = filepath.WalkDir(proxyRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		sz := statAllocatedBytes(info)
		total += sz
		all = append(all, entry{path: p, mtime: info.ModTime().UnixNano(), bytes: sz})
		return nil
	})
	if total <= maxBytes {
		return 0, 0
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].mtime != all[j].mtime {
			return all[i].mtime < all[j].mtime
		}
		return all[i].path < all[j].path
	})
	need := total - maxBytes
	for _, e := range all {
		if freedBytes >= need {
			break
		}
		if os.Remove(e.path) == nil {
			freedBytes += e.bytes
			freedFiles++
		}
	}
	return freedBytes, freedFiles
}
