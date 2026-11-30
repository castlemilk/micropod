package main

import (
	"math"
	"strconv"
	"time"
)

// The resource series the engine keeps for every container and for the
// machine (GET /micropod/stats/*, docs/shared-engine-rig.md "Resource
// series"). stats_sampler_linux.go samples the containers' cgroups and the
// kernel, stats_routes_linux.go answers; this file is the part that needs no
// Linux: the field tables, the bounded rings, the minute roll-up, the
// buckets a request asks for, the rates from cumulative counters, and the
// cgroup file parsers.

// statsSchema names the shape of every /micropod/stats answer. A change
// that removes, renames or changes the unit of a field is a new version;
// adding one is not.
const statsSchema = "micropod.stats.v1"

// Defaults and bounds of the stats policy (cache-policy.json `stats`).
const (
	statsDefaultInterval     = 5 * time.Second
	statsDefaultDiskInterval = 60 * time.Second
	statsDefaultRetainExited = 30 * time.Minute
	statsDefaultMaxMemory    = 32 << 20
	// statsFineSpan is what the full-resolution ring of a series covers,
	// statsCoarseSpan the one-minute ring behind it.
	statsFineSpan   = time.Hour
	statsCoarseStep = time.Minute
	statsCoarseSpan = 24 * time.Hour
	// statsMaxRetained is how many series of containers that no longer run
	// (exited, or removed) are kept at most; the oldest exit goes first.
	statsMaxRetained = 512
	// statsMaxPoints is the most buckets one series has in an answer: a
	// longer window gets a wider step.
	statsMaxPoints = 720
	// statsDiskDutyFactor: a size measurement that took d is not repeated
	// for at least statsDiskDutyFactor*d, so walking the disk never takes
	// more than 1/statsDiskDutyFactor of a CPU whatever the interval.
	statsDiskDutyFactor = 50
)

// statsAgg is how the samples that fall in one bucket make its value.
type statsAgg uint8

const (
	aggMean statsAgg = iota
	aggMax
	aggMin
)

func (a statsAgg) String() string {
	switch a {
	case aggMax:
		return "max"
	case aggMin:
		return "min"
	}
	return "mean"
}

// statsField is one column of a series: its JSON name (the proto field's),
// how a bucket aggregates it, and how many decimals the JSON carries (0: an
// integer).
type statsField struct {
	name     string
	agg      statsAgg
	decimals int
}

// A container's columns. Rates are over the interval before the sample;
// gauges are the value at the sample.
const (
	cfCPU        = iota // CPU time used per second (1.0 = one CPU), cpu.stat usage_usec
	cfThrottled         // CPU bandwidth throttling per second (summed over CPUs), cpu.stat throttled_usec
	cfMem               // memory.current
	cfWorkingSet        // memory.current - inactive_file (what `docker stats` shows)
	cfMemSome           // share of the interval some task waited on memory (memory.pressure some)
	cfMemFull           // share of the interval all tasks waited on memory (memory.pressure full)
	cfCPUSome           // cpu.pressure some
	cfIOSome            // io.pressure some
	cfIORead            // io.stat rbytes per second, all devices
	cfIOWrite           // io.stat wbytes per second, all devices
	cfPids              // pids.current
	cfRootFS            // the writable layer's disk (slower cadence)
	cfVolumes           // the disk of the named volumes it mounts, shared caches left out (slower cadence)
	containerFieldCount
)

var containerFields = [containerFieldCount]statsField{
	cfCPU:        {"cpu_cores", aggMean, 3},
	cfThrottled:  {"cpu_throttled_cores", aggMean, 3},
	cfMem:        {"mem_bytes", aggMax, 0},
	cfWorkingSet: {"mem_working_set_bytes", aggMax, 0},
	cfMemSome:    {"mem_pressure_some_pct", aggMean, 2},
	cfMemFull:    {"mem_pressure_full_pct", aggMean, 2},
	cfCPUSome:    {"cpu_pressure_some_pct", aggMean, 2},
	cfIOSome:     {"io_pressure_some_pct", aggMean, 2},
	cfIORead:     {"io_read_bps", aggMean, 0},
	cfIOWrite:    {"io_write_bps", aggMean, 0},
	cfPids:       {"pids", aggMax, 0},
	cfRootFS:     {"rootfs_bytes", aggMax, 0},
	cfVolumes:    {"volumes_bytes", aggMax, 0},
}

// The machine's columns: the guest kernel's own figures, then the sums over
// the containers sampled in the same pass.
const (
	mfCPU = iota
	mfMemUsed
	mfMemAvailable
	mfCPUSome
	mfMemSome
	mfMemFull
	mfIOSome
	mfIOFull
	mfOSDiskFree
	mfCacheDiskFree
	mfRunning
	mfContainersCPU
	mfContainersMem
	mfContainersWorkingSet
	mfContainersIORead
	mfContainersIOWrite
	mfContainersPids
	mfLoad1
	mfOSDiskRead
	mfOSDiskWrite
	mfCacheDiskRead
	mfCacheDiskWrite
	machineFieldCount
)

var machineFields = [machineFieldCount]statsField{
	mfCPU:                  {"cpu_cores", aggMean, 3},
	mfMemUsed:              {"mem_used_bytes", aggMax, 0},
	mfMemAvailable:         {"mem_available_bytes", aggMin, 0},
	mfCPUSome:              {"cpu_pressure_some_pct", aggMean, 2},
	mfMemSome:              {"mem_pressure_some_pct", aggMean, 2},
	mfMemFull:              {"mem_pressure_full_pct", aggMean, 2},
	mfIOSome:               {"io_pressure_some_pct", aggMean, 2},
	mfIOFull:               {"io_pressure_full_pct", aggMean, 2},
	mfOSDiskFree:           {"os_disk_free_bytes", aggMin, 0},
	mfCacheDiskFree:        {"cache_disk_free_bytes", aggMin, 0},
	mfRunning:              {"containers_running", aggMax, 0},
	mfContainersCPU:        {"containers_cpu_cores", aggMean, 3},
	mfContainersMem:        {"containers_mem_bytes", aggMax, 0},
	mfContainersWorkingSet: {"containers_mem_working_set_bytes", aggMax, 0},
	mfContainersIORead:     {"containers_io_read_bps", aggMean, 0},
	mfContainersIOWrite:    {"containers_io_write_bps", aggMean, 0},
	mfContainersPids:       {"containers_pids", aggMax, 0},
	mfLoad1:                {"load1", aggMean, 2},
	// Bytes per second the guest read from and wrote to its OS disk and its
	// cache disk (/proc/diskstats): the machine's own disk IO, whatever
	// container or process caused it.
	mfOSDiskRead:     {"os_disk_read_bps", aggMean, 0},
	mfOSDiskWrite:    {"os_disk_write_bps", aggMean, 0},
	mfCacheDiskRead:  {"cache_disk_read_bps", aggMean, 0},
	mfCacheDiskWrite: {"cache_disk_write_bps", aggMean, 0},
}

// unknown is a value a sample does not have (a rate's first sample, a size
// not measured yet); JSON null.
var unknown = float32(math.NaN())

func isUnknown(v float32) bool { return v != v }

// statsRing holds a series' points oldest first: a timestamp (Unix ms) and
// stride values each. It grows on demand up to limit points, then
// overwrites the oldest.
type statsRing struct {
	stride, limit int
	t             []int64
	v             []float32
	head          int // the oldest point's slot once the ring is full
}

func newStatsRing(stride, limit int) *statsRing {
	return &statsRing{stride: stride, limit: max(limit, 1)}
}

func (r *statsRing) len() int { return len(r.t) }

// slot is where the i-th oldest point is.
func (r *statsRing) slot(i int) int {
	if len(r.t) < r.limit {
		return i
	}
	return (r.head + i) % len(r.t)
}

func (r *statsRing) time(i int) int64 { return r.t[r.slot(i)] }

func (r *statsRing) values(i int) []float32 {
	s := r.slot(i)
	return r.v[s*r.stride : (s+1)*r.stride]
}

func (r *statsRing) push(t int64, vals []float32) {
	if len(r.t) < r.limit {
		if len(r.t) == cap(r.t) {
			// Grow in steps, never past the limit: what the budget counts
			// (bytes) is what is allocated.
			n := min(r.limit, max(16, 2*cap(r.t)))
			t2 := make([]int64, len(r.t), n)
			copy(t2, r.t)
			v2 := make([]float32, len(r.v), n*r.stride)
			copy(v2, r.v)
			r.t, r.v = t2, v2
		}
		r.t = append(r.t, t)
		r.v = append(r.v, vals[:r.stride]...)
		return
	}
	r.t[r.head] = t
	copy(r.v[r.head*r.stride:(r.head+1)*r.stride], vals)
	r.head = (r.head + 1) % len(r.t)
}

// setLimit keeps the newest limit points and holds the ring to that many.
func (r *statsRing) setLimit(limit int) {
	limit = max(limit, 1)
	if limit >= len(r.t) && len(r.t) < r.limit {
		r.limit = limit
		return
	}
	keep := min(limit, len(r.t))
	t2 := make([]int64, keep, max(keep, min(limit, 16)))
	v2 := make([]float32, keep*r.stride, cap(t2)*r.stride)
	for i := 0; i < keep; i++ {
		j := len(r.t) - keep + i
		t2[i] = r.time(j)
		copy(v2[i*r.stride:], r.values(j))
	}
	r.t, r.v, r.head, r.limit = t2, v2, 0, limit
}

func (r *statsRing) bytes() int { return cap(r.t)*8 + cap(r.v)*4 }

// first is the index of the oldest point at or after t (len() when none).
func (r *statsRing) first(t int64) int {
	lo, hi := 0, len(r.t)
	for lo < hi {
		mid := (lo + hi) / 2
		if r.time(mid) < t {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// statsSeries is one container's, or the machine's, history: every sample
// for the last hour (fine), and one point a minute for the last day
// (coarse), each a bucket of the samples of that minute.
type statsSeries struct {
	fields       []statsField
	fine, coarse *statsRing
	// The minute being rolled up into the next coarse point.
	minute int64 // Unix minutes; -1 for none
	acc    []float32
	accN   []uint16
}

func newStatsSeries(fields []statsField, fineLimit, coarseLimit int) *statsSeries {
	return &statsSeries{fields: fields, fine: newStatsRing(len(fields), fineLimit), coarse: newStatsRing(len(fields), coarseLimit),
		minute: -1, acc: make([]float32, len(fields)), accN: make([]uint16, len(fields))}
}

// add records a sample taken at t (Unix ms). Samples come in time order.
func (s *statsSeries) add(t int64, vals []float32) {
	if n := s.fine.len(); n > 0 && t <= s.fine.time(n-1) {
		return
	}
	s.fine.push(t, vals)
	minute := t / statsCoarseStep.Milliseconds()
	if s.minute != minute {
		s.flush()
		s.minute = minute
	}
	for i, v := range vals[:len(s.fields)] {
		if isUnknown(v) {
			continue
		}
		if s.accN[i] == 0 {
			s.acc[i] = v
		} else {
			switch s.fields[i].agg {
			case aggMean:
				s.acc[i] += v
			case aggMax:
				s.acc[i] = max(s.acc[i], v)
			case aggMin:
				s.acc[i] = min(s.acc[i], v)
			}
		}
		s.accN[i]++
	}
}

// flush ends the minute being rolled up: its coarse point, stamped with the
// minute's start, holds each column's mean, max or min of that minute.
func (s *statsSeries) flush() {
	if s.minute < 0 {
		return
	}
	point := make([]float32, len(s.fields))
	for i := range point {
		switch {
		case s.accN[i] == 0:
			point[i] = unknown
		case s.fields[i].agg == aggMean:
			point[i] = s.acc[i] / float32(s.accN[i])
		default:
			point[i] = s.acc[i]
		}
		s.acc[i], s.accN[i] = 0, 0
	}
	t := s.minute * statsCoarseStep.Milliseconds()
	s.minute = -1
	if n := s.coarse.len(); n > 0 && t <= s.coarse.time(n-1) {
		return
	}
	s.coarse.push(t, point)
}

func (s *statsSeries) points() int { return s.fine.len() + s.coarse.len() }
func (s *statsSeries) bytes() int  { return s.fine.bytes() + s.coarse.bytes() + 6*len(s.fields) + 96 }

// latest is the newest sample.
func (s *statsSeries) latest() (int64, []float32, bool) {
	n := s.fine.len()
	if n == 0 {
		return 0, nil, false
	}
	return s.fine.time(n - 1), s.fine.values(n - 1), true
}

// trim gives back at least n points, the oldest coarse ones first, and
// holds the rings to what is left so they do not grow again: the memory
// budget's eviction. It returns how many points went.
func (s *statsSeries) trim(n int) int {
	dropped := 0
	if c := s.coarse.len(); c > 0 {
		k := min(n, c)
		s.coarse.setLimit(c - k)
		if c-k == 0 {
			s.coarse.t, s.coarse.v = nil, nil
		}
		dropped += k
		n -= k
	}
	if f := s.fine.len(); n > 0 && f > 1 {
		k := min(n, f-1) // the latest sample stays
		s.fine.setLimit(f - k)
		dropped += k
	}
	return dropped
}

// statsWindow is the grid of buckets an answer's series are on: bucket i
// covers [start + i*step, start + (i+1)*step), Unix ms. Every series of one
// answer shares it.
type statsWindow struct {
	start, step int64
	count       int
}

// windowFor is the grid from `from` to now: step at least the resolution
// the window needs (the sample interval within the last hour, a minute
// beyond it) and wide enough for at most maxPoints buckets, in whole
// seconds; start is a multiple of step, so two answers with the same step
// line up.
func windowFor(now, from, stepReq, interval int64, maxPoints int) statsWindow {
	if from > now {
		from = now
	}
	if from < 0 {
		from = 0
	}
	native := interval
	if now-from > statsFineSpan.Milliseconds() {
		native = statsCoarseStep.Milliseconds()
	}
	native = max(native, 1000)
	// A whole number of the native resolution, so each bucket holds as
	// many samples as the next.
	ceilTo := func(v, unit int64) int64 { return (v + unit - 1) / unit * unit }
	step := ceilTo(max(stepReq, native), native)
	if span := now - from; span > step*int64(maxPoints) {
		step = ceilTo((span+int64(maxPoints)-1)/int64(maxPoints), native)
	}
	start := from - from%step
	count := int((now-start)/step) + 1
	if count > maxPoints {
		start += int64(count-maxPoints) * step
		count = maxPoints
	}
	return statsWindow{start: start, step: step, count: count}
}

// bucket puts the series' points on w for the columns cols: each bucket is
// the mean, max or min (per column) of the points in it, unknown where none
// is. Coarse points stand in for the time before the oldest fine one.
func (s *statsSeries) bucket(w statsWindow, cols []int) [][]float32 {
	out := make([][]float32, len(cols))
	n := make([][]uint16, len(cols))
	for i := range out {
		out[i] = make([]float32, w.count)
		n[i] = make([]uint16, w.count)
		for j := range out[i] {
			out[i][j] = unknown
		}
	}
	end := w.start + int64(w.count)*w.step
	fineFrom := int64(math.MaxInt64)
	if s.fine.len() > 0 {
		fineFrom = s.fine.time(0)
	}
	visit := func(r *statsRing, until int64) {
		for i := r.first(w.start); i < r.len(); i++ {
			t := r.time(i)
			if t >= until {
				return
			}
			b := int((t - w.start) / w.step)
			vals := r.values(i)
			for k, col := range cols {
				v := vals[col]
				if isUnknown(v) {
					continue
				}
				if n[k][b] == 0 {
					out[k][b] = v
				} else {
					switch s.fields[col].agg {
					case aggMean:
						out[k][b] += v
					case aggMax:
						out[k][b] = max(out[k][b], v)
					case aggMin:
						out[k][b] = min(out[k][b], v)
					}
				}
				n[k][b]++
			}
		}
	}
	visit(s.coarse, min(end, fineFrom))
	visit(s.fine, end)
	for k, col := range cols {
		if s.fields[col].agg != aggMean {
			continue
		}
		for b := range out[k] {
			if n[k][b] > 1 {
				out[k][b] /= float32(n[k][b])
			}
		}
	}
	return out
}

// sumColumns adds b into a elementwise, unknown counting as nothing and
// staying unknown only where both are: a family's series is the sum of its
// members'.
func sumColumns(a, b [][]float32) {
	for k := range a {
		for i, v := range b[k] {
			switch {
			case isUnknown(v):
			case isUnknown(a[k][i]):
				a[k][i] = v
			default:
				a[k][i] += v
			}
		}
	}
}

// appendStatsValue writes v as JSON: null when unknown, an integer when the
// field has no decimals, else at most decimals places with trailing zeros
// dropped.
func appendStatsValue(b []byte, v float32, decimals int) []byte {
	if isUnknown(v) {
		return append(b, "null"...)
	}
	return appendStatsFloat(b, float64(v), decimals, 32)
}

// appendStatsFloat is appendStatsValue for a float64 of the given precision
// (64 for figures that must stay exact, such as Unix milliseconds).
func appendStatsFloat(b []byte, v float64, decimals, bits int) []byte {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return append(b, "null"...)
	}
	if decimals == 0 {
		return strconv.AppendInt(b, int64(math.Round(v)), 10)
	}
	start := len(b)
	b = strconv.AppendFloat(b, v, 'f', decimals, bits)
	for len(b) > start+1 && b[len(b)-1] == '0' {
		b = b[:len(b)-1]
	}
	if b[len(b)-1] == '.' {
		b = b[:len(b)-1]
	}
	if string(b[start:]) == "-0" {
		b = append(b[:start], '0')
	}
	return b
}

// statsColumn is one series column in an answer.
type statsColumn struct {
	vals     []float32
	decimals int
}

func (c statsColumn) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 2+len(c.vals)*6)
	b = append(b, '[')
	for i, v := range c.vals {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendStatsValue(b, v, c.decimals)
	}
	return append(b, ']'), nil
}

// statsValue is one value of a sample in an answer (null when unknown).
type statsValue struct {
	v        float32
	decimals int
}

func (v statsValue) MarshalJSON() ([]byte, error) { return appendStatsValue(nil, v.v, v.decimals), nil }

// ---- rates from a cgroup's cumulative counters ----

// cgroupReading is one read of a container's cgroup v2 files. A file that
// could not be read leaves its figures at zero with its flag clear.
type cgroupReading struct {
	usageUsec, throttledUsec       uint64 // cpu.stat
	memCurrent, memPeak            uint64 // memory.current, memory.peak
	memMax                         uint64 // memory.max; memMaxSet false for "max"
	memMaxSet                      bool
	inactiveFile                   uint64 // memory.stat
	oomKills                       uint64 // memory.events oom_kill
	memSome, memFull               uint64 // memory.pressure totals, µs
	cpuSome, ioSome                uint64 // cpu.pressure, io.pressure some totals, µs
	ioRead, ioWrite                uint64 // io.stat rbytes, wbytes summed over devices
	pids                           uint64 // pids.current
	hasCPU, hasMem, hasMemStat     bool
	hasMemPSI, hasCPUPSI, hasIOPSI bool
	hasIO, hasPids, hasPeak        bool
}

// counterRate is the change of a cumulative counter per second of dt, times
// scale; unknown when there is no earlier reading or the counter went back
// (the container started again in a new cgroup, or the kernel reset it).
func counterRate(prev, cur uint64, havePrev bool, dt, scale float64) float32 {
	if !havePrev || dt <= 0 || cur < prev {
		return unknown
	}
	return float32(float64(cur-prev) / dt * scale)
}

// containerPoint is the sample a reading makes, against the reading before
// it (prev, havePrev) dt seconds earlier in the same cgroup. Rates the
// first reading of a cgroup cannot have are unknown; pressure shares are
// held to 0..100.
func containerPoint(prev, cur *cgroupReading, havePrev bool, dt float64) [containerFieldCount]float32 {
	var p [containerFieldCount]float32
	for i := range p {
		p[i] = unknown
	}
	pct := func(a, b uint64, ok bool) float32 {
		v := counterRate(a, b, ok, dt, 100.0/1e6)
		if !isUnknown(v) {
			v = min(max(v, 0), 100)
		}
		return v
	}
	if cur.hasCPU {
		p[cfCPU] = counterRate(prev.usageUsec, cur.usageUsec, havePrev && prev.hasCPU, dt, 1e-6)
		p[cfThrottled] = counterRate(prev.throttledUsec, cur.throttledUsec, havePrev && prev.hasCPU, dt, 1e-6)
	}
	if cur.hasMem {
		p[cfMem] = float32(cur.memCurrent)
		ws := cur.memCurrent
		if cur.hasMemStat {
			ws -= min(ws, cur.inactiveFile)
		}
		p[cfWorkingSet] = float32(ws)
	}
	if cur.hasMemPSI {
		ok := havePrev && prev.hasMemPSI
		p[cfMemSome] = pct(prev.memSome, cur.memSome, ok)
		p[cfMemFull] = pct(prev.memFull, cur.memFull, ok)
	}
	if cur.hasCPUPSI {
		p[cfCPUSome] = pct(prev.cpuSome, cur.cpuSome, havePrev && prev.hasCPUPSI)
	}
	if cur.hasIOPSI {
		p[cfIOSome] = pct(prev.ioSome, cur.ioSome, havePrev && prev.hasIOPSI)
	}
	if cur.hasIO {
		p[cfIORead] = counterRate(prev.ioRead, cur.ioRead, havePrev && prev.hasIO, dt, 1)
		p[cfIOWrite] = counterRate(prev.ioWrite, cur.ioWrite, havePrev && prev.hasIO, dt, 1)
	}
	if cur.hasPids {
		p[cfPids] = float32(cur.pids)
	}
	return p
}

// ---- cgroup v2 file parsers: no allocation ----

// parseUintBytes reads a decimal number at the start of b (after spaces).
func parseUintBytes(b []byte) (uint64, bool) {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	var v uint64
	start := i
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		d := uint64(b[i] - '0')
		if v > (math.MaxUint64-d)/10 {
			return 0, false
		}
		v = v*10 + d
		i++
	}
	return v, i > start
}

// eachKV calls f for every "key value" line of a flat keyed file (cpu.stat,
// memory.stat, memory.events).
func eachKV(b []byte, f func(key []byte, v uint64)) {
	for len(b) > 0 {
		line := b
		if i := indexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			b = nil
		}
		sp := indexByte(line, ' ')
		if sp <= 0 {
			continue
		}
		if v, ok := parseUintBytes(line[sp+1:]); ok {
			f(line[:sp], v)
		}
	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// parsePSITotals reads a pressure file's "some … total=N" and "full …
// total=N" (µs stalled since the cgroup or the boot began).
func parsePSITotals(b []byte) (some, full uint64, hasSome, hasFull bool) {
	for len(b) > 0 {
		line := b
		if i := indexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			b = nil
		}
		var which *uint64
		var has *bool
		switch {
		case len(line) > 5 && string(line[:5]) == "some ":
			which, has = &some, &hasSome
		case len(line) > 5 && string(line[:5]) == "full ":
			which, has = &full, &hasFull
		default:
			continue
		}
		for i := 0; i+6 <= len(line); i++ {
			if string(line[i:i+6]) == "total=" && (i == 0 || line[i-1] == ' ') {
				if v, ok := parseUintBytes(line[i+6:]); ok {
					*which, *has = v, true
				}
				break
			}
		}
	}
	return
}

// parseIOStat sums rbytes and wbytes over the devices of an io.stat file
// ("253:0 rbytes=… wbytes=… rios=… wios=… dbytes=… dios=…").
func parseIOStat(b []byte) (read, write uint64) {
	for i := 0; i < len(b); i++ {
		if i > 0 && b[i-1] != ' ' {
			continue
		}
		switch {
		case i+7 <= len(b) && string(b[i:i+7]) == "rbytes=":
			v, _ := parseUintBytes(b[i+7:])
			read += v
		case i+7 <= len(b) && string(b[i:i+7]) == "wbytes=":
			v, _ := parseUintBytes(b[i+7:])
			write += v
		}
	}
	return
}

// parseDiskstatsRW reads the bytes read and written since boot of the
// device major:minor from /proc/diskstats (sectors read is field 6, sectors
// written field 10, in 512-byte units whatever the device's sector size).
func parseDiskstatsRW(b []byte, major, minor uint64) (read, write uint64, ok bool) {
	for len(b) > 0 {
		line := b
		if i := indexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			b = nil
		}
		var f [10][]byte
		n := 0
		for i := 0; i < len(line) && n < len(f); {
			for i < len(line) && line[i] == ' ' {
				i++
			}
			start := i
			for i < len(line) && line[i] != ' ' {
				i++
			}
			if i > start {
				f[n] = line[start:i]
				n++
			}
		}
		if n < 10 {
			continue
		}
		if ma, _ := parseUintBytes(f[0]); ma != major {
			continue
		}
		if mi, _ := parseUintBytes(f[1]); mi != minor {
			continue
		}
		r, _ := parseUintBytes(f[5])
		w, _ := parseUintBytes(f[9])
		return r * 512, w * 512, true
	}
	return 0, 0, false
}
