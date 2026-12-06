package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	content "github.com/containerd/containerd/api/services/content/v1"
	"github.com/containerd/containerd/api/types"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// worldBlobs is the content store under the world's records: the blobs
// built here, by digest.
type worldBlobs struct {
	content.ContentClient
	mu    sync.Mutex
	blobs map[string][]byte
}

func (b *worldBlobs) Read(_ context.Context, r *content.ReadContentRequest, _ ...grpc.CallOption) (content.Content_ReadClient, error) {
	b.mu.Lock()
	data, ok := b.blobs[r.GetDigest()]
	b.mu.Unlock()
	if !ok {
		return nil, status.Error(codes.NotFound, "content "+r.GetDigest()+" not found")
	}
	return &deleteImageIDManifestStream{data: data}, nil
}

func (b *worldBlobs) put(mediaType string, data []byte) *types.Descriptor {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
	b.blobs[d] = data
	return &types.Descriptor{MediaType: mediaType, Digest: d, Size: int64(len(data))}
}

// buildxIndex is what a build with the default provenance attestation
// exports for the image id: an index of the runnable linux/arm64 manifest
// (whose config is id) and an attestation manifest, which differs from
// build to build (provenance names the build). CRI runs id for the index.
func (w *imageWorld) buildxIndex(b *worldBlobs, id, build string) *types.Descriptor {
	native := b.put(ocispec.MediaTypeImageManifest, fmt.Appendf(nil,
		`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":2},"layers":[]}`,
		ocispec.MediaTypeImageManifest, id))
	provenance := sha256.Sum256([]byte("provenance " + build))
	att := b.put(ocispec.MediaTypeImageManifest, fmt.Appendf(nil,
		`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.in-toto+json","digest":"sha256:%x","size":2},"layers":[]}`,
		ocispec.MediaTypeImageManifest, provenance[:]))
	index := b.put(ocispec.MediaTypeImageIndex, fmt.Appendf(nil,
		`{"schemaVersion":2,"mediaType":%q,"manifests":[`+
			`{"mediaType":%q,"digest":%q,"size":%d,"platform":{"architecture":"arm64","os":"linux"}},`+
			`{"mediaType":%q,"digest":%q,"size":%d,"platform":{"architecture":"unknown","os":"unknown"},`+
			`"annotations":{"vnd.docker.reference.digest":%q,"vnd.docker.reference.type":"attestation-manifest"}}]}`,
		ocispec.MediaTypeImageIndex, native.MediaType, native.Digest, native.Size, att.MediaType, att.Digest, att.Size, native.Digest))
	w.mu.Lock()
	w.configOf[index.Digest] = id
	w.configOf[native.Digest] = id
	w.mu.Unlock()
	return index
}

// Two builds of one Dockerfile that differ only in their provenance (an ARG
// only an earlier stage uses) export an index each for one image. CRI keeps
// one config-ID record for the image, targeting the index it indexed last,
// so the older tag's index is not that record's. The rmi of the older tag
// was refused whenever any container existed on the engine ("cannot verify
// this image's identity and retention while the worker holds containers"),
// whatever image the container held. The image a tag runs is now decided
// for that tag, from its index's content, and a container decides an rmi
// only when it holds that image.
func TestAnOlderBuildsTagIsRemovedAsDockerdRemovesIt(t *testing.T) {
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return "sha256:" + hex.EncodeToString(h[:]) }
	app := sum("config app")
	unrelated := sum("config unrelated")
	const (
		older  = "docker.io/library/app:1"
		newer  = "docker.io/library/app:2"
		holder = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	)
	world := func(t *testing.T, holds string) (*imageWorld, *worldBlobs, *dockerEngine) {
		useVolumeStore(t)
		w := newImageWorld(t)
		b := &worldBlobs{blobs: map[string][]byte{}}
		s := scopeEngine(t, w, "")
		s.node.runtime = noRuntimeContainers{}
		s.node.content = b
		w.put("app:1", w.buildxIndex(b, app, "one"))
		w.put("app:2", w.buildxIndex(b, app, "two"))
		w.mu.Lock()
		record := w.records[app].GetTarget().GetDigest()
		newest := w.records[newer].GetTarget().GetDigest()
		w.mu.Unlock()
		if record != newest {
			t.Fatalf("CRI's config-ID record targets %s, want the newer build's index %s", record, newest)
		}
		s.containers[holder] = &dockerContainer{dockerRecord: dockerRecord{ID: holder, ImageID: holds, Phase: "running"}}
		return w, b, s
	}
	names := func(w *imageWorld) []string {
		w.mu.Lock()
		defer w.mu.Unlock()
		return slices.Sorted(maps.Keys(w.records))
	}
	rmi := func(t *testing.T, s *dockerEngine, ref string, want int) string {
		t.Helper()
		return strings.TrimSpace(mustCall(t, s, context.Background(), http.MethodDelete, ref, want))
	}
	inUse := "conflict: unable to delete %s (must be forced) - container cccccccccccc is using its referenced image " +
		strings.TrimPrefix(app, "sha256:")[:12]

	t.Run("a container of another image decides nothing", func(t *testing.T) {
		w, _, s := world(t, unrelated)
		if got := rmi(t, s, "app:1", http.StatusOK); got != `[{"Untagged":"app:1"}]` {
			t.Errorf("rmi of the older tag answered %s", got)
		}
		if got := names(w); !slices.Equal(got, []string{newer, app}) {
			t.Errorf("rmi of the older tag left %v", got)
		}
		if got, want := rmi(t, s, "app:2", http.StatusOK), `[{"Untagged":"app:2"},{"Deleted":"`+app+`"}]`; got != want {
			t.Errorf("rmi of the last tag answered %s, want %s", got, want)
		}
		if got := names(w); len(got) != 0 {
			t.Errorf("rmi of the last tag left %v", got)
		}
	})

	t.Run("the last tag on an older index deletes the image", func(t *testing.T) {
		w, _, s := world(t, unrelated)
		if got := rmi(t, s, "app:2", http.StatusOK); got != `[{"Untagged":"app:2"}]` {
			t.Errorf("rmi of the newer tag answered %s", got)
		}
		if got, want := rmi(t, s, "app:1", http.StatusOK), `[{"Untagged":"app:1"},{"Deleted":"`+app+`"}]`; got != want {
			t.Errorf("rmi of the last tag answered %s, want %s", got, want)
		}
		if got := names(w); len(got) != 0 {
			t.Errorf("rmi of the last tag left %v", got)
		}
	})

	// dockerd's rmi of a tag of an image a container holds: another tag
	// keeps the image, so the tag goes; the last tag is refused, and
	// --force untags it while the image stays.
	for _, first := range []string{"app:1", "app:2"} {
		last := map[string]string{"app:1": "app:2", "app:2": "app:1"}[first]
		t.Run("a container of the image, "+first+" first", func(t *testing.T) {
			w, _, s := world(t, app)
			if got := rmi(t, s, first, http.StatusOK); got != `[{"Untagged":"`+first+`"}]` {
				t.Errorf("rmi of one of two tags answered %s", got)
			}
			if got, want := rmi(t, s, last, http.StatusConflict), fmt.Sprintf(inUse, last); got != want {
				t.Errorf("rmi of the last tag answered %q, want %q", got, want)
			}
			if got := rmi(t, s, last+"?force=1", http.StatusOK); got != `[{"Untagged":"`+last+`"}]` {
				t.Errorf("rmi --force of the last tag answered %s", got)
			}
			if got := names(w); !slices.Equal(got, []string{app}) {
				t.Errorf("rmi --force left %v, want the image's config-ID record alone", got)
			}
		})
	}

	// Without the older index's content, CRI's index says what the tag
	// runs; a tag that nothing names is one no container holds.
	t.Run("content gone", func(t *testing.T) {
		w, b, s := world(t, app)
		w.mu.Lock()
		olderIndex := w.records[older].GetTarget().GetDigest()
		w.mu.Unlock()
		b.mu.Lock()
		delete(b.blobs, olderIndex)
		b.mu.Unlock()
		mustCall(t, s, context.Background(), http.MethodDelete, "app:2?force=1", http.StatusOK)
		if got, want := rmi(t, s, "app:1", http.StatusConflict), fmt.Sprintf(inUse, "app:1"); got != want {
			t.Errorf("rmi answered %q, want %q", got, want)
		}
		ghost := b.put(ocispec.MediaTypeImageIndex, []byte(`{"schemaVersion":2,"manifests":[]}`))
		w.put("ghost:1", ghost)
		if got := rmi(t, s, "ghost:1", http.StatusOK); got != `[{"Untagged":"ghost:1"}]` {
			t.Errorf("rmi of a tag that nothing names answered %s", got)
		}
	})
}
