//go:build linux

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/remotes/docker"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestUseSharedRegistryTransportPreservesCustomTLS(t *testing.T) {
	defaultClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{}}}
	if err := useSharedRegistryTransport(defaultClient); err != nil {
		t.Fatal(err)
	}
	if defaultClient.Transport != sharedRegistryTransport {
		t.Fatalf("expected default TLS transport to be replaced with sharedRegistryTransport")
	}

	customSkip := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	skipClient := &http.Client{Transport: customSkip}
	if err := useSharedRegistryTransport(skipClient); err != nil {
		t.Fatal(err)
	}
	if skipClient.Transport != customSkip {
		t.Fatalf("expected InsecureSkipVerify transport to be preserved")
	}

	customCA := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}
	caClient := &http.Client{Transport: customCA}
	if err := useSharedRegistryTransport(caClient); err != nil {
		t.Fatal(err)
	}
	if caClient.Transport != customCA {
		t.Fatalf("expected custom RootCAs transport to be preserved")
	}
}

func TestAnonRegistryHostCacheReusesBearerTokenAndEvictsOnError(t *testing.T) {
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)
	manifestDigest := digest.FromBytes(manifest)

	var (
		tokenCalls atomic.Int32
		headCalls  atomic.Int32
		unauths    atomic.Int32
		failToken  atomic.Bool
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			tokenCalls.Add(1)
			if failToken.Load() {
				http.Error(w, "temporary outage", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"token":"tok-%d","expires_in":300}`, tokenCalls.Load())
		case strings.HasPrefix(r.URL.Path, "/v2/library/postgres/manifests/"):
			headCalls.Add(1)
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer tok-") {
				unauths.Add(1)
				w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="test.registry",scope="repository:library/postgres:pull"`, srv.URL))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", manifestDigest.String())
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(manifest)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(manifest)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1_900_000_000, 0)
	store := &anonRegistryHostStore{
		entries: map[anonRegistryHostKey]anonRegistryHostEntry{},
		now:     func() time.Time { return now },
	}
	var builds atomic.Int32
	buildHosts := func(host string) ([]docker.RegistryHost, error) {
		builds.Add(1)
		client := &http.Client{Transport: sharedRegistryTransport}
		return []docker.RegistryHost{{
			Client:       client,
			Authorizer:   docker.NewDockerAuthorizer(docker.WithAuthClient(client)),
			Host:         srvURL.Host,
			Scheme:       "http",
			Path:         "/v2",
			Capabilities: docker.HostCapabilityPull | docker.HostCapabilityResolve,
		}}, nil
	}

	resolveOnce := func() (ocispec.Descriptor, error) {
		resolver := docker.NewResolver(docker.ResolverOptions{
			Hosts: func(host string) ([]docker.RegistryHost, error) {
				return store.getOrBuild("test-dir", host, buildHosts)
			},
		})
		_, desc, rerr := resolver.Resolve(context.Background(), srvURL.Host+"/library/postgres:15-alpine")
		if rerr != nil {
			store.evict("test-dir", srvURL.Host)
		}
		return desc, rerr
	}

	// 1st resolve: 401 -> /token -> 200 HEAD.
	desc, err := resolveOnce()
	if err != nil {
		t.Fatalf("1st resolve failed: %v", err)
	}
	if desc.Digest != manifestDigest {
		t.Fatalf("digest = %s, want %s", desc.Digest, manifestDigest)
	}
	if builds.Load() != 1 || tokenCalls.Load() != 1 || unauths.Load() != 1 || headCalls.Load() != 2 {
		t.Fatalf("1st resolve counts: builds=%d tokens=%d 401s=%d heads=%d", builds.Load(), tokenCalls.Load(), unauths.Load(), headCalls.Load())
	}

	// 2nd & 3rd resolves within TTL: reuse cached RegistryHost & Bearer token -> 0 extra 401s, 0 extra /token calls!
	for i := range 2 {
		desc, err = resolveOnce()
		if err != nil {
			t.Fatalf("warm resolve %d failed: %v", i+2, err)
		}
		if desc.Digest != manifestDigest {
			t.Fatalf("warm resolve %d digest = %s, want %s", i+2, desc.Digest, manifestDigest)
		}
	}
	if builds.Load() != 1 || tokenCalls.Load() != 1 || unauths.Load() != 1 || headCalls.Load() != 4 {
		t.Fatalf("warm resolves should reuse bearer token: builds=%d tokens=%d 401s=%d heads=%d", builds.Load(), tokenCalls.Load(), unauths.Load(), headCalls.Load())
	}

	// Advance past anonRegistryHostTTL -> rebuilds host entry cleanly.
	now = now.Add(anonRegistryHostTTL + time.Second)
	failToken.Store(true)
	if _, err := resolveOnce(); err == nil {
		t.Fatal("expected resolve failure when /token returns 503")
	}
	// Eviction on error must ensure the failed bearer-token result does NOT poison the next call.
	failToken.Store(false)
	desc, err = resolveOnce()
	if err != nil {
		t.Fatalf("resolve after transient token failure should recover cleanly: %v", err)
	}
	if desc.Digest != manifestDigest {
		t.Fatalf("recovered digest = %s, want %s", desc.Digest, manifestDigest)
	}
	if builds.Load() != 3 {
		t.Fatalf("expected 3 host builds (initial + failed expired + post-evict recovery), got %d", builds.Load())
	}
}

func TestAnonResolveCoalescerSharesInFlightAndIsolatesCancellation(t *testing.T) {
	c := &anonResolveCoalescer{flights: map[anonResolveKey]*anonResolveFlight{}}
	key := anonResolveKey{hostDir: "", ref: "docker.io/library/postgres:15-alpine"}

	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	want := ocispec.Descriptor{Digest: digest.FromString("postgres-15")}

	fn := func(ctx context.Context) (ocispec.Descriptor, registryFetch, error) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return want, nil, nil
		case <-ctx.Done():
			return ocispec.Descriptor{}, nil, ctx.Err()
		}
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, _, err := c.do(ctx1, key, fn)
		errCh1 <- err
	}()
	<-started

	// Second caller joins the same in-flight resolve.
	var wg sync.WaitGroup
	var got2 ocispec.Descriptor
	var err2 error
	wg.Add(1)
	go func() {
		defer wg.Done()
		got2, _, err2 = c.do(context.Background(), key, fn)
	}()

	// Give goroutine 2 a moment to attach, then cancel caller 1; caller 2 must still succeed.
	time.Sleep(15 * time.Millisecond)
	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err)
	}
	close(release)
	wg.Wait()
	if err2 != nil || got2.Digest != want.Digest {
		t.Fatalf("caller 2 got (%v, %v), want digest %s", got2, err2, want.Digest)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 coalesced upstream call, got %d", calls.Load())
	}
}

func TestAnonymousDigestPullFastPathAndPrivateIsolation(t *testing.T) {
	oldSync := imageSync
	t.Cleanup(func() { imageSync = oldSync })

	var syncCalls atomic.Int32
	testSync := newImageSyncer(func() error {
		syncCalls.Add(1)
		return nil
	})
	durableCutoff := time.Unix(1_700_000_000, 0)
	beforeCutoff := durableCutoff.Add(-5 * time.Minute)
	testSync.durableBefore.Store(durableCutoff.UnixNano())
	imageSync = testSync

	nativePlat := platforms.DefaultSpec()
	makeImage := func(seed string) (string, *types.Descriptor, map[string][]byte, string, string) {
		layerData := []byte("layer-" + seed)
		layerDigest := digest.FromBytes(layerData)
		diffID := digest.FromString("diff-" + seed)
		chainID := identity.ChainID([]digest.Digest{diffID}).String()
		cfgBytes, _ := json.Marshal(ocispec.Image{
			Platform: ocispec.Platform{OS: nativePlat.OS, Architecture: nativePlat.Architecture},
			RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{diffID}},
		})
		cfgDigest := digest.FromBytes(cfgBytes)
		manifestBytes, _ := json.Marshal(ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest,
			Config:    ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: cfgDigest, Size: int64(len(cfgBytes))},
			Layers:    []ocispec.Descriptor{{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: layerDigest, Size: int64(len(layerData))}},
		})
		manifestDigest := digest.FromBytes(manifestBytes)
		target := &types.Descriptor{
			MediaType: ocispec.MediaTypeImageManifest,
			Digest:    manifestDigest.String(),
			Size:      int64(len(manifestBytes)),
		}
		blobs := map[string][]byte{
			manifestDigest.String(): manifestBytes,
			cfgDigest.String():      cfgBytes,
			layerDigest.String():    layerData,
		}
		return manifestDigest.String(), target, blobs, cfgDigest.String(), chainID
	}

	pubDigest, pubTarget, pubBlobs, pubCfg, pubChain := makeImage("playwright-public")
	privDigest, privTarget, privBlobs, privCfg, privChain := makeImage("private-secret")

	pubRef := "mcr.microsoft.com/playwright@" + pubDigest
	privRef := "ghcr.io/private-org/secret@" + privDigest

	blobs := map[string][]byte{}
	created := map[string]time.Time{}
	for k, v := range pubBlobs {
		blobs[k] = v
		created[k] = beforeCutoff
	}
	for k, v := range privBlobs {
		blobs[k] = v
		created[k] = beforeCutoff
	}

	baseStore := &wave2AutoIndexStore{records: map[string]*images.Image{}}
	store := &labelPreservingImageStore{wave2AutoIndexStore: baseStore}
	content := &wave2ContentStore{blobs: blobs, created: created}
	snaps := &wave2Snapshots{infos: map[string]*snapshots.Info{
		pubChain:  {Name: pubChain, Kind: snapshots.Kind_COMMITTED, CreatedAt: timestamppb.New(beforeCutoff)},
		privChain: {Name: privChain, Kind: snapshots.Kind_COMMITTED, CreatedAt: timestamppb.New(beforeCutoff)},
	}}

	criImgs := &countingCRIDigestImages{
		store: baseStore,
		byRef: map[string]struct {
			target *types.Descriptor
			cfgID  string
		}{
			pubRef:  {target: pubTarget, cfgID: pubCfg},
			privRef: {target: privTarget, cfgID: privCfg},
		},
	}

	policyPath := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policyPath, []byte(familyNamesPolicy), 0644); err != nil {
		t.Fatal(err)
	}
	eng := &dockerEngine{
		node: node{
			images:     criImgs,
			imageStore: checkedImageStore{store},
			content:    content,
			snapshots:  snaps,
		},
		cachePolicy: policyLoader{path: policyPath},
	}

	doPull := func(ctx context.Context, ref string, withAuth bool) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1.47/images/create?fromImage="+url.QueryEscape(ref), nil).WithContext(ctx)
		if withAuth {
			req.Header.Set("X-Registry-Auth", base64.URLEncoding.EncodeToString([]byte(`{"username":"ci","password":"secret"}`)))
		}
		rec := httptest.NewRecorder()
		if err := eng.images(rec, req, "create"); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("pull %s (auth=%t): err=%v code=%d body=%s", ref, withAuth, err, rec.Code, rec.Body.String())
		}
	}

	famA := withCacheOrigin(onSocket(jobF), cacheOrigin{hostFacing: false})
	famB := withCacheOrigin(onSocket(jobG), cacheOrigin{hostFacing: false})
	hostCtx := withCacheOrigin(context.Background(), cacheOrigin{hostFacing: true})

	// 1. Private digest pulled WITH auth by Family A -> PullImage runs; NOT marked anonymous.
	doPull(famA, privRef, true)
	if criImgs.pulls.Load() != 1 {
		t.Fatalf("expected 1 PullImage for initial private pull, got %d", criImgs.pulls.Load())
	}
	if store.records[privRef].GetLabels()[pulledAnonymousLabel] != "" {
		t.Fatalf("authenticated pull must NOT set %s", pulledAnonymousLabel)
	}

	// 2. Host pulls private digest without auth -> hits hostFacing localDigestImageReady,
	//    and MUST NOT stamp pulledAnonymousLabel since no live registry check happened.
	hitsBefore := imagePullsLocalDigestHits.Load()
	doPull(hostCtx, privRef, false)
	if criImgs.pulls.Load() != 1 || imagePullsLocalDigestHits.Load() != hitsBefore+1 {
		t.Fatalf("expected hostFacing local digest hit without PullImage: pulls=%d hitsDelta=%d", criImgs.pulls.Load(), imagePullsLocalDigestHits.Load()-hitsBefore)
	}
	if store.records[privRef].GetLabels()[pulledAnonymousLabel] != "" {
		t.Fatalf("hostFacing local fast-path must NOT stamp %s", pulledAnonymousLabel)
	}

	// 3. Family B tries to pull private digest WITHOUT auth -> MUST NOT hit local fast-path!
	hitsBefore = imagePullsLocalDigestHits.Load()
	doPull(famB, privRef, false)
	if criImgs.pulls.Load() != 2 || imagePullsLocalDigestHits.Load() != hitsBefore {
		t.Fatalf("unauthenticated family pull of private digest must call PullImage: pulls=%d hitsDelta=%d", criImgs.pulls.Load(), imagePullsLocalDigestHits.Load()-hitsBefore)
	}

	// 4. Family A pulls public digest WITHOUT auth -> PullImage runs once and stamps pulledAnonymousLabel=1.
	doPull(famA, pubRef, false)
	if criImgs.pulls.Load() != 3 {
		t.Fatalf("expected 3rd PullImage for initial public pull, got %d", criImgs.pulls.Load())
	}
	if store.records[pubRef].GetLabels()[pulledAnonymousLabel] != "1" {
		t.Fatalf("anonymous pull should stamp %s=1, got labels=%v", pulledAnonymousLabel, store.records[pubRef].GetLabels())
	}

	// 5. Family B pulls public digest WITHOUT auth -> HITS localDigestImageReady! 0 PullImage, 0 syncfs!
	hitsBefore = imagePullsLocalDigestHits.Load()
	skippedBefore := imageSyncsSkipped.Load()
	syncsBefore := syncCalls.Load()
	doPull(famB, pubRef, false)
	if criImgs.pulls.Load() != 3 {
		t.Fatalf("warm anonymous family digest pull should skip PullImage, got pulls=%d", criImgs.pulls.Load())
	}
	if imagePullsLocalDigestHits.Load() != hitsBefore+1 || imageSyncsSkipped.Load() != skippedBefore+1 || syncCalls.Load() != syncsBefore {
		t.Fatalf("expected local digest hit + skipped syncfs: hitsDelta=%d skippedDelta=%d syncDelta=%d",
			imagePullsLocalDigestHits.Load()-hitsBefore, imageSyncsSkipped.Load()-skippedBefore, syncCalls.Load()-syncsBefore)
	}

	// 6. Family B pulls public digest WITH auth -> still goes through PullImage to validate credentials.
	doPull(famB, pubRef, true)
	if criImgs.pulls.Load() != 4 {
		t.Fatalf("authenticated family digest pull should still call PullImage, got pulls=%d", criImgs.pulls.Load())
	}
}

type labelPreservingImageStore struct {
	*wave2AutoIndexStore
}

func (s *labelPreservingImageStore) Update(_ context.Context, req *images.UpdateImageRequest, _ ...grpc.CallOption) (*images.UpdateImageResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	img := req.GetImage()
	labels := maps.Clone(img.GetLabels())
	if labels == nil {
		labels = map[string]string{}
	}
	labels[criManagedImage] = "managed"
	stored := &images.Image{
		Name:   img.GetName(),
		Target: img.GetTarget(),
		Labels: labels,
	}
	s.records[img.GetName()] = stored
	return &images.UpdateImageResponse{Image: stored}, nil
}

type countingCRIDigestImages struct {
	cri.ImageServiceClient
	store *wave2AutoIndexStore
	byRef map[string]struct {
		target *types.Descriptor
		cfgID  string
	}
	pulls atomic.Int32
}

func (c *countingCRIDigestImages) PullImage(_ context.Context, req *cri.PullImageRequest, _ ...grpc.CallOption) (*cri.PullImageResponse, error) {
	c.pulls.Add(1)
	raw := req.GetImage().GetImage()
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return nil, err
	}
	canonical := named.(reference.Canonical)
	key := named.Name() + "@" + canonical.Digest().String()
	entry, ok := c.byRef[key]
	if !ok {
		return nil, fmt.Errorf("unknown image %s", key)
	}
	if c.store.records[key] == nil {
		c.store.records[key] = &images.Image{Name: key, Target: entry.target}
	}
	return &cri.PullImageResponse{ImageRef: entry.cfgID}, nil
}

func (c *countingCRIDigestImages) ImageStatus(_ context.Context, req *cri.ImageStatusRequest, _ ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	key := req.GetImage().GetImage()
	if c.store.records[key] == nil {
		return &cri.ImageStatusResponse{}, nil
	}
	if entry, ok := c.byRef[key]; ok {
		return &cri.ImageStatusResponse{Image: &cri.Image{Id: entry.cfgID, RepoDigests: []string{key}}}, nil
	}
	return &cri.ImageStatusResponse{}, nil
}

type countingFakeLeases struct {
	*fakeLeases
	creates, deletes, addResources atomic.Int32
}

func (c *countingFakeLeases) Create(ctx context.Context, req *leases.CreateRequest, opts ...grpc.CallOption) (*leases.CreateResponse, error) {
	c.creates.Add(1)
	return c.fakeLeases.Create(ctx, req, opts...)
}

func (c *countingFakeLeases) Delete(ctx context.Context, req *leases.DeleteRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	c.deletes.Add(1)
	return c.fakeLeases.Delete(ctx, req, opts...)
}

func (c *countingFakeLeases) AddResource(ctx context.Context, req *leases.AddResourceRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	c.addResources.Add(1)
	return c.fakeLeases.AddResource(ctx, req, opts...)
}

func TestRetainPulledSkipsFreshLeaseRebuildAndRenewsAfterWindow(t *testing.T) {
	now := time.Unix(1_850_000_000, 0)
	oldClock := retainNow
	retainNow = func() time.Time { return now }
	t.Cleanup(func() { retainNow = oldClock })

	fl := &countingFakeLeases{fakeLeases: newFakeLeases()}
	n := node{pulledLeases: fl}
	r := &retainFixture{blobs: map[digest.Digest][]byte{}}
	root := r.image(t, "postgres:15-alpine", 1<<20)

	var fetchCalls atomic.Int32
	countedFetch := func(ctx context.Context, d ocispec.Descriptor) ([]byte, error) {
		fetchCalls.Add(1)
		return r.fetch(ctx, d)
	}

	// 1. Initial retain creates lease + adds all 4 resources.
	if err := n.retainPulled(context.Background(), "postgres:15-alpine", root, root, countedFetch); err != nil {
		t.Fatal(err)
	}
	if fl.creates.Load() != 1 || fl.addResources.Load() != 4 || fetchCalls.Load() != 2 {
		t.Fatalf("initial retain counts: creates=%d adds=%d fetches=%d", fl.creates.Load(), fl.addResources.Load(), fetchCalls.Load())
	}

	// 2. Warm burst 5 minutes later (< pulledRetainRenewAfter=15m): 0 writes, 0 fetches!
	now = now.Add(5 * time.Minute)
	if err := n.retainPulled(context.Background(), "postgres:15-alpine", root, root, countedFetch); err != nil {
		t.Fatal(err)
	}
	if fl.creates.Load() != 1 || fl.deletes.Load() != 1 || fl.addResources.Load() != 4 || fetchCalls.Load() != 2 {
		t.Fatalf("fresh burst should skip rebuild: creates=%d deletes=%d adds=%d fetches=%d",
			fl.creates.Load(), fl.deletes.Load(), fl.addResources.Load(), fetchCalls.Load())
	}

	// 3. Past pulledRetainRenewAfter (20 minutes later): renews lease with fresh gc.expire.
	now = now.Add(15 * time.Minute)
	if err := n.retainPulled(context.Background(), "postgres:15-alpine", root, root, countedFetch); err != nil {
		t.Fatal(err)
	}
	if fl.creates.Load() != 2 {
		t.Fatalf("expected renewal after pulledRetainRenewAfter, got creates=%d", fl.creates.Load())
	}
	got := fl.retained()["postgres:15-alpine"]
	wantExp := now.UTC().Add(pulledRetainFor).Format(time.RFC3339)
	if got == nil || got.GetLabels()[containerdGCExpire] != wantExp {
		t.Fatalf("renewed lease expire = %v, want %s", got, wantExp)
	}
}

func TestReclaimBusyPacingAndSharedOSDiskLock(t *testing.T) {
	r := newLiveRig(t, 32*mib, 4*mib, `{}`)
	useFitrim(t, 1<<20, nil)
	if err := os.MkdirAll(cacheRoot, 0755); err != nil {
		t.Fatal(err)
	}
	prevYield, prevPause := reclaimShouldYield, reclaimBusyPause
	t.Cleanup(func() {
		reclaimShouldYield, reclaimBusyPause = prevYield, prevPause
	})
	total, _, ok := statfsBytes(cacheRoot)
	if !ok || total < 4 {
		t.Fatalf("cannot statfs cacheRoot %s", cacheRoot)
	}
	reclaimRange = total / 4
	reclaimBusyPause = 20 * time.Millisecond

	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		rr := httptest.NewRecorder()
		_, err := cachePressureRoutes(r.eng, rr, httptest.NewRequest(http.MethodPost, "/micropod/caches/reclaim", strings.NewReader(body)), "POST", "micropod/caches/reclaim")
		if err != nil {
			rr.Code = 500
			if ae, ok := err.(apiError); ok {
				rr.Code = ae.code
			}
			rr.Body.WriteString(err.Error())
		}
		return rr
	}

	// 1. Busy + non-empty ranges: inserts cooperative pause between ranges (3 pauses for 4 ranges of 8 MiB in 32 MiB).
	reclaimShouldYield = func(*dockerEngine) bool { return true }
	start := time.Now()
	rr := post(`{}`)
	elapsedBusy := time.Since(start)
	if rr.Code != 200 {
		t.Fatalf("busy reclaim failed: %d %s", rr.Code, rr.Body)
	}
	if elapsedBusy < 45*time.Millisecond {
		t.Fatalf("expected busy reclaim to pace between non-empty ranges (>=45ms), took %s", elapsedBusy)
	}

	// 2. Busy + empty (0-byte) ranges: zero pauses!
	fitrimDisk = func(string, uint64, uint64, uint64) (uint64, error) { return 0, nil }
	start = time.Now()
	rr = post(`{}`)
	elapsedEmpty := time.Since(start)
	if rr.Code != 200 {
		t.Fatalf("empty busy reclaim failed: %d %s", rr.Code, rr.Body)
	}
	if elapsedEmpty >= 30*time.Millisecond {
		t.Fatalf("expected zero-byte ranges not to pause, took %s", elapsedEmpty)
	}

	// 3. Shared VM-wide FITRIM lock: while cacheReclaim holds the lock, osDiskReclaim returns errReclaimRunning.
	cacheReclaim.running.Lock()
	_, err := osDiskReclaim.reclaimWithYield(context.Background(), []diskReclaim{{Disk: "os", Path: engineRoot}}, time.Second, true, nil)
	cacheReclaim.running.Unlock()
	if !errors.Is(err, errReclaimRunning) {
		t.Fatalf("expected osDiskReclaim to serialize with cacheReclaim (errReclaimRunning), got %v", err)
	}
}
