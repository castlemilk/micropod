package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// The cache janitor: what keeps the shared stores within the policy's budget
// and age, and the cache disk out of the range where starts are refused.
//
// The battle gate (scripts/gates/battle.sh, runs full-ae1af142 and
// diskfull-ae1af142) filled the cache disk with one trusted writer's 28.4 GiB
// module store. The janitor ran every 5 minutes, and one pass evicted at most
// 50 units least recently used first, so it spent its cap on other projects'
// stores, 38 of the 50 of them empty, freed 2.1 GiB from 9 scopes, kept the
// filler and left the disk over its budget and below its reserve. Now:
//
//   - a pass runs within janitorPressurePoll of the cache disk falling below
//     its reserve (cacheDiskReserve), and when the engine's own write to the
//     disk fails with ENOSPC, as well as every janitorInterval; at most one
//     such pass every janitorPressureMinGap, and, after one that could free
//     nothing, the next only when a unit it found held is let go (or
//     janitorFruitlessGap later);
//   - under pressure it frees until the disk has its target
//     (cacheDiskTargetFree: twice the reserve, at most a tenth of the disk
//     above it), measured on the disk, so every byte there counts: the scopes'
//     stores, the sealed Go store, writers' Go views and the trash;
//   - each round evicts at most janitorMaxUnitsPerSweep units that hold
//     bytes (empty units do not count), and the pass goes on round after
//     round while a round stopped at that cap and the target is not met;
//   - a scope over its share (cacheScopeShare) gives up its stores first,
//     and while one still holds its excess the others keep theirs
//     (pruneCaches);
//   - a pass that ends short of its target says once what it lacked and who
//     holds it (the engine log, evictions.shortfall in GET /micropod/caches);
//     every unit it evicted is in evictions.recent with its reason, and
//     cache_evictions_by_reason and cache_janitor_passes count them in GET
//     /micropod/metrics.
//
// The production rig's incident (a 64.6 GiB Go build cache that idle CI
// runners kept mounted around the clock, on a 94 GiB disk with a 28 GiB
// ceiling: every pass skipped it as in use, each trim of it stopped at 10,000
// files, and the disk filled) added, all on by default
// (caches_eviction_policy_linux.go):
//
//   - a cap on every unit (half the budget), enforced on every pass;
//   - live trim: a Go build cache in use gives up the entries nobody used
//     within the idle age (caches_livetrim_linux.go), so a held unit is no
//     longer out of reach;
//   - a pass trims to its target, in batches, within a time budget, not to a
//     fixed count of files, and over the ceiling to a low water below it;
//   - the interval and the time budget come from the policy, read again
//     after every pass, and every pass leaves a record (janitor.recent in GET
//     /micropod/caches) and the cache disk's pressure (GET
//     /micropod/caches/pressure) says what a pass could free and what is
//     pinned.
//
// The other speculative holders of disk space give it back by the same
// reserve: retained pulls when the OS disk falls under twice its reserve
// (docker_image_retain_linux.go, checked every pulledPressureEvery), and the
// sealed Go store's seeds never take the cache disk below its reserve
// (sealedFreeSpaceFor, node.policyFloor), so a seed never makes the janitor
// evict a project's store.

// The janitor's clock (tests shorten it).
var (
	// janitorPressurePoll is how often the janitor reads the cache disk's
	// free space (one statfs).
	janitorPressurePoll = 2 * time.Second
	// janitorPressureMinGap is the least time between two passes that
	// pressure, an ENOSPC or a release started.
	janitorPressureMinGap = 10 * time.Second
	// janitorFruitlessGap is how long the janitor waits, after a pass under
	// pressure that freed nothing, before the poll alone starts another: a
	// pass measures every store, and the units it found held come back only
	// when their containers exit, which releases signal at once.
	janitorFruitlessGap = 2 * time.Minute
)

const (
	// janitorMaxRounds bounds the rounds of one pass (each at most
	// janitorMaxUnitsPerSweep units that hold bytes).
	janitorMaxRounds = 40
	// janitorReportEvery is how often an unchanged shortfall is logged again.
	janitorReportEvery = 10 * time.Minute
	// cacheDefaultScopeSharePct is the default share of the stores' budget
	// one scope may hold before it is the first to give space back: half,
	// so a runaway writer (the gate's 28 GiB filler) is cut down to half
	// the budget before any other project loses a store, while the largest
	// project on the rig (under 1 GiB of a 28 GiB budget in the captured
	// Rig fixture) is far within it.
	cacheDefaultScopeSharePct = 50
)

// What started a janitor pass (cache_janitor_passes, evictions.shortfall).
const (
	janitorTriggerTimer    = "timer"
	janitorTriggerPressure = "pressure"
	janitorTriggerENOSPC   = "enospc"
	janitorTriggerRelease  = "release"
)

// cacheDiskSpace is the cache disk's size and free space (tests set it).
var cacheDiskSpace = func() (total, free uint64, ok bool) { return statfsBytes(cacheRoot) }

const (
	// cacheInodeWarnPct / cacheInodeCriticalPct trigger pressure warnings and
	// janitor eviction before ext4 exhausts inodes on small-file Go/npm stores.
	cacheInodeWarnPct     = 15
	cacheInodeCriticalPct = 10
)

// cacheDiskInodes is the cache disk's total and free inode counts (tests may override).
var cacheDiskInodes = func() (total, free uint64, ok bool) {
	var st unix.Statfs_t
	if unix.Statfs(cacheRoot, &st) != nil || st.Files == 0 {
		return 0, 0, false
	}
	return st.Files, st.Ffree, true
}

func cacheInodesCritical(total, free uint64) bool {
	return total > 0 && free*100 < total*cacheInodeCriticalPct
}

func cacheInodesWarn(total, free uint64) bool {
	return total > 0 && free*100 < total*cacheInodeWarnPct
}

// cacheDiskReserveOf is the reserve a disk of total bytes keeps for starts
// (diskReserveBytes; tests set it).
var cacheDiskReserveOf = func(total uint64) uint64 { return uint64(diskReserveBytes(total)) }

// cacheDiskReserve is the free space the cache disk keeps: what the capacity
// report refuses starts below (diskReserveBytes: 5 %, at least 2 GiB), or the
// policy's minFreeBytes when that is more.
func cacheDiskReserve(pol cachePolicy, total uint64) uint64 {
	return max(pol.MinFreeBytes, cacheDiskReserveOf(total))
}

// cacheDiskTargetFree is the free space a pass under pressure frees up to:
// the reserve again above it (as retained pulls yield under twice the OS
// disk's), at most a tenth of the disk, so a pass does not start again at
// the next small write.
func cacheDiskTargetFree(pol cachePolicy, total uint64) uint64 {
	r := cacheDiskReserve(pol, total)
	return r + min(r, total/10)
}

// cacheScopeShare is the most one scope holds before a pass that must free
// space takes from it first: the policy's scopeQuotaBytes, else
// cacheDefaultScopeSharePct of the stores' budget (maxBytes, else the cache
// disk less its reserve). 0 when there is no budget to share.
func cacheScopeShare(pol cachePolicy, diskTotal uint64) uint64 {
	if pol.ScopeQuotaBytes > 0 {
		return pol.ScopeQuotaBytes
	}
	budget := pol.MaxBytes
	if budget == 0 && diskTotal > 0 {
		if r := cacheDiskReserve(pol, diskTotal); diskTotal > r {
			budget = diskTotal - r
		}
	}
	return budget / 100 * cacheDefaultScopeSharePct
}

// cacheDiskLow reports whether the cache disk is below its byte reserve or
// below the critical free-inode threshold.
func cacheDiskLow(pol cachePolicy) bool {
	if cacheDiskUnavailable() != "" {
		return false
	}
	total, free, ok := cacheDiskSpace()
	if ok && free < cacheDiskReserve(pol, total) {
		return true
	}
	if inodesTotal, inodesFree, inodesOK := cacheDiskInodes(); inodesOK && cacheInodesCritical(inodesTotal, inodesFree) {
		return true
	}
	return false
}

// cacheShortfall is a janitor pass that ended short of its target: what it set
// out to free and could not, the disk's state after it, and who holds the
// rest: scopes (units in use or marked, the excess over their share, the
// stores of scopes within theirs the pass left them), the sealed Go store
// (its own budget, caches_sealed_policy_linux.go) and what is neither.
type cacheShortfall struct {
	Unix       int64  `json:"unix"`
	Trigger    string `json:"trigger"`
	NeedBytes  uint64 `json:"needBytes"`
	ShortBytes uint64 `json:"shortBytes"`
	// The cache disk after the pass, its reserve and, under pressure, the
	// free space the pass aimed for.
	FreeBytes       uint64      `json:"freeBytes"`
	ReserveBytes    uint64      `json:"reserveBytes"`
	TargetFreeBytes uint64      `json:"targetFreeBytes,omitempty"`
	ShareBytes      uint64      `json:"shareBytes,omitempty"`
	StoresBytes     uint64      `json:"storesBytes"`
	Held            []cacheHold `json:"held"`
	SealedBytes     uint64      `json:"sealedBytes"`
	// OtherBytes: used on the disk but neither a scope's store nor the
	// sealed store (writers' Go views, the trash, metadata, the
	// filesystem's own).
	OtherBytes uint64 `json:"otherBytes"`
	// StoppedBy: the pass ran out of its time budget (time-budget) before
	// it could take the rest; the next pass goes on.
	StoppedBy string `json:"stoppedBy,omitempty"`
}

// cacheJanitorSignals carries what starts a pass between the guards of
// containers and the janitor: the units the last short pass found held, and
// a kick.
type cacheJanitorSignals struct {
	mu   sync.Mutex
	held map[string]bool // scope/unit
	kick chan string
}

var cacheJanitor = &cacheJanitorSignals{kick: make(chan string, 1)}

func (j *cacheJanitorSignals) send(trigger string) {
	select {
	case j.kick <- trigger:
	default:
	}
}

func (j *cacheJanitorSignals) setHeld(held []cacheHold) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.held = map[string]bool{}
	for _, h := range held {
		for _, u := range h.Units {
			j.held[h.Scope+"/"+u] = true
		}
	}
}

// noteCacheRelease is called when a container lets go of a unit: a unit the
// last short pass found held starts a pass.
func noteCacheRelease(scope, unit string) {
	cacheJanitor.mu.Lock()
	held := cacheJanitor.held[scope+"/"+unit]
	cacheJanitor.mu.Unlock()
	if held {
		cacheJanitor.send(janitorTriggerRelease)
	}
}

// noteCacheWriteError is called with the error of the engine's own write to
// the cache disk: ENOSPC (or EDQUOT) starts a pass.
func noteCacheWriteError(err error) {
	if errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		cacheJanitor.send(janitorTriggerENOSPC)
	}
}

// janitorOutcome is what one janitor pass did.
type janitorOutcome struct {
	ran         bool
	freedBytes  uint64
	units       uint64
	short       bool
	shortfall   *cacheShortfall
	freeAfter   uint64
	storesAfter uint64
}

// janitorPassRecord is one janitor pass as GET /micropod/caches reports it
// (janitor.recent) and the engine log says it: what started it, what it aimed
// for, what it freed (live trims of units in use among it), what it skipped
// and why, and how long it took.
type janitorPassRecord struct {
	Unix       int64  `json:"unix"`
	Trigger    string `json:"trigger"`
	DurationMs int64  `json:"durationMs"`
	// TargetFreeBytes is the free space it aimed for (under pressure), and
	// TargetStoresBytes the stores' total (over the ceiling: its low water).
	TargetFreeBytes   uint64 `json:"targetFreeBytes,omitempty"`
	TargetStoresBytes uint64 `json:"targetStoresBytes,omitempty"`
	FreedBytes        uint64 `json:"freedBytes"`
	FreedFiles        uint64 `json:"freedFiles"`
	LiveTrimmedBytes  uint64 `json:"liveTrimmedBytes,omitempty"`
	Units             uint64 `json:"units"`
	// Skipped is what its last round left, by why (pinInUse,
	// pinInUseRecent, pinDirty, pinProtected).
	Skipped    map[string]evictionCount `json:"skipped,omitempty"`
	ShortBytes uint64                   `json:"shortBytes,omitempty"`
	// StoppedBy: time-budget (eviction.passBudgetSeconds) or canceled when
	// the pass ended before its targets for that.
	StoppedBy      string `json:"stoppedBy,omitempty"`
	FreeAfterBytes uint64 `json:"freeAfterBytes"`
	// ReclaimedBytes: what the reclaim after the pass discarded for the Mac
	// to free (caches_reclaim_linux.go), when one ran.
	ReclaimedBytes uint64 `json:"reclaimedBytes,omitempty"`
}

// janitorPassesMax bounds janitor.recent in GET /micropod/caches.
const janitorPassesMax = 32

// recordJanitorRun keeps one pass's record (janitor.recent).
func (m *cacheMetrics) recordJanitorRun(r janitorPassRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.janitor) >= janitorPassesMax {
		copy(m.janitor, m.janitor[1:])
		m.janitor = m.janitor[:janitorPassesMax-1]
	}
	m.janitor = append(m.janitor, r)
}

// noteJanitorReclaim gives the record of the pass that started a reclaim
// (by its start and trigger) what the reclaim discarded.
func (m *cacheMetrics) noteJanitorReclaim(unix int64, trigger string, bytes uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.janitor) - 1; i >= 0; i-- {
		if m.janitor[i].Unix == unix && m.janitor[i].Trigger == trigger {
			m.janitor[i].ReclaimedBytes = bytes
			return
		}
	}
}

// janitorPasses is the latest passes, oldest first.
func (m *cacheMetrics) janitorPasses() []janitorPassRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]janitorPassRecord(nil), m.janitor...)
}

// recordLiveTrim counts one live trim (cache_live_trims and the bytes and
// files it took).
func (m *cacheMetrics) recordLiveTrim(bytes, files uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.liveTrims++
	m.liveTrimmedBytes += bytes
	m.liveTrimmedFiles += files
}

// recordLiveTrimSafety counts what a live trim's guards did: entries put
// back from quarantine (cache_live_trim_restored), entries a view copied up
// as they went (cache_live_trim_orphans: each is an EIO in that view), trims
// stopped because their holders changed (cache_live_trim_stopped) and
// dentry-cache drops (cache_live_trim_drops).
func (m *cacheMetrics) recordLiveTrimSafety(o liveTrimOutcome) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.liveTrimRestored += o.restored
	m.liveTrimOrphans += o.orphans
	m.liveTrimDrops += uint64(o.drops)
	if o.stopped != "" {
		m.liveTrimStopped++
	}
}

// hasExpiredCacheUnit reports whether any unit's metadata timestamp is older
// than maxAgeDays using only .meta/<scope>/<unit>.used stat calls (no store
// directory walks).
func hasExpiredCacheUnit(maxAgeDays int) bool {
	if maxAgeDays <= 0 {
		return false
	}
	cutoff := cacheClock.cutoff(time.Duration(maxAgeDays) * 24 * time.Hour).Unix()
	_, units := discoverCacheUnits()
	for _, u := range units {
		if u.LastUsedUnix > 0 && u.LastUsedUnix < cutoff {
			return true
		}
	}
	return false
}

// cacheEffectiveMaxBytes dynamically bounds pol.MaxBytes to what fits on the
// cache disk alongside its low-water target free space (cacheTargetFree) and
// the sealed Go store (sealedBytes). When the cache disk grows online or on
// restart, total rises and the effective ceiling automatically expands back up
// to pol.MaxBytes without static config edits.
func cacheEffectiveMaxBytes(pol cachePolicy, total, sealedBytes uint64) uint64 {
	if pol.MaxBytes == 0 || total == 0 {
		return pol.MaxBytes
	}
	overhead := cacheTargetFree(pol, total) + sealedBytes
	if overhead >= total {
		return min(pol.MaxBytes, 256<<20)
	}
	headroom := total - overhead
	if headroom < pol.MaxBytes {
		return max(headroom, min(pol.MaxBytes, 256<<20))
	}
	return pol.MaxBytes
}

func currentSealedStoreBytes() uint64 {
	if _, err := os.Stat(sealedRoot()); err != nil {
		return 0
	}
	return measureSealedUsage().bytes
}

// janitorHasWork reports whether a pass could find anything to do without
// measuring the stores: the disk under its low-water target (warn or reserve),
// a scope cap, an aged-out unit (checked cheaply from .meta timestamps), disk
// usage exceeding the effective store budget, or a unit that may be over its
// cap. Because whole-disk used bytes is an upper bound on store bytes,
// used <= effectiveMax guarantees the budget is not exceeded without walking
// 500k+ cache files every timer tick.
func (s *dockerEngine) janitorHasWork(pol cachePolicy, total, free uint64, diskOK bool) bool {
	if diskOK && free < cacheTargetFree(pol, total) {
		return true
	}
	evp := pol.eviction()
	for _, o := range evp.Scopes {
		if o.CapBytes != nil && *o.CapBytes > 0 {
			return true
		}
	}
	if pol.MaxAgeDays > 0 && hasExpiredCacheUnit(pol.MaxAgeDays) {
		return true
	}
	if !diskOK {
		return pol.MaxBytes > 0
	}
	used := total - min(total, free)
	effectiveMax := cacheEffectiveMaxBytes(pol, total, currentSealedStoreBytes())
	if effectiveMax > 0 && used > effectiveMax {
		return true
	}
	smallest := uint64(math.MaxUint64)
	for _, kind := range allCacheKinds() {
		if c, _ := cacheUnitCap(pol, total, kind); c > 0 {
			smallest = min(smallest, c)
		}
	}
	if used <= smallest {
		return false // no unit can hold more than the whole disk does
	}
	m, ok := s.cacheMeasured.lastWalk()
	if !ok || m.overCap || time.Since(m.at) > janitorRemeasureEvery {
		return true
	}
	return used > m.used+janitorRegrowBytes
}

// janitorRegrowBytes is how much the cache disk's used bytes may grow since a
// measurement that found no unit over its cap before the janitor measures
// again (tests shorten it).
var janitorRegrowBytes uint64 = 1 << 30

const (
	// janitorRemeasureEvery is the longest the janitor goes without
	// measuring the stores while a unit could be over its cap.
	janitorRemeasureEvery = time.Hour
	// janitorBackoffMax bounds how far a timer pass that freed nothing
	// stretches the next interval (2^n times it).
	janitorBackoffMax = 3
)

// withIdleIO runs walk with the calling thread in the idle I/O class, so it
// waits for every other request to the disk. mq-deadline, the default
// scheduler of a one-queue virtio-blk disk, honours I/O priority classes
// (Linux 5.14 and later, with aging so idle requests are not starved); with
// no scheduler (none) the call succeeds and changes nothing.
//
// Only measurement walks run this way, never with a unit lock or the
// maintenance lock held: under build I/O an idle-class holder can be
// delayed by seconds, while a container start gives up its cache after
// 100 ms and a requested trim answers 503 after 10 s. The goroutine keeps
// its thread for the walk; the thread's class is put back after, and if
// that fails the goroutine stays locked to it, so the thread exits with the
// goroutine instead of going back to Go's pool in the idle class.
func withIdleIO(walk func()) {
	runtime.LockOSThread()
	prev, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, ioprioWhoProcess, 0, 0)
	if errno == 0 {
		_, _, errno = unix.Syscall(unix.SYS_IOPRIO_SET, ioprioWhoProcess, 0, ioprioClassIdle<<ioprioClassShift)
	}
	if errno != 0 {
		runtime.UnlockOSThread()
		log.Printf("cache janitor: idle I/O class: %v (the walk runs at the default class)", errno)
		walk()
		return
	}
	defer func() {
		if _, _, errno := unix.Syscall(unix.SYS_IOPRIO_SET, ioprioWhoProcess, 0, prev); errno != 0 {
			log.Printf("cache janitor: restore I/O class: %v (the thread ends with its goroutine)", errno)
			return
		}
		runtime.UnlockOSThread()
	}()
	walk()
}

// ioprio_get/ioprio_set: IOPRIO_WHO_PROCESS with 0 is the calling thread.
const ioprioWhoProcess, ioprioClassIdle, ioprioClassShift = 1, 3, 13

// runCacheJanitorPass runs one janitor pass: age, caps, budget and, when the
// cache disk is below its reserve, free space, in rounds (pruneCaches) until
// the targets are met, a round evicted all it could, the pass's time budget
// (eviction.passBudgetSeconds) ran out or ctx ends. Over the ceiling it trims
// the stores to their low water (eviction.lowWaterPct), and under pressure the
// disk to its target free space (cacheTargetFree), so the next write does not
// start another pass.
func (s *dockerEngine) runCacheJanitorPass(ctx context.Context, trigger string) janitorOutcome {
	var out janitorOutcome
	pol := s.cachePolicy.get()
	if cacheDiskUnavailable() != "" {
		return out
	}
	total, free, diskOK := cacheDiskSpace()
	inodesTotal, inodesFree, inodesOK := cacheDiskInodes()
	inodePressure := inodesOK && cacheInodesCritical(inodesTotal, inodesFree)
	enospc := trigger == janitorTriggerENOSPC
	reserve := cacheDiskReserve(pol, total)
	target := cacheTargetFree(pol, total)
	criticalPressure := (diskOK && free < reserve) || inodePressure || enospc
	warnPressure := diskOK && free < target
	pressure := criticalPressure || warnPressure
	if !inodePressure && !enospc && !s.janitorHasWork(pol, total, free, diskOK) {
		if trigger == janitorTriggerTimer {
			sweepIdleEmptyCacheUnits(time.Now(), emptyIdleUnitRetention)
		}
		return out
	}
	evp := pol.eviction()
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, evp.passBudget())
	defer cancel()
	s.janitorClock.run(true)
	defer s.janitorClock.run(false)
	started := time.Now()
	rec := janitorPassRecord{Unix: started.Unix(), Trigger: trigger}
	if pressure {
		rec.TargetFreeBytes = target
	}
	out.ran = true
	partial := true
	var last cachePruneResult
	var snap *cacheInspection // one walk of the stores per pass
	stores := uint64(math.MaxUint64)
	effectiveMax := cacheEffectiveMaxBytes(pol, total, currentSealedStoreBytes())
	lowWater := evp.lowWater(effectiveMax)
	for round := 0; round < janitorMaxRounds && ctx.Err() == nil; round++ {
		var freeNeed uint64
		if pressure && diskOK && free < target {
			freeNeed = target - free
		} else if round == 0 && (inodePressure || enospc) {
			// Inode exhaustion or an explicit ENOSPC kick with bytes still
			// above reserve must still evict cold files/units to free inodes.
			if reserve > 0 {
				freeNeed = reserve
			} else if total > 0 {
				freeNeed = max(total/10, 64<<20)
			} else {
				freeNeed = 1 << 30
			}
		}
		var ageSecs int64
		if round == 0 {
			ageSecs = int64(pol.MaxAgeDays) * 86400
		}
		overBudget := effectiveMax > 0 && (round == 0 || stores > lowWater)
		if round > 0 && freeNeed == 0 && !overBudget {
			break
		}
		req := cachePruneRequest{
			OlderThanSecs:  ageSecs,
			PartialGoBuild: &partial,
			MaxUnits:       janitorMaxUnitsPerSweep,
			Reason:         "janitor",
			freeBytes:      freeNeed,
			janitor:        true,
			snap:           snap,
		}
		if overBudget {
			req.MaxBytes, req.lowWater = effectiveMax, lowWater
			if round > 0 {
				req.MaxBytes = lowWater // carry on to the low water it set out for
			}
			rec.TargetStoresBytes = lowWater
		}
		res, err := s.pruneCaches(ctx, req, 0)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("cache janitor (%s) sweep failed: %v", trigger, err)
			}
			break
		}
		last = res
		snap = res.after
		stores = res.AfterBytes
		out.freedBytes += res.FreedBytes
		out.units += res.EvictedUnits
		rec.FreedFiles += res.FreedFiles
		rec.LiveTrimmedBytes += res.LiveTrimmedBytes
		rec.Skipped = res.Skipped
		total, free, diskOK = cacheDiskSpace()
		if !res.CapReached {
			break // the round took everything it could
		}
	}
	// Bound the built-in dependency proxy cache directory (caches/proxy) so it
	// stays under its cap (min(4 GiB, 15% of disk), 1 GiB under warn pressure,
	// or 256 MiB under critical free-space/ENOSPC pressure). Skip the full proxy
	// tree walk on non-pressure passes when nothing was fetched since the last check.
	if proxyCap := uint64(depProxyDefaultMaxSize); diskOK && total > 0 {
		if pctCap := total * 15 / 100; pctCap < proxyCap {
			proxyCap = pctCap
		}
		if pressure {
			criticalFree := pol.MinFreeBytes > 0 && free < pol.MinFreeBytes
			if enospc || inodePressure || criticalFree {
				proxyCap = min(proxyCap, 256<<20)
			} else {
				proxyCap = min(proxyCap, 1<<30)
			}
		}
		shouldWalkProxy := pressure
		var fetchedNow uint64
		if builtinDepproxy != nil {
			fetchedNow = builtinDepproxy.bytesFetched.Load()
			if !s.depProxyPrunedOnce.Load() || fetchedNow != s.depProxyPrunedBytes.Load() {
				shouldWalkProxy = true
			}
		} else {
			shouldWalkProxy = true
		}
		if shouldWalkProxy {
			if fb, ff := pruneDepProxyCache(filepath.Join(cacheRoot, "proxy"), proxyCap); fb > 0 {
				out.freedBytes += fb
				rec.FreedFiles += ff
				cacheReclaim.noteFreed(fb)
			}
			if builtinDepproxy != nil {
				s.depProxyPrunedBytes.Store(fetchedNow)
				s.depProxyPrunedOnce.Store(true)
			}
		}
	}
	out.freeAfter, out.storesAfter = free, stores
	rec.FreedBytes, rec.Units, rec.FreeAfterBytes = out.freedBytes, out.units, free
	rec.ShortBytes = last.ShortBytes
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		rec.StoppedBy = "time-budget"
	} else if ctx.Err() != nil {
		rec.StoppedBy = "canceled"
	}
	rec.DurationMs = time.Since(started).Milliseconds()
	s.metrics.cache.recordJanitorRun(rec)
	// After the pass and outside its locks, on a goroutine of its own: the
	// Mac gets back what it freed, and the pass's record says so when done.
	s.janitorReclaim(outer, func(n uint64) { s.metrics.cache.noteJanitorReclaim(rec.Unix, rec.Trigger, n) })
	if out.freedBytes > 0 || out.units > 0 {
		live := ""
		if rec.LiveTrimmedBytes > 0 {
			live = fmt.Sprintf(", %d of them live-trimmed from units in use", rec.LiveTrimmedBytes)
		}
		log.Printf("cache janitor (%s) freed %d bytes (%d units%s; cache disk %d bytes free, reserve %d) in %d ms", trigger, out.freedBytes, out.units, live, free, reserve, rec.DurationMs)
	}
	if rec.StoppedBy == "time-budget" {
		log.Printf("cache janitor (%s): the pass reached its %s time budget with %d bytes still to free; the next pass goes on", trigger, evp.passBudget(), last.ShortBytes)
	}
	if last.ShortBytes == 0 || (!criticalPressure && !(effectiveMax > 0 && stores > effectiveMax)) {
		s.metrics.cache.recordJanitorPass(trigger, nil)
		if last.ShortBytes == 0 {
			cacheJanitor.setHeld(nil)
			s.janitorReport(nil)
		}
		return out
	}
	short := &cacheShortfall{
		Unix:         time.Now().Unix(),
		Trigger:      trigger,
		NeedBytes:    last.NeedBytes,
		ShortBytes:   last.ShortBytes,
		FreeBytes:    free,
		ReserveBytes: reserve,
		ShareBytes:   last.ScopeShareBytes,
		StoresBytes:  last.AfterBytes,
		Held:         slices.Clone(last.Held),
		StoppedBy:    rec.StoppedBy,
	}
	if last.Pressure {
		short.TargetFreeBytes = target
	}
	if _, err := os.Stat(sealedRoot()); err == nil {
		short.SealedBytes = measureSealedUsage().bytes
	}
	if used := total - min(total, free); used > short.StoresBytes+short.SealedBytes {
		short.OtherBytes = used - short.StoresBytes - short.SealedBytes
	}
	out.short, out.shortfall = true, short
	s.metrics.cache.recordJanitorPass(trigger, short)
	cacheJanitor.setHeld(short.Held)
	s.janitorReport(short)
	return out
}

// janitorReport logs a shortfall once: again only when who holds it changed,
// or janitorReportEvery later; and once when it is over.
func (s *dockerEngine) janitorReport(short *cacheShortfall) {
	s.janitorLog.Lock()
	defer s.janitorLog.Unlock()
	if short == nil {
		if s.janitorLog.key != "" {
			log.Printf("cache janitor: the shortfall is over")
		}
		s.janitorLog.key = ""
		return
	}
	key := shortfallKey(short)
	if key == s.janitorLog.key && time.Since(s.janitorLog.at) < janitorReportEvery {
		return
	}
	s.janitorLog.key, s.janitorLog.at = key, time.Now()
	log.Printf("cache janitor (%s): %s", short.Trigger, describeShortfall(short))
}

// shortfallKey is who holds a shortfall, in GiB, to tell a new one from the
// same one again.
func shortfallKey(short *cacheShortfall) string {
	var parts []string
	for _, h := range short.Held {
		parts = append(parts, fmt.Sprintf("%s:%s:%d:%d:%d", h.Scope, strings.Join(h.Units, ","), (h.InUseBytes+h.DirtyBytes)>>30, h.OverShareBytes>>30, h.ProtectedBytes>>30))
	}
	return strings.Join(parts, ";")
}

// describeShortfall is the log line of a shortfall.
func describeShortfall(short *cacheShortfall) string {
	gib := func(b uint64) string {
		if b < 1<<30 {
			return fmt.Sprintf("%.0f MiB", float64(b)/(1<<20))
		}
		return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "could not free %s of the %s it needed (cache disk %s free, reserve %s", gib(short.ShortBytes), gib(short.NeedBytes), gib(short.FreeBytes), gib(short.ReserveBytes))
	if short.TargetFreeBytes > 0 {
		fmt.Fprintf(&b, ", target %s", gib(short.TargetFreeBytes))
	}
	b.WriteString(")")
	var protected []string
	var protectedBytes uint64
	for _, h := range short.Held { // the largest holders first (pruneCaches)
		if h.InUseBytes+h.DirtyBytes+h.OverShareBytes > 0 {
			fmt.Fprintf(&b, "; %s holds", h.Scope)
			sep := " "
			if h.OverShareBytes > 0 {
				fmt.Fprintf(&b, "%s%s over its share %s", sep, gib(h.OverShareBytes), gib(short.ShareBytes))
				sep = ", "
			}
			if h.InUseBytes > 0 {
				fmt.Fprintf(&b, "%s%s in use", sep, gib(h.InUseBytes))
				sep = ", "
			}
			if h.DirtyBytes > 0 {
				fmt.Fprintf(&b, "%s%s marked by the crash fence", sep, gib(h.DirtyBytes))
			}
			if len(h.Units) > 0 {
				fmt.Fprintf(&b, " (%s)", strings.Join(h.Units, ", "))
			}
		}
		if h.ProtectedBytes > 0 {
			protected = append(protected, h.Scope)
			protectedBytes += h.ProtectedBytes
		}
	}
	if len(protected) > 0 {
		fmt.Fprintf(&b, "; kept %s of %d scopes within their share while another holds its excess", gib(protectedBytes), len(protected))
	}
	fmt.Fprintf(&b, "; scope stores %s, sealed Go store %s, other %s", gib(short.StoresBytes), gib(short.SealedBytes), gib(short.OtherBytes))
	return b.String()
}

// runCacheJanitor runs passes until ctx ends: every eviction.intervalSeconds
// (read again after each pass, so a policy change takes effect without a
// restart), and when the cache disk is below its reserve, an engine write to
// it failed with ENOSPC, or a unit a short pass found held was let go, at most
// one every janitorPressureMinGap (after a pass that freed nothing under
// pressure, the poll alone waits janitorFruitlessGap).
func (s *dockerEngine) runCacheJanitor(ctx context.Context) {
	// Its measurement walks run in the idle I/O class (withIdleIO, before
	// the maintenance lock); its removals at the default class.
	interval := s.cachePolicy.get().eviction().interval()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	s.janitorClock.set(time.Now().Add(interval))
	poll := time.NewTicker(janitorPressurePoll)
	defer poll.Stop()
	var last time.Time
	fruitless := false
	pending := ""
	// backoff stretches the timer after passes that freed nothing (2^n the
	// interval), and resets when one frees something, the policy's interval
	// changes or the disk's used bytes move by janitorRegrowBytes.
	backoff := 0
	var usedAtBackoff uint64
	diskUsed := func() uint64 {
		total, free, _ := cacheDiskSpace()
		return total - min(total, free)
	}
	run := func(trigger string) janitorOutcome {
		out := s.runCacheJanitorPass(ctx, trigger)
		last, pending = time.Now(), ""
		fruitless = out.short && out.freedBytes == 0 && out.units == 0
		return out
	}
	rearm := func() {
		interval = s.cachePolicy.get().eviction().interval()
		next := interval << backoff
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(next)
		s.janitorClock.set(time.Now().Add(next))
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			out := run(janitorTriggerTimer)
			switch {
			case out.ran && out.freedBytes == 0 && out.units == 0:
				backoff = min(backoff+1, janitorBackoffMax)
				usedAtBackoff = diskUsed()
			case out.freedBytes > 0 || out.units > 0:
				backoff = 0
			}
			rearm()
		case why := <-cacheJanitor.kick:
			// Never drop an explicit ENOSPC kick: inode exhaustion or a burst
			// write can hit ENOSPC while free bytes briefly read above reserve.
			if why != janitorTriggerENOSPC && !cacheDiskLow(s.cachePolicy.get()) {
				continue
			}
			if time.Since(last) < janitorPressureMinGap {
				pending = why // the poll runs it once the gap has passed
				continue
			}
			run(why)
		case <-poll.C:
			cacheClock.observe()       // a forward step of the wall clock (the Mac slept)
			s.janitorReclaim(ctx, nil) // what requested passes freed
			s.janitorOSDiskReclaim(ctx)
			if iv := s.cachePolicy.get().eviction().interval(); iv != interval {
				backoff = 0
				rearm() // the policy changed the interval
			} else if backoff > 0 {
				if used := diskUsed(); used > usedAtBackoff+janitorRegrowBytes || used+janitorRegrowBytes < usedAtBackoff {
					backoff = 0
					rearm()
				}
			}
			if !cacheDiskLow(s.cachePolicy.get()) {
				fruitless, pending = false, ""
				continue
			}
			gap := janitorPressureMinGap
			if fruitless && pending == "" {
				gap = janitorFruitlessGap
			}
			if time.Since(last) < gap {
				continue
			}
			trigger := janitorTriggerPressure
			if pending != "" {
				trigger = pending
			}
			run(trigger)
		}
	}
}
