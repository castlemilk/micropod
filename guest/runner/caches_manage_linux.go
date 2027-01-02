package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// Bound every round of an automated janitor pass so a misreading disk or
	// clock skew can never wipe the cache in one round; a pass goes on round
	// after round to its target within its time budget
	// (eviction.passBudgetSeconds).
	janitorMaxUnitsPerSweep        = 50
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
	// ColdBytes is what of a live-trimmable store nobody used within the
	// live-trim idle age (with stats): what a live trim could take from it
	// while it is in use.
	ColdBytes uint64 `json:"coldBytes,omitempty"`
	// ViewUpperBytes is what the views of the unit hold in their uppers on
	// the cache disk (with stats): trusted writers' new entries over the
	// sealed store, which reach the store only when each container exits.
	// It is not in Bytes, and no pass can free it (pinned as view-upper).
	ViewUpperBytes uint64 `json:"viewUpperBytes,omitempty"`
	viewUppers     []viewUpper
	// CapBytes is the most the unit may hold (cacheUnitCap; 0: no cap) and
	// OverCapBytes what it holds above that.
	CapBytes     uint64 `json:"capBytes,omitempty"`
	OverCapBytes uint64 `json:"overCapBytes,omitempty"`
	// Protected: the policy keeps the unit's scope from every eviction.
	Protected bool `json:"protected,omitempty"`
	// LiveTrim: the unit's kind may lose cold entries while in use under
	// this policy (cacheLiveTrimRules, eviction.liveTrim).
	LiveTrim bool `json:"liveTrim,omitempty"`
	InUse    bool `json:"inUse"`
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
	// ViewUpperBytes: the units' ViewUpperBytes, beside TotalBytes.
	ViewUpperBytes uint64 `json:"viewUpperBytes,omitempty"`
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
	// Pressure is the cache disk's state by the policy's thresholds, what a
	// pass could free now and what is pinned (caches_pressure_linux.go).
	// Absent without the cache disk.
	Pressure *cachePressure `json:"pressure,omitempty"`
	// Janitor is the janitor's schedule, its last passes and when it runs
	// next.
	Janitor cacheJanitorState `json:"janitor"`
	// Features names what the cache routes can do beyond the first
	// release's (cacheFeatures); LiveTrim is the policy's live-trim setting,
	// "on" or "off" (the default).
	Features []string `json:"features"`
	LiveTrim string   `json:"liveTrim"`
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
	cacheMaintenanceGen.Add(1)
	return f, nil
}

// cacheMaintenanceGen counts the times this process took the maintenance
// lock: a measurement made before taking it is still the stores' (no pass
// evicted anything since) when the count moved by exactly its own taking.
var cacheMaintenanceGen atomic.Uint64

// cacheWalks counts the measurement walks of every store (inspectCaches
// with stats); afterEarlyWalk runs between a janitor's early walk and its
// taking the maintenance lock (tests replace them).
var (
	cacheWalks     atomic.Uint64
	afterEarlyWalk = func() {}
)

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
	diskBytes, logicalBytes, files, lastWritten, _ = walkDirUsageCold(dir, time.Time{}, nil)
	return
}

func isGoShardedCacheKind(kind string) bool {
	return kind == "gobuild" || kind == "golangcilint"
}

var (
	goActionSuffix = []byte("-a")
	goDataSuffix   = []byte("-d")
)

// walkDirUsageCold is walkDirUsage that also sums, when cutoff is set, the
// bytes of the Go build-cache entries (<shard>/<hex>-a|-d) not used since
// cutoff, as a live trim counts them (liveTrimGoBuild): an entry viewed
// reports as copied up by a view of the store is not counted, since a live
// trim leaves it.
//
// Uses dirfd-relative openat + getdents64 + raw newfstatat with pooled buffers
// so cache scans avoid O(N log N) sorting, []string/DirEntry/FileInfo heap
// allocations, and full-path kernel dentry walks.
func walkDirUsageCold(dir string, cutoff time.Time, viewed func(shard, name string) bool) (diskBytes, logicalBytes, files uint64, lastWritten int64, cold uint64) {
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	rootFD, err := unix.Open(dir, dirFlags, 0)
	if err != nil {
		return 0, 0, 0, 0, 0
	}
	hasCutoff := !cutoff.IsZero()
	var cutoffSec, cutoffNsec int64
	if hasCutoff {
		cutoffSec = cutoff.Unix()
		cutoffNsec = int64(cutoff.Nanosecond())
	}
	beforeCutoff := func(st *unix.Stat_t) bool {
		return st.Mtim.Sec < cutoffSec || (st.Mtim.Sec == cutoffSec && st.Mtim.Nsec < cutoffNsec)
	}
	var bufs dirBufStack
	defer bufs.release()

	type overflowDir struct {
		path      string
		treeDepth int
		shard     string
		underCold bool
	}
	var (
		overflow []overflowDir
		segs     [maxDirWalkFDDepth][]byte
		baseDir  = dir
	)
	var walkRec func(fd int, fdDepth, treeDepth int, shard string, underCold bool)
	walkRec = func(fd int, fdDepth, treeDepth int, shard string, underCold bool) {
		defer unix.Close(fd)
		var st unix.Stat_t
		buf := bufs.at(fdDepth)
		forEachDirent(fd, buf, func(name, nameNul []byte, dType uint8) {
			if dType == unix.DT_LNK {
				return
			}
			if fstatatRaw(fd, nameNul, &st, unix.AT_SYMLINK_NOFOLLOW) != 0 {
				return
			}
			typ := st.Mode & unix.S_IFMT
			if typ == unix.S_IFLNK {
				return
			}
			if typ == unix.S_IFDIR {
				if st.Mtim.Sec > lastWritten {
					lastWritten = st.Mtim.Sec
				}
				childShard := shard
				if treeDepth == 0 {
					childShard = string(name)
				}
				childCold := underCold
				if hasCutoff && !childCold && treeDepth == 1 && len(shard) == 2 &&
					(bytes.HasSuffix(name, goActionSuffix) || bytes.HasSuffix(name, goDataSuffix)) &&
					beforeCutoff(&st) && (viewed == nil || !viewed(shard, string(name))) {
					childCold = true
				}
				if fdDepth+1 < maxDirWalkFDDepth {
					cfd, errno := openatRaw(fd, nameNul, dirFlags)
					if errno == 0 {
						segs[fdDepth] = name
						walkRec(cfd, fdDepth+1, treeDepth+1, childShard, childCold)
						return
					}
					if errno != unix.EMFILE && errno != unix.ENFILE {
						return
					}
				}
				overflow = append(overflow, overflowDir{
					path:      joinPathSegs(baseDir, segs[:fdDepth], name),
					treeDepth: treeDepth + 1,
					shard:     childShard,
					underCold: childCold,
				})
				return
			}
			if st.Mtim.Sec > lastWritten {
				lastWritten = st.Mtim.Sec
			}
			files++
			if st.Size > 0 {
				logicalBytes += uint64(st.Size)
			}
			var size uint64
			if st.Blocks > 0 {
				size = uint64(st.Blocks) * 512
			} else if st.Size > 0 {
				size = uint64(st.Size)
			}
			diskBytes += size
			if hasCutoff {
				if underCold {
					cold += size
				} else if treeDepth == 1 && len(shard) == 2 &&
					(bytes.HasSuffix(name, goActionSuffix) || bytes.HasSuffix(name, goDataSuffix)) &&
					beforeCutoff(&st) && (viewed == nil || !viewed(shard, string(name))) {
					cold += size
				}
			}
		})
	}
	walkRec(rootFD, 0, 0, "", false)
	for len(overflow) > 0 {
		last := len(overflow) - 1
		item := overflow[last]
		overflow = overflow[:last]
		cfd, cerr := unix.Open(item.path, dirFlags, 0)
		if cerr != nil {
			continue
		}
		baseDir = item.path
		walkRec(cfd, 0, item.treeDepth, item.shard, item.underCold)
	}
	return diskBytes, logicalBytes, files, lastWritten, cold
}

// unitLastUsed is when a container last attached to or let go of a unit (its
// .used stamp, touched at both), else when its store last changed.
func unitLastUsed(scope, unit string) int64 {
	if st, err := os.Stat(filepath.Join(cacheRoot, ".meta", scope, unit+".used")); err == nil {
		return st.ModTime().Unix()
	}
	kind, uid, ok := parseCacheUnit(unit)
	if !ok {
		return 0
	}
	if st, err := os.Stat(filepath.Join(cacheRoot, "scopes", scope, cacheStoreSub(kind, uid))); err == nil {
		return st.ModTime().Unix()
	}
	return 0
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
			lastUsed := unitLastUsed(scope, unit)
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

type cacheInspectCall struct {
	done chan struct{}
	snap cacheInspection
}

const (
	cacheInspectStatsTTL      = 5 * time.Second
	cacheInspectStatsStaleTTL = 2 * time.Minute
	cacheIdleUnitStatTTL      = 5 * time.Minute
	cacheUnitStatMaxEntries   = 1024
	cacheInspectHTTPWorkers   = 4
)

type cacheUnitStatEntry struct {
	gen          uint64
	dirDev       uint64
	dirIno       uint64
	dirMtimSec   int64
	dirMtimNsec  int64
	usedExists   bool
	usedMtimSec  int64
	usedMtimNsec int64
	bytes        uint64
	logicalBytes uint64
	files        uint64
	lastWritten  int64
	measuredAt   time.Time
}

// idleCacheUnitStats memoizes usage walks of clean, idle, non-live-trim cache
// units for periodic HTTP GET /micropod/caches?stats=1 polling. Entries are
// validated against both the unit root directory stat and its .used stamp
// mtime, deleted on touchUsed(scope, unit), and globally invalidated by
// invalidateCacheInspect() (prune/trim/dedupe). Direct inspectCaches(true)
// callers (janitor, prune, tests) always walk freshly and refresh the cache.
var (
	idleCacheUnitGen   atomic.Uint64
	idleCacheUnitCount atomic.Int32
	idleCacheUnitStats sync.Map // filepath.Join(cacheRoot, u.Path) -> *cacheUnitStatEntry
)

func invalidateCacheUnitStat(scope, unit string) {
	kind, uid, ok := parseCacheUnit(unit)
	if !ok {
		return
	}
	key := filepath.Join(cacheRoot, "scopes", scope, cacheStoreSub(kind, uid))
	if _, loaded := idleCacheUnitStats.LoadAndDelete(key); loaded {
		idleCacheUnitCount.Add(-1)
	}
}

func statCacheUnitValidators(unitPath, usedPath string) (dirSt unix.Stat_t, usedSt unix.Stat_t, usedOK, dirOK bool) {
	if unix.Lstat(unitPath, &dirSt) != nil || (dirSt.Mode&unix.S_IFMT) != unix.S_IFDIR {
		return dirSt, usedSt, false, false
	}
	if unix.Lstat(usedPath, &usedSt) == nil {
		usedOK = true
	}
	return dirSt, usedSt, usedOK, true
}

func lookupIdleCacheUnitStat(unitPath, usedPath string, now time.Time) (bytes, logical, files uint64, lastWritten int64, ok bool) {
	v, loaded := idleCacheUnitStats.Load(unitPath)
	if !loaded {
		return 0, 0, 0, 0, false
	}
	e := v.(*cacheUnitStatEntry)
	if e.gen != idleCacheUnitGen.Load() || now.Sub(e.measuredAt) >= cacheIdleUnitStatTTL {
		return 0, 0, 0, 0, false
	}
	dirSt, usedSt, usedOK, dirOK := statCacheUnitValidators(unitPath, usedPath)
	if !dirOK || uint64(dirSt.Dev) != e.dirDev || dirSt.Ino != e.dirIno ||
		dirSt.Mtim.Sec != e.dirMtimSec || dirSt.Mtim.Nsec != e.dirMtimNsec {
		return 0, 0, 0, 0, false
	}
	if usedOK != e.usedExists || (usedOK && (usedSt.Mtim.Sec != e.usedMtimSec || usedSt.Mtim.Nsec != e.usedMtimNsec)) {
		return 0, 0, 0, 0, false
	}
	return e.bytes, e.logicalBytes, e.files, e.lastWritten, true
}

func storeIdleCacheUnitStat(unitPath, usedPath string, gen uint64, bytes, logical, files uint64, lastWritten int64, now time.Time) {
	dirSt, usedSt, usedOK, dirOK := statCacheUnitValidators(unitPath, usedPath)
	if !dirOK {
		return
	}
	if idleCacheUnitCount.Load() >= cacheUnitStatMaxEntries {
		idleCacheUnitStats.Range(func(k, _ any) bool {
			if _, loaded := idleCacheUnitStats.LoadAndDelete(k); loaded {
				idleCacheUnitCount.Add(-1)
			}
			return true
		})
	}
	entry := &cacheUnitStatEntry{
		gen:          gen,
		dirDev:       uint64(dirSt.Dev),
		dirIno:       dirSt.Ino,
		dirMtimSec:   dirSt.Mtim.Sec,
		dirMtimNsec:  dirSt.Mtim.Nsec,
		usedExists:   usedOK,
		usedMtimSec:  usedSt.Mtim.Sec,
		usedMtimNsec: usedSt.Mtim.Nsec,
		bytes:        bytes,
		logicalBytes: logical,
		files:        files,
		lastWritten:  lastWritten,
		measuredAt:   now,
	}
	if _, existed := idleCacheUnitStats.Swap(unitPath, entry); !existed {
		idleCacheUnitCount.Add(1)
	}
}

func (s *dockerEngine) invalidateCacheInspect() {
	idleCacheUnitGen.Add(1)
	s.cacheInspectFlight.mu.Lock()
	s.cacheInspectFlight.cachedAt = time.Time{}
	s.cacheInspectFlight.invalidateGen++
	s.cacheInspectFlight.mu.Unlock()
}

// inspectCachesShared coalesces concurrent HTTP GET /micropod/caches?stats=1
// walks into a single traversal and serves a short memoized snapshot with
// stale-while-revalidate (unless fresh is true or invalidated by eviction) so
// periodic UI/Prometheus scrapers do not stall for seconds walking hundreds of
// thousands of cache files. Clean idle units also reuse validated per-unit
// measurements across polls. Sequential callers and janitor passes call
// inspectCaches directly for fresh post-eviction measurements.
func (s *dockerEngine) inspectCachesShared(includeStats, fresh bool) cacheInspection {
	if !includeStats {
		return s.inspectCaches(false)
	}
	now := time.Now()
	s.cacheInspectFlight.mu.Lock()
	if !fresh && !s.cacheInspectFlight.cachedAt.IsZero() &&
		s.cacheInspectFlight.cachedRoot == cacheRoot {
		age := now.Sub(s.cacheInspectFlight.cachedAt)
		if age < cacheInspectStatsTTL {
			snap := s.cacheInspectFlight.cachedSnap
			s.cacheInspectFlight.mu.Unlock()
			return snap
		}
		if age < cacheInspectStatsStaleTTL {
			snap := s.cacheInspectFlight.cachedSnap
			if !s.cacheInspectFlight.refreshing && s.cacheInspectFlight.call == nil {
				s.cacheInspectFlight.refreshing = true
				gen := s.cacheInspectFlight.invalidateGen
				root := cacheRoot
				go func() {
					refreshed := s.inspectCachesWithOptions(true, true, true, cacheInspectHTTPWorkers)
					s.cacheInspectFlight.mu.Lock()
					s.cacheInspectFlight.refreshing = false
					if s.cacheInspectFlight.invalidateGen == gen && cacheRoot == root {
						s.cacheInspectFlight.cachedSnap = refreshed
						s.cacheInspectFlight.cachedAt = time.Now()
						s.cacheInspectFlight.cachedRoot = root
					}
					s.cacheInspectFlight.mu.Unlock()
				}()
			}
			s.cacheInspectFlight.mu.Unlock()
			return snap
		}
	}
	if c := s.cacheInspectFlight.call; c != nil {
		s.cacheInspectFlight.mu.Unlock()
		<-c.done
		return c.snap
	}
	gen := s.cacheInspectFlight.invalidateGen
	root := cacheRoot
	c := &cacheInspectCall{done: make(chan struct{})}
	s.cacheInspectFlight.call = c
	s.cacheInspectFlight.mu.Unlock()

	snap := s.inspectCachesWithOptions(true, !fresh, true, cacheInspectHTTPWorkers)
	c.snap = snap
	s.cacheInspectFlight.mu.Lock()
	s.cacheInspectFlight.call = nil
	if s.cacheInspectFlight.invalidateGen == gen && cacheRoot == root {
		s.cacheInspectFlight.cachedSnap = snap
		s.cacheInspectFlight.cachedAt = time.Now()
		s.cacheInspectFlight.cachedRoot = root
	}
	s.cacheInspectFlight.mu.Unlock()
	close(c.done)
	return snap
}

func (s *dockerEngine) inspectCaches(includeStats bool) cacheInspection {
	// Keep direct inspectCaches single-goroutine so janitor withIdleIO() keeps
	// every directory walk on its IOPRIO_CLASS_IDLE-locked OS thread.
	return s.inspectCachesWithOptions(includeStats, false, true, 1)
}

// inspectCachesForPrune measures cache units for prune/janitor passes on one
// IOPRIO_CLASS_IDLE OS thread while reusing clean idle unit stats and skipping
// the sealed-Go store walk that pruneCaches never reads.
func (s *dockerEngine) inspectCachesForPrune() cacheInspection {
	return s.inspectCachesWithOptions(true, true, false, 1)
}

func (s *dockerEngine) inspectCachesWithOptions(includeStats, useIdleUnitCache, includeSealed bool, workers int) cacheInspection {
	pol := s.cachePolicy.get()
	why := cacheDiskUnavailable()
	scopes, units := map[string][]string{}, []cacheUnitUsage(nil)
	if why == "" { // otherwise what is below the mount point is no store of this boot
		scopes, units = discoverCacheUnits()
	}
	var totals cacheTotals
	totals.ScopeCount = len(scopes)
	totals.UnitCount = len(units)
	evp := pol.eviction()
	diskTotal, diskFree, diskOK := cacheDiskSpace()
	coldCutoff := cacheClock.cutoff(evp.liveTrimIdle())
	if includeStats {
		cacheWalks.Add(1)
	}
	now := time.Now()
	gen := idleCacheUnitGen.Load()
	var toWalk []int
	for i := range units {
		u := &units[i]
		u.LiveTrim, _ = evp.liveTrimFor(u.Kind)
		u.Protected, _ = evp.protected(u.Scope)
		if !includeStats {
			continue
		}
		if useIdleUnitCache && !u.InUse && !u.Dirty && !u.LiveTrim {
			unitPath := filepath.Join(cacheRoot, u.Path)
			usedPath := filepath.Join(cacheRoot, ".meta", u.Scope, u.Unit+".used")
			if b, logB, f, lw, ok := lookupIdleCacheUnitStat(unitPath, usedPath, now); ok {
				u.Bytes, u.LogicalBytes, u.Files, u.LastWrittenUnix = b, logB, f, lw
				continue
			}
		}
		toWalk = append(toWalk, i)
	}
	measureAt := func(i int) {
		u := &units[i]
		var cutoff time.Time
		if u.LiveTrim {
			cutoff = coldCutoff
		}
		measureUnit(u, cutoff)
		if !u.InUse && !u.Dirty && !u.LiveTrim {
			unitPath := filepath.Join(cacheRoot, u.Path)
			usedPath := filepath.Join(cacheRoot, ".meta", u.Scope, u.Unit+".used")
			storeIdleCacheUnitStat(unitPath, usedPath, gen, u.Bytes, u.LogicalBytes, u.Files, u.LastWrittenUnix, time.Now())
		}
	}
	if workers <= 1 || len(toWalk) <= 1 {
		for _, i := range toWalk {
			measureAt(i)
		}
	} else {
		nWorkers := min(workers, len(toWalk))
		jobs := make(chan int, len(toWalk))
		for _, i := range toWalk {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for range nWorkers {
			wg.Go(func() {
				for i := range jobs {
					measureAt(i)
				}
			})
		}
		wg.Wait()
	}
	for i := range units {
		u := &units[i]
		if includeStats {
			totals.ViewUpperBytes += u.ViewUpperBytes
		}
		if c, _ := cacheUnitCap(pol, diskTotal, u.Kind); c > 0 {
			u.CapBytes = c
			if u.Bytes > c {
				u.OverCapBytes = u.Bytes - c
			}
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
	var pressure *cachePressure
	if why == "" {
		if includeSealed {
			r := sealedSeed.report(pol, includeStats)
			sealed = &r
		}
		if includeStats {
			s.mu.Lock()
			who := s.holderContainersLocked()
			s.mu.Unlock()
			p := computeCachePressure(pol, units, totals.TotalBytes, diskTotal, diskFree, diskOK, who)
			w := cacheWalk{at: time.Now(), used: diskTotal - min(diskTotal, diskFree)}
			for _, u := range units {
				w.overCap = w.overCap || u.OverCapBytes > 0
			}
			s.cacheMeasured.store(p, w)
			pressure = &p
		} else if p, ok := s.cacheMeasured.refresh(pol); ok {
			pressure = &p
		}
	}
	return cacheInspection{
		Features:         cacheFeatures,
		LiveTrim:         evp.liveTrimState(),
		Pressure:         pressure,
		Janitor:          s.janitorState(pol),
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
	Scope string `json:"scope,omitempty"`
	Tool  string `json:"tool,omitempty"`
	// Unit names one unit (gobuild, pip.u1000), of Scope or of every scope.
	Unit          string `json:"unit,omitempty"`
	OlderThanSecs int64  `json:"olderThanSecs,omitempty"`
	// MaxBytes is a target for the stores' total; TargetFreeBytes one for
	// the cache disk's free space. Either makes the pass free what it takes
	// to meet it, caps first, and nothing more.
	MaxBytes         uint64 `json:"maxBytes,omitempty"`
	TargetFreeBytes  uint64 `json:"targetFreeBytes,omitempty"`
	PartialGoBuild   *bool  `json:"partialGoBuild,omitempty"`
	SafetyCutoffSecs int64  `json:"safetyCutoffSecs,omitempty"`
	// Live: units in use whose kind allows it give up their cold entries
	// (caches_livetrim_linux.go). Absent: as the policy says
	// (eviction.liveTrim, on by default); true also when the policy has it
	// off; false never.
	Live *bool `json:"live,omitempty"`
	// MaxUnits bounds the units a pass evicts or trims that hold bytes; an
	// empty unit (no blocks on the disk) is dropped without counting.
	MaxUnits int    `json:"maxUnits,omitempty"`
	DryRun   bool   `json:"dryRun,omitempty"`
	Reason   string `json:"reason,omitempty"`

	// The janitor's own (caches_janitor_linux.go), never read from a
	// request: freeBytes is what the cache disk must gain to reach its
	// free-space target, lowWater what the stores are trimmed to once over
	// MaxBytes, and janitor says the evictions are the janitor's (reasons
	// age, budget, cap, pressure, quota) rather than a requester's (prune).
	freeBytes uint64
	lowWater  uint64
	janitor   bool
	// trim: the pass came by POST /micropod/caches/trim, which never wipes;
	// snap: a janitor round's measurement from the last round (one walk of
	// the stores per pass).
	trim bool
	snap *cacheInspection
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
	// The janitor's: a unit over its cap (cacheUnitCap), or a unit of a
	// scope over a cap of its own (eviction.scopes.<scope>.capBytes).
	evictReasonCap = "cap"
	// A requester's: POST /micropod/caches/prune or DELETE /micropod/caches.
	evictReasonPrune = "prune"
)

type cachePruneAction struct {
	Scope string `json:"scope"`
	Unit  string `json:"unit"`
	// Action is evicted, partial-evicted (an idle Go build cache's oldest
	// entries), live-trimmed (an in-use one's cold entries), skipped-in-use,
	// skipped-dirty or skipped-protected; a dry run's would-evict,
	// would-partial-evict and would-live-trim.
	Action string `json:"action"`
	Files  uint64 `json:"files,omitempty"`
	Bytes  uint64 `json:"bytes"`
	// Reason is why an evicted or trimmed unit went (evictReason*).
	Reason string `json:"reason,omitempty"`
	// Pin is why a skipped unit's bytes stayed (pinInUse, pinInUseRecent,
	// pinDirty, pinProtected), and Why the same in words.
	Pin string `json:"pin,omitempty"`
	Why string `json:"why,omitempty"`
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
	// LiveTrimmedBytes and LiveTrimmedFiles are what live trims took from
	// units in use (part of FreedBytes and FreedFiles); SkippedProtected
	// counts units the policy protects; Skipped sums the bytes skipped units
	// held by why (pinInUse, pinInUseRecent, pinDirty, pinProtected).
	LiveTrimmedBytes uint64                   `json:"liveTrimmedBytes,omitempty"`
	LiveTrimmedFiles uint64                   `json:"liveTrimmedFiles,omitempty"`
	SkippedProtected uint64                   `json:"skippedProtected,omitempty"`
	Skipped          map[string]evictionCount `json:"skipped,omitempty"`
	// TargetFreeBytes is the free space the pass aimed for (a requester's
	// targetFreeBytes, or the janitor's target under pressure).
	TargetFreeBytes uint64 `json:"targetFreeBytes,omitempty"`
	// StoppedBy says why the pass ended before its target when it was not
	// what Held holds: time-budget (eviction.passBudgetSeconds), canceled
	// (the requester went away) or max-units.
	StoppedBy string `json:"stoppedBy,omitempty"`
	// TargetReached: the pass ended with nothing it set out to free left
	// (ShortBytes 0); false names what held the rest (Skipped, Held) or
	// what stopped it (StoppedBy).
	TargetReached bool `json:"targetReached"`
	// after is the measurement the pass leaves (what it took subtracted).
	after *cacheInspection
}

// cacheHold is what one scope kept that a pass needed: its units in use by a
// running container, its units the crash fence has marked, what it holds over
// its share, and (a scope within its share) the stores the pass left it
// because another scope held its excess.
type cacheHold struct {
	Scope          string `json:"scope"`
	InUseBytes     uint64 `json:"inUseBytes,omitempty"`
	DirtyBytes     uint64 `json:"dirtyBytes,omitempty"`
	OverShareBytes uint64 `json:"overShareBytes,omitempty"`
	ProtectedBytes uint64 `json:"protectedBytes,omitempty"`
	// PolicyProtectedBytes: what the scope holds that the policy protects
	// from every eviction (eviction.protectedScopes).
	PolicyProtectedBytes uint64   `json:"policyProtectedBytes,omitempty"`
	Units                []string `json:"units,omitempty"` // the units in use or marked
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
	// The fields that narrow a pass are the trim route's alone, so a prune
	// means what it always meant, and an engine that predates them answers
	// a trim with an error instead of reading it as a wider prune.
	if req.Unit != "" || req.TargetFreeBytes > 0 || req.Live != nil {
		return fail(400, "unit, targetFreeBytes and live are POST /micropod/caches/trim's (a pass to a target); a prune takes scope, tool, olderThanSecs and maxBytes")
	}
	for _, k := range []string{"unit", "target_free_bytes", "targetFreeBytes", "live"} {
		if q.Has(k) {
			return fail(400, "?"+k+" is POST /micropod/caches/trim's (a pass to a target); a prune takes scope, tool, older_than_secs, max_bytes and partial")
		}
	}
	// A requester's pass runs to its target within the janitor's time
	// budget, then answers with what it freed and what it left.
	ctx, cancel := context.WithTimeout(r.Context(), s.cachePolicy.get().eviction().passBudget())
	defer cancel()
	res, err := s.pruneCaches(ctx, req, cachePruneMaintenanceWait)
	if err != nil {
		return err
	}
	writeJSON(w, 200, res)
	return nil
}

// cacheFeatures is what this engine's cache routes do beyond the first
// release's, in GET /micropod/caches and /micropod/caches/pressure: a host
// sends a request that needs one only when the engine names it, and never
// infers it from a version.
var cacheFeatures = []string{
	"cache-pressure",  // GET /micropod/caches/pressure
	"cache-trim",      // POST /micropod/caches/trim (an older engine answers it 501)
	"unit-explain",    // GET /micropod/caches/explain
	"eviction-policy", // the policy's eviction object
	"live-trim",       // the engine can live-trim in-use Go build caches (whether it does: liveTrim)
	"cache-reclaim",   // POST /micropod/caches/reclaim
	"pinned-holders",  // the pressure answer's pinned units say who holds them (holders, containers)
}

// handleCacheTrim serves POST /micropod/caches/trim: one pass to a target, as
// the janitor runs it (caps first, then least recently used), narrowed to a
// scope, a tool or a unit, and never wider: a trim names maxBytes (the
// stores' total) or targetFreeBytes (the cache disk's free space), and frees
// no more than that takes. A dry run unless the body says "dryRun": false;
// an unknown key is refused by name, never ignored. "live": false keeps the
// pass's in-use units whole; true changes nothing (only the policy turns
// live trim on).
func (s *dockerEngine) handleCacheTrim(w http.ResponseWriter, r *http.Request) error {
	b, err := readBody(w, r)
	if err != nil {
		return err
	}
	var body struct {
		Scope           string `json:"scope"`
		Tool            string `json:"tool"`
		Unit            string `json:"unit"`
		MaxBytes        uint64 `json:"maxBytes"`
		TargetFreeBytes uint64 `json:"targetFreeBytes"`
		Live            *bool  `json:"live"`
		DryRun          *bool  `json:"dryRun"`
		Reason          string `json:"reason"`
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return fail(400, "cache trim: "+err.Error()+" (keys: scope, tool, unit, maxBytes, targetFreeBytes, live, dryRun, reason)")
	}
	if body.MaxBytes == 0 && body.TargetFreeBytes == 0 {
		return fail(400, "cache trim: name a target: maxBytes (the stores' total) or targetFreeBytes (the cache disk's free space)")
	}
	if body.Scope != "" && !scopeName.MatchString(body.Scope) {
		return fail(400, "invalid cache scope")
	}
	if body.Tool != "" {
		if _, ok := expandCacheTool(body.Tool); !ok {
			return fail(400, fmt.Sprintf("unknown cache tool %q", body.Tool))
		}
	}
	if body.Unit != "" {
		if _, _, ok := parseCacheUnit(body.Unit); !ok {
			return fail(400, fmt.Sprintf("unknown cache unit %q (a kind such as gobuild, or kind.u<uid> such as pip.u1000)", body.Unit))
		}
	}
	reason := body.Reason
	if reason == "" {
		reason = "trim"
	}
	req := cachePruneRequest{
		Scope: body.Scope, Tool: body.Tool, Unit: body.Unit, MaxBytes: body.MaxBytes,
		TargetFreeBytes: body.TargetFreeBytes, Live: body.Live, DryRun: body.DryRun == nil || *body.DryRun,
		Reason: reason, trim: true,
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cachePolicy.get().eviction().passBudget())
	defer cancel()
	res, err := s.pruneCaches(ctx, req, cachePruneMaintenanceWait)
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
		shard uint8
		name  string
		mtime int64
		bytes uint64
	}
	var candidates []shardFile
	top, err := openDirNoFollowPath(dir)
	if err != nil {
		return 0, 0
	}
	defer top.Close()
	cutoffNano := int64(0)
	if !safetyCutoff.IsZero() {
		cutoffNano = safetyCutoff.UnixNano()
	}
	var shardNames [256]string
	for b := 0; b < 256; b++ {
		if ctx.Err() != nil {
			break
		}
		sname := fmt.Sprintf("%02x", b)
		shardNames[b] = sname
		sdir, err := openDirNoFollow(int(top.Fd()), sname, filepath.Join(dir, sname))
		if err != nil {
			continue // missing or replaced with a symlink
		}
		// Readdirnames avoids os.ReadDir's alphabetical string sort (we sort
		// by mtime below) and Fstatat avoids full path resolution per file.
		names, err := sdir.Readdirnames(-1)
		if err != nil {
			sdir.Close()
			continue
		}
		sfd := int(sdir.Fd())
		for _, name := range names {
			var st unix.Stat_t
			if unix.Fstatat(sfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
				continue
			}
			if st.Mode&unix.S_IFMT != unix.S_IFREG {
				continue
			}
			mt := st.Mtim.Nano()
			if cutoffNano != 0 && mt > cutoffNano {
				continue
			}
			var sz uint64
			if st.Blocks > 0 {
				sz = uint64(st.Blocks) * 512
			} else if st.Size > 0 {
				sz = uint64(st.Size)
			}
			candidates = append(candidates, shardFile{
				shard: uint8(b),
				name:  name,
				mtime: mt,
				bytes: sz,
			})
		}
		sdir.Close()
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].mtime != candidates[j].mtime {
			return candidates[i].mtime < candidates[j].mtime
		}
		if candidates[i].shard != candidates[j].shard {
			return candidates[i].shard < candidates[j].shard
		}
		return candidates[i].name < candidates[j].name
	})
	// To its target (all of them for none), in batches that hold the locks
	// for at most janitorBatchHold each, until ctx ends: the caller's time
	// budget, not a count of files, bounds a trim.
	done := func() bool {
		return targetFree > 0 && freedBytes >= targetFree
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
		// Cache verified open shard directory FDs within this lock batch so
		// each shard is opened with O_DIRECTORY|O_NOFOLLOW at most once per
		// batch instead of calling os.Lstat(filepath.Dir(...)) per file.
		var batchFds [256]*os.File
		var batchBad [256]bool
		deadline := time.Now().Add(janitorBatchHold)
		for next < len(candidates) && !done() && time.Now().Before(deadline) {
			c := candidates[next]
			next++
			if batchBad[c.shard] {
				continue
			}
			sdir := batchFds[c.shard]
			if sdir == nil {
				sname := shardNames[c.shard]
				var oerr error
				sdir, oerr = openDirNoFollow(int(top.Fd()), sname, filepath.Join(dir, sname))
				if oerr != nil {
					batchBad[c.shard] = true
					continue
				}
				batchFds[c.shard] = sdir
			}
			sfd := int(sdir.Fd())
			// Go refreshes the mtime of an entry it reuses: one used since
			// the scan is hot again. Verify again under the locks via Fstatat.
			var st unix.Stat_t
			if unix.Fstatat(sfd, c.name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil ||
				st.Mode&unix.S_IFMT != unix.S_IFREG ||
				(cutoffNano != 0 && st.Mtim.Nano() > cutoffNano) {
				continue
			}
			if unix.Unlinkat(sfd, c.name, 0) != nil {
				continue
			}
			freedBytes += c.bytes
			freedFiles++
		}
		for _, f := range batchFds {
			if f != nil {
				f.Close()
			}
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
// A requester's pass with no budget, age or free-space target (a prune of a
// scope, a tool or a unit) evicts every unit it names, least recently used
// first. Otherwise:
//
//  1. units unused for longer than olderThanSecs go, least recently used
//     first (age);
//  2. on every janitor pass and every pass toward a target, each unit over
//     its cap (cacheUnitCap: default half the budget) gives back its excess,
//     the furthest over first, and each scope over a cap of its own
//     (eviction.scopes) its excess (cap);
//  3. when the pass must free space (the stores over maxBytes, down to their
//     low water on a janitor pass, or a free-space target for the cache
//     disk), the scopes over their share (cacheScopeShare) give it up first,
//     each down to its share (quota);
//  4. then any scope's units (budget, or pressure), unless a scope is still
//     over its share: its excess is held (a running container, a crash-fence
//     mark, entries too recent to trim), and the scopes within their share
//     keep their stores while it is (reported in Held, as ProtectedBytes).
//
// Under pressure (the cache disk under its reserve, or a free-space target)
// steps 3 and 4 take the units that free the most for how long ago they were
// used first (cacheEvictionScore), and skip units that hold no bytes;
// otherwise least recently used first; a scope of lower priority
// (eviction.scopes.<scope>.priority) always goes before one of higher. A
// protected scope is never touched, nor is a unit marked dirty; a unit in use
// gives up only the entries nobody used within the live-trim idle age, and
// only where its kind and holders allow it (inUse). A Go build cache is
// trimmed oldest entries first rather than evicted whole, except for its age.
// At most maxUnits units that hold bytes are evicted or trimmed (empty units
// do not count); within that a trim runs to its target, in batches, until ctx
// ends (the janitor's time budget).
func (s *dockerEngine) pruneCaches(ctx context.Context, req cachePruneRequest, maintWait time.Duration) (cachePruneResult, error) {
	mutated := false
	defer func() {
		if mutated {
			s.invalidateCacheInspect()
		}
	}()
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
	// The janitor measures the stores before it takes the maintenance lock,
	// in the idle I/O class: a walk is background work, and nothing waits
	// for the lock behind it. Under the lock (and any unit lock) the pass
	// runs at the default class, so a container start or a requested trim is
	// never held up behind an idle-class holder. The early walk is used only
	// if no other pass took the lock in between; else the pass walks again.
	var early *cacheInspection
	gen := cacheMaintenanceGen.Load()
	if req.janitor && req.snap == nil {
		withIdleIO(func() {
			w := s.inspectCachesForPrune()
			early = &w
		})
		afterEarlyWalk()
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
	evp := pol.eviction()
	// A request may only make a pass more conservative than the policy: live
	// false keeps its in-use units whole; nothing turns live trim on.
	liveOn := req.Live == nil || *req.Live
	liveIdle := evp.liveTrimIdle()
	// Idle ages leave out the time the Mac slept (cacheClock).
	liveCutoff := cacheClock.cutoff(liveIdle)
	// One measurement per janitor pass: a later round reuses what the last
	// one left (pruneResult.after) instead of walking every store again.
	var snap cacheInspection
	switch {
	case req.snap != nil:
		snap = *req.snap
	case early != nil && cacheMaintenanceGen.Load() == gen+1:
		snap = *early
	default:
		snap = s.inspectCachesForPrune()
	}
	res := cachePruneResult{
		DryRun:      req.DryRun,
		Reason:      reason,
		BeforeBytes: snap.Totals.TotalBytes,
		AfterBytes:  snap.Totals.TotalBytes,
		Actions:     []cachePruneAction{},
	}

	// Select eligible units by scope/tool/unit filter
	var eligible []cacheUnitUsage
	for _, u := range snap.Units {
		if req.Scope != "" && u.Scope != req.Scope {
			continue
		}
		if len(allowedKinds) > 0 && !slices.Contains(allowedKinds, u.Kind) {
			continue
		}
		if req.Unit != "" && u.Unit != req.Unit {
			continue
		}
		eligible = append(eligible, u)
	}
	// A scope of lower priority goes first; within one, least recently used
	// first.
	prio := func(u cacheUnitUsage) int { return evp.priority(u.Scope) }
	lru := slices.Clone(eligible)
	sort.Slice(lru, func(i, j int) bool {
		if a, b := prio(lru[i]), prio(lru[j]); a != b {
			return a < b
		}
		return lruBefore(lru[i], lru[j])
	})

	diskTotal, diskFree, diskOK := cacheDiskSpace()
	freeNeed := req.freeBytes
	if req.TargetFreeBytes > 0 {
		res.TargetFreeBytes = req.TargetFreeBytes
		if diskOK && diskFree < req.TargetFreeBytes {
			freeNeed = max(freeNeed, req.TargetFreeBytes-diskFree)
		}
	} else if req.freeBytes > 0 && diskOK {
		res.TargetFreeBytes = diskFree + req.freeBytes
	}
	budgetMode := req.MaxBytes > 0
	ageMode := req.OlderThanSecs > 0
	explicitWipe := !budgetMode && !ageMode && freeNeed == 0 && req.TargetFreeBytes == 0 && !req.janitor && !req.trim
	// Caps are the policy's standing bounds on a janitor pass; on a requested
	// pass they only choose what goes first toward its target, which it never
	// passes.
	capsMode := !explicitWipe && req.janitor
	partialGoBuild := budgetMode || freeNeed > 0 || capsMode || req.trim
	if req.PartialGoBuild != nil {
		partialGoBuild = *req.PartialGoBuild
	}
	ageCutoff := now.Add(-time.Duration(req.OlderThanSecs) * time.Second).Unix()
	safetyCutoff := now.Add(-time.Duration(safetySecs) * time.Second)

	pressure := !explicitWipe && (freeNeed > 0 || diskOK && diskFree < cacheDiskReserve(pol, diskTotal))
	res.Pressure = pressure
	var need uint64
	if budgetMode && snap.Totals.TotalBytes > req.MaxBytes {
		goal := req.MaxBytes
		if req.lowWater > 0 && req.lowWater < goal {
			goal = req.lowWater // over the ceiling: down to its low water
		}
		need = snap.Totals.TotalBytes - goal
	}
	need = max(need, freeNeed)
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
			if a, b := prio(order[i]), prio(order[j]); a != b {
				return a < b
			}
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
	// triedFinal marks units definitively settled for this pass (evicted whole,
	// protected, dirty, in-use exhausted). triedCut records the newest partial
	// trim cutoff already exhausted for a unit so Step 2's conservative 24h
	// liveCutoff never poisons Steps 3/4 from retrying with 10m safetyCutoff
	// under disk/budget pressure.
	triedFinal := map[string]bool{}
	triedCut := map[string]time.Time{}
	capSkipped := map[string]bool{}
	counted := map[string]bool{} // units holding bytes evicted or trimmed
	actionAt := map[string]int{} // a unit's trim action, which later trims add to
	remaining := snap.Totals.TotalBytes
	var freed uint64 // toward need
	stop := false
	// What the pass took of each unit, and the units it evicted whole: the
	// measurement the next round of a janitor pass starts from.
	freedBy := map[string]uint64{}
	gone := map[string]bool{}

	addAction := func(a cachePruneAction) {
		key := a.Scope + "/" + a.Unit
		if i, ok := actionAt[key]; ok && res.Actions[i].Action == a.Action {
			res.Actions[i].Files += a.Files
			res.Actions[i].Bytes += a.Bytes
			return
		}
		switch a.Action {
		case "partial-evicted", "would-partial-evict", "live-trimmed", "would-live-trim":
			actionAt[key] = len(res.Actions)
		}
		res.Actions = append(res.Actions, a)
	}
	skipped := func(u cacheUnitUsage, action, pin, why string, bytes uint64) {
		if res.Skipped == nil {
			res.Skipped = map[string]evictionCount{}
		}
		c := res.Skipped[pin]
		c.Units++
		c.Bytes += bytes
		res.Skipped[pin] = c
		addAction(cachePruneAction{Scope: u.Scope, Unit: u.Unit, Action: action, Bytes: bytes, Pin: pin, Why: why})
	}
	count := func(key string) {
		counted[key] = true
	}
	// retry lets a later step take more of a unit a trim met its target in.
	retry := func(key string, fb, trim uint64) {
		if trim > 0 && fb >= trim {
			delete(triedFinal, key)
			delete(triedCut, key)
		}
	}

	// inUse is a unit some container holds: a live trim of its cold entries
	// when its kind, the policy and its holders allow it (up to trim bytes,
	// 0: all of them), else a skip that says why.
	inUse := func(u cacheUnitUsage, reason string, trim uint64) uint64 {
		key := u.Scope + "/" + u.Unit
		pinWhy, pin := "in use", pinInUse
		if !liveOn {
			pinWhy = inUseWhy(u.Scope, u.Unit, "the request keeps in-use units whole (live: false)")
		} else if ok, why := evp.liveTrimFor(u.Kind); !ok {
			pinWhy = inUseWhy(u.Scope, u.Unit, why)
		} else if g := liveTrimGateFor(pol, u.Scope, u.Unit); !g.OK {
			pinWhy = inUseWhy(u.Scope, u.Unit, "no live trim now: "+g.Why)
		} else {
			lt, err := liveTrimGoBuild(ctx, liveTrimJob{
				scope: u.Scope, unit: u.Unit, dir: filepath.Join(cacheRoot, u.Path), pol: pol, gate: g,
				cutoff: liveCutoff, target: trim, dryRun: req.DryRun,
			})
			if err != nil {
				log.Printf("cache prune %s/%s: live trim: %v", u.Scope, u.Unit, err)
			}
			fb, ff := lt.freedBytes, lt.freedFiles
			if !req.DryRun {
				s.metrics.cache.recordLiveTrimSafety(lt)
			}
			pin = pinInUseRecent
			pinWhy = fmt.Sprintf("in use; every entry left was used within the live-trim idle age (%s)", shortDuration(liveIdle))
			if lt.stopped != "" {
				pin = pinInUse
				pinWhy = inUseWhy(u.Scope, u.Unit, "the live trim stopped: "+lt.stopped)
				log.Printf("cache prune %s/%s: live trim stopped after %d entries: %s", u.Scope, u.Unit, ff, lt.stopped)
			}
			if ff > 0 {
				count(key)
				res.FreedBytes += fb
				res.FreedFiles += ff
				res.LiveTrimmedBytes += fb
				res.LiveTrimmedFiles += ff
				act := "live-trimmed"
				if req.DryRun {
					act = "would-live-trim"
				} else {
					s.metrics.cache.recordEvicted(cacheEvictionRecord{Unix: now.Unix(), Scope: u.Scope, Unit: u.Unit, Bytes: fb, Files: ff, Reason: reason, Partial: true, Live: true})
					s.metrics.cache.recordLiveTrim(fb, ff)
				}
				stopped := ""
				if lt.stopped != "" {
					stopped = "stopped: " + lt.stopped
				}
				addAction(cachePruneAction{Scope: u.Scope, Unit: u.Unit, Action: act, Files: ff, Bytes: fb, Reason: reason, Why: stopped})
				if trim == 0 || fb < trim {
					// What it kept: entries used within the idle age.
					h := hold(u.Scope)
					h.InUseBytes += u.Bytes - min(u.Bytes, fb)
					h.Units = append(h.Units, u.Unit)
				}
				retry(key, fb, trim)
				return fb
			}
		}
		res.SkippedInUse++
		skipped(u, "skipped-in-use", pin, pinWhy, u.Bytes)
		h := hold(u.Scope)
		h.InUseBytes += u.Bytes
		h.Units = append(h.Units, u.Unit)
		return 0
	}

	// evict takes one unit: whole, or, for a sharded Go/golangci-lint build
	// cache (or real L0 gomod/npm store) under a budget, cap or free-space
	// target, its oldest entries up to trim bytes (and only its cold entries
	// while it is in use). It returns the bytes it freed.
	evict := func(u cacheUnitUsage, reason string, whole bool, trim uint64, cut time.Time, nothingWhy string) uint64 {
		key := u.Scope + "/" + u.Unit
		if triedFinal[key] || stop {
			return 0
		}
		if prevCut, ok := triedCut[key]; ok {
			if !whole && !cut.IsZero() && !cut.After(prevCut) {
				return 0
			}
		}
		if ctx.Err() != nil {
			stop = true
			return 0
		}
		if p, pwhy := evp.protected(u.Scope); p {
			triedFinal[key] = true
			res.SkippedProtected++
			skipped(u, "skipped-protected", pinProtected, "protected by "+pwhy, u.Bytes)
			hold(u.Scope).PolicyProtectedBytes += u.Bytes
			return 0
		}
		if u.Bytes > 0 && !counted[key] && len(counted) >= maxUnits {
			res.CapReached, stop = true, true
			return 0
		}
		// Rule 1: Never evict in-flight. Acquire non-blocking LOCK_EX before
		// touching, on the unit and on every lock whose holder could write
		// into its directory (a legacy alias volume's kind-wide pin covers
		// each partition of the kind). A unit in use may still give up its
		// cold entries (inUse).
		guards := cacheUnitGuards(u.Scope, u.Unit)
		locks, err := lockCacheUnits(u.Scope, guards)
		if err != nil {
			if errors.Is(err, unix.EWOULDBLOCK) {
				triedFinal[key] = true
				return inUse(u, reason, trim)
			}
			triedFinal[key] = true
			return 0
		}
		// Rule 1b: Never a unit the crash fence still has marked dirty (the
		// unit's own mark or a guard's): it is the fence's to clear after a
		// sync or to discard after a crash. A mark is only made by a holder of
		// one of these locks, so none can appear while they are held here.
		if marks := markedGuards(u.Scope, guards); len(marks) > 0 {
			closeMounts(locks)
			triedFinal[key] = true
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
			skipped(u, "skipped-dirty", pinDirty, "marked by the crash fence until its writers' data is synced", u.Bytes)
			h := hold(u.Scope)
			h.DirtyBytes += u.Bytes
			h.Units = append(h.Units, u.Unit)
			return 0
		}
		if cachePruneHook != nil {
			cachePruneHook(u.Scope, u.Unit)
		}

		// Rule 5: Partial mtime-ordered eviction for Go / golangci-lint build
		// caches under budget pressure avoids all-or-nothing cold rebuilds. It
		// re-takes the locks for each batch of removals (evictPartialGoBuild).
		if isGoShardedCacheKind(u.Kind) && partialGoBuild && !whole {
			closeMounts(locks)
			fb, ff := evictPartialGoBuild(ctx, u.Scope, guards, filepath.Join(cacheRoot, u.Path), trim, cut, req.DryRun)
			if ff == 0 {
				if cut.IsZero() {
					triedFinal[key] = true
				} else if prev, ok := triedCut[key]; !ok || cut.After(prev) {
					triedCut[key] = cut
				}
				if nothingWhy != "" {
					skipped(u, "skipped-recent", pinRecent, nothingWhy, u.Bytes)
				}
				return 0
			}
			count(key)
			res.FreedBytes += fb
			res.FreedFiles += ff
			act := "partial-evicted"
			if req.DryRun {
				act = "would-partial-evict"
			} else {
				s.metrics.cache.recordEvicted(cacheEvictionRecord{Unix: now.Unix(), Scope: u.Scope, Unit: u.Unit, Bytes: fb, Files: ff, Reason: reason, Partial: true})
			}
			addAction(cachePruneAction{Scope: u.Scope, Unit: u.Unit, Action: act, Files: ff, Bytes: fb, Reason: reason})
			if trim > 0 && fb >= trim {
				retry(key, fb, trim)
			} else if cut.IsZero() {
				triedFinal[key] = true
			} else if prev, ok := triedCut[key]; !ok || cut.After(prev) {
				triedCut[key] = cut
			}
			return fb
		}

		// Rule 5b: Partial LRU eviction for real L0 gomod/npm stores trims
		// oldest module versions or cacache entries instead of wiping the
		// entire shared store. Synthetic stores without real L0 layout fall
		// through to whole-unit eviction.
		if (u.Kind == "gomod" || u.Kind == "npm") && partialGoBuild && !whole && trim > 0 {
			storeDir := filepath.Join(cacheRoot, u.Path)
			if hasPartialL0Layout(u.Kind, storeDir) {
				closeMounts(locks)
				fb, ff := evictPartialL0(ctx, u.Kind, u.Scope, guards, storeDir, trim, cut, req.DryRun)
				if ff > 0 {
					count(key)
					res.FreedBytes += fb
					res.FreedFiles += ff
					act := "partial-evicted"
					if req.DryRun {
						act = "would-partial-evict"
					} else {
						s.metrics.cache.recordEvicted(cacheEvictionRecord{Unix: now.Unix(), Scope: u.Scope, Unit: u.Unit, Bytes: fb, Files: ff, Reason: reason, Partial: true})
					}
					addAction(cachePruneAction{Scope: u.Scope, Unit: u.Unit, Action: act, Files: ff, Bytes: fb, Reason: reason})
					if fb >= trim {
						retry(key, fb, trim)
					} else if cut.IsZero() {
						triedFinal[key] = true
					} else if prev, ok := triedCut[key]; !ok || cut.After(prev) {
						triedCut[key] = cut
					}
					return fb
				}
				// Nothing old enough in L0 layout; record cutoff and avoid
				// wiping the entire shared store when hot entries remain.
				if cut.IsZero() {
					triedFinal[key] = true
				} else if prev, ok := triedCut[key]; !ok || cut.After(prev) {
					triedCut[key] = cut
				}
				if nothingWhy != "" {
					skipped(u, "skipped-recent", pinRecent, nothingWhy, u.Bytes)
				}
				return 0
			}
		}

		// A janitor pass's later rounds decide from its first round's
		// measurement: a unit a container used (and let go) since then is not
		// the idle unit it measured, and stays this pass. Read under the
		// unit's locks, so no start can use it after.
		if !explicitWipe && unitLastUsed(u.Scope, u.Unit) > u.LastUsedUnix {
			closeMounts(locks)
			triedFinal[key] = true
			skipped(u, "skipped-recent", pinRecent, "used since this pass measured it", u.Bytes)
			return 0
		}
		triedFinal[key] = true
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
		gone[key] = true
		if u.Bytes > 0 {
			count(key)
		}
		res.FreedBytes += u.Bytes
		res.FreedFiles += u.Files
		res.EvictedUnits++
		addAction(cachePruneAction{Scope: u.Scope, Unit: u.Unit, Action: act, Files: u.Files, Bytes: u.Bytes, Reason: reason})
		return u.Bytes
	}
	took := func(u cacheUnitUsage, fb uint64) {
		scopeBytes[u.Scope] -= min(scopeBytes[u.Scope], fb)
		remaining -= min(remaining, fb)
		freed += fb
		freedBy[u.Scope+"/"+u.Unit] += fb
	}

	if explicitWipe {
		for _, u := range lru {
			if stop {
				break
			}
			took(u, evict(u, evictReasonPrune, true, 0, safetyCutoff, ""))
		}
	} else {
		// 1. Age: whole units, least recently used first.
		if ageMode {
			for _, u := range lru {
				if stop {
					break
				}
				if u.LastUsedUnix > 0 && u.LastUsedUnix < ageCutoff {
					took(u, evict(u, why(evictReasonAge), true, 0, safetyCutoff, ""))
				}
			}
		}
		// 2. Caps: every unit over its cap gives back what it holds above
		// lowWaterPct of it (the furthest over first), then each scope over
		// a cap of its own. On a janitor pass they are standing bounds; on a
		// requested pass only the order toward its target, never past it.
		// An idle Go build cache gives up only entries unused for the idle
		// age, so a hot set larger than its cap is not thrashed; another idle
		// kind goes whole only when the pass must free space or it has been
		// unused for capIdle, so a store used between ephemeral jobs is not
		// wiped and rebuilt every pass.
		if capsMode || need > 0 {
			capIdleCutoff := cacheClock.cutoff(evp.capIdle()).Unix()
			capOf := func(u cacheUnitUsage) uint64 { c, _ := cacheUnitCap(pol, diskTotal, u.Kind); return c }
			over := func(u cacheUnitUsage) uint64 {
				if c := capOf(u); c > 0 && u.Bytes > c {
					return u.Bytes - c
				}
				return 0
			}
			// capTake takes u toward the low water of cap, of which it (or
			// its scope) holds held, within what the pass may free.
			capTake := func(u cacheUnitUsage, cap, held uint64) {
				goal := evp.lowWater(cap)
				if held <= goal {
					return
				}
				trim := held - goal
				if !capsMode {
					if freed >= need {
						return
					}
					trim = min(trim, need-freed)
				}
				mustFree := freed < need
				switch {
				case isGoShardedCacheKind(u.Kind) && !mustFree && !u.InUse && u.LastUsedUnix >= liveCutoff.Unix():
					// Released within the idle age: a reader's view marked
					// what it used in its own upper only (its exit copies
					// that into the store, copyViewUseTimes, but not what a
					// view of an older engine or a crash left), so no entry
					// counts as unused for the idle age before the unit
					// itself has been idle that long. Only skip when not
					// actively forced to free space; never poison triedFinal.
					key := u.Scope + "/" + u.Unit
					if !triedFinal[key] && !capSkipped[key] {
						capSkipped[key] = true
						skipped(u, "skipped-recent", pinRecent, fmt.Sprintf(
							"over its %s cap, but released within the idle age (%s): its entries count as used until it has been idle that long",
							gibs(cap), shortDuration(liveIdle)), u.Bytes)
					}
				case isGoShardedCacheKind(u.Kind):
					// In use, evict hands it to live trim (inUse); idle, its
					// partial trim takes entries unused for the idle age first
					// (if mustFree and liveCutoff is insufficient, Steps 3/4
					// retry with the shorter safetyCutoff).
					nothingWhy := ""
					if !mustFree {
						nothingWhy = fmt.Sprintf(
							"over its %s cap, but every entry left was used within the idle age (%s): the cap waits, and only a pass that must free space trims it further",
							gibs(cap), shortDuration(liveIdle))
					}
					took(u, evict(u, why(evictReasonCap), false, trim, liveCutoff, nothingWhy))
				case mustFree || u.LastUsedUnix > 0 && u.LastUsedUnix < capIdleCutoff:
					took(u, evict(u, why(evictReasonCap), false, trim, safetyCutoff, ""))
				default:
					key := u.Scope + "/" + u.Unit
					if !triedFinal[key] && !capSkipped[key] {
						capSkipped[key] = true
						skipped(u, "skipped-recent", pinRecent, fmt.Sprintf(
							"over its %s cap, but used within %s (eviction.capIdleSeconds): evicted whole only once idle that long, or when a pass must free space",
							gibs(cap), shortDuration(evp.capIdle())), u.Bytes)
					}
				}
			}
			byOver := slices.Clone(eligible)
			sort.SliceStable(byOver, func(i, j int) bool { return over(byOver[i]) > over(byOver[j]) })
			for _, u := range byOver {
				if stop || over(u) == 0 {
					break
				}
				capTake(u, capOf(u), u.Bytes)
			}
			var capped []string
			for scope := range scopeBytes {
				if c := evp.scopeCap(scope); c > 0 && scopeBytes[scope] > c {
					capped = append(capped, scope)
				}
			}
			sort.Strings(capped)
			for _, scope := range capped {
				c := evp.scopeCap(scope)
				for _, u := range order {
					if stop || scopeBytes[scope] <= evp.lowWater(c) {
						break
					}
					if u.Scope == scope && u.Bytes > 0 {
						capTake(u, c, scopeBytes[scope])
					}
				}
			}
		}
		// 3. Quota: the scopes over their share, each down to it. A
		// protected scope never yields, so it is neither asked to nor
		// counted as one whose excess the others wait for. Within each
		// priority band, run age-tiered partial passes (7d -> 24h -> 6h -> 1h)
		// across idle sharded/L0 units before sweeping down to safetyCutoff so
		// stale entries across over-share scopes are reclaimed before hot ones.
		isProtected := func(scope string) bool { p, _ := evp.protected(scope); return p }
		isPartialUnit := func(u cacheUnitUsage) bool {
			if !partialGoBuild || u.InUse || u.Bytes == 0 {
				return false
			}
			if isGoShardedCacheKind(u.Kind) {
				return true
			}
			return (u.Kind == "gomod" || u.Kind == "npm") && hasPartialL0Layout(u.Kind, filepath.Join(cacheRoot, u.Path))
		}
		ageTiers := []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, 6 * time.Hour, time.Hour}
		if share > 0 {
			for bandStart := 0; bandStart < len(order) && !stop && freed < need; {
				bandPrio := prio(order[bandStart])
				bandEnd := bandStart + 1
				for bandEnd < len(order) && prio(order[bandEnd]) == bandPrio {
					bandEnd++
				}
				band := order[bandStart:bandEnd]
				bandStart = bandEnd

				tiered := false
				for i, u := range band {
					if stop || freed >= need {
						break
					}
					if u.Bytes == 0 || scopeBytes[u.Scope] <= share || isProtected(u.Scope) {
						continue
					}
					if !tiered && isPartialUnit(u) {
						tiered = true
						for _, tierAge := range ageTiers {
							if stop || freed >= need {
								break
							}
							tierCut := cacheClock.cutoff(tierAge)
							if !tierCut.Before(safetyCutoff) {
								continue
							}
							for _, pu := range band[i:] {
								if stop || freed >= need {
									break
								}
								if scopeBytes[pu.Scope] <= share || isProtected(pu.Scope) || !isPartialUnit(pu) {
									continue
								}
								took(pu, evict(pu, why(evictReasonQuota), false, min(need-freed, scopeBytes[pu.Scope]-share), tierCut, ""))
							}
						}
						if stop || freed >= need {
							break
						}
						if scopeBytes[u.Scope] <= share {
							continue
						}
					}
					took(u, evict(u, why(evictReasonQuota), false, min(need-freed, scopeBytes[u.Scope]-share), safetyCutoff, ""))
				}
			}
		}
		// 4. Any scope, unless one is still over its share. Within each
		// priority band, upon reaching the first idle sharded/L0 unit, run
		// age-tiered partial passes (7d -> 24h -> 6h -> 1h) across remaining
		// idle sharded/L0 units before sweeping down to safetyCutoff, so older
		// stale entries across idle scopes are reclaimed before hot objects.
		over := false
		for scope, b := range scopeBytes {
			// "global" holds rig-wide shared L0 stores (gomod/npm/pnpm) used by
			// every project, not one runaway project scope; holding it in use
			// must never block eviction of idle per-project stores.
			if scope == "global" {
				continue
			}
			over = over || share > 0 && b > share && !isProtected(scope)
		}
		for bandStart := 0; bandStart < len(order) && !stop && freed < need; {
			bandPrio := prio(order[bandStart])
			bandEnd := bandStart + 1
			for bandEnd < len(order) && prio(order[bandEnd]) == bandPrio {
				bandEnd++
			}
			band := order[bandStart:bandEnd]
			bandStart = bandEnd

			tiered := false
			for i, u := range band {
				if stop || freed >= need {
					break
				}
				if over && scopeBytes[u.Scope] <= share {
					if key := u.Scope + "/" + u.Unit; !triedFinal[key] && u.Bytes > 0 {
						triedFinal[key] = true
						hold(u.Scope).ProtectedBytes += u.Bytes
					}
					continue
				}
				if pressure && u.Bytes == 0 {
					continue // frees nothing
				}
				if !tiered && isPartialUnit(u) {
					tiered = true
					for _, tierAge := range ageTiers {
						if stop || freed >= need {
							break
						}
						tierCut := cacheClock.cutoff(tierAge)
						if !tierCut.Before(safetyCutoff) {
							continue
						}
						for _, pu := range band[i:] {
							if stop || freed >= need {
								break
							}
							if over && scopeBytes[pu.Scope] <= share {
								continue
							}
							if !isPartialUnit(pu) {
								continue
							}
							took(pu, evict(pu, why(needReason), false, need-freed, tierCut, ""))
						}
					}
					if stop || freed >= need {
						break
					}
				}
				took(u, evict(u, why(needReason), false, need-freed, safetyCutoff, ""))
			}
		}
	}

	res.AfterBytes = remaining
	res.TargetReached = need <= freed
	if need > freed {
		res.ShortBytes = need - freed
		for scope, b := range scopeBytes {
			if p, _ := evp.protected(scope); share > 0 && b > share && !p {
				hold(scope).OverShareBytes = b - share
			}
		}
		for _, h := range held {
			res.Held = append(res.Held, *h)
		}
		sort.Slice(res.Held, func(i, j int) bool {
			a, b := res.Held[i], res.Held[j]
			if x, y := a.InUseBytes+a.DirtyBytes+a.OverShareBytes+a.PolicyProtectedBytes, b.InUseBytes+b.DirtyBytes+b.OverShareBytes+b.PolicyProtectedBytes; x != y {
				return x > y
			}
			return a.Scope < b.Scope
		})
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		res.StoppedBy = "time-budget"
	case ctx.Err() != nil:
		res.StoppedBy = "canceled"
	case res.CapReached:
		res.StoppedBy = "max-units"
	}
	if !req.DryRun && (res.FreedBytes > 0 || res.EvictedUnits > 0 || res.FreedFiles > 0 || res.LiveTrimmedBytes > 0 || len(trashed) > 0) {
		mutated = true
	}
	if !req.DryRun && (res.FreedBytes > 0 || res.EvictedUnits > 0 || res.FreedFiles > 0) {
		s.metrics.cache.recordEviction(res.EvictedUnits, res.FreedFiles, res.FreedBytes, reason)
		cacheReclaim.noteFreed(res.FreedBytes) // toward the janitor's next reclaim
	}
	if !req.DryRun && res.SkippedDirty > 0 {
		s.metrics.cache.recordSkippedDirty(res.SkippedDirty)
	}
	// The measurement the next round of a janitor pass starts from.
	after := snap
	after.Units = nil
	for _, u := range snap.Units {
		key := u.Scope + "/" + u.Unit
		if gone[key] {
			continue
		}
		fb := freedBy[key]
		u.Bytes -= min(u.Bytes, fb)
		u.ColdBytes -= min(u.ColdBytes, fb)
		after.Units = append(after.Units, u)
	}
	after.Totals.TotalBytes = remaining
	res.after = &after
	if !req.DryRun && !req.janitor {
		// A requested pass leaves a record beside the janitor's, whether it
		// met its target, ran out of time or lost its requester.
		_, freeAfter, _ := cacheDiskSpace()
		s.metrics.cache.recordJanitorRun(janitorPassRecord{
			Unix: now.Unix(), Trigger: reason, DurationMs: time.Since(now).Milliseconds(),
			TargetFreeBytes: res.TargetFreeBytes, TargetStoresBytes: req.MaxBytes, FreedBytes: res.FreedBytes,
			FreedFiles: res.FreedFiles, LiveTrimmedBytes: res.LiveTrimmedBytes, Units: res.EvictedUnits,
			Skipped: res.Skipped, ShortBytes: res.ShortBytes, StoppedBy: res.StoppedBy, FreeAfterBytes: freeAfter,
		})
	}
	if !req.DryRun && req.janitor {
		pruneEmptyCacheScopes(snap.Units, time.Now(), emptyScopeRetention)
	} else if !req.DryRun && explicitWipe && req.Scope != "" && res.SkippedInUse == 0 && res.SkippedDirty == 0 && res.SkippedProtected == 0 {
		// An explicit whole-scope prune that left no live or dirty units should
		// not leave a hollow scope directory behind in `micropod cache status`.
		removeScopeDirIfEmpty(req.Scope)
	}
	return res, nil
}

const (
	emptyScopeRetention    = 6 * time.Hour
	emptyIdleUnitRetention = 15 * time.Minute
	hollowScopeRetention   = 5 * time.Minute
	emptyDirSweepBudget    = 512
)

// isCargoSkeletonFile reports whether name/st is one of the two zero-byte lock
// files prepareStoreKind("cargo") pre-creates at the root of every cargo cache
// store (.package-cache, .package-cache-mutate). Treating untouched 0-byte
// lock files as part of the empty skeleton lets idle unused cargo units be
// reaped just like empty directory skeletons (corepack, uv, pip, yarn).
func isCargoSkeletonFile(name string, st unix.Stat_t) bool {
	return (name == ".package-cache" || name == ".package-cache-mutate") &&
		(st.Mode&unix.S_IFMT) == unix.S_IFREG && st.Size == 0
}

// isEmptyUnitTree reports whether dir contains only empty subdirectories (plus,
// for cargo units, at most the untouched zero-byte root lock files).
func isEmptyUnitTree(kind, dir string, maxDepth int, budget *int) bool {
	if kind != "cargo" {
		return isDirEmptyTree(dir, maxDepth, budget)
	}
	if *budget <= 0 {
		return false
	}
	*budget--
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), dir)
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return false
	}
	for _, name := range names {
		child := filepath.Join(dir, name)
		var st unix.Stat_t
		if unix.Lstat(child, &st) != nil {
			return false
		}
		if isCargoSkeletonFile(name, st) {
			continue
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return false
		}
		if maxDepth <= 0 || !isDirEmptyTree(child, maxDepth-1, budget) {
			return false
		}
	}
	return true
}

// removeEmptyUnitTree removes an empty unit skeleton verified by
// isEmptyUnitTree. For cargo units it validates that every subdirectory is
// empty before unlinking the zero-byte root lock files, then removes the
// remaining empty directories non-recursively.
func removeEmptyUnitTree(kind, dir string, maxDepth int, budget *int) bool {
	if kind != "cargo" {
		return removeEmptyDirTree(dir, maxDepth, budget)
	}
	checkBudget := *budget
	if !isEmptyUnitTree(kind, dir, maxDepth, &checkBudget) {
		return false
	}
	for _, name := range []string{".package-cache", ".package-cache-mutate"} {
		p := filepath.Join(dir, name)
		var st unix.Stat_t
		if unix.Lstat(p, &st) == nil && isCargoSkeletonFile(name, st) {
			_ = os.Remove(p)
		}
	}
	return removeEmptyDirTree(dir, maxDepth, budget)
}

// isDirEmptyTree checks whether dir contains only empty subdirectories (no
// regular files, symlinks, or special files) up to maxDepth and *budget visits.
// Populated stores short-circuit on the first regular file encountered.
func isDirEmptyTree(dir string, maxDepth int, budget *int) bool {
	if *budget <= 0 {
		return false
	}
	*budget--
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), dir)
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return false
	}
	for _, name := range names {
		child := filepath.Join(dir, name)
		var st unix.Stat_t
		if unix.Lstat(child, &st) != nil {
			return false
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return false
		}
		if maxDepth <= 0 || !isDirEmptyTree(child, maxDepth-1, budget) {
			return false
		}
	}
	return true
}

// removeEmptyDirTree removes dir and any empty subdirectories beneath it using
// only non-recursive os.Remove (never os.RemoveAll and never following
// symlinks). If any file exists or a concurrent writer adds one, os.Remove
// fails safely with ENOTEMPTY and leaves the directory intact.
func removeEmptyDirTree(dir string, maxDepth int, budget *int) bool {
	if *budget <= 0 {
		return false
	}
	*budget--
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), dir)
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return false
	}
	for _, name := range names {
		child := filepath.Join(dir, name)
		var st unix.Stat_t
		if unix.Lstat(child, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return false
		}
		if maxDepth <= 0 || !removeEmptyDirTree(child, maxDepth-1, budget) {
			return false
		}
	}
	return os.Remove(dir) == nil
}

// sweepIdleEmptyCacheUnits performs a lightweight sweep of idle zero-file unit
// directories (including empty skeleton subdirs like pip/http or npm/_cacache)
// without walking populated stores, so rigs without budget/disk pressure still
// clear dead empty units on timer ticks.
func sweepIdleEmptyCacheUnits(now time.Time, grace time.Duration) int {
	_, units := discoverCacheUnits()
	var empty []cacheUnitUsage
	for _, u := range units {
		if u.InUse || u.Dirty || u.Scope == "" || u.Scope == "global" {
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
		budget := emptyDirSweepBudget
		if isEmptyUnitTree(u.Kind, storeDir, 3, &budget) {
			empty = append(empty, u)
		}
	}
	return pruneEmptyCacheScopes(empty, now, grace)
}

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
		if u.InUse || u.Dirty || u.Bytes > 0 || u.Scope == "" || u.Scope == "global" {
			continue
		}
		if u.Files > 0 && !(u.Kind == "cargo" && u.Files <= 2) {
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
			budget := emptyDirSweepBudget
			if removeEmptyUnitTree(u.Kind, storeDir, 3, &budget) {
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
