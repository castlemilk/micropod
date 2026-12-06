package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The anonymous volumes nothing will remove.
//
// dockerd keeps a container's anonymous volumes when the container is
// removed without its volumes (`docker rm`, the API's DELETE without v=1),
// and so does the engine: they are left dangling, for `docker volume prune`
// (which, as dockerd's since 23, takes anonymous volumes and leaves named
// ones). On a CI rig nobody runs that prune, and every image with a VOLUME
// (postgres, mysql, redis, docker:dind) makes such volumes, so a container
// removed without v=1 would leave its data on the machine's disk for good.
// A job's own are removed with its family (docker_family_linux.go and
// docker_family_label_linux.go); for the rest, the engine removes an
// anonymous volume once no container has referenced it for
// anonymousVolumeGrace: one named as an anonymous volume (64 hex digits)
// and labelled com.docker.volume.anonymous, never a named volume. dockerd
// keeps those until a prune; that is the one difference.
//
// The time a volume is found unreferenced is the engine's own, kept in
// memory: an engine start sees every such volume anew, so one is never
// removed sooner than anonymousVolumeGrace after the engine last saw a
// container reference it, or after the engine started.

var (
	// anonymousVolumeGrace is how long an anonymous volume nothing
	// references stays.
	anonymousVolumeGrace = time.Hour
	// anonymousVolumeSweep is how often the engine looks for them.
	anonymousVolumeSweep = 5 * time.Minute
)

// danglingAnonymous is what the engine knows of the dangling anonymous
// volumes: when it first found each unreferenced, and what it removed.
type danglingAnonymous struct {
	mu sync.Mutex
	// since is when each dangling anonymous volume was first found so.
	since map[string]time.Time
	// removed and removedFailed count the removals since the engine
	// started; lastSweep is the last look.
	removed, removedFailed int
	lastSweep              time.Time
}

// anonymousVolumeReport is GET /micropod/volumes/anonymous, and the
// anonymous_volumes part of GET /micropod/metrics.
type anonymousVolumeReport struct {
	// Dangling are the anonymous volumes no container references now, the
	// oldest first found so OldestDanglingSeconds ago.
	Dangling              int   `json:"dangling"`
	OldestDanglingSeconds int64 `json:"oldest_dangling_seconds"`
	// RemoveAfterSeconds is anonymousVolumeGrace.
	RemoveAfterSeconds int64 `json:"remove_after_seconds"`
	// Removed and Failed count the engine's removals since it started.
	Removed int `json:"removed"`
	Failed  int `json:"failed"`
}

func (a *danglingAnonymous) report(now time.Time) anonymousVolumeReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := anonymousVolumeReport{Dangling: len(a.since), RemoveAfterSeconds: int64(anonymousVolumeGrace / time.Second),
		Removed: a.removed, Failed: a.removedFailed}
	for _, t := range a.since {
		r.OldestDanglingSeconds = max(r.OldestDanglingSeconds, int64(now.Sub(t)/time.Second))
	}
	return r
}

// runAnonymousVolumeSweep sweeps every anonymousVolumeSweep until ctx ends.
func (s *dockerEngine) runAnonymousVolumeSweep(ctx context.Context) {
	tick := time.NewTicker(anonymousVolumeSweep)
	defer tick.Stop()
	s.sweepAnonymousVolumes(time.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			s.sweepAnonymousVolumes(now)
		}
	}
}

// sweepAnonymousVolumes notes the anonymous volumes no container references
// now, and removes those found so for anonymousVolumeGrace. It returns the
// volumes it removed.
func (s *dockerEngine) sweepAnonymousVolumes(now time.Time) []string {
	entries, err := os.ReadDir(filepath.Join(volumeStore, "volumes"))
	if err != nil {
		return nil
	}
	a := &s.anonymous
	s.mu.Lock()
	a.mu.Lock()
	if a.since == nil {
		a.since = map[string]time.Time{}
	}
	dangling := map[string]bool{}
	var due []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !anonymousVolumeName(name) {
			continue
		}
		if _, shared := sharedCachePath(name); shared {
			continue
		}
		v, err := inspectVolume(name)
		if err != nil {
			continue
		}
		if _, anonymous := v.Labels[dockerAnonymousVolumeLabel]; !anonymous || s.volumeInUse(name) {
			continue
		}
		dangling[name] = true
		first, seen := a.since[name]
		if !seen {
			a.since[name] = now
			continue
		}
		if now.Sub(first) >= anonymousVolumeGrace {
			due = append(due, name)
		}
	}
	for name := range a.since {
		if !dangling[name] {
			delete(a.since, name) // referenced again, or gone
		}
	}
	data := map[string]string{}
	for _, name := range due {
		d, err := s.removeVolumeLocked(name)
		if err != nil {
			a.removedFailed++
			log.Printf("remove anonymous volume %s, unreferenced since %s: %v", name, a.since[name].Format(time.RFC3339), err)
			continue
		}
		delete(a.since, name)
		a.removed++
		data[name] = d
	}
	a.lastSweep = now
	a.mu.Unlock()
	s.mu.Unlock()
	var removed []string
	for name, d := range data {
		if err := discardVolumeData(d); err != nil {
			log.Printf("remove anonymous volume %s: %v", name, err)
		}
		removed = append(removed, name)
	}
	if len(removed) > 0 {
		log.Printf("removed %d anonymous volumes no container referenced for %s", len(removed), anonymousVolumeGrace)
	}
	return removed
}

// anonymousVolumesRoute serves GET /micropod/volumes/anonymous (host only:
// engineOwnRoute).
func (s *dockerEngine) anonymousVolumesRoute(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, 200, s.anonymous.report(time.Now()))
	return nil
}
