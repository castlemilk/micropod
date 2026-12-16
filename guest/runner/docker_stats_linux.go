package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type cachedStatsTask struct {
	pid int
	cg  string
}

// openVerifiedStatsTask validates a cached (pid, cgroup) entry against /proc
// without any CRI RPC. Returns an open /proc/<pid> directory handle so PID
// reuse cannot redirect subsequent reads.
func (s *dockerEngine) openVerifiedStatsTask(id string) (*os.File, string) {
	raw, ok := s.statsCgroupCache.Load(id)
	if !ok {
		return nil, ""
	}
	cached := raw.(cachedStatsTask)
	d, err := os.Open(filepath.Join("/proc", strconv.Itoa(cached.pid)))
	if err != nil {
		s.statsCgroupCache.Delete(id)
		return nil, ""
	}
	procFD := filepath.Join("/proc/self/fd", strconv.Itoa(int(d.Fd())))
	if b, err := os.ReadFile(filepath.Join(procFD, "cgroup")); err == nil {
		if line, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "0::"); ok {
			if verified, ok := containerCgroupRoot(line, id); ok && verified == cached.cg {
				return d, verified
			}
		}
	}
	d.Close()
	s.statsCgroupCache.Delete(id)
	return nil, ""
}

// readDirectCgroupCounters reads CPU usage (ns), memory usage (bytes), and
// inactive_file (bytes) directly from a verified cgroup v2 directory, avoiding
// CRI ContainerStats -> containerd-shim ttrpc roundtrips on steady-state polls.
func readDirectCgroupCounters(root string) (cpuUsageNS, memUsage, inactiveFile uint64, hasInactiveFile bool, ok bool) {
	cb, err := os.ReadFile(filepath.Join(root, "cpu.stat"))
	if err != nil {
		return 0, 0, 0, false, false
	}
	cpuKV := parseCgroupKV(string(cb))
	usageUsec, hasCPU := cpuKV["usage_usec"]
	if !hasCPU {
		return 0, 0, 0, false, false
	}
	mb, err := os.ReadFile(filepath.Join(root, "memory.current"))
	if err != nil {
		return 0, 0, 0, false, false
	}
	memCurrent, err := strconv.ParseUint(strings.TrimSpace(string(mb)), 10, 64)
	if err != nil {
		return 0, 0, 0, false, false
	}
	if msb, err := os.ReadFile(filepath.Join(root, "memory.stat")); err == nil {
		memKV := parseCgroupKV(string(msb))
		if inact, exists := memKV["inactive_file"]; exists {
			inactiveFile = min(inact, memCurrent)
			hasInactiveFile = true
		}
	}
	return usageUsec * 1000, memCurrent, inactiveFile, hasInactiveFile, true
}

// ContainerStats supplies CPU and working-set counters. Read the remaining
// v2 counters only after the kernel confirms the task belongs to this CRI ID.
func (s *dockerEngine) kernelStats(r *http.Request, id string, sample map[string]any) {
	dir, cg := s.openVerifiedStatsTask(id)
	if dir == nil {
		status, err := s.node.runtime.ContainerStatus(r.Context(), &cri.ContainerStatusRequest{ContainerId: id, Verbose: true})
		if err != nil || status.GetStatus().GetId() != id {
			return
		}
		var task struct{ Pid int }
		if json.Unmarshal([]byte(status.Info["info"]), &task) != nil || task.Pid <= 1 {
			return
		}
		// Open the process directory once so PID reuse cannot redirect later reads.
		d, err := os.Open(filepath.Join("/proc", strconv.Itoa(task.Pid)))
		if err != nil {
			return
		}
		procFD := filepath.Join("/proc/self/fd", strconv.Itoa(int(d.Fd())))
		b, err := os.ReadFile(filepath.Join(procFD, "cgroup"))
		if err != nil {
			d.Close()
			return
		}
		line, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "0::")
		if !ok {
			d.Close()
			return
		}
		verified, ok := containerCgroupRoot(line, id)
		if !ok {
			d.Close()
			return
		}
		dir = d
		cg = verified
		s.statsCgroupCache.Store(id, cachedStatsTask{pid: task.Pid, cg: cg})
	}
	defer dir.Close()
	populateKernelStats(r, dir, cg, sample)
}

func populateKernelStats(r *http.Request, dir *os.File, cg string, sample map[string]any) {
	if r.URL.RawQuery != "" && r.URL.Query().Get("micropod-cgroup") == "1" {
		sample["micropod_cgroup"] = cg
	}
	bp := dirWalkBufPool.Get().(*[]byte)
	defer dirWalkBufPool.Put(bp)
	buf := *bp

	root := filepath.Join("/sys/fs/cgroup", cg)
	if cgFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0); err == nil {
		defer unix.Close(cgFD)

		pidsStats := map[string]uint64{}
		if b, ok := readAt(cgFD, "pids.current", buf); ok {
			if n, ok := parseUintBytes(b); ok {
				pidsStats["current"] = n
			}
		}
		if b, ok := readAt(cgFD, "pids.max", buf); ok {
			trimmed := bytes.TrimSpace(b)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("max")) {
				if n, ok := parseUintBytes(trimmed); ok {
					pidsStats["limit"] = n
				}
			}
		}
		if len(pidsStats) > 0 {
			sample["pids_stats"] = pidsStats
		}
		if b, ok := readAt(cgFD, "cpu.stat", buf); ok {
			var userUsec, sysUsec, nrPeriods, nrThrottled, throttledUsec uint64
			var hasUser, hasSys bool
			for line := range bytes.Lines(b) {
				line = bytes.TrimSpace(line)
				sp := bytes.IndexByte(line, ' ')
				if sp <= 0 {
					continue
				}
				v, ok := parseUintBytes(line[sp+1:])
				if !ok {
					continue
				}
				switch string(line[:sp]) {
				case "user_usec":
					userUsec, hasUser = v, true
				case "system_usec":
					sysUsec, hasSys = v, true
				case "nr_periods":
					nrPeriods = v
				case "nr_throttled":
					nrThrottled = v
				case "throttled_usec":
					throttledUsec = v
				}
			}
			if cpuMap, ok := sample["cpu_stats"].(map[string]any); ok {
				if usageMap, ok := cpuMap["cpu_usage"].(map[string]any); ok {
					if hasUser {
						usageMap["usage_in_usermode"] = userUsec * 1000
					}
					if hasSys {
						usageMap["usage_in_kernelmode"] = sysUsec * 1000
					}
				}
				cpuMap["throttling_data"] = map[string]uint64{
					"periods":           nrPeriods,
					"throttled_periods": nrThrottled,
					"throttled_time":    throttledUsec * 1000,
				}
			}
		}
		if memMap, ok := sample["memory_stats"].(map[string]any); ok {
			if b, ok := readAt(cgFD, "memory.peak", buf); ok {
				if peak, ok := parseUintBytes(b); ok {
					memMap["max_usage"] = peak
				}
			}
			if b, ok := readAt(cgFD, "memory.events", buf); ok {
				ev := parseMemoryEventsBytes(b)
				memMap["events"] = map[string]uint64{
					"high":     ev.high,
					"max":      ev.max,
					"oom":      ev.oom,
					"oom_kill": ev.oomKill,
				}
			}
		}
		psi := map[string]uint64{}
		for _, res := range []struct{ key, file string }{
			{"cpu_some_usec", "cpu.pressure"},
			{"memory_some_usec", "memory.pressure"},
			{"io_some_usec", "io.pressure"},
		} {
			if b, ok := readAt(cgFD, res.file, buf); ok {
				if some, _, hasSome, _ := parsePSITotals(b); hasSome {
					psi[res.key] = some
				}
			}
		}
		if len(psi) > 0 {
			sample["psi_stats"] = psi
		}
		if b, ok := readAt(cgFD, "io.stat", buf); ok {
			var byteCounts []map[string]any
			var opCounts []map[string]any
			for line := range bytes.Lines(b) {
				fields := bytes.Fields(line)
				if len(fields) < 2 {
					continue
				}
				for _, field := range fields[1:] {
					eq := bytes.IndexByte(field, '=')
					if eq <= 0 {
						continue
					}
					n, ok := parseUintBytes(field[eq+1:])
					if !ok {
						continue
					}
					switch string(field[:eq]) {
					case "rbytes":
						byteCounts = append(byteCounts, map[string]any{"op": "Read", "value": n})
					case "wbytes":
						byteCounts = append(byteCounts, map[string]any{"op": "Write", "value": n})
					case "rios":
						opCounts = append(opCounts, map[string]any{"op": "Read", "value": n})
					case "wios":
						opCounts = append(opCounts, map[string]any{"op": "Write", "value": n})
					}
				}
			}
			sample["blkio_stats"] = map[string]any{
				"io_service_bytes_recursive": byteCounts,
				"io_serviced_recursive":      opCounts,
			}
		}
	}
	if b, ok := readAt(int(dir.Fd()), "net/dev", buf); ok {
		nets := map[string]map[string]uint64{}
		for line := range bytes.Lines(b) {
			colon := bytes.IndexByte(line, ':')
			if colon <= 0 {
				continue
			}
			ifaceBytes := bytes.TrimSpace(line[:colon])
			if len(ifaceBytes) == 0 || bytes.Equal(ifaceBytes, []byte("lo")) {
				continue
			}
			values := bytes.Fields(line[colon+1:])
			if len(values) != 16 {
				continue
			}
			rxBytes, er := parseUintBytes(values[0])
			txBytes, et := parseUintBytes(values[8])
			if er && et {
				rxPkts, _ := parseUintBytes(values[1])
				rxErrs, _ := parseUintBytes(values[2])
				rxDrop, _ := parseUintBytes(values[3])
				txPkts, _ := parseUintBytes(values[9])
				txErrs, _ := parseUintBytes(values[10])
				txDrop, _ := parseUintBytes(values[11])
				nets[string(ifaceBytes)] = map[string]uint64{
					"rx_bytes":   rxBytes,
					"rx_packets": rxPkts,
					"rx_errors":  rxErrs,
					"rx_dropped": rxDrop,
					"tx_bytes":   txBytes,
					"tx_packets": txPkts,
					"tx_errors":  txErrs,
					"tx_dropped": txDrop,
				}
			}
		}
		sample["networks"] = nets
	}
}

// /proc/stat exports aggregate USER_HZ (100 Hz on Linux arm64). Guest and
// guest_nice are already included in user and nice.
func systemCPU() (uint64, error) {
	bp := dirWalkBufPool.Get().(*[]byte)
	defer dirWalkBufPool.Put(bp)
	b, ok := readAt(unix.AT_FDCWD, "/proc/stat", *bp)
	if !ok {
		return 0, errors.New("read /proc/stat")
	}
	first := b
	if nl := bytes.IndexByte(b, '\n'); nl >= 0 {
		first = b[:nl]
	}
	fields := bytes.Fields(first)
	if len(fields) < 9 || !bytes.Equal(fields[0], []byte("cpu")) {
		return 0, errors.New("missing aggregate CPU counters")
	}
	var total uint64
	for _, v := range fields[1:9] {
		n, ok := parseUintBytes(v)
		if !ok {
			return 0, errors.New("invalid /proc/stat CPU counter")
		}
		total += n
	}
	return total * 10_000_000, nil
}

// GET /containers/{id}/stats as Docker answers it. A container that does
// not exist is 404 (the route's lookup). One that exists but has no running
// task (created and not started, exited, being removed, one whose process
// the engine knows has exited while its teardown runs, or one whose task
// went between the engine's record and CRI's answer: CRI then says its
// container is not found, or lists no metrics for it) is 200 with Docker's
// empty sample (idleStats), never an error: a client that samples a
// container around its exit (the Cuttlefish agent's attempt collector,
// `docker stats`) must not read a server failure into it. A stream of a
// container not started yet sends the empty sample every second until it
// starts, as Docker's does, and then its counters; a stream whose container
// stops sends the empty sample once and ends.
func (s *dockerEngine) stats(w http.ResponseWriter, r *http.Request, c *dockerContainer) error {
	stream := r.URL.Query().Get("stream") != "false" && r.URL.Query().Get("stream") != "0"
	written := false
	send := func(sample map[string]any) bool {
		if !written {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			written = true
		}
		if err := json.NewEncoder(w).Encode(sample); err != nil {
			return false
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return true
	}
	var previous map[string]any
	var preRead time.Time
	for {
		frame, err := s.readStats(r, c, previous, preRead)
		switch {
		case err != nil:
			if !written {
				return err
			}
			return nil
		case frame.state == statsRemoved:
			if !written {
				return fail(http.StatusNotFound, "no such container: "+c.ID)
			}
			return nil
		case frame.state == statsSampled:
			if !send(frame.sample) || !stream {
				return nil
			}
			previous, preRead = frame.cpu, frame.read
		default:
			if !send(idleStats(frame.id, frame.name)) || !stream || frame.state == statsStopped {
				return nil
			}
		}
		if !statsTick(r.Context()) {
			return nil
		}
	}
}

// statsTick waits for a stream's next sample (a second, as Docker's), and
// reports false once the client has gone. Tests replace it.
var statsTick = func(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Second):
		return true
	}
}

// statsState is what one read of a container's counters found.
type statsState int

const (
	// statsSampled: CRI's counters of the running task.
	statsSampled statsState = iota
	// statsNotStarted: created, not started yet; no task.
	statsNotStarted
	// statsStopped: its task is gone (exited, being removed, or gone
	// between the record and CRI's answer).
	statsStopped
	// statsNoSample: the task runs and CRI has no counters for it yet.
	statsNoSample
	// statsRemoved: the record went after the route found it.
	statsRemoved
)

type statsRead struct {
	state    statsState
	id, name string
	sample   map[string]any
	cpu      map[string]any
	read     time.Time
}

// readStats reads c's counters once: a sample while its task runs, else
// which of the not-running states it is in. An error is a failure to read a
// task CRI says runs.
func (s *dockerEngine) readStats(r *http.Request, c *dockerContainer, previous map[string]any, preRead time.Time) (statsRead, error) {
	s.mu.Lock()
	out := statsRead{id: c.ID, name: c.Name}
	runtimeID, removed, ended := c.RuntimeID, c.removed, c.taskEnded
	// A restart's start is "starting" too; a failed start gives back the
	// phase c had.
	notStarted := c.Phase == "created" || c.Phase == "starting"
	limit := c.Config.HostConfig.Memory
	s.mu.Unlock()
	switch {
	case removed:
		out.state = statsRemoved
		return out, nil
	case runtimeID == "" && notStarted:
		out.state = statsNotStarted
		return out, nil
	case runtimeID == "", ended:
		out.state = statsStopped
		return out, nil
	}
	// Fast path: when we already have a kernel-verified (pid, cgroup) for this
	// running task, read CPU and memory directly from cgroup v2 without a CRI
	// ContainerStats -> containerd-shim ttrpc roundtrip.
	if dir, cg := s.openVerifiedStatsTask(runtimeID); dir != nil {
		root := filepath.Join("/sys/fs/cgroup", cg)
		if cpuNS, memUsage, inactiveFile, hasInactive, ok := readDirectCgroupCounters(root); ok {
			system, err := systemCPU()
			if err != nil {
				dir.Close()
				return out, err
			}
			current := map[string]any{"cpu_usage": map[string]any{"total_usage": cpuNS}, "system_cpu_usage": system, "online_cpus": runtime.NumCPU()}
			memory := map[string]any{"usage": memUsage}
			if limit == 0 {
				if hostMem := machineMemory(); hostMem > 0 {
					limit = hostMem
				} else {
					limit = 1 << 30
				}
			}
			memory["limit"] = limit
			if hasInactive {
				memory["stats"] = map[string]uint64{"inactive_file": inactiveFile}
			}
			read := time.Now().UTC()
			sample := map[string]any{"id": out.id, "name": "/" + out.name, "read": read, "preread": preRead, "cpu_stats": current, "precpu_stats": previous, "memory_stats": memory}
			populateKernelStats(r, dir, cg, sample)
			dir.Close()
			out.state, out.sample, out.cpu, out.read = statsSampled, sample, current, read
			return out, nil
		}
		dir.Close()
		s.statsCgroupCache.Delete(runtimeID)
	}
	res, err := s.node.runtime.ContainerStats(r.Context(), &cri.ContainerStatsRequest{ContainerId: runtimeID})
	cpu, mem := res.GetStats().GetCpu(), res.GetStats().GetMemory()
	if err != nil || cpu.GetUsageCoreNanoSeconds() == nil || mem.GetUsageBytes() == nil {
		if s.statsTaskGone(r.Context(), c, runtimeID, err) {
			out.state = statsStopped
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out.state = statsNoSample
		return out, nil
	}
	system, err := systemCPU()
	if err != nil {
		return out, err
	}
	current := map[string]any{"cpu_usage": map[string]any{"total_usage": cpu.UsageCoreNanoSeconds.Value}, "system_cpu_usage": system, "online_cpus": runtime.NumCPU()}
	usage := mem.UsageBytes.Value
	memory := map[string]any{"usage": usage}
	if limit == 0 {
		if hostMem := machineMemory(); hostMem > 0 {
			limit = hostMem
		} else {
			limit = 1 << 30
		}
	}
	memory["limit"] = limit
	if work := mem.GetWorkingSetBytes(); work != nil && work.Value <= usage {
		memory["stats"] = map[string]uint64{"inactive_file": usage - work.Value}
	}
	read := time.Unix(0, cpu.Timestamp).UTC()
	sample := map[string]any{"id": out.id, "name": "/" + out.name, "read": read, "preread": preRead, "cpu_stats": current, "precpu_stats": previous, "memory_stats": memory}
	s.kernelStats(r, runtimeID, sample)
	out.state, out.sample, out.cpu, out.read = statsSampled, sample, current, read
	return out, nil
}

// statsTaskGone reports whether CRI's failure to sample runtimeID (err,
// or no counters) is the container's task having gone since the engine's
// record said it ran: the record has moved on (an exit, a removal); CRI no
// longer has the container (NotFound); containerd has no task by that ID
// (CRI's "unexpected metrics response: []", the answer when the task
// service lists no metrics for it, which comes before CRI's own status
// catches up with the exit); or CRI's status says it is not running. A CRI
// that cannot say is not taken for an exit.
func (s *dockerEngine) statsTaskGone(ctx context.Context, c *dockerContainer, runtimeID string, err error) bool {
	s.mu.Lock()
	moved := c.removed || c.taskEnded || c.RuntimeID != runtimeID
	s.mu.Unlock()
	switch {
	case moved, status.Code(err) == codes.NotFound:
		return true
	case status.Code(err) == codes.Unknown && strings.HasPrefix(status.Convert(err).Message(), "unexpected metrics response: []"):
		return true
	}
	st, err := s.node.runtime.ContainerStatus(ctx, &cri.ContainerStatusRequest{ContainerId: runtimeID})
	if status.Code(err) == codes.NotFound {
		return true
	}
	if err != nil {
		return false
	}
	switch st.GetStatus().GetState() {
	case cri.ContainerState_CONTAINER_EXITED, cri.ContainerState_CONTAINER_CREATED:
		return true
	}
	return false
}

// idleStats is Docker's sample of a container that is not running: its
// name and ID, a zero read time and zero counters (moby's ContainerStats
// encodes a StatsResponse with only Name and ID set). Clients read the zero
// read time as "not running" (the Docker CLI shows 0 %, the Cuttlefish
// collector marks the exit).
func idleStats(id, name string) map[string]any {
	cpu := func() map[string]any {
		return map[string]any{
			"cpu_usage":       map[string]uint64{"total_usage": 0, "usage_in_kernelmode": 0, "usage_in_usermode": 0},
			"throttling_data": map[string]uint64{"periods": 0, "throttled_periods": 0, "throttled_time": 0},
		}
	}
	return map[string]any{
		"id": id, "name": "/" + name, "read": time.Time{}, "preread": time.Time{},
		"pids_stats": map[string]any{}, "num_procs": 0, "storage_stats": map[string]any{},
		"blkio_stats": map[string]any{
			"io_service_bytes_recursive": nil, "io_serviced_recursive": nil, "io_queue_recursive": nil,
			"io_service_time_recursive": nil, "io_wait_time_recursive": nil, "io_merged_recursive": nil,
			"io_time_recursive": nil, "sectors_recursive": nil,
		},
		"cpu_stats": cpu(), "precpu_stats": cpu(), "memory_stats": map[string]any{},
	}
}
