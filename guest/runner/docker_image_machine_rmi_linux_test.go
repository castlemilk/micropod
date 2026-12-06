package main

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// dockerd's rmi of an image's last tag deletes the image, whichever image
// store it runs (docker 29.10.1, checked with its CLI): the repository's
// digest names, which CRI writes beside each tag it pulls, do not keep it.
// The machine's rmi did keep it: the digest record left the image listed as
// busybox <none>, on the disk until a prune. A container that holds the
// image refuses the rmi as dockerd refuses it; --force then untags only.
func TestTheMachinesRmiOfAnImagesLastTagDeletesItAsDockerdDoes(t *testing.T) {
	useVolumeStore(t)
	w := newImageWorld(t)
	s := scopeEngine(t, w, "")
	s.node.runtime = noRuntimeContainers{}
	host := context.Background()
	kept := func(id string) bool { return w.resolve(id) == id }
	names := func() []string {
		w.mu.Lock()
		defer w.mu.Unlock()
		return slices.Sorted(maps.Keys(w.records))
	}
	digestOf := func(name string) string {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.records[name].GetTarget().GetDigest()
	}
	answer := func(ref string, want int) string {
		t.Helper()
		return strings.TrimSpace(mustCall(t, s, host, http.MethodDelete, ref, want))
	}

	// The last tag: the tag and its repository's digest name untagged, the
	// image deleted, nothing left.
	busybox := w.publish("busybox:1.36.1", "busybox")
	pull(t, s, host, "busybox:1.36.1")
	digest := digestOf("docker.io/library/busybox:1.36.1")
	if got, want := answer("busybox:1.36.1", http.StatusOK),
		`[{"Untagged":"busybox:1.36.1"},{"Untagged":"busybox@`+digest+`"},{"Deleted":"`+busybox+`"}]`; got != want {
		t.Errorf("rmi of the last tag answered %s, want %s", got, want)
	}
	if left := names(); len(left) != 0 || kept(busybox) {
		t.Errorf("rmi of the last tag left %v", left)
	}

	// Another tag of the repository keeps everything: the tag alone goes.
	pull(t, s, host, "busybox:1.36.1")
	tag(t, s, host, "busybox:1.36.1", "busybox", "extra")
	if got := answer("busybox:1.36.1", http.StatusOK); got != `[{"Untagged":"busybox:1.36.1"}]` {
		t.Errorf("rmi of one of two tags answered %s", got)
	}
	if !kept(busybox) || !slices.Contains(names(), "docker.io/library/busybox@"+digest) {
		t.Errorf("rmi of one of two tags took more than the tag: %v", names())
	}
	if got := answer("busybox:extra", http.StatusOK); !strings.HasSuffix(got, `{"Deleted":"`+busybox+`"}]`) || kept(busybox) {
		t.Errorf("rmi of the remaining tag answered %s (kept %v)", got, kept(busybox))
	}

	// A tag in another repository keeps the image; the repository's digest
	// name goes with its last tag, as dockerd untags it.
	pull(t, s, host, "busybox:1.36.1")
	tag(t, s, host, "busybox:1.36.1", "example.com/team/box", "1")
	if got, want := answer("busybox:1.36.1", http.StatusOK),
		`[{"Untagged":"busybox:1.36.1"},{"Untagged":"busybox@`+digest+`"}]`; got != want || !kept(busybox) {
		t.Errorf("rmi with another repository's tag left answered %s (kept %v), want %s", got, kept(busybox), want)
	}
	if got := answer("example.com/team/box:1", http.StatusOK); !strings.HasSuffix(got, `{"Deleted":"`+busybox+`"}]`) || len(names()) != 0 {
		t.Errorf("rmi of the other repository's tag answered %s, left %v", got, names())
	}

	// A container holds it, running or stopped: dockerd's refusal, nothing
	// removed; --force untags (the digest name too) and the image stays.
	for _, phase := range []string{"exited", "running"} {
		pull(t, s, host, "busybox:1.36.1")
		id := strings.Repeat("a", 64)
		s.containers[id] = &dockerContainer{dockerRecord: dockerRecord{ID: id, ImageID: busybox, Phase: phase}}
		want := "conflict: unable to delete busybox:1.36.1 (must be forced) - container aaaaaaaaaaaa is using its referenced image " +
			strings.TrimPrefix(busybox, "sha256:")[:12]
		if got := answer("busybox:1.36.1", http.StatusConflict); got != want {
			t.Errorf("%s container: rmi answered %q, want %q", phase, got, want)
		}
		if len(names()) != 3 {
			t.Errorf("%s container: the refused rmi removed names: %v", phase, names())
		}
		if got := answer("busybox:1.36.1?force=1", http.StatusOK); got != `[{"Untagged":"busybox:1.36.1"}]` {
			t.Errorf("%s container: rmi --force answered %s", phase, got)
		}
		if left := names(); !slices.Equal(left, []string{busybox}) {
			t.Errorf("%s container: rmi --force left %v, want the image's config-ID record alone", phase, left)
		}
		delete(s.containers, id)
		w.mu.Lock()
		delete(w.records, busybox) // as its rmi by ID would (removeUnusedImageID)
		w.mu.Unlock()
	}
}

// What keeps the image through the rmi of its last tag, as for a family's
// last name (dropUnnamedImageID): a pinned or retention-labelled config-ID
// record, a family's record of the same image, CRI's index naming the image
// by a name the store no longer has, and a name written while the rmi ran.
// Each keeps the image and answers no Deleted; the tag (and the
// repository's digest names, which keep nothing) still go.
func TestTheMachinesRmiOfALastTagKeepsWhatSomethingElseHolds(t *testing.T) {
	const tagName = "docker.io/library/busybox:1.36.1"
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, w *imageWorld, s *dockerEngine, id string)
		kept  []string // names, other than the ID record, that must be left
	}{
		{name: "pinned config-ID record", setup: func(t *testing.T, w *imageWorld, s *dockerEngine, id string) {
			w.records[id].Labels["io.cri-containerd.pinned"] = "pinned"
		}},
		{name: "retention-labelled config-ID record", setup: func(t *testing.T, w *imageWorld, s *dockerEngine, id string) {
			w.records[id].Labels["containerd.io/gc.expire"] = "2099-01-01T00:00:00Z"
		}},
		{name: "a family's record of the same image", setup: func(t *testing.T, w *imageWorld, s *dockerEngine, id string) {
			pull(t, s, onSocket(jobG), "busybox:1.36.1")
		}},
		{name: "CRI's index names it by a name the store does not have", setup: func(t *testing.T, w *imageWorld, s *dockerEngine, id string) {
			s.node.images = staleNamesCRI{worldCRI{w: w}, "docker.io/library/busybox:stale"}
		}},
		{name: "a name written while the rmi ran", setup: func(t *testing.T, w *imageWorld, s *dockerEngine, id string) {
			s.node.imageStore = &renamingStore{imageWorld: w, after: "docker.io/library/busybox@" + w.records[tagName].Target.Digest,
				add: "docker.io/library/busybox:again"}
		}, kept: []string{"docker.io/library/busybox:again"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useVolumeStore(t)
			w := newImageWorld(t)
			s := scopeEngine(t, w, familyNamesPolicy)
			s.node.runtime = noRuntimeContainers{}
			host := context.Background()
			busybox := w.publish("busybox:1.36.1", "busybox")
			pull(t, s, host, "busybox:1.36.1")
			w.mu.Lock()
			if w.records[busybox].Labels == nil {
				w.records[busybox].Labels = map[string]string{}
			}
			w.mu.Unlock()
			tc.setup(t, w, s, busybox)
			body := mustCall(t, s, host, http.MethodDelete, "busybox:1.36.1", http.StatusOK)
			if strings.Contains(body, "Deleted") || !strings.Contains(body, `"Untagged":"busybox:1.36.1"`) {
				t.Errorf("rmi answered %s, want the tag untagged and nothing deleted", body)
			}
			if w.resolve(busybox) != busybox {
				t.Errorf("the image's config-ID record went")
			}
			if w.resolve(tagName) != "" {
				t.Errorf("the tag is still there")
			}
			for _, name := range tc.kept {
				if w.resolve(name) != busybox {
					t.Errorf("%s went with the rmi", name)
				}
			}
		})
	}
}

// staleNamesCRI is CRI's index still naming every image by name too, as
// it does until containerd's event for a removed record reaches it.
type staleNamesCRI struct {
	worldCRI
	name string
}

func (c staleNamesCRI) ImageStatus(ctx context.Context, req *cri.ImageStatusRequest, opts ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	res, err := c.worldCRI.ImageStatus(ctx, req, opts...)
	if err == nil && res.GetImage() != nil {
		res.Image.RepoTags = append(res.Image.RepoTags, c.name)
	}
	return res, err
}

// renamingStore is the world's image store where another writer (a CRI
// pull, a build's export) stores add, naming the same image, the moment
// after is deleted.
type renamingStore struct {
	*imageWorld
	after, add string
}

func (r *renamingStore) Delete(ctx context.Context, req *images.DeleteImageRequest, opts ...grpc.CallOption) (*emptypb.Empty, error) {
	res, err := r.imageWorld.Delete(ctx, req, opts...)
	if err == nil && req.GetName() == r.after {
		r.imageWorld.mu.Lock()
		r.imageWorld.storeLocked(&images.Image{Name: r.add, Target: proto.Clone(req.GetTarget()).(*types.Descriptor),
			Labels: map[string]string{criManagedImage: "managed"}})
		r.imageWorld.mu.Unlock()
	}
	return res, err
}
