//go:build linux

package main

import (
	"cmp"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Reuse-aware volume tracking and stale named-volume pruning.
//
// Named Docker volumes are never deleted automatically by `docker volume prune`
// (without `all=true`) because a named volume might hold a reusable dependency
// cache (such as Cuttlefish's `cuttle.kind=cache` volumes or Micropod's own
// cache volumes) or active project state. On long-lived CI rigs, however,
// one-off test fixtures and verification volumes (`tel-*`, `cuttlefish-verify-*`)
// accumulate tens of GiB on disk.ext4 if nothing distinguishes abandoned
// one-off volumes from reusable caches.
//
// volReuseTracker records lock-free mount timestamps and reuse counts so:
//   - GET /micropod/volumes/stale classifies unreferenced named volumes into
//     abandoned `stale` candidates vs `reusable_caches` (kept) and `recent`.
//   - POST /micropod/volumes/prune safely prunes only abandoned non-cache
//     volumes untouched for >= unused_for (default 72h; dry_run=1 unless
//     explicitly disabled), always preserving reusable caches when keep_caches=1.
//   - GET /micropod/metrics exposes zero-walk summary counters (`volume_reuse`).

const (
	defaultStaleVolumeAge = 72 * time.Hour
	volumeKeepLabel       = "io.micropod.volume.keep"
)

type volReuseEntry struct {
	lastUsedUnix atomic.Int64
	useCount     atomic.Uint64
}

var volReuse sync.Map // volume name -> *volReuseEntry

func noteVolumeUsed(name string, at time.Time) {
	if name == "" {
		return
	}
	ts := at.Unix()
	if raw, ok := volReuse.Load(name); ok {
		e := raw.(*volReuseEntry)
		e.useCount.Add(1)
		for {
			prev := e.lastUsedUnix.Load()
			if ts <= prev || e.lastUsedUnix.CompareAndSwap(prev, ts) {
				break
			}
		}
		return
	}
	e := &volReuseEntry{}
	e.lastUsedUnix.Store(ts)
	e.useCount.Store(1)
	if actual, loaded := volReuse.LoadOrStore(name, e); loaded {
		ae := actual.(*volReuseEntry)
		ae.useCount.Add(1)
		for {
			prev := ae.lastUsedUnix.Load()
			if ts <= prev || ae.lastUsedUnix.CompareAndSwap(prev, ts) {
				break
			}
		}
	}
}

func noteVolumeDeleted(name string) {
	if name == "" {
		return
	}
	volReuse.Delete(name)
}

func volumeReuseStats(name string) (lastUsed time.Time, useCount uint64) {
	raw, ok := volReuse.Load(name)
	if !ok {
		return time.Time{}, 0
	}
	e := raw.(*volReuseEntry)
	ts := e.lastUsedUnix.Load()
	if ts > 0 {
		lastUsed = time.Unix(ts, 0).UTC()
	}
	return lastUsed, e.useCount.Load()
}

// isReusableCacheVolume reports whether a named volume represents a reusable
// dependency/tool cache or is explicitly marked to keep, so stale-volume
// pruning preserves it by default.
func isReusableCacheVolume(name string, labels map[string]string) bool {
	if _, shared := sharedCachePath(name); shared {
		return true
	}
	if strings.HasPrefix(name, "micropod-ci-scoped-") {
		return true
	}
	if labels == nil {
		return false
	}
	if labels["cuttle.kind"] == "cache" {
		return true
	}
	if v := strings.ToLower(strings.TrimSpace(labels[volumeKeepLabel])); v == "1" || v == "true" || v == "yes" {
		return true
	}
	for k := range labels {
		if strings.HasPrefix(k, "io.micropod.cache.") || strings.HasPrefix(k, "com.micropod.cache.") {
			return true
		}
	}
	return false
}

// volumeLastActivity estimates when volume v was last touched without walking
// its contents, taking the latest of:
//   - in-memory container mount tracking (noteVolumeUsed),
//   - volume metadata CreatedAt, and
//   - the volume root directory's ModTime.
func volumeLastActivity(v volumeInfo) (time.Time, uint64) {
	best, uses := volumeReuseStats(v.Name)
	if v.CreatedAt != "" {
		if t, err := time.Parse(time.RFC3339, v.CreatedAt); err == nil && t.After(best) {
			best = t
		}
	}
	if st, err := os.Stat(v.Mountpoint); err == nil && st.ModTime().After(best) {
		best = st.ModTime().UTC()
	}
	return best, uses
}

type staleVolumeRow struct {
	Name          string            `json:"name"`
	SizeBytes     int64             `json:"size_bytes"`
	SizeCached    bool              `json:"size_cached"`
	UnusedSeconds int64             `json:"unused_seconds"`
	UseCount      uint64            `json:"use_count"`
	CreatedAt     string            `json:"created_at,omitempty"`
	LastActiveAt  string            `json:"last_active_at,omitempty"`
	ReusableCache bool              `json:"reusable_cache"`
	Labels        map[string]string `json:"labels,omitempty"`
}

type volumeStaleReport struct {
	UnusedForSeconds   int64            `json:"unused_for_seconds"`
	UnreferencedNamed  int              `json:"unreferenced_named"`
	StaleCount         int              `json:"stale_count"`
	StaleBytes         int64            `json:"stale_bytes"`
	ReusableCacheCount int              `json:"reusable_cache_count"`
	ReusableCacheBytes int64            `json:"reusable_cache_bytes"`
	RecentCount        int              `json:"recent_count"`
	RecentBytes        int64            `json:"recent_bytes"`
	Stale              []staleVolumeRow `json:"stale"`
	ReusableCaches     []staleVolumeRow `json:"reusable_caches"`
}

type volumeReuseMetricsReport struct {
	UnreferencedNamed        int   `json:"unreferenced_named"`
	StaleNamed72h            int   `json:"stale_named_72h"`
	StaleCachedBytes72h      int64 `json:"stale_cached_bytes_72h"`
	ReusableCacheCount       int   `json:"reusable_cache_count"`
	ReusableCacheCachedBytes int64 `json:"reusable_cache_cached_bytes"`
}

func (s *dockerEngine) classifyUnreferencedNamedVolumes(now time.Time, unusedFor time.Duration, measureMissing bool) volumeStaleReport {
	volNames, _ := allVolumeNames()
	s.mu.Lock()
	refs := s.volumeRefsLocked("")
	s.mu.Unlock()

	rep := volumeStaleReport{
		UnusedForSeconds: int64(unusedFor.Seconds()),
		Stale:            []staleVolumeRow{},
		ReusableCaches:   []staleVolumeRow{},
	}
	for _, name := range volNames {
		if refs[name] > 0 || anonymousVolume.MatchString(name) {
			continue
		}
		v, err := inspectVolumeDirEntry(name)
		if err != nil {
			continue
		}
		if _, anon := v.Labels[dockerAnonymousVolumeLabel]; anon {
			continue
		}
		rep.UnreferencedNamed++
		lastActive, uses := volumeLastActivity(v)
		var unusedSecs int64
		if !lastActive.IsZero() && now.After(lastActive) {
			unusedSecs = int64(now.Sub(lastActive).Seconds())
		}
		size, exact := lookupCachedVolumeSizeHint(name)
		sizeCached := exact || size > 0
		if !exact && measureMissing {
			modGen := volumeModGen(name)
			var rootStat unix.Stat_t
			statOK := unix.Lstat(v.Mountpoint, &rootStat) == nil
			size = measureVolumeUsageOnce(name, v.Mountpoint, max(dfConcurrency/2, 2))
			if statOK {
				storeCachedVolumeUsage(name, modGen, rootStat, size, now)
			}
			sizeCached = false
		}
		reusable := isReusableCacheVolume(name, v.Labels)
		row := staleVolumeRow{
			Name:          name,
			SizeBytes:     size,
			SizeCached:    sizeCached,
			UnusedSeconds: unusedSecs,
			UseCount:      uses,
			CreatedAt:     v.CreatedAt,
			ReusableCache: reusable,
			Labels:        v.Labels,
		}
		if !lastActive.IsZero() {
			row.LastActiveAt = lastActive.UTC().Format(time.RFC3339)
		}
		if reusable {
			rep.ReusableCacheCount++
			rep.ReusableCacheBytes += size
			rep.ReusableCaches = append(rep.ReusableCaches, row)
		} else if !lastActive.IsZero() && now.Sub(lastActive) >= unusedFor {
			rep.StaleCount++
			rep.StaleBytes += size
			rep.Stale = append(rep.Stale, row)
		} else {
			rep.RecentCount++
			rep.RecentBytes += size
		}
	}
	sortBySizeDesc := func(a, b staleVolumeRow) int {
		if c := cmp.Compare(b.SizeBytes, a.SizeBytes); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	}
	slices.SortFunc(rep.Stale, sortBySizeDesc)
	slices.SortFunc(rep.ReusableCaches, sortBySizeDesc)
	return rep
}

// volumeReuseMetrics produces a zero-walk summary of unreferenced named volumes
// for GET /micropod/metrics using only cached metadata and cached volume sizes.
func (s *dockerEngine) volumeReuseMetrics(now time.Time) volumeReuseMetricsReport {
	rep := s.classifyUnreferencedNamedVolumes(now, defaultStaleVolumeAge, false)
	return volumeReuseMetricsReport{
		UnreferencedNamed:        rep.UnreferencedNamed,
		StaleNamed72h:            rep.StaleCount,
		StaleCachedBytes72h:      rep.StaleBytes,
		ReusableCacheCount:       rep.ReusableCacheCount,
		ReusableCacheCachedBytes: rep.ReusableCacheBytes,
	}
}

func parseUnusedForParam(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return defaultStaleVolumeAge, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fail(http.StatusBadRequest, "invalid unused_for duration "+raw)
	}
	return d, nil
}

// GET /micropod/volumes/stale?unused_for=72h&measure=0
func (s *dockerEngine) staleVolumesRoute(w http.ResponseWriter, r *http.Request) error {
	if !cacheOriginOf(r.Context()).hostFacing {
		return fail(http.StatusForbidden, "only the machine's own socket inspects stale volumes")
	}
	q := r.URL.Query()
	unusedFor, err := parseUnusedForParam(q.Get("unused_for"))
	if err != nil {
		return err
	}
	measure := truth(q.Get("measure"))
	rep := s.classifyUnreferencedNamedVolumes(time.Now(), unusedFor, measure)
	writeJSON(w, http.StatusOK, rep)
	return nil
}

// POST /micropod/volumes/prune?unused_for=72h&keep_caches=1&dry_run=1
// Safely prunes abandoned unreferenced named volumes untouched for >= unused_for
// while keeping reusable cache volumes (`cuttle.kind=cache`, `io.micropod.cache.*`)
// by default. Defaults to dry_run=true unless `dry_run=0` or `apply=1` is passed.
func (s *dockerEngine) pruneStaleVolumesRoute(w http.ResponseWriter, r *http.Request) error {
	if !cacheOriginOf(r.Context()).hostFacing {
		return fail(http.StatusForbidden, "only the machine's own socket prunes stale volumes")
	}
	q := r.URL.Query()
	unusedFor, err := parseUnusedForParam(q.Get("unused_for"))
	if err != nil {
		return err
	}
	keepCaches := true
	if raw := q.Get("keep_caches"); raw != "" {
		keepCaches = truth(raw)
	}
	dryRun := true
	if truth(q.Get("apply")) || (q.Get("dry_run") != "" && !truth(q.Get("dry_run"))) {
		dryRun = false
	}

	now := time.Now()
	rep := s.classifyUnreferencedNamedVolumes(now, unusedFor, false)
	targets := slices.Clone(rep.Stale)
	if !keepCaches {
		for _, row := range rep.ReusableCaches {
			if row.UnusedSeconds >= int64(unusedFor.Seconds()) {
				targets = append(targets, row)
			}
		}
	}

	type pruneResp struct {
		DryRun             bool             `json:"dry_run"`
		UnusedForSeconds   int64            `json:"unused_for_seconds"`
		KeepCaches         bool             `json:"keep_caches"`
		Pruned             []staleVolumeRow `json:"pruned"`
		ReclaimedBytes     int64            `json:"reclaimed_bytes"`
		KeptReusableCaches int              `json:"kept_reusable_caches"`
		KeptReusableBytes  int64            `json:"kept_reusable_bytes"`
	}

	if dryRun || len(targets) == 0 {
		var total int64
		for _, row := range targets {
			total += row.SizeBytes
		}
		writeJSON(w, http.StatusOK, pruneResp{
			DryRun:             dryRun,
			UnusedForSeconds:   int64(unusedFor.Seconds()),
			KeepCaches:         keepCaches,
			Pruned:             targets,
			ReclaimedBytes:     total,
			KeptReusableCaches: rep.ReusableCacheCount,
			KeptReusableBytes:  rep.ReusableCacheBytes,
		})
		return nil
	}

	s.mu.Lock()
	removal := s.volumeRemovalLocked()
	var actuallyRemoved []staleVolumeRow
	for _, row := range targets {
		if err := removal.remove(row.Name); err != nil {
			continue
		}
		actuallyRemoved = append(actuallyRemoved, row)
	}
	s.mu.Unlock()

	// Durable name removal before HTTP 200; async unlink in volume-trash/ with
	// accurate osDiskReclaim.noteFreed hints so APFS FITRIM reclaims space fast.
	if err := removal.commit(false); err != nil {
		return err
	}
	var reclaimed int64
	for _, row := range actuallyRemoved {
		reclaimed += row.SizeBytes
		s.volumeEvent(row.Name, "destroy", "local", "")
	}
	if actuallyRemoved == nil {
		actuallyRemoved = []staleVolumeRow{}
	}
	writeJSON(w, http.StatusOK, pruneResp{
		DryRun:             false,
		UnusedForSeconds:   int64(unusedFor.Seconds()),
		KeepCaches:         keepCaches,
		Pruned:             actuallyRemoved,
		ReclaimedBytes:     reclaimed,
		KeptReusableCaches: rep.ReusableCacheCount,
		KeptReusableBytes:  rep.ReusableCacheBytes,
	})
	return nil
}
