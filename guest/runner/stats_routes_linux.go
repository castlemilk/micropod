package main

import (
	"cmp"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// GET /micropod/stats/*: the resource series the sampler keeps
// (stats_sampler_linux.go), as JSON whose field names are the host API's
// (proto/micropod/v1/stats.proto). The contract, with examples, is
// docs/shared-engine-rig.md "Resource series".
//
//	GET /micropod/stats/containers          every container: identity, latest sample, and with
//	                                        since/after a series each; families; the machine
//	GET /micropod/stats/containers/{id}     one container (ID, name or a unique ID prefix of 4+)
//	GET /micropod/stats/families            the containers summed by family
//	GET /micropod/stats/machine             the machine's own series (not on a delegated socket)
//
// Query: since (a Go duration or seconds before the latest sample),
// after (Unix ms: only buckets from the one holding after+1), step (a Go
// duration or seconds), fields and machine_fields (column names, comma
// separated), state (running, exited, all), family, labels (default, all,
// none).
//
// Scope: the machine's socket sees every container; one that names a
// family (X-Micropod-Family, or family=) sees that family's. A delegated
// socket sees only its own family, as for every route it serves
// (seesContainer), and never the machine's figures.

func init() { extraRoutes = append(extraRoutes, statsRoute) }

// statsDefaultSince is the window of the one-container, family and machine
// routes when the request names none; the list carries no series then.
const statsDefaultSince = 10 * time.Minute

// delegatedStatsRoute reports whether a delegated socket serves a stats
// path (scoped to its family): all of them but the machine's.
func delegatedStatsRoute(path string) bool {
	return path == "micropod/stats/containers" || path == "micropod/stats/families" ||
		strings.HasPrefix(path, "micropod/stats/containers/")
}

// statsLabelPrefixes are the labels an answer carries unless labels=all:
// what attributes a container to a job.
var statsLabelPrefixes = []string{"io.micropod.", "cuttle.", "cuttlefish.", "com.docker.compose.project",
	"com.docker.compose.service", "org.testcontainers"}

type statsQuery struct {
	since         time.Duration
	sinceSet      bool
	after         int64
	step          time.Duration
	fields, mcols []int
	family, state string
	labels        string
	nanString     bool
}

// parseStatsDuration reads a Go duration ("10m") or a number of seconds.
func parseStatsDuration(name, raw string) (time.Duration, error) {
	var d time.Duration
	if n, err := strconv.ParseUint(raw, 10, 32); err == nil {
		d = time.Duration(n) * time.Second
	} else if d, err = time.ParseDuration(raw); err != nil {
		return 0, fail(http.StatusBadRequest, name+": expected a duration such as 10m or a number of seconds, got "+strconv.Quote(raw))
	}
	if d <= 0 || d > statsCoarseSpan {
		return 0, fail(http.StatusBadRequest, name+": must be more than 0 and at most 24h")
	}
	return d, nil
}

func parseStatsFields(name, raw string, table []statsField) ([]int, error) {
	if raw == "" {
		cols := make([]int, len(table))
		for i := range cols {
			cols[i] = i
		}
		return cols, nil
	}
	var cols []int
	for _, f := range strings.Split(raw, ",") {
		i := slices.IndexFunc(table, func(sf statsField) bool { return sf.name == strings.TrimSpace(f) })
		if i < 0 {
			names := make([]string, len(table))
			for j, sf := range table {
				names[j] = sf.name
			}
			return nil, fail(http.StatusBadRequest, name+": unknown field "+strconv.Quote(f)+" (known: "+strings.Join(names, ", ")+")")
		}
		if !slices.Contains(cols, i) {
			cols = append(cols, i)
		}
	}
	return cols, nil
}

func parseStatsQuery(q url.Values, machineRoute bool) (statsQuery, error) {
	var out statsQuery
	var err error
	if raw := q.Get("since"); raw != "" {
		if out.since, err = parseStatsDuration("since", raw); err != nil {
			return out, err
		}
		out.sinceSet = true
	}
	if raw := q.Get("after"); raw != "" {
		if out.after, err = strconv.ParseInt(raw, 10, 64); err != nil || out.after <= 0 {
			return out, fail(http.StatusBadRequest, "after: expected Unix milliseconds")
		}
	}
	if raw := q.Get("step"); raw != "" {
		if out.step, err = parseStatsDuration("step", raw); err != nil {
			return out, err
		}
	}
	table := containerFields[:]
	if machineRoute {
		table = machineFields[:]
	}
	if out.fields, err = parseStatsFields("fields", q.Get("fields"), table); err != nil {
		return out, err
	}
	if out.mcols, err = parseStatsFields("machine_fields", q.Get("machine_fields"), machineFields[:]); err != nil {
		return out, err
	}
	switch out.state = q.Get("state"); out.state {
	case "", "all", "running", "exited":
	default:
		return out, fail(http.StatusBadRequest, "state: expected running, exited or all")
	}
	switch out.labels = q.Get("labels"); out.labels {
	case "", "default", "all", "none":
	default:
		return out, fail(http.StatusBadRequest, "labels: expected default, all or none")
	}
	switch q.Get("nan") {
	case "", "null":
	case "string":
		out.nanString = true
	default:
		return out, fail(http.StatusBadRequest, "nan: expected null or string")
	}
	out.family = q.Get("family")
	return out, nil
}

// statsScope is whose containers a request sees.
type statsScope struct {
	viewer string // a delegated socket's owner: c.family() must be it
	family string // a family name the request named
}

func statsScopeOf(r *http.Request, q statsQuery) (statsScope, error) {
	sc := statsScope{viewer: viewerOf(r.Context()), family: requestFamilyOf(r.Context())}
	if q.family != "" {
		if sc.family != "" && sc.family != q.family {
			return sc, fail(http.StatusForbidden, "family: the request's "+familyHeader+" names another family")
		}
		sc.family = q.family
	}
	return sc, nil
}

func (sc statsScope) sees(e *statsEntry) bool {
	if sc.viewer != "" && e.ident.scopeOwner != sc.viewer {
		return false
	}
	return sc.family == "" || e.ident.family == sc.family
}

func statsRoute(s *dockerEngine, w http.ResponseWriter, r *http.Request, method, path string) (bool, error) {
	rest, ok := strings.CutPrefix(path, "micropod/stats")
	if !ok || rest != "" && rest[0] != '/' {
		return false, nil
	}
	if method != http.MethodGet && method != http.MethodHead {
		return true, fail(http.StatusMethodNotAllowed, "the stats routes answer GET")
	}
	cs := s.statsSeries
	if cs == nil {
		return true, fail(http.StatusServiceUnavailable, "the engine's stats sampler is not running")
	}
	if pol := cs.current.Load(); pol != nil && pol.off {
		return true, fail(http.StatusServiceUnavailable, "the stats sampler is off (machine.json cache.stats.mode)")
	}
	q, err := parseStatsQuery(r.URL.Query(), rest == "/machine")
	if err != nil {
		return true, err
	}
	scope, err := statsScopeOf(r, q)
	if err != nil {
		return true, err
	}
	switch {
	case rest == "/containers":
		writeJSON(w, http.StatusOK, cs.listAnswer(q, scope))
	case strings.HasPrefix(rest, "/containers/") && len(rest) > len("/containers/"):
		answer, err := cs.containerAnswer(strings.TrimPrefix(rest, "/containers/"), q, scope)
		if err != nil {
			return true, err
		}
		writeJSON(w, http.StatusOK, answer)
	case rest == "/families":
		writeJSON(w, http.StatusOK, cs.familiesAnswer(q, scope))
	case rest == "/machine":
		if scope.viewer != "" {
			return true, fail(http.StatusForbidden, "the machine's figures are unavailable on a container's Docker socket")
		}
		writeJSON(w, http.StatusOK, cs.machineAnswer(q))
	default:
		return true, fail(http.StatusNotFound, "no such stats route: /micropod/stats"+rest)
	}
	return true, nil
}

// ---- answers ----

type statsLimitsJSON struct {
	CPUs        float64 `json:"cpus"`
	MemoryBytes int64   `json:"memory_bytes"`
	Pids        int64   `json:"pids"`
}

type statsContainerJSON struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Image          string            `json:"image"`
	ImageID        string            `json:"image_id"`
	Family         string            `json:"family"`
	OwnerID        string            `json:"owner_id"`
	Trust          string            `json:"trust"`
	CacheScope     string            `json:"cache_scope"`
	StandIn        string            `json:"stand_in,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
	Limits         statsLimitsJSON   `json:"limits"`
	State          string            `json:"state"`
	CreatedUnixMs  int64             `json:"created_unix_ms"`
	StartedUnixMs  int64             `json:"started_unix_ms"`
	FinishedUnixMs int64             `json:"finished_unix_ms"`
	ExitCode       int32             `json:"exit_code"`
	OOMKilled      bool              `json:"oom_killed"`
	Restarts       int               `json:"restarts"`
	Latest         *statsSampleJSON  `json:"latest"`
	Series         *statsSeriesJSON  `json:"series,omitempty"`
	PressureGuard  *statsGuardJSON   `json:"pressure_guard"`
}

// statsGuardJSON is the memory-pressure rule's state of one container
// (proto EnginePressureGuardState).
type statsGuardJSON struct {
	State          string  `json:"state"`
	HotSinceUnixMs int64   `json:"hot_since_unix_ms"`
	HotSeconds     float64 `json:"hot_seconds"`
	PeakFullAvg10  float64 `json:"peak_full_avg10"`
	Reason         string  `json:"reason"`
	UpdatedUnixMs  int64   `json:"updated_unix_ms"`
}

// statsGuardSummaryJSON is the rule's policy in force and its counts (proto
// EnginePressureGuardSummary).
type statsGuardSummaryJSON struct {
	Action            string  `json:"action"`
	FullAvg10         float64 `json:"full_avg10"`
	Seconds           int     `json:"seconds"`
	Watched           int64   `json:"watched"`
	Hot               int64   `json:"hot"`
	KillsTotal        uint64  `json:"kills_total"`
	KillFailuresTotal uint64  `json:"kill_failures_total"`
	ReportsTotal      uint64  `json:"reports_total"`
	RunsTotal         uint64  `json:"runs_total"`
	EasedTotal        uint64  `json:"eased_total"`
}

type statsFamilyJSON struct {
	Name       string           `json:"name"`
	Containers int              `json:"containers"`
	Running    int              `json:"running"`
	Latest     *statsSampleJSON `json:"latest"`
	Series     *statsSeriesJSON `json:"series,omitempty"`
}

type statsMachineJSON struct {
	CPUs                uint64                 `json:"cpus"`
	MemoryBytes         uint64                 `json:"memory_bytes"`
	OSDiskTotalBytes    uint64                 `json:"os_disk_total_bytes"`
	CacheDiskTotalBytes uint64                 `json:"cache_disk_total_bytes"`
	Latest              *statsSampleJSON       `json:"latest"`
	Series              *statsSeriesJSON       `json:"series,omitempty"`
	PressureGuard       *statsGuardSummaryJSON `json:"pressure_guard"`
}

type statsHeader struct {
	Schema          string  `json:"schema"`
	SampledUnixMs   int64   `json:"sampled_unix_ms"`
	IntervalSeconds float64 `json:"interval_seconds"`
}

type statsListJSON struct {
	statsHeader
	Containers []statsContainerJSON `json:"containers"`
	Families   []statsFamilyJSON    `json:"families"`
	Machine    *statsMachineJSON    `json:"machine,omitempty"`
	Sampler    *statsSamplerInfo    `json:"sampler,omitempty"`
}

type statsOneJSON struct {
	statsHeader
	Container statsContainerJSON `json:"container"`
}

type statsFamiliesJSON struct {
	statsHeader
	Families []statsFamilyJSON `json:"families"`
}

type statsMachineAnswerJSON struct {
	statsHeader
	Machine statsMachineJSON `json:"machine"`
	Sampler statsSamplerInfo `json:"sampler"`
}

// statsExtra is a figure a sample carries beside its columns, an integer
// held exactly (NaN: null).
type statsExtra struct {
	name string
	v    float64
}

// statsSampleJSON is one sample: its time and every column, then extras.
// Singular optional fields always encode unknown as JSON null (proto3 unset).
type statsSampleJSON struct {
	t      int64
	fields []statsField
	vals   []float32
	extra  []statsExtra
}

func (s statsSampleJSON) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 32+len(s.fields)*32)
	b = append(b, `{"t_unix_ms":`...)
	b = strconv.AppendInt(b, s.t, 10)
	for i, f := range s.fields {
		b = append(b, ',', '"')
		b = append(b, f.name...)
		b = append(b, '"', ':')
		b = appendStatsValue(b, s.vals[i], f.decimals)
	}
	for _, x := range s.extra {
		b = append(b, ',', '"')
		b = append(b, x.name...)
		b = append(b, '"', ':')
		b = appendStatsFloat(b, x.v, 0, 64)
	}
	return append(b, '}'), nil
}

// statsSeriesJSON is a series on an answer's grid: start_unix_ms, step_ms,
// count, then one array of count values per column.
type statsSeriesJSON struct {
	w         statsWindow
	fields    []statsField
	cols      []int
	vals      [][]float32
	nanString bool
}

func (s statsSeriesJSON) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 64+len(s.cols)*(24+s.w.count*6))
	b = append(b, `{"start_unix_ms":`...)
	b = strconv.AppendInt(b, s.w.start, 10)
	b = append(b, `,"step_ms":`...)
	b = strconv.AppendInt(b, s.w.step, 10)
	b = append(b, `,"count":`...)
	b = strconv.AppendInt(b, int64(s.w.count), 10)
	for k, col := range s.cols {
		f := s.fields[col]
		b = append(b, ',', '"')
		b = append(b, f.name...)
		b = append(b, `":[`...)
		for i, v := range s.vals[k] {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendStatsValueNaN(b, v, f.decimals, s.nanString)
		}
		b = append(b, ']')
	}
	return append(b, '}'), nil
}

func unixMs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// header and window are read with cs.mu held.
func (cs *containerStats) header() statsHeader {
	pol := cs.current.Load()
	return statsHeader{Schema: statsSchema, SampledUnixMs: cs.lastPass, IntervalSeconds: pol.interval.Seconds()}
}

// window is the grid a request's series are on, ending at the latest
// sample; false when it asks for none.
func (cs *containerStats) window(q statsQuery, defaultSince time.Duration) (statsWindow, bool) {
	since := q.since
	if !q.sinceSet {
		since = defaultSince
	}
	if since == 0 && q.after == 0 {
		return statsWindow{}, false
	}
	now := cs.lastPass
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	from := now - statsCoarseSpan.Milliseconds()
	if since > 0 {
		from = now - since.Milliseconds()
	}
	if q.after > 0 {
		if q.sinceSet {
			from = max(from, q.after+1)
		} else {
			from = max(now-statsCoarseSpan.Milliseconds(), q.after+1)
		}
	}
	return windowFor(now, from, q.step.Milliseconds(), cs.current.Load().interval.Milliseconds(), statsMaxPoints), true
}

func statsLabels(labels map[string]string, mode string) map[string]string {
	if mode == "none" || len(labels) == 0 {
		return nil
	}
	if mode == "all" {
		return labels
	}
	var out map[string]string
	for k, v := range labels {
		if !slices.ContainsFunc(statsLabelPrefixes, func(p string) bool { return strings.HasPrefix(k, p) }) {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		if len(v) > 256 {
			v = v[:256]
		}
		out[k] = v
	}
	return out
}

// latestOf is e's newest sample with its extras; nil when it has none.
func (e *statsEntry) latestOf() *statsSampleJSON {
	if e.series == nil {
		return nil
	}
	t, vals, ok := e.series.latest()
	if !ok {
		return nil
	}
	memMax := math.NaN()
	if e.memMax > 0 {
		memMax = float64(e.memMax)
	}
	return &statsSampleJSON{t: t, fields: containerFields[:], vals: vals, extra: []statsExtra{
		{"mem_peak_bytes", float64(e.memPeak)}, {"mem_max_bytes", memMax}, {"oom_kills", float64(e.oomKills)},
		{"disk_unix_ms", float64(e.diskAt)}}}
}

func (cs *containerStats) containerJSON(e *statsEntry, q statsQuery, w statsWindow, series bool) statsContainerJSON {
	id := e.ident
	var labels map[string]string
	if (q.labels == "" || q.labels == "default") && id.defaultLabelsReady {
		labels = id.defaultLabels
	} else {
		labels = statsLabels(id.labels, q.labels)
	}
	out := statsContainerJSON{ID: e.id, Name: id.name, Image: id.image, ImageID: id.imageID, Family: id.family,
		OwnerID: id.ownerID, Trust: id.trust, CacheScope: id.cacheScope, StandIn: id.standIn,
		Labels: labels, State: id.state,
		Limits:        statsLimitsJSON{CPUs: id.cpus, MemoryBytes: id.memoryLimit, Pids: id.pidsLimit},
		CreatedUnixMs: unixMs(id.created), StartedUnixMs: unixMs(id.started), FinishedUnixMs: unixMs(id.finished),
		ExitCode: id.exit, OOMKilled: id.oomKilled, Restarts: id.restarts, Latest: e.latestOf(),
		PressureGuard: e.guardJSON()}
	if series {
		var vals [][]float32
		if e.series != nil {
			vals = e.series.bucket(w, q.fields)
		} else {
			vals = emptyColumns(len(q.fields), w.count)
		}
		out.Series = &statsSeriesJSON{w: w, fields: containerFields[:], cols: q.fields, vals: vals, nanString: q.nanString}
	}
	return out
}

// guardJSON is the memory-pressure rule's word on e: killed (with the reason
// its exit carries) when the rule's kill ended its latest start, else the
// rule's latest view while it ran; nil when the rule never read it.
func (e *statsEntry) guardJSON() *statsGuardJSON {
	g := e.guard
	if g == nil && e.ident.pressureKill == "" {
		return nil
	}
	out := &statsGuardJSON{}
	if g != nil {
		out.State, out.Reason, out.UpdatedUnixMs = g.state, g.reason, unixMs(g.at)
		out.HotSinceUnixMs, out.PeakFullAvg10 = unixMs(g.hotSince), g.peak
		out.HotSeconds = math.Round(g.hotFor.Seconds()*10) / 10
	}
	switch {
	case e.ident.pressureKill != "":
		out.State, out.Reason = memoryPressureKilled, e.ident.pressureKill
	case !e.running && out.State == memoryPressureKilled:
		// The kill did not end it (it exited another way first): it was
		// hot when it stopped.
		out.State = memoryPressureHot
	}
	return out
}

// guardSummary is the memory-pressure rule's policy and counts now.
func (cs *containerStats) guardSummary() *statsGuardSummaryJSON {
	s := cs.engine
	pol := s.cachePolicy.get().memoryPressure()
	m := &s.memoryPressure.metrics
	return &statsGuardSummaryJSON{Action: pol.Action, FullAvg10: pol.FullAvg10, Seconds: pol.Seconds,
		Watched: m.watched.Load(), Hot: m.hot.Load(), KillsTotal: m.kills.Load(), KillFailuresTotal: m.killFailures.Load(),
		ReportsTotal: m.reports.Load(), RunsTotal: m.runs.Load(), EasedTotal: m.eased.Load()}
}

func emptyColumns(n, count int) [][]float32 {
	out := make([][]float32, n)
	for i := range out {
		out[i] = make([]float32, count)
		for j := range out[i] {
			out[i][j] = unknown
		}
	}
	return out
}

func (q statsQuery) wantsState(e *statsEntry) bool {
	switch q.state {
	case "running":
		return e.running
	case "exited":
		return !e.running
	}
	return true
}

// visible lists the entries scope sees and the query wants, the newest
// first.
func (cs *containerStats) visible(q statsQuery, scope statsScope) []*statsEntry {
	var out []*statsEntry
	for _, e := range cs.entries {
		if scope.sees(e) && q.wantsState(e) {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b *statsEntry) int {
		if c := b.ident.created.Compare(a.ident.created); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	return out
}

// families sums entries by family: the running members' latest samples,
// and with a window their series.
func (cs *containerStats) families(entries []*statsEntry, q statsQuery, w statsWindow, series bool) []statsFamilyJSON {
	return cs.familiesFromContainers(entries, nil, q, w, series)
}

// familiesFromContainers sums entries by family, reusing each entry's already-
// bucketed series in containers[i].Series when provided by listAnswer so each
// container series is bucketed once per request instead of twice.
func (cs *containerStats) familiesFromContainers(entries []*statsEntry, containers []statsContainerJSON, q statsQuery, w statsWindow, series bool) []statsFamilyJSON {
	type acc struct {
		row    statsFamilyJSON
		latest []float32
		cols   [][]float32
	}
	byName := map[string]*acc{}
	for i, e := range entries {
		a := byName[e.ident.family]
		if a == nil {
			a = &acc{row: statsFamilyJSON{Name: e.ident.family}}
			if series {
				a.cols = emptyColumns(len(q.fields), w.count)
			}
			byName[e.ident.family] = a
		}
		a.row.Containers++
		if e.running && e.series != nil {
			a.row.Running++
			if _, vals, ok := e.series.latest(); ok {
				if a.latest == nil {
					a.latest = make([]float32, containerFieldCount)
					for j := range a.latest {
						a.latest[j] = unknown
					}
				}
				sumColumns([][]float32{a.latest}, [][]float32{vals})
			}
		}
		if series && e.series != nil {
			if i < len(containers) && containers[i].Series != nil {
				sumColumns(a.cols, containers[i].Series.vals)
			} else {
				sumColumns(a.cols, e.series.bucket(w, q.fields))
			}
		}
	}
	out := make([]statsFamilyJSON, 0, len(byName))
	for _, a := range byName {
		if a.latest != nil {
			a.row.Latest = &statsSampleJSON{t: cs.lastPass, fields: containerFields[:], vals: a.latest}
		}
		if series {
			a.row.Series = &statsSeriesJSON{w: w, fields: containerFields[:], cols: q.fields, vals: a.cols, nanString: q.nanString}
		}
		out = append(out, a.row)
	}
	slices.SortFunc(out, func(a, b statsFamilyJSON) int {
		if a.Running != b.Running {
			return b.Running - a.Running
		}
		if a.Containers != b.Containers {
			return b.Containers - a.Containers
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func (cs *containerStats) machineJSON(cols []int, w statsWindow, series, nanString bool, guard *statsGuardSummaryJSON) *statsMachineJSON {
	m := &statsMachineJSON{CPUs: cs.machineCap.cpus, MemoryBytes: cs.machineCap.memory,
		OSDiskTotalBytes: cs.machineCap.osTotal, CacheDiskTotalBytes: cs.machineCap.cacheTotal, PressureGuard: guard}
	if t, vals, ok := cs.machine.latest(); ok {
		m.Latest = &statsSampleJSON{t: t, fields: machineFields[:], vals: vals}
	}
	if series {
		m.Series = &statsSeriesJSON{w: w, fields: machineFields[:], cols: cols, vals: cs.machine.bucket(w, cols), nanString: nanString}
	}
	return m
}

func (cs *containerStats) samplerInfo() statsSamplerInfo {
	info := cs.info
	pol := cs.current.Load()
	info.IntervalSeconds, info.DiskIntervalSeconds = pol.interval.Seconds(), pol.diskInterval.Seconds()
	info.RetainExitedSeconds, info.MaxMemoryBytes = pol.retainExited.Seconds(), pol.maxMemory
	for _, e := range cs.entries {
		if e.series != nil {
			info.Series++
			info.Points += e.series.points()
		}
	}
	info.Points += cs.machine.points()
	cs.diskMu.Lock()
	info.DiskPasses, info.LastDiskPassMs, info.DiskCPUSecondsTotal = cs.diskInfo.passes, cs.diskInfo.lastMs, cs.diskInfo.cpu
	cs.diskMu.Unlock()
	return info
}

// listAnswer is GET /micropod/stats/containers: every container the scope
// sees, the families they make, and on the machine's socket the machine.
func (cs *containerStats) listAnswer(q statsQuery, scope statsScope) statsListJSON {
	var guard *statsGuardSummaryJSON
	if scope.viewer == "" {
		guard = cs.guardSummary()
	}
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	w, series := cs.window(q, 0)
	entries := cs.visible(q, scope)
	out := statsListJSON{statsHeader: cs.header(), Containers: make([]statsContainerJSON, 0, len(entries))}
	for _, e := range entries {
		out.Containers = append(out.Containers, cs.containerJSON(e, q, w, series))
	}
	out.Families = cs.familiesFromContainers(entries, out.Containers, q, w, series)
	if scope.viewer == "" {
		out.Machine = cs.machineJSON(q.mcols, w, series, q.nanString, guard)
		info := cs.samplerInfo()
		out.Sampler = &info
	}
	return out
}

// containerAnswer is GET /micropod/stats/containers/{key}: by full ID, by
// name (a container still in the engine before one removed, then the
// latest to stop), or by a unique ID prefix of at least 4.
func (cs *containerStats) containerAnswer(key string, q statsQuery, scope statsScope) (statsOneJSON, error) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	var found *statsEntry
	if e := cs.entries[key]; e != nil && scope.sees(e) {
		found = e
	}
	if found == nil {
		for _, e := range cs.entries {
			if e.ident.name != key || !scope.sees(e) {
				continue
			}
			if found == nil || found.gone && !e.gone || found.gone == e.gone && e.ended.After(found.ended) {
				found = e
			}
		}
	}
	if found == nil && len(key) >= 4 {
		for _, e := range cs.entries {
			if strings.HasPrefix(e.id, key) && scope.sees(e) {
				if found != nil {
					return statsOneJSON{}, fail(http.StatusConflict, "ambiguous container ID prefix: "+key)
				}
				found = e
			}
		}
	}
	if found == nil {
		return statsOneJSON{}, fail(http.StatusNotFound, "no stats for container: "+key)
	}
	w, series := cs.window(q, statsDefaultSince)
	return statsOneJSON{statsHeader: cs.header(), Container: cs.containerJSON(found, q, w, series)}, nil
}

func (cs *containerStats) familiesAnswer(q statsQuery, scope statsScope) statsFamiliesJSON {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	w, series := cs.window(q, statsDefaultSince)
	return statsFamiliesJSON{statsHeader: cs.header(), Families: cs.families(cs.visible(q, scope), q, w, series)}
}

func (cs *containerStats) machineAnswer(q statsQuery) statsMachineAnswerJSON {
	guard := cs.guardSummary()
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	w, series := cs.window(q, statsDefaultSince)
	return statsMachineAnswerJSON{statsHeader: cs.header(), Machine: *cs.machineJSON(q.fields, w, series, q.nanString, guard), Sampler: cs.samplerInfo()}
}
