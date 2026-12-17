package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/timestamppb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// TestStaleIndexRefusalIsImmediatelyRetryDueInPeek verifies that a single
// failure from an older engine's kernel-default index=Y seed overlay refusal
// ("... has 2 links") is both queued by queueStd AND returned immediately by
// peek() despite a future FailedUntil, while multi-failure or unrelated
// failures stay deferred.
func TestStaleIndexRefusalIsImmediatelyRetryDueInPeek(t *testing.T) {
	useSealed(t)
	now := time.Now()
	key := strings.Repeat("b", 64)
	pinnedRef := "docker.io/library/golang@sha256:" + key
	s := engineForPolicy(t, `{"mode":"auto","sealedGo":{"mode":"std","toolchains":["`+pinnedRef+`"]}}`)
	q := newSealedSeeder(s)
	q.now = func() time.Time { return now }

	q.mu.Lock()
	q.keys[key] = sealedKeyInfo{imageID: "sha256:" + key, ref: pinnedRef}
	q.mu.Unlock()

	notrimID := seedBatchID("std", sealedConfigNoTrimpath, key, "", nil)
	trimID := seedBatchID("std", sealedConfigCgo1, key, "", nil)
	cgo0ID := seedBatchID("std", sealedConfigCgo0, key, "", nil)
	modID := seedBatchID("modules", sealedConfigNoTrimpath, key, "sha256:req", []string{"example.com/p"})

	st := loadSealedState(key)
	st.Batches[cgo0ID] = &sealedBatch{
		ID:     cgo0ID,
		Kind:   "std",
		Config: sealedConfigCgo0,
		Status: "published",
	}
	st.Batches[notrimID] = &sealedBatch{
		ID:            notrimID,
		Kind:          "std",
		Config:        sealedConfigNoTrimpath,
		Status:        "failed",
		Reason:        "staged batch refused: f3/f3cc-a has 2 links",
		Deterministic: true,
		Failures:      1,
		FailedUntil:   now.Add(24 * time.Hour).Unix(),
	}
	// Already failed twice (or different reason): must NOT bypass FailedUntil.
	st.Batches[trimID] = &sealedBatch{
		ID:            trimID,
		Kind:          "std",
		Config:        sealedConfigCgo1,
		Status:        "failed",
		Reason:        "staged batch refused: f3/f3cc-a has 2 links",
		Deterministic: true,
		Failures:      2,
		FailedUntil:   now.Add(24 * time.Hour).Unix(),
	}
	// Modules batch with same reason must NOT bypass FailedUntil via std healing.
	st.Batches[modID] = &sealedBatch{
		ID:            modID,
		Kind:          "modules",
		Config:        sealedConfigNoTrimpath,
		Status:        "failed",
		Reason:        "staged batch refused: f3/f3cc-a has 2 links",
		Deterministic: true,
		Failures:      1,
		FailedUntil:   now.Add(24 * time.Hour).Unix(),
	}
	if err := saveSealedState(key, st); err != nil {
		t.Fatal(err)
	}

	set := s.cachePolicy.get().sealed()
	q.queueStd(set)
	got := q.peek(set)
	if got == nil || got.id != notrimID {
		t.Fatalf("peek() = %+v, want healed std batch %s", got, notrimID)
	}

	// Non-matching std (Failures==2) and modules batches remain blocked by retryDue.
	if q.retryDue(&seedJob{id: trimID, key: key, kind: "std"}, now) {
		t.Fatalf("expected Failures=2 std batch %s to stay deferred until FailedUntil", trimID)
	}
	if q.retryDue(&seedJob{id: modID, key: key, kind: "modules"}, now) {
		t.Fatalf("expected modules batch %s to stay deferred until FailedUntil", modID)
	}
}

// TestEmptyPathReaderStoreSkipsKernelOverlayMountAndParallelMountsPreserveOrder
// verifies three v0.24.13 cache-mount optimizations:
//  1. Empty existing and absent path-mode stores (yarn, cargo) bypass kernel
//     overlayfs and still expose writable ephemeral directories & lock files.
//  2. Parallel preparation of multiple held stores runs concurrently without
//     races and preserves deterministic attachment ordering.
//  3. mountCacheOverlay skips removeCacheOverlay/unmountCacheView when baseDir
//     does not exist yet, while still cleaning up pre-existing baseDirs.
func TestEmptyPathReaderStoreSkipsKernelOverlayMountAndParallelMountsPreserveOrder(t *testing.T) {
	useFence(t, "boot-v02413-cow")

	// (3) Verify mountCacheOverlay skips unmountCacheView on fresh baseDir.
	t.Run("mountCacheOverlay_skips_unmount_on_fresh_baseDir", func(t *testing.T) {
		prevUnmount := unmountCacheView
		t.Cleanup(func() { unmountCacheView = prevUnmount })
		var unmountCalls atomic.Int32
		unmountCacheView = func(string) error {
			unmountCalls.Add(1)
			return unix.EINVAL
		}
		tmp := t.TempDir()
		fresh := filepath.Join(tmp, "fresh-view")
		// Pass a path with a comma in upperDir? No, that returns before Lstat.
		// Call mountCacheOverlay on fresh dir; in unprivileged container Mount
		// returns EPERM (or succeeds if root), either way Lstat(fresh) failed
		// so unmountCacheView must NOT have been called prior to mount.
		merged, err := mountCacheOverlay(nil, fresh, cacheViewOptions{})
		if err == nil {
			t.Cleanup(func() { _ = prevUnmount(merged); _ = os.RemoveAll(fresh) })
		}
		if unmountCalls.Load() != 0 {
			t.Fatalf("fresh baseDir called unmountCacheView %d times, want 0", unmountCalls.Load())
		}

		existing := filepath.Join(tmp, "stale-view")
		if err := os.MkdirAll(filepath.Join(existing, "upper"), 0700); err != nil {
			t.Fatal(err)
		}
		merged2, err2 := mountCacheOverlay(nil, existing, cacheViewOptions{})
		if err2 == nil {
			t.Cleanup(func() { _ = prevUnmount(merged2); _ = os.RemoveAll(existing) })
		}
		if unmountCalls.Load() != 1 {
			t.Fatalf("existing baseDir called unmountCacheView %d times, want 1", unmountCalls.Load())
		}
	})

	// (1) & (2) Verify empty/absent path-mode bypass + parallel mount concurrency.
	oldMount, oldSkip, oldParallel := cacheOverlayMount, skipEmptyReaderOverlay, parallelCacheMount
	t.Cleanup(func() {
		cacheOverlayMount, skipEmptyReaderOverlay, parallelCacheMount = oldMount, oldSkip, oldParallel
	})
	skipEmptyReaderOverlay = func() bool { return true }
	parallelCacheMount = func() bool { return true }

	// Populate gomod and npm; create empty yarn dir; leave cargo nonexistent.
	fillStore(t, "marker", "populated")
	if err := os.MkdirAll(filepath.Join(cacheRoot, "scopes/default/npm"), 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheRoot, "scopes/default/npm/pkg.tgz"), []byte("tar"), 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cacheRoot, "scopes/default/yarn/u0"), 0777); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var mounted []string
	var active atomic.Int32
	var maxActive atomic.Int32
	bothIn := make(chan struct{})
	var arrived atomic.Int32
	cacheOverlayMount = func(lowers []string, baseDir string, _ cacheViewOptions) (string, error) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		if arrived.Add(1) == 2 {
			close(bothIn)
		}
		select {
		case <-bothIn:
		case <-time.After(2 * time.Second):
		}
		defer active.Add(-1)

		mu.Lock()
		mounted = append(mounted, filepath.Base(baseDir))
		mu.Unlock()
		merged := filepath.Join(baseDir, "merged")
		if err := os.MkdirAll(merged, 0777); err != nil {
			return "", err
		}
		return merged, nil
	}

	facts := testFacts(
		append([]string{"CARGO_HOME=/usr/local/cargo", "HOME=/root"}, golangEnv...),
		map[string]pathFact{"/usr/local/cargo": dirFact},
		"go", "node", "npm", "yarn",
	)
	plan := decide(t, defaultCachePolicy(), dockerConfig{Labels: map[string]string{
		"io.micropod.cache":       "gomod,gobuild,npm,yarn,cargo",
		"io.micropod.cache.trust": "untrusted",
	}}, facts)

	shim := filepath.Join(filepath.Dir(cacheRoot), "parallel-cow", "shim")
	a := openCacheMounts(&plan, shim)
	defer a.close()

	// Parallel execution must have overlapped at least 2 overlay mounts.
	if maxActive.Load() < 2 {
		t.Fatalf("expected concurrent overlay mounts (maxActive >= 2), got %d (mounted=%v)", maxActive.Load(), mounted)
	}
	// Empty yarn (exists on disk, 0 entries) and absent cargo (path-mode, lower==nil)
	// must NOT have invoked cacheOverlayMount.
	for _, m := range mounted {
		if strings.Contains(m, "yarn") || strings.Contains(m, "cargo") {
			t.Fatalf("empty/absent path-mode store unexpectedly called cacheOverlayMount: %v", mounted)
		}
	}
	for _, want := range []string{"gomod", "gobuild", "npm"} {
		if !slices.ContainsFunc(mounted, func(s string) bool { return strings.Contains(s, want) }) {
			t.Fatalf("expected %s to call cacheOverlayMount, got %v", want, mounted)
		}
	}
	for _, kind := range []string{"gomod", "gobuild", "npm", "yarn", "cargo"} {
		if a.access[kind] != accessCopyOnWrite || a.skipped[kind] != "" {
			t.Fatalf("%s: access=%q skipped=%q, want copy-on-write and unskipped", kind, a.access[kind], a.skipped[kind])
		}
	}
	// Cargo's subdirectories and writable lock files must exist in its ephemeral dir.
	_, cargoReg := mountAt(t, a, "/usr/local/cargo/registry")
	_, cargoLock := mountAt(t, a, "/usr/local/cargo/.package-cache")
	if err := os.WriteFile(filepath.Join(cargoReg, "crate.tar"), []byte("ok"), 0666); err != nil {
		t.Fatalf("write into ephemeral cargo registry: %v", err)
	}
	if err := os.WriteFile(cargoLock, []byte("lock"), 0666); err != nil {
		t.Fatalf("write into ephemeral cargo lock file: %v", err)
	}
	// Deterministic unit order matches plan.Stores order for held stores.
	wantHeldUnits := []string{"gomod", "gobuild", "npm", "yarn.u0"}
	if !slices.Equal(a.units, wantHeldUnits) {
		t.Fatalf("a.units = %v, want deterministic order %v", a.units, wantHeldUnits)
	}
	// Ephemeral directories are cleaned up cleanly on release.
	_, yarnSrc := mountAt(t, a, "/usr/local/share/.cache/yarn")
	a.release()
	if exists(filepath.Dir(yarnSrc)) {
		t.Fatalf("ephemeral yarn view survived release: %s", filepath.Dir(yarnSrc))
	}
	if exists(filepath.Dir(filepath.Dir(cargoReg))) {
		t.Fatalf("ephemeral cargo view survived release: %s", filepath.Dir(filepath.Dir(cargoReg)))
	}
}

type v02413CountingRegistry struct {
	*fakeRegistry
	fetches atomic.Int32
}

func (r *v02413CountingRegistry) resolve(ctx context.Context, ref string, auth *cri.AuthConfig) (ocispec.Descriptor, registryFetch, error) {
	root, fetch, err := r.fakeRegistry.resolve(ctx, ref, auth)
	if err != nil {
		return root, fetch, err
	}
	return root, func(ctx context.Context, d ocispec.Descriptor) ([]byte, error) {
		r.fetches.Add(1)
		return fetch(ctx, d)
	}, nil
}

// TestPullEmulatedImageReusesLocalStoreAndSkipsSyncfs verifies that a warm
// `--platform linux/amd64` pull reads its index/manifest from the local content
// store via storedFirst (0 registry blob fetches), skips containerd's transfer
// service when every blob and committed layer snapshot is already local, and
// skips imageSync.Sync() when every blob and snapshot predates DurableBefore.
func TestPullEmulatedImageReusesLocalStoreAndSkipsSyncfs(t *testing.T) {
	oldSync := imageSync
	t.Cleanup(func() { imageSync = oldSync })

	var syncCalls atomic.Int32
	testSync := newImageSyncer(func() error {
		syncCalls.Add(1)
		return nil
	})
	durableCutoff := time.Unix(1_750_000_000, 0)
	beforeCutoff := durableCutoff.Add(-5 * time.Minute)
	afterCutoff := durableCutoff.Add(5 * time.Minute)
	testSync.durableBefore.Store(durableCutoff.UnixNano())
	imageSync = testSync

	f := newEmulatedPullFixture(t)
	f.store.index = true
	countingReg := &v02413CountingRegistry{fakeRegistry: f.registry}
	f.s.node.registry = countingReg

	// Decode the amd64 manifest from the fixture so we can populate its exact
	// layer blob and committed layer snapshot in local content + snapshot stores.
	var amdManifest ocispec.Manifest
	if err := json.Unmarshal(f.registry.blobs[f.amd64.Digest.String()], &amdManifest); err != nil {
		t.Fatal(err)
	}
	var amdCfg ocispec.Image
	if err := json.Unmarshal(f.registry.blobs[amdManifest.Config.Digest.String()], &amdCfg); err != nil {
		t.Fatal(err)
	}
	chainID := identity.ChainID(amdCfg.RootFS.DiffIDs).String()

	blobs := map[string][]byte{}
	created := map[string]time.Time{}
	for k, v := range f.registry.blobs {
		blobs[k] = v
		created[k] = beforeCutoff
	}
	// Fixture layer descriptor has Size=10 and digest=FromString("amd64 blob");
	// store an exact-size entry so checkBlob(layer) passes size & existence checks.
	for _, layer := range amdManifest.Layers {
		blobs[layer.Digest.String()] = make([]byte, layer.Size)
		created[layer.Digest.String()] = beforeCutoff
	}

	content := &wave2ContentStore{blobs: blobs, created: created}
	snaps := &wave2Snapshots{infos: map[string]*snapshots.Info{
		chainID: {Name: chainID, Kind: snapshots.Kind_COMMITTED, CreatedAt: timestamppb.New(beforeCutoff)},
	}}
	f.s.node.content = content
	f.s.node.snapshots = snaps

	skippedBefore := imageSyncsSkipped.Load()

	// Case A1: pinned record does not exist yet, all blobs + snapshot are local and durable.
	w, err := f.pull(t, "fromImage=alpine&tag=3.20&platform=linux%2Famd64")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("warm emulated pull 1 = %v %d %s", err, w.Code, w.Body)
	}
	if countingReg.fetches.Load() != 0 {
		t.Fatalf("expected storedFirst to serve index locally (0 registry fetches), got %d", countingReg.fetches.Load())
	}
	if len(f.puller.pulls) != 0 {
		t.Fatalf("expected local reuse to skip pullPlatform, got pulls=%v", f.puller.pulls)
	}
	if syncCalls.Load() != 0 {
		t.Fatalf("expected durable local reuse to skip imageSync.Sync, got %d sync calls", syncCalls.Load())
	}
	if imageSyncsSkipped.Load() != skippedBefore+1 {
		t.Fatalf("expected imageSyncsSkipped to increment by 1, delta=%d", imageSyncsSkipped.Load()-skippedBefore)
	}
	pinned := "docker.io/library/alpine@" + f.amd64.Digest.String()
	tag := "docker.io/library/alpine:3.20"
	rec := f.store.refs[pinned]
	if rec == nil || rec.Labels[emulatedIndexLabel] != f.index.Digest.String() ||
		rec.Labels[emulatedPlatformLabel] != "linux/amd64" || rec.Labels[emulatedTagLabel(tag)] != tag ||
		rec.Labels[criManagedImage] != "managed" {
		t.Fatalf("pinned record labels unexpected: %+v", rec)
	}
	if got := f.store.refs[tag]; got == nil || got.Target.Digest != f.amd64.Digest.String() {
		t.Fatalf("tag target = %+v, want amd64 manifest", got)
	}

	// Case A2: second warm pull when pinned record is already present & CRI-managed.
	w, err = f.pull(t, "fromImage=alpine&tag=3.20&platform=linux%2Famd64")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("warm emulated pull 2 = %v %d %s", err, w.Code, w.Body)
	}
	if countingReg.fetches.Load() != 0 || len(f.puller.pulls) != 0 || syncCalls.Load() != 0 {
		t.Fatalf("second warm pull did unexpected work: fetches=%d pulls=%v syncs=%d", countingReg.fetches.Load(), f.puller.pulls, syncCalls.Load())
	}

	// Case B: snapshot was committed AFTER durableCutoff -> still skips pullPlatform,
	// but MUST run imageSync.Sync() for crash durability.
	snaps.infos[chainID] = &snapshots.Info{Name: chainID, Kind: snapshots.Kind_COMMITTED, CreatedAt: timestamppb.New(afterCutoff)}
	w, err = f.pull(t, "fromImage=alpine&tag=3.20&platform=linux%2Famd64")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("non-durable warm emulated pull = %v %d %s", err, w.Code, w.Body)
	}
	if len(f.puller.pulls) != 0 {
		t.Fatalf("expected non-durable local image to still skip pullPlatform, got %v", f.puller.pulls)
	}
	if syncCalls.Load() != 1 {
		t.Fatalf("expected non-durable local reuse to run imageSync.Sync once, got %d", syncCalls.Load())
	}

	// Case C: missing layer snapshot -> must fall back cleanly to pullPlatform + sync.
	delete(snaps.infos, chainID)
	w, err = f.pull(t, "fromImage=alpine&tag=3.20&platform=linux%2Famd64")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("fallback emulated pull = %v %d %s", err, w.Code, w.Body)
	}
	if len(f.puller.pulls) != 1 {
		t.Fatalf("expected fallback to pullPlatform when snapshot missing, got pulls=%v", f.puller.pulls)
	}
	if syncCalls.Load() != 2 {
		t.Fatalf("expected fallback pull to run imageSync.Sync, got %d", syncCalls.Load())
	}
}
