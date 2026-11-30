package main

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// The engine side of the memory-pressure rule (memory_pressure.go): every
// memoryPressureInterval it reads each running Docker container's
// memory.pressure, and memory.events, memory.current and memory.max of those
// over the threshold, and kills one that has thrashed at its limit for the
// policy's seconds.
//
// The kill is the cgroup's: cgroup.kill sends SIGKILL to every process in the
// container's cgroup at once, its children's and a nested runtime's
// included, which is what a thrashing container needs (no one process of it
// is the culprit, and every one of them is stalled). Before it, the engine
// records the reason on the container and writes it to the container's
// stderr, so `docker logs`, a client following the output, inspect's
// State.Error and the job's log all say why it ended; inspect then reports
// OOMKilled true and exit code 137, as for the kernel's OOM kill, and the
// container's events are oom, then die. Its restart policy applies as after
// any OOM kill.
//
// The kernel's own OOM kill is unchanged: it still kills the one largest
// process, as Docker's does (no memory.oom.group), so a job whose compiler
// or test binary is OOM-killed goes on to report that step's failure.

// memoryPressureInterval is how often the containers are read: PSI's
// averages are updated every 2 s.
const memoryPressureInterval = 2 * time.Second

// memoryPressureWatch is the running containers the rule follows, by their
// runtime container's ID.
type memoryPressureWatch struct {
	mu      sync.Mutex
	entries map[string]*memoryPressureEntry
	metrics memoryPressureMetrics
}

type memoryPressureEntry struct {
	c      *dockerContainer
	id     string
	cgroup string
	// write appends to the container's log (its stderr).
	write outputSink
	// tracker and readFailed are the watcher goroutine's alone; readFailed:
	// a read of its cgroup failed and was logged (once).
	tracker    memoryPressureTracker
	readFailed bool
	// counted: the entry is in the hot gauge. Guarded by the watch's mu.
	counted bool
}

// memoryPressureMetrics: kills made (and failed), report-only verdicts, hot
// runs begun and runs that eased before a verdict, since boot; and how many
// containers are followed, and hot, now.
type memoryPressureMetrics struct {
	kills, killFailures, reports, runs, eased atomic.Uint64
	watched, hot                              atomic.Int64
}

func (m *memoryPressureMetrics) snapshot(pol memoryPressurePolicy) map[string]any {
	return map[string]any{
		"memory_pressure_kills_total":         m.kills.Load(),
		"memory_pressure_kill_failures_total": m.killFailures.Load(),
		"memory_pressure_reports_total":       m.reports.Load(),
		"memory_pressure_runs_total":          m.runs.Load(),
		"memory_pressure_eased_total":         m.eased.Load(),
		"memory_pressure_watched":             m.watched.Load(),
		"memory_pressure_hot":                 m.hot.Load(),
		"memory_pressure_action":              pol.Action,
		"memory_pressure_full_avg10":          pol.FullAvg10,
		"memory_pressure_seconds":             pol.Seconds,
	}
}

// add follows a container from its start (processHooks.started).
func (w *memoryPressureWatch) add(c *dockerContainer, id, cgroup string, write outputSink) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.entries == nil {
		w.entries = map[string]*memoryPressureEntry{}
	}
	if old, ok := w.entries[id]; !ok {
		w.metrics.watched.Add(1)
	} else if old.counted {
		w.metrics.hot.Add(-1)
	}
	w.entries[id] = &memoryPressureEntry{c: c, id: id, cgroup: cgroup, write: write}
}

// remove stops following a runtime container; it is called at the exit and
// again once the run is over, and the second call finds nothing.
func (w *memoryPressureWatch) remove(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.entries[id]
	if !ok {
		return
	}
	if e.counted {
		w.metrics.hot.Add(-1)
	}
	delete(w.entries, id)
	w.metrics.watched.Add(-1)
}

// setHot keeps the hot gauge in step with e, while the watch still has it.
func (w *memoryPressureWatch) setHot(e *memoryPressureEntry, hot bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.entries[e.id] != e || e.counted == hot {
		return
	}
	e.counted = hot
	if hot {
		w.metrics.hot.Add(1)
	} else {
		w.metrics.hot.Add(-1)
	}
}

func (w *memoryPressureWatch) list() []*memoryPressureEntry {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]*memoryPressureEntry, 0, len(w.entries))
	for _, e := range w.entries {
		out = append(out, e)
	}
	return out
}

// readMemoryPressureSample reads one container's cgroup: memory.pressure
// always, and the rest only when its avg10 is at or over the threshold.
func readMemoryPressureSample(cgroup string, threshold float64, now time.Time) (memoryPressureSample, error) {
	s := memoryPressureSample{at: now}
	b, err := os.ReadFile(filepath.Join(cgroup, "memory.pressure"))
	if err != nil {
		return s, err
	}
	full, ok := parseMemoryPressureFull(string(b))
	if !ok {
		return s, errors.New("memory.pressure has no full avg10")
	}
	s.fullAvg10 = full
	if full < threshold {
		return s, nil
	}
	if b, err = os.ReadFile(filepath.Join(cgroup, "memory.max")); err != nil {
		return s, err
	}
	if s.limit, ok = parseCgroupLimit(string(b)); !ok {
		return s, errors.New("memory.max is not a number of bytes")
	}
	if b, err = os.ReadFile(filepath.Join(cgroup, "memory.current")); err != nil {
		return s, err
	}
	if s.current, ok = parseCgroupLimit(string(b)); !ok {
		return s, errors.New("memory.current is not a number of bytes")
	}
	if b, err = os.ReadFile(filepath.Join(cgroup, "memory.events")); err == nil {
		s.maxEvents, s.hasEvents = parseMemoryEventsMax(string(b))
	}
	return s, nil
}

// runMemoryPressure follows the running containers until ctx ends.
func (s *dockerEngine) runMemoryPressure(ctx context.Context) {
	tick := time.NewTicker(memoryPressureInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s.memoryPressureRound(ctx, s.cachePolicy.get().memoryPressure(), time.Now())
	}
}

// memoryPressureRound reads every followed container once and acts on what
// pol says of it.
func (s *dockerEngine) memoryPressureRound(ctx context.Context, pol memoryPressurePolicy, now time.Time) {
	w := &s.memoryPressure
	for _, e := range w.list() {
		s.mu.Lock()
		current, paused, name := e.c.RuntimeID == e.id && e.c.Phase == "running" && !e.c.taskEnded, e.c.paused, e.c.Name
		s.mu.Unlock()
		if !current {
			continue // its exit removes it
		}
		var v memoryPressureVerdict
		var sample memoryPressureSample
		if pol.Action == memoryPressureOff || paused {
			// A frozen container stalls on nothing, and off follows nothing:
			// either way a hot run is over without a verdict.
			e.tracker = memoryPressureTracker{}
			v = pressureCool
		} else {
			var err error
			if sample, err = readMemoryPressureSample(e.cgroup, pol.FullAvg10, now); err != nil {
				// A kernel booted without PSI has nothing to read: say so
				// once a container, not every round.
				if !errors.Is(err, fs.ErrNotExist) && !e.readFailed {
					e.readFailed = true
					log.Printf("memory pressure: read %s: %v (logged once for this container)", e.cgroup, err)
				}
				continue
			}
			v = e.tracker.observe(sample, pol)
		}
		w.setHot(e, e.tracker.hot)
		who := "container=" + shortID(e.c.ID) + " name=" + name
		switch v {
		case pressureHotStart:
			w.metrics.runs.Add(1)
			log.Printf("memory pressure: %s at its limit: limit=%s used=%s full_avg10=%.1f; action=%s after %d s of this",
				who, formatBytesShort(sample.limit), formatBytesShort(sample.current), sample.fullAvg10, pol.Action, pol.Seconds)
		case pressureEased:
			w.metrics.eased.Add(1)
			log.Printf("memory pressure: %s eased: full_avg10=%.1f", who, sample.fullAvg10)
		case pressureAct:
			reason := memoryPressureReason(sample.limit, pol, sample.fullAvg10, sample.current)
			if pol.Action != memoryPressureKill {
				w.metrics.reports.Add(1)
				log.Printf("memory pressure: %s would be %s; action=%s peak_avg10=%.1f", who, reason, pol.Action, e.tracker.peak)
				continue
			}
			if err := s.killForMemoryPressure(ctx, e, reason); err != nil {
				w.metrics.killFailures.Add(1)
				log.Printf("memory pressure: %s: kill failed: %v", who, err)
				continue
			}
			w.metrics.kills.Add(1)
			log.Printf("memory pressure: %s %s; peak_avg10=%.1f", who, reason, e.tracker.peak)
		}
	}
}

// killForMemoryPressure records reason on the container, writes it to the
// container's stderr and kills the container's cgroup, or, on a kernel
// without cgroup.kill, the runtime container through CRI.
func (s *dockerEngine) killForMemoryPressure(ctx context.Context, e *memoryPressureEntry, reason string) error {
	s.mu.Lock()
	if e.c.RuntimeID != e.id || e.c.Phase != "running" || e.c.taskEnded {
		s.mu.Unlock()
		return nil // it ended on its own meanwhile
	}
	e.c.PressureKill = reason
	s.mu.Unlock()
	if e.write != nil {
		_ = e.write("stderr", []byte("micropod: "+reason+"\n"))
	}
	err := os.WriteFile(filepath.Join(e.cgroup, "cgroup.kill"), []byte("1"), 0)
	if err == nil {
		return nil
	}
	if _, statErr := os.Stat(e.cgroup); errors.Is(statErr, fs.ErrNotExist) {
		return nil // the cgroup went with its processes meanwhile
	}
	// A kernel before 5.14 has no cgroup.kill: CRI's stop kills the
	// runtime container's processes.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, stopErr := s.node.runtime.StopContainer(ctx, &cri.StopContainerRequest{ContainerId: e.id, Timeout: 0}); stopErr != nil {
		s.mu.Lock()
		if e.c.RuntimeID == e.id {
			e.c.PressureKill = ""
		}
		s.mu.Unlock()
		return errors.Join(err, stopErr)
	}
	return nil
}

// settleOOMKill sets OOMKilled for an exit: the kernel's OOM kill, or the
// engine's kill of a container that thrashed at its limit, reported as the
// kernel's is. A start whose process ended another way (an exit code other
// than SIGKILL's) before the kill landed keeps no kill reason.
func (c *dockerContainer) settleOOMKill(res result) {
	if c.PressureKill != "" && (!res.ExitKnown || res.ExitCode != 128+int32(unix.SIGKILL)) {
		c.PressureKill = ""
	}
	c.OOMKilled = res.Reason == "OOMKilled" || c.PressureKill != ""
}
