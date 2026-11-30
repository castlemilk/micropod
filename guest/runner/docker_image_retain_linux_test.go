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
	// The world's manifest names a 2-byte config and no layer, and its config
	// no diff ID, so the lease holds the manifest and the config only.
	wantRes := []string{"content " + root, "content sha256:" + strings.Repeat("c", 64)}
	if res := fl.resourceIDs(l.GetID()); !slices.Equal(res, wantRes) {
		t.Errorf("lease resources %q, want %q", res, wantRes)
	}
	if l.GetLabels()[pulledLeaseBytes] != "2" {
		t.Errorf("lease bytes %q, want 2", l.GetLabels()[pulledLeaseBytes])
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
	if want := strconv.FormatInt(1<<20+int64(len(r.blobs[mustConfigOf(t, r, newest.GetID())])), 10); newest.GetLabels()[pulledLeaseBytes] != want {
		t.Errorf("lease bytes %q, want %s (config and layer)", newest.GetLabels()[pulledLeaseBytes], want)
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
// collects it; a prune of dangling images, and any prune on a job's socket,
// leave it.
func TestAMachineWidePruneReleasesRetainedPulls(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	fl := newFakeLeases()
	s.node.pulledLeases, s.node.storeLeases = fl, fl
	s.node.content, s.node.snapStore = emptyContent{}, emptySnaps{}
	w.publish("moby/buildkit:buildx-stable-1", "buildkit")
	pull(t, s, onSocket(jobF), "moby/buildkit:buildx-stable-1")
	// The family went and containerd collected its records: only the lease
	// is left.
	w.mu.Lock()
	w.records = map[string]*images.Image{}
	w.mu.Unlock()
	prune := func(ctx context.Context, filters string) {
		t.Helper()
		target := "/images/prune"
		if filters != "" {
			target += "?filters=" + url.QueryEscape(filters)
		}
		rec := httptest.NewRecorder()
		if err := s.pruneImages(rec, httptest.NewRequest(http.MethodPost, target, nil).WithContext(ctx)); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("prune %s: %v %d %s", filters, err, rec.Code, rec.Body.String())
		}
	}
	prune(context.Background(), "")
	prune(onSocket(jobF), `{"dangling":["false"]}`)
	if len(fl.retained()) != 1 || fl.syncs != 0 {
		t.Fatalf("after a dangling prune and a job's prune -a: %d retained, %d collections; want 1 and 0", len(fl.retained()), fl.syncs)
	}
	prune(context.Background(), `{"dangling":["false"]}`)
	if len(fl.retained()) != 0 || fl.syncs != 1 {
		t.Fatalf("after the machine's prune -a: %d retained, %d collections; want 0 and 1", len(fl.retained()), fl.syncs)
	}
}
