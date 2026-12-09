package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// slowPullImages is CRI's image service with a pull that fetches and
// unpacks until released: a multi-gigabyte image over a slow link.
type slowPullImages struct {
	dockerHealthTestImages
	started chan string
	release chan struct{}
}

// absentImage is an image CRI does not have: an inspect of it answers 404
// from CRI's status alone.
const absentImage = "absent:1"

func (f slowPullImages) ImageStatus(ctx context.Context, req *cri.ImageStatusRequest, opts ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	if req.GetImage().GetImage() == absentImage {
		return &cri.ImageStatusResponse{}, nil
	}
	return f.dockerHealthTestImages.ImageStatus(ctx, req, opts...)
}

func (f slowPullImages) PullImage(ctx context.Context, req *cri.PullImageRequest, _ ...grpc.CallOption) (*cri.PullImageResponse, error) {
	f.started <- req.GetImage().GetImage()
	select {
	case <-f.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &cri.PullImageResponse{ImageRef: f.id}, nil
}

// familyNamesStore is containerd's image records: a family's own names, and
// nothing else (a lookup of any other name finds an empty record, as
// dockerHealthTestImageStore's does).
type familyNamesStore struct {
	imageMetadataClient
	mu      sync.Mutex
	records map[string]*images.Image
	deleted []string
}

func (f *familyNamesStore) Get(_ context.Context, req *images.GetImageRequest, _ ...grpc.CallOption) (*images.GetImageResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &images.GetImageResponse{Image: f.records[req.GetName()]}, nil
}

func (f *familyNamesStore) List(context.Context, *images.ListImagesRequest, ...grpc.CallOption) (*images.ListImagesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*images.Image
	for _, record := range f.records {
		out = append(out, record)
	}
	return &images.ListImagesResponse{Images: out}, nil
}

func (f *familyNamesStore) Delete(_ context.Context, req *images.DeleteImageRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.records, req.GetName())
	f.deleted = append(f.deleted, req.GetName())
	return &emptypb.Empty{}, nil
}

func (f *familyNamesStore) gone(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.deleted, name)
}

// pullHoldsUpAFamily is the engine of 2026-12-09: an exited container that
// owns a family whose socket pulled an image under its own name, and one job
// pulling a large image through the machine's socket, under way until the
// test releases it.
type pullHoldsUpAFamily struct {
	s      *dockerEngine
	owner  *dockerContainer
	store  *familyNamesStore
	name   string // the family's own name of the image it pulled
	pull   slowPullImages
	pulled chan error
	// release lets the pull finish; it may be called more than once.
	release func()
}

func newPullHoldsUpAFamily(t *testing.T, id byte) *pullHoldsUpAFamily {
	t.Helper()
	s, owner := startFixture(t, id, "exited")
	owner.EngineSocket = true // a container the host granted a delegated socket
	oldVolumes := volumeStore
	volumeStore = t.TempDir()
	t.Cleanup(func() { volumeStore = oldVolumes })
	for _, d := range []string{"volumes", "volume-meta", "volume-trash"} {
		if err := os.MkdirAll(filepath.Join(volumeStore, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	oldSync := imageSync
	imageSync = newImageSyncer(func() error { return nil })
	t.Cleanup(func() { imageSync = oldSync })
	f := &pullHoldsUpAFamily{s: s, owner: owner, pulled: make(chan error, 1)}
	f.name = privateImageDomain + "/" + socketImageKey(owner.ID) + "/docker.io/library/postgres:15-alpine"
	imageID := s.node.images.(dockerHealthTestImages).id
	f.store = &familyNamesStore{records: map[string]*images.Image{
		f.name: {Name: f.name, Target: &types.Descriptor{MediaType: "application/vnd.oci.image.index.v1+json", Digest: imageID, Size: 1}},
	}}
	f.pull = slowPullImages{dockerHealthTestImages: s.node.images.(dockerHealthTestImages), started: make(chan string, 1), release: make(chan struct{})}
	f.release = sync.OnceFunc(func() { close(f.pull.release) })
	t.Cleanup(f.release)
	s.node.images, s.node.imageStore = f.pull, f.store

	go func() {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/images/create?fromImage=gcr.io/google.com/cloudsdktool/google-cloud-cli&tag=594.0.1-emulators", nil)
		f.pulled <- s.images(w, r, "create")
	}()
	select {
	case ref := <-f.pull.started:
		if !strings.Contains(ref, "google-cloud-cli") {
			t.Fatalf("pulled %q", ref)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pull did not start")
	}
	return f
}

// dropWaitsForThePull waits until a drop of the family's names is under way
// and waiting for the pull.
func (f *pullHoldsUpAFamily) dropWaitsForThePull(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap := f.s.imageLock.snapshot()
		if snap.Drop == dropAwaitTransfers.String() && snap.Transfers == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no drop of the family's names waits for the pull: %+v", snap)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// endPull lets the pull finish; the family's names then go.
func (f *pullHoldsUpAFamily) endPull(t *testing.T) {
	t.Helper()
	f.release()
	select {
	case err := <-f.pulled:
		if err != nil {
			t.Fatalf("the pull: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pull did not answer once released")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !f.store.gone(f.name) {
		if time.Now().After(deadline) {
			t.Fatalf("the family's name %s was not removed after the pull: %+v", f.name, f.s.imageLock.snapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A family's owner removed while another job pulls a large image: the
// removal is answered at once, and the family's image names go once the pull
// is over. On 2026-12-09 the removal waited for the names, which waited for
// the pull, and the rig's 15-second deadline ran out.
func TestAnOwnersRemovalDoesNotWaitForItsFamilysImageNames(t *testing.T) {
	f := newPullHoldsUpAFamily(t, 'f')
	var err error
	within(t, "the removal of a family's owner while another job pulls", func() {
		err = f.s.remove(context.Background(), f.owner, true)
	})
	if err != nil {
		t.Fatalf("remove the owner: %v", err)
	}
	f.dropWaitsForThePull(t)
	if f.store.gone(f.name) {
		t.Fatal("the family's names went while the pull ran")
	}
	f.endPull(t)
}

// While a family's names wait for another job's pull, a third job's create
// and inspect go on. On 2026-12-09 they waited behind the family's names for
// the rest of the pull: 130 s for an inspect, 71 s for a create.
func TestAnotherJobsCreateAndInspectGoOnWhileAFamilysNamesWaitForAPull(t *testing.T) {
	f := newPullHoldsUpAFamily(t, 'g')
	removed := make(chan error, 1)
	go func() {
		_, err := f.s.removeScopeImages(context.Background(), socketImageKey(f.owner.ID), false)
		removed <- err
	}()
	f.dropWaitsForThePull(t)
	var other *dockerContainer
	var err error
	within(t, "a create while a family's names wait for a pull", func() {
		other, err = f.s.create(context.Background(), dockerConfig{Image: "alpine:3.23", Labels: map[string]string{"io.micropod.cache": "off"},
			HostConfig: dockerHost{NetworkMode: "bridge"}}, "")
	})
	if err != nil {
		t.Fatalf("create while a family's names wait for a pull: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(other.dir()) })
	within(t, "an image inspect while a family's names wait for a pull", func() {
		w := httptest.NewRecorder()
		err = f.s.images(w, httptest.NewRequest(http.MethodGet, "/images/"+absentImage+"/json", nil), absentImage+"/json")
	})
	if apiCode(err) != http.StatusNotFound {
		t.Fatalf("inspect of an absent image while a family's names wait for a pull: %v, want 404", err)
	}
	select {
	case err := <-removed:
		t.Fatalf("the family's names went while the pull ran: %v", err)
	default:
	}
	f.endPull(t)
	if err := <-removed; err != nil {
		t.Fatalf("remove the family's names: %v", err)
	}
}
