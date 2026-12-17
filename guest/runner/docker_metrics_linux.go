package main

import (
	"sync"
	"sync/atomic"
	"time"
)

// Boot-scoped totals avoid per-container and per-image metric cardinality.
type dockerMetrics struct {
	networks                                                          networkMetrics
	api                                                               apiMetrics
	reaper                                                            reaperMetrics
	setupWaitUS                                                       atomic.Int64
	creates, completions, failures, imageHits, prepared, sharedMounts atomic.Uint64
	podMS, createMS, startMS                                          atomic.Int64
	cache                                                             cacheMetrics
	startBoost                                                        startBoostMetrics
	// start: request to process running; teardown: exit to pod removed.
	startPhase, teardownPhase phaseHistogram
	// started is when this engine began (Unix seconds): every counter here
	// counts from then (started_unix).
	started atomic.Int64
}

// cacheMetrics counts auto-attach decisions: attaches per tool, skips per
// reason (create-time rules and start-time busy/store failures) in total and
// per cache scope, probes, bounded LRU eviction measurements and the units
// prunes left to the crash fence because they were marked dirty.
type cacheMetrics struct {
	mu            sync.Mutex
	attach, skips map[string]uint64
	// skipsByScope is skips by the scope of the store left out (a plan-level
	// skip: the plan's scope), for the skips that have one. A scheduler reads
	// it to tell which projects' readers find nothing (cache_skip_by_scope).
	// At most maxSkipScopes scopes are named; later ones count under
	// otherSkipScope.
	skipsByScope map[string]map[string]uint64
	// skipsByScopeKind is the same skips by scope and then by tool kind
	// (cache_skip_by_scope_kind; a plan-level skip, which names no tool,
	// counts under planSkipKind), and attachByScope a start's attaches by
	// the store's scope, its kind and how the start reached it
	// (cache_attach_by_scope: accessReadWrite, accessCopyOnWrite,
	// accessReadOnly). Both name at most maxSkipScopes scopes.
	skipsByScopeKind      map[string]map[string]map[string]uint64
	attachByScope         map[string]map[string]map[string]uint64
	probes, probeFailures uint64
	probeMS               int64
	evictions             uint64
	evictedUnits          uint64
	evictedFiles          uint64
	evictedBytes          uint64
	lastSweepUnix         int64
	lastSweepReason       string
	pruneSkippedDirty     uint64
	// byReason counts what passes evicted (whole units and trims) by why
	// (evictReason*); recent keeps the latest evictionsRecentMax of them.
	byReason map[string]*evictionCount
	recent   []cacheEvictionRecord
	// passes counts the janitor's passes by what started them
	// (janitorTrigger*), shortfalls those that ended short of their target,
	// and shortfall is the latest such pass's account (nil once a pass met
	// its target).
	passes     map[string]uint64
	shortfalls uint64
	shortfall  *cacheShortfall
	// janitor is the latest janitorPassesMax janitor passes, oldest first
	// (caches_janitor_linux.go), and liveTrims, liveTrimmedFiles and
	// liveTrimmedBytes count what live trims took from units in use.
	janitor                                       []janitorPassRecord
	liveTrims, liveTrimmedFiles, liveTrimmedBytes uint64
	// What live trims' guards did (recordLiveTrimSafety).
	liveTrimRestored, liveTrimOrphans, liveTrimStopped, liveTrimDrops uint64
	// Reclaims of freed space for the Mac (caches_reclaim_linux.go): how
	// many, what they discarded, the latest.
	reclaims, reclaimedBytes uint64
	lastReclaim              *cacheReclaimRecord
}

// evictionsRecentMax bounds evictions.recent in GET /micropod/caches.
const evictionsRecentMax = 256

// planSkipKind is the kind a plan-level skip (no tool) counts under in
// cache_skip_by_scope_kind.
const planSkipKind = "*"

// accessReadWrite is a start's access to a store it writes itself (the
// empty cacheToolState.Access), as cache_attach_by_scope names it.
const accessReadWrite = "read-write"

type evictionCount struct {
	Units uint64 `json:"units"`
	Files uint64 `json:"files"`
	Bytes uint64 `json:"bytes"`
}

// cacheEvictionRecord is one unit a pass evicted or trimmed: when, which,
// what it freed and why (evictReason*). Partial is a Go build-cache trim
// (the unit stays, its oldest entries went).
type cacheEvictionRecord struct {
	Unix    int64  `json:"unix"`
	Scope   string `json:"scope"`
	Unit    string `json:"unit"`
	Bytes   uint64 `json:"bytes"`
	Files   uint64 `json:"files"`
	Reason  string `json:"reason"`
	Partial bool   `json:"partial,omitempty"`
	// Live: a live trim, of a unit containers held (caches_livetrim_linux.go).
	Live bool `json:"live,omitempty"`
}

func (m *cacheMetrics) recordSkippedDirty(units uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneSkippedDirty += units
}

func (m *cacheMetrics) recordEviction(units, files, bytes uint64, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictions++
	m.evictedUnits += units
	m.evictedFiles += files
	m.evictedBytes += bytes
	m.lastSweepUnix = time.Now().Unix()
	m.lastSweepReason = reason
}

// recordEvicted adds one evicted or trimmed unit to the counters by reason
// and to the recent list.
func (m *cacheMetrics) recordEvicted(r cacheEvictionRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byReason == nil {
		m.byReason = map[string]*evictionCount{}
	}
	c := m.byReason[r.Reason]
	if c == nil {
		c = &evictionCount{}
		m.byReason[r.Reason] = c
	}
	if !r.Partial {
		c.Units++
	}
	c.Files += r.Files
	c.Bytes += r.Bytes
	if len(m.recent) >= evictionsRecentMax {
		copy(m.recent, m.recent[1:])
		m.recent = m.recent[:evictionsRecentMax-1]
	}
	m.recent = append(m.recent, r)
}

// recordJanitorPass counts one janitor pass and keeps its shortfall (nil:
// it met its target).
func (m *cacheMetrics) recordJanitorPass(trigger string, short *cacheShortfall) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.passes == nil {
		m.passes = map[string]uint64{}
	}
	m.passes[trigger]++
	if short != nil {
		m.shortfalls++
	}
	m.shortfall = short
}

type cacheEvictionSummary struct {
	Evictions       uint64 `json:"evictions"`
	EvictedUnits    uint64 `json:"evictedUnits"`
	EvictedFiles    uint64 `json:"evictedFiles"`
	EvictedBytes    uint64 `json:"evictedBytes"`
	LastSweepUnix   int64  `json:"lastSweepUnix,omitempty"`
	LastSweepReason string `json:"lastSweepReason,omitempty"`
	// Recent is the latest evictionsRecentMax units evicted or trimmed,
	// oldest first; ByReason sums every one since the engine started.
	Recent   []cacheEvictionRecord    `json:"recent"`
	ByReason map[string]evictionCount `json:"byReason"`
	// Shortfall is the latest janitor pass that could not meet its target:
	// what it lacked and who holds it. Absent once a pass met its target.
	Shortfall *cacheShortfall `json:"shortfall,omitempty"`
}

func (m *cacheMetrics) evictionSummary() cacheEvictionSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := cacheEvictionSummary{
		Evictions:       m.evictions,
		EvictedUnits:    m.evictedUnits,
		EvictedFiles:    m.evictedFiles,
		EvictedBytes:    m.evictedBytes,
		LastSweepUnix:   m.lastSweepUnix,
		LastSweepReason: m.lastSweepReason,
		Recent:          append([]cacheEvictionRecord{}, m.recent...),
		ByReason:        make(map[string]evictionCount, len(m.byReason)),
	}
	for k, v := range m.byReason {
		out.ByReason[k] = *v
	}
	if m.shortfall != nil {
		s := *m.shortfall
		s.Held = append([]cacheHold{}, s.Held...)
		out.Shortfall = &s
	}
	return out
}

// maxSkipScopes bounds cache_skip_by_scope: the machine's scopes are its
// projects, and a scope past the bound counts under otherSkipScope.
const (
	maxSkipScopes  = 1024
	otherSkipScope = "(other)"
)

func (m *cacheMetrics) recordPlan(p *cachePlan) {
	if p == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.Reason != "" && len(p.Tools) == 0 {
		m.countSkip(p.Scope, planSkipKind, p.Reason)
	}
	for tool, st := range p.Tools {
		if st.Mode == "skipped" {
			if st.Reason != skipNotSelected {
				m.countSkip(p.scopeFor(st.Scope), tool, st.Reason)
			}
		} else {
			if m.attach == nil {
				m.attach = map[string]uint64{}
			}
			m.attach[tool]++
		}
	}
}

// skip counts a start-time skip of a store of kind in scope ("" when the
// skip has no scope, such as a legacy alias volume's).
func (m *cacheMetrics) skip(scope, kind, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.countSkip(scope, kind, reason)
}

// attached counts a start's attach of a store of kind in scope, reached as
// access (accessReadWrite, accessCopyOnWrite, accessReadOnly).
func (m *cacheMetrics) attached(scope, kind, access string) {
	if scope == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.attachByScope == nil {
		m.attachByScope = map[string]map[string]map[string]uint64{}
	}
	countScopeKind(m.attachByScope, scope, kind, access)
}

func (m *cacheMetrics) countSkip(scope, kind, reason string) {
	if m.skips == nil {
		m.skips = map[string]uint64{}
	}
	m.skips[reason]++
	if scope == "" {
		return
	}
	if m.skipsByScope == nil {
		m.skipsByScope = map[string]map[string]uint64{}
	}
	named := scope
	reasons, ok := m.skipsByScope[named]
	if !ok && len(m.skipsByScope) >= maxSkipScopes {
		named = otherSkipScope
		reasons = m.skipsByScope[named]
	}
	if reasons == nil {
		reasons = map[string]uint64{}
		m.skipsByScope[named] = reasons
	}
	reasons[reason]++
	if m.skipsByScopeKind == nil {
		m.skipsByScopeKind = map[string]map[string]map[string]uint64{}
	}
	if kind == "" {
		kind = planSkipKind
	}
	countScopeKind(m.skipsByScopeKind, scope, kind, reason)
}

// countScopeKind adds one to by[scope][kind][key], naming at most
// maxSkipScopes scopes (later ones count under otherSkipScope).
func countScopeKind(by map[string]map[string]map[string]uint64, scope, kind, key string) {
	kinds, ok := by[scope]
	if !ok && len(by) >= maxSkipScopes {
		scope = otherSkipScope
		kinds = by[scope]
	}
	if kinds == nil {
		kinds = map[string]map[string]uint64{}
		by[scope] = kinds
	}
	keys := kinds[kind]
	if keys == nil {
		keys = map[string]uint64{}
		kinds[kind] = keys
	}
	keys[key]++
}

// copyScopeKind is a deep copy of a scope -> kind -> key count map.
func copyScopeKind(by map[string]map[string]map[string]uint64) map[string]map[string]map[string]uint64 {
	out := make(map[string]map[string]map[string]uint64, len(by))
	for scope, kinds := range by {
		out[scope] = make(map[string]map[string]uint64, len(kinds))
		for kind, keys := range kinds {
			out[scope][kind] = make(map[string]uint64, len(keys))
			for k, v := range keys {
				out[scope][kind][k] = v
			}
		}
	}
	return out
}

func (m *cacheMetrics) recordProbe(ms int64, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.probes++
	m.probeMS += ms
	if !ok {
		m.probeFailures++
	}
}

func (m *cacheMetrics) snapshot() map[string]any {
	// The crash fence's startup recovery (caches_dirty_linux.go), read before
	// m.mu so the two mutexes are never held together.
	discarded, kept := cacheRecoveryReport()
	m.mu.Lock()
	defer m.mu.Unlock()
	attach, skips := map[string]uint64{}, map[string]uint64{}
	for k, v := range m.attach {
		attach[k] = v
	}
	for k, v := range m.skips {
		skips[k] = v
	}
	byScope := make(map[string]map[string]uint64, len(m.skipsByScope))
	for scope, reasons := range m.skipsByScope {
		byScope[scope] = make(map[string]uint64, len(reasons))
		for k, v := range reasons {
			byScope[scope][k] = v
		}
	}
	byReason := make(map[string]evictionCount, len(m.byReason))
	for k, v := range m.byReason {
		byReason[k] = *v
	}
	passes := make(map[string]uint64, len(m.passes))
	for k, v := range m.passes {
		passes[k] = v
	}
	return map[string]any{
		"cache_attach":              attach,
		"cache_skip":                skips,
		"cache_skip_by_scope":       byScope,
		"cache_skip_by_scope_kind":  copyScopeKind(m.skipsByScopeKind),
		"cache_attach_by_scope":     copyScopeKind(m.attachByScope),
		"cache_probes":              m.probes,
		"cache_probe_failures":      m.probeFailures,
		"cache_probe_ms":            m.probeMS,
		"cache_evictions":           m.evictions,
		"cache_evicted_units":       m.evictedUnits,
		"cache_evicted_files":       m.evictedFiles,
		"cache_evicted_bytes":       m.evictedBytes,
		"cache_evictions_by_reason": byReason,
		"cache_janitor_passes":      passes,
		"cache_janitor_shortfalls":  m.shortfalls,
		"cache_live_trims":          m.liveTrims,
		"cache_live_trimmed_files":  m.liveTrimmedFiles,
		"cache_live_trimmed_bytes":  m.liveTrimmedBytes,
		"cache_live_trim_restored":  m.liveTrimRestored,
		"cache_live_trim_orphans":   m.liveTrimOrphans,
		"cache_live_trim_stopped":   m.liveTrimStopped,
		"cache_live_trim_drops":     m.liveTrimDrops,
		"cache_reclaims":            m.reclaims,
		"cache_reclaimed_bytes":     m.reclaimedBytes,
		"cache_last_sweep_unix":     m.lastSweepUnix,
		"cache_prune_skipped_dirty": m.pruneSkippedDirty,
		"cache_discarded_at_start":  uint64(len(discarded)),
		"cache_kept_at_start":       uint64(len(kept)),
	}
}

func (m *dockerMetrics) record(r result, err error) {
	m.completions.Add(1)
	if err != nil {
		m.failures.Add(1)
	}
	if r.Hit {
		m.imageHits.Add(1)
	}
	if r.Prepared {
		m.prepared.Add(1)
	}
	m.podMS.Add(r.PodMS)
	m.createMS.Add(r.CreateMS)
	m.startMS.Add(r.StartMS)
}
func (m *dockerMetrics) snapshot() map[string]any {
	out := map[string]any{"containers_created": m.creates.Load(), "runs_finished": m.completions.Load(), "runtime_failures": m.failures.Load(), "image_cache_hits": m.imageHits.Load(), "prepared_pods_used": m.prepared.Load(), "shared_cache_attachments": m.sharedMounts.Load(), "pod_ms_total": m.podMS.Load(), "create_ms_total": m.createMS.Load(), "start_ms_total": m.startMS.Load(),
		// The container records' saves: durable ones (a journal commit each)
		// and ones that need only be whole (records_sync_linux.go).
		"record_commits": recordCommits.Load(), "record_writes": recordWrites.Load(),
		"journal_commits_coalesced": journalCommitsCoalesced.Load(),
		"image_syncs":               imageSyncs.Load(), "image_syncs_skipped": imageSyncsSkipped.Load(),
		"image_pulls_local_digest_hits": imagePullsLocalDigestHits.Load(),
		"image_sync_usec_total":         imageSyncUS.Load(),
		"image_sync_fs_usec_total":      imageSyncFSUS.Load()}
	for k, v := range m.cache.snapshot() {
		out[k] = v
	}
	if builtinDepproxy != nil {
		dp := builtinDepproxy.stats()
		out["depproxy_requests"] = dp.Requests
		out["depproxy_go_hits"] = dp.GoHits
		out["depproxy_go_existing_cache_hits"] = dp.GoExistingHits
		out["depproxy_go_misses"] = dp.GoMisses
		out["depproxy_npm_hits"] = dp.NpmHits
		out["depproxy_npm_existing_cache_hits"] = dp.NpmExistingHits
		out["depproxy_npm_misses"] = dp.NpmMisses
		out["depproxy_bytes_saved"] = dp.BytesServedCached
	}
	for k, v := range m.startBoost.snapshot() {
		out[k] = v
	}
	if sealedSeed != nil {
		for k, v := range sealedSeed.metrics.snapshot() {
			out[k] = v
		}
	}
	out["started_unix"] = m.started.Load()
	out["start_ms_histogram"] = m.startPhase.snapshot()
	out["teardown_ms_histogram"] = m.teardownPhase.snapshot()
	return out
}
