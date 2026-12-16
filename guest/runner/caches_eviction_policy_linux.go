package main

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// The eviction policy: the cache policy's "eviction" object, the knobs of the
// janitor beyond the top-level maxBytes (the ceiling), maxAgeDays, minFreeBytes
// and scopeQuotaBytes. Every field is optional; an absent one is its default,
// and the defaults alone keep a cache disk with no configuration out of the
// incident this was built for: one Go build cache that idle CI runners kept
// mounted around the clock grew to 64.6 GiB of a 94 GiB disk, every prune
// skipped it as in use, and the disk filled.
//
//   - unitCapPct / unitCapBytes: no single unit holds more than this (default
//     half the budget: maxBytes, else the cache disk less its reserve). A unit
//     over its cap is taken back to lowWaterPct of it: an idle Go build cache
//     loses only entries unused for the live-trim idle age, so a hot set
//     larger than the cap is never thrashed; any other idle kind is evicted
//     whole, but only when the pass must free space or once it has been idle
//     for capIdleSeconds (default 6 h), so a store used between ephemeral jobs
//     is not wiped and rebuilt every pass; a unit in use only by live trim.
//   - lowWaterPct: a pass that finds the stores over maxBytes trims them to
//     this share of it (default 90 %), so the next write does not start
//     another.
//   - targetFreeBytes: the free space a pass started by the cache disk falling
//     under its reserve (minFreeBytes, at least 5 % and 2 GiB) frees up to
//     (default: the reserve again, at most a tenth of the disk, above it).
//   - liveTrim / liveTrimIdleSeconds: an in-use unit whose tool tolerates it
//     (cacheLiveTrimRules) gives up the entries nobody used within the idle
//     age (default off; idle age 24 h, at least 6 h). A request can only turn
//     it off for its own pass, never on.
//   - intervalSeconds / passBudgetSeconds: how often the janitor looks without
//     being asked (default 5 min), and how long one pass may run (default
//     2 min) before it reports what it left.
//   - protectedScopes: scopes (or name* prefixes) never evicted or trimmed.
//   - scopes: per scope, a standing cap and a priority (lower goes first;
//     default 0).
//   - tools: per tool kind, a cap for each of its units and liveTrim off.
//
// A value out of range is left out (its default applies) and logged: the
// host refuses it before it writes the file, so only a hand-edited file has
// one, and turning caches off or failing the policy closed for it would cost
// every container its caches.
type cacheEvictionPolicy struct {
	UnitCapPct          *int                          `json:"unitCapPct,omitempty"`
	UnitCapBytes        *uint64                       `json:"unitCapBytes,omitempty"`
	LowWaterPct         *int                          `json:"lowWaterPct,omitempty"`
	TargetFreeBytes     *uint64                       `json:"targetFreeBytes,omitempty"`
	LiveTrim            *bool                         `json:"liveTrim,omitempty"`
	LiveTrimIdleSeconds *int64                        `json:"liveTrimIdleSeconds,omitempty"`
	IntervalSeconds     *int64                        `json:"intervalSeconds,omitempty"`
	PassBudgetSeconds   *int64                        `json:"passBudgetSeconds,omitempty"`
	CapIdleSeconds      *int64                        `json:"capIdleSeconds,omitempty"`
	ProtectedScopes     []string                      `json:"protectedScopes,omitempty"`
	Scopes              map[string]cacheScopeOverride `json:"scopes,omitempty"`
	Tools               map[string]cacheToolOverride  `json:"tools,omitempty"`
}

// cacheScopeOverride is one scope's own eviction settings.
type cacheScopeOverride struct {
	// CapBytes is a standing cap on everything the scope holds: a pass trims
	// or evicts its units down to it whatever the budget says.
	CapBytes *uint64 `json:"capBytes,omitempty"`
	// Priority orders scopes when a pass must free space: lower goes first.
	Priority *int `json:"priority,omitempty"`
}

// cacheToolOverride is one tool kind's own eviction settings.
type cacheToolOverride struct {
	// CapBytes caps each unit of the kind (instead of the policy's unit cap).
	CapBytes *uint64 `json:"capBytes,omitempty"`
	// LiveTrim false keeps the kind's in-use units whole (only a kind
	// cacheLiveTrimRules allows can be live-trimmed at all).
	LiveTrim *bool `json:"liveTrim,omitempty"`
}

// The defaults and bounds of the eviction policy (the host's
// HVFMachineCachePolicy.Eviction holds the same numbers).
const (
	defaultUnitCapPct  = 50
	defaultLowWaterPct = 90
	// defaultLiveTrimIdle is how long nobody may have used a Go build-cache
	// entry before a trim takes it from a store in use (or, for a cap, from an
	// idle one). Go's cache contract (cmd/go/internal/cache/cache.go) is that
	// an output Get returned exists until the go command ends and that its
	// own trim leaves anything used in the last day: Go refreshes an entry's
	// mtime when it uses it, but at most once per mtimeInterval (one hour), so
	// an entry hit at T0 has an mtime of T0-1h or later and may be opened
	// later through the action's built file. A go command is safe only if it
	// finishes within the idle age less that hour: 24 h by default, as Go's
	// own rule, and never under 6 h.
	defaultLiveTrimIdle = 24 * time.Hour
	minLiveTrimIdle     = 6 * time.Hour
	maxLiveTrimIdle     = 7 * 24 * time.Hour
	// defaultCapIdle is how long a unit of a kind that cannot be trimmed
	// entry by entry must have gone unused before its cap evicts it whole
	// when the pass has no space to free.
	defaultCapIdle     = 6 * time.Hour
	minCapIdle         = time.Hour
	maxCapIdle         = 30 * 24 * time.Hour
	defaultPassBudget  = 2 * time.Minute
	minPassBudget      = 5 * time.Second
	maxPassBudget      = time.Hour
	minJanitorInterval = 30 * time.Second
	maxJanitorInterval = 24 * time.Hour
	minUnitCapPct      = 5
	minLowWaterPct     = 50
	maxLowWaterPct     = 99
	minUnitCapBytes    = 64 << 20
	maxScopePriority   = 100
)

// cacheLiveTrimRule says whether a unit kind's in-use stores may lose entries
// while a container uses them, and why (cache explain shows the reason).
type cacheLiveTrimRule struct {
	ok  bool
	why string
}

// cacheLiveTrimRules is the live-trim property of every kind in cacheTable.
// Only Go's build cache is live-trimmable: its tool reads a missing entry as a
// miss, refreshes what it uses and trims the same store under running go
// commands itself. Every other store is read in place by the install or
// build that uses it, keeps an index of its own, or runs from it, so it loses
// entries only while nothing holds it.
var cacheLiveTrimRules = map[string]cacheLiveTrimRule{
	"gobuild":      {true, "Go's build cache reads a missing entry as a miss and refreshes the mtime of each entry it uses (at most hourly), and Go itself trims entries unused for days while other go commands use the store, so entries unused for the idle age go while it is in use"},
	"golangcilint": {false, "golangci-lint reads analysis facts and build artifacts across linter passes during a run; its sharded store is partially trimmed entry-by-entry once idle"},
	"sccache":      {false, "sccache's server keeps the store's index in memory and caps the store itself (SCCACHE_CACHE_SIZE, 10 GiB by default); files removed under a running server are not read as misses"},
	"gomod":        {false, "Go's module cache is source a running build reads in place, and nothing records when a module was last used"},
	"npm":          {false, "npm reads content through its index while an install runs; content removed under it fails the install"},
	"pnpm":         {false, "pnpm links or copies files out of its store while an install runs"},
	"yarn":         {false, "yarn reads and writes its cache in place during an install"},
	"yarnberry":    {false, "yarn reads package archives from its cache in place during an install"},
	"pip":          {false, "pip reads wheels and HTTP responses from its cache in place during an install"},
	"uv":           {false, "uv keeps its own locks and indexes over its cache and reads it in place"},
	"cargo":        {false, "cargo reads crates and extracted sources in place during a build"},
	"corepack":     {false, "corepack runs package managers from its store"},
	"maven":        {false, "maven reads its local repository in place during a build"},
	"gradle":       {false, "gradle reads its module cache in place during a build"},
	"bun":          {false, "bun links or copies files out of its cache during an install"},
	"playwright":   {false, "running browsers execute from the store"},
	"swiftpm":      {false, "SwiftPM reads cached git repositories, manifests and binary artifacts in place during package resolution"},
}

// liveTrimRule is the rule of kind (not live-trimmable when unknown).
func liveTrimRule(kind string) cacheLiveTrimRule {
	if r, ok := cacheLiveTrimRules[kind]; ok {
		return r
	}
	return cacheLiveTrimRule{why: "no live-trim rule for this kind"}
}

// parseEvictionPolicy reads the "eviction" object, leaving out (and logging)
// every value that is out of range.
func parseEvictionPolicy(raw json.RawMessage) *cacheEvictionPolicy {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var e cacheEvictionPolicy
	if err := json.Unmarshal(raw, &e); err != nil {
		log.Printf("cache policy: eviction: %v: the eviction defaults apply", err)
		return nil
	}
	for _, problem := range e.sanitize() {
		log.Printf("cache policy: eviction: %s: its default applies", problem)
	}
	return &e
}

// sanitize drops every value out of range and says what it dropped.
func (e *cacheEvictionPolicy) sanitize() []string {
	var problems []string
	drop := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if e.UnitCapPct != nil && *e.UnitCapPct != 0 && (*e.UnitCapPct < minUnitCapPct || *e.UnitCapPct > 100) {
		drop("unitCapPct %d is outside %d..100 (or 0 for none)", *e.UnitCapPct, minUnitCapPct)
		e.UnitCapPct = nil
	}
	if e.UnitCapBytes != nil && *e.UnitCapBytes != 0 && *e.UnitCapBytes < minUnitCapBytes {
		drop("unitCapBytes %d is below 64 MiB", *e.UnitCapBytes)
		e.UnitCapBytes = nil
	}
	if e.LowWaterPct != nil && (*e.LowWaterPct < minLowWaterPct || *e.LowWaterPct > maxLowWaterPct) {
		drop("lowWaterPct %d is outside %d..%d", *e.LowWaterPct, minLowWaterPct, maxLowWaterPct)
		e.LowWaterPct = nil
	}
	if e.LiveTrimIdleSeconds != nil && !inSeconds(*e.LiveTrimIdleSeconds, minLiveTrimIdle, maxLiveTrimIdle) {
		drop("liveTrimIdleSeconds %d is outside %d..%d", *e.LiveTrimIdleSeconds, int64(minLiveTrimIdle/time.Second), int64(maxLiveTrimIdle/time.Second))
		e.LiveTrimIdleSeconds = nil
	}
	if e.CapIdleSeconds != nil && !inSeconds(*e.CapIdleSeconds, minCapIdle, maxCapIdle) {
		drop("capIdleSeconds %d is outside %d..%d", *e.CapIdleSeconds, int64(minCapIdle/time.Second), int64(maxCapIdle/time.Second))
		e.CapIdleSeconds = nil
	}
	if e.IntervalSeconds != nil && !inSeconds(*e.IntervalSeconds, minJanitorInterval, maxJanitorInterval) {
		drop("intervalSeconds %d is outside %d..%d", *e.IntervalSeconds, int64(minJanitorInterval/time.Second), int64(maxJanitorInterval/time.Second))
		e.IntervalSeconds = nil
	}
	if e.PassBudgetSeconds != nil && !inSeconds(*e.PassBudgetSeconds, minPassBudget, maxPassBudget) {
		drop("passBudgetSeconds %d is outside %d..%d", *e.PassBudgetSeconds, int64(minPassBudget/time.Second), int64(maxPassBudget/time.Second))
		e.PassBudgetSeconds = nil
	}
	if e.TargetFreeBytes != nil && *e.TargetFreeBytes == 0 {
		e.TargetFreeBytes = nil
	}
	e.ProtectedScopes = slices.DeleteFunc(e.ProtectedScopes, func(p string) bool {
		if validScopePattern(p) {
			return false
		}
		drop("protectedScopes entry %q is not a scope name or a name* prefix", p)
		return true
	})
	for name, o := range e.Scopes {
		if !scopeName.MatchString(name) {
			drop("scopes key %q is not a scope name", name)
			delete(e.Scopes, name)
			continue
		}
		if o.Priority != nil && (*o.Priority < -maxScopePriority || *o.Priority > maxScopePriority) {
			drop("scopes.%s.priority %d is outside -%d..%d", name, *o.Priority, maxScopePriority, maxScopePriority)
			o.Priority = nil
		}
		if o.CapBytes != nil && *o.CapBytes != 0 && *o.CapBytes < minUnitCapBytes {
			drop("scopes.%s.capBytes %d is below 64 MiB", name, *o.CapBytes)
			o.CapBytes = nil
		}
		e.Scopes[name] = o
	}
	for kind, o := range e.Tools {
		if cacheToolByKind(kind) == nil {
			drop("tools key %q is not a cache kind", kind)
			delete(e.Tools, kind)
			continue
		}
		if o.CapBytes != nil && *o.CapBytes != 0 && *o.CapBytes < minUnitCapBytes {
			drop("tools.%s.capBytes %d is below 64 MiB", kind, *o.CapBytes)
			o.CapBytes = nil
		}
		if o.LiveTrim != nil && *o.LiveTrim && !liveTrimRule(kind).ok {
			drop("tools.%s.liveTrim: %s cannot be trimmed while in use (%s)", kind, kind, liveTrimRule(kind).why)
			o.LiveTrim = nil
		}
		e.Tools[kind] = o
	}
	return problems
}

func inSeconds(v int64, lo, hi time.Duration) bool {
	return v >= int64(lo/time.Second) && v <= int64(hi/time.Second)
}

// validScopePattern is a scope name or a name prefix followed by '*'.
func validScopePattern(p string) bool {
	if p == "*" {
		return true
	}
	return scopeName.MatchString(strings.TrimSuffix(p, "*"))
}

// eviction is the policy's eviction settings (the zero value: every default).
func (p cachePolicy) eviction() cacheEvictionPolicy {
	if p.Eviction == nil {
		return cacheEvictionPolicy{}
	}
	return *p.Eviction
}

// liveTrimFor reports whether units of kind may lose cold entries while in use
// under this policy, and why not.
func (e cacheEvictionPolicy) liveTrimFor(kind string) (bool, string) {
	rule := liveTrimRule(kind)
	if !rule.ok {
		return false, rule.why
	}
	if e.LiveTrim == nil || !*e.LiveTrim {
		return false, liveTrimOffWhy
	}
	if o, ok := e.Tools[kind]; ok && o.LiveTrim != nil && !*o.LiveTrim {
		return false, "live trim is off for " + kind + " (eviction.tools." + kind + ".liveTrim)"
	}
	return true, ""
}

// liveTrimOffWhy is why an in-use Go build cache is not trimmed while live
// trim is off (the default). It recommends nothing: live trim is
// experimental, and applies only to units held by writers bound to the store
// (never through copy-on-write views, as every holder is on a rig with the
// sealed Go store).
const liveTrimOffWhy = "live trim is off (eviction.liveTrim: experimental and off by default; it applies only to units held by writers bound to the store, never through copy-on-write views)"

// liveTrimState is the policy's live-trim setting as reports carry it: "on"
// or "off". On, a unit is still trimmed only when its holders allow it
// (liveTrimGateFor).
func (e cacheEvictionPolicy) liveTrimState() string {
	if e.LiveTrim != nil && *e.LiveTrim {
		return "on"
	}
	return "off"
}

// capIdle is how long a unit of a kind that cannot be trimmed entry by entry
// must have gone unused before its cap evicts it on a pass with no space to
// free.
func (e cacheEvictionPolicy) capIdle() time.Duration {
	if e.CapIdleSeconds != nil {
		return time.Duration(*e.CapIdleSeconds) * time.Second
	}
	return defaultCapIdle
}

// liveTrimIdle is how long an entry must have gone unused for a live trim.
func (e cacheEvictionPolicy) liveTrimIdle() time.Duration {
	if e.LiveTrimIdleSeconds != nil {
		return time.Duration(*e.LiveTrimIdleSeconds) * time.Second
	}
	return defaultLiveTrimIdle
}

// interval is how often the janitor runs a pass without being asked.
func (e cacheEvictionPolicy) interval() time.Duration {
	if e.IntervalSeconds != nil {
		return time.Duration(*e.IntervalSeconds) * time.Second
	}
	return janitorInterval
}

// passBudget is how long one janitor pass may run.
func (e cacheEvictionPolicy) passBudget() time.Duration {
	if e.PassBudgetSeconds != nil {
		return time.Duration(*e.PassBudgetSeconds) * time.Second
	}
	return defaultPassBudget
}

// lowWater is what a pass that found the stores over maxBytes trims them to.
func (e cacheEvictionPolicy) lowWater(maxBytes uint64) uint64 {
	pct := defaultLowWaterPct
	if e.LowWaterPct != nil {
		pct = *e.LowWaterPct
	}
	return maxBytes / 100 * uint64(pct)
}

// protected reports whether a scope is never evicted or trimmed, and why.
func (e cacheEvictionPolicy) protected(scope string) (bool, string) {
	for _, p := range e.ProtectedScopes {
		if p == "*" || p == scope || strings.HasSuffix(p, "*") && strings.HasPrefix(scope, strings.TrimSuffix(p, "*")) {
			return true, "eviction.protectedScopes " + p
		}
	}
	return false, ""
}

// priority is a scope's eviction priority (lower goes first).
func (e cacheEvictionPolicy) priority(scope string) int {
	if o, ok := e.Scopes[scope]; ok && o.Priority != nil {
		return *o.Priority
	}
	return 0
}

// scopeCap is a scope's standing cap (0: none).
func (e cacheEvictionPolicy) scopeCap(scope string) uint64 {
	if o, ok := e.Scopes[scope]; ok && o.CapBytes != nil {
		return *o.CapBytes
	}
	return 0
}

// cacheBudget is what the stores may hold: the policy's maxBytes, else the
// cache disk less its reserve (0 when neither is known).
func cacheBudget(pol cachePolicy, diskTotal uint64) uint64 {
	if pol.MaxBytes > 0 {
		return pol.MaxBytes
	}
	if diskTotal > 0 {
		if r := cacheDiskReserve(pol, diskTotal); diskTotal > r {
			return diskTotal - r
		}
	}
	return 0
}

// cacheUnitCap is the most one unit of kind may hold (0: no cap) and where
// that number comes from: the kind's own cap, the policy's unitCapBytes, else
// unitCapPct (default half) of the budget.
func cacheUnitCap(pol cachePolicy, diskTotal uint64, kind string) (uint64, string) {
	e := pol.eviction()
	if o, ok := e.Tools[kind]; ok && o.CapBytes != nil {
		return *o.CapBytes, "eviction.tools." + kind + ".capBytes"
	}
	if e.UnitCapBytes != nil {
		return *e.UnitCapBytes, "eviction.unitCapBytes"
	}
	pct, from := defaultUnitCapPct, "default (half the budget)"
	if e.UnitCapPct != nil {
		pct, from = *e.UnitCapPct, "eviction.unitCapPct"
	}
	if pct == 0 {
		return 0, from
	}
	return cacheBudget(pol, diskTotal) / 100 * uint64(pct), from
}

// cacheTargetFree is the free space a pass under pressure frees up to:
// eviction.targetFreeBytes when it is above the reserve, else the default
// (cacheDiskTargetFree).
func cacheTargetFree(pol cachePolicy, total uint64) uint64 {
	if t := pol.eviction().TargetFreeBytes; t != nil && *t > cacheDiskReserve(pol, total) {
		return min(*t, total)
	}
	return cacheDiskTargetFree(pol, total)
}
