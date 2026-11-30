package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// statsRig is an engine with a stats store whose cgroups and /proc are
// directories of the test's.
type statsRig struct {
	t          *testing.T
	s          *dockerEngine
	cs         *containerStats
	cgroupRoot string
	proc       string
	now        time.Time
}

func newStatsRig(t *testing.T, policy string) *statsRig {
	t.Helper()
	s := engineForPolicy(t, policy)
	proc := t.TempDir()
	for name, body := range map[string]string{
		"stat":            "cpu  1000 0 1000 8000 0 0 0 0 0 0\n",
		"meminfo":         "MemTotal:       16777216 kB\nMemAvailable:   12582912 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n",
		"loadavg":         "1.50 1.00 0.50 2/300 4000\n",
		"pressure/cpu":    "some avg10=0.00 avg60=0.00 avg300=0.00 total=1000000\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		"pressure/memory": "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		"pressure/io":     "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(proc, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s.capacity.proc = proc
	cs := newContainerStats(s)
	cs.cgroupRoot, cs.proc = t.TempDir(), proc
	s.statsSeries = cs
	return &statsRig{t: t, s: s, cs: cs, cgroupRoot: cs.cgroupRoot, proc: proc,
		now: time.UnixMilli(1_800_000_000_000)}
}

func statsRuntimeID(n int) string { return fmt.Sprintf("%064x", n) }

// container adds a running container with a cgroup of its own.
func (r *statsRig) container(id, name, createdBy string, labels map[string]string) *dockerContainer {
	r.t.Helper()
	c := &dockerContainer{dockerRecord: dockerRecord{ID: id, Name: name, Phase: "running", CreatedBy: createdBy,
		Created: r.now.Add(-time.Minute), Started: r.now.Add(-time.Minute), ImageID: "sha256:" + strings.Repeat("e", 64),
		Config: dockerConfig{Image: "golang:1.25", Labels: labels}}, changed: make(chan struct{})}
	r.s.containers[id] = c
	return c
}

// run gives c a runtime container whose cgroup reads as the counters.
func (r *statsRig) run(c *dockerContainer, runtimeID string) {
	c.RuntimeID, c.Phase, c.taskEnded = runtimeID, "running", false
	r.cgroup(runtimeID, cgroupCounters{})
}

type cgroupCounters struct {
	usageUsec, throttledUsec, mem, peak, inactive, memSome, memFull, ioRead, ioWrite, pids, oomKills uint64
	max                                                                                              string
}

func (r *statsRig) cgroup(runtimeID string, c cgroupCounters) {
	r.t.Helper()
	dir := filepath.Join(r.cgroupRoot, runtimeID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		r.t.Fatal(err)
	}
	if c.max == "" {
		c.max = "max"
	}
	files := map[string]string{
		"cpu.stat":        fmt.Sprintf("usage_usec %d\nuser_usec 0\nsystem_usec 0\nnr_periods 0\nnr_throttled 0\nthrottled_usec %d\n", c.usageUsec, c.throttledUsec),
		"memory.current":  fmt.Sprintf("%d\n", c.mem),
		"memory.peak":     fmt.Sprintf("%d\n", c.peak),
		"memory.max":      c.max + "\n",
		"memory.stat":     fmt.Sprintf("anon %d\nfile %d\ninactive_file %d\nactive_file 0\n", c.mem-c.inactive, c.inactive, c.inactive),
		"memory.events":   fmt.Sprintf("low 0\nhigh 0\nmax 0\noom 0\noom_kill %d\n", c.oomKills),
		"memory.pressure": fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n", c.memSome, c.memFull),
		"cpu.pressure":    "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		"io.pressure":     "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		"io.stat":         fmt.Sprintf("253:0 rbytes=%d wbytes=%d rios=0 wios=0 dbytes=0 dios=0\n", c.ioRead, c.ioWrite),
		"pids.current":    fmt.Sprintf("%d\n", c.pids),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
}

// pass advances the clock by d and samples.
func (r *statsRig) pass(d time.Duration) {
	r.now = r.now.Add(d)
	r.cs.pass(r.now, r.cs.policy(r.now))
}

func (r *statsRig) entry(id string) *statsEntry {
	r.cs.mu.RLock()
	defer r.cs.mu.RUnlock()
	return r.cs.entries[id]
}

func (r *statsRig) latest(id string) []float32 {
	r.t.Helper()
	e := r.entry(id)
	if e == nil || e.series == nil {
		r.t.Fatalf("%s has no series", id)
	}
	_, v, _ := e.series.latest()
	return v
}

func TestStatsSamplerRatesFromCgroupCounters(t *testing.T) {
	r := newStatsRig(t, "")
	a := r.container(strings.Repeat("a", 64), "burner", "", map[string]string{"cuttle.owner": "agent", "other": "x"})
	r.run(a, statsRuntimeID(1))
	r.cgroup(statsRuntimeID(1), cgroupCounters{usageUsec: 1_000_000, mem: 500 << 20, peak: 600 << 20, inactive: 100 << 20,
		ioWrite: 1 << 20, pids: 3, max: fmt.Sprint(1 << 30)})
	r.pass(5 * time.Second)
	v := r.latest(a.ID)
	if !isUnknown(v[cfCPU]) || v[cfMem] != 500<<20 || v[cfWorkingSet] != 400<<20 || v[cfPids] != 3 {
		t.Fatalf("first sample: cpu %v mem %v ws %v pids %v", v[cfCPU], v[cfMem], v[cfWorkingSet], v[cfPids])
	}
	// 10 CPU-s and 50 MiB written in 5 s: 2 CPUs, 10 MiB/s; 2.5 s of 5
	// with every task waiting on memory.
	r.cgroup(statsRuntimeID(1), cgroupCounters{usageUsec: 11_000_000, mem: 520 << 20, peak: 700 << 20, inactive: 100 << 20,
		ioWrite: 51 << 20, memSome: 2_500_000, memFull: 2_500_000, pids: 4, oomKills: 1, max: fmt.Sprint(1 << 30)})
	r.pass(5 * time.Second)
	v = r.latest(a.ID)
	if !near(float64(v[cfCPU]), 2, 1e-4) || !near(float64(v[cfIOWrite]), 10<<20, 1) || !near(float64(v[cfMemFull]), 50, 1e-3) {
		t.Fatalf("second sample: cpu %v io_write %v mem_full %v", v[cfCPU], v[cfIOWrite], v[cfMemFull])
	}
	e := r.entry(a.ID)
	if e.memPeak != 700<<20 || e.memMax != 1<<30 || e.oomKills != 1 || e.ident.family != "" || e.ident.labels["cuttle.owner"] != "agent" {
		t.Fatalf("entry: peak %d max %d ooms %d family %q labels %v", e.memPeak, e.memMax, e.oomKills, e.ident.family, e.ident.labels)
	}
	// The machine: the sums of what was sampled.
	_, m, _ := r.cs.machine.latest()
	if m[mfRunning] != 1 || !near(float64(m[mfContainersCPU]), 2, 1e-4) || m[mfContainersMem] != 520<<20 || m[mfMemUsed] != 4<<30 {
		t.Fatalf("machine: running %v cpu %v mem %v used %v", m[mfRunning], m[mfContainersCPU], m[mfContainersMem], m[mfMemUsed])
	}
	// Without the io controller (no io.stat) the containers' IO sum is
	// unknown, not 0.
	if err := os.Remove(filepath.Join(r.cgroupRoot, statsRuntimeID(1), "io.stat")); err != nil {
		t.Fatal(err)
	}
	r.pass(5 * time.Second)
	if _, m, _ = r.cs.machine.latest(); !isUnknown(m[mfContainersIOWrite]) || !near(float64(m[mfContainersCPU]), 0, 1e-6) {
		t.Fatalf("machine without io.stat: io %v cpu %v", m[mfContainersIOWrite], m[mfContainersCPU])
	}
	if v := r.latest(a.ID); !isUnknown(v[cfIOWrite]) {
		t.Fatalf("container without io.stat: %v", v[cfIOWrite])
	}
}

// A restart runs the container in a new cgroup whose counters start again:
// the first sample after it has no rates, never a negative or huge one.
func TestStatsSamplerCounterResetOnRestart(t *testing.T) {
	r := newStatsRig(t, "")
	a := r.container(strings.Repeat("a", 64), "svc", "", nil)
	r.run(a, statsRuntimeID(1))
	r.cgroup(statsRuntimeID(1), cgroupCounters{usageUsec: 50_000_000})
	r.pass(5 * time.Second)
	r.cgroup(statsRuntimeID(1), cgroupCounters{usageUsec: 55_000_000})
	r.pass(5 * time.Second)
	if v := r.latest(a.ID); !near(float64(v[cfCPU]), 1, 1e-4) {
		t.Fatalf("before the restart: %v", v[cfCPU])
	}
	// It exits (one pass not running), then starts again in a new cgroup.
	a.Phase, a.RuntimeID, a.Exit, a.Exits = "exited", "", 1, 1
	r.pass(5 * time.Second)
	if e := r.entry(a.ID); e.running || e.ended.IsZero() || e.ident.state != "exited" || e.ident.exit != 1 {
		t.Fatalf("after the exit: running %v ended %v state %s exit %d", e.running, e.ended, e.ident.state, e.ident.exit)
	}
	r.run(a, statsRuntimeID(2))
	a.RestartCount = 1
	r.cgroup(statsRuntimeID(2), cgroupCounters{usageUsec: 200_000})
	r.pass(5 * time.Second)
	if v := r.latest(a.ID); !isUnknown(v[cfCPU]) {
		t.Fatalf("first sample in the new cgroup: %v", v[cfCPU])
	}
	r.cgroup(statsRuntimeID(2), cgroupCounters{usageUsec: 2_700_000})
	r.pass(5 * time.Second)
	if v := r.latest(a.ID); !near(float64(v[cfCPU]), 0.5, 1e-4) {
		t.Fatalf("second sample in the new cgroup: %v", v[cfCPU])
	}
	if e := r.entry(a.ID); !e.running || e.ident.restarts != 1 || e.series.fine.len() != 4 {
		t.Fatalf("after the restart: running %v restarts %d points %d", e.running, e.ident.restarts, e.series.fine.len())
	}
	// The same counter in the same cgroup read lower (the kernel's own
	// reset): no rate either.
	r.cgroup(statsRuntimeID(2), cgroupCounters{usageUsec: 100})
	r.pass(5 * time.Second)
	if v := r.latest(a.ID); !isUnknown(v[cfCPU]) {
		t.Fatalf("a counter that went back: %v", v[cfCPU])
	}
}

// Containers come and go: a removed one keeps its identity, final state and
// series for retainExited, then goes; one created and removed without ever
// running leaves nothing.
func TestStatsSamplerChurnAndRetention(t *testing.T) {
	r := newStatsRig(t, `{"stats": {"retainExitedMinutes": 2}}`)
	var cs []*dockerContainer
	for i := range 5 {
		c := r.container(fmt.Sprintf("%064x", 0xc0+i), fmt.Sprintf("job-%d", i), "", nil)
		r.run(c, statsRuntimeID(100+i))
		cs = append(cs, c)
	}
	never := r.container(strings.Repeat("f", 64), "never-ran", "", nil)
	never.Phase = "created"
	r.pass(5 * time.Second)
	r.pass(5 * time.Second)
	if e := r.entry(never.ID); e == nil || e.series != nil || e.ident.state != "created" {
		t.Fatalf("a created container: %+v", e)
	}
	// Two exit (one of them OOM-killed) and are removed; the never-run one
	// is removed too.
	cs[0].Phase, cs[0].RuntimeID, cs[0].Exit, cs[0].OOMKilled, cs[0].Finished = "exited", "", 137, true, r.now
	r.pass(5 * time.Second)
	delete(r.s.containers, cs[0].ID)
	delete(r.s.containers, cs[1].ID)
	delete(r.s.containers, never.ID)
	r.pass(5 * time.Second)
	e0, e1 := r.entry(cs[0].ID), r.entry(cs[1].ID)
	if e0 == nil || !e0.gone || e0.ident.state != "removed" || e0.ident.exit != 137 || !e0.ident.oomKilled || e0.series == nil {
		t.Fatalf("removed after an OOM kill: %+v", e0)
	}
	if e1 == nil || !e1.gone || e1.series == nil || e1.latestOf() == nil {
		t.Fatalf("removed while running: %+v", e1)
	}
	if r.entry(never.ID) != nil {
		t.Fatal("a container that never ran stays after its removal")
	}
	// New containers keep coming meanwhile.
	for i := 5; i < 8; i++ {
		c := r.container(fmt.Sprintf("%064x", 0xc0+i), fmt.Sprintf("job-%d", i), "", nil)
		r.run(c, statsRuntimeID(100+i))
	}
	r.pass(time.Minute)
	if r.entry(cs[0].ID) == nil {
		t.Fatal("gone before retainExited")
	}
	r.pass(90 * time.Second)
	if r.entry(cs[0].ID) != nil || r.entry(cs[1].ID) != nil {
		t.Fatal("removed containers kept past retainExited")
	}
	if e := r.entry(cs[2].ID); e == nil || !e.running {
		t.Fatal("a running container lost")
	}
	if n := len(r.cs.entries); n != 6 {
		t.Fatalf("%d entries, want the 6 in the engine", n)
	}
}

// The store holds itself to maxMemoryMiB: exited series go first, then the
// longest running series give up their oldest points.
func TestStatsSamplerMemoryBudget(t *testing.T) {
	r := newStatsRig(t, `{"stats": {"maxMemoryMiB": 4, "retainExitedMinutes": 1440}}`)
	for i := range 100 {
		c := r.container(fmt.Sprintf("%064x", 0x100+i), fmt.Sprintf("job-%d", i), "", nil)
		r.run(c, statsRuntimeID(0x100+i))
	}
	for range 720 {
		r.pass(5 * time.Second)
	}
	r.cs.mu.RLock()
	info := r.cs.info
	r.cs.mu.RUnlock()
	if info.MemoryBytes > 4<<20 || info.EvictedPoints == 0 {
		t.Fatalf("memory %d bytes (budget 4 MiB), evicted %d", info.MemoryBytes, info.EvictedPoints)
	}
	for i := range 100 {
		if v := r.latest(fmt.Sprintf("%064x", 0x100+i)); v == nil {
			t.Fatalf("container %d lost its latest sample", i)
		}
	}
	t.Logf("100 containers, 1 h at 5 s: %d bytes kept, %d points evicted", info.MemoryBytes, info.EvictedPoints)
}

func TestStatsPolicy(t *testing.T) {
	pol, problems := parseStatsPolicy([]byte(`{"mode":"auto","stats":{"intervalSeconds":2,"diskIntervalSeconds":0,"retainExitedMinutes":5,"maxMemoryMiB":64}}`))
	if len(problems) != 0 || pol.interval != 2*time.Second || pol.diskInterval != 0 || pol.retainExited != 5*time.Minute || pol.maxMemory != 64<<20 || pol.off {
		t.Fatalf("%+v %v", pol, problems)
	}
	pol, problems = parseStatsPolicy([]byte(`{"stats":{"mode":"off","intervalSeconds":0.5,"diskIntervalSeconds":5,"bogus":1}}`))
	if !pol.off || pol.interval != statsDefaultInterval || pol.diskInterval != statsDefaultDiskInterval || len(problems) != 3 {
		t.Fatalf("%+v %v", pol, problems)
	}
	if pol, problems := parseStatsPolicy([]byte(`{"defaultTrust":"untrusted"}`)); pol != defaultStatsPolicy() || problems != nil {
		t.Fatalf("no stats key: %+v %v", pol, problems)
	}
}

// Sizes on disk: the named volumes a running container mounts, measured by
// the disk pass and carried into its samples; a shared cache volume is not
// the job's.
func TestStatsDiskPassMeasuresVolumes(t *testing.T) {
	r := newStatsRig(t, "")
	old := volumeStore
	volumeStore = t.TempDir()
	t.Cleanup(func() { volumeStore = old })
	for name, size := range map[string]int{"cf-ws-1": 3 << 20, "cf-out-1": 1 << 20} {
		dir := volumePath(name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "blob"), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a := r.container(strings.Repeat("a", 64), "attempt", "", nil)
	a.Config.HostConfig.Binds = []string{"cf-ws-1:/workspace", "cf-out-1:/out:ro"}
	r.run(a, statsRuntimeID(1))
	r.cs.layerSize = func(_ context.Context, key string) (int64, error) {
		if key != a.RuntimeID {
			return 0, fmt.Errorf("unexpected layer %s", key)
		}
		return 7 << 20, nil
	}
	r.cs.diskPass(context.Background(), r.now, defaultStatsPolicy())
	r.pass(5 * time.Second)
	v := r.latest(a.ID)
	if v[cfRootFS] != 7<<20 || v[cfVolumes] < 4<<20 || v[cfVolumes] > 4<<20+64<<10 {
		t.Fatalf("rootfs %v volumes %v", v[cfRootFS], v[cfVolumes])
	}
	if r.entry(a.ID).diskAt == 0 {
		t.Fatal("no measurement time")
	}
	// Not due again for a minute.
	r.cs.layerSize = func(context.Context, string) (int64, error) {
		t.Fatal("measured again before it was due")
		return 0, nil
	}
	r.cs.diskPass(context.Background(), r.now.Add(20*time.Second), defaultStatsPolicy())
}

// One pass over 100 running containers, against cgroup files on the test's
// disk (the kernel's cgroupfs answers from memory, so the guest's own
// figure is in docs/shared-engine-rig.md).
func BenchmarkStatsPass100(b *testing.B) {
	t := &testing.T{}
	r := newStatsRig(t, "")
	r.t = t
	for i := range 100 {
		c := r.container(fmt.Sprintf("%064x", 0x200+i), fmt.Sprintf("job-%d", i), "", nil)
		r.run(c, statsRuntimeID(0x200+i))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		r.pass(5 * time.Second)
	}
}

// The routes on the machine's socket: the list with series, one container
// by name, the machine and the families, and the query checks.
func TestStatsRoutesOnTheMachineSocket(t *testing.T) {
	r := newStatsRig(t, "")
	a := r.container(strings.Repeat("a", 64), "attempt-a", "", map[string]string{familyLabel: "run-1"})
	b := r.container(strings.Repeat("b", 64), "attempt-b", "", map[string]string{familyLabel: "run-2"})
	r.run(a, statsRuntimeID(1))
	r.run(b, statsRuntimeID(2))
	for i := range 4 {
		r.cgroup(statsRuntimeID(1), cgroupCounters{usageUsec: uint64(i) * 10_000_000, mem: 100 << 20})
		r.cgroup(statsRuntimeID(2), cgroupCounters{usageUsec: uint64(i) * 2_500_000, mem: 50 << 20})
		r.pass(5 * time.Second)
	}
	get := func(path string, header map[string]string) (int, string) {
		req := httptest.NewRequest("GET", path, nil)
		for k, v := range header {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		r.s.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	code, body := get("/v1.47/micropod/stats/containers?since=1m&step=10s&fields=cpu_cores,mem_bytes", nil)
	if code != 200 {
		t.Fatalf("list: %d %s", code, body)
	}
	var list struct {
		Schema     string `json:"schema"`
		Containers []struct {
			ID     string
			Name   string
			Family string
			Latest map[string]any
			Series map[string]any
		}
		Families []struct {
			Name    string
			Running int
			Latest  map[string]any
		}
		Machine *struct{ Latest map[string]any }
		Sampler *struct{ Passes int }
	}
	decodeJSON(t, body, &list)
	if list.Schema != statsSchema || len(list.Containers) != 2 || list.Machine == nil || list.Sampler == nil || list.Sampler.Passes != 4 {
		t.Fatalf("list: %s", body)
	}
	for _, c := range list.Containers {
		cpu := c.Series["cpu_cores"].([]any)
		if c.Series["step_ms"].(float64) != 10_000 || len(cpu) != int(c.Series["count"].(float64)) || c.Series["io_read_bps"] != nil {
			t.Fatalf("%s series: %v", c.Name, c.Series)
		}
		want := map[string]float64{"attempt-a": 2, "attempt-b": 0.5}[c.Name]
		if got := c.Latest["cpu_cores"].(float64); !near(got, want, 1e-3) {
			t.Fatalf("%s latest cpu %v, want %v", c.Name, got, want)
		}
	}
	if len(list.Families) != 2 || list.Families[0].Running != 1 {
		t.Fatalf("families: %+v", list.Families)
	}
	// One family, by header or by query.
	code, body = get("/micropod/stats/containers", map[string]string{familyHeader: "run-2"})
	list.Containers = nil
	decodeJSON(t, body, &list)
	if code != 200 || len(list.Containers) != 1 || list.Containers[0].Name != "attempt-b" || list.Containers[0].Series != nil {
		t.Fatalf("header family: %d %s", code, body)
	}
	code, body = get("/micropod/stats/families?family=run-1&since=20s", nil)
	if code != 200 || !strings.Contains(body, `"name":"run-1"`) || strings.Contains(body, "run-2") || !strings.Contains(body, `"series":{"start_unix_ms"`) {
		t.Fatalf("families?family=run-1: %d %s", code, body)
	}
	if code, body = get("/micropod/stats/containers?family=run-1", map[string]string{familyHeader: "run-2"}); code != 403 {
		t.Fatalf("a query family against the header's: %d %s", code, body)
	}
	// One container by name, prefix and ID; its default window is 10 min.
	for _, key := range []string{"attempt-a", "aaaa", a.ID} {
		code, body = get("/micropod/stats/containers/"+key, nil)
		if code != 200 || !strings.Contains(body, `"id":"`+a.ID+`"`) || !strings.Contains(body, `"step_ms":5000`) {
			t.Fatalf("%s: %d %s", key, code, body)
		}
	}
	if code, _ = get("/micropod/stats/containers/nothing", nil); code != 404 {
		t.Fatalf("an unknown container: %d", code)
	}
	code, body = get("/micropod/stats/machine?since=30s&fields=cpu_cores,containers_cpu_cores", nil)
	if code != 200 || !strings.Contains(body, `"containers_cpu_cores":[`) || strings.Contains(body, `"load1":[`) || !strings.Contains(body, `"sampler":{`) {
		t.Fatalf("machine: %d %s", code, body)
	}
	for path, want := range map[string]int{
		"/micropod/stats/containers?fields=bogus":  400,
		"/micropod/stats/containers?since=forever": 400,
		"/micropod/stats/containers?since=48h":     400,
		"/micropod/stats/containers?state=dead":    400,
		"/micropod/stats/elsewhere":                404,
	} {
		if code, body = get(path, nil); code != want {
			t.Errorf("%s: %d %s, want %d", path, code, body, want)
		}
	}
	rec := httptest.NewRecorder()
	r.s.ServeHTTP(rec, httptest.NewRequest("PUT", "/micropod/stats/containers", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT: %d", rec.Code)
	}
}

func TestStatsRoutesAnswerUnavailableWithoutTheSampler(t *testing.T) {
	s := engineForPolicy(t, "")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/micropod/stats/containers", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func decodeJSON(t *testing.T, body string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
}

// On a job's delegated socket the stats routes answer for its own family
// only, as every route it serves does, and the machine's figures are not
// there; the machine's socket sees every family.
func TestStatsRoutesOnADelegatedSocketSeeOnlyTheFamily(t *testing.T) {
	r := newStatsRig(t, "")
	owner := r.container(strings.Repeat("a", 64), "job-a", "", map[string]string{familyLabel: "run-a"})
	child := r.container(strings.Repeat("b", 64), "job-a-postgres", owner.ID, nil)
	other := r.container(strings.Repeat("c", 64), "job-b", "", map[string]string{familyLabel: "run-b"})
	otherChild := r.container(strings.Repeat("d", 64), "job-b-postgres", other.ID, nil)
	for i, c := range []*dockerContainer{owner, child, other, otherChild} {
		r.run(c, statsRuntimeID(10+i))
	}
	r.pass(5 * time.Second)
	r.pass(5 * time.Second)
	// One of the other job's children has exited and gone: still not ours.
	delete(r.s.containers, otherChild.ID)
	r.pass(5 * time.Second)

	client := delegatedClient(t, r.s, owner.ID)
	var list struct {
		Containers []struct {
			ID      string `json:"id"`
			Family  string `json:"family"`
			OwnerID string `json:"owner_id"`
		}
		Families []struct{ Name string }
		Machine  any
		Sampler  any
	}
	if code := getJSON(t, client, "/v1.47/micropod/stats/containers?since=1m", &list); code != 200 {
		t.Fatalf("list: %d", code)
	}
	var ids []string
	for _, c := range list.Containers {
		ids = append(ids, c.ID)
		if c.Family != "run-a" {
			t.Errorf("%s counted under %q", c.ID, c.Family)
		}
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{owner.ID, child.ID}) || len(list.Families) != 1 || list.Families[0].Name != "run-a" ||
		list.Machine != nil || list.Sampler != nil {
		t.Fatalf("a job sees %v, families %v, machine %v, sampler %v", ids, list.Families, list.Machine, list.Sampler)
	}
	for c, want := range map[string]int{owner.ID: 200, "job-a-postgres": 200, other.ID: 404, "job-b": 404, otherChild.ID: 404, "cccc": 404} {
		if code := getJSON(t, client, "/micropod/stats/containers/"+c, nil); code != want {
			t.Errorf("%s: %d, want %d", c, code, want)
		}
	}
	var fams struct{ Families []struct{ Name string } }
	if code := getJSON(t, client, "/micropod/stats/families?family=run-b", &fams); code != 200 || len(fams.Families) != 0 {
		t.Errorf("another family by name: %d %v", code, fams.Families)
	}
	if code := getJSON(t, client, "/micropod/stats/machine", nil); code != http.StatusForbidden {
		t.Errorf("machine: %d, want 403", code)
	}
	// Every other engine route stays refused there.
	if code := getJSON(t, client, "/micropod/capacity", nil); code != http.StatusForbidden {
		t.Errorf("capacity: %d", code)
	}

	// The machine's socket sees all four, the removed one too.
	rec := httptest.NewRecorder()
	r.s.ServeHTTP(rec, httptest.NewRequest("GET", "/micropod/stats/containers?state=exited", nil))
	list.Containers = nil
	decodeJSON(t, rec.Body.String(), &list)
	if len(list.Containers) != 1 || list.Containers[0].ID != otherChild.ID || list.Containers[0].OwnerID != other.ID {
		t.Fatalf("exited on the machine's socket: %s", rec.Body)
	}
}

// Answers read the store while passes and the disk goroutine write it (run
// with -race).
func TestStatsConcurrentReadersAndPasses(t *testing.T) {
	r := newStatsRig(t, "")
	for i := range 8 {
		c := r.container(fmt.Sprintf("%064x", 0x300+i), fmt.Sprintf("job-%d", i), "", map[string]string{familyLabel: fmt.Sprint("run-", i%3)})
		r.run(c, statsRuntimeID(0x300+i))
	}
	r.cs.layerSize = func(context.Context, string) (int64, error) { return 1 << 20, nil }
	r.pass(5 * time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 200 {
			r.pass(5 * time.Second)
			if i%20 == 0 {
				r.cs.diskPass(context.Background(), r.now.Add(time.Duration(i)*time.Hour), defaultStatsPolicy())
			}
			if i == 100 {
				r.s.mu.Lock()
				delete(r.s.containers, fmt.Sprintf("%064x", 0x300))
				r.s.mu.Unlock()
			}
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
		}
		for _, path := range []string{"/micropod/stats/containers?since=2m&step=15s", "/micropod/stats/families?since=1m",
			"/micropod/stats/machine?since=1m", "/micropod/stats/containers/job-3"} {
			rec := httptest.NewRecorder()
			r.s.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
			if rec.Code != 200 {
				t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
			}
		}
	}
}
