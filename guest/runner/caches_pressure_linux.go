package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// The pressure signal: the cache disk's state for whoever admits work by its
// free space (a CI agent's admission gate), told apart from "full of cache a
// pass can take back" and "full and stuck", and the janitor's own schedule.

// Pressure states (cachePressure.State).
const (
	pressureOK       = "ok"
	pressureWarn     = "warn"
	pressureCritical = "critical"
)

// Why a unit's bytes are pinned (cachePinned.Reason, the skip reasons of a
// prune and of a janitor pass).
const (
	// In use, and its kind may not be trimmed while in use (or live trim is
	// off, or a holder keeps it out of live trim).
	pinInUse = "in-use"
	// In use and live-trimmable: entries used within the live-trim idle age.
	pinInUseRecent = "in-use-recent"
	// Marked by the crash fence (a writer may have left unsynced entries).
	pinDirty = "dirty"
	// The policy protects its scope.
	pinProtected = "protected"
	// New entries in a view's upper on the cache disk (a trusted writer's
	// over the sealed store): they reach the store when its container exits,
	// and nothing frees them before.
	pinViewUpper = "view-upper"
	// Idle, but over its cap with nothing the cap may take: a Go build
	// cache whose entries were all used within the idle age, or another
	// kind used within capIdleSeconds. A pass that must free space still
	// may.
	pinRecent = "recent"
)

// cachePressure is the cache disk's state by the policy's thresholds.
type cachePressure struct {
	// State is ok, warn (free space below the low-water target, or the
	// stores over the ceiling) or critical (free space below the floor:
	// minFreeBytes, at least 5 % and 2 GiB; the janitor is already at it).
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// The cache disk now.
	TotalBytes uint64 `json:"totalBytes"`
	FreeBytes  uint64 `json:"freeBytes"`
	// Inode counts on the cache disk (omitted when unavailable, e.g. synthetic
	// test statfs). Small-file build/npm caches can exhaust ext4 inodes before
	// bytes run out.
	TotalInodes uint64 `json:"totalInodes,omitempty"`
	FreeInodes  uint64 `json:"freeInodes,omitempty"`
	// CriticalFreeBytes is the floor (the janitor starts on its own below
	// it) and WarnFreeBytes the low-water target a pass frees up to.
	CriticalFreeBytes uint64 `json:"criticalFreeBytes"`
	WarnFreeBytes     uint64 `json:"warnFreeBytes"`
	// StoresBytes is what the scopes' stores hold (as last measured) and
	// CeilingBytes the policy's maxBytes (0: none).
	StoresBytes  uint64 `json:"storesBytes"`
	CeilingBytes uint64 `json:"ceilingBytes,omitempty"`
	// ReclaimableBytes is what a pass could free now: idle units neither
	// protected nor marked, and the cold entries live trim could take from
	// units in use (not those a view has copied up). PinnedBytes is the rest
	// of the stores, and what views hold in their uppers on the cache disk
	// (view-upper), by unit in Pinned (largest first, at most
	// pinnedListMax).
	ReclaimableBytes uint64            `json:"reclaimableBytes"`
	PinnedBytes      uint64            `json:"pinnedBytes"`
	PinnedByReason   map[string]uint64 `json:"pinnedByReason,omitempty"`
	Pinned           []cachePinned     `json:"pinned,omitempty"`
	// NeedBytes is what must go for the state to be ok; Stuck says a pass
	// could not free it even taking everything reclaimable.
	NeedBytes uint64 `json:"needBytes,omitempty"`
	Stuck     bool   `json:"stuck"`
	// MeasuredUnix is when the stores were last measured (ReclaimableBytes,
	// PinnedBytes, StoresBytes); the disk's numbers are always now.
	MeasuredUnix int64 `json:"measuredUnix"`
	// Features is cacheFeatures, so a caller of this route alone knows
	// whether the engine takes a trim. They say what the engine can do;
	// LiveTrim says what the policy has on.
	Features []string `json:"features,omitempty"`
	// LiveTrim is the policy's live-trim setting: "on" or "off" (the
	// default).
	LiveTrim string `json:"liveTrim"`
}

// cachePinned is one unit's bytes a pass cannot take now, and why.
type cachePinned struct {
	Scope  string `json:"scope"`
	Unit   string `json:"unit"`
	Bytes  uint64 `json:"bytes"`
	Reason string `json:"reason"`
	// Why says it for a person; a program reads Holders and Containers.
	Why string `json:"why,omitempty"`
	// Holders is who holds the unit when it is in use (feature
	// pinned-holders), as explain's liveTrim.gate counts them
	// (readUnitHolders). Containers are the holding containers the engine
	// knows, oldest first, at most pinnedContainersMax; MoreContainers the
	// rest of them.
	Holders        *cacheHolders          `json:"holders,omitempty"`
	Containers     []cacheHolderContainer `json:"containers,omitempty"`
	MoreContainers int                    `json:"moreContainers,omitempty"`
}

// cacheHolders counts who holds a unit in use: Total its lock's shared
// holders, Foreign those in another process (a scheduler job), Containers
// the holding containers the engine recorded and, of those, Direct (writers
// bound to the store), Views (copy-on-write views) and ReadOnly (bound
// read-only). The engine records containers for the kinds live trim may
// touch (the Go build cache); for another kind Containers is 0 and Total
// still counts every holder.
type cacheHolders struct {
	Total      int `json:"total"`
	Containers int `json:"containers"`
	Views      int `json:"views"`
	Direct     int `json:"direct"`
	ReadOnly   int `json:"readOnly"`
	Foreign    int `json:"foreign"`
}

// cacheHolderContainer is a container holding a pinned unit: its short ID,
// name, when it was created, and the family it counts under (as GET
// /micropod/capacity names it; absent for the host's own).
type cacheHolderContainer struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	CreatedUnix int64  `json:"createdUnix"`
	Owner       string `json:"owner,omitempty"`
}

const (
	pinnedListMax       = 50
	pinnedContainersMax = 16
)

// holdersOfPinned is the pinned item's account of held: the counts, and the
// containers known (who looks a short ID up; nil knows none).
func holdersOfPinned(held unitHolders, who func(string) (cacheHolderContainer, bool)) (*cacheHolders, []cacheHolderContainer, int) {
	counts := &cacheHolders{
		Total: held.total, Containers: len(held.recorded), Views: held.views, Direct: held.direct,
		ReadOnly: held.readOnly, Foreign: held.foreign,
	}
	if who == nil {
		return counts, nil, 0
	}
	var list []cacheHolderContainer
	seen := map[string]bool{}
	for _, h := range held.recorded {
		if c, ok := who(h.who); ok && !seen[c.ID] {
			seen[c.ID] = true
			list = append(list, c)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].CreatedUnix != list[j].CreatedUnix {
			return list[i].CreatedUnix < list[j].CreatedUnix
		}
		return list[i].ID < list[j].ID
	})
	more := 0
	if len(list) > pinnedContainersMax {
		list, more = list[:pinnedContainersMax], len(list)-pinnedContainersMax
	}
	return counts, list, more
}

// holderContainersLocked is a look-up of the engine's containers by short
// ID, for holdersOfPinned. Call with s.mu held.
func (s *dockerEngine) holderContainersLocked() func(string) (cacheHolderContainer, bool) {
	known := make(map[string]cacheHolderContainer, len(s.containers))
	for _, c := range s.containers {
		short := shortID(c.ID)
		known[short] = cacheHolderContainer{ID: short, Name: c.Name, CreatedUnix: c.Created.Unix(), Owner: s.familyOfLocked(c)}
	}
	return func(short string) (cacheHolderContainer, bool) {
		if short == "" {
			return cacheHolderContainer{}, false
		}
		c, ok := known[short]
		return c, ok
	}
}

// forViewer is p as viewer may read it: the holding containers' families
// only on the machine's own socket (a job's socket is refused every
// /micropod route anyway).
func (p cachePressure) forViewer(viewer string) cachePressure {
	if viewer == "" {
		return p
	}
	pinned := make([]cachePinned, len(p.Pinned))
	for i, pin := range p.Pinned {
		if len(pin.Containers) > 0 {
			cs := append([]cacheHolderContainer(nil), pin.Containers...)
			for j := range cs {
				cs[j].Owner = ""
			}
			pin.Containers = cs
		}
		pinned[i] = pin
	}
	p.Pinned = pinned
	return p
}

// computeCachePressure classifies the cache disk and splits the measured
// stores into what a pass could free now and what is pinned; who names the
// containers holding a pinned unit (nil: none named).
func computeCachePressure(pol cachePolicy, units []cacheUnitUsage, stores, total, free uint64, diskOK bool,
	who func(string) (cacheHolderContainer, bool)) cachePressure {
	p := cachePressure{
		TotalBytes:   total,
		FreeBytes:    free,
		StoresBytes:  stores,
		CeilingBytes: pol.MaxBytes,
		MeasuredUnix: time.Now().Unix(),
	}
	if diskOK {
		p.CriticalFreeBytes = cacheDiskReserve(pol, total)
		p.WarnFreeBytes = cacheTargetFree(pol, total)
		if inodesTotal, inodesFree, inodesOK := cacheDiskInodes(); inodesOK {
			p.TotalInodes, p.FreeInodes = inodesTotal, inodesFree
		}
	}
	evp := pol.eviction()
	p.LiveTrim = evp.liveTrimState()
	var held unitHolders
	pin := func(u cacheUnitUsage, bytes uint64, reason, why string) {
		if bytes == 0 {
			return
		}
		p.PinnedBytes += bytes
		if p.PinnedByReason == nil {
			p.PinnedByReason = map[string]uint64{}
		}
		p.PinnedByReason[reason] += bytes
		item := cachePinned{Scope: u.Scope, Unit: u.Unit, Bytes: bytes, Reason: reason, Why: why}
		if u.InUse {
			item.Holders, item.Containers, item.MoreContainers = holdersOfPinned(held, who)
		}
		p.Pinned = append(p.Pinned, item)
	}
	for _, u := range units {
		// One read of who holds it, for its gate, its why and its holders.
		held = unitHolders{}
		if u.InUse {
			held = readUnitHolders(u.Scope, u.Unit)
		}
		for _, v := range u.viewUppers {
			who := "a container"
			if v.who != "" {
				who = "container " + v.who
			}
			pin(u, v.bytes, pinViewUpper, fmt.Sprintf("new entries in %s's Go view, outside the store until it exits", who))
		}
		if prot, why := evp.protected(u.Scope); prot {
			pin(u, u.Bytes, pinProtected, why)
			continue
		}
		switch {
		case u.InUse:
			ok, why := evp.liveTrimFor(u.Kind)
			if ok {
				g := liveTrimGateWith(pol, u.Scope, u.Unit, held)
				if ok, why = g.OK, g.Why; ok {
					cold := min(u.ColdBytes, u.Bytes)
					p.ReclaimableBytes += cold
					pin(u, u.Bytes-cold, pinInUseRecent, fmt.Sprintf("used within the live-trim idle age (%s)", shortDuration(evp.liveTrimIdle())))
					continue
				}
			}
			pin(u, u.Bytes, pinInUse, inUseWhyOf(held, why))
		case u.Dirty:
			pin(u, u.Bytes, pinDirty, "marked by the crash fence until its writers' data is synced")
		default:
			p.ReclaimableBytes += u.Bytes
		}
	}
	sort.Slice(p.Pinned, func(i, j int) bool {
		if p.Pinned[i].Bytes != p.Pinned[j].Bytes {
			return p.Pinned[i].Bytes > p.Pinned[j].Bytes
		}
		return p.Pinned[i].Scope+"/"+p.Pinned[i].Unit < p.Pinned[j].Scope+"/"+p.Pinned[j].Unit
	})
	if len(p.Pinned) > pinnedListMax {
		p.Pinned = p.Pinned[:pinnedListMax]
	}
	p.classify(pol)
	return p
}

// classify sets State, Reason, NeedBytes and Stuck from the disk's numbers and
// the measured breakdown.
func (p *cachePressure) classify(pol cachePolicy) {
	var reasons []string
	p.State, p.NeedBytes = pressureOK, 0
	if p.TotalBytes > 0 && p.FreeBytes < p.WarnFreeBytes {
		p.NeedBytes = p.WarnFreeBytes - p.FreeBytes
	}
	if p.CeilingBytes > 0 && p.StoresBytes > p.CeilingBytes {
		low := pol.eviction().lowWater(p.CeilingBytes)
		p.NeedBytes = max(p.NeedBytes, p.StoresBytes-low)
		reasons = append(reasons, fmt.Sprintf("the stores hold %s, over the %s ceiling", gibs(p.StoresBytes), gibs(p.CeilingBytes)))
	}
	switch {
	case p.TotalBytes > 0 && p.FreeBytes < p.CriticalFreeBytes:
		p.State = pressureCritical
		reasons = append([]string{fmt.Sprintf("%s free, under the %s floor", gibs(p.FreeBytes), gibs(p.CriticalFreeBytes))}, reasons...)
	case cacheInodesCritical(p.TotalInodes, p.FreeInodes):
		p.State = pressureCritical
		reasons = append([]string{fmt.Sprintf("%d/%d inodes free (<%d%%)", p.FreeInodes, p.TotalInodes, cacheInodeCriticalPct)}, reasons...)
	case p.NeedBytes > 0:
		p.State = pressureWarn
		if p.FreeBytes < p.WarnFreeBytes {
			reasons = append([]string{fmt.Sprintf("%s free, under the %s low-water target", gibs(p.FreeBytes), gibs(p.WarnFreeBytes))}, reasons...)
		}
	case cacheInodesWarn(p.TotalInodes, p.FreeInodes):
		p.State = pressureWarn
		reasons = append([]string{fmt.Sprintf("%d/%d inodes free (<%d%%)", p.FreeInodes, p.TotalInodes, cacheInodeWarnPct)}, reasons...)
	}
	p.Stuck = p.State != pressureOK && p.ReclaimableBytes < p.NeedBytes
	if p.Stuck {
		reasons = append(reasons, fmt.Sprintf("only %s can be freed now (%s pinned)", gibs(p.ReclaimableBytes), gibs(p.PinnedBytes)))
	} else if p.State != pressureOK {
		reasons = append(reasons, fmt.Sprintf("%s can be freed now", gibs(p.ReclaimableBytes)))
	}
	p.Reason = strings.Join(reasons, "; ")
}

func gibs(b uint64) string {
	if b < 1<<30 {
		return fmt.Sprintf("%.0f MiB", float64(b)/(1<<20))
	}
	return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
}

// shortDuration is 6h, 90m or 45s.
func shortDuration(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d >= time.Minute && d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	default:
		return fmt.Sprintf("%ds", d/time.Second)
	}
}

// cacheMeasure keeps the last measured pressure, so a caller that polls
// (GET /micropod/caches/pressure) gets the disk's state now without walking
// every store each time.
type cacheMeasure struct {
	mu   sync.Mutex
	last *cachePressure
	walk cacheWalk
	// measuring is held by a measurement GET /micropod/caches/pressure asked
	// for (?measure=1): one at a time.
	measuring sync.Mutex
}

// cacheWalk is what the last walk of the stores found that the janitor
// decides by without walking again: when, the disk's used bytes then, and
// whether any unit was over its cap.
type cacheWalk struct {
	at      time.Time
	used    uint64
	overCap bool
}

func (m *cacheMeasure) store(p cachePressure, w cacheWalk) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last = &p
	m.walk = w
}

// lastWalk is the last walk of the stores; false before the first.
func (m *cacheMeasure) lastWalk() (cacheWalk, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.walk, !m.walk.at.IsZero()
}

// measureMinGap is how recent a measurement GET
// /micropod/caches/pressure?measure=1 answers with instead of walking again.
const measureMinGap = 30 * time.Second

// refresh is the last measurement with the disk's free space read now and
// the state classified again; false before anything was measured.
func (m *cacheMeasure) refresh(pol cachePolicy) (cachePressure, bool) {
	m.mu.Lock()
	var p cachePressure
	ok := m.last != nil
	if ok {
		p = *m.last
		p.Pinned = append([]cachePinned(nil), m.last.Pinned...)
	}
	m.mu.Unlock()
	if !ok {
		return p, false
	}
	if total, free, diskOK := cacheDiskSpace(); diskOK {
		p.TotalBytes, p.FreeBytes = total, free
		p.CriticalFreeBytes, p.WarnFreeBytes = cacheDiskReserve(pol, total), cacheTargetFree(pol, total)
		if inodesTotal, inodesFree, inodesOK := cacheDiskInodes(); inodesOK {
			p.TotalInodes, p.FreeInodes = inodesTotal, inodesFree
		}
	}
	p.CeilingBytes = pol.MaxBytes
	p.LiveTrim = pol.eviction().liveTrimState()
	p.classify(pol)
	return p, true
}

// janitorClock is when the janitor's timer fires next and whether a pass
// runs now.
type janitorClock struct {
	mu      sync.Mutex
	next    time.Time
	running bool
}

func (c *janitorClock) set(next time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next = next
}

func (c *janitorClock) run(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running = on
}

func (c *janitorClock) get() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.next, c.running
}

// cacheJanitorState is the janitor in GET /micropod/caches: its schedule, when
// it runs next, whether a pass runs now and its latest passes.
type cacheJanitorState struct {
	IntervalSeconds   int64 `json:"intervalSeconds"`
	PassBudgetSeconds int64 `json:"passBudgetSeconds"`
	NextRunUnix       int64 `json:"nextRunUnix,omitempty"`
	Running           bool  `json:"running"`
	// Last is the latest pass and Recent the latest janitorPassesMax,
	// oldest first.
	Last   *janitorPassRecord  `json:"last,omitempty"`
	Recent []janitorPassRecord `json:"recent,omitempty"`
	// LastReclaim is the latest reclaim of freed space for the Mac, the
	// janitor's or a requested one (caches_reclaim_linux.go).
	LastReclaim *cacheReclaimRecord `json:"lastReclaim,omitempty"`
}

func (s *dockerEngine) janitorState(pol cachePolicy) cacheJanitorState {
	evp := pol.eviction()
	st := cacheJanitorState{
		IntervalSeconds:   int64(evp.interval() / time.Second),
		PassBudgetSeconds: int64(evp.passBudget() / time.Second),
	}
	next, running := s.janitorClock.get()
	if !next.IsZero() {
		st.NextRunUnix = next.Unix()
	}
	st.Running = running
	st.Recent = s.metrics.cache.janitorPasses()
	st.LastReclaim = s.metrics.cache.latestReclaim()
	if n := len(st.Recent); n > 0 {
		last := st.Recent[n-1]
		st.Last = &last
	}
	return st
}

// cacheUnitExplain is why one unit is or is not evictable now (GET
// /micropod/caches/explain).
type cacheUnitExplain struct {
	Usage cacheUnitUsage `json:"usage"`
	// Evictable is what a pass may do to it now: "whole" (idle), "trim"
	// (idle Go build cache: oldest entries first), "live-trim" (in use: its
	// cold entries), or "no".
	Evictable string   `json:"evictable"`
	Summary   string   `json:"summary"`
	Reasons   []string `json:"reasons"`
	// LiveTrim is the kind's rule and the policy's word on it; Gate who
	// holds the unit and whether that lets a live trim in (in use only).
	LiveTrim struct {
		Kind        bool          `json:"kind"`
		KindWhy     string        `json:"kindWhy"`
		Policy      bool          `json:"policy"`
		PolicyWhy   string        `json:"policyWhy,omitempty"`
		IdleSeconds int64         `json:"idleSeconds"`
		Gate        *liveTrimGate `json:"gate,omitempty"`
	} `json:"liveTrim"`
	CapFrom      string `json:"capFrom,omitempty"`
	ProtectedBy  string `json:"protectedBy,omitempty"`
	Priority     int    `json:"priority"`
	ScopeCap     uint64 `json:"scopeCapBytes,omitempty"`
	MaxAgeDays   int    `json:"maxAgeDays,omitempty"`
	AgeEvictable bool   `json:"ageEvictable,omitempty"`
}

// explainCacheUnit measures one unit and says why it is or is not evictable.
func (s *dockerEngine) explainCacheUnit(scope, unit string) (cacheUnitExplain, error) {
	var out cacheUnitExplain
	if why := cacheDiskUnavailable(); why != "" {
		return out, fail(http.StatusServiceUnavailable, "no shared caches this boot: "+why)
	}
	kind, _, ok := parseCacheUnit(unit)
	if !scopeName.MatchString(scope) || !ok {
		return out, fail(400, fmt.Sprintf("%q is not a scope/unit (a scope name and a cache kind, such as myproject/gobuild or myproject/pip.u1000)", scope+"/"+unit))
	}
	pol := s.cachePolicy.get()
	evp := pol.eviction()
	var u *cacheUnitUsage
	_, units := discoverCacheUnits()
	for i := range units {
		if units[i].Scope == scope && units[i].Unit == unit {
			u = &units[i]
		}
	}
	if u == nil {
		return out, fail(404, fmt.Sprintf("no cache unit %s/%s (`micropod cache ls` lists them)", scope, unit))
	}
	u.LiveTrim, out.LiveTrim.PolicyWhy = evp.liveTrimFor(kind)
	var protectedBy string
	u.Protected, protectedBy = evp.protected(scope)
	var cutoff time.Time
	if u.LiveTrim {
		cutoff = cacheClock.cutoff(evp.liveTrimIdle())
	}
	measureUnit(u, cutoff)
	total, _, _ := cacheDiskSpace()
	c, from := cacheUnitCap(pol, total, kind)
	if c > 0 {
		u.CapBytes, out.CapFrom = c, from
		if u.Bytes > c {
			u.OverCapBytes = u.Bytes - c
		}
	}
	rule := liveTrimRule(kind)
	out.LiveTrim.Kind, out.LiveTrim.KindWhy = rule.ok, rule.why
	out.LiveTrim.Policy = u.LiveTrim
	out.LiveTrim.IdleSeconds = int64(evp.liveTrimIdle() / time.Second)
	out.ProtectedBy = protectedBy
	out.Priority = evp.priority(scope)
	out.ScopeCap = evp.scopeCap(scope)
	out.MaxAgeDays = pol.MaxAgeDays
	if pol.MaxAgeDays > 0 && u.LastUsedUnix > 0 && time.Since(time.Unix(u.LastUsedUnix, 0)) > time.Duration(pol.MaxAgeDays)*24*time.Hour {
		out.AgeEvictable = true
	}
	reasons := []string{}
	add := func(format string, args ...any) { reasons = append(reasons, fmt.Sprintf(format, args...)) }
	switch {
	case u.Protected:
		out.Evictable = "no"
		out.Summary = "protected: no pass evicts or trims it"
		add("its scope is protected by %s (`micropod cache policy --protect-scopes` changes it)", protectedBy)
	case u.InUse && u.LiveTrim:
		g := liveTrimGateFor(pol, scope, unit)
		out.LiveTrim.Gate = &g
		if !g.OK {
			out.Evictable = "no"
			out.Summary = "in use, and no live trim now: " + g.Why
			add("a container holds it, so no pass evicts it whole")
			add("live trim is held off: %s", g.Why)
			break
		}
		out.Evictable = "live-trim"
		out.Summary = fmt.Sprintf("in use; a pass can take the %s of it nobody used for %s", gibs(u.ColdBytes), shortDuration(evp.liveTrimIdle()))
		add("a container holds it, so no pass evicts it whole")
		add("its holders (%d: %d bound to the store, %d views) let a live trim in: %s", g.Holders, g.Direct, g.Views, rule.why)
		add("%s of %s is entries used within the last %s, which stay", gibs(u.Bytes-min(u.Bytes, u.ColdBytes)), gibs(u.Bytes), shortDuration(evp.liveTrimIdle()))
	case u.InUse:
		out.Evictable = "no"
		why := out.LiveTrim.PolicyWhy
		if why == "" {
			why = rule.why
		}
		out.Summary = "in use: nothing of it goes until its containers release it"
		add("%s; it stays whole until they release it (on a CI rig, idle runners that keep it mounted can be recycled)", holdersOf(scope, unit))
		add("it is not trimmed while in use: %s", why)
	case u.Dirty:
		out.Evictable = "no"
		out.Summary = "marked by the crash fence: it goes once its writers' data is synced"
		add("a writer left it marked; the fence clears the mark after a sync, then a pass may take it")
	case kind == "gobuild":
		out.Evictable = "trim"
		out.Summary = "idle: a pass trims its oldest entries first, or evicts it whole for its age"
	default:
		out.Evictable = "whole"
		out.Summary = "idle: a pass may evict it whole"
	}
	for _, v := range u.viewUppers {
		add("%s of new entries are in container %s's Go view, outside the store until it exits: no pass can free them", gibs(v.bytes), v.who)
	}
	if u.OverCapBytes > 0 {
		add("it is %s over its %s cap (%s): every janitor pass takes that back where it can", gibs(u.OverCapBytes), gibs(u.CapBytes), from)
	} else if u.CapBytes > 0 {
		add("its cap is %s (%s)", gibs(u.CapBytes), from)
	}
	if out.AgeEvictable && !u.InUse {
		add("unused for more than maxAgeDays (%d): the next pass evicts it", pol.MaxAgeDays)
	}
	if out.Priority != 0 {
		add("its scope's priority is %d (lower goes first when a pass must free space)", out.Priority)
	}
	out.Reasons = reasons
	out.Usage = *u
	return out, nil
}

func init() { extraRoutes = append(extraRoutes, cachePressureRoutes) }

// cachePressureRoutes serves:
//
//	POST /micropod/caches/trim      one pass to a target (maxBytes or targetFreeBytes),
//	                               narrowed to a scope, tool or unit (handleCacheTrim)
//	POST /micropod/caches/reclaim   discard the cache disk's free space (and the OS
//	                               disk's, with system) so the Mac frees it (handleCacheReclaim)
//	GET /micropod/caches/pressure  the cache disk's state (ok, warn, critical), its
//	                               thresholds, what a pass could free now and what is
//	                               pinned and why: the disk read now, the stores as last
//	                               measured (?measure=1 measures them first)
//	GET /micropod/caches/explain?scope=S&unit=U
//	                               why one unit is or is not evictable now
func cachePressureRoutes(s *dockerEngine, w http.ResponseWriter, r *http.Request, method, p string) (bool, error) {
	switch {
	case p == "micropod/caches/trim" && method == "POST":
		return true, s.handleCacheTrim(w, r)
	case p == "micropod/caches/reclaim" && method == "POST":
		return true, s.handleCacheReclaim(w, r)
	case p == "micropod/caches/pressure" && method == "GET":
		if why := cacheDiskUnavailable(); why != "" {
			return true, fail(http.StatusServiceUnavailable, "no shared caches this boot: "+why)
		}
		pol := s.cachePolicy.get()
		// A measurement walks every store: one at a time, and none when the
		// last is under measureMinGap old; the answer's measuredUnix says
		// how old the stores' numbers are.
		if r.URL.Query().Get("measure") == "1" {
			if w, ok := s.cacheMeasured.lastWalk(); !ok || time.Since(w.at) >= measureMinGap {
				if s.cacheMeasured.measuring.TryLock() {
					s.inspectCaches(true)
					s.cacheMeasured.measuring.Unlock()
				}
			}
		}
		pr, ok := s.cacheMeasured.refresh(pol)
		if !ok {
			// Nothing measured yet this boot: measure now, once; a second
			// caller waits for the first's walk instead of starting its own.
			s.cacheMeasured.measuring.Lock()
			if pr, ok = s.cacheMeasured.refresh(pol); !ok {
				if snap := s.inspectCaches(true); snap.Pressure != nil {
					pr = *snap.Pressure
				}
			}
			s.cacheMeasured.measuring.Unlock()
		}
		pr.Features = cacheFeatures
		writeJSON(w, 200, pr.forViewer(viewerOf(r.Context())))
		return true, nil
	case p == "micropod/caches/explain" && method == "GET":
		q := r.URL.Query()
		scope, unit := q.Get("scope"), q.Get("unit")
		if scope == "" && strings.Contains(unit, "/") {
			scope, unit, _ = strings.Cut(unit, "/")
		}
		out, err := s.explainCacheUnit(scope, unit)
		if err != nil {
			return true, err
		}
		writeJSON(w, 200, out)
		return true, nil
	}
	return false, nil
}
