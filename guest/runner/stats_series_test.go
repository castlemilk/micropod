package main

import (
	"encoding/json"
	"math"
	"reflect"
	"strconv"
	"testing"
)

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func vals(n int, v float32) []float32 {
	out := make([]float32, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// A ring grows on demand, never past its limit, then overwrites its oldest
// point; setLimit keeps the newest.
func TestStatsRingGrowsWrapsAndShrinks(t *testing.T) {
	r := newStatsRing(2, 5)
	if r.bytes() != 0 {
		t.Fatalf("an empty ring holds %d bytes", r.bytes())
	}
	for i := 1; i <= 7; i++ {
		r.push(int64(i*1000), []float32{float32(i), float32(-i)})
	}
	if r.len() != 5 || cap(r.t) != 5 {
		t.Fatalf("len %d cap %d, want 5 and 5", r.len(), cap(r.t))
	}
	var times []int64
	for i := range r.len() {
		times = append(times, r.time(i))
		if v := r.values(i); v[0] != float32(r.time(i)/1000) || v[1] != -v[0] {
			t.Fatalf("point %d: %v at %d", i, v, r.time(i))
		}
	}
	if !reflect.DeepEqual(times, []int64{3000, 4000, 5000, 6000, 7000}) {
		t.Fatalf("times %v", times)
	}
	if r.first(4500) != 2 || r.first(0) != 0 || r.first(9000) != 5 {
		t.Fatalf("first: %d %d %d", r.first(4500), r.first(0), r.first(9000))
	}
	r.setLimit(3)
	if r.len() != 3 || r.time(0) != 5000 || r.time(2) != 7000 {
		t.Fatalf("after setLimit(3): len %d, %d..%d", r.len(), r.time(0), r.time(r.len()-1))
	}
	r.push(8000, []float32{8, -8})
	if r.len() != 3 || r.time(0) != 6000 || r.values(2)[0] != 8 {
		t.Fatalf("after a push at limit 3: len %d, oldest %d", r.len(), r.time(0))
	}
	r.setLimit(10)
	for i := 9; i <= 20; i++ {
		r.push(int64(i*1000), []float32{float32(i), float32(-i)})
	}
	if r.len() != 10 || r.time(0) != 11000 || r.time(9) != 20000 {
		t.Fatalf("after setLimit(10): len %d, %d..%d", r.len(), r.time(0), r.time(9))
	}
}

// A rate is the counter's change per second; the first reading of a cgroup,
// or a counter that went back (a new cgroup after a restart), has none.
func TestCounterRates(t *testing.T) {
	if v := counterRate(1_000_000, 11_000_000, true, 5, 1e-6); !near(float64(v), 2, 1e-6) {
		t.Fatalf("10 CPU-s over 5 s: %v cores, want 2", v)
	}
	for _, c := range []struct {
		prev, cur uint64
		have      bool
		dt        float64
	}{{0, 5, false, 5}, {9, 5, true, 5}, {1, 5, true, 0}} {
		if v := counterRate(c.prev, c.cur, c.have, c.dt, 1); !isUnknown(v) {
			t.Fatalf("%+v: %v, want unknown", c, v)
		}
	}
	prev := cgroupReading{usageUsec: 1_000_000, throttledUsec: 0, memSome: 0, memFull: 0, cpuSome: 0, ioSome: 0,
		ioRead: 0, ioWrite: 0, hasCPU: true, hasMemPSI: true, hasCPUPSI: true, hasIOPSI: true, hasIO: true}
	cur := cgroupReading{usageUsec: 11_000_000, throttledUsec: 2_500_000, memCurrent: 600 << 20, inactiveFile: 100 << 20,
		memSome: 2_500_000, memFull: 9_000_000, cpuSome: 500_000, ioSome: 0, ioRead: 50 << 20, ioWrite: 25 << 20, pids: 17,
		hasCPU: true, hasMem: true, hasMemStat: true, hasMemPSI: true, hasCPUPSI: true, hasIOPSI: true, hasIO: true, hasPids: true}
	p := containerPoint(&prev, &cur, true, 5)
	want := map[int]float64{cfCPU: 2, cfThrottled: 0.5, cfMem: 600 << 20, cfWorkingSet: 500 << 20, cfMemSome: 50,
		cfMemFull: 100 /* 180 % held to 100 */, cfCPUSome: 10, cfIOSome: 0, cfIORead: 10 << 20, cfIOWrite: 5 << 20, cfPids: 17}
	for f, w := range want {
		if !near(float64(p[f]), w, 1e-3*math.Max(1, w)) {
			t.Errorf("%s = %v, want %v", containerFields[f].name, p[f], w)
		}
	}
	if !isUnknown(p[cfRootFS]) || !isUnknown(p[cfVolumes]) {
		t.Errorf("sizes the reading has no word of: %v %v", p[cfRootFS], p[cfVolumes])
	}
	first := containerPoint(&cgroupReading{}, &cur, false, 0)
	for _, f := range []int{cfCPU, cfThrottled, cfMemSome, cfMemFull, cfCPUSome, cfIOSome, cfIORead, cfIOWrite} {
		if !isUnknown(first[f]) {
			t.Errorf("first reading: %s = %v, want unknown", containerFields[f].name, first[f])
		}
	}
	if first[cfMem] != float32(600<<20) || first[cfPids] != 17 {
		t.Errorf("first reading gauges: mem %v pids %v", first[cfMem], first[cfPids])
	}
	// The counter went back: the container runs again in a new cgroup.
	reset := cur
	reset.usageUsec, reset.ioRead = 300_000, 4096
	if p := containerPoint(&cur, &reset, true, 5); !isUnknown(p[cfCPU]) || !isUnknown(p[cfIORead]) || p[cfThrottled] != 0 {
		t.Errorf("after a reset: cpu %v io %v throttled %v", p[cfCPU], p[cfIORead], p[cfThrottled])
	}
}

// Samples roll up into one coarse point a minute (mean, max or min per
// column); an answer's buckets aggregate the same way, coarse points
// standing in for what the fine ring no longer holds.
func TestStatsSeriesRollupAndBuckets(t *testing.T) {
	fields := []statsField{{"rate", aggMean, 2}, {"gauge", aggMax, 0}, {"free", aggMin, 0}}
	s := newStatsSeries(fields, 720, 1440)
	base := int64(1_800_000_000_000) // a whole minute
	for i := range 36 {              // 3 minutes at 5 s
		rate := float32(i % 12)
		if i == 5 {
			rate = unknown
		}
		s.add(base+int64(i)*5000, []float32{rate, float32(i), float32(100 - i)})
	}
	s.add(base+5000, []float32{99, 99, 99}) // out of order: ignored
	if s.fine.len() != 36 || s.coarse.len() != 2 {
		t.Fatalf("fine %d coarse %d, want 36 and 2 (the third minute still open)", s.fine.len(), s.coarse.len())
	}
	// Minute 0: rates 0..11 without 5 (mean 61/11), gauge max 11, free min 89.
	if v := s.coarse.values(0); !near(float64(v[0]), 61.0/11, 1e-5) || v[1] != 11 || v[2] != 89 || s.coarse.time(0) != base {
		t.Fatalf("minute 0: %v at %d", v, s.coarse.time(0))
	}
	s.flush()
	if s.coarse.len() != 3 || s.coarse.time(2) != base+120_000 {
		t.Fatalf("flush: coarse %d, last at %d", s.coarse.len(), s.coarse.time(2))
	}
	last, latest, _ := s.latest()
	if last != base+35*5000 || latest[1] != 35 {
		t.Fatalf("latest %d %v", last, latest)
	}

	now := base + 35*5000
	w := windowFor(now, now-60_000, 30_000, 5000, 720)
	if w.step != 30_000 || w.start%30_000 != 0 || w.start > now-60_000 || w.count != int((now-w.start)/30_000)+1 {
		t.Fatalf("window %+v", w)
	}
	cols := s.bucket(w, []int{0, 1, 2})
	if len(cols) != 3 || len(cols[0]) != w.count {
		t.Fatalf("cols %d x %d", len(cols), len(cols[0]))
	}
	// The last bucket [base+150 s, base+180 s) holds samples 30..35.
	b := w.count - 1
	if w.start+int64(b)*w.step != base+150_000 || !near(float64(cols[0][b]), (6+7+8+9+10+11)/6.0, 1e-5) || cols[1][b] != 35 || cols[2][b] != 65 {
		t.Fatalf("last bucket at %d: %v %v %v", w.start+int64(b)*w.step, cols[0][b], cols[1][b], cols[2][b])
	}

	// With the fine ring cut to its newest 6 points, the time before them
	// comes from the coarse ring.
	s.fine.setLimit(6)
	w = windowFor(now, base, 60_000, 5000, 720)
	cols = s.bucket(w, []int{1})
	if w.start != base || w.count != 3 || cols[0][0] != 11 || cols[0][1] != 23 || cols[0][2] != 35 {
		t.Fatalf("coarse then fine: %+v %v", w, cols[0])
	}
	// A bucket nothing fell in is unknown.
	w = windowFor(now, now-600_000, 5000, 5000, 720)
	cols = s.bucket(w, []int{0})
	if !isUnknown(cols[0][0]) {
		t.Fatalf("an empty bucket: %v", cols[0][0])
	}
}

// The grid lines up on multiples of the step, holds at most maxPoints
// buckets, and is no finer than the samples: the interval within the last
// hour, a minute beyond it.
func TestStatsWindow(t *testing.T) {
	now := int64(1_800_000_123_456)
	w := windowFor(now, now-600_000, 0, 5000, 720)
	if w.step != 5000 || w.start%5000 != 0 || w.count != 121 {
		t.Fatalf("10 min at 5 s: %+v", w)
	}
	w = windowFor(now, now-24*3600_000, 0, 5000, 720)
	if w.step != 120_000 || w.count > 720 || w.start+int64(w.count)*w.step <= now {
		t.Fatalf("24 h: %+v", w)
	}
	w = windowFor(now, now-2*3600_000, 10_000, 5000, 720)
	if w.step != 60_000 {
		t.Fatalf("2 h asks for a minute at least: %+v", w)
	}
	w = windowFor(now, now-3600_000, 1500, 5000, 720)
	if w.step != 5000 {
		t.Fatalf("a step under the interval: %+v", w)
	}
	w = windowFor(now, now+5000, 0, 5000, 720)
	if w.count != 1 {
		t.Fatalf("from the future: %+v", w)
	}
}

func TestStatsTrimGivesBackCoarseFirst(t *testing.T) {
	s := newStatsSeries(containerFields[:], 720, 1440)
	base := int64(1_800_000_000_000)
	for i := range 360 { // 30 minutes at 5 s
		s.add(base+int64(i)*5000, vals(containerFieldCount, float32(i)))
	}
	if s.coarse.len() != 29 {
		t.Fatalf("coarse %d", s.coarse.len())
	}
	if n := s.trim(40); n != 40 || s.coarse.len() != 0 || s.fine.len() != 349 {
		t.Fatalf("trim 40: %d, coarse %d fine %d", n, s.coarse.len(), s.fine.len())
	}
	if n := s.trim(10_000); n != 348 || s.fine.len() != 1 {
		t.Fatalf("trim all: %d, fine %d (the latest stays)", n, s.fine.len())
	}
	if _, v, ok := s.latest(); !ok || v[0] != 359 {
		t.Fatalf("latest after trim: %v", v)
	}
}

func TestCgroupParsers(t *testing.T) {
	cpu := "usage_usec 123456789\nuser_usec 100\nsystem_usec 23\nnr_periods 10\nnr_throttled 2\nthrottled_usec 777\nnr_bursts 0\n"
	got := map[string]uint64{}
	eachKV([]byte(cpu), func(k []byte, v uint64) { got[string(k)] = v })
	if got["usage_usec"] != 123456789 || got["throttled_usec"] != 777 || len(got) != 7 {
		t.Fatalf("cpu.stat: %v", got)
	}
	psi := "some avg10=1.50 avg60=0.20 avg300=0.00 total=4567\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=89\n"
	if some, full, hs, hf := parsePSITotals([]byte(psi)); some != 4567 || full != 89 || !hs || !hf {
		t.Fatalf("psi: %d %d %v %v", some, full, hs, hf)
	}
	if some, _, hs, hf := parsePSITotals([]byte("some avg10=0.00 avg60=0.00 avg300=0.00 total=12")); some != 12 || !hs || hf {
		t.Fatalf("psi without full: %d %v %v", some, hs, hf)
	}
	io := "253:0 rbytes=1024 wbytes=4096 rios=1 wios=2 dbytes=0 dios=0\n7:0 rbytes=10 wbytes=20 rios=1 wios=1 dbytes=0 dios=0\n"
	if r, w := parseIOStat([]byte(io)); r != 1034 || w != 4116 {
		t.Fatalf("io.stat: %d %d", r, w)
	}
	if v, ok := parseUintBytes([]byte("max\n")); ok || v != 0 {
		t.Fatalf("memory.max max: %d %v", v, ok)
	}
	if v, ok := parseUintBytes([]byte("536870912\n")); !ok || v != 512<<20 {
		t.Fatalf("memory.max: %d %v", v, ok)
	}
	if _, ok := parseUintBytes([]byte("99999999999999999999999")); ok {
		t.Fatal("an overflowing number parsed")
	}
	diskstats := "   7       0 loop0 10 0 80 1 0 0 0 0 0 1 1 0 0 0 0 0 0\n 254       0 vda 6006 1234 1048576 900 5000 10 2097152 3000 0 4000 3900 0 0 0 0 77 12\n 254      16 vdb 1 0 8 0 2 0 16 0 0 0 0\n"
	if r, w, ok := parseDiskstatsRW([]byte(diskstats), 254, 0); !ok || r != 1048576*512 || w != 2097152*512 {
		t.Fatalf("vda: %d %d %v", r, w, ok)
	}
	if r, w, ok := parseDiskstatsRW([]byte(diskstats), 254, 16); !ok || r != 8*512 || w != 16*512 {
		t.Fatalf("vdb: %d %d %v", r, w, ok)
	}
	if _, _, ok := parseDiskstatsRW([]byte(diskstats), 8, 0); ok {
		t.Fatal("a device that is not there")
	}
}

func TestStatsJSONValues(t *testing.T) {
	for _, c := range []struct {
		v        float32
		decimals int
		want     string
	}{{unknown, 2, "null"}, {1.5, 3, "1.5"}, {2, 3, "2"}, {0.0004, 3, "0"}, {-0.0001, 2, "0"}, {1234567.6, 0, "1234568"}, {12.25, 2, "12.25"}} {
		if got := string(appendStatsValue(nil, c.v, c.decimals)); got != c.want {
			t.Errorf("%v with %d decimals: %s, want %s", c.v, c.decimals, got, c.want)
		}
	}
	b, err := json.Marshal(map[string]any{"c": statsColumn{vals: []float32{1, unknown, 2.5}, decimals: 1}, "v": statsValue{unknown, 0}})
	if err != nil || string(b) != `{"c":[1,null,2.5],"v":null}` {
		t.Fatalf("%s %v", b, err)
	}
}

// A sum column (memory.events counts since the sample before) rolls up into
// a minute's total and buckets into the events in each bucket; a container's
// first minute is counted once, though its coarse point covers the same
// samples as the fine ring.
func TestStatsSeriesSumColumns(t *testing.T) {
	fields := []statsField{{"events", aggSum, 0}, {"gauge", aggMax, 0}}
	s := newStatsSeries(fields, 720, 1440)
	base := int64(1_800_000_000_000) // a whole minute
	// It starts 20 s into the minute: 8 samples in minute 0, 12 in each
	// after, one event each (one sample unknown: the first of a start).
	for i := 4; i < 36; i++ {
		v := float32(1)
		if i == 4 {
			v = unknown
		}
		s.add(base+int64(i)*5000, []float32{v, float32(i)})
	}
	s.flush()
	if s.coarse.len() != 3 || s.coarse.values(0)[0] != 7 || s.coarse.values(1)[0] != 12 || s.coarse.values(2)[0] != 12 {
		t.Fatalf("minute sums: %v %v %v", s.coarse.values(0), s.coarse.values(1), s.coarse.values(2))
	}
	now := base + 35*5000
	w := windowFor(now, base, 60_000, 5000, 720)
	cols := s.bucket(w, []int{0, 1})
	if w.count != 3 || cols[0][0] != 7 || cols[0][1] != 12 || cols[0][2] != 12 || cols[1][0] != 11 || cols[1][2] != 35 {
		t.Fatalf("minute buckets: %+v %v %v", w, cols[0], cols[1])
	}
	w = windowFor(now, now-60_000, 30_000, 5000, 720)
	if cols = s.bucket(w, []int{0}); cols[0][w.count-1] != 6 {
		t.Fatalf("30 s buckets: %v", cols[0])
	}
	// The fine ring cut in minute 2: minutes 0 and 1 from the coarse ring,
	// minute 2 from what the fine ring still holds.
	s.fine.setLimit(6)
	w = windowFor(now, base, 60_000, 5000, 720)
	if cols = s.bucket(w, []int{0}); cols[0][0] != 7 || cols[0][1] != 12 || cols[0][2] != 6 {
		t.Fatalf("coarse then fine: %v", cols[0])
	}
	if aggSum.String() != "sum" {
		t.Fatal(aggSum.String())
	}
}

func TestPSIAndMemoryEventsParsers(t *testing.T) {
	some, full := parsePSIBytes([]byte("some avg10=93.07 avg60=88.10 avg300=60.00 total=123456789\nfull avg10=90.02 avg60=85.00 avg300=55.10 total=120000000\n"))
	if !some.ok || !full.ok || some.avg10 != 93.07 || full.avg10 != 90.02 || some.total != 123456789 || full.total != 120000000 {
		t.Fatalf("psi: %+v %+v", some, full)
	}
	// avg10 reads exactly as ParseFloat reads it: the rule's threshold is
	// compared with it.
	for _, text := range []string{"0.00", "50.00", "92.10", "100.00", "7", "12.5"} {
		v, ok := parseDecimalBytes([]byte(text + " avg60=0"))
		want, _ := strconv.ParseFloat(text, 64)
		if !ok || v != want {
			t.Errorf("%s: %v %v, want %v", text, v, ok, want)
		}
	}
	for _, bad := range []string{"", "x", ".", "1234567890123456789.5"} {
		if _, ok := parseDecimalBytes([]byte(bad)); ok {
			t.Errorf("%q read as a number", bad)
		}
	}
	if some, full := parsePSIBytes([]byte("some avg10=1.00 avg60=0.00 avg300=0.00 total=12\n")); !some.ok || full.ok {
		t.Fatalf("no full line: %+v %+v", some, full)
	}
	if some, _ := parsePSIBytes([]byte("some avg10=x avg60=0.00 avg300=0.00 total=12\n")); some.ok {
		t.Fatalf("a bad avg10: %+v", some)
	}
	ev := parseMemoryEventsBytes([]byte("low 0\nhigh 3\nmax 204292\noom 2\noom_kill 1\noom_group_kill 0\n"))
	if !ev.ok || ev.max != 204292 || ev.oom != 2 || ev.oomKill != 1 {
		t.Fatalf("memory.events: %+v", ev)
	}
}

// The memory-pressure rule's reads in a sample: avg10 as read, the shares
// over the time between the two reads of memory.pressure (not the pass's),
// and memory.events as counts since the sample before.
func TestContainerPointPressureAndEvents(t *testing.T) {
	at := int64(1_800_000_000) * 1e9
	prev := cgroupReading{memSome: 1_000_000, memFull: 0, hasMemPSI: true, memPSIAt: at,
		eventsMax: 100, eventsOOM: 1, oomKills: 1, hasEvents: true}
	cur := cgroupReading{memSome: 3_000_000, memFull: 1_000_000, memSomeAvg10: 41.5, memFullAvg10: 18.25, hasMemPSI: true,
		memPSIAt: at + 4e9, eventsMax: 160, eventsOOM: 3, oomKills: 2, hasEvents: true}
	p := containerPoint(&prev, &cur, true, 5) // the pass's 5 s; the reads were 4 s apart
	for f, w := range map[int]float64{cfMemSome: 50, cfMemFull: 25, cfMemSomeAvg10: 41.5, cfMemFullAvg10: 18.25,
		cfMemEventsMax: 60, cfMemEventsOOM: 2, cfMemEventsOOMKill: 1} {
		if !near(float64(p[f]), w, 1e-4) {
			t.Errorf("%s = %v, want %v", containerFields[f].name, p[f], w)
		}
	}
	// The same read twice: no share, never a division by zero.
	if p := containerPoint(&cur, &cur, true, 5); !isUnknown(p[cfMemSome]) || p[cfMemEventsMax] != 0 {
		t.Errorf("the same read again: share %v events %v", p[cfMemSome], p[cfMemEventsMax])
	}
	first := containerPoint(&cgroupReading{}, &cur, false, 0)
	if !isUnknown(first[cfMemEventsMax]) || !isUnknown(first[cfMemEventsOOMKill]) || first[cfMemFullAvg10] != 18.25 {
		t.Errorf("first reading: events %v avg10 %v", first[cfMemEventsMax], first[cfMemFullAvg10])
	}
	// A counter that went back (a new cgroup): unknown, not a huge count.
	reset := cur
	reset.eventsMax = 3
	if p := containerPoint(&cur, &reset, true, 5); !isUnknown(p[cfMemEventsMax]) || p[cfMemEventsOOM] != 0 {
		t.Errorf("after a reset: %v %v", p[cfMemEventsMax], p[cfMemEventsOOM])
	}
	none := containerPoint(&prev, &cgroupReading{}, true, 5)
	if !isUnknown(none[cfMemSomeAvg10]) || !isUnknown(none[cfMemEventsOOM]) {
		t.Errorf("files not read: %v %v", none[cfMemSomeAvg10], none[cfMemEventsOOM])
	}
}
