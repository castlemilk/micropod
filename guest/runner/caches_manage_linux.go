package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// Bound every automated janitor sweep so a misreading disk or clock skew
	// can never wipe the cache in one pass.
	janitorMaxUnitsPerSweep        = 50
	janitorMaxPartialFilesPerSweep = 10000
	defaultPartialSafetyCutoffSecs = 600 // 10 minutes
	janitorInterval                = 5 * time.Minute
	// A partial Go build-cache trim holds a unit's locks for at most
	// janitorBatchHold at a time and lets go for janitorBatchYield between
	// batches, well inside the 100 ms a shared pin waits (pinUnit), whose
	// retries are 2 ms apart.
	janitorBatchHold  = 20 * time.Millisecond
	janitorBatchYield = 10 * time.Millisecond
)

func (p *cachePlan) scopeFor(override string) string {
	if override != "" {
		return override
	}
	if p == nil {
		return ""
	}
	return p.Scope
}

// storeScope is the scope of the plan's store of a tool kind (the plan's
// own scope when it names no such store).
func (p *cachePlan) storeScope(kind string) string {
	if p == nil {
		return ""
	}
	for _, st := range p.Stores {
		if st.Kind == kind {
			return p.scopeFor(st.Scope)
		}
	}
	return p.Scope
}

// parseCacheUnit splits a unit identifier ("gobuild" or "pip.u1000") into kind
// and optional uid.
func parseCacheUnit(unit string) (kind string, uid *uint32, ok bool) {
	if idx := strings.Index(unit, ".u"); idx > 0 {
		k := unit[:idx]
		if cacheToolByKind(k) == nil {
			return "", nil, false
		}
		n, err := strconv.ParseUint(unit[idx+2:], 10, 32)
		if err != nil {
			return "", nil, false
		}
		u := uint32(n)
		return k, &u, true
	}
	if cacheToolByKind(unit) == nil {
		return "", nil, false
	}
	return unit, nil, true
}

func cacheLayerForKind(kind string) string {
	if t := cacheToolByKind(kind); t != nil && t.Layer != "" {
		return t.Layer
	}
	return cacheLayerL0
}

type cacheUnitUsage struct {
	Scope        string  `json:"scope"`
	Kind         string  `json:"kind"`
	Unit         string  `json:"unit"`
	UID          *uint32 `json:"uid,omitempty"`
	Layer        string  `json:"layer"`
	Path         string  `json:"path"`
	Bytes        uint64  `json:"bytes"`
	LogicalBytes uint64  `json:"logicalBytes"`
	Files        uint64  `json:"files"`
	LastUsedUnix int64   `json:"lastUsedUnix"`
	// LastWrittenUnix is the newest modification time of a file or
	// directory in the store, from the walk that measures it (absent
	// without stats, or for an empty store): when anything last added to
	// or changed it, where LastUsedUnix is when a container last attached.
	LastWrittenUnix int64 `json:"lastWrittenUnix,omitempty"`
	InUse           bool  `json:"inUse"`
	// Dirty: the crash fence (caches_dirty_linux.go) has the unit, or an
	// alias volume's kind-wide unit covering it, marked: a writer may have
	// left unsynced entries. The mark goes after a sync once every writer
	// exited; the janitor never touches a dirty unit.
	Dirty bool `json:"dirty"`
}

type cacheTotals struct {
	TotalBytes   uint64 `json:"totalBytes"`
	LogicalBytes uint64 `json:"logicalBytes"`
	TotalFiles   uint64 `json:"totalFiles"`
	ScopeCount   int    `json:"scopeCount"`
	UnitCount    int    `json:"unitCount"`
	InUseCount   int    `json:"inUseCount"`
	DirtyCount   int    `json:"dirtyCount"`
	L0Bytes      uint64 `json:"l0Bytes"`
	L1Bytes      uint64 `json:"l1Bytes"`
}

type cacheBudgetStatus struct {
	MaxBytes       uint64   `json:"maxBytes"`
	MinFreeBytes   uint64   `json:"minFreeBytes"`
	MaxAgeDays     int      `json:"maxAgeDays"`
	UtilizationPct *float64 `json:"utilizationPct,omitempty"`
}

type cacheInspection struct {
	Root         string               `json:"root"`
	MountPoint   string               `json:"mountPoint"`
	MountL0Point string               `json:"mountL0Point"`
	Policy       cachePolicy          `json:"policy"`
	PolicyDigest string               `json:"policyDigest"`
	Scopes       map[string][]string  `json:"scopes"`
	Units        []cacheUnitUsage     `json:"units"`
	Totals       cacheTotals          `json:"totals"`
	Budget       cacheBudgetStatus    `json:"budget"`
	Evictions    cacheEvictionSummary `json:"evictions"`
	Metrics      map[string]any       `json:"metrics"`
	// The crash fence's startup recovery: units moved to .trash because an
	// unclean stop left them marked, and marked units kept because their
	// boot stopped cleanly (or is this one), as "scope/unit".
	DiscardedAtStart []string `json:"discardedAtStart"`
	KeptAtStart      []string `json:"keptAtStart"`
	// CacheDisk is the persistent cache disk this boot: guest init's outcome
	// and what mountinfo shows (observeCacheDisk). Always present.
	CacheDisk cacheDiskState `json:"cacheDisk"`
	// Unavailable says why no shared store is used this boot (the cache
	// disk should be mounted but is not; then Units is empty). Absent while
	// shared caches work.
	Unavailable string `json:"unavailable,omitempty"`
	// Sealed is the sealed rig-wide Go build store (caches_sealed_linux.go):
	// its toolchains, generations, batches and queue, and the guest's
	// overlayfs defaults every view gets.
	Sealed *sealedReport `json:"sealed,omitempty"`
}

// lockCacheMaintenance takes the cache maintenance lock, waiting for its
// holder until ctx ends (then it returns ctx's error). Startup recovery
// (discardDirtyCaches) and every prune or janitor pass hold it for their whole
// run, so they never overlap, in this process or another. It is the only flock
// anyone waits for without a bound and is always taken before any unit lock;
// its holder only ever tries unit locks LOCK_NB, so it never waits for anything
// a waiter holds. Writers, mark clearers and inventory reads never take it. A
// nil file without an error means there is no cache layout yet: nothing to
// recover or prune.
func lockCacheMaintenance(ctx context.Context) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(cacheRoot, ".meta", "maintenance.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			break
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(cacheMaintenancePoll):
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// cacheMaintenancePoll is how often a waiter retries the maintenance lock.
const cacheMaintenancePoll = 20 * time.Millisecond

// cachePruneMaintenanceWait bounds how long POST /micropod/caches/prune (and
// DELETE /micropod/caches) waits for a janitor or another prune pass to finish
// before it answers 503, well inside the host client's 30 s timeout, so the
// requester never gives up on a prune that then runs.
var cachePruneMaintenanceWait = 10 * time.Second

// lockCacheUnits takes LOCK_EX|LOCK_NB on each of units (a cacheUnitGuards
// list) in order. On the first one that is busy it drops the ones it took and
// returns that error (unix.EWOULDBLOCK when a writer holds it).
func lockCacheUnits(scope string, units []string) ([]*os.File, error) {
	var locks []*os.File
	for _, u := range units {
		f, err := unitLock(scope, u, true)
		if err != nil {
			closeMounts(locks)
			return nil, err
		}
		locks = append(locks, f)
	}
	return locks, nil
}

// isUnitInUse reports whether anyone holds the lock of the unit or of one of
// its guards (cacheUnitGuards: a legacy alias volume's kind-wide lock covers
// every partition of the kind). Containers hold their units LOCK_SH, writers
// and readers (copy-on-write views, read-only plans) alike, across both Docker
// and CI scheduler processes, and a read-only alias volume or a docker cp out
// of one holds its kind-wide unit LOCK_SH, so a LOCK_EX|LOCK_NB probe that
// fails with EWOULDBLOCK detects any live writer or reader.
func isUnitInUse(scope, unit string) bool {
	for _, u := range cacheUnitGuards(scope, unit) {
		if unitLockHeld(scope, u) {
			return true
		}
	}
	return false
}

// unitLockHeld probes one existing lock file with LOCK_EX|LOCK_NB and drops
// the lock at once; it never creates a lock file. flock has no test operation,
// so for those microseconds the probe holds the lock: an exclusive pin and a
// mark clearer, which otherwise try once, wait such a holder out (pinUnit,
// clearMarkIfRetired).
func unitLockHeld(scope, unit string) bool {
	lockPath := filepath.Join(cacheRoot, ".meta", scope, unit+".lock")
	f, err := os.OpenFile(lockPath, os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return false
	}
	defer f.Close()
	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return true
	}
	if err == nil {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	}
	return false
}

func walkDirUsage(dir string) (diskBytes, logicalBytes, files uint64, lastWritten int64) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			// A directory's mtime moves when an entry is added or removed,
			// even where the tool keeps an archive's own file times. The
			// store's own directory is not counted: an attach creates it, so
			// a store nothing wrote into would read as written then.
			if p != dir {
				if info, err := d.Info(); err == nil {
					lastWritten = max(lastWritten, info.ModTime().Unix())
				}
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		lastWritten = max(lastWritten, info.ModTime().Unix())
		files++
		if info.Size() > 0 {
			logicalBytes += uint64(info.Size())
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Blocks > 0 {
			diskBytes += uint64(st.Blocks) * 512
		} else if info.Size() > 0 {
			diskBytes += uint64(info.Size())
		}
		return nil
	})
	return diskBytes, logicalBytes, files, lastWritten
}

func discoverCacheUnits() (map[string][]string, []cacheUnitUsage) {
	scopes := map[string][]string{}
	seen := map[string]map[string]bool{}
	entries, _ := os.ReadDir(filepath.Join(cacheRoot, "scopes"))
	for _, e := range entries {
		if !e.IsDir() || !scopeName.MatchString(e.Name()) {
			continue
		}
		scope := e.Name()
		seen[scope] = map[string]bool{}
		units := []string{}
		// 1. Units recorded in .meta/<scope>/*.used (preserves existing behavior)
		metaEntries, _ := os.ReadDir(filepath.Join(cacheRoot, ".meta", scope))
		for _, m := range metaEntries {
			if u, ok := strings.CutSuffix(m.Name(), ".used"); ok {
				if _, _, valid := parseCacheUnit(u); valid {
					units = append(units, u)
					seen[scope][u] = true
				}
			}
		}
		// 2. Also pick up on-disk unit dirs whose .used stamp was missing
		kindEntries, _ := os.ReadDir(filepath.Join(cacheRoot, "scopes", scope))
		for _, ke := range kindEntries {
			if !ke.IsDir() {
				continue
			}
			t := cacheToolByKind(ke.Name())
			if t == nil {
				continue
			}
			if t.Partition {
				subEntries, _ := os.ReadDir(filepath.Join(cacheRoot, "scopes", scope, t.Kind))
				for _, se := range subEntries {
					if !se.IsDir() || !strings.HasPrefix(se.Name(), "u") {
						continue
					}
					u := t.Kind + "." + se.Name()
					if _, _, valid := parseCacheUnit(u); valid && !seen[scope][u] {
						units = append(units, u)
						seen[scope][u] = true
					}
				}
			} else if !seen[scope][t.Kind] {
				units = append(units, t.Kind)
				seen[scope][t.Kind] = true
			}
		}
		sort.Strings(units)
		scopes[scope] = units
	}

	scopeNames := make([]string, 0, len(scopes))
	for s := range scopes {
		scopeNames = append(scopeNames, s)
	}
	sort.Strings(scopeNames)

	var out []cacheUnitUsage
	for _, scope := range scopeNames {
		for _, unit := range scopes[scope] {
			kind, uid, ok := parseCacheUnit(unit)
			if !ok {
				continue
			}
			relSub := cacheStoreSub(kind, uid)
			storeDir := filepath.Join(cacheRoot, "scopes", scope, relSub)
			var lastUsed int64
			if st, err := os.Stat(filepath.Join(cacheRoot, ".meta", scope, unit+".used")); err == nil {
				lastUsed = st.ModTime().Unix()
			} else if st, err := os.Stat(storeDir); err == nil {
				lastUsed = st.ModTime().Unix()
			}
			_, dirty := markedGuard(scope, cacheUnitGuards(scope, unit))
			out = append(out, cacheUnitUsage{
				Scope:        scope,
				Kind:         kind,
				Unit:         unit,
				UID:          uid,
				Layer:        cacheLayerForKind(kind),
				Path:         path.Join("scopes", scope, relSub),
				LastUsedUnix: lastUsed,
				InUse:        isUnitInUse(scope, unit),
				Dirty:        dirty,
			})
		}
	}
	return scopes, out
}

func (s *dockerEngine) inspectCaches(includeStats bool) cacheInspection {
	pol := s.cachePolicy.get()
	why := cacheDiskUnavailable()
	scopes, units := map[string][]string{}, []cacheUnitUsage(nil)
	if why == "" { // otherwise what is below the mount point is no store of this boot
		scopes, units = discoverCacheUnits()
	}
	var totals cacheTotals
	totals.ScopeCount = len(scopes)
	totals.UnitCount = len(units)
	for i := range units {
		if includeStats {
			dir := filepath.Join(cacheRoot, units[i].Path)
			units[i].Bytes, units[i].LogicalBytes, units[i].Files, units[i].LastWrittenUnix = walkDirUsage(dir)
		}
		totals.TotalBytes += units[i].Bytes
		totals.LogicalBytes += units[i].LogicalBytes
		totals.TotalFiles += units[i].Files
		if units[i].InUse {
			totals.InUseCount++
		}
		if units[i].Dirty {
			totals.DirtyCount++
		}
		if units[i].Layer == cacheLayerL1 {
			totals.L1Bytes += units[i].Bytes
		} else {
			totals.L0Bytes += units[i].Bytes
		}
	}
	budget := cacheBudgetStatus{
		MaxBytes:     pol.MaxBytes,
		MinFreeBytes: pol.MinFreeBytes,
		MaxAgeDays:   pol.MaxAgeDays,
	}
	if pol.MaxBytes > 0 {
		pct := float64(totals.TotalBytes) * 100.0 / float64(pol.MaxBytes)
		pct = float64(int64(pct*10+0.5)) / 10.0
		budget.UtilizationPct = &pct
	}
	discarded, kept := cacheRecoveryReport()
	var sealed *sealedReport
	if why == "" {
		r := sealedSeed.report(pol, includeStats)
		sealed = &r
	}
	return cacheInspection{
		Sealed:           sealed,
		Root:             cacheRoot,
		MountPoint:       cacheMountRoot,
		MountL0Point:     cacheMountL0Root,
		Policy:           pol,
		PolicyDigest:     pol.digest(),
		Scopes:           scopes,
		Units:            units,
		Totals:           totals,
		Budget:           budget,
		Evictions:        s.metrics.cache.evictionSummary(),
		Metrics:          s.metrics.cache.snapshot(),
		DiscardedAtStart: discarded,
		KeptAtStart:      kept,
		CacheDisk:        observeCacheDisk(),
		Unavailable:      why,
	}
}

// ---- Cross-scope Go build-cache dedupe sampler ----

type cacheDedupeSample struct {
	ScopesSampled               []string `json:"scopesSampled"`
	BucketsSampled              int      `json:"bucketsSampled"`
	TotalObjects                uint64   `json:"totalObjects"`
	UniqueObjects               uint64   `json:"uniqueObjects"`
	DuplicateObjects            uint64   `json:"duplicateObjects"`
	DuplicateBytes              uint64   `json:"duplicateBytes"`
	EstimatedFullDuplicateBytes uint64   `json:"estimatedFullDuplicateBytes"`
}

// sampleCacheDedupe samples the first `buckets` (1..256) hex shard directories
// of Go build caches across all scopes on disk, reporting cross-scope identical
// content-addressed objects (actionID-d / actionID-a) and wasted bytes.
func sampleCacheDedupe(buckets int) cacheDedupeSample {
	if buckets < 1 {
		buckets = 16
	}
	if buckets > 256 {
		buckets = 256
	}
	var entries []os.DirEntry
	if cacheDiskUnavailable() == "" {
		entries, _ = os.ReadDir(filepath.Join(cacheRoot, "scopes"))
	}
	var scopes []string
	for _, e := range entries {
		if !e.IsDir() || !scopeName.MatchString(e.Name()) {
			continue
		}
		if st, err := os.Stat(filepath.Join(cacheRoot, "scopes", e.Name(), "gobuild")); err == nil && st.IsDir() {
			scopes = append(scopes, e.Name())
		}
	}
	sort.Strings(scopes)

	res := cacheDedupeSample{
		ScopesSampled:  scopes,
		BucketsSampled: buckets,
	}
	if len(scopes) == 0 {
		res.ScopesSampled = []string{}
		return res
	}
	type objKey struct {
		bucket string
		name   string
		size   int64
	}
	seen := map[objKey]int{}
	for b := 0; b < buckets; b++ {
		bucket := fmt.Sprintf("%02x", b)
		for _, scope := range scopes {
			bdir := filepath.Join(cacheRoot, "scopes", scope, "gobuild", bucket)
			files, err := os.ReadDir(bdir)
			if err != nil {
				continue
			}
			for _, f := range files {
				if f.IsDir() {
					continue
				}
				info, err := f.Info()
				if err != nil {
					continue
				}
				sz := info.Size()
				if sz <= 0 {
					continue
				}
				res.TotalObjects++
				k := objKey{bucket: bucket, name: f.Name(), size: sz}
				seen[k]++
				if seen[k] > 1 {
					res.DuplicateObjects++
					res.DuplicateBytes += uint64(sz)
				}
			}
		}
	}
	res.UniqueObjects = uint64(len(seen))
	if buckets > 0 {
		res.EstimatedFullDuplicateBytes = (res.DuplicateBytes * 256) / uint64(buckets)
	}
	return res
}

// ---- Bounded Janitor & Prune ----

type cachePruneRequest struct {
	Scope            string `json:"scope,omitempty"`
	Tool             string `json:"tool,omitempty"`
	OlderThanSecs    int64  `json:"olderThanSecs,omitempty"`
	MaxBytes         uint64 `json:"maxBytes,omitempty"`
	PartialGoBuild   *bool  `json:"partialGoBuild,omitempty"`
	SafetyCutoffSecs int64  `json:"safetyCutoffSecs,omitempty"`
	// MaxUnits bounds the units a pass evicts or trims that hold bytes; an
	// empty unit (no blocks on the disk) is dropped without counting.
	MaxUnits int    `json:"maxUnits,omitempty"`
	DryRun   bool   `json:"dryRun,omitempty"`
	Reason   string `json:"reason,omitempty"`

	// The janitor's own (caches_janitor_linux.go), never read from a
	// request: freeBytes is what the cache disk must gain to reach its
	// free-space target, and janitor says the evictions are the janitor's
	// (reasons age, budget, pressure, quota) rather than a requester's
	// (prune).
	freeBytes uint64
	janitor   bool
}

// Why a unit was evicted or trimmed (cachePruneAction.Reason,
// evictions.recent[].reason, cache_evictions_by_reason).
const (
	// The janitor's: unused for longer than the policy's maxAgeDays.
	evictReasonAge = "age"
	// The janitor's: the stores over the policy's maxBytes.
	evictReasonBudget = "budget"
	// The janitor's: the cache disk under its reserve (cacheDiskReserve).
	evictReasonPressure = "pressure"
	// The janitor's: a store of a scope over its share
	// (cacheScopeShare) while the pass had to free space.
	evictReasonQuota = "quota"
	// A requester's: POST /micropod/caches/prune or DELETE /micropod/caches.
	evictReasonPrune = "prune"
)

type cachePruneAction struct {
	Scope  string `json:"scope"`
	Unit   string `json:"unit"`
	Action string `json:"action"` // "evicted", "partial-evicted", "skipped-in-use", "skipped-dirty", "would-evict", "would-partial-evict"
	Files  uint64 `json:"files,omitempty"`
	Bytes  uint64 `json:"bytes"`
	// Reason is why an evicted or trimmed unit went (evictReason*).
	Reason string `json:"reason,omitempty"`
}

type cachePruneResult struct {
	DryRun       bool   `json:"dryRun"`
	Reason       string `json:"reason"`
	FreedBytes   uint64 `json:"freedBytes"`
	FreedFiles   uint64 `json:"freedFiles"`
	EvictedUnits uint64 `json:"evictedUnits"`
	SkippedInUse uint64 `json:"skippedInUse"`
	// SkippedDirty counts units the crash fence still had marked: left for
	// the fence to clear after a sync, or to discard after a crash.
	SkippedDirty uint64             `json:"skippedDirty"`
	BeforeBytes  uint64             `json:"beforeBytes"`
	AfterBytes   uint64             `json:"afterBytes"`
	Actions      []cachePruneAction `json:"actions"`
	// Pressure: the cache disk was under its reserve (or the janitor had a
	// free-space target), so the pass chose its victims by the bytes each
	// frees weighed against how recently it was used, not least recently
	// used first.
	Pressure bool `json:"pressure,omitempty"`
	// ScopeShareBytes is the share the pass held each scope to: the scopes
	// over it gave up their stores first.
	ScopeShareBytes uint64 `json:"scopeShareBytes,omitempty"`
	// NeedBytes is what the pass set out to free for the budget or the
	// cache disk's free-space target; ShortBytes is what of it the pass
	// could not free, and Held who holds that.
	NeedBytes  uint64      `json:"needBytes,omitempty"`
	ShortBytes uint64      `json:"shortBytes,omitempty"`
	Held       []cacheHold `json:"held,omitempty"`
	// CapReached: the pass stopped at maxUnits units that held bytes.
	CapReached bool `json:"capReached,omitempty"`
}

// cacheHold is what one scope kept that a pass needed: its units in use by a
// running container, its units the crash fence has marked, what it holds over
// its share, and (a scope within its share) the stores the pass left it
// because another scope held its excess.
type cacheHold struct {
	Scope          string   `json:"scope"`
	InUseBytes     uint64   `json:"inUseBytes,omitempty"`
	DirtyBytes     uint64   `json:"dirtyBytes,omitempty"`
	OverShareBytes uint64   `json:"overShareBytes,omitempty"`
	ProtectedBytes uint64   `json:"protectedBytes,omitempty"`
	Units          []string `json:"units,omitempty"` // the units in use or marked
}

// handleCachePrune serves POST /micropod/caches/prune and DELETE
// /micropod/caches. It evicts only when the caller says so: a request that
// names no dryRun (an empty body, or JSON without the key, and no dry_run
// query) is a dry run, so a caller that forgets the field never wipes units.
func (s *dockerEngine) handleCachePrune(w http.ResponseWriter, r *http.Request) error {
	var req cachePruneRequest
	explicit := false
	if r.Body != nil && r.ContentLength != 0 {
		b, err := readBody(w, r)
		if err != nil {
			return err
		}
		if len(strings.TrimSpace(string(b))) > 0 {
			if err := json.Unmarshal(b, &req); err != nil {
				return fail(400, "invalid cache prune request JSON")
			}
			var named struct {
				DryRun *bool `json:"dryRun"`
			}
			if err := json.Unmarshal(b, &named); err == nil && named.DryRun != nil {
				explicit = true
			}
		}
	}
	q := r.URL.Query()
	if q.Has("dry_run") {
		explicit = true
		req.DryRun = truth(q.Get("dry_run"))
	}
	if !explicit {
		req.DryRun = true
	}
	if v := q.Get("scope"); v != "" && req.Scope == "" {
		req.Scope = v
	}
	if v := q.Get("tool"); v != "" && req.Tool == "" {
		req.Tool = v
	}
	if v := q.Get("older_than_secs"); v != "" && req.OlderThanSecs == 0 {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return fail(400, "invalid older_than_secs")
		}
		req.OlderThanSecs = n
	}
	if v := q.Get("max_bytes"); v != "" && req.MaxBytes == 0 {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return fail(400, "invalid max_bytes")
		}
		req.MaxBytes = n
	}
	if v := q.Get("partial"); v != "" && req.PartialGoBuild == nil {
		b := truth(v)
		req.PartialGoBuild = &b
	}
	if req.Scope != "" && !scopeName.MatchString(req.Scope) {
		return fail(400, "invalid cache scope")
	}
	if req.Tool != "" {
		if _, ok := expandCacheTool(req.Tool); !ok {
			return fail(400, fmt.Sprintf("unknown cache tool %q", req.Tool))
		}
	}
	res, err := s.pruneCaches(r.Context(), req, cachePruneMaintenanceWait)
	if err != nil {
		return err
	}
	writeJSON(w, 200, res)
	return nil
}

// evictPartialGoBuild performs safe, mtime-ordered partial eviction inside a
// Go build-cache store (`00..ff` shard files), skipping any file newer than
// safetyCutoff so hot/active compile objects are never removed.
//
// The scan only reads and runs without locks. The removals run in batches of
// at most janitorBatchHold, each under LOCK_EX|LOCK_NB of the unit and its
// guards with the dirty marks checked again, and the janitor lets go for
// janitorBatchYield between batches. A container start waiting for the unit
// (a shared pin retries for 100 ms; an alias volume fails its start without
// its hold) gets it between batches, and the trim then stops at the
// first batch it cannot lock or finds marked: it never removes a file while a
// writer holds the store or the fence has it marked. It also stops before a
// batch once ctx has ended (the requester went away or the engine stops).
func evictPartialGoBuild(ctx context.Context, scope string, guards []string, dir string, targetFree uint64, safetyCutoff time.Time, dryRun bool) (freedBytes, freedFiles uint64) {
	type shardFile struct {
		path  string
		mtime int64
		bytes uint64
	}
	var candidates []shardFile
	for b := 0; b < 256; b++ {
		bdir := filepath.Join(dir, fmt.Sprintf("%02x", b))
		if !realDir(bdir) {
			continue // never follow a shard a container replaced with a symlink
		}
		entries, err := os.ReadDir(bdir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if !safetyCutoff.IsZero() && info.ModTime().After(safetyCutoff) {
				continue
			}
			var sz uint64
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Blocks > 0 {
				sz = uint64(st.Blocks) * 512
			} else if info.Size() > 0 {
				sz = uint64(info.Size())
			}
			candidates = append(candidates, shardFile{
				path:  filepath.Join(bdir, e.Name()),
				mtime: info.ModTime().UnixNano(),
				bytes: sz,
			})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].mtime != candidates[j].mtime {
			return candidates[i].mtime < candidates[j].mtime
		}
		return candidates[i].path < candidates[j].path
	})
	done := func() bool {
		return (targetFree > 0 && freedBytes >= targetFree) || freedFiles >= janitorMaxPartialFilesPerSweep
	}
	if dryRun {
		for _, c := range candidates {
			if done() {
				break
			}
			freedBytes += c.bytes
			freedFiles++
		}
		return freedBytes, freedFiles
	}
	next := 0
	for next < len(candidates) && !done() && ctx.Err() == nil {
		locks, err := lockCacheUnits(scope, guards)
		if err != nil {
			break // a writer holds the store now
		}
		if _, dirty := markedGuard(scope, guards); dirty {
			closeMounts(locks)
			break
		}
		deadline := time.Now().Add(janitorBatchHold)
		for next < len(candidates) && !done() && time.Now().Before(deadline) {
			c := candidates[next]
			next++
			// Go refreshes the mtime of an entry it reuses: one used since
			// the scan is hot again. The shard is checked again under the
			// locks, where no container can change the store.
			info, err := os.Lstat(c.path)
			if err != nil || !info.Mode().IsRegular() || (!safetyCutoff.IsZero() && info.ModTime().After(safetyCutoff)) || !realDir(filepath.Dir(c.path)) {
				continue
			}
			if err := os.Remove(c.path); err != nil {
				continue
			}
			freedBytes += c.bytes
			freedFiles++
		}
		closeMounts(locks)
		if next < len(candidates) && !done() {
			time.Sleep(janitorBatchYield)
		}
	}
	return freedBytes, freedFiles
}

// realDir reports whether p itself (not a symlink's target) is a directory.
func realDir(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.IsDir()
}

// evictWholeUnit moves a cache unit into .trash and deletes its .used stamp.
// The caller holds LOCK_EX|LOCK_NB of the unit and its guards and has found
// none of them marked dirty. It returns the name under .trash, which the
// caller removes after dropping the unit locks and the maintenance lock
// (nothing can reach it any more), so a start waiting for the unit gets a
// fresh store at once.
func evictWholeUnit(scope, kind string, uid *uint32, unit string) (string, error) {
	l, err := openCacheLayout()
	if err != nil {
		return "", err
	}
	defer l.Close()

	scopeDir, err := openDirNoFollow(int(l.scopes.Fd()), scope, filepath.Join(l.scopes.Name(), scope))
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return "", nil
		}
		return "", err
	}
	defer scopeDir.Close()

	var parent *os.File
	var targetName string
	if uid == nil {
		parent = scopeDir
		targetName = kind
	} else {
		kindDir, err := openDirNoFollow(int(scopeDir.Fd()), kind, filepath.Join(scopeDir.Name(), kind))
		if err != nil {
			if errors.Is(err, unix.ENOENT) {
				return "", nil
			}
			return "", err
		}
		defer kindDir.Close()
		parent = kindDir
		targetName = "u" + strconv.FormatUint(uint64(*uid), 10)
	}

	trashed := trashName(scope + "-" + unit)
	if err := unix.Renameat(int(parent.Fd()), targetName, int(l.trash.Fd()), trashed); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			return "", err
		}
		trashed = ""
	}
	if uid != nil {
		// Drop the now-empty partition parent directory (e.g. scopes/<scope>/pip)
		// non-recursively so empty scopes don't linger with hollow kind subdirs.
		_ = unix.Unlinkat(int(scopeDir.Fd()), kind, unix.AT_REMOVEDIR)
	}
	_ = os.Remove(filepath.Join(cacheRoot, ".meta", scope, unit+".used"))
	return trashed, nil
}

// pruneCaches runs one prune pass. It waits for the maintenance lock until ctx
// ends, and for at most maintWait when that is positive (then it answers 503).
// Once it has the lock it stops before the next unit, or the next trim batch,
// as soon as ctx ends: a requester that gave up never has a store evicted on
// its behalf afterwards.
//
// A pass with no budget, age or free-space target (a prune of a scope or a
// tool) evicts every unit it names, least recently used first. Otherwise:
//
//  1. units unused for longer than olderThanSecs go, least recently used
//     first (age);
//  2. when the pass must free space (the stores over maxBytes, or the
//     janitor's free-space target for the cache disk), the scopes over their
//     share (cacheScopeShare) give it up first, each down to its share
//     (quota);
//  3. then any scope's units (budget, or pressure), unless a scope is still
//     over its share: its excess is held (a running container, a crash-fence
//     mark, entries too recent to trim), and the scopes within their share
//     keep their stores while it is (reported in Held, as ProtectedBytes).
//
// Under pressure (the cache disk under its reserve, or a free-space target)
// steps 2 and 3 take the units that free the most for how long ago they were
// used first (cacheEvictionScore), and skip units that hold no bytes;
// otherwise least recently used first. A unit in use or marked dirty is never
// touched, and a Go build cache is trimmed oldest entries first rather than
// evicted whole, except for its age. At most maxUnits units that hold bytes
// are evicted or trimmed; empty units do not count.
func (s *dockerEngine) pruneCaches(ctx context.Context, req cachePruneRequest, maintWait time.Duration) (cachePruneResult, error) {
	now := time.Now()
	reason := req.Reason
	if reason == "" {
		reason = "manual"
	}
	safetySecs := req.SafetyCutoffSecs
	if safetySecs <= 0 {
		safetySecs = defaultPartialSafetyCutoffSecs
	}
	maxUnits := req.MaxUnits
	if maxUnits <= 0 {
		maxUnits = janitorMaxUnitsPerSweep
	}
	var allowedKinds []string
	if req.Tool != "" {
		var ok bool
		allowedKinds, ok = expandCacheTool(req.Tool)
		if !ok {
			return cachePruneResult{}, fail(400, fmt.Sprintf("unknown cache tool %q", req.Tool))
		}
	}

	if why := cacheDiskUnavailable(); why != "" {
		return cachePruneResult{}, fail(http.StatusServiceUnavailable, "no shared caches this boot: "+why)
	}
	// One prune or janitor pass at a time, and never while the crash fence's
	// startup recovery runs; taken before any unit lock (lock order in
	// caches_dirty_linux.go).
	lockCtx := ctx
	if maintWait > 0 {
		var cancel context.CancelFunc
		lockCtx, cancel = context.WithTimeout(ctx, maintWait)
		defer cancel()
	}
	maint, err := lockCacheMaintenance(lockCtx)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return cachePruneResult{}, fail(http.StatusServiceUnavailable, "a cache janitor or prune pass is running; try again shortly")
		}
		return cachePruneResult{}, err
	}
	// Evicted stores are out of every scope once renamed into .trash, so they
	// are emptied after the maintenance lock is released: a waiting prune
	// does not also wait for a multi-gigabyte removal. The pass returns once
	// they are gone, so the disk's free space then counts them.
	var trashed []string
	defer func() {
		if maint != nil {
			maint.Close()
		}
		for _, name := range trashed {
			if err := os.RemoveAll(filepath.Join(cacheRoot, ".trash", name)); err != nil {
				log.Printf("cache prune: empty trash %s: %v", name, err)
			}
		}
	}()

	pol := s.cachePolicy.get()
	snap := s.inspectCaches(true)
	res := cachePruneResult{
		DryRun:      req.DryRun,
		Reason:      reason,
		BeforeBytes: snap.Totals.TotalBytes,
		AfterBytes:  snap.Totals.TotalBytes,
		Actions:     []cachePruneAction{},
	}

	// Select eligible units by scope/tool filter
	var eligible []cacheUnitUsage
	for _, u := range snap.Units {
		if req.Scope != "" && u.Scope != req.Scope {
			continue
		}
		if len(allowedKinds) > 0 && !slices.Contains(allowedKinds, u.Kind) {
			continue
		}
		eligible = append(eligible, u)
	}
	// Least recently used first.
	lru := slices.Clone(eligible)
	sort.Slice(lru, func(i, j int) bool { return lruBefore(lru[i], lru[j]) })

	budgetMode := req.MaxBytes > 0
	ageMode := req.OlderThanSecs > 0
	explicitWipe := !budgetMode && !ageMode && req.freeBytes == 0
	partialGoBuild := budgetMode || req.freeBytes > 0
	if req.PartialGoBuild != nil {
		partialGoBuild = *req.PartialGoBuild
	}
	ageCutoff := now.Add(-time.Duration(req.OlderThanSecs) * time.Second).Unix()
	safetyCutoff := now.Add(-time.Duration(safetySecs) * time.Second)

	diskTotal, diskFree, diskOK := cacheDiskSpace()
	pressure := !explicitWipe && (req.freeBytes > 0 || diskOK && diskFree < cacheDiskReserve(pol, diskTotal))
	res.Pressure = pressure
	var need uint64
	if budgetMode && snap.Totals.TotalBytes > req.MaxBytes {
		need = snap.Totals.TotalBytes - req.MaxBytes
	}
	need = max(need, req.freeBytes)
	res.NeedBytes = need
	var share uint64
	if !explicitWipe && need > 0 {
		share = cacheScopeShare(pol, diskTotal)
		res.ScopeShareBytes = share
	}
	why := func(r string) string {
		if !req.janitor {
			return evictReasonPrune
		}
		return r
	}
	needReason := evictReasonBudget
	if pressure {
		needReason = evictReasonPressure
	}

	// What each scope holds (all its units, eligible or not), and the scopes
	// a running container uses now.
	scopeBytes := map[string]uint64{}
	active := map[string]bool{}
	for _, u := range snap.Units {
		scopeBytes[u.Scope] += u.Bytes
		if u.InUse {
			active[u.Scope] = true
		}
	}
	order := lru
	if pressure {
		order = slices.Clone(eligible)
		score := func(u cacheUnitUsage) float64 { return cacheEvictionScore(u, now, active[u.Scope]) }
		sort.SliceStable(order, func(i, j int) bool {
			a, b := score(order[i]), score(order[j])
			if a != b {
				return a > b
			}
			return lruBefore(order[i], order[j])
		})
	}

	held := map[string]*cacheHold{}
	hold := func(scope string) *cacheHold {
		h := held[scope]
		if h == nil {
			h = &cacheHold{Scope: scope}
			held[scope] = h
		}
		return h
	}
	tried := map[string]bool{}
	remaining := snap.Totals.TotalBytes
	var freed uint64 // toward need
	var counted int  // units holding bytes evicted or trimmed
	stop := false

	// evict takes one unit: whole, or, for a Go build cache under a
	// budget or free-space target, its oldest entries up to trim bytes. It
	// returns the bytes it freed.
	evict := func(u cacheUnitUsage, reason string, whole bool, trim uint64) uint64 {
		key := u.Scope + "/" + u.Unit
		if tried[key] || stop {
			return 0
		}
		if ctx.Err() != nil {
			stop = true
			return 0
		}
		if u.Bytes > 0 && counted >= maxUnits {
			res.CapReached, stop = true, true
			return 0
		}
		tried[key] = true
		// Rule 1: Never evict in-flight. Acquire non-blocking LOCK_EX before
		// touching, on the unit and on every lock whose holder could write
		// into its directory (a legacy alias volume's kind-wide pin covers
		// each partition of the kind).
		guards := cacheUnitGuards(u.Scope, u.Unit)
		locks, err := lockCacheUnits(u.Scope, guards)
		if err != nil {
			if errors.Is(err, unix.EWOULDBLOCK) {
				res.SkippedInUse++
				res.Actions = append(res.Actions, cachePruneAction{Scope: u.Scope, Unit: u.Unit, Action: "skipped-in-use", Bytes: u.Bytes})
				h := hold(u.Scope)
				h.InUseBytes += u.Bytes
				h.Units = append(h.Units, u.Unit)
			}
			return 0
		}
		// Rule 1b: Never a unit the crash fence still has marked dirty (the
		// unit's own mark or a guard's): it is the fence's to clear after a
		// sync or to discard after a crash. A mark is only made by a holder of
		// one of these locks, so none can appear while they are held here.
		if marks := markedGuards(u.Scope, guards); len(marks) > 0 {
			closeMounts(locks)
			// These locks were free, so every writer of a mark is gone. One
			// killed before its release, or a scheduler job whose single
			// clear attempt failed, left its mark with nobody queued to
			// clear it, and the unit would stay skipped-dirty all boot. Queue
			// this boot's marks for the fence's syncer, which clears a mark
			// only after a sync and only while no writer holds the unit. A
			// mark from an earlier boot is the next start's recovery's.
			if !req.DryRun {
				for _, m := range marks {
					if markOfThisBoot(u.Scope, m) {
						cacheDirty.release(u.Scope, m)
					}
				}
			}
			res.SkippedDirty++
			res.Actions = append(res.Actions, cachePruneAction{Scope: u.Scope, Unit: u.Unit, Action: "skipped-dirty", Bytes: u.Bytes})
			h := hold(u.Scope)
			h.DirtyBytes += u.Bytes
			h.Units = append(h.Units, u.Unit)
			return 0
		}
		if cachePruneHook != nil {
			cachePruneHook(u.Scope, u.Unit)
		}

		// Rule 5: Partial mtime-ordered eviction for Go build cache under budget
		// pressure avoids all-or-nothing cold rebuilds. It re-takes the locks
		// for each batch of removals (evictPartialGoBuild).
		if u.Kind == "gobuild" && partialGoBuild && !whole {
			closeMounts(locks)
			fb, ff := evictPartialGoBuild(ctx, u.Scope, guards, filepath.Join(cacheRoot, u.Path), trim, safetyCutoff, req.DryRun)
			if ff == 0 {
				return 0
			}
			counted++
			res.FreedBytes += fb
			res.FreedFiles += ff
			act := "partial-evicted"
			if req.DryRun {
				act = "would-partial-evict"
			} else {
				s.metrics.cache.recordEvicted(cacheEvictionRecord{Unix: now.Unix(), Scope: u.Scope, Unit: u.Unit, Bytes: fb, Files: ff, Reason: reason, Partial: true})
			}
			res.Actions = append(res.Actions, cachePruneAction{Scope: u.Scope, Unit: u.Unit, Action: act, Files: ff, Bytes: fb, Reason: reason})
			return fb
		}

		act := "would-evict"
		if req.DryRun {
			closeMounts(locks)
		} else {
			trash, evictErr := evictWholeUnit(u.Scope, u.Kind, u.UID, u.Unit)
			closeMounts(locks)
			if trash != "" {
				// Out of every scope now: removed once this pass has released
				// the unit and the maintenance lock, so a start waiting for the
				// unit creates a fresh store at once.
				trashed = append(trashed, trash)
			}
			if evictErr != nil {
				log.Printf("cache prune %s/%s: %v", u.Scope, u.Unit, evictErr)
				return 0
			}
			act = "evicted"
			s.metrics.cache.recordEvicted(cacheEvictionRecord{Unix: now.Unix(), Scope: u.Scope, Unit: u.Unit, Bytes: u.Bytes, Files: u.Files, Reason: reason})
		}
		if u.Bytes > 0 {
			counted++
		}
		res.FreedBytes += u.Bytes
		res.FreedFiles += u.Files
		res.EvictedUnits++
		res.Actions = append(res.Actions, cachePruneAction{Scope: u.Scope, Unit: u.Unit, Action: act, Files: u.Files, Bytes: u.Bytes, Reason: reason})
		return u.Bytes
	}
	took := func(u cacheUnitUsage, fb uint64) {
		scopeBytes[u.Scope] -= min(scopeBytes[u.Scope], fb)
		remaining -= min(remaining, fb)
		freed += fb
	}

	if explicitWipe {
		for _, u := range lru {
			if stop {
				break
			}
			took(u, evict(u, evictReasonPrune, true, 0))
		}
	} else {
		// 1. Age: whole units, least recently used first.
		if ageMode {
			for _, u := range lru {
				if stop {
					break
				}
				if u.LastUsedUnix > 0 && u.LastUsedUnix < ageCutoff {
					took(u, evict(u, why(evictReasonAge), true, 0))
				}
			}
		}
		// 2. Quota: the scopes over their share, each down to it.
		if share > 0 {
			for _, u := range order {
				if stop || freed >= need {
					break
				}
				if u.Bytes == 0 || scopeBytes[u.Scope] <= share {
					continue
				}
				took(u, evict(u, why(evictReasonQuota), false, min(need-freed, scopeBytes[u.Scope]-share)))
			}
		}
		// 3. Any scope, unless one is still over its share.
		over := false
		for _, b := range scopeBytes {
			over = over || share > 0 && b > share
		}
		for _, u := range order {
			if stop || freed >= need {
				break
			}
			if over && scopeBytes[u.Scope] <= share {
				if key := u.Scope + "/" + u.Unit; !tried[key] && u.Bytes > 0 {
					tried[key] = true
					hold(u.Scope).ProtectedBytes += u.Bytes
				}
				continue
			}
			if pressure && u.Bytes == 0 {
				continue // frees nothing
			}
			took(u, evict(u, why(needReason), false, need-freed))
		}
	}

	res.AfterBytes = remaining
	if need > freed {
		res.ShortBytes = need - freed
		for scope, b := range scopeBytes {
			if share > 0 && b > share {
				hold(scope).OverShareBytes = b - share
			}
		}
		for _, h := range held {
			res.Held = append(res.Held, *h)
		}
		sort.Slice(res.Held, func(i, j int) bool {
			a, b := res.Held[i], res.Held[j]
			if x, y := a.InUseBytes+a.DirtyBytes+a.OverShareBytes, b.InUseBytes+b.DirtyBytes+b.OverShareBytes; x != y {
				return x > y
			}
			return a.Scope < b.Scope
		})
	}
	if !req.DryRun && (res.FreedBytes > 0 || res.EvictedUnits > 0 || res.FreedFiles > 0) {
		s.metrics.cache.recordEviction(res.EvictedUnits, res.FreedFiles, res.FreedBytes, reason)
	}
	if !req.DryRun && res.SkippedDirty > 0 {
		s.metrics.cache.recordSkippedDirty(res.SkippedDirty)
	}
	if !req.DryRun && req.janitor {
		pruneEmptyCacheScopes(snap.Units, time.Now(), emptyScopeRetention)
	} else if !req.DryRun && explicitWipe && req.Scope != "" && res.SkippedInUse == 0 && res.SkippedDirty == 0 {
		// An explicit whole-scope prune that left no live or dirty units should
		// not leave a hollow scope directory behind in `micropod cache status`.
		removeScopeDirIfEmpty(req.Scope)
	}
	return res, nil
}

const (
	emptyScopeRetention  = 24 * time.Hour
	hollowScopeRetention = 5 * time.Minute
)

// removeScopeDirIfEmpty removes an empty scope directory (and any hollow
// partitioned-tool parent directories like pip/ or yarn/ left inside it) using
// non-recursive os.Remove. Never removes "global" or "default".
func removeScopeDirIfEmpty(name string) bool {
	if name == "" || name == "global" || name == "default" || strings.HasPrefix(name, ".") {
		return false
	}
	dirPath := filepath.Join(cacheRoot, "scopes", name)
	children, err := os.ReadDir(dirPath)
	if err != nil {
		return false
	}
	for _, child := range children {
		if !child.IsDir() {
			continue
		}
		if t := cacheToolByKind(child.Name()); t != nil && t.Partition {
			_ = os.Remove(filepath.Join(dirPath, child.Name()))
		}
	}
	children, err = os.ReadDir(dirPath)
	if err != nil || len(children) > 0 {
		return false
	}
	if err := os.Remove(dirPath); err == nil {
		_ = os.Remove(filepath.Join(cacheRoot, ".meta", name))
		return true
	}
	return false
}

// pruneEmptyCacheScopes removes idle zero-byte/zero-file unit directories and
// empty scope directories under <cacheRoot>/scopes (and matching empty
// <cacheRoot>/.meta/<scope> files/dirs) older than grace. Every removal uses
// non-blocking unit locks and non-recursive os.Remove, so concurrent writers
// creating files safely win with EWOULDBLOCK or ENOTEMPTY. Never removes the
// "global" or "default" scope directories.
func pruneEmptyCacheScopes(units []cacheUnitUsage, now time.Time, grace time.Duration) int {
	reapedUnitScopes := map[string]bool{}
	removed := 0
	for _, u := range units {
		if u.InUse || u.Dirty || u.Bytes > 0 || u.Files > 0 || u.Scope == "" || u.Scope == "global" {
			continue
		}
		storeDir := filepath.Join(cacheRoot, u.Path)
		lastUsed := u.LastUsedUnix
		if lastUsed == 0 {
			st, err := os.Stat(storeDir)
			if err != nil {
				continue
			}
			lastUsed = st.ModTime().Unix()
		}
		if now.Sub(time.Unix(lastUsed, 0)) < grace {
			continue
		}
		guards := cacheUnitGuards(u.Scope, u.Unit)
		locks, err := lockCacheUnits(u.Scope, guards)
		if err != nil {
			continue
		}
		if len(markedGuards(u.Scope, guards)) == 0 {
			if err := os.Remove(storeDir); err == nil {
				removed++
				reapedUnitScopes[u.Scope] = true
				if u.UID != nil {
					_ = os.Remove(filepath.Dir(storeDir))
				}
				_ = os.Remove(filepath.Join(cacheRoot, ".meta", u.Scope, u.Unit+".used"))
			}
		}
		closeMounts(locks)
	}

	scopesDir := filepath.Join(cacheRoot, "scopes")
	entries, err := os.ReadDir(scopesDir)
	if err != nil {
		return removed
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == "" || name == "global" || name == "default" || strings.HasPrefix(name, ".") {
			continue
		}
		if !reapedUnitScopes[name] {
			info, err := entry.Info()
			if err != nil || now.Sub(info.ModTime()) < min(grace, hollowScopeRetention) {
				continue
			}
		}
		if removeScopeDirIfEmpty(name) {
			removed++
		}
	}
	return removed
}

// lruBefore orders units least recently used first.
func lruBefore(a, b cacheUnitUsage) bool {
	if a.LastUsedUnix != b.LastUsedUnix {
		return a.LastUsedUnix < b.LastUsedUnix
	}
	if a.Scope != b.Scope {
		return a.Scope < b.Scope
	}
	return a.Unit < b.Unit
}

// cacheScoreRecencyFloor is the age a unit used just now counts as in
// cacheEvictionScore, so its bytes still weigh against an old unit's.
const cacheScoreRecencyFloor = 10 * time.Minute

// cacheEvictionScore is how much a unit is worth evicting under pressure: the
// bytes it frees times how long ago it was last used (plus
// cacheScoreRecencyFloor). A unit of a scope a running container uses counts
// as used now: that project is at work. So a 28 GiB store written a minute ago
// goes before a 400 MiB one unused for an hour, and a 400 MiB one unused for a
// day before a 2 GiB one used an hour ago.
func cacheEvictionScore(u cacheUnitUsage, now time.Time, scopeActive bool) float64 {
	age := now.Sub(time.Unix(u.LastUsedUnix, 0))
	if u.LastUsedUnix <= 0 {
		age = 365 * 24 * time.Hour
	}
	if age < 0 || scopeActive {
		age = 0
	}
	return float64(u.Bytes) * (age + cacheScoreRecencyFloor).Seconds()
}

// cachePruneHook, when set (tests), runs in a prune pass while it holds the
// maintenance lock and a unit's locks and has found the unit clean, just
// before it evicts or trims it.
var cachePruneHook func(scope, unit string)

// The engine's startup trash sweep is the crash fence's emptyCacheTrash
// (caches_dirty_linux.go), which runs after recovery has moved its discards
// there.
