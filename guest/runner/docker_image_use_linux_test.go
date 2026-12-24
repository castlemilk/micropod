package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/containerd/api/types"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// pressureWorld is an engine on a machine whose images were all built a year
// ago, and a clock the test moves.
type pressureWorld struct {
	*imageWorld
	t     *testing.T
	s     *dockerEngine
	store *buildxDeleteContent
	now   time.Time
}

func newPressureWorld(t *testing.T) *pressureWorld {
	t.Helper()
	p := &pressureWorld{imageWorld: newImageWorld(t), t: t, now: time.Unix(1_798_000_000, 0)}
	oldNow, oldFile := osDiskGCNow, imageUseFile
	t.Cleanup(func() { osDiskGCNow, imageUseFile = oldNow, oldFile })
	osDiskGCNow = func() time.Time { return p.now }
	imageUseFile = filepath.Join(t.TempDir(), "image-use.json")
	p.store = &buildxDeleteContent{blobs: map[string][]byte{}}
	p.boot()
	return p
}

// boot starts an engine over the same store: what it kept in memory is gone.
func (p *pressureWorld) boot() {
	p.s = scopeEngine(p.t, p.imageWorld, familyNamesPolicy)
	p.s.node.content, p.s.node.runtime = p.store, noRuntimeContainers{}
	p.s.imageUses.save() // the pressure watch's first tick
}

func (p *pressureWorld) after(d time.Duration) { p.now = p.now.Add(d) }

// published is an image a registry serves as tag, with a real manifest so
// that its removal goes as far as on a machine. It returns the image ID.
func (p *pressureWorld) published(tag string) string {
	desc, id := p.built(tag)
	p.registry[worldName(p.t, tag)] = desc
	return id
}

func (p *pressureWorld) built(what string) (*types.Descriptor, string) {
	sum := sha256.Sum256([]byte("config " + what))
	id := "sha256:" + hex.EncodeToString(sum[:])
	raw, err := json.Marshal(ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		Config: ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: digest.Digest(id), Size: 2}})
	if err != nil {
		p.t.Fatal(err)
	}
	desc := &types.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.FromBytes(raw).String(), Size: int64(len(raw))}
	p.store.blobs[desc.Digest] = raw
	p.configOf[desc.Digest] = id
	p.s.imageConfigs.store(id, dockerImageConfig{created: p.now.Add(-365 * 24 * time.Hour).Unix()})
	return desc, id
}

// pressure runs one image pass of plan's grace that would free everything.
func (p *pressureWorld) pressure(grace time.Duration) int {
	p.t.Helper()
	removed, _ := p.s.pruneUnusedImagesForOSPressure(context.Background(), grace, 1<<50)
	return removed
}

func (p *pressureWorld) has(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.records[id] != nil
}

const (
	softGrace = 30 * time.Minute
	hardGrace = 5 * time.Minute
)

// The pass of #546 took alpine:3.19 from a job right after the job pulled
// it: the image was built long before, so its build date made it the oldest
// on the machine.
func TestPressureKeepsTheImageAJobJustPulled(t *testing.T) {
	p := newPressureWorld(t)
	id := p.published("alpine:3.19")
	p.after(48 * time.Hour) // the engine has been up for days
	job := onHeader("job-1")
	pull(t, p.s, job, "alpine:3.19")
	for _, grace := range []time.Duration{softGrace, hardGrace} {
		if n := p.pressure(grace); n != 0 || runs(t, p.s, job, "alpine:3.19") != id {
			t.Fatalf("a pass of %s grace removed %d images, and the job's alpine:3.19 is %q, want %q", grace, n, runs(t, p.s, job, "alpine:3.19"), id)
		}
	}
}

// A job's names go when the job does. While it is here, no pass takes an
// image it has a name for, however long ago it used it: an image it built
// itself is in no registry.
func TestPressureKeepsWhatAJobNamesUntilTheJobEnds(t *testing.T) {
	t.Run("on its own socket", func(t *testing.T) {
		p := newPressureWorld(t)
		owner := &dockerContainer{dockerRecord: dockerRecord{ID: jobG, EngineSocket: true}, changed: make(chan struct{})}
		p.s.containers[jobG] = owner
		desc, id := p.built("job-built")
		p.put(p.s.imageScopeOf(onSocket(jobG)).prefix()+"/docker.io/library/app:ci", desc)
		p.after(90 * time.Hour)
		if n := p.pressure(hardGrace); n != 0 || !p.has(id) {
			t.Fatalf("removed %d images with the job still here (its image there: %t)", n, p.has(id))
		}
		delete(p.s.containers, jobG)
		if n := p.pressure(hardGrace); n != 1 || p.has(id) {
			t.Fatalf("removed %d images with the job gone (its image there: %t), want its one", n, p.has(id))
		}
	})
	t.Run("on the machine's socket", func(t *testing.T) {
		p := newPressureWorld(t)
		desc, id := p.built("job-built")
		p.put(p.s.imageScopeOf(onHeader("job-1")).prefix()+"/docker.io/library/app:ci", desc)
		p.after(6 * time.Hour)
		if n := p.pressure(hardGrace); n != 0 || !p.has(id) {
			t.Fatalf("removed %d images the job still names (its image there: %t)", n, p.has(id))
		}
		// Past a day with no container of the job, the host that should
		// have removed the names is taken to be gone; with one, never.
		p.after(headerNamesHeldFor)
		c := &dockerContainer{dockerRecord: dockerRecord{ID: jobF}, changed: make(chan struct{})}
		c.Config.Labels = map[string]string{familyLabel: "job-1"}
		p.s.containers[jobF] = c
		if n := p.pressure(hardGrace); n != 0 || !p.has(id) {
			t.Fatalf("removed %d images with a container of the job here", n)
		}
		delete(p.s.containers, jobF)
		if n := p.pressure(hardGrace); n != 1 || p.has(id) {
			t.Fatalf("removed %d images of a job a day gone, want its one", n)
		}
	})
}

// The machine's own images go by their last use here, least recent first.
func TestPressureGoesByLastUseOnThisMachine(t *testing.T) {
	p := newPressureWorld(t)
	host := context.Background()
	daily, once := p.published("daily:1"), p.published("once:1")
	pull(t, p.s, host, "daily:1")
	p.after(time.Hour)
	pull(t, p.s, host, "once:1") // the newer record, and never used again
	p.after(72 * time.Hour)
	p.s.imageUses.note(daily) // a container on it ended
	p.s.imageUses.save()
	p.after(10 * time.Minute)

	p.boot() // the uses outlive the engine
	if n := p.pressure(softGrace); n != 1 || !p.has(daily) || p.has(once) {
		t.Fatalf("a soft pass removed %d images (daily:1 there: %t, once:1 there: %t), want once:1 alone", n, p.has(daily), p.has(once))
	}
	// A pull that finds the image unchanged is a use of it too.
	p.after(time.Hour)
	pull(t, p.s, host, "daily:1")
	if n := p.pressure(softGrace); n != 0 || !p.has(daily) {
		t.Fatalf("a soft pass took an image pulled again a moment ago (%d removed)", n)
	}
	p.after(time.Hour)
	if n := p.pressure(softGrace); n != 1 || p.has(daily) {
		t.Fatalf("a soft pass removed %d images an hour after the last use, want daily:1", n)
	}
}

// The first engine that keeps uses knows none of the machine's images: each
// counts as used when the file began.
func TestPressureWithNoHistoryWaitsItsGrace(t *testing.T) {
	p := newPressureWorld(t)
	desc, id := p.built("gha-job")
	p.put("example.com/gha-job:1", desc)
	p.after(30 * 24 * time.Hour)
	if err := os.Remove(imageUseFile); err != nil {
		t.Fatal(err)
	}
	p.boot() // the file begins now
	if n := p.pressure(hardGrace); n != 0 || !p.has(id) {
		t.Fatalf("removed %d images whose use is not known yet", n)
	}
	p.after(hardGrace + time.Minute)
	if n := p.pressure(hardGrace); n != 1 || p.has(id) {
		t.Fatalf("removed %d images past the grace, want 1", n)
	}
}

// Removing a container is a use of its image: a step that ran for hours
// leaves the image for the next step.
func TestAContainersRemovalIsAUseOfItsImage(t *testing.T) {
	p := newPressureWorld(t)
	oldRoot := dockerStateRoot
	dockerStateRoot = t.TempDir()
	t.Cleanup(func() { dockerStateRoot = oldRoot })
	_, id := p.built("step")
	c := &dockerContainer{dockerRecord: dockerRecord{ID: jobF, ImageID: id, Phase: "exited"}, changed: make(chan struct{})}
	p.s.containers[jobF] = c
	for _, dir := range []string{c.dir(), filepath.Join(dockerStateRoot, "retired")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p.s.imageUses.note(id) // its create
	p.after(5 * time.Hour)
	p.s.mu.Lock()
	err := p.s.removeLocked(c)
	p.s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if got := p.s.imageUses.lastUse(id, time.Time{}); !got.Equal(p.now) {
		t.Fatalf("last use %s, want the removal's %s", got, p.now)
	}
}
