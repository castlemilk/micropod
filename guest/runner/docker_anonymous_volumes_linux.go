package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The anonymous volumes nothing will remove, and the owner's opt-in to have
// the engine remove them.
//
// dockerd keeps a container's anonymous volumes when the container is
// removed without its volumes (`docker rm`, the API's DELETE without v=1),
// and so does the engine: they are left dangling, for `docker volume prune`
// (which, as dockerd's since 23, takes anonymous volumes and leaves named
// ones). dockerd never removes one of its own accord, and by default neither
// does the engine: a developer who removes a container without -v finds its
// data where it was.
//
// On a CI rig nobody runs that prune, and every image with a VOLUME
// (postgres, mysql, redis, docker:dind) makes such volumes, so a container
// removed without v=1 leaves its data on the machine's disk for good. A
// job's own are removed with its family (docker_family_linux.go and
// docker_family_label_linux.go). For the rest the machine's owner can turn
// on the policy's pruneAnonymousVolumesAfterSeconds (`micropod machine cache
// policy --prune-anonymous-volumes on`): the engine then removes an
// anonymous volume once no container has referenced it for that long. Only
// one named as an anonymous volume (64 hex digits) and labelled
// com.docker.volume.anonymous goes, never a named volume.
//
// The time a volume is found unreferenced is the engine's own, kept in
// memory, and only while the setting is on: an engine start, and turning
// the setting on, see every such volume anew, so one is never removed
// sooner than the period after the engine last saw a container reference
// it, after the engine started, or after the setting was turned on.

const (
	// The bounds of pruneAnonymousVolumesAfterSeconds, as the host
	// validates them (HVFMachineCachePolicy): no shorter than a sweep, and
	// at most a year. A value outside them is read as off.
	minAnonymousVolumeGrace = 5 * time.Minute
	maxAnonymousVolumeGrace = 365 * 24 * time.Hour
)

// anonymousVolumeSweep is how often the engine looks for unreferenced
// anonymous volumes while their removal is on.
const anonymousVolumeSweep = 5 * time.Minute

// parseAnonymousVolumeGrace reads the policy's
// pruneAnonymousVolumesAfterSeconds: 0 (off) for null or 0, else whole
// seconds within the bounds. Anything else is an error and reads as off:
// the reading that deletes nothing, rather than failing the whole cache
// policy closed for a typo here.
func parseAnonymousVolumeGrace(raw json.RawMessage) (int64, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, nil
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, fmt.Errorf("pruneAnonymousVolumesAfterSeconds %s is not a whole number of seconds", strings.TrimSpace(string(raw)))
	}
	if v == 0 {
		return 0, nil
	}
	if v < int64(minAnonymousVolumeGrace/time.Second) || v > int64(maxAnonymousVolumeGrace/time.Second) {
		return 0, fmt.Errorf("pruneAnonymousVolumesAfterSeconds %d is outside %d to %d", v, int64(minAnonymousVolumeGrace/time.Second), int64(maxAnonymousVolumeGrace/time.Second))
	}
	return v, nil
}

// anonymousVolumeGrace is how long an anonymous volume no container
// references stays before the engine removes it; 0 is never, as on dockerd
// (the default).
func (p cachePolicy) anonymousVolumeGrace() time.Duration {
	return time.Duration(p.PruneAnonymousVolumesAfterSeconds) * time.Second
}

// danglingAnonymous is what the engine knows of the dangling anonymous
// volumes while their removal is on: when it first found each
// unreferenced, and what it removed.
type danglingAnonymous struct {
	mu sync.Mutex
	// since is when each dangling anonymous volume was first found so.
	since map[string]time.Time
	// removed and removedFailed count the removals since the engine
	// started.
	removed, removedFailed int
}

// anonymousVolumeReport is GET /micropod/volumes/anonymous, and the
// anonymous_volumes part of GET /micropod/metrics.
type anonymousVolumeReport struct {
	// RemoveAfterSeconds is the policy's pruneAnonymousVolumesAfterSeconds:
	// 0 while the removal is off (the default), when the engine keeps
	// every anonymous volume, as dockerd does, and counts none.
	RemoveAfterSeconds int64 `json:"remove_after_seconds"`
	// Dangling are the anonymous volumes no container references now, the
	// oldest first found so OldestDanglingSeconds ago; 0 while off.
	Dangling              int   `json:"dangling"`
	OldestDanglingSeconds int64 `json:"oldest_dangling_seconds"`
	// Removed and Failed count the engine's removals since it started.
	Removed int `json:"removed"`
	Failed  int `json:"failed"`
}

// report is the account under grace, the policy's period now (0: off).
func (a *danglingAnonymous) report(now time.Time, grace time.Duration) anonymousVolumeReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := anonymousVolumeReport{RemoveAfterSeconds: int64(grace / time.Second), Removed: a.removed, Failed: a.removedFailed}
	if grace <= 0 {
		return r
	}
	r.Dangling = len(a.since)
	for _, t := range a.since {
		r.OldestDanglingSeconds = max(r.OldestDanglingSeconds, int64(now.Sub(t)/time.Second))
	}
	return r
}

// anonymousVolumeReport is the engine's account under its policy now.
func (s *dockerEngine) anonymousVolumeReport(now time.Time) anonymousVolumeReport {
	return s.anonymous.report(now, s.cachePolicy.get().anonymousVolumeGrace())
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

// referencedVolumesLocked are the volumes some container mounts, running or
// not (volumeInUse's answer for every volume an anonymous volume can be).
// Call with s.mu held.
func (s *dockerEngine) referencedVolumesLocked() map[string]bool {
	in := map[string]bool{}
	for _, c := range s.containers {
		mounts, _ := c.Config.mounts()
		for _, m := range mounts {
			if m.Type == "volume" {
				in[m.Source] = true
			}
		}
	}
	return in
}

// sweepAnonymousVolumes does nothing while the policy's
// pruneAnonymousVolumesAfterSeconds is off (the default, as dockerd removes
// no volume of its own accord), and forgets what it noted. While it is on,
// it notes the anonymous volumes no container references now, and removes
// those found so for that long. It returns the volumes it removed.
func (s *dockerEngine) sweepAnonymousVolumes(now time.Time) []string {
	grace := s.cachePolicy.get().anonymousVolumeGrace()
	a := &s.anonymous
	if grace <= 0 {
		a.mu.Lock()
		a.since = nil
		a.mu.Unlock()
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(volumeStore, "volumes"))
	if err != nil {
		return nil
	}
	s.mu.Lock()
	a.mu.Lock()
	if a.since == nil {
		a.since = map[string]time.Time{}
	}
	referenced := s.referencedVolumesLocked()
	dangling := map[string]bool{}
	var due []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !anonymousVolumeName(name) || referenced[name] {
			continue
		}
		if _, shared := sharedCachePath(name); shared {
			continue
		}
		v, err := inspectVolume(name)
		if err != nil {
			continue
		}
		if _, anonymous := v.Labels[dockerAnonymousVolumeLabel]; !anonymous {
			continue
		}
		dangling[name] = true
		first, seen := a.since[name]
		if !seen {
			a.since[name] = now
			continue
		}
		if now.Sub(first) >= grace {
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
		// removeVolumeLocked checks again that no container mounts it.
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
	a.mu.Unlock()
	s.mu.Unlock()
	if len(data) == 0 {
		return nil
	}
	// The removals are on the disk before their data goes, as an API
	// removal's: a crash never brings a removed volume back.
	if err := syncVolumeNames(); err != nil {
		log.Printf("remove anonymous volumes: %v", err)
	}
	var removed []string
	for name, d := range data {
		if err := discardVolumeData(d); err != nil {
			log.Printf("remove anonymous volume %s: %v", name, err)
		}
		removed = append(removed, name)
	}
	log.Printf("removed %d anonymous volumes no container referenced for %s (pruneAnonymousVolumesAfterSeconds)", len(removed), grace)
	return removed
}

// anonymousVolumesRoute serves GET /micropod/volumes/anonymous (host only:
// engineOwnRoute).
func (s *dockerEngine) anonymousVolumesRoute(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, 200, s.anonymousVolumeReport(time.Now()))
	return nil
}
