package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// When an image was last used on this machine, and which images a job still
// names: what the OS-disk pressure pass (docker_os_disk_gc_linux.go) goes by.
//
// An image's config says when it was built, which says nothing of this
// machine. alpine:3.19 was built long before any job pulls it, so by its
// build date it is the first image a pressure pass takes, seconds after the
// pull and before the job's `docker run`.
//
// A use is a pull that names the image (one that fetched nothing included), a
// tag, a container created on it, and that container's removal: an image a
// job runs step after step was last used when the last step's container went,
// not when the first one began. A build, a load and a commit write the
// image's record, and containerd dates that itself.
//
// The uses are kept in a file across engine starts, written from the pressure
// watch's tick and never on a request's path: a stop loses at most a tick's
// worth, and what a lost use leaves is the record's own date. An image with no
// use on file counts as used when the file began, so the first engine that
// keeps one takes nothing for want of a history.

// imageUseFile is where the uses are kept. A variable for tests.
var imageUseFile = filepath.Join(engineRoot, "image-use.json")

// imageUseKeepFor bounds the file: an older use says no more than none does.
const imageUseKeepFor = 60 * 24 * time.Hour

type imageUses struct {
	mu     sync.Mutex
	loaded bool
	dirty  bool
	since  time.Time            // when the file began
	last   map[string]time.Time // image (config) ID -> last use
}

type imageUseRecord struct {
	Since int64            `json:"since"`
	Last  map[string]int64 `json:"last"`
}

func (u *imageUses) loadLocked() {
	if u.loaded {
		return
	}
	u.loaded = true
	u.last = map[string]time.Time{}
	u.since = osDiskGCNow()
	raw, err := os.ReadFile(imageUseFile)
	var rec imageUseRecord
	if err == nil {
		err = json.Unmarshal(raw, &rec)
	}
	if err != nil || rec.Since <= 0 {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("image uses: read %s: %v; starting it again", imageUseFile, err)
		}
		u.dirty = true
		return
	}
	// A date ahead of the clock (the clock was set back) is now.
	now := u.since
	if at := time.Unix(rec.Since, 0); at.Before(now) {
		u.since = at
	}
	for id, sec := range rec.Last {
		at := time.Unix(sec, 0)
		if at.After(now) {
			at = now
		}
		u.last[id] = at
	}
}

// note records a use of the image id now.
func (u *imageUses) note(id string) {
	if !fullDockerImageID(id) {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.loadLocked()
	u.last[id] = osDiskGCNow()
	u.dirty = true
}

// lastUse is when the image id was last used, by its uses here and by when a
// record that names it was written. An image neither knows of since the file
// began was last used by then.
func (u *imageUses) lastUse(id string, recorded time.Time) time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.loadLocked()
	at := u.since
	for _, t := range []time.Time{u.last[id], recorded} {
		if t.After(at) {
			at = t
		}
	}
	return at
}

// save writes the uses if they changed since the last save.
func (u *imageUses) save() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.loadLocked()
	if !u.dirty {
		return
	}
	cutoff := osDiskGCNow().Add(-imageUseKeepFor)
	rec := imageUseRecord{Since: u.since.Unix(), Last: make(map[string]int64, len(u.last))}
	for id, at := range u.last {
		if at.Before(cutoff) {
			delete(u.last, id)
			continue
		}
		rec.Last[id] = at.Unix()
	}
	raw, err := json.Marshal(rec)
	if err == nil {
		err = writeFileAtomic(imageUseFile, raw, 0o600)
	}
	if err != nil {
		log.Printf("image uses: write %s: %v", imageUseFile, err)
		return
	}
	u.dirty = false
}

// notePulledImage records a use of the image that name, a record a pull has
// just written or found unchanged, runs.
func (s *dockerEngine) notePulledImage(ctx context.Context, name string) {
	s.imageUses.note(s.node.imageIDOfRecord(ctx, name))
}

// socketFamilies are the image name keys of the delegated socket families
// that still have a container: their owner, or a child its reap has yet to
// remove.
func (s *dockerEngine) socketFamilies() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	live := map[string]bool{}
	for id, c := range s.containers {
		if c.ownsFamily() {
			live[socketImageKey(id)] = true
		}
		if c.CreatedBy != "" {
			live[socketImageKey(c.CreatedBy)] = true // reapFamily's
		}
	}
	return live
}

// headerFamilies are the image name keys of the header families that have a
// container here.
func (s *dockerEngine) headerFamilies() map[string]bool {
	names := map[string]bool{}
	s.mu.Lock()
	for _, c := range s.containers {
		if name := c.Config.Labels[familyLabel]; name != "" {
			names[name] = true
		}
	}
	s.mu.Unlock()
	live := make(map[string]bool, len(names))
	for name := range names {
		live[headerImageKey(name)] = true
	}
	return live
}

// headerNamesHeldFor is how long after its last use an image keeps a header
// family's hold when the family has no container. The host removes the names
// with the family; ones left longer than this are of a host that did not.
const headerNamesHeldFor = 24 * time.Hour

// imageRecords is one listing of the image store as a pressure pass asks of
// it.
type imageRecords struct {
	byName   map[string]*images.Image
	byTarget map[string][]*images.Image
}

func indexImageRecords(rows []*images.Image) imageRecords {
	out := imageRecords{byName: make(map[string]*images.Image, len(rows)), byTarget: map[string][]*images.Image{}}
	for _, r := range rows {
		out.byName[r.GetName()] = r
		d := r.GetTarget().GetDigest()
		out.byTarget[d] = append(out.byTarget[d], r)
	}
	return out
}

// of are the records that name the image row: the ones CRI lists it by, its
// config-ID record, and every other record of what those target.
func (r imageRecords) of(row *cri.Image) []*images.Image {
	targets := map[string]bool{}
	for _, names := range [][]string{{row.GetId()}, row.GetRepoTags(), row.GetRepoDigests()} {
		for _, name := range names {
			if rec := r.byName[name]; rec != nil {
				targets[rec.GetTarget().GetDigest()] = true
			}
		}
	}
	var out []*images.Image
	for d := range targets {
		out = append(out, r.byTarget[d]...)
	}
	return out
}

// lastWritten is the latest time one of records was created or changed.
func lastWritten(records []*images.Image) time.Time {
	var at time.Time
	for _, r := range records {
		for _, ts := range []*timestamppb.Timestamp{r.GetCreatedAt(), r.GetUpdatedAt()} {
			if ts != nil && ts.AsTime().After(at) {
				at = ts.AsTime()
			}
		}
	}
	return at
}

// jobNames reports whether a job that is still here names the image of
// records, which was last used at lastUse. A job family's names are its own
// (docker_image_scope_linux.go) and go when it does, so while one is there
// the job may still run the image, however long ago it last did.
func jobNames(records []*images.Image, sockets, headers map[string]bool, lastUse time.Time) bool {
	for _, r := range records {
		switch key := imageRecordKey(r.GetName()); {
		case strings.HasPrefix(key, "s"):
			if sockets[key] {
				return true
			}
		case strings.HasPrefix(key, "h"):
			if headers[key] || osDiskGCNow().Sub(lastUse) < headerNamesHeldFor {
				return true
			}
		}
	}
	return false
}
