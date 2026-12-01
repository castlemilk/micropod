package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const gib = 1 << 30

// pressureRun feeds samples every interval and returns the verdicts.
type pressureRun struct {
	t   memoryPressureTracker
	pol memoryPressurePolicy
	now time.Time
}

func newPressureRun(pol memoryPressurePolicy) *pressureRun {
	return &pressureRun{pol: pol, now: time.Unix(1_800_000_000, 0)}
}

// step advances by d and observes a sample.
func (r *pressureRun) step(d time.Duration, s memoryPressureSample) memoryPressureVerdict {
	r.now = r.now.Add(d)
	s.at = r.now
	return r.t.observe(s, r.pol)
}

// thrashing is the 30 Nov container: at its 8 GiB limit, full avg10 90.
func thrashing(maxEvents uint64) memoryPressureSample {
	return memoryPressureSample{fullAvg10: 90, current: 8*gib - 50<<20, limit: 8 * gib, maxEvents: maxEvents, hasEvents: true}
}

func TestMemoryPressureKillsSustainedThrashAfterTheWindow(t *testing.T) {
	r := newPressureRun(defaultMemoryPressurePolicy())
	if v := r.step(2*time.Second, thrashing(100)); v != pressureHotStart {
		t.Fatalf("first hot sample: %v, want hot start", v)
	}
	acted := 0
	for i := 1; i <= 40; i++ {
		v := r.step(2*time.Second, thrashing(uint64(100+i*1000)))
		switch {
		case i < 30 && v != pressureHot:
			t.Fatalf("sample %d (%d s hot): %v, want hot", i, 2*i, v)
		case i == 30 && v != pressureAct:
			t.Fatalf("sample %d (60 s hot): %v, want the verdict", i, v)
		case i > 30 && v != pressureHot:
			t.Fatalf("sample %d after the verdict: %v, want hot (one verdict a run)", i, v)
		}
		if v == pressureAct {
			acted++
		}
	}
	if acted != 1 || r.t.peak != 90 {
		t.Fatalf("verdicts %d, peak %v", acted, r.t.peak)
	}
	// It cools: the run is over, not eased (it had its verdict).
	if v := r.step(2*time.Second, memoryPressureSample{fullAvg10: 3}); v != pressureCool {
		t.Fatalf("cool after a verdict: %v", v)
	}
	if v := r.step(2*time.Second, thrashing(99_000)); v != pressureHotStart {
		t.Fatalf("a new run after cooling: %v", v)
	}
}

func TestMemoryPressureSparesBriefSpikesAndInterruptedRuns(t *testing.T) {
	r := newPressureRun(defaultMemoryPressurePolicy())
	// A link step: 40 s at the limit over the threshold, then it eases.
	r.step(2*time.Second, thrashing(1))
	for i := 1; i <= 20; i++ {
		if v := r.step(2*time.Second, thrashing(uint64(1+i))); v == pressureAct {
			t.Fatalf("killed a 40 s spike at sample %d", i)
		}
	}
	if v := r.step(2*time.Second, memoryPressureSample{fullAvg10: 30, current: 8 * gib, limit: 8 * gib}); v != pressureEased {
		t.Fatalf("below the threshold after a hot run: %v, want eased", v)
	}
	// 58 s hot, one sample under, 58 s hot again: never 60 s in a row.
	for round := 0; round < 3; round++ {
		r.step(2*time.Second, thrashing(1))
		for i := 1; i <= 29; i++ {
			if v := r.step(2*time.Second, thrashing(uint64(i+1))); v == pressureAct {
				t.Fatalf("round %d: acted after %d s", round, 2*i)
			}
		}
		r.step(2*time.Second, memoryPressureSample{fullAvg10: 49.9, current: 8 * gib, limit: 8 * gib})
	}
}

func TestMemoryPressureJudgesOnlyAContainersOwnLimit(t *testing.T) {
	pol := defaultMemoryPressurePolicy()
	cases := []struct {
		name string
		s    memoryPressureSample
		// limitMet: its charges meet memory.max (events rise) every sample.
		limitMet bool
	}{
		// The machine is short, the container is not at its limit: its
		// stall is not of its own making.
		{"well under its limit", memoryPressureSample{fullAvg10: 95, current: 2 * gib, limit: 8 * gib, hasEvents: true}, false},
		{"no limit", memoryPressureSample{fullAvg10: 95, current: 8 * gib, limit: 0, hasEvents: true}, true},
		{"at its limit, under the threshold", memoryPressureSample{fullAvg10: 49.99, current: 8 * gib, limit: 8 * gib, hasEvents: true}, true},
	}
	for _, c := range cases {
		r := newPressureRun(pol)
		for i := 0; i < 100; i++ {
			if c.limitMet {
				c.s.maxEvents = uint64(i * 100)
			}
			if v := r.step(2*time.Second, c.s); v != pressureCool {
				t.Fatalf("%s: sample %d: %v, want cool", c.name, i, v)
			}
		}
	}
}

func TestMemoryPressureAtLimitByMaxEvents(t *testing.T) {
	// 90 % of the limit in use, but every sample's charges met memory.max
	// (reclaim keeps it under the 95 % mark): at its limit from the second
	// sample with events on.
	r := newPressureRun(defaultMemoryPressurePolicy())
	under := memoryPressureSample{fullAvg10: 80, current: 9 * gib / 10, limit: gib, hasEvents: true, maxEvents: 10}
	if v := r.step(2*time.Second, under); v != pressureCool {
		t.Fatalf("first sample has no events to compare: %v", v)
	}
	under.maxEvents = 500
	if v := r.step(2*time.Second, under); v != pressureHotStart {
		t.Fatalf("max events rose: %v, want hot start", v)
	}
	if v := r.step(2*time.Second, under); v != pressureEased {
		t.Fatalf("max events did not rise and under 95 %%: %v, want eased", v)
	}
	// A sample that did not read the events cannot prove the limit was met.
	r = newPressureRun(defaultMemoryPressurePolicy())
	r.step(2*time.Second, memoryPressureSample{fullAvg10: 80, current: 9 * gib / 10, limit: gib, maxEvents: 0})
	if v := r.step(2*time.Second, under); v != pressureCool {
		t.Fatalf("previous sample read no events: %v, want cool", v)
	}
}

func TestMemoryPressureCountsOnlyObservedTime(t *testing.T) {
	r := newPressureRun(defaultMemoryPressurePolicy())
	r.step(2*time.Second, thrashing(1))
	// The Mac slept for two hours between two hot samples: 10 s of it count.
	if v := r.step(2*time.Hour, thrashing(2)); v != pressureHot || r.t.hotFor != memoryPressureMaxStep {
		t.Fatalf("after a 2 h gap: %v hot for %s, want hot for %s", v, r.t.hotFor, memoryPressureMaxStep)
	}
	// A clock that went backwards adds nothing.
	r.now = r.now.Add(-time.Minute)
	if v := r.step(0, thrashing(3)); v != pressureHot || r.t.hotFor != memoryPressureMaxStep {
		t.Fatalf("clock went back: %v hot for %s", v, r.t.hotFor)
	}
	// Slow samples (an engine starved by the thrash) still reach a verdict.
	n := 0
	for v := pressureHot; v != pressureAct; n++ {
		v = r.step(7*time.Second, thrashing(uint64(10+n)))
		if n > 20 {
			t.Fatal("no verdict with 7 s samples")
		}
	}
	if r.t.hotFor < 60*time.Second || r.t.hotFor > 67*time.Second {
		t.Fatalf("verdict after %s hot", r.t.hotFor)
	}
}

func TestMemoryPressurePolicyWindowAndThreshold(t *testing.T) {
	r := newPressureRun(memoryPressurePolicy{Action: memoryPressureKill, FullAvg10: 20, Seconds: 10})
	s := memoryPressureSample{fullAvg10: 25, current: gib, limit: gib}
	r.step(2*time.Second, s)
	var v memoryPressureVerdict
	for i := 0; i < 5; i++ {
		v = r.step(2*time.Second, s)
	}
	if v != pressureAct {
		t.Fatalf("10 s at 25 %% with threshold 20: %v, want the verdict", v)
	}
}

func TestParseMemoryPressurePolicy(t *testing.T) {
	ok := []struct {
		raw  string
		want memoryPressurePolicy
	}{
		{`{}`, defaultMemoryPressurePolicy()},
		{`{"action":"report"}`, memoryPressurePolicy{Action: "report", FullAvg10: 50, Seconds: 60}},
		{`{"action":"off"}`, memoryPressurePolicy{Action: "off", FullAvg10: 50, Seconds: 60}},
		{`{"action":"kill","fullAvg10":35.5,"seconds":120}`, memoryPressurePolicy{Action: "kill", FullAvg10: 35.5, Seconds: 120}},
		{`{"fullAvg10":10,"seconds":3600}`, memoryPressurePolicy{Action: "kill", FullAvg10: 10, Seconds: 3600}},
	}
	for _, c := range ok {
		got, err := parseMemoryPressurePolicy(json.RawMessage(c.raw))
		if err != nil || got != c.want {
			t.Errorf("%s: %+v, %v; want %+v", c.raw, got, err, c.want)
		}
	}
	bad := []string{
		`{"action":"kil"}`, `{"action":3}`, `{"fullAvg10":9.9}`, `{"fullAvg10":101}`, `{"fullAvg10":"50"}`,
		`{"seconds":9}`, `{"seconds":3601}`, `{"seconds":60.5}`, `{"window":60}`, `"kill"`, `[]`, `null`,
		`{"action":"off","seconds":1}`,
	}
	for _, raw := range bad {
		got, err := parseMemoryPressurePolicy(json.RawMessage(raw))
		if err == nil {
			t.Errorf("%s: accepted", raw)
		}
		// The stricter reading stands in: the rule on, at its defaults.
		if got != defaultMemoryPressurePolicy() {
			t.Errorf("%s: %+v, want the defaults", raw, got)
		}
	}
}

func TestMemoryPressureReason(t *testing.T) {
	got := memoryPressureReason(8*gib, defaultMemoryPressurePolicy(), 92.14, 8*gib-53<<20)
	want := "killed: sustained memory pressure at its 8 GiB limit (memory stall full avg10 50 % or more for 60 s; last 92.1 %, 7.95 GiB in use)"
	if got != want {
		t.Fatalf("reason:\n got %s\nwant %s", got, want)
	}
	for n, want := range map[uint64]string{512 << 20: "512 MiB", 3 * gib / 2: "1.5 GiB", 48 * gib: "48 GiB", 1536: "1.5 KiB", 100: "100 B", 1023 << 20: "1023 MiB"} {
		if got := formatBytesShort(n); got != want {
			t.Errorf("formatBytesShort(%d) = %s, want %s", n, got, want)
		}
	}
}

func TestParseMemoryPressureFiles(t *testing.T) {
	psi := "some avg10=93.07 avg60=88.10 avg300=60.00 total=123456789\nfull avg10=90.02 avg60=85.00 avg300=55.10 total=120000000\n"
	if v, ok := parseMemoryPressureFull(psi); !ok || v != 90.02 {
		t.Fatalf("full avg10: %v %v", v, ok)
	}
	if _, ok := parseMemoryPressureFull("some avg10=1.00 avg60=0 avg300=0 total=1\n"); ok {
		t.Fatal("no full line read as a value")
	}
	if _, ok := parseMemoryPressureFull("full avg10=x avg60=0\n"); ok {
		t.Fatal("a bad number read as a value")
	}
	if v, ok := parseCgroupLimit("max\n"); !ok || v != 0 {
		t.Fatalf("memory.max max: %v %v", v, ok)
	}
	if v, ok := parseCgroupLimit("8589934592\n"); !ok || v != 8*gib {
		t.Fatalf("memory.max bytes: %v %v", v, ok)
	}
	if _, ok := parseCgroupLimit("lots"); ok {
		t.Fatal("memory.max garbage")
	}
	events := "low 0\nhigh 0\nmax 204292\noom 0\noom_kill 0\noom_group_kill 0\n"
	if ev := parseMemoryEventsBytes([]byte(events)); !ev.ok || ev.max != 204292 {
		t.Fatalf("memory.events max: %+v", ev)
	}
	if ev := parseMemoryEventsBytes([]byte("low 0\nhigh 0\n")); ev.ok {
		t.Fatal("no max line read as a value")
	}
	if !strings.Contains(memoryPressureReason(gib/2, defaultMemoryPressurePolicy(), 70, gib/2), "at its 512 MiB limit") {
		t.Fatal("reason names the limit")
	}
}
