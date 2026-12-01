package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	contentapi "github.com/containerd/containerd/api/services/content/v1"
	images "github.com/containerd/containerd/api/services/images/v1"
	leases "github.com/containerd/containerd/api/services/leases/v1"
	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fakeLeases is containerd's leases service as retention and a collection
// use it: leases with labels, creation times and resources.
type fakeLeases struct {
	mu        sync.Mutex
	clock     time.Time
	leases    map[string]*leases.Lease
	resources map[string][]*leases.Resource
	syncs     int // synchronous deletes (a collection)
}

func newFakeLeases() *fakeLeases {
	return &fakeLeases{clock: time.Unix(1_800_000_000, 0), leases: map[string]*leases.Lease{}, resources: map[string][]*leases.Resource{}}
}

func (f *fakeLeases) Create(_ context.Context, req *leases.CreateRequest, _ ...grpc.CallOption) (*leases.CreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leases[req.GetID()] != nil {
		return nil, status.Error(codes.AlreadyExists, "lease exists")
	}
	f.clock = f.clock.Add(time.Second)
	l := &leases.Lease{ID: req.GetID(), Labels: maps.Clone(req.GetLabels()), CreatedAt: timestamppb.New(f.clock)}
	f.leases[req.GetID()] = l
	return &leases.CreateResponse{Lease: l}, nil
}

func (f *fakeLeases) AddResource(_ context.Context, req *leases.AddResourceRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leases[req.GetID()] == nil {
		return nil, status.Error(codes.NotFound, "no lease")
	}
	f.resources[req.GetID()] = append(f.resources[req.GetID()], req.GetResource())
	return &emptypb.Empty{}, nil
}

func (f *fakeLeases) Delete(_ context.Context, req *leases.DeleteRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.GetSync() {
		f.syncs++
	}
	if f.leases[req.GetID()] == nil {
		return nil, status.Error(codes.NotFound, "no lease")
	}
	delete(f.leases, req.GetID())
	delete(f.resources, req.GetID())
	return &emptypb.Empty{}, nil
}

func (f *fakeLeases) List(context.Context, *leases.ListRequest, ...grpc.CallOption) (*leases.ListResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &leases.ListResponse{}
	for _, id := range slices.Sorted(maps.Keys(f.leases)) {
		out.Leases = append(out.Leases, f.leases[id])
	}
	return out, nil
}

func (f *fakeLeases) ListResources(_ context.Context, req *leases.ListResourcesRequest, _ ...grpc.CallOption) (*leases.ListResourcesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &leases.ListResourcesResponse{Resources: slices.Clone(f.resources[req.GetID()])}, nil
}

func (f *fakeLeases) DeleteResource(_ context.Context, req *leases.DeleteResourceRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resources[req.GetID()] = slices.DeleteFunc(f.resources[req.GetID()], func(r *leases.Resource) bool {
		return r.GetID() == req.GetResource().GetID() && r.GetType() == req.GetResource().GetType()
	})
	return &emptypb.Empty{}, nil
}

// retained are the retention leases by the name each was pulled as.
func (f *fakeLeases) retained() map[string]*leases.Lease {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]*leases.Lease{}
	for id, l := range f.leases {
		if strings.HasPrefix(id, pulledLeasePrefix) {
			out[l.GetLabels()[pulledLeaseName]] = l
		}
	}
	return out
}

func (f *fakeLeases) resourceIDs(id string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.resources[id] {
		out = append(out, r.GetType()+" "+r.GetID())
	}
	return out
}

func withRetainClock(t *testing.T, now time.Time) {
	t.Helper()
	old := retainNow
	retainNow = func() time.Time { return now }
	t.Cleanup(func() { retainNow = old })
}

// pullWithAuth is a family's pull that sends registry credentials.
func pullWithAuth(t *testing.T, s *dockerEngine, ctx context.Context, ref string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1.47/images/create?fromImage="+url.QueryEscape(ref), nil).WithContext(ctx)
	req.Header.Set("X-Registry-Auth", base64.URLEncoding.EncodeToString([]byte(`{"username":"ci","password":"synthetic"}`)))
	rec := httptest.NewRecorder()
	if err := s.images(rec, req, "create"); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("pull %s with credentials: %v %d %s", ref, err, rec.Code, rec.Body.String())
	}
}

// An anonymous pull on a job's socket (imageNames family) leaves a lease of
// the engine's own that holds what the pull stored, for a day, whatever then
// happens to the family's names; the next job's pull of the tag renews it.
// The lease is no name: the machine's socket and another job's still do not
// run the image by its tag until they pull it themselves.
func TestAnAnonymousFamilyPullIsKeptForTheNextJob(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	withRetainClock(t, now)
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	fl := newFakeLeases()
	s.node.pulledLeases = fl
	w.publish("testcontainers/ryuk:0.14.0", "ryuk")
	f, g := onSocket(jobF), onSocket(jobG)
	pull(t, s, f, "testcontainers/ryuk:0.14.0")

	got := fl.retained()
	l := got["testcontainers/ryuk:0.14.0"]
	if len(got) != 1 || l == nil {
		t.Fatalf("retention leases %v, want one for testcontainers/ryuk:0.14.0", slices.Collect(maps.Keys(got)))
	}
	if want := now.UTC().Add(24 * time.Hour).Format(time.RFC3339); l.GetLabels()[containerdGCExpire] != want {
		t.Errorf("lease expires %q, want %q (a day after the pull)", l.GetLabels()[containerdGCExpire], want)
	}
	w.mu.Lock()
	root := w.registry[worldName(t, "testcontainers/ryuk:0.14.0")].GetDigest()
	w.mu.Unlock()
	if l.GetID() != pulledLeaseID(digest.Digest(root)) {
		t.Errorf("lease %s, want it named by the pulled root %s", l.GetID(), root)
	}
	// The world's 512-byte manifest names a 2-byte config and no layer, and
	// its config no diff ID, so the lease holds the manifest and the config
	// only.
	wantRes := []string{"content " + root, "content sha256:" + strings.Repeat("c", 64)}
	if res := fl.resourceIDs(l.GetID()); !slices.Equal(res, wantRes) {
		t.Errorf("lease resources %q, want %q", res, wantRes)
	}
	if l.GetLabels()[pulledLeaseBytes] != "514" {
		t.Errorf("lease bytes %q, want 514 (the manifest and the config)", l.GetLabels()[pulledLeaseBytes])
	}

	// The lease names nothing: the machine and the other job still find no
	// image under the tag.
	if id := runs(t, s, context.Background(), "testcontainers/ryuk:0.14.0"); id != "" {
		t.Errorf("the machine runs %q for the tag after a job's pull, want none", id)
	}
	if id := runs(t, s, g, "testcontainers/ryuk:0.14.0"); id != "" {
		t.Errorf("another job runs %q for the tag it never pulled, want none", id)
	}

	// The family goes; the lease stays.
	if _, err := s.removeScopeImages(context.Background(), socketImageKey(jobF), false); err != nil {
		t.Fatal(err)
	}
	if got := fl.retained(); got["testcontainers/ryuk:0.14.0"] == nil {
		t.Fatal("the lease went with the family's names")
	}

	// The next job pulls the tag (asking the registry, as before) and the
	// lease is renewed: one lease, dated by the later pull.
	withRetainClock(t, now.Add(time.Hour))
	before := len(w.pulls)
	pull(t, s, g, "testcontainers/ryuk:0.14.0")
	if !slices.ContainsFunc(w.pulls[before:], func(p string) bool { return strings.HasPrefix(p, "resolve ") }) {
		t.Errorf("the next job's pull did not resolve the tag at its registry: %q", w.pulls[before:])
	}
	got = fl.retained()
	if len(got) != 1 {
		t.Fatalf("retention leases after the second pull: %d, want 1", len(got))
	}
	if want := now.Add(25 * time.Hour).UTC().Format(time.RFC3339); got["testcontainers/ryuk:0.14.0"].GetLabels()[containerdGCExpire] != want {
		t.Errorf("renewed lease expires %q, want %q", got["testcontainers/ryuk:0.14.0"].GetLabels()[containerdGCExpire], want)
	}
}

// A pull that sent registry credentials is the job's own: its content goes
// with the family's names, as before.
func TestAFamilyPullWithCredentialsIsNotKept(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	fl := newFakeLeases()
	s.node.pulledLeases = fl
	w.publish("private/app:1", "private app")
	pullWithAuth(t, s, onSocket(jobF), "private/app:1")
	if got := fl.retained(); len(got) != 0 {
		t.Fatalf("a pull with credentials left retention leases %v", slices.Collect(maps.Keys(got)))
	}
	// On the machine's own socket (a CRI pull, a name of the machine's)
	// nothing is leased either: the name holds the image.
	w.publish("library/redis:7", "redis")
	pull(t, s, context.Background(), "library/redis:7")
	if got := fl.retained(); len(got) != 0 {
		t.Fatalf("the machine's own pull left retention leases %v", slices.Collect(maps.Keys(got)))
	}
}

// retainFixture is a store of one-layer images for retainPulled: each name's
// manifest, config and layer, with the layer size given.
type retainFixture struct {
	blobs map[digest.Digest][]byte
}

func (r *retainFixture) image(t *testing.T, name string, layerBytes int64) (root ocispec.Descriptor) {
	t.Helper()
	put := func(mediaType string, v any) ocispec.Descriptor {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		d := digest.FromBytes(b)
		r.blobs[d] = b
		return ocispec.Descriptor{MediaType: mediaType, Digest: d, Size: int64(len(b))}
	}
	diff := digest.FromString("layer of " + name)
	config := put(ocispec.MediaTypeImageConfig, ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "arm64"},
		RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{diff}}})
	layer := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString("blob of " + name), Size: layerBytes}
	return put(ocispec.MediaTypeImageManifest, ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: []ocispec.Descriptor{layer}})
}

func (r *retainFixture) fetch(_ context.Context, d ocispec.Descriptor) ([]byte, error) {
	if b, ok := r.blobs[d.Digest]; ok {
		return b, nil
	}
	return nil, fmt.Errorf("%s: not in the store", d.Digest)
}

// Retention holds the newest 32 images and at most 4 GiB of their layers;
// an image larger than that is not held at all. Each lease names the
// manifest, config, layer and the snapshot the layer unpacks to.
func TestRetainedPullsAreBounded(t *testing.T) {
	fl := newFakeLeases()
	n := node{pulledLeases: fl}
	r := &retainFixture{blobs: map[digest.Digest][]byte{}}
	ctx := context.Background()
	for i := range pulledRetainMax + 2 {
		root := r.image(t, fmt.Sprintf("img-%02d", i), 1<<20)
		if err := n.retainPulled(ctx, fmt.Sprintf("img-%02d", i), root, root, r.fetch); err != nil {
			t.Fatal(err)
		}
	}
	got := fl.retained()
	if len(got) != pulledRetainMax || got["img-00"] != nil || got["img-01"] != nil || got[fmt.Sprintf("img-%02d", pulledRetainMax+1)] == nil {
		t.Fatalf("held %d images (img-00 %v, img-01 %v), want the newest %d", len(got), got["img-00"] != nil, got["img-01"] != nil, pulledRetainMax)
	}
	newest := got[fmt.Sprintf("img-%02d", pulledRetainMax+1)]
	res := fl.resourceIDs(newest.GetID())
	if len(res) != 4 || !strings.HasPrefix(res[0], "content sha256:") || !strings.HasPrefix(res[3], snapshotLeaseType()+" sha256:") {
		t.Errorf("lease resources %q, want the manifest, config, layer and the layer's snapshot", res)
	}
	manifestBytes := int64(len(r.blobs[digest.NewDigestFromEncoded(digest.SHA256, strings.TrimPrefix(newest.GetID(), pulledLeasePrefix))]))
	if want := strconv.FormatInt(manifestBytes+1<<20+int64(len(r.blobs[mustConfigOf(t, r, newest.GetID())])), 10); newest.GetLabels()[pulledLeaseBytes] != want {
		t.Errorf("lease bytes %q, want %s (manifest, config and layer)", newest.GetLabels()[pulledLeaseBytes], want)
	}

	// By size: a 3 GiB image and then a 2 GiB one leave only the newer.
	fl = newFakeLeases()
	n = node{pulledLeases: fl}
	for _, c := range []struct {
		name string
		size int64
	}{{"big", 3 << 30}, {"bigger", 2 << 30}} {
		root := r.image(t, c.name, c.size)
		if err := n.retainPulled(ctx, c.name, root, root, r.fetch); err != nil {
			t.Fatal(err)
		}
	}
	if got := fl.retained(); len(got) != 1 || got["bigger"] == nil {
		t.Fatalf("held %v, want only the newer of two images over 4 GiB together", slices.Collect(maps.Keys(got)))
	}
	// Larger than the whole budget: not held, and nothing else released.
	root := r.image(t, "huge", 5<<30)
	if err := n.retainPulled(ctx, "huge", root, root, r.fetch); err != nil {
		t.Fatal(err)
	}
	if got := fl.retained(); len(got) != 1 || got["bigger"] == nil {
		t.Fatalf("held %v after a 5 GiB pull, want bigger alone", slices.Collect(maps.Keys(got)))
	}
	// A manifest the store cannot read retains nothing.
	missing := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.FromString("gone"), Size: 10}
	if err := n.retainPulled(ctx, "gone", missing, missing, r.fetch); err == nil {
		t.Error("retaining an unreadable manifest succeeded")
	}
}

// mustConfigOf is the config digest of the manifest the lease id names.
func mustConfigOf(t *testing.T, r *retainFixture, leaseID string) digest.Digest {
	t.Helper()
	d := digest.NewDigestFromEncoded(digest.SHA256, strings.TrimPrefix(leaseID, pulledLeasePrefix))
	var m ocispec.Manifest
	if err := json.Unmarshal(r.blobs[d], &m); err != nil {
		t.Fatal(err)
	}
	return m.Config.Digest
}

// emptyContent and emptySnaps are a content store and a snapshotter that list
// nothing.
type emptyContent struct{ contentapi.ContentClient }

func (emptyContent) List(context.Context, *contentapi.ListContentRequest, ...grpc.CallOption) (contentapi.Content_ListClient, error) {
	return &contentList{}, nil
}

func (emptyContent) Read(context.Context, *contentapi.ReadContentRequest, ...grpc.CallOption) (contentapi.Content_ReadClient, error) {
	return &errStream{err: status.Error(codes.NotFound, "no such blob")}, nil
}

type emptySnaps struct{ snapshotStore }

func (emptySnaps) List(context.Context, *snapshots.ListSnapshotsRequest, ...grpc.CallOption) (snapshots.Snapshots_ListClient, error) {
	return &snapList{}, nil
}

// A machine-wide `docker image prune -a` releases what retention holds and
// collects it, as far as its filters take it (a retained image has no
// labels and was created at its last pull), and counts the unpacked layers
// it gave back; a prune of dangling images, and any prune on a job's
// socket, leave it.
func TestAMachineWidePruneReleasesRetainedPulls(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	fl := newFakeLeases()
	s.node.pulledLeases, s.node.storeLeases = fl, fl
	s.node.content, s.node.snapStore = emptyContent{}, emptySnaps{}
	// The layer snapshot the pull unpacked: 7000 bytes, gone after the
	// collection (the snapshotter lists nothing).
	chain := "sha256:" + strings.Repeat("e", 64)
	s.node.imageUsage = &dfSnapshots{sizes: map[string]int64{chain: 7000}}
	w.publish("moby/buildkit:buildx-stable-1", "buildkit")
	pull(t, s, onSocket(jobF), "moby/buildkit:buildx-stable-1")
	lease := fl.retained()["moby/buildkit:buildx-stable-1"]
	if lease == nil {
		t.Fatal("the pull was not retained")
	}
	if _, err := fl.AddResource(context.Background(), &leases.AddResourceRequest{ID: lease.GetID(),
		Resource: &leases.Resource{Type: snapshotLeaseType(), ID: chain}}); err != nil {
		t.Fatal(err)
	}
	// The family went and containerd collected its records: only the lease
	// is left.
	w.mu.Lock()
	w.records = map[string]*images.Image{}
	w.mu.Unlock()
	prune := func(ctx context.Context, filters string) int64 {
		t.Helper()
		target := "/images/prune"
		if filters != "" {
			target += "?filters=" + url.QueryEscape(filters)
		}
		rec := httptest.NewRecorder()
		if err := s.pruneImages(rec, httptest.NewRequest(http.MethodPost, target, nil).WithContext(ctx)); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("prune %s: %v %d %s", filters, err, rec.Code, rec.Body.String())
		}
		var body struct{ SpaceReclaimed int64 }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.SpaceReclaimed
	}
	created := lease.GetCreatedAt().AsTime()
	prune(context.Background(), "")
	prune(onSocket(jobF), `{"dangling":["false"]}`)
	prune(onHeader("job-f"), `{"dangling":["false"]}`)
	// A label filter takes no retained image; until takes one pulled
	// before its time only.
	prune(context.Background(), `{"dangling":["false"],"label":["keep=no"]}`)
	prune(context.Background(), fmt.Sprintf(`{"dangling":["false"],"until":["%d"]}`, created.Add(-time.Minute).Unix()))
	if len(fl.retained()) != 1 || fl.syncs != 0 {
		t.Fatalf("after a dangling prune, jobs' prunes -a and filtered ones that do not take it: %d retained, %d collections; want 1 and 0", len(fl.retained()), fl.syncs)
	}
	reclaimed := prune(context.Background(), fmt.Sprintf(`{"dangling":["false"],"label!":["keep"],"until":["%d"]}`, created.Add(time.Minute).Unix()))
	if len(fl.retained()) != 0 || fl.syncs != 1 {
		t.Fatalf("after the machine's prune -a: %d retained, %d collections; want 0 and 1", len(fl.retained()), fl.syncs)
	}
	if reclaimed != 7000 {
		t.Errorf("SpaceReclaimed %d, want 7000 (the retained image's layer snapshot)", reclaimed)
	}
}

// What retention holds counts what it takes on the disk: the root, manifest,
// config and compressed layers, and every layer snapshot they unpacked to
// (each chain of the image is a resource of the lease). An image whose
// compressed layers fit but whose unpacked ones do not is not held.
func TestRetainedPullsCountTheirUnpackedLayers(t *testing.T) {
	fl := newFakeLeases()
	usage := &dfSnapshots{sizes: map[string]int64{}}
	n := node{pulledLeases: fl, imageUsage: usage}
	r := &retainFixture{blobs: map[digest.Digest][]byte{}}
	ctx := context.Background()
	root, chains := r.layeredImage(t, "two-layers", 1000, 2000)
	usage.sizes[chains[0].String()], usage.sizes[chains[1].String()] = 10_000, 20_000
	if err := n.retainPulled(ctx, "two-layers", root, root, r.fetch); err != nil {
		t.Fatal(err)
	}
	l := fl.retained()["two-layers"]
	if l == nil {
		t.Fatal("not retained")
	}
	res := fl.resourceIDs(l.GetID())
	for _, c := range chains {
		if !slices.Contains(res, snapshotLeaseType()+" "+c.String()) {
			t.Errorf("lease resources %q lack the snapshot of chain %s", res, c)
		}
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(r.blobs[root.Digest], &m); err != nil {
		t.Fatal(err)
	}
	want := root.Size + m.Config.Size + 1000 + 2000 + 10_000 + 20_000
	if got := l.GetLabels()[pulledLeaseBytes]; got != strconv.FormatInt(want, 10) {
		t.Errorf("lease bytes %s, want %d (blobs and unpacked layers)", got, want)
	}

	// 1 GiB compressed that unpacked to 3.5 GiB: over the 4 GiB together.
	big, bigChains := r.layeredImage(t, "unpacks-large", 1<<30)
	usage.sizes[bigChains[0].String()] = 7 << 29
	if err := n.retainPulled(ctx, "unpacks-large", big, big, r.fetch); err != nil {
		t.Fatal(err)
	}
	if got := fl.retained(); got["unpacks-large"] != nil || got["two-layers"] == nil {
		t.Fatalf("held %v, want two-layers only", slices.Collect(maps.Keys(got)))
	}
}

// While the OS disk is under twice the reserve the capacity report refuses
// starts below, retention keeps nothing: a pull leases none and releases
// what is held, and the engine's periodic check releases and collects it.
func TestRetainedPullsYieldToAShortDisk(t *testing.T) {
	low := false
	old := pulledDiskLow
	pulledDiskLow = func() bool { return low }
	t.Cleanup(func() { pulledDiskLow = old })
	fl := newFakeLeases()
	n := node{pulledLeases: fl, storeLeases: fl}
	r := &retainFixture{blobs: map[digest.Digest][]byte{}}
	ctx := context.Background()
	retain := func(name string) {
		t.Helper()
		root := r.image(t, name, 1<<20)
		if err := n.retainPulled(ctx, name, root, root, r.fetch); err != nil {
			t.Fatal(err)
		}
	}
	retain("a")
	retain("b")
	if got := n.relievePulledPressure(ctx); got != 0 || len(fl.retained()) != 2 || fl.syncs != 0 {
		t.Fatalf("with room on the disk the check released %d (%d held, %d collections), want 0, 2, 0", got, len(fl.retained()), fl.syncs)
	}
	low = true
	retain("c")
	if got := fl.retained(); len(got) != 0 {
		t.Fatalf("a pull on a short disk left %v held, want none", slices.Collect(maps.Keys(got)))
	}
	low = false
	retain("d")
	low = true
	if got := n.relievePulledPressure(ctx); got != 1 || len(fl.retained()) != 0 || fl.syncs != 1 {
		t.Fatalf("the check on a short disk released %d (%d held, %d collections), want 1, 0, 1", got, len(fl.retained()), fl.syncs)
	}

	for _, c := range []struct {
		total, free uint64
		yields      bool
	}{
		{96 << 30, 9 << 30, true},   // under 2 x 4.8 GiB
		{96 << 30, 10 << 30, false}, // over it
		{20 << 30, 3 << 30, true},   // under 2 x the 2 GiB minimum
		{20 << 30, 5 << 30, false},
		{0, 0, false}, // a disk it cannot read
	} {
		if got := pulledRetentionYields(c.total, c.free); got != c.yields {
			t.Errorf("pulledRetentionYields(%d GiB, %d GiB free) = %v, want %v", c.total>>30, c.free>>30, got, c.yields)
		}
	}
}

// layeredImage stores a manifest of layers of the sizes given and returns it
// with the chain IDs of its layers.
func (r *retainFixture) layeredImage(t *testing.T, name string, sizes ...int64) (ocispec.Descriptor, []digest.Digest) {
	t.Helper()
	put := func(mediaType string, v any) ocispec.Descriptor {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		d := digest.FromBytes(b)
		r.blobs[d] = b
		return ocispec.Descriptor{MediaType: mediaType, Digest: d, Size: int64(len(b))}
	}
	var diffs []digest.Digest
	var layers []ocispec.Descriptor
	for i, size := range sizes {
		diffs = append(diffs, digest.FromString(fmt.Sprintf("diff %d of %s", i, name)))
		layers = append(layers, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromString(fmt.Sprintf("blob %d of %s", i, name)), Size: size})
	}
	config := put(ocispec.MediaTypeImageConfig, ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "arm64"},
		RootFS: ocispec.RootFS{Type: "layers", DiffIDs: slices.Clone(diffs)}})
	root := put(ocispec.MediaTypeImageManifest, ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: layers})
	return root, identity.ChainIDs(diffs)
}

// On the machine's socket, GET /system/df counts in LayersSize the disk only
// retention holds (what an image of the report also holds once); a job's
// report, on its socket or by header, does not.
func TestSystemDFCountsRetainedPullsOnTheMachineSocket(t *testing.T) {
	f := newDFFixture(t)
	fl := newFakeLeases()
	f.engine.node.pulledLeases = fl
	layersSize := func(ctx context.Context) int64 {
		t.Helper()
		w := httptest.NewRecorder()
		if err := f.engine.systemDiskUsage(w, httptest.NewRequest(http.MethodGet, "/system/df?type=image", nil).WithContext(ctx)); err != nil || w.Code != http.StatusOK {
			t.Fatalf("df: %v %d %s", err, w.Code, w.Body)
		}
		var body struct{ LayersSize int64 }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.LayersSize
	}
	jobs := map[string]context.Context{"socket": onSocket(jobF), "header": onHeader("job-f")}
	jobBefore := map[string]int64{}
	for name, ctx := range jobs {
		jobBefore[name] = layersSize(ctx)
	}
	before := layersSize(context.Background())
	// A retained image that shares base's layer (L1 and its snapshot) and has
	// a layer and a snapshot of its own; two leases name the own ones.
	l1 := digest.FromString("layer one").String()
	own, ownChain := digest.FromString("retained layer").String(), "sha256:"+strings.Repeat("d", 64)
	f.store.layers[own] = 3000
	shared := identity.ChainIDs([]digest.Digest{digest.FromString("diff one")})[0].String()
	f.usage.sizes[ownChain] = 30_000
	ctx := context.Background()
	for _, id := range []string{pulledLeasePrefix + "one", pulledLeasePrefix + "two"} {
		if _, err := fl.Create(ctx, &leases.CreateRequest{ID: id}); err != nil {
			t.Fatal(err)
		}
		for _, r := range []*leases.Resource{{Type: "content", ID: l1}, {Type: "content", ID: own},
			{Type: "content", ID: digest.FromString("never stored").String()},
			{Type: snapshotLeaseType(), ID: shared}, {Type: snapshotLeaseType(), ID: ownChain}} {
			if _, err := fl.AddResource(ctx, &leases.AddResourceRequest{ID: id, Resource: r}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Another lease of containerd's (a pull in progress) is not retention's.
	if _, err := fl.Create(ctx, &leases.CreateRequest{ID: "transfer-123"}); err != nil {
		t.Fatal(err)
	}
	inFlight := digest.FromString("a layer being pulled").String()
	f.store.layers[inFlight] = 5000
	_, _ = fl.AddResource(ctx, &leases.AddResourceRequest{ID: "transfer-123", Resource: &leases.Resource{Type: "content", ID: inFlight}})
	if got, want := layersSize(context.Background()), before+3000+30_000; got != want {
		t.Errorf("machine LayersSize %d, want %d (%d of images plus the retained layer and snapshot once)", got, want, before)
	}
	for name, ctx := range jobs {
		if got := layersSize(ctx); got != jobBefore[name] {
			t.Errorf("a job's (%s) LayersSize %d, want %d: it does not learn what other jobs pulled", name, got, jobBefore[name])
		}
	}
}

// slowLeases is containerd's leases service with a moment's wait in each
// AddResource, as a real one has, so renewals that run at once interleave.
type slowLeases struct{ *fakeLeases }

func (s slowLeases) AddResource(ctx context.Context, req *leases.AddResourceRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	time.Sleep(200 * time.Microsecond)
	return s.fakeLeases.AddResource(ctx, req, opts...)
}

// Families' pulls of one image answer together, and each renews the image's
// one lease. However they interleave, every renewal succeeds and the image
// stays held whole by that one lease; before, they deleted each other's lease
// mid-fill and the image could end under none.
func TestPullsOfOneImageAtOnceKeepItUnderOneLease(t *testing.T) {
	fl := newFakeLeases()
	n := node{pulledLeases: slowLeases{fl}}
	r := &retainFixture{blobs: map[digest.Digest][]byte{}}
	root := r.image(t, "same", 1<<20)
	errs := make(chan error, 32)
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- n.retainPulled(context.Background(), "same", root, root, r.fetch)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("a renewal failed: %v", err)
		}
	}
	got := fl.retained()
	if len(got) != 1 || got["same"] == nil {
		t.Fatalf("held %v, want the image under one lease", slices.Collect(maps.Keys(got)))
	}
	if res := fl.resourceIDs(got["same"].GetID()); len(res) != 4 {
		t.Errorf("lease resources %q, want the manifest, config, layer and the layer's snapshot", res)
	}
}
