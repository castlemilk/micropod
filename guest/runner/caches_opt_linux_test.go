package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Regression test: when an idle gobuild unit is over its cap AND released
// within the 24h live-trim idle age, a janitor pass that MUST free space
// (disk under reserve / over budget) must NOT poison triedFinal in Step 2;
// Steps 3/4 must still partially trim entries older than safetyCutoff (10m).
func TestCapTakeDoesNotPoisonGobuildUnderPressure(t *testing.T) {
	// 16 MiB disk, 2 MiB free (below reserve), unitCapPct=20 (cap ~2.8 MiB).
	r := newLiveRig(t, 16*mib, 2*mib, `{"maxBytes":14680064,"eviction":{"unitCapPct":20}}`)
	// 6 MiB of gobuild entries, 30 minutes old (newer than 24h liveCutoff, older than 10m safetyCutoff).
	for i := range 6 {
		r.entry("gb", i, mib, 30*time.Minute)
	}
	if err := touchUsed("gb", "gobuild"); err != nil {
		t.Fatal(err)
	}
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{
		Reason:    "janitor",
		janitor:   true,
		freeBytes: 3 * mib,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.FreedBytes < 3*mib {
		t.Fatalf("expected >= 3 MiB freed from gobuild under pressure, got %d (short=%d, actions=%+v)",
			res.FreedBytes, res.ShortBytes, res.Actions)
	}
	if !res.TargetReached {
		t.Fatalf("expected TargetReached=true under pressure, got short=%d actions=%+v", res.ShortBytes, res.Actions)
	}
}

func TestGolangCILintCacheAttachAndPartialEvict(t *testing.T) {
	pol := defaultCachePolicy()
	// Image with golangci-lint binary gets GOLANGCI_LINT_CACHE.
	planLint := decide(t, pol, dockerConfig{}, testFacts(golangEnv, nil, "golangci-lint"))
	if st := planLint.Tools["golangcilint"]; st.Mode != "env" || st.Layer != cacheLayerL1 {
		t.Fatalf("expected golangcilint env L1 attach on golangci-lint image, got %+v", st)
	}
	// Image with go binary also gets GOLANGCI_LINT_CACHE (handles runtime install).
	planGo := decide(t, pol, dockerConfig{}, testFacts(golangEnv, nil, "go"))
	if st := planGo.Tools["golangcilint"]; st.Mode != "env" {
		t.Fatalf("expected golangcilint attach on go image, got %+v", st)
	}
	// Non-Go node image skips golangcilint cleanly.
	planNode := decide(t, pol, dockerConfig{}, testFacts([]string{"HOME=/root"}, nil, "node"))
	if st := planNode.Tools["golangcilint"]; st.Mode != "skipped" || st.Reason != skipNotInstalled {
		t.Fatalf("expected golangcilint skipped on node image, got %+v", st)
	}
	// Verify pnpm injects cross-filesystem copy import method.
	pnpmEnv := strings.Join(planNode.ToolEnv["pnpm"], " ")
	if !strings.Contains(pnpmEnv, "pnpm_config_package_import_method=copy") {
		t.Fatalf("expected pnpm_config_package_import_method=copy, got %q", pnpmEnv)
	}

	// Verify partial 00..ff shard eviction on golangcilint unit.
	r := newLiveRig(t, 64*mib, 4*mib, `{}`)
	storeDir := filepath.Join(cacheRoot, "scopes", "lintproj", "golangcilint")
	oldPath := filepath.Join(storeDir, "0a", "old-d")
	hotPath := filepath.Join(storeDir, "0b", "hot-d")
	if err := os.MkdirAll(filepath.Dir(oldPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(hotPath), 0755); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("x"), 2*mib)
	if err := os.WriteFile(oldPath, payload, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hotPath, payload, 0644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(oldPath, oldTime, oldTime)
	if err := os.MkdirAll(filepath.Join(cacheRoot, ".meta", "lintproj"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := touchUsed("lintproj", "golangcilint"); err != nil {
		t.Fatal(err)
	}
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{
		Scope:     "lintproj",
		Tool:      "golangcilint",
		MaxBytes:  2 * mib,
		Reason:    "trim",
		trim:      true,
		freeBytes: mib,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "lintproj", "golangcilint"); a.Action != "partial-evicted" {
		t.Fatalf("expected partial-evicted on golangcilint, got %+v", a)
	}
	if exists(oldPath) {
		t.Fatalf("expected old golangcilint shard entry to be evicted")
	}
	if !exists(hotPath) {
		t.Fatalf("expected hot golangcilint shard entry to be preserved")
	}
}

func TestPartialL0GoModAndNpmEviction(t *testing.T) {
	r := newLiveRig(t, 64*mib, 4*mib, `{}`)

	// 1. Real gomod cache/download layout: old v1.0.0 evicted, hot v2.0.0 preserved.
	gomodRoot := filepath.Join(cacheRoot, "scopes", "global", "gomod")
	vDir := filepath.Join(gomodRoot, "cache", "download", "example.com", "mod", "@v")
	if err := os.MkdirAll(vDir, 0755); err != nil {
		t.Fatal(err)
	}
	blob := bytes.Repeat([]byte("m"), 2*mib)
	oldZip := filepath.Join(vDir, "v1.0.0.zip")
	oldHash := filepath.Join(vDir, "v1.0.0.ziphash")
	hotZip := filepath.Join(vDir, "v2.0.0.zip")
	if err := os.WriteFile(oldZip, blob, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldHash, []byte("h1:abc"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hotZip, blob, 0644); err != nil {
		t.Fatal(err)
	}
	oldT := time.Now().Add(-3 * time.Hour)
	_ = os.Chtimes(oldZip, oldT, oldT)
	_ = os.Chtimes(oldHash, oldT, oldT)
	if err := os.MkdirAll(filepath.Join(cacheRoot, ".meta", "global"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := touchUsed("global", "gomod"); err != nil {
		t.Fatal(err)
	}
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{
		Scope: "global", Tool: "gomod", freeBytes: mib, Reason: "trim", trim: true,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(res, "global", "gomod"); a.Action != "partial-evicted" {
		t.Fatalf("expected partial-evicted on real gomod layout, got %+v", a)
	}
	if exists(oldZip) || exists(oldHash) {
		t.Fatalf("expected v1.0.0 tuple removed")
	}
	if !exists(hotZip) {
		t.Fatalf("expected hot v2.0.0.zip preserved")
	}

	// 2. Real npm _cacache layout: old index + unreferenced blob evicted; shared blob preserved.
	npmRoot := filepath.Join(cacheRoot, "scopes", "global", "npm")
	idxRoot := filepath.Join(npmRoot, "_cacache", "index-v5")
	cntRoot := filepath.Join(npmRoot, "_cacache", "content-v2")
	writeBlob := func(data []byte, age time.Duration) (string, string) {
		sum := sha512.Sum512(data)
		integ := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
		h := hex.EncodeToString(sum[:])
		p := filepath.Join(cntRoot, "sha512", h[:2], h[2:4], h[4:])
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-age)
		_ = os.Chtimes(p, mt, mt)
		return integ, p
	}
	oldInteg, oldBlob := writeBlob(bytes.Repeat([]byte("a"), 2*mib), 4*time.Hour)
	sharedInteg, sharedBlob := writeBlob(bytes.Repeat([]byte("b"), 2*mib), 4*time.Hour)
	writeIdx := func(sub, integ string, age time.Duration) string {
		p := filepath.Join(idxRoot, sub)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf("0000\t{\"key\":\"k\",\"integrity\":%q}\n", integ)
		if err := os.WriteFile(p, []byte(line), 0644); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-age)
		_ = os.Chtimes(p, mt, mt)
		return p
	}
	oldIdx := writeIdx("00/01/old", oldInteg, 4*time.Hour)
	oldSharedIdx := writeIdx("00/02/oldshared", sharedInteg, 3*time.Hour)
	hotSharedIdx := writeIdx("00/03/hotshared", sharedInteg, time.Minute)
	if err := touchUsed("global", "npm"); err != nil {
		t.Fatal(err)
	}
	resNpm, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{
		Scope: "global", Tool: "npm", freeBytes: mib, Reason: "trim", trim: true,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a := actionOf(resNpm, "global", "npm"); a.Action != "partial-evicted" {
		t.Fatalf("expected partial-evicted on real npm layout, got %+v", a)
	}
	if exists(oldIdx) || exists(oldBlob) {
		t.Fatalf("expected old npm index and unreferenced blob removed")
	}
	if !exists(hotSharedIdx) || !exists(sharedBlob) {
		t.Fatalf("expected shared npm blob referenced by hot index preserved (oldSharedIdx=%v)", exists(oldSharedIdx))
	}
}

func TestInodePressureDetection(t *testing.T) {
	oldInodes := cacheDiskInodes
	defer func() { cacheDiskInodes = oldInodes }()
	cacheDiskInodes = func() (uint64, uint64, bool) { return 100_000, 5_000, true } // 5% free -> critical
	p := computeCachePressure(defaultCachePolicy(), nil, 0, 100<<30, 80<<30, true, nil)
	if p.State != pressureCritical || !strings.Contains(p.Reason, "inodes") {
		t.Fatalf("expected critical inode pressure, got %+v", p)
	}
	cacheDiskInodes = func() (uint64, uint64, bool) { return 100_000, 12_000, true } // 12% free -> warn
	p = computeCachePressure(defaultCachePolicy(), nil, 0, 100<<30, 80<<30, true, nil)
	if p.State != pressureWarn || !strings.Contains(p.Reason, "inodes") {
		t.Fatalf("expected warn inode pressure, got %+v", p)
	}
}

func TestSeedPackagesStreamingChunkBoundary(t *testing.T) {
	dir := t.TempDir()
	shard := filepath.Join(dir, "0a")
	if err := os.MkdirAll(shard, 0755); err != nil {
		t.Fatal(err)
	}
	// Place "<mod>@v1.2.3/sub/file.go" right across the 64 KiB streaming chunk boundary.
	var data bytes.Buffer
	data.WriteString("!<arch>\n")
	data.Write(bytes.Repeat([]byte{' '}, seedScanChunkSize-12))
	data.WriteString("github.com/acme/widget@v1.2.3/sub/file.go")
	data.Write(bytes.Repeat([]byte{' '}, 4096))
	if err := os.WriteFile(filepath.Join(shard, "deadbeef-d"), data.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	reqs := []modRequire{{Path: "github.com/acme/widget", Version: "v1.2.3"}}
	pkgs, complete := seedPackagesFirstLook(dir, reqs)
	if !complete || len(pkgs) != 1 || pkgs[0] != "github.com/acme/widget/sub" {
		t.Fatalf("got (%v, %v), want ([github.com/acme/widget/sub], true)", pkgs, complete)
	}
}

func TestAgeTieredPartialEvictionAcrossScopes(t *testing.T) {
	r := newLiveRig(t, 1<<40, 4*mib, `{"maxBytes":10485760,"scopeQuotaBytes":10485760,"eviction":{"unitCapPct":0}}`)
	// Scope A was released slightly earlier (30m ago) so it sits first in LRU
	// order, but all 6 MiB of its build objects are hot (20m old).
	for i := range 6 {
		r.entry("scope-a", i, mib, 20*time.Minute)
	}
	r.unit("scope-a", "gobuild", 0, 30*time.Minute)

	// Scope B was used more recently (15m ago) so it sits second in LRU order,
	// holding 2 MiB of hot objects (15m old) and 6 MiB of stale objects (12h old).
	for i := range 2 {
		r.entry("scope-b", i, mib, 15*time.Minute)
	}
	for i := 2; i < 8; i++ {
		r.entry("scope-b", i, mib, 12*time.Hour)
	}
	r.unit("scope-b", "gobuild", 0, 15*time.Minute)

	// Total is 14 MiB against 10 MiB max (need 4 MiB).
	// Age-tiered partial eviction must reclaim Scope B's 12h-old stale entries
	// first without wiping Scope A's hot 20m-old entries.
	res, err := r.eng.pruneCaches(context.Background(), cachePruneRequest{
		Reason: "test", janitor: true, MaxBytes: 10 * mib,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TargetReached {
		t.Fatalf("expected target reached, got %+v", res)
	}
	snap := r.eng.inspectCaches(true)
	aUsage := unitUsage(t, snap, "scope-a", "gobuild")
	bUsage := unitUsage(t, snap, "scope-b", "gobuild")
	if aUsage.Bytes < 5*mib {
		t.Fatalf("scope-a hot entries were wiped (%d bytes left); want >= 5 MiB preserved while scope-b stale entries are trimmed (scope-b=%d)", aUsage.Bytes, bUsage.Bytes)
	}
	if bUsage.Bytes > 4*mib {
		t.Fatalf("scope-b stale 12h entries were not trimmed first (%d bytes left)", bUsage.Bytes)
	}
}

func TestSwiftPMServiceImageSkipAndJSProxyWiring(t *testing.T) {
	pol := defaultCachePolicy()

	// 1. SwiftPM attaches L0 path cache on images with `swift` binary and is
	//    skipped on non-Swift images.
	swiftFacts := testFacts([]string{"HOME=/root"}, nil, "swift")
	planSwift := decide(t, pol, dockerConfig{}, swiftFacts)
	if st := planSwift.Tools["swiftpm"]; st.Mode != "path" || st.Layer != cacheLayerL0 || st.Path != "/root/.cache/org.swift.swiftpm" {
		t.Fatalf("expected swiftpm L0 path attach on swift image, got %+v", st)
	}
	nodeFacts := testFacts([]string{"HOME=/root"}, nil, "node", "npm", "yarn", "bun")
	planNode := decide(t, pol, dockerConfig{}, nodeFacts)
	if st := planNode.Tools["swiftpm"]; st.Mode != "skipped" || st.Reason != skipNotInstalled {
		t.Fatalf("expected swiftpm skipped on node image, got %+v", st)
	}

	// 2. Pure service containers (postgres, redis, ryuk, minio) skip auto
	//    dependency caches to avoid wasted overlayfs mounts, unless explicitly
	//    requested or running as a CI runner image.
	pgFacts := testFacts([]string{"HOME=/root"}, nil)
	pgFacts.Entrypoint = []string{"docker-entrypoint.sh"}
	pgFacts.Cmd = []string{"postgres"}
	planPG := decide(t, pol, dockerConfig{}, pgFacts)
	if planPG.Reason != planServiceImage || len(planPG.Stores) != 0 {
		t.Fatalf("expected postgres service container to skip caches, got reason=%q stores=%d", planPG.Reason, len(planPG.Stores))
	}
	// Explicit `--cache go` overrides service-image skip.
	planPGExplicit := decide(t, pol, dockerConfig{Labels: map[string]string{"io.micropod.cache": "go"}}, pgFacts)
	if planPGExplicit.Reason == planServiceImage || len(planPGExplicit.Stores) == 0 {
		t.Fatalf("expected explicit --cache go on service image to attach, got %+v", planPGExplicit)
	}
	// Plain shell image (alpine /bin/sh) is NOT a pure service container.
	shFacts := testFacts([]string{"HOME=/root"}, nil)
	shFacts.Cmd = []string{"/bin/sh"}
	planSh := decide(t, pol, dockerConfig{}, shFacts)
	if planSh.Reason == planServiceImage || len(planSh.Stores) == 0 {
		t.Fatalf("shell image falsely skipped as service image: %+v", planSh)
	}
	// CI runner image with RUNNER_TOOL_CACHE is never skipped.
	ghaFacts := testFacts([]string{"HOME=/root", "RUNNER_TOOL_CACHE=/opt/hostedtoolcache"}, nil)
	ghaFacts.Cmd = []string{"postgres"}
	planGHA := decide(t, pol, dockerConfig{}, ghaFacts)
	if planGHA.Reason == planServiceImage {
		t.Fatalf("CI runner image falsely skipped as service image: %+v", planGHA)
	}

	// 3. JS registry proxy wiring: yarn, bun (npm_config_registry) and
	//    yarnberry (YARN_NPM_REGISTRY_SERVER, guarded by .yarnrc.yml).
	proxyPol := defaultCachePolicy()
	proxyPol.NpmRegistry = "http://127.0.0.1:7677/npm"
	planJS := decide(t, proxyPol, dockerConfig{}, nodeFacts)
	for _, kind := range []string{"npm", "pnpm", "yarn", "bun", "yarnberry"} {
		if got := planJS.Proxy[kind]; got != proxyInjected {
			t.Fatalf("%s proxy decision = %q, want %q (all=%+v)", kind, got, proxyInjected, planJS.Proxy)
		}
	}
	if !strings.Contains(strings.Join(planJS.ToolEnv["yarnberry"], " "), "YARN_NPM_REGISTRY_SERVER=http://127.0.0.1:7677/npm") {
		t.Fatalf("expected YARN_NPM_REGISTRY_SERVER in yarnberry ToolEnv, got %v", planJS.ToolEnv["yarnberry"])
	}
	yarnCustomFacts := testFacts([]string{"HOME=/root"}, nil, "node", "yarn")
	yarnCustomFacts.YarnRegistry = map[string]bool{"/root/.yarnrc.yml": true}
	planYarnCustom := decide(t, proxyPol, dockerConfig{}, yarnCustomFacts)
	if got := planYarnCustom.Proxy["yarnberry"]; got != proxySkipNpmrc {
		t.Fatalf("expected yarnberry to respect image .yarnrc.yml, got %q (all=%+v)", got, planYarnCustom.Proxy)
	}
}

func TestCountGoUpperWalkEmptyAndPopulated(t *testing.T) {
	emptyDir := t.TempDir()
	e, u, w, anyEntry := countGoUpperWalk(emptyDir)
	if e != 0 || u != 0 || w != 0 || anyEntry {
		t.Fatalf("empty upper: got (%d,%d,%d,%v), want (0,0,0,false)", e, u, w, anyEntry)
	}
	if err := os.WriteFile(filepath.Join(emptyDir, "trim.txt"), []byte("123456\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, u, w, anyEntry = countGoUpperWalk(emptyDir)
	if e != 0 || w != 0 || !anyEntry {
		t.Fatalf("trim.txt only: got (%d,%d,%d,%v), want (0,*,0,true)", e, u, w, anyEntry)
	}
	shard := filepath.Join(emptyDir, "0a")
	if err := os.MkdirAll(shard, 0o755); err != nil {
		t.Fatal(err)
	}
	validA := filepath.Join(shard, "0a"+strings.Repeat("b", 62)+"-a")
	validD := filepath.Join(shard, "0a"+strings.Repeat("c", 62)+"-d")
	ignored := filepath.Join(shard, "not-an-entry")
	for _, p := range []string{validA, validD, ignored} {
		if err := os.WriteFile(p, bytes.Repeat([]byte("z"), 4096), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e, u, w, anyEntry = countGoUpperWalk(emptyDir)
	if e != 2 || u == 0 || w != 0 || !anyEntry {
		t.Fatalf("populated upper: got (%d,%d,%d,%v), want (2,>0,0,true)", e, u, w, anyEntry)
	}
}
