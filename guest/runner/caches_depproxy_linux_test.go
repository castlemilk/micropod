package main

import (
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDepProxyGoCacheAndExistingStoreFallback(t *testing.T) {
	base := t.TempDir()
	oldRoot := cacheRoot
	cacheRoot = base
	t.Cleanup(func() { cacheRoot = oldRoot })

	var upstreamHits atomic.Int32
	fakeZip := append([]byte("PK\x03\x04"), []byte("fake-go-module-zip-payload")...)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		switch r.URL.Path {
		case "/example.com/fresh/@v/v1.0.0.zip":
			time.Sleep(25 * time.Millisecond) // widen singleflight window
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fakeZip)
		case "/example.com/fresh/@v/v1.0.0.info":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	// Pre-populate an existing caches.ext4 gomod store (scopes/global/gomod/cache/download).
	existingDir := filepath.Join(base, "scopes", "global", "gomod", "cache", "download", "example.com", "warm", "@v")
	if err := os.MkdirAll(existingDir, 0755); err != nil {
		t.Fatal(err)
	}
	warmZip := append([]byte("PK\x03\x04"), []byte("already-in-existing-gomod-cache")...)
	if err := os.WriteFile(filepath.Join(existingDir, "v2.0.0.zip"), warmZip, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(existingDir, "v2.0.0.ziphash"), []byte("h1:warmhash="), 0644); err != nil {
		t.Fatal(err)
	}

	dp := newDepProxyServer(base, upstream.URL, "", "")
	proxySrv := httptest.NewServer(dp)
	defer proxySrv.Close()

	// 1. /cache-only/healthz advertises X-Cuttle-Depproxy-Cache-Only: go.
	resp, err := http.Get(proxySrv.URL + depproxyCacheOnlyProbe)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || !servesCacheOnlyGo(resp.Header) {
		t.Fatalf("cache-only healthz failed: status=%d header=%v", resp.StatusCode, resp.Header)
	}
	if st := dp.stats(); st.HealthProbes != 1 || st.Requests != 0 {
		t.Fatalf("health probe should increment HealthProbes without inflating Requests: %+v", st)
	}

	// 2. Existing caches.ext4 gomod artifact is served with ZERO upstream fetches
	//    on BOTH /go/ and /cache-only/go/!
	resp, err = http.Get(proxySrv.URL + "/cache-only/go/example.com/warm/@v/v2.0.0.zip")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(got) != string(warmZip) {
		t.Fatalf("existing gomod fallback failed: status=%d got=%q", resp.StatusCode, got)
	}
	if upstreamHits.Load() != 0 || dp.stats().GoExistingHits != 1 {
		t.Fatalf("expected 0 upstream hits and 1 existing hit, got upstream=%d stats=%+v", upstreamHits.Load(), dp.stats())
	}

	// 3. /cache-only/go/ never hits upstream on miss, and still carries the cache-only header.
	resp, err = http.Get(proxySrv.URL + "/cache-only/go/example.com/fresh/@v/v1.0.0.zip")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 || !servesCacheOnlyGo(resp.Header) || upstreamHits.Load() != 0 {
		t.Fatalf("cache-only miss violated contract: status=%d header=%v upstream=%d", resp.StatusCode, resp.Header, upstreamHits.Load())
	}

	// 4. Concurrent misses coalesce via singleflight into ONE upstream fetch.
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := http.Get(proxySrv.URL + "/go/example.com/fresh/@v/v1.0.0.zip")
			if err != nil {
				t.Errorf("concurrent fetch: %v", err)
				return
			}
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if r.StatusCode != 200 || string(b) != string(fakeZip) {
				t.Errorf("bad response: status=%d len=%d", r.StatusCode, len(b))
			}
		}()
	}
	wg.Wait()
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce 6 concurrent misses into 1 upstream fetch, got %d", upstreamHits.Load())
	}

	// 5. Subsequent request hits proxy store with 0 upstream calls.
	resp, err = http.Get(proxySrv.URL + "/go/example.com/fresh/@v/v1.0.0.zip")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || upstreamHits.Load() != 1 {
		t.Fatalf("expected cache hit on second fetch, upstreamHits=%d", upstreamHits.Load())
	}
}

func TestDepProxyNpmPackumentRewriteExistingCacacheAndAuthBypass(t *testing.T) {
	base := t.TempDir()
	oldRoot := cacheRoot
	cacheRoot = base
	t.Cleanup(func() { cacheRoot = oldRoot })

	freshTgz := []byte("fresh-npm-tarball-bytes-0123456789")
	freshSum := sha512.Sum512(freshTgz)
	freshInteg := "sha512-" + base64.StdEncoding.EncodeToString(freshSum[:])

	var upstreamRef *httptest.Server
	var pkgHits, tgzHits, authHits atomic.Int32
	upstreamRef = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			authHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"private":true}`))
			return
		}
		switch r.URL.Path {
		case "/lodash":
			pkgHits.Add(1)
			if r.Header.Get("If-None-Match") == `"etag-v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"etag-v1"`)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"name":"lodash","versions":{"4.17.21":{"dist":{"tarball":"%s/lodash/-/lodash-4.17.21.tgz","integrity":%q}}}}`,
				upstreamRef.URL, freshInteg)
		case "/lodash/-/lodash-4.17.21.tgz":
			tgzHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(freshTgz)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstreamRef.Close()

	// Seed an existing caches.ext4 npm _cacache entry for /warm/-/warm-1.0.0.tgz.
	warmTgz := []byte("already-in-existing-npm-cacache-store")
	warmSum := sha512.Sum512(warmTgz)
	warmInteg := "sha512-" + base64.StdEncoding.EncodeToString(warmSum[:])
	warmHex := hex.EncodeToString(warmSum[:])
	cacache := filepath.Join(base, "scopes", "global", "npm", "_cacache")
	blobPath := filepath.Join(cacache, "content-v2", "sha512", warmHex[:2], warmHex[2:4], warmHex[4:])
	if err := os.MkdirAll(filepath.Dir(blobPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath, warmTgz, 0644); err != nil {
		t.Fatal(err)
	}
	cacheKey := "make-fetch-happen:request-cache:" + defaultNpmUpstream + "/warm/-/warm-1.0.0.tgz"
	keySum := sha256.Sum256([]byte(cacheKey))
	keyHex := hex.EncodeToString(keySum[:])
	idxPath := filepath.Join(cacache, "index-v5", keyHex[:2], keyHex[2:4], keyHex[4:])
	if err := os.MkdirAll(filepath.Dir(idxPath), 0755); err != nil {
		t.Fatal(err)
	}
	idxLine := fmt.Sprintf("0000\t{\"key\":%q,\"integrity\":%q}\n", cacheKey, warmInteg)
	if err := os.WriteFile(idxPath, []byte(idxLine), 0644); err != nil {
		t.Fatal(err)
	}

	dp := newDepProxyServer(base, "", upstreamRef.URL, "")
	proxySrv := httptest.NewServer(dp)
	defer proxySrv.Close()

	// 1. Packument fetch rewrites dist.tarball to proxy URL & caches integrity.
	resp, err := http.Get(proxySrv.URL + "/npm/lodash")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), proxySrv.URL+"/npm/lodash/-/lodash-4.17.21.tgz") {
		t.Fatalf("packument rewrite failed: status=%d body=%s", resp.StatusCode, body)
	}

	// 2. Tarball fetch verifies SHA-512, caches in proxy store, serves 2nd time from cache.
	for range 2 {
		r, err := http.Get(proxySrv.URL + "/npm/lodash/-/lodash-4.17.21.tgz")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != 200 || string(b) != string(freshTgz) {
			t.Fatalf("tarball mismatch: status=%d got=%q", r.StatusCode, b)
		}
	}
	if tgzHits.Load() != 1 {
		t.Fatalf("expected 1 upstream tarball fetch, got %d", tgzHits.Load())
	}

	// 3. Existing npm _cacache tarball served with ZERO upstream fetches!
	r, err := http.Get(proxySrv.URL + "/npm/warm/-/warm-1.0.0.tgz")
	if err != nil {
		t.Fatal(err)
	}
	gotWarm, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 || string(gotWarm) != string(warmTgz) || dp.stats().NpmExistingHits != 1 {
		t.Fatalf("existing npm _cacache fallback failed: status=%d got=%q stats=%+v", r.StatusCode, gotWarm, dp.stats())
	}

	// 4. Requests with Authorization header bypass shared cache completely.
	req, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/npm/lodash", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	authResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	authBody, _ := io.ReadAll(authResp.Body)
	authResp.Body.Close()
	if authResp.StatusCode != 200 || !strings.Contains(string(authBody), `"private":true`) || authHits.Load() != 1 {
		t.Fatalf("auth bypass failed: status=%d body=%s hits=%d", authResp.StatusCode, authBody, authHits.Load())
	}

	// 5. LRU eviction trims proxy directory back under cap.
	freedB, freedF := pruneDepProxyCache(filepath.Join(base, "proxy"), 1)
	if freedB == 0 || freedF == 0 {
		t.Fatalf("expected pruneDepProxyCache to free proxy files, got bytes=%d files=%d", freedB, freedF)
	}
}

func TestDepProxyChainsInFrontOfExternalPolicyAndStripsNpmPrefix(t *testing.T) {
	base := t.TempDir()
	oldRoot := cacheRoot
	cacheRoot = base
	t.Cleanup(func() { cacheRoot = oldRoot })

	// 1. learnPackumentIntegrities strips upstream "/npm" path prefix when chained
	//    to an external rig proxy like http://10.42.0.1:7677/npm.
	dp := newDepProxyServer(base, "http://10.42.0.1:7677/go", "http://10.42.0.1:7677/npm", "")
	dp.learnPackumentIntegrities([]byte(`{"versions":{"1.0.0":{"dist":{"tarball":"http://10.42.0.1:7677/npm/pkg/-/pkg-1.0.0.tgz","integrity":"sha512-abc"}}}}`))
	dp.integrityMu.RLock()
	gotInteg := dp.integrityByTarball["/pkg/-/pkg-1.0.0.tgz"]
	dp.integrityMu.RUnlock()
	if gotInteg != "sha512-abc" {
		t.Fatalf("integrity lookup with /npm prefix = %q, want sha512-abc", gotInteg)
	}

	// 2. When builtinDepproxy is running, decideProxy chains it in front of
	//    external pol.GoProxy / pol.NpmRegistry and uses 10.42.0.2 for default
	//    bridge containers (NetworkMode=="") vs 127.0.0.1 only for host mode.
	oldBuiltin := builtinDepproxy
	dp.running.Store(true)
	builtinDepproxy = dp
	t.Cleanup(func() { builtinDepproxy = oldBuiltin })

	pol := proxyPolicy()
	up := cacheRequest{origin: cacheOrigin{hostFacing: true}, proxyUp: func(string) bool { return true }}
	pBridge := decideFor(t, pol, dockerConfig{}, nodeGoFacts(), up)
	if v, _ := envOf(pBridge, "GOPROXY"); v != "http://10.42.0.2:7677/go|http://10.42.0.1:7677/go|direct" {
		t.Fatalf("bridge GOPROXY = %q", v)
	}
	if v, _ := envOf(pBridge, "npm_config_registry"); v != "http://10.42.0.2:7677/npm" {
		t.Fatalf("bridge npm_config_registry = %q", v)
	}

	// Host network mode uses 127.0.0.1.
	pHost := decideFor(t, pol, dockerConfig{HostConfig: dockerHost{NetworkMode: "host"}}, nodeGoFacts(), up)
	if v, _ := envOf(pHost, "GOPROXY"); v != "http://127.0.0.1:7677/go|http://10.42.0.1:7677/go|direct" {
		t.Fatalf("host GOPROXY = %q", v)
	}
	if v, _ := envOf(pHost, "npm_config_registry"); v != "http://127.0.0.1:7677/npm" {
		t.Fatalf("host npm_config_registry = %q", v)
	}

	// Explicit goProxy="off" does not inject the built-in depproxy.
	offPol := defaultCachePolicy()
	offPol.GoProxy = "off"
	pOff := decideFor(t, offPol, dockerConfig{}, nodeGoFacts(), up)
	if v, _ := envOf(pOff, "GOPROXY"); strings.Contains(v, "7677") {
		t.Fatalf("goProxy=off unexpectedly chained builtin depproxy: %q", v)
	}

	// npm_config_registry must only appear once in plan.Env and plan.env(...)
	// even though both npm and pnpm record the proxy decision.
	countKey := func(env []string, key string) int {
		n := 0
		for _, kv := range env {
			if k, _, _ := strings.Cut(kv, "="); k == key {
				n++
			}
		}
		return n
	}
	if n := countKey(pBridge.Env, "npm_config_registry"); n != 1 {
		t.Fatalf("expected 1 npm_config_registry in plan.Env, got %d: %v", n, pBridge.Env)
	}
	if n := countKey(pBridge.env(map[string]string{"gomod": "skip"}), "npm_config_registry"); n != 1 {
		t.Fatalf("expected 1 npm_config_registry in plan.env(skipped), got %d", n)
	}
}

func TestDepProxyExistingStoreReadThroughRespectsBootDirtyFence(t *testing.T) {
	base := t.TempDir()
	oldRoot := cacheRoot
	oldBoot := bootIDPath
	cacheRoot = base
	bootFile := filepath.Join(base, "boot_id")
	if err := os.WriteFile(bootFile, []byte("boot-current\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bootIDPath = bootFile
	t.Cleanup(func() {
		cacheRoot = oldRoot
		bootIDPath = oldBoot
	})

	// Seed scopes/global/gomod (including an escaped uppercase +incompatible path).
	goDir := filepath.Join(base, "scopes", "global", "gomod", "cache", "download", "github.com", "!microsoft", "go-winio", "@v")
	if err := os.MkdirAll(goDir, 0755); err != nil {
		t.Fatal(err)
	}
	warmZip := append([]byte("PK\x03\x04"), []byte("go-winio-zip")...)
	if err := os.WriteFile(filepath.Join(goDir, "v0.5.2+incompatible.zip"), warmZip, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goDir, "v0.5.2+incompatible.ziphash"), []byte("h1:abc="), 0644); err != nil {
		t.Fatal(err)
	}

	// Seed scopes/global/npm/_cacache.
	warmTgz := []byte("active-boot-npm-tarball")
	warmSum := sha512.Sum512(warmTgz)
	warmInteg := "sha512-" + base64.StdEncoding.EncodeToString(warmSum[:])
	warmHex := hex.EncodeToString(warmSum[:])
	cacache := filepath.Join(base, "scopes", "global", "npm", "_cacache")
	blobPath := filepath.Join(cacache, "content-v2", "sha512", warmHex[:2], warmHex[2:4], warmHex[4:])
	if err := os.MkdirAll(filepath.Dir(blobPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath, warmTgz, 0644); err != nil {
		t.Fatal(err)
	}
	cacheKey := "make-fetch-happen:request-cache:" + defaultNpmUpstream + "/live/-/live-1.0.0.tgz"
	keySum := sha256.Sum256([]byte(cacheKey))
	keyHex := hex.EncodeToString(keySum[:])
	idxPath := filepath.Join(cacache, "index-v5", keyHex[:2], keyHex[2:4], keyHex[4:])
	if err := os.MkdirAll(filepath.Dir(idxPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idxPath, []byte(fmt.Sprintf("0000\t{\"key\":%q,\"integrity\":%q}\n", cacheKey, warmInteg)), 0644); err != nil {
		t.Fatal(err)
	}

	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	dp := newDepProxyServer(base, upstream.URL, upstream.URL, "")
	proxySrv := httptest.NewServer(dp)
	defer proxySrv.Close()

	metaDir := filepath.Join(base, ".meta", "global")
	if err := os.MkdirAll(metaDir, 0755); err != nil {
		t.Fatal(err)
	}

	// 1. Active this-boot dirty marks (normal state while CI containers run)
	//    MUST still allow verified read-through for both gomod and npm.
	if err := os.WriteFile(dirtyMarker("global", "gomod"), []byte("boot-current\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dirtyMarker("global", "npm"), []byte("boot-current\n"), 0600); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(proxySrv.URL + "/cache-only/go/github.com/%21microsoft/go-winio/@v/v0.5.2%2Bincompatible.zip")
	if err != nil {
		t.Fatal(err)
	}
	gotGo, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(gotGo) != string(warmZip) {
		t.Fatalf("active-boot dirty gomod read-through failed: status=%d got=%q", resp.StatusCode, gotGo)
	}

	resp, err = http.Get(proxySrv.URL + "/npm/live/-/live-1.0.0.tgz")
	if err != nil {
		t.Fatal(err)
	}
	gotNpm, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(gotNpm) != string(warmTgz) {
		t.Fatalf("active-boot dirty npm read-through failed: status=%d got=%q", resp.StatusCode, gotNpm)
	}
	if st := dp.stats(); st.GoExistingHits != 1 || st.NpmExistingHits != 1 || upstreamHits.Load() != 0 {
		t.Fatalf("unexpected active-boot hit stats: %+v upstream=%d", st, upstreamHits.Load())
	}

	// 2. Unrecovered prior-boot dirty marks MUST still block read-through.
	if err := os.WriteFile(dirtyMarker("global", "gomod"), []byte("boot-crashed-earlier\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dirtyMarker("global", "npm"), []byte("boot-crashed-earlier\n"), 0600); err != nil {
		t.Fatal(err)
	}

	resp, err = http.Get(proxySrv.URL + "/cache-only/go/github.com/!microsoft/go-winio/@v/v0.5.2+incompatible.zip")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("prior-boot dirty gomod unexpectedly served: status=%d", resp.StatusCode)
	}

	resp, err = http.Get(proxySrv.URL + "/npm/live/-/live-1.0.0.tgz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 || upstreamHits.Load() != 1 {
		t.Fatalf("prior-boot dirty npm unexpectedly hit existing cache: status=%d upstream=%d", resp.StatusCode, upstreamHits.Load())
	}
}

func TestDepProxyPackumentMemCacheGzip304AndHealthProbes(t *testing.T) {
	base := t.TempDir()
	oldRoot := cacheRoot
	cacheRoot = base
	t.Cleanup(func() { cacheRoot = oldRoot })

	var upstreamHits atomic.Int32
	var upstream srvHolder
	padding := strings.Repeat("description-padding-", 64)
	upstream.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("ETag", `"v1-etag"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"name":"demo","description":%q,"versions":{"1.0.0":{"dist":{"tarball":"%s/demo/-/demo-1.0.0.tgz"}}}}`, padding, upstream.srv.URL)
	}))
	defer upstream.srv.Close()

	dp := newDepProxyServer(base, upstream.srv.URL, upstream.srv.URL, "")
	proxySrv := httptest.NewServer(dp)
	defer proxySrv.Close()

	// 1. Health probes on /go, /go/, /npm, /npm/ return 200 and increment
	//    HealthProbes rather than Requests.
	for _, p := range []string{"/go", "/go/", "/npm", "/npm/"} {
		resp, err := http.Get(proxySrv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("probe %s returned %d", p, resp.StatusCode)
		}
	}
	if st := dp.stats(); st.HealthProbes != 4 || st.Requests != 0 {
		t.Fatalf("health probes inflated Requests: %+v", st)
	}

	// 2. Cold packument fetch rewrites tarball URL, sets ETag, and populates
	//    the in-memory packument cache.
	req, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/npm/demo", nil)
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	plainBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(plainBody), proxySrv.URL+"/npm/demo/-/demo-1.0.0.tgz") {
		t.Fatalf("cold packument unexpected: status=%d body=%s", resp.StatusCode, plainBody)
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag header on packument response")
	}

	// 3. Hot in-memory packument hit with Accept-Encoding: gzip serves
	//    pre-compressed bytes without touching upstream.
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	gzReq, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/npm/demo", nil)
	gzReq.Header.Set("Accept-Encoding", "gzip")
	gzResp, err := client.Do(gzReq)
	if err != nil {
		t.Fatal(err)
	}
	if gzResp.Header.Get("Content-Encoding") != "gzip" || gzResp.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("expected gzip + Vary headers, got %v", gzResp.Header)
	}
	gzr, err := gzip.NewReader(gzResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	unzipped, err := io.ReadAll(gzr)
	gzr.Close()
	gzResp.Body.Close()
	if err != nil || string(unzipped) != string(plainBody) {
		t.Fatalf("gzipped packument mismatch: err=%v got=%s want=%s", err, unzipped, plainBody)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected hot packument hit without upstream call, got %d upstream hits", upstreamHits.Load())
	}

	// 4. Client conditional GET with If-None-Match (exact and weak) returns
	//    instant 304 Not Modified without body.
	for _, inm := range []string{etag, "W/" + etag, `"other", ` + etag} {
		cReq, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/npm/demo", nil)
		cReq.Header.Set("If-None-Match", inm)
		cResp, err := client.Do(cReq)
		if err != nil {
			t.Fatal(err)
		}
		cBody, _ := io.ReadAll(cResp.Body)
		cResp.Body.Close()
		if cResp.StatusCode != http.StatusNotModified || len(cBody) != 0 {
			t.Fatalf("If-None-Match %q: status=%d len=%d, want 304 empty", inm, cResp.StatusCode, len(cBody))
		}
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("304 responses unexpectedly hit upstream: %d", upstreamHits.Load())
	}
}

type srvHolder struct {
	srv *httptest.Server
}

func TestDepProxySyntheticETagWhenUpstreamOmitsETag(t *testing.T) {
	base := t.TempDir()
	oldRoot := cacheRoot
	cacheRoot = base
	t.Cleanup(func() { cacheRoot = oldRoot })

	var upstreamHits atomic.Int32
	var sawUpstreamINM atomic.Bool
	var upstream srvHolder
	upstream.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if r.Header.Get("If-None-Match") != "" {
			sawUpstreamINM.Store(true)
		}
		// Simulate a local proxy (e.g. Cuttlefish host depproxy) that strips ETag.
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"name":"noetag","versions":{"1.0.0":{"dist":{"tarball":"%s/noetag/-/noetag-1.0.0.tgz"}}}}`, upstream.srv.URL)
	}))
	defer upstream.srv.Close()

	dp := newDepProxyServer(base, upstream.srv.URL, upstream.srv.URL, "")
	proxySrv := httptest.NewServer(dp)
	defer proxySrv.Close()

	resp, err := http.Get(proxySrv.URL + "/npm/noetag")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	etag := resp.Header.Get("ETag")
	if !strings.HasPrefix(etag, syntheticPackumentETagPrefix) {
		t.Fatalf("expected synthetic ETag prefix %q, got %q", syntheticPackumentETagPrefix, etag)
	}

	// Client conditional GET using synthetic ETag returns instant 304 without upstream hit.
	req, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/npm/noetag", nil)
	req.Header.Set("If-None-Match", etag)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotModified || len(body2) != 0 || upstreamHits.Load() != 1 {
		t.Fatalf("synthetic ETag 304 failed: status=%d len=%d upstream=%d", resp2.StatusCode, len(body2), upstreamHits.Load())
	}

	// Expire TTL in memory + disk meta and confirm synthetic ETag is never sent upstream.
	dp.packMemMu.Lock()
	for _, e := range dp.packMem {
		e.fetchedUnix = 1
	}
	dp.packMemMu.Unlock()
	if err := filepath.Walk(filepath.Join(base, "proxy", "npm", "packuments"), func(p string, info os.FileInfo, err error) error {
		if err == nil && strings.HasSuffix(p, ".meta") {
			_ = os.WriteFile(p, []byte(fmt.Sprintf(`{"etag":%q,"contentType":"application/json","fetchedUnix":1}`, etag)), 0o600)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	resp3, err := http.Get(proxySrv.URL + "/npm/noetag")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if upstreamHits.Load() != 2 {
		t.Fatalf("expected upstream revalidation after TTL expiry, got %d hits", upstreamHits.Load())
	}
	if sawUpstreamINM.Load() {
		t.Fatal("synthetic ETag was leaked to upstream If-None-Match")
	}
}

func TestBuildkitEnvChainsBuiltinDepproxyWithFallbackPipe(t *testing.T) {
	dir := t.TempDir()
	polPath := filepath.Join(dir, "cache-policy.json")
	if err := os.WriteFile(polPath, []byte(`{"version":1,"goProxy":"http://10.42.0.1:7677/go","npmRegistry":"http://10.42.0.1:7677/npm"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	oldBuiltin := builtinDepproxy
	dp := newDepProxyServer(dir, "http://10.42.0.1:7677/go", "http://10.42.0.1:7677/npm", "")
	dp.running.Store(true)
	builtinDepproxy = dp
	t.Cleanup(func() {
		builtinDepproxy = oldBuiltin
	})

	env := buildkitEnvForPolicyFile(polPath)
	if got, ok := envLookup(env, "GOPROXY", false); !ok || got != "http://127.0.0.1:7677/go|http://10.42.0.1:7677/go|direct" {
		t.Fatalf("buildkitEnv GOPROXY = %q (ok=%v)", got, ok)
	}
	if got, ok := envLookup(env, "npm_config_registry", false); !ok || got != "http://127.0.0.1:7677/npm" {
		t.Fatalf("buildkitEnv npm_config_registry = %q (ok=%v)", got, ok)
	}
}

func TestDepProxyFallsBackWhenRigHostProxyRejectsUnauthenticatedRequests(t *testing.T) {
	base := t.TempDir()
	oldRoot := cacheRoot
	cacheRoot = base
	t.Cleanup(func() { cacheRoot = oldRoot })

	var rigHits atomic.Int32
	rigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rigHits.Add(1)
		http.Error(w, "proxy token required", http.StatusUnauthorized)
	}))
	defer rigSrv.Close()

	tarballBytes := []byte("fallback-tarball-payload")
	tarballSum := sha512.Sum512(tarballBytes)
	tarballIntegrity := "sha512-" + base64.StdEncoding.EncodeToString(tarballSum[:])

	var fallbackHits atomic.Int32
	var fallbackSrv srvHolder
	fallbackSrv.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		switch r.URL.Path {
		case "/go/example.com/mod/@v/v1.0.0.mod":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("module example.com/mod\n"))
		case "/go/example.com/mod/@v/v1.0.1.mod":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("module example.com/mod\n"))
		case "/npm/demo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"name":"demo","versions":{"1.0.0":{"dist":{"tarball":"%s/npm/demo/-/demo-1.0.0.tgz","integrity":%q}}}}`, fallbackSrv.srv.URL, tarballIntegrity)
		case "/npm/demo/-/demo-1.0.0.tgz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(tarballBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fallbackSrv.srv.Close()

	// 1. Rig host proxy returning 401 falls back cleanly for Go and npm, populates
	//    caches.ext4, rewrites packument tarball URLs, and skips repeated 401 hops
	//    during cooldown.
	dp := newDepProxyServer(base, rigSrv.URL+"/go", rigSrv.URL+"/npm", "")
	dp.goFallbackUpstream = fallbackSrv.srv.URL + "/go"
	dp.npmFallbackUpstream = fallbackSrv.srv.URL + "/npm"
	dp.allowFallbackForHost = func(raw string) bool { return strings.HasPrefix(raw, rigSrv.URL) }
	proxySrv := httptest.NewServer(dp)
	defer proxySrv.Close()

	resp, err := http.Get(proxySrv.URL + "/go/example.com/mod/@v/v1.0.0.mod")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "module example.com/mod\n" {
		t.Fatalf("Go fallback fetch: status=%d body=%q", resp.StatusCode, string(body))
	}
	if rigHits.Load() != 1 || fallbackHits.Load() != 1 {
		t.Fatalf("after first Go fallback: rigHits=%d fallbackHits=%d", rigHits.Load(), fallbackHits.Load())
	}

	// Second distinct Go miss during cooldown goes directly to fallback (no extra 401 hop).
	resp2, err := http.Get(proxySrv.URL + "/go/example.com/mod/@v/v1.0.1.mod")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || rigHits.Load() != 1 {
		t.Fatalf("cooldown Go miss: status=%d rigHits=%d, want 200 and rigHits=1", resp2.StatusCode, rigHits.Load())
	}

	// npm packument + tarball fall back on 401 and rewrite tarball URL to local proxy.
	pkgResp, err := http.Get(proxySrv.URL + "/npm/demo")
	if err != nil {
		t.Fatal(err)
	}
	pkgBody, _ := io.ReadAll(pkgResp.Body)
	pkgResp.Body.Close()
	if pkgResp.StatusCode != http.StatusOK || !strings.Contains(string(pkgBody), proxySrv.URL+"/npm/demo/-/demo-1.0.0.tgz") {
		t.Fatalf("npm packument fallback: status=%d body=%s", pkgResp.StatusCode, string(pkgBody))
	}
	tgzResp, err := http.Get(proxySrv.URL + "/npm/demo/-/demo-1.0.0.tgz")
	if err != nil {
		t.Fatal(err)
	}
	tgzBody, _ := io.ReadAll(tgzResp.Body)
	tgzResp.Body.Close()
	if tgzResp.StatusCode != http.StatusOK || string(tgzBody) != string(tarballBytes) {
		t.Fatalf("npm tarball fallback: status=%d body=%q", tgzResp.StatusCode, string(tgzBody))
	}
	// Only 1 rig hit for Go + 1 rig hit for npm packument (tarball skipped 401 via cooldown).
	if rigHits.Load() != 2 {
		t.Fatalf("expected 2 total rig hits across Go+npm, got %d", rigHits.Load())
	}

	// 2. Non-rig private upstream returning 401 fails closed (502) without leaking
	//    requests to public fallback upstreams.
	privateBase := t.TempDir()
	privDP := newDepProxyServer(privateBase, rigSrv.URL+"/go", rigSrv.URL+"/npm", "")
	privDP.goFallbackUpstream = fallbackSrv.srv.URL + "/go"
	privDP.npmFallbackUpstream = fallbackSrv.srv.URL + "/npm"
	// Default isRigHostProxyURL rejects 127.0.0.1 and corporate hostnames alike.
	privSrv := httptest.NewServer(privDP)
	defer privSrv.Close()

	fbBefore := fallbackHits.Load()
	privGo, err := http.Get(privSrv.URL + "/go/example.com/mod/@v/v1.0.0.mod")
	if err != nil {
		t.Fatal(err)
	}
	privGo.Body.Close()
	if privGo.StatusCode != http.StatusBadGateway || fallbackHits.Load() != fbBefore {
		t.Fatalf("private Go upstream leaked to fallback: status=%d fallbackDelta=%d", privGo.StatusCode, fallbackHits.Load()-fbBefore)
	}
	privNpm, err := http.Get(privSrv.URL + "/npm/demo")
	if err != nil {
		t.Fatal(err)
	}
	privNpm.Body.Close()
	if privNpm.StatusCode != http.StatusBadGateway || fallbackHits.Load() != fbBefore {
		t.Fatalf("private npm upstream leaked to fallback: status=%d fallbackDelta=%d", privNpm.StatusCode, fallbackHits.Load()-fbBefore)
	}
	if !isRigHostProxyURL("http://10.42.0.1:7677/go") || !isRigHostProxyURL("http://host.micropod.internal:7677/npm") || isRigHostProxyURL("https://npm.corp.internal") {
		t.Fatal("isRigHostProxyURL classification mismatch")
	}
}
