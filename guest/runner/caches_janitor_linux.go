package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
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

// cacheDiskLow reports whether the cache disk is below its reserve.
func cacheDiskLow(pol cachePolicy) bool {
	if cacheDiskUnavailable() != "" {
		return false
	}
	total, free, ok := cacheDiskSpace()
	return ok && free < cacheDiskReserve(pol, total)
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

// runCacheJanitorPass runs one janitor pass: age, budget and, when the cache
// disk is below its reserve, free space, in rounds (pruneCaches) until the
// targets are met, a round evicted all it could, or ctx ends.
func (s *dockerEngine) runCacheJanitorPass(ctx context.Context, trigger string) janitorOutcome {
	var out janitorOutcome
	pol := s.cachePolicy.get()
	if cacheDiskUnavailable() != "" {
		return out
	}
	total, free, diskOK := cacheDiskSpace()
	reserve := cacheDiskReserve(pol, total)
	target := cacheDiskTargetFree(pol, total)
	pressure := diskOK && free < reserve
	if pol.MaxBytes == 0 && pol.MaxAgeDays == 0 && !pressure {
		return out
	}
	out.ran = true
	partial := true
	var last cachePruneResult
	stores := uint64(math.MaxUint64)
	for round := 0; round < janitorMaxRounds && ctx.Err() == nil; round++ {
		var freeNeed uint64
		if pressure && diskOK && free < target {
			freeNeed = target - free
		}
		var ageSecs int64
		if round == 0 {
			ageSecs = int64(pol.MaxAgeDays) * 86400
		}
		overBudget := pol.MaxBytes > 0 && (round == 0 || stores > pol.MaxBytes)
		if freeNeed == 0 && !overBudget && ageSecs == 0 {
			break
		}
		req := cachePruneRequest{
			OlderThanSecs:  ageSecs,
			PartialGoBuild: &partial,
			MaxUnits:       janitorMaxUnitsPerSweep,
			Reason:         "janitor",
			freeBytes:      freeNeed,
			janitor:        true,
		}
		if overBudget {
			req.MaxBytes = pol.MaxBytes
		}
		res, err := s.pruneCaches(ctx, req, 0)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("cache janitor (%s) sweep failed: %v", trigger, err)
			}
			return out
		}
		last = res
		stores = res.AfterBytes
		out.freedBytes += res.FreedBytes
		out.units += res.EvictedUnits
		total, free, diskOK = cacheDiskSpace()
		if !res.CapReached {
			break // the round took everything it could
		}
	}
	out.freeAfter, out.storesAfter = free, stores
	if out.freedBytes > 0 || out.units > 0 {
		log.Printf("cache janitor (%s) freed %d bytes (%d units; cache disk %d bytes free, reserve %d)", trigger, out.freedBytes, out.units, free, reserve)
	}
	if last.ShortBytes == 0 {
		s.metrics.cache.recordJanitorPass(trigger, nil)
		cacheJanitor.setHeld(nil)
		s.janitorReport(nil)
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

// runCacheJanitor runs passes until ctx ends: every janitorInterval, and when
// the cache disk is below its reserve, an engine write to it failed with
// ENOSPC, or a unit a short pass found held was let go, at most one every
// janitorPressureMinGap (after a pass that freed nothing under pressure, the
// poll alone waits janitorFruitlessGap).
func (s *dockerEngine) runCacheJanitor(ctx context.Context) {
	ticker := time.NewTicker(janitorInterval)
	defer ticker.Stop()
	poll := time.NewTicker(janitorPressurePoll)
	defer poll.Stop()
	var last time.Time
	fruitless := false
	pending := ""
	run := func(trigger string) {
		out := s.runCacheJanitorPass(ctx, trigger)
		last, pending = time.Now(), ""
		fruitless = out.short && out.freedBytes == 0 && out.units == 0
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run(janitorTriggerTimer)
		case why := <-cacheJanitor.kick:
			if !cacheDiskLow(s.cachePolicy.get()) {
				continue
			}
			if time.Since(last) < janitorPressureMinGap {
				pending = why // the poll runs it once the gap has passed
				continue
			}
			run(why)
		case <-poll.C:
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
