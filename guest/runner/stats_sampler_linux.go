package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The engine's resource sampler: every interval (5 s by default) it reads
// each running container's cgroup v2 files and the kernel's figures and
// keeps them as series (stats_series.go), so a client draws CPU, memory and
// disk per container and for the machine from one request
// (stats_routes_linux.go) instead of polling `docker stats` per container.
//
// It never takes part in a container's start or stop: it copies what it
// needs of the engine's table under s.mu (a few fields per container, the
// labels once), lets go, and reads the cgroups with no lock held. A
// container's cgroup directory is opened once per start and its files read
// with openat; a cgroup that has gone reads as nothing. memory.pressure and
// memory.events are the memory-pressure rule's: it reads both every 2 s
// (docker_memory_pressure_linux.go) and the pass takes its latest read,
// opening them itself only when the rule has no read newer than the pass's
// last (statsGuardFresh). Sizes on disk (the writable layer, the job's
// volumes) are measured by a goroutine of their own, at most once a minute
// per layer or volume and never more than 1/statsDiskDutyFactor of a CPU.

// statsGuardFresh is how old the memory-pressure rule's read of a container
// may be for a pass to use it: two of its rounds and a second.
const statsGuardFresh = 2*memoryPressureInterval + time.Second

// statsPolicy is cache-policy.json `stats` (host-owned; the host passes
// machine.json `cache.stats` to the guest as a key it does not know).
type statsPolicy struct {
	off          bool
	interval     time.Duration
	diskInterval time.Duration // 0: sizes are not measured
	retainExited time.Duration
	maxMemory    int64
}

func defaultStatsPolicy() statsPolicy {
	return statsPolicy{interval: statsDefaultInterval, diskInterval: statsDefaultDiskInterval,
		retainExited: statsDefaultRetainExited, maxMemory: statsDefaultMaxMemory}
}

// parseStatsPolicy reads the `stats` key of the cache policy file. Every
// key is optional; a value of the wrong type or out of range keeps that
// key's default and is named in problems. The rest of the cache policy is
// never failed for it.
func parseStatsPolicy(file []byte) (statsPolicy, []string) {
	pol := defaultStatsPolicy()
	var outer struct {
		Stats json.RawMessage `json:"stats"`
	}
	if err := json.Unmarshal(file, &outer); err != nil || len(outer.Stats) == 0 || string(outer.Stats) == "null" {
		return pol, nil
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(outer.Stats, &wire); err != nil {
		return pol, []string{"stats is not an object"}
	}
	var problems []string
	number := func(key string, low, high int64, apply func(int64)) {
		raw, ok := wire[key]
		if !ok {
			return
		}
		delete(wire, key)
		var v float64
		if json.Unmarshal(raw, &v) != nil || v != float64(int64(v)) || int64(v) < low || int64(v) > high {
			problems = append(problems, fmt.Sprintf("stats.%s %s is not a whole number from %d to %d", key, raw, low, high))
			return
		}
		apply(int64(v))
	}
	if raw, ok := wire["mode"]; ok {
		delete(wire, "mode")
		var mode string
		switch _ = json.Unmarshal(raw, &mode); mode {
		case "on", "":
		case "off":
			pol.off = true
		default:
			problems = append(problems, fmt.Sprintf("stats.mode %s is not on or off", raw))
		}
	}
	number("intervalSeconds", 1, 60, func(v int64) { pol.interval = time.Duration(v) * time.Second })
	number("diskIntervalSeconds", 0, 3600, func(v int64) {
		if v != 0 && v < 10 {
			problems = append(problems, fmt.Sprintf("stats.diskIntervalSeconds %d is under 10 (0 turns sizes off)", v))
			return
		}
		pol.diskInterval = time.Duration(v) * time.Second
	})
	number("retainExitedMinutes", 1, 1440, func(v int64) { pol.retainExited = time.Duration(v) * time.Minute })
	number("maxMemoryMiB", 4, 1024, func(v int64) { pol.maxMemory = v << 20 })
	for key := range wire {
		problems = append(problems, "stats."+key+" is not a key this engine knows")
	}
	slices.Sort(problems)
	return pol, problems
}

// statsPolicyLoader reads the policy file again when it changed, looking at
// most every 2 s, as policyLoader does for the rest of it.
type statsPolicyLoader struct {
	path    string
	checked time.Time
	stamp   [3]int64
	loaded  bool
	pol     statsPolicy
}

func (l *statsPolicyLoader) get(now time.Time) statsPolicy {
	if l.loaded && now.Sub(l.checked) < 2*time.Second {
		return l.pol
	}
	l.checked = now
	var st syscall.Stat_t
	if err := syscall.Stat(l.path, &st); err != nil {
		if !l.loaded || l.stamp != [3]int64{} {
			l.pol, l.stamp, l.loaded = defaultStatsPolicy(), [3]int64{}, true
		}
		return l.pol
	}
	stamp := [3]int64{int64(st.Ino), st.Size, st.Mtim.Nano()}
	if l.loaded && stamp == l.stamp {
		return l.pol
	}
	l.stamp, l.loaded = stamp, true
	b, err := os.ReadFile(l.path)
	if err != nil {
		l.pol = defaultStatsPolicy()
		return l.pol
	}
	pol, problems := parseStatsPolicy(b)
	for _, p := range problems {
		log.Printf("cache policy: %s: the stats sampler keeps that setting's default", p)
	}
	if pol != l.pol {
		log.Printf("stats sampler: every %s, sizes every %s, exited kept %s, at most %d MiB%s", pol.interval, pol.diskInterval,
			pol.retainExited, pol.maxMemory>>20, map[bool]string{true: " (off)", false: ""}[pol.off])
	}
	l.pol = pol
	return pol
}

// statsIdentity is what an answer says of a container besides its figures:
// copied from the engine's table when it changes, and kept after the
// container is removed.
type statsIdentity struct {
	name, image, imageID       string
	family, ownerID            string
	scopeOwner                 string // c.family(): whose delegated socket sees it
	trust, cacheScope, standIn string
	labels                     map[string]string
	defaultLabels              map[string]string
	defaultLabelsReady         bool
	cpus                       float64
	memoryLimit, pidsLimit     int64
	state                      string
	created, started, finished time.Time
	exit                       int32
	oomKilled                  bool
	restarts                   int
	// pressureKill: why the memory-pressure rule killed its latest start.
	pressureKill string
}

// statsFingerprint is what, when it changes, has the identity copied again.
type statsFingerprint struct {
	phase, runtimeID, name string
	exits                  uint64
	started, finished      time.Time
	paused, restarting     bool
	ended                  bool
	exit                   int32
	oom                    bool
	restarts               int
	limits                 dockerLimits
	pressureKill           string
}

func statsFingerprintOf(c *dockerContainer) statsFingerprint {
	return statsFingerprint{phase: c.Phase, runtimeID: c.RuntimeID, name: c.Name, exits: c.Exits, started: c.Started,
		finished: c.Finished, paused: c.paused, restarting: c.restartPending != nil, ended: c.taskEnded, exit: c.Exit,
		oom: c.OOMKilled, restarts: c.RestartCount, limits: c.Config.HostConfig.limits(), pressureKill: c.PressureKill}
}

// statsIdentityLocked is c's identity; the labels are copied only for a
// container seen for the first time (a container's labels never change).
// Call with s.mu held.
func (s *dockerEngine) statsIdentityLocked(c *dockerContainer, before *statsEntry) statsIdentity {
	id := statsIdentity{name: c.Name, image: c.Config.Image, imageID: c.ImageID, family: s.familyOfLocked(c),
		ownerID: c.CreatedBy, scopeOwner: c.family(), standIn: c.StandIn, state: c.dockerStatus(),
		created: c.Created, started: c.Started, finished: c.Finished, exit: c.Exit, oomKilled: c.OOMKilled,
		restarts: c.RestartCount, pressureKill: c.PressureKill}
	if before != nil {
		id.labels = before.ident.labels
		id.defaultLabels = before.ident.defaultLabels
		id.defaultLabelsReady = before.ident.defaultLabelsReady
	} else {
		if len(c.Config.Labels) > 0 {
			id.labels = make(map[string]string, len(c.Config.Labels))
			for k, v := range c.Config.Labels {
				id.labels[k] = v
			}
			id.defaultLabels = statsLabels(id.labels, "")
		}
		id.defaultLabelsReady = true
	}
	if c.Cache != nil {
		id.trust, id.cacheScope = c.Cache.Trust, c.Cache.Scope
		if id.trust == "" {
			id.trust = trustTrusted
		}
	}
	l := c.Config.HostConfig.limits()
	if l.quota > 0 && l.period > 0 {
		id.cpus = float64(l.quota) / float64(l.period)
	}
	id.memoryLimit, id.pidsLimit = l.memory, l.pids
	return id
}

// statsEntry is one container's record in the store. The fields above the
// line are read by answers under containerStats.mu; the ones below it only
// by the sampler.
type statsEntry struct {
	id       string
	ident    statsIdentity
	series   *statsSeries // nil before the first sample and after retention
	running  bool         // sampled in the latest pass
	ended    time.Time    // when it stopped running, or went; zero while it runs
	gone     bool         // removed from the engine
	memPeak  uint64
	memMax   uint64 // 0: no limit (memory.max is "max")
	oomKills uint64
	diskAt   int64 // when its sizes were measured (Unix ms)
	// guard is the memory-pressure rule's latest view of it while it ran
	// (kept after it stops); nil when the rule never read it.
	guard *memoryPressureView

	fp       statsFingerprint
	dirfd    int    // its cgroup directory, -1 when not open
	dirOf    string // the runtime container dirfd is the cgroup of
	prev     cgroupReading
	prevAt   time.Time
	havePrev bool
}

// statsDiskSizes is what the disk goroutine measured for a container.
type statsDiskSizes struct {
	rootfs, volumes float32
	at              int64
}

// statsSamplerInfo is the sampler's account of itself, in every answer.
type statsSamplerInfo struct {
	IntervalSeconds     float64 `json:"interval_seconds"`
	DiskIntervalSeconds float64 `json:"disk_interval_seconds"`
	RetainExitedSeconds float64 `json:"retain_exited_seconds"`
	MaxMemoryBytes      int64   `json:"max_memory_bytes"`
	MemoryBytes         int64   `json:"memory_bytes"`
	Series              int     `json:"series"`
	Points              int     `json:"points"`
	Passes              uint64  `json:"passes"`
	ContainersSampled   int     `json:"containers_sampled"`
	LastPassUnixMs      int64   `json:"last_pass_unix_ms"`
	LastPassMs          float64 `json:"last_pass_ms"`
	LastPassCPUMs       float64 `json:"last_pass_cpu_ms"`
	LastPassLockMs      float64 `json:"last_pass_lock_ms"`
	CPUSecondsTotal     float64 `json:"cpu_seconds_total"`
	DiskPasses          uint64  `json:"disk_passes"`
	LastDiskPassMs      float64 `json:"last_disk_pass_ms"`
	DiskCPUSecondsTotal float64 `json:"disk_cpu_seconds_total"`
	EvictedPoints       uint64  `json:"evicted_points"`
}

// containerStats is the store and its two samplers.
type containerStats struct {
	engine     *dockerEngine
	cgroupRoot string // /sys/fs/cgroup/k8s.io: CRI's runtime containers
	proc       string // /proc
	// layerSize measures a writable layer by its snapshot key; nil, or an
	// error, leaves the size unknown.
	layerSize func(ctx context.Context, key string) (int64, error)

	loader  statsPolicyLoader
	current atomic.Pointer[statsPolicy]

	mu         sync.RWMutex
	entries    map[string]*statsEntry
	machine    *statsSeries
	machineCap struct{ cpus, memory, osTotal, cacheTotal uint64 }
	lastPass   int64 // Unix ms of the latest sample
	info       statsSamplerInfo

	// The sampler's own state.
	buf         []byte
	targets     []statsTarget
	prevMachine statsMachinePrev

	diskMu   sync.Mutex
	disk     map[string]statsDiskSizes
	diskInfo struct {
		passes      uint64
		lastMs, cpu float64
	}
	// The disk goroutine's own state, by layer key or "volume:"+name.
	diskDue   map[string]time.Time
	diskSizes map[string]statsMeasured
}

// statsMeasured is one layer's or volume's size (-1: it could not be
// measured) and when (Unix ms).
type statsMeasured struct{ size, at int64 }

// statsMachinePrev is the machine's previous reading, for its rates.
type statsMachinePrev struct {
	at                                        time.Time
	ok, psi                                   bool
	busy, total                               uint64
	cpuSome, memSome, memFull, ioSome, ioFull uint64
	disks                                     [2]statsDiskRW // the OS disk, the cache disk
}

// statsDiskRW is a disk's bytes read and written since boot.
type statsDiskRW struct {
	ok          bool
	read, write uint64
}

// readDiskRW is the disk that holds path, from the diskstats text.
func readDiskRW(diskstats []byte, path string) statsDiskRW {
	var st unix.Stat_t
	if unix.Stat(path, &st) != nil {
		return statsDiskRW{}
	}
	r, w, ok := parseDiskstatsRW(diskstats, uint64(unix.Major(st.Dev)), uint64(unix.Minor(st.Dev)))
	return statsDiskRW{ok: ok, read: r, write: w}
}

type statsTarget struct {
	id        string
	entry     *statsEntry
	fp        statsFingerprint
	ident     *statsIdentity // when it changed
	runtimeID string
	sample    bool
	point     [containerFieldCount]float32
	sampled   bool
	reading   cgroupReading
	guard     *memoryPressureView // the rule's read, when fresh
}

func newContainerStats(s *dockerEngine) *containerStats {
	path := s.cachePolicy.path
	if path == "" {
		path = cachePolicyFile
	}
	cs := &containerStats{engine: s, cgroupRoot: dockerRuntimeCgroupRoot, proc: "/proc", loader: statsPolicyLoader{path: path},
		entries: map[string]*statsEntry{}, buf: make([]byte, 16<<10), disk: map[string]statsDiskSizes{},
		diskDue: map[string]time.Time{}, diskSizes: map[string]statsMeasured{}}
	if s.node.imageUsage != nil || s.node.snapshots != nil {
		cs.layerSize = func(ctx context.Context, key string) (int64, error) {
			return s.containerWritableLayerSizeE(ctx, newLayerUsage(s.node), key, 2)
		}
	}
	pol := defaultStatsPolicy()
	cs.current.Store(&pol)
	cs.machine = newStatsSeries(machineFields[:], int(statsFineSpan/pol.interval), int(statsCoarseSpan/statsCoarseStep))
	return cs
}

// policy is the stats policy now, read again when the file changed.
func (cs *containerStats) policy(now time.Time) statsPolicy {
	pol := cs.loader.get(now)
	if old := cs.current.Load(); old == nil || *old != pol {
		cs.current.Store(&pol)
	}
	return pol
}

// run samples on every multiple of the interval until ctx ends.
func (cs *containerStats) run(ctx context.Context) {
	// The pass's own CPU time is read per thread (threadCPU).
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	go cs.runDisk(ctx)
	for {
		pol := cs.policy(time.Now())
		now := time.Now()
		timer := time.NewTimer(now.Truncate(pol.interval).Add(pol.interval).Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if pol.off {
			cs.clear()
			continue
		}
		cs.pass(time.Now(), pol)
	}
}

// clear lets go of everything (stats.mode off).
func (cs *containerStats) clear() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if len(cs.entries) == 0 && cs.machine.points() == 0 {
		return
	}
	for _, e := range cs.entries {
		closeStatsDir(e)
	}
	cs.entries = map[string]*statsEntry{}
	pol := cs.current.Load()
	cs.machine = newStatsSeries(machineFields[:], int(statsFineSpan/pol.interval), int(statsCoarseSpan/statsCoarseStep))
	cs.lastPass = 0
}

// threadCPU is the CPU time this OS thread has used: the scheduler's own
// account (CLOCK_THREAD_CPUTIME_ID), not getrusage's tick-sampled split.
func threadCPU() time.Duration {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts) != nil {
		return 0
	}
	return time.Duration(ts.Nano())
}

func closeStatsDir(e *statsEntry) {
	if e.dirOf != "" {
		unix.Close(e.dirfd)
		e.dirfd, e.dirOf = -1, ""
	}
	e.havePrev = false
}

// openStatsDir opens the cgroup of runtimeID for e: CRI's default place,
// else under the bench fixture's job parent (docker_job_parent_linux.go).
// A cgroup not there yet is tried again at the next pass.
func (cs *containerStats) openStatsDir(e *statsEntry, runtimeID string) bool {
	if e.dirOf == runtimeID {
		return true
	}
	closeStatsDir(e)
	if !dockerRuntimeID.MatchString(runtimeID) {
		return false
	}
	fd, err := unix.Open(filepath.Join(cs.cgroupRoot, runtimeID), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		if matches, _ := filepath.Glob(filepath.Join(cs.cgroupRoot, dockerJobParentPrefix+"*", runtimeID)); len(matches) == 1 {
			fd, err = unix.Open(matches[0], unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		}
	}
	if err != nil {
		return false
	}
	e.dirfd, e.dirOf = fd, runtimeID
	return true
}

// readAt reads a small file of the directory dirfd into buf.
func readAt(dirfd int, name string, buf []byte) ([]byte, bool) {
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, false
	}
	n := 0
	for n < len(buf) {
		m, err := unix.Read(fd, buf[n:])
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			unix.Close(fd)
			return nil, false
		}
		if m == 0 {
			break
		}
		n += m
	}
	unix.Close(fd)
	return buf[:n], true
}

// readCgroup reads a container's cgroup v2 files. It reports false when the
// cgroup has gone (cpu.stat cannot be read). memory.pressure and
// memory.events come from guard, the memory-pressure rule's read, when it
// has them; else they are read here, at now.
func readCgroup(dirfd int, buf []byte, r *cgroupReading, guard *memoryPressureView, now time.Time) bool {
	*r = cgroupReading{}
	b, ok := readAt(dirfd, "cpu.stat", buf)
	if !ok {
		return false
	}
	r.hasCPU = true
	eachKV(b, func(k []byte, v uint64) {
		switch string(k) {
		case "usage_usec":
			r.usageUsec = v
		case "throttled_usec":
			r.throttledUsec = v
		}
	})
	if b, ok := readAt(dirfd, "memory.current", buf); ok {
		r.memCurrent, r.hasMem = parseUintBytes(b)
	}
	if b, ok := readAt(dirfd, "memory.peak", buf); ok {
		r.memPeak, r.hasPeak = parseUintBytes(b)
	}
	if b, ok := readAt(dirfd, "memory.max", buf); ok {
		r.memMax, r.memMaxSet = parseUintBytes(b)
	}
	if b, ok := readAt(dirfd, "memory.stat", buf); ok {
		eachKV(b, func(k []byte, v uint64) {
			if string(k) == "inactive_file" {
				r.inactiveFile, r.hasMemStat = v, true
			}
		})
	}
	events := memoryEvents{}
	if guard != nil && guard.events.ok {
		events = guard.events
	} else if b, ok := readAt(dirfd, "memory.events", buf); ok {
		events = parseMemoryEventsBytes(b)
	}
	if events.ok {
		r.eventsMax, r.eventsOOM, r.oomKills, r.hasEvents = events.max, events.oom, events.oomKill, true
	}
	some, full, at := psiReading{}, psiReading{}, now
	if guard != nil && guard.hasPSI {
		some, full, at = guard.some, guard.full, guard.at
	} else if b, ok := readAt(dirfd, "memory.pressure", buf); ok {
		some, full = parsePSIBytes(b)
	}
	if some.ok && full.ok {
		r.memSome, r.memFull, r.memSomeAvg10, r.memFullAvg10 = some.total, full.total, some.avg10, full.avg10
		r.hasMemPSI, r.memPSIAt = true, at.UnixNano()
	}
	if b, ok := readAt(dirfd, "cpu.pressure", buf); ok {
		r.cpuSome, _, r.hasCPUPSI, _ = parsePSITotals(b)
	}
	if b, ok := readAt(dirfd, "io.pressure", buf); ok {
		r.ioSome, _, r.hasIOPSI, _ = parsePSITotals(b)
	}
	if b, ok := readAt(dirfd, "io.stat", buf); ok {
		r.ioRead, r.ioWrite = parseIOStat(b)
		r.hasIO = true
	}
	if b, ok := readAt(dirfd, "pids.current", buf); ok {
		r.pids, r.hasPids = parseUintBytes(b)
	}
	return true
}

// pass takes one sample of every running container and of the machine.
func (cs *containerStats) pass(now time.Time, pol statsPolicy) {
	start, cpuStart := time.Now(), threadCPU()
	s := cs.engine
	targets := cs.targets[:0]
	s.mu.RLock()
	locked := time.Now()
	for id, c := range s.containers {
		if c.removed {
			continue
		}
		e := cs.entries[id] // only this goroutine writes entries
		fp := statsFingerprintOf(c)
		t := statsTarget{id: id, entry: e, fp: fp, runtimeID: c.RuntimeID,
			sample: c.RuntimeID != "" && !c.taskEnded && (c.Phase == "running" || c.Phase == "starting")}
		if e == nil || e.fp != fp {
			ident := s.statsIdentityLocked(c, e)
			t.ident = &ident
		}
		targets = append(targets, t)
	}
	s.mu.RUnlock()
	held := time.Since(locked)

	cs.diskMu.Lock()
	disk := cs.disk
	cs.diskMu.Unlock()
	var sums [containerFieldCount]float32
	var have [containerFieldCount]bool
	running := 0
	for i := range targets {
		t := &targets[i]
		if t.entry == nil {
			t.entry = &statsEntry{id: t.id, dirfd: -1}
		}
		e := t.entry
		if !t.sample {
			closeStatsDir(e)
			continue
		}
		if !cs.openStatsDir(e, t.runtimeID) {
			closeStatsDir(e)
			continue
		}
		// The memory-pressure rule's latest read: its state while recent,
		// and its memory.pressure and memory.events while it is newer than
		// the read this cgroup's last sample used (at an interval under the
		// rule's 2 s the pass reads them itself in between).
		var reuse *memoryPressureView
		if v := s.memoryPressure.view(t.runtimeID); v != nil && now.Sub(v.at) <= statsGuardFresh {
			t.guard = v
			if !e.havePrev || v.at.UnixNano() > e.prev.memPSIAt {
				reuse = v
			}
		}
		if !readCgroup(e.dirfd, cs.buf, &t.reading, reuse, now) {
			closeStatsDir(e)
			continue
		}
		dt := now.Sub(e.prevAt).Seconds()
		t.point = containerPoint(&e.prev, &t.reading, e.havePrev, dt)
		if d, ok := disk[t.id]; ok {
			t.point[cfRootFS], t.point[cfVolumes] = d.rootfs, d.volumes
		}
		e.prev, e.prevAt, e.havePrev = t.reading, now, true
		t.sampled = true
		running++
		for f, v := range t.point {
			if !isUnknown(v) {
				sums[f] += v
				have[f] = true
			}
		}
	}
	// A sum over running containers none of which has the value (the io
	// controller is off) is unknown, not 0; over no container it is 0.
	for f := range sums {
		if running > 0 && !have[f] {
			sums[f] = unknown
		}
	}
	machinePoint := cs.readMachine(now, running, &sums)

	ms := now.UnixMilli()
	fineLimit := int(statsFineSpan / pol.interval)
	cs.mu.Lock()
	defer cs.mu.Unlock()
	seen := make(map[string]bool, len(targets))
	for i := range targets {
		t := &targets[i]
		e := t.entry
		seen[t.id] = true
		if cs.entries[t.id] == nil {
			cs.entries[t.id] = e
		}
		if t.ident != nil {
			if t.fp.runtimeID != "" && t.fp.runtimeID != e.fp.runtimeID {
				e.guard = nil // a new start: the rule's word on the last one is not this one's
			}
			e.ident, e.fp = *t.ident, t.fp
		}
		if t.sampled {
			if e.series == nil {
				e.series = newStatsSeries(containerFields[:], fineLimit, int(statsCoarseSpan/statsCoarseStep))
			} else if e.series.fine.limit != fineLimit {
				e.series.fine.setLimit(fineLimit) // the interval changed
			}
			e.series.add(ms, t.point[:])
			e.running, e.ended = true, time.Time{}
			e.memPeak, e.oomKills = t.reading.memPeak, t.reading.oomKills
			if t.guard != nil {
				e.guard = t.guard
			}
			e.memMax = 0
			if t.reading.memMaxSet {
				e.memMax = t.reading.memMax
			}
			if d, ok := disk[t.id]; ok {
				e.diskAt = d.at
			}
			continue
		}
		if e.running || (e.ended.IsZero() && e.series != nil) {
			e.running, e.ended = false, now
			if e.series != nil {
				e.series.flush()
			}
		}
	}
	for id, e := range cs.entries {
		if seen[id] || e.gone {
			continue
		}
		closeStatsDir(e)
		e.gone, e.running = true, false
		e.ident.state = "removed"
		if e.ended.IsZero() {
			e.ended = now
		}
		if e.series != nil {
			e.series.flush()
		}
	}
	cs.retainLocked(now, pol)
	if cs.machine.fine.limit != fineLimit {
		cs.machine.fine.setLimit(fineLimit)
	}
	cs.machine.add(ms, machinePoint[:])
	evicted := cs.budgetLocked(pol)
	cs.lastPass = ms
	took, cpu := time.Since(start), threadCPU()-cpuStart
	cs.info.Passes++
	cs.info.ContainersSampled = running
	cs.info.LastPassUnixMs = ms
	cs.info.LastPassMs = float64(took.Microseconds()) / 1000
	cs.info.LastPassCPUMs = float64(cpu.Microseconds()) / 1000
	cs.info.LastPassLockMs = float64(held.Microseconds()) / 1000
	cs.info.CPUSecondsTotal += cpu.Seconds()
	cs.info.EvictedPoints += uint64(evicted)
	clear(targets)
	cs.targets = targets[:0]
}

// retainLocked drops the series of containers that stopped running more
// than retainExited ago, and past statsMaxRetained such series the oldest;
// a removed container with no series left goes. Call with cs.mu held.
func (cs *containerStats) retainLocked(now time.Time, pol statsPolicy) {
	var stopped []*statsEntry
	for id, e := range cs.entries {
		if e.running {
			continue
		}
		if e.series != nil && !e.ended.IsZero() && now.Sub(e.ended) > pol.retainExited {
			e.series = nil
		}
		if e.series == nil {
			if e.gone {
				delete(cs.entries, id)
			}
			continue
		}
		stopped = append(stopped, e)
	}
	if len(stopped) <= statsMaxRetained {
		return
	}
	slices.SortFunc(stopped, func(a, b *statsEntry) int { return a.ended.Compare(b.ended) })
	for _, e := range stopped[:len(stopped)-statsMaxRetained] {
		e.series = nil
		if e.gone {
			delete(cs.entries, e.id)
		}
	}
}

// budgetLocked holds the store to the policy's memory: first the series of
// containers that no longer run go (the oldest exit first), then the
// running series with the most points give up their oldest quarter, coarse
// points first. It returns how many points went. Call with cs.mu held.
func (cs *containerStats) budgetLocked(pol statsPolicy) int {
	total := int64(cs.machine.bytes())
	for _, e := range cs.entries {
		if e.series != nil {
			total += int64(e.series.bytes())
		}
	}
	evicted := 0
	if total > pol.maxMemory {
		var exited []*statsEntry
		for _, e := range cs.entries {
			if e.series != nil && !e.running {
				exited = append(exited, e)
			}
		}
		slices.SortFunc(exited, func(a, b *statsEntry) int {
			if c := a.ended.Compare(b.ended); c != 0 {
				return c
			}
			if a.id < b.id {
				return -1
			}
			if a.id > b.id {
				return 1
			}
			return 0
		})
		for _, victim := range exited {
			if total <= pol.maxMemory {
				break
			}
			total -= int64(victim.series.bytes())
			evicted += victim.series.points()
			victim.series = nil
			if victim.gone {
				delete(cs.entries, victim.id)
			}
		}
	}
	for total > pol.maxMemory {
		var victim *statsEntry
		for _, e := range cs.entries {
			if e.series != nil && e.series.points() > 1 && (victim == nil || e.series.points() > victim.series.points()) {
				victim = e
			}
		}
		if victim == nil {
			break
		}
		before := victim.series.bytes()
		n := victim.series.trim(max(60, victim.series.points()/4))
		if n == 0 {
			break
		}
		evicted += n
		total -= int64(before - victim.series.bytes())
	}
	cs.info.MemoryBytes = total
	return evicted
}

// readMachine is the machine's sample: the kernel's figures (the capacity
// sampler's, read once a second, and the pressure totals read here) and the
// sums over the containers sampled in this pass.
func (cs *containerStats) readMachine(now time.Time, running int, sums *[containerFieldCount]float32) [machineFieldCount]float32 {
	var p [machineFieldCount]float32
	for i := range p {
		p[i] = unknown
	}
	k := cs.engine.capacity.latest()
	pm := &cs.prevMachine
	dt := now.Sub(pm.at).Seconds()
	if pm.ok && k.cpuTotal > pm.total && k.cpus > 0 {
		p[mfCPU] = float32(float64(k.cpuBusy-min(k.cpuBusy, pm.busy)) / float64(k.cpuTotal-pm.total) * float64(k.cpus))
	}
	if k.memTotal > 0 {
		p[mfMemUsed] = float32(k.memTotal - min(k.memAvailable, k.memTotal))
		p[mfMemAvailable] = float32(k.memAvailable)
	}
	var cpuSome, memSome, memFull, ioSome, ioFull uint64
	psi := true
	for _, f := range []struct {
		name       string
		some, full *uint64
	}{{"cpu", &cpuSome, nil}, {"memory", &memSome, &memFull}, {"io", &ioSome, &ioFull}} {
		fd, err := unix.Open(cs.proc+"/pressure/"+f.name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			psi = false
			break
		}
		n, _ := unix.Read(fd, cs.buf)
		unix.Close(fd)
		some, full, hasSome, _ := parsePSITotals(cs.buf[:max(n, 0)])
		if !hasSome {
			psi = false
			break
		}
		*f.some = some
		if f.full != nil {
			*f.full = full
		}
	}
	if psi {
		ok := pm.ok && pm.psi
		pct := func(a, b uint64) float32 {
			v := counterRate(a, b, ok, dt, 100.0/1e6)
			if !isUnknown(v) {
				v = min(max(v, 0), 100)
			}
			return v
		}
		p[mfCPUSome] = pct(pm.cpuSome, cpuSome)
		p[mfMemSome] = pct(pm.memSome, memSome)
		p[mfMemFull] = pct(pm.memFull, memFull)
		p[mfIOSome] = pct(pm.ioSome, ioSome)
		p[mfIOFull] = pct(pm.ioFull, ioFull)
	}
	if k.osDiskTotal > 0 {
		p[mfOSDiskFree] = float32(k.osDiskFree)
	}
	if k.cacheDisk {
		p[mfCacheDiskFree] = float32(k.cacheFree)
	}
	p[mfRunning] = float32(running)
	p[mfContainersCPU] = sums[cfCPU]
	p[mfContainersMem] = sums[cfMem]
	p[mfContainersWorkingSet] = sums[cfWorkingSet]
	p[mfContainersIORead] = sums[cfIORead]
	p[mfContainersIOWrite] = sums[cfIOWrite]
	p[mfContainersPids] = sums[cfPids]
	if k.cpuTotal > 0 {
		p[mfLoad1] = float32(k.load1)
	}
	var disks [2]statsDiskRW
	if b, ok := readAt(unix.AT_FDCWD, cs.proc+"/diskstats", cs.buf); ok {
		disks[0] = readDiskRW(b, engineRoot)
		if k.cacheDisk {
			disks[1] = readDiskRW(b, cacheRoot)
		}
	}
	for i, f := range [2][2]int{{mfOSDiskRead, mfOSDiskWrite}, {mfCacheDiskRead, mfCacheDiskWrite}} {
		if d, prev := disks[i], pm.disks[i]; d.ok {
			p[f[0]] = counterRate(prev.read, d.read, pm.ok && prev.ok, dt, 1)
			p[f[1]] = counterRate(prev.write, d.write, pm.ok && prev.ok, dt, 1)
		}
	}
	*pm = statsMachinePrev{at: now, ok: k.cpuTotal > 0, psi: psi, busy: k.cpuBusy, total: k.cpuTotal,
		cpuSome: cpuSome, memSome: memSome, memFull: memFull, ioSome: ioSome, ioFull: ioFull, disks: disks}
	cs.mu.Lock()
	cs.machineCap.cpus, cs.machineCap.memory = uint64(k.cpus), k.memTotal
	cs.machineCap.osTotal, cs.machineCap.cacheTotal = k.osDiskTotal, 0
	if k.cacheDisk {
		cs.machineCap.cacheTotal = k.cacheTotal
	}
	cs.mu.Unlock()
	return p
}

// ---- sizes on disk ----

// statsDiskTick is how often the disk goroutine looks for what is due.
const statsDiskTick = 10 * time.Second

// runDisk measures writable layers and volumes until ctx ends.
func (cs *containerStats) runDisk(ctx context.Context) {
	tick := time.NewTicker(statsDiskTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		pol := cs.current.Load()
		if pol.off || pol.diskInterval == 0 {
			continue
		}
		cs.diskPass(ctx, time.Now(), *pol)
	}
}

type statsDiskJob struct {
	id, layer string
	volumes   []string
}

// diskPass measures what is due: each running container's writable layer
// and each named volume a running container mounts (shared caches are not
// the job's and are left out), each at most every diskInterval and every
// statsDiskDutyFactor times its last measurement's duration.
func (cs *containerStats) diskPass(ctx context.Context, now time.Time, pol statsPolicy) {
	// Lock OS thread only during the active pass so threadCPU() stays accurate
	// without pinning an idle OS thread across 10s sleep intervals.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	start, cpuStart := time.Now(), threadCPU()
	s := cs.engine
	var jobs []statsDiskJob
	s.mu.RLock()
	for id, c := range s.containers {
		if c.removed || !c.busy() {
			continue
		}
		job := statsDiskJob{id: id}
		switch {
		case c.RootFS != nil && c.RootFS.Ready:
			job.layer = dockerRootFSKey(c.ID)
		case c.RuntimeID != "":
			job.layer = c.RuntimeID
		}
		mounts, _ := c.Config.mounts()
		for _, m := range mounts {
			if m.Type == "volume" && m.Source != "" && !slices.Contains(job.volumes, m.Source) {
				job.volumes = append(job.volumes, m.Source)
			}
		}
		jobs = append(jobs, job)
	}
	s.mu.RUnlock()

	measured := false
	due := func(key string) bool {
		next, ok := cs.diskDue[key]
		return !ok || !now.Before(next)
	}
	done := func(key string, size int64, took time.Duration) {
		cs.diskSizes[key] = statsMeasured{size: size, at: now.UnixMilli()}
		// A tick early, so a due measurement is not a whole tick late.
		cs.diskDue[key] = now.Add(max(pol.diskInterval, statsDiskDutyFactor*took) - statsDiskTick/2)
		measured = true
	}
	keep := map[string]bool{}
	for _, job := range jobs {
		if job.layer != "" {
			keep[job.layer] = true
			if due(job.layer) && cs.layerSize != nil {
				t0 := time.Now()
				lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				size, err := cs.layerSize(lctx, job.layer)
				cancel()
				if err != nil {
					size = -1
				}
				done(job.layer, size, time.Since(t0))
			}
		}
		for _, name := range job.volumes {
			key := "volume:" + name
			keep[key] = true
			if !due(key) {
				continue
			}
			t0 := time.Now()
			size := int64(-1)
			if _, shared := sharedCachePath(name); !shared {
				if v, err := inspectVolumeDirEntry(name); err == nil {
					gen := volumeModGen(name)
					var st unix.Stat_t
					if unix.Lstat(v.Mountpoint, &st) == nil {
						if cached, ok := lookupCachedVolumeUsage(name, gen, st, t0); ok {
							size = cached
						} else {
							size = measureVolumeUsageOnce(name, v.Mountpoint, 2)
							storeCachedVolumeUsage(name, gen, st, size, time.Now())
						}
					} else {
						size = measureVolumeUsageOnce(name, v.Mountpoint, 2)
					}
				}
			}
			done(key, size, time.Since(t0))
		}
	}
	for key := range cs.diskDue {
		if !keep[key] {
			delete(cs.diskDue, key)
			delete(cs.diskSizes, key)
		}
	}
	if !measured {
		return
	}
	sizes := make(map[string]statsDiskSizes, len(jobs))
	for _, job := range jobs {
		d := statsDiskSizes{rootfs: unknown, volumes: unknown}
		if m, ok := cs.diskSizes[job.layer]; ok && m.size >= 0 {
			d.rootfs, d.at = float32(m.size), m.at
		}
		var vols int64
		known := len(job.volumes) == 0
		for _, name := range job.volumes {
			if m, ok := cs.diskSizes["volume:"+name]; ok && m.size >= 0 {
				vols += m.size
				d.at = max(d.at, m.at)
				known = true
			}
		}
		if known {
			d.volumes = float32(vols)
		}
		sizes[job.id] = d
	}
	cpu := threadCPU() - cpuStart
	cs.diskMu.Lock()
	cs.disk = sizes
	cs.diskInfo.passes++
	cs.diskInfo.lastMs = float64(time.Since(start).Microseconds()) / 1000
	cs.diskInfo.cpu += cpu.Seconds()
	cs.diskMu.Unlock()
}
