package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// fakeMemoryCgroup is a directory with the files the rule reads, and a
// cgroup.kill that records the kill.
type fakeMemoryCgroup struct {
	t      *testing.T
	dir    string
	events uint64
}

func newFakeMemoryCgroup(t *testing.T) *fakeMemoryCgroup {
	f := &fakeMemoryCgroup{t: t, dir: t.TempDir()}
	f.set(0, 0, 512<<20)
	if err := os.WriteFile(filepath.Join(f.dir, "cgroup.kill"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

// set writes one sample's files: full avg10, memory.current, memory.max; a
// current at the limit also counts charges that met it.
func (f *fakeMemoryCgroup) set(full float64, current, limit uint64) {
	f.t.Helper()
	if current >= limit {
		f.events += 1000
	}
	files := map[string]string{
		"memory.pressure": fmt.Sprintf("some avg10=%.2f avg60=0.00 avg300=0.00 total=1\nfull avg10=%.2f avg60=0.00 avg300=0.00 total=1\n", full+1, full),
		"memory.current":  fmt.Sprint(current),
		"memory.max":      fmt.Sprint(limit),
		"memory.events":   fmt.Sprintf("low 0\nhigh 0\nmax %d\noom 0\noom_kill 0\n", f.events),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fakeMemoryCgroup) killed() bool {
	b, err := os.ReadFile(filepath.Join(f.dir, "cgroup.kill"))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b) == "1"
}

type pressureHarness struct {
	s      *dockerEngine
	c      *dockerContainer
	cg     *fakeMemoryCgroup
	stderr []string
	now    time.Time
}

func newPressureHarness(t *testing.T) *pressureHarness {
	h := &pressureHarness{s: &dockerEngine{}, cg: newFakeMemoryCgroup(t), now: time.Unix(1_800_000_000, 0)}
	h.c = &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("ab", 32), Name: "cf-attempt-149b27b59783", Phase: "running", RuntimeID: "runtime-1"}}
	h.s.memoryPressure.add(h.c, "runtime-1", h.cg.dir, func(stream string, data []byte) error {
		h.stderr = append(h.stderr, stream+": "+string(data))
		return nil
	})
	return h
}

// rounds runs n rounds 2 s apart with the cgroup at full avg10 full, at its
// 512 MiB limit.
func (h *pressureHarness) rounds(n int, full float64, pol memoryPressurePolicy) {
	for i := 0; i < n; i++ {
		h.cg.set(full, 512<<20, 512<<20)
		h.s.memoryPressureRound(context.Background(), pol, h.now)
		h.now = h.now.Add(2 * time.Second)
	}
}

func TestMemoryPressureRoundKillsAThrashingContainer(t *testing.T) {
	h := newPressureHarness(t)
	pol := memoryPressurePolicy{Action: memoryPressureKill, FullAvg10: 50, Seconds: 10}
	h.rounds(5, 92, pol) // hot start, then 8 s hot
	if h.cg.killed() || h.c.PressureKill != "" {
		t.Fatal("killed before its 10 s")
	}
	if got := h.s.memoryPressure.metrics.hot.Load(); got != 1 {
		t.Fatalf("hot gauge %d, want 1", got)
	}
	h.rounds(1, 92, pol)
	if !h.cg.killed() {
		t.Fatal("cgroup.kill not written after 10 s hot")
	}
	want := "killed: sustained memory pressure at its 512 MiB limit (memory stall full avg10 50 % or more for 10 s; last 92.0 %, 512 MiB in use)"
	if h.c.PressureKill != want {
		t.Fatalf("PressureKill %q, want %q", h.c.PressureKill, want)
	}
	if len(h.stderr) != 1 || h.stderr[0] != "stderr: micropod: "+want+"\n" {
		t.Fatalf("container log: %q", h.stderr)
	}
	m := h.s.memoryPressure.metrics.snapshot(pol)
	if m["memory_pressure_kills_total"] != uint64(1) || m["memory_pressure_runs_total"] != uint64(1) || m["memory_pressure_watched"] != int64(1) {
		t.Fatalf("metrics %v", m)
	}
	// The exit that follows: SIGKILL's 137, reported as an OOM kill.
	h.c.settleOOMKill(result{ExitCode: 137, ExitKnown: true, Reason: "Error"})
	if !h.c.OOMKilled || h.c.stateError() != want {
		t.Fatalf("after the exit: OOMKilled %v, State.Error %q", h.c.OOMKilled, h.c.stateError())
	}
	h.s.memoryPressure.remove("runtime-1")
	h.s.memoryPressure.remove("runtime-1")
	if w, hot := h.s.memoryPressure.metrics.watched.Load(), h.s.memoryPressure.metrics.hot.Load(); w != 0 || hot != 0 {
		t.Fatalf("after remove: watched %d hot %d", w, hot)
	}
}

func TestMemoryPressureRoundSparesWhatItMustNotKill(t *testing.T) {
	kill := memoryPressurePolicy{Action: memoryPressureKill, FullAvg10: 50, Seconds: 10}
	t.Run("report", func(t *testing.T) {
		h := newPressureHarness(t)
		pol := kill
		pol.Action = memoryPressureReport
		h.rounds(20, 92, pol)
		if h.cg.killed() || h.c.PressureKill != "" || len(h.stderr) != 0 {
			t.Fatal("report mode killed")
		}
		if got := h.s.memoryPressure.metrics.reports.Load(); got != 1 {
			t.Fatalf("reports %d, want 1 (one a run)", got)
		}
	})
	t.Run("off", func(t *testing.T) {
		h := newPressureHarness(t)
		pol := kill
		pol.Action = memoryPressureOff
		h.rounds(20, 92, pol)
		if h.cg.killed() || h.s.memoryPressure.metrics.runs.Load() != 0 {
			t.Fatal("off judged")
		}
	})
	t.Run("paused", func(t *testing.T) {
		h := newPressureHarness(t)
		h.rounds(4, 92, kill)
		h.c.paused = true
		h.rounds(20, 92, kill)
		if h.cg.killed() {
			t.Fatal("killed a frozen container")
		}
		if got := h.s.memoryPressure.metrics.hot.Load(); got != 0 {
			t.Fatalf("hot gauge %d while paused", got)
		}
		// Thawed: its count starts again.
		h.c.paused = false
		h.rounds(5, 92, kill)
		if h.cg.killed() {
			t.Fatal("the hot run before the pause counted")
		}
		h.rounds(1, 92, kill)
		if !h.cg.killed() {
			t.Fatal("not killed 10 s after the thaw")
		}
	})
	t.Run("eases", func(t *testing.T) {
		h := newPressureHarness(t)
		h.rounds(4, 92, kill)
		h.rounds(1, 20, kill)
		h.rounds(4, 92, kill)
		if h.cg.killed() {
			t.Fatal("killed across a break")
		}
		if got := h.s.memoryPressure.metrics.eased.Load(); got != 1 {
			t.Fatalf("eased %d", got)
		}
	})
	t.Run("another start", func(t *testing.T) {
		h := newPressureHarness(t)
		h.rounds(4, 92, kill)
		h.c.RuntimeID = "runtime-2" // the start it followed has ended
		h.rounds(20, 92, kill)
		if h.cg.killed() {
			t.Fatal("killed a start it was not following")
		}
	})
	t.Run("exited meanwhile", func(t *testing.T) {
		h := newPressureHarness(t)
		h.rounds(4, 92, kill)
		h.c.taskEnded = true
		h.rounds(20, 92, kill)
		if h.cg.killed() || h.c.PressureKill != "" {
			t.Fatal("killed a container whose process had exited")
		}
	})
	t.Run("gone cgroup", func(t *testing.T) {
		h := newPressureHarness(t)
		h.rounds(5, 92, kill)
		os.RemoveAll(h.cg.dir)
		h.s.memoryPressureRound(context.Background(), kill, h.now)
		if h.s.memoryPressure.metrics.killFailures.Load() != 0 {
			t.Fatal("a cgroup that went with its container counted as a failed kill")
		}
	})
}

func TestSettleOOMKill(t *testing.T) {
	reason := "killed: sustained memory pressure at its 8 GiB limit (…)"
	cases := []struct {
		name         string
		pressureKill string
		res          result
		oom          bool
		keep         bool
	}{
		{"the kernel's OOM kill", "", result{ExitCode: 137, ExitKnown: true, Reason: "OOMKilled"}, true, false},
		{"a plain exit", "", result{ExitCode: 0, ExitKnown: true, Reason: "Completed"}, false, false},
		{"a docker kill", "", result{ExitCode: 137, ExitKnown: true, Reason: "Error"}, false, false},
		{"the engine's pressure kill", reason, result{ExitCode: 137, ExitKnown: true, Reason: "Error"}, true, true},
		{"exited 0 before the kill landed", reason, result{ExitCode: 0, ExitKnown: true, Reason: "Completed"}, false, false},
		{"exit unknown", reason, result{}, false, false},
	}
	for _, c := range cases {
		ct := &dockerContainer{dockerRecord: dockerRecord{PressureKill: c.pressureKill}}
		ct.settleOOMKill(c.res)
		if ct.OOMKilled != c.oom || (ct.PressureKill != "") != c.keep {
			t.Errorf("%s: OOMKilled %v PressureKill %q", c.name, ct.OOMKilled, ct.PressureKill)
		}
	}
	// A runtime failure's message comes first.
	ct := &dockerContainer{dockerRecord: dockerRecord{PressureKill: reason, Failure: "OCI runtime failed"}}
	if ct.stateError() != "OCI runtime failed" {
		t.Fatalf("State.Error %q", ct.stateError())
	}
}

func TestCachePolicyMemoryPressure(t *testing.T) {
	// Absent: the defaults, and the policy's JSON (and digest) as before.
	pol, err := parseCachePolicy([]byte(`{"mode":"auto"}`))
	if err != nil || pol.MemoryPressure != nil || pol.memoryPressure() != defaultMemoryPressurePolicy() {
		t.Fatalf("absent: %+v %v", pol.MemoryPressure, err)
	}
	if b, _ := json.Marshal(pol); strings.Contains(string(b), "memoryPressure") {
		t.Fatalf("absent key written: %s", b)
	}
	if pol.digest() != defaultCachePolicy().digest() {
		t.Fatal("an absent key changed the digest")
	}
	pol, err = parseCachePolicy([]byte(`{"mode":"auto","memoryPressure":{"action":"report","fullAvg10":40,"seconds":90}}`))
	if err != nil || pol.memoryPressure() != (memoryPressurePolicy{Action: "report", FullAvg10: 40, Seconds: 90}) {
		t.Fatalf("set: %+v %v", pol.MemoryPressure, err)
	}
	// A bad value keeps the rule on at its defaults, and the rest of the
	// policy as written: it never fails the cache policy closed.
	pol, err = parseCachePolicy([]byte(`{"mode":"auto","defaultTrust":"untrusted","memoryPressure":{"action":"never"}}`))
	if err != nil || pol.memoryPressure() != defaultMemoryPressurePolicy() || pol.DefaultTrust != trustUntrusted || pol.Mode != "auto" {
		t.Fatalf("bad value: %+v %v", pol, err)
	}
	pol, err = parseCachePolicy([]byte(`{"memoryPressure":null}`))
	if err != nil || pol.MemoryPressure != nil {
		t.Fatalf("null: %+v %v", pol.MemoryPressure, err)
	}
}

// Starts and exits add and remove entries while the watcher reads them; the
// hot gauge ends at zero (run with -race).
func TestMemoryPressureWatchRemoveDuringRounds(t *testing.T) {
	h := newPressureHarness(t)
	pol := memoryPressurePolicy{Action: memoryPressureReport, FullAvg10: 50, Seconds: 3600}
	h.cg.set(92, 512<<20, 512<<20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		now := h.now
		for i := 0; i < 500; i++ {
			h.s.memoryPressureRound(context.Background(), pol, now)
			now = now.Add(2 * time.Second)
		}
	}()
	for i := 0; i < 500; i++ {
		h.s.memoryPressure.remove("runtime-1")
		h.s.memoryPressure.add(h.c, "runtime-1", h.cg.dir, nil)
	}
	<-done
	h.s.memoryPressure.remove("runtime-1")
	if w, hot := h.s.memoryPressure.metrics.watched.Load(), h.s.memoryPressure.metrics.hot.Load(); w != 0 || hot != 0 {
		t.Fatalf("watched %d hot %d, want 0 0", w, hot)
	}
}

// The rule publishes each round what it read and what it made of the
// container, for the stats sampler: every state, the hot run's start, and
// memory.events only while the sampler runs or the container is over the
// threshold (what it read before the sampler reused its reads).
func TestMemoryPressureViewStates(t *testing.T) {
	kill := memoryPressurePolicy{Action: memoryPressureKill, FullAvg10: 50, Seconds: 10}
	view := func(h *pressureHarness) *memoryPressureView { return h.s.memoryPressure.view("runtime-1") }
	cool := func(h *pressureHarness, pol memoryPressurePolicy) {
		h.cg.set(20, 100<<20, 512<<20)
		h.s.memoryPressureRound(context.Background(), pol, h.now)
		h.now = h.now.Add(2 * time.Second)
	}
	t.Run("cool, hot, killed", func(t *testing.T) {
		h := newPressureHarness(t)
		if view(h) != nil {
			t.Fatal("a view before the first round")
		}
		cool(h, kill)
		v := view(h)
		if v == nil || v.state != memoryPressureCool || !v.hasPSI || v.full.avg10 != 20 || v.some.avg10 != 21 || v.events.ok || !v.hotSince.IsZero() {
			t.Fatalf("cool: %+v", v)
		}
		start := h.now
		h.rounds(3, 92, kill)
		v = view(h)
		if v.state != memoryPressureHot || !v.hotSince.Equal(start) || v.hotFor != 4*time.Second || v.peak != 92 || !v.events.ok || v.reason != "" {
			t.Fatalf("hot: %+v", v)
		}
		h.rounds(3, 92, kill)
		if v = view(h); v.state != memoryPressureKilled || v.reason != h.c.PressureKill || h.c.PressureKill == "" || v.hotFor != 10*time.Second {
			t.Fatalf("killed: %+v (PressureKill %q)", v, h.c.PressureKill)
		}
		// Its processes have not gone yet: still killed, not judged again.
		h.rounds(1, 92, kill)
		if v = view(h); v.state != memoryPressureKilled || h.s.memoryPressure.metrics.kills.Load() != 1 {
			t.Fatalf("after the kill: %+v", v)
		}
	})
	t.Run("report holds would_kill until the run eases", func(t *testing.T) {
		h := newPressureHarness(t)
		report := kill
		report.Action = memoryPressureReport
		h.rounds(6, 92, report)
		v := view(h)
		if v.state != memoryPressureWouldKill || !strings.HasPrefix(v.reason, "killed: sustained memory pressure at its 512 MiB limit") || h.cg.killed() {
			t.Fatalf("report: %+v", v)
		}
		h.rounds(5, 92, report)
		if v = view(h); v.state != memoryPressureWouldKill || v.hotFor != 20*time.Second {
			t.Fatalf("still hot after the report: %+v", v)
		}
		cool(h, report)
		if v = view(h); v.state != memoryPressureCool || v.reason != "" || !v.hotSince.IsZero() || v.peak != 0 {
			t.Fatalf("eased: %+v", v)
		}
	})
	t.Run("eases before a verdict", func(t *testing.T) {
		h := newPressureHarness(t)
		h.rounds(3, 92, kill)
		cool(h, kill)
		if v := view(h); v.state != memoryPressureCool || !v.hotSince.IsZero() || h.s.memoryPressure.metrics.eased.Load() != 1 {
			t.Fatalf("eased: %+v", v)
		}
	})
	t.Run("kill refused", func(t *testing.T) {
		h := newPressureHarness(t)
		// cgroup.kill cannot be written (a kernel without it, here a
		// directory) and the runtime refuses the stop.
		if err := os.Remove(filepath.Join(h.cg.dir, "cgroup.kill")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(h.cg.dir, "cgroup.kill"), 0o755); err != nil {
			t.Fatal(err)
		}
		h.s.node.runtime = restartTestRuntime{stop: func(context.Context, *cri.StopContainerRequest) (*cri.StopContainerResponse, error) {
			return nil, errors.New("runtime unavailable")
		}}
		h.rounds(6, 92, kill)
		v := view(h)
		if v.state != memoryPressureKillFailed || !strings.HasPrefix(v.reason, "killed: ") || h.c.PressureKill != "" ||
			h.s.memoryPressure.metrics.killFailures.Load() != 1 {
			t.Fatalf("refused: %+v (PressureKill %q)", v, h.c.PressureKill)
		}
		h.rounds(3, 92, kill)
		if v = view(h); v.state != memoryPressureKillFailed || h.s.memoryPressure.metrics.killFailures.Load() != 1 {
			t.Fatalf("judged again in the same run: %+v", v)
		}
		cool(h, kill)
		if v = view(h); v.state != memoryPressureCool {
			t.Fatalf("eased: %+v", v)
		}
	})
	t.Run("off and paused read only for the stats", func(t *testing.T) {
		h := newPressureHarness(t)
		off := kill
		off.Action = memoryPressureOff
		h.rounds(3, 92, off)
		if view(h) != nil {
			t.Fatal("off without the stats sampler read the cgroup")
		}
		h.s.statsSeries = newContainerStats(h.s) // the sampler runs
		h.rounds(3, 92, off)
		v := view(h)
		if v == nil || v.state != memoryPressureNotJudged || !v.hasPSI || !v.events.ok || v.events.max == 0 || h.s.memoryPressure.metrics.runs.Load() != 0 {
			t.Fatalf("off with the sampler: %+v", v)
		}
		h.rounds(2, 92, kill)
		h.c.paused = true
		h.rounds(3, 92, kill)
		if v = view(h); v.state != memoryPressureNotJudged || !v.hotSince.IsZero() || h.s.memoryPressure.metrics.hot.Load() != 0 {
			t.Fatalf("paused: %+v", v)
		}
		// Under the threshold, the events are read only for the sampler.
		h.c.paused = false
		cool(h, kill)
		if v = view(h); v.state != memoryPressureCool || !v.events.ok {
			t.Fatalf("cool with the sampler: %+v", v)
		}
	})
}
