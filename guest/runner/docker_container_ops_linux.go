package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	snapshots "github.com/containerd/containerd/api/services/snapshots/v1"
	tasks "github.com/containerd/containerd/api/services/tasks/v1"
	"golang.org/x/sys/unix"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type snapshotsMountsRequest = snapshots.MountsRequest
type syscallStat = syscall.Stat_t

// Container operations dockerd has that CI jobs reach: pause and unpause
// (the cgroup freezer, through containerd), top (the container's processes,
// read from its cgroup), export (its root filesystem as a tar, from the same
// view `docker cp` reads) and update (its limits and restart policy, written
// to its cgroup and record).

// containerCgroup is the cgroup directory of c's running process, checked
// to be the cgroup CRI made for c's runtime container.
func (s *dockerEngine) containerCgroup(ctx context.Context, c *dockerContainer) (string, int, error) {
	s.mu.Lock()
	id, running := c.RuntimeID, c.Phase == "running"
	s.mu.Unlock()
	if !running || id == "" {
		return "", 0, fail(http.StatusConflict, "Container "+c.ID+" is not running")
	}
	status, err := s.node.runtime.ContainerStatus(ctx, &cri.ContainerStatusRequest{ContainerId: id, Verbose: true})
	if err != nil || status.GetStatus().GetId() != id {
		return "", 0, fail(http.StatusConflict, "Container "+c.ID+" is not running")
	}
	var task struct{ Pid int }
	if json.Unmarshal([]byte(status.Info["info"]), &task) != nil || task.Pid <= 1 {
		return "", 0, fail(http.StatusConflict, "Container "+c.ID+" is not running")
	}
	cg, err := processCgroup("/proc", task.Pid, id)
	if errors.Is(err, errProcessGone) {
		return "", 0, fail(http.StatusConflict, "Container "+c.ID+" is not running")
	}
	if err != nil {
		return "", 0, err
	}
	return filepath.Join("/sys/fs/cgroup", cg), task.Pid, nil
}

// errProcessGone is a container process that exited after CRI named it: its
// /proc entry, or its cgroup directory, is gone. The engine learns of the
// exit a moment later (its task event), so a request in that window (docker
// top or update while a job's container exits; a dashboard polls top every
// 100 ms) finds the container still running in its record. Docker answers
// such a request as for any stopped container (409 "is not running"); before,
// it was a 500 "open /proc/<pid>/cgroup: no such file or directory", several
// for every exit under a poll.
var errProcessGone = errors.New("the container's process has exited")

// processCgroup is the cgroup CRI made for runtime container id, from the
// cgroup v2 path of pid read under procRoot: pid's own, or the one it lies
// below (containerCgroupRoot).
func processCgroup(procRoot string, pid int, id string) (string, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return "", errProcessGone
	}
	if err != nil {
		return "", err
	}
	cg, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "0::")
	if root, inside := containerCgroupRoot(cg, id); ok && inside {
		return root, nil
	}
	return "", errors.New("the container's process is not in its cgroup")
}

// containerCgroupRoot is the cgroup of container id that cg (a cgroup v2
// path) is, or lies below: a container with a cgroup namespace of its own
// may move its processes into cgroups it makes in it (systemd as a kind
// node's PID 1 moves itself to init.scope). False when cg is not clean and
// absolute, or names no cgroup of id's.
func containerCgroupRoot(cg, id string) (string, bool) {
	if id == "" || !filepath.IsAbs(cg) || filepath.Clean(cg) != cg {
		return "", false
	}
	if filepath.Base(cg) == id {
		return cg, true
	}
	parts := strings.Split(cg, "/")
	for i, part := range parts {
		if part == id {
			return strings.Join(parts[:i+1], "/"), true
		}
	}
	return "", false
}

// pauseContainer is POST /containers/{id}/pause and /unpause.
func (s *dockerEngine) pauseContainer(w http.ResponseWriter, r *http.Request, c *dockerContainer, pause bool) error {
	if s.node.execTasks == nil {
		return fail(http.StatusServiceUnavailable, "containerd task service is unavailable")
	}
	release, err := s.lockContainerLifecycle(r.Context(), c)
	if err != nil {
		return err
	}
	if release != nil {
		defer release()
	}
	s.mu.Lock()
	id, running, paused := c.RuntimeID, c.Phase == "running", c.paused
	s.mu.Unlock()
	switch {
	case !running || id == "":
		return fail(http.StatusConflict, "Container "+c.ID+" is not running")
	case pause && paused:
		return fail(http.StatusConflict, "Container "+c.ID+" is already paused")
	case !pause && !paused:
		return fail(http.StatusConflict, "Container "+c.ID+" is not paused")
	}
	ctx, cancel := context.WithTimeout(dockerExecContext(r.Context()), 30*time.Second)
	defer cancel()
	if pause {
		_, err = s.node.execTasks.Pause(ctx, &tasks.PauseTaskRequest{ContainerID: id})
	} else {
		_, err = s.node.execTasks.Resume(ctx, &tasks.ResumeTaskRequest{ContainerID: id})
	}
	if err != nil {
		return fmt.Errorf("%s container: %w", map[bool]string{true: "pause", false: "unpause"}[pause], err)
	}
	s.mu.Lock()
	if c.RuntimeID == id {
		c.paused = pause
		s.containerEvent(c, map[bool]string{true: "pause", false: "unpause"}[pause], nil)
		c.signal()
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// thawForStop resumes a paused c before a stop or kill, so its process can
// take the signal; dockerd does the same.
func (s *dockerEngine) thawForStop(ctx context.Context, c *dockerContainer) {
	s.mu.Lock()
	id, paused := c.RuntimeID, c.paused && c.Phase == "running"
	s.mu.Unlock()
	if !paused || s.node.execTasks == nil {
		return
	}
	ctx, cancel := context.WithTimeout(dockerExecContext(ctx), 30*time.Second)
	defer cancel()
	if _, err := s.node.execTasks.Resume(ctx, &tasks.ResumeTaskRequest{ContainerID: id}); err == nil {
		s.mu.Lock()
		if c.RuntimeID == id && c.paused {
			c.paused = false
			s.containerEvent(c, "unpause", nil)
		}
		s.mu.Unlock()
	}
}

// topContainer is GET /containers/{id}/top: the processes of c's cgroup,
// with ps -ef's columns, or with what ps_args asks when the machine has ps
// (its rows held to c's processes by their PID column, as dockerd does).
func (s *dockerEngine) topContainer(w http.ResponseWriter, r *http.Request, c *dockerContainer) error {
	cgroup, _, err := s.containerCgroup(r.Context(), c)
	if err != nil {
		return err
	}
	pids, err := cgroupPIDs(cgroup)
	if errors.Is(err, fs.ErrNotExist) { // the process exited and its cgroup went: errProcessGone
		return fail(http.StatusConflict, "Container "+c.ID+" is not running")
	}
	if err != nil {
		return err
	}
	args := strings.Fields(r.URL.Query().Get("ps_args"))
	if len(args) == 0 || slices.Equal(args, []string{"-ef"}) {
		writeJSON(w, http.StatusOK, map[string]any{"Titles": []string{"UID", "PID", "PPID", "C", "STIME", "TTY", "TIME", "CMD"}, "Processes": topRows(pids)})
		return nil
	}
	if cols, ok := parseTopFormatArgs(args); ok {
		titles, rows := topFormatRows(pids, cols)
		writeJSON(w, http.StatusOK, map[string]any{"Titles": titles, "Processes": rows})
		return nil
	}
	ps, err := exec.LookPath("ps")
	if err != nil {
		return fail(http.StatusNotImplemented, "docker top with ps arguments other than -ef needs ps on the machine, which it lacks; use docker top without arguments")
	}
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && strings.ContainsAny(a, "/\\") {
			return fail(http.StatusBadRequest, "invalid ps argument "+strconv.Quote(a))
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ps, args...).Output()
	if err != nil {
		return fail(http.StatusInternalServerError, "ps "+strings.Join(args, " ")+": "+err.Error())
	}
	titles, rows, err := filterPSOutput(out, pids)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"Titles": titles, "Processes": rows})
	return nil
}

// cgroupPIDs lists the processes of cgroup and the cgroups below it.
func cgroupPIDs(cgroup string) ([]int, error) {
	var pids []int
	err := filepath.WalkDir(cgroup, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if path == cgroup {
				return err
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if err != nil {
			return nil
		}
		for _, f := range strings.Fields(string(b)) {
			if pid, err := strconv.Atoi(f); err == nil {
				pids = append(pids, pid)
			}
		}
		return nil
	})
	slices.Sort(pids)
	return pids, err
}

// topFormatCol is one requested ps -o column and its header title.
type topFormatCol struct {
	key   string
	title string
}

var topFormatDefaultTitles = map[string]string{
	"pid":     "PID",
	"ppid":    "PPID",
	"uid":     "UID",
	"euid":    "EUID",
	"ruid":    "RUID",
	"user":    "USER",
	"euser":   "EUSER",
	"ruser":   "RUSER",
	"pcpu":    "%CPU",
	"%cpu":    "%CPU",
	"c":       "C",
	"pmem":    "%MEM",
	"%mem":    "%MEM",
	"rss":     "RSS",
	"rsz":     "RSZ",
	"vsz":     "VSZ",
	"vsize":   "VSZ",
	"etime":   "ELAPSED",
	"etimes":  "ELAPSED",
	"time":    "TIME",
	"cputime": "TIME",
	"stime":   "STIME",
	"start":   "STARTED",
	"stat":    "STAT",
	"state":   "S",
	"s":       "S",
	"tty":     "TT",
	"tt":      "TT",
	"tname":   "TTY",
	"comm":    "COMMAND",
	"ucmd":    "CMD",
	"ucomm":   "COMMAND",
	"args":    "COMMAND",
	"cmd":     "CMD",
	"command": "COMMAND",
}

// parseTopFormatArgs recognizes ps format queries (e.g. `-o pcpu,rss,etime,comm`,
// `-eo pid,rss,args`) whose columns can all be served directly from /proc
// without forking BusyBox ps (which rejects procps columns such as pcpu).
func parseTopFormatArgs(args []string) ([]topFormatCol, bool) {
	var cols []topFormatCol
	addSpec := func(spec string) bool {
		if spec == "" {
			return false
		}
		for _, part := range strings.Split(spec, ",") {
			if part == "" {
				return false
			}
			key, custom, hasCustom := strings.Cut(part, "=")
			key = strings.ToLower(strings.TrimSpace(key))
			defTitle, known := topFormatDefaultTitles[key]
			if !known {
				return false
			}
			title := defTitle
			if hasCustom {
				title = custom
			}
			cols = append(cols, topFormatCol{key: key, title: title})
		}
		return true
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-o", "o", "--format":
			if i+1 >= len(args) {
				return nil, false
			}
			i++
			if !addSpec(args[i]) {
				return nil, false
			}
		case "-e", "-A", "-a", "-x", "-f", "-w", "-ww", "a", "x", "ax", "aux", "w", "ww", "-ef", "-ax":
			// Selection/width flags: we already filter strictly to the container's cgroup PIDs.
		default:
			if rest, ok := strings.CutPrefix(a, "-o"); ok && rest != "" {
				if !addSpec(rest) {
					return nil, false
				}
			} else if rest, ok := strings.CutPrefix(a, "-eo"); ok && rest != "" {
				if !addSpec(rest) {
					return nil, false
				}
			} else if rest, ok := strings.CutPrefix(a, "--format="); ok && rest != "" {
				if !addSpec(rest) {
					return nil, false
				}
			} else {
				return nil, false
			}
		}
	}
	return cols, len(cols) > 0
}

func formatElapsedPS(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int64(d / time.Second)
	days := total / 86400
	rem := total % 86400
	hours := rem / 3600
	mins := (rem % 3600) / 60
	secs := rem % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%d-%02d:%02d:%02d", days, hours, mins, secs)
	case hours > 0:
		return fmt.Sprintf("%02d:%02d:%02d", hours, mins, secs)
	default:
		return fmt.Sprintf("%02d:%02d", mins, secs)
	}
}

func totalMemKiB() int64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				if kb, err := strconv.ParseInt(f[0], 10, 64); err == nil {
					return kb
				}
			}
		}
	}
	return 0
}

func topFormatRows(pids []int, cols []topFormatCol) ([]string, [][]string) {
	titles := make([]string, len(cols))
	needMem := false
	needUID := false
	needCmdline := false
	for i, col := range cols {
		titles[i] = col.title
		switch col.key {
		case "pmem", "%mem":
			needMem = true
		case "uid", "euid", "ruid", "user", "euser", "ruser":
			needUID = true
		case "args", "cmd", "command":
			needCmdline = true
		}
	}
	ticks := int64(100) // USER_HZ
	pageKiB := int64(os.Getpagesize() / 1024)
	if pageKiB <= 0 {
		pageKiB = 4
	}
	boot := bootTime()
	now := time.Now()
	var memTotalKiB int64
	if needMem {
		memTotalKiB = totalMemKiB()
	}
	rows := make([][]string, 0, len(pids))
	for _, pid := range pids {
		pidStr := strconv.Itoa(pid)
		stat, err := os.ReadFile(filepath.Join("/proc", pidStr, "stat"))
		if err != nil {
			continue
		}
		openParen := bytes.IndexByte(stat, '(')
		endParen := bytes.LastIndexByte(stat, ')')
		if openParen < 0 || endParen <= openParen {
			continue
		}
		comm := string(stat[openParen+1 : endParen])
		fields := strings.Fields(string(stat[endParen+1:]))
		if len(fields) < 22 {
			continue
		}
		state := fields[0]
		ppid := fields[1]
		utime, _ := strconv.ParseInt(fields[11], 10, 64)
		stime, _ := strconv.ParseInt(fields[12], 10, 64)
		startTicks, _ := strconv.ParseInt(fields[19], 10, 64)
		vsizeBytes, _ := strconv.ParseInt(fields[20], 10, 64)
		rssPages, _ := strconv.ParseInt(fields[21], 10, 64)
		cpu := time.Duration((utime+stime)*int64(time.Second)) / time.Duration(ticks)
		started := boot.Add(time.Duration(startTicks * int64(time.Second) / ticks))
		age := now.Sub(started)
		if age < 0 {
			age = 0
		}
		var cpuPct float64
		if age > 0 {
			cpuPct = 100.0 * float64(cpu) / float64(age)
		}
		rssKiB := max(rssPages*pageKiB, 0)
		vszKiB := max(vsizeBytes/1024, 0)
		uid := "?"
		if needUID {
			if status, err := os.ReadFile(filepath.Join("/proc", pidStr, "status")); err == nil {
				for line := range strings.SplitSeq(string(status), "\n") {
					if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
						if f := strings.Fields(rest); len(f) > 0 {
							uid = f[0]
						}
						break
					}
				}
			}
		}
		cmdline := ""
		if needCmdline {
			if b, err := os.ReadFile(filepath.Join("/proc", pidStr, "cmdline")); err == nil {
				cmdline = strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
			}
			if cmdline == "" {
				cmdline = "[" + comm + "]"
			}
		}
		row := make([]string, len(cols))
		for i, col := range cols {
			switch col.key {
			case "pid":
				row[i] = pidStr
			case "ppid":
				row[i] = ppid
			case "uid", "euid", "ruid":
				row[i] = uid
			case "user", "euser", "ruser":
				if uid == "0" {
					row[i] = "root"
				} else {
					row[i] = uid
				}
			case "pcpu", "%cpu":
				row[i] = fmt.Sprintf("%.1f", cpuPct)
			case "c":
				row[i] = strconv.FormatInt(int64(cpuPct), 10)
			case "pmem", "%mem":
				if memTotalKiB > 0 {
					row[i] = fmt.Sprintf("%.1f", 100.0*float64(rssKiB)/float64(memTotalKiB))
				} else {
					row[i] = "0.0"
				}
			case "rss", "rsz":
				row[i] = strconv.FormatInt(rssKiB, 10)
			case "vsz", "vsize":
				row[i] = strconv.FormatInt(vszKiB, 10)
			case "etime":
				row[i] = formatElapsedPS(age)
			case "etimes":
				row[i] = strconv.FormatInt(int64(age/time.Second), 10)
			case "time", "cputime":
				row[i] = fmt.Sprintf("%02d:%02d:%02d", int(cpu.Hours()), int(cpu.Minutes())%60, int(cpu.Seconds())%60)
			case "stime", "start":
				row[i] = started.Format("15:04")
			case "stat", "state", "s":
				row[i] = state
			case "tty", "tt", "tname":
				row[i] = "?"
			case "comm", "ucmd", "ucomm":
				row[i] = comm
			case "args", "cmd", "command":
				row[i] = cmdline
			}
		}
		rows = append(rows, row)
	}
	return titles, rows
}

// topRows is pids as ps -ef prints them.
func topRows(pids []int) [][]string {
	ticks := int64(100) // USER_HZ
	boot := bootTime()
	rows := [][]string{}
	for _, pid := range pids {
		stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		if err != nil {
			continue
		}
		// The command is in parentheses and may hold spaces.
		end := bytes.LastIndexByte(stat, ')')
		if end < 0 {
			continue
		}
		fields := strings.Fields(string(stat[end+1:]))
		if len(fields) < 20 {
			continue
		}
		ppid := fields[1]
		utime, _ := strconv.ParseInt(fields[11], 10, 64)
		stime, _ := strconv.ParseInt(fields[12], 10, 64)
		start, _ := strconv.ParseInt(fields[19], 10, 64)
		cpu := time.Duration((utime+stime)*int64(time.Second)) / time.Duration(ticks)
		started := boot.Add(time.Duration(start * int64(time.Second) / ticks))
		uid := "?"
		if status, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status")); err == nil {
			for line := range strings.SplitSeq(string(status), "\n") {
				if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
					if f := strings.Fields(rest); len(f) > 0 {
						uid = f[0]
					}
				}
			}
		}
		cmd := ""
		if b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline")); err == nil {
			cmd = strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
		}
		if cmd == "" {
			cmd = "[" + string(stat[bytes.IndexByte(stat, '(')+1:end]) + "]"
		}
		pcpu := "0"
		if age := time.Since(started); age > 0 {
			pcpu = strconv.FormatInt(int64(100*cpu/age), 10)
		}
		rows = append(rows, []string{uid, strconv.Itoa(pid), ppid, pcpu, started.Format("15:04"), "?",
			fmt.Sprintf("%02d:%02d:%02d", int(cpu.Hours()), int(cpu.Minutes())%60, int(cpu.Seconds())%60), cmd})
	}
	return rows
}

func bootTime() time.Time {
	b, err := os.ReadFile("/proc/stat")
	if err == nil {
		for line := range strings.SplitSeq(string(b), "\n") {
			if rest, ok := strings.CutPrefix(line, "btime "); ok {
				if secs, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil {
					return time.Unix(secs, 0)
				}
			}
		}
	}
	return time.Now()
}

// filterPSOutput keeps the rows of ps output whose PID column names one of
// pids, as dockerd's top does.
func filterPSOutput(out []byte, pids []int) ([]string, [][]string, error) {
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) == 0 {
		return nil, nil, errors.New("ps printed nothing")
	}
	titles := strings.Fields(lines[0])
	column := slices.Index(titles, "PID")
	if column < 0 {
		return nil, nil, fail(http.StatusBadRequest, "Couldn't find PID field in ps output")
	}
	rows := [][]string{}
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) <= column {
			continue
		}
		pid, err := strconv.Atoi(fields[column])
		if err != nil || !slices.Contains(pids, pid) {
			continue
		}
		// The last column holds the rest of the line (the command).
		if len(fields) > len(titles) {
			fields = append(fields[:len(titles)-1], strings.Join(fields[len(titles)-1:], " "))
		}
		rows = append(rows, fields)
	}
	return titles, rows, nil
}

// exportContainer is GET /containers/{id}/export: c's root filesystem as a
// tar with names relative to it, as dockerd's export writes it, read from
// the view `docker cp` reads (a stopped container's retained layer, or the
// running one's). Volumes and binds are not in it, nor are /proc, /sys and
// /dev's contents and the files the runtime supplies.
func (s *dockerEngine) exportContainer(w http.ResponseWriter, r *http.Request, c *dockerContainer) error {
	root, err := parseArchivePath("/")
	if err != nil {
		return err
	}
	lease, err := engineLease()
	if err != nil {
		return err
	}
	defer lease.Close()
	view, closeView, err := s.openArchive(r.Context(), c, "/", false)
	if err != nil {
		return err
	}
	defer closeView()
	file, stat, resolved, err := view.stat(root)
	if err != nil {
		return err
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	if err := view.writeTarRelative(r.Context(), w, resolved, file, stat); err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}

// relativeTar copies a tar whose names start "./" with names relative to
// that root, leaving out the root's own entry.
func relativeTar(dst *bufio.Writer, src io.Reader) error {
	in := tar.NewReader(src)
	out := tar.NewWriter(dst)
	for {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(h.Name, "./")
		if name == "" || name == "." || name == "./" {
			continue
		}
		h.Name = name
		if h.Typeflag == tar.TypeLink {
			h.Linkname = strings.TrimPrefix(h.Linkname, "./")
		}
		if err := out.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			return err
		}
	}
	if err := out.Close(); err != nil {
		return err
	}
	return dst.Flush()
}

// updateContainer is POST /containers/{id}/update: the limits dockerd lets
// a running container change (memory, CPUs, CPU shares and set, processes)
// and its restart policy. A running container's cgroup takes the new limits
// at once; the record keeps them for its next start. A container made on a
// delegated socket gets at most its family owner's limits, as at create.
func (s *dockerEngine) updateContainer(w http.ResponseWriter, r *http.Request, c *dockerContainer) error {
	body, err := readBody(w, r)
	if err != nil {
		return err
	}
	var raw map[string]any
	var req struct {
		Memory, MemorySwap, MemoryReservation, NanoCpus, CpuQuota, CpuPeriod, CpuShares int64
		CpusetCpus                                                                      string
		PidsLimit                                                                       *int64
		RestartPolicy                                                                   *dockerRestartPolicy
	}
	if json.Unmarshal(body, &req) != nil || json.Unmarshal(body, &raw) != nil {
		return fail(http.StatusBadRequest, "invalid update")
	}
	dropUnknownDockerFields(raw, dockerHostFields)
	for _, k := range []string{"MemorySwap", "MemoryReservation", "MemorySwappiness", "CpusetMems"} {
		delete(raw, k)
	}
	if err := refuseSharedKernelOptions(raw); err != nil {
		return fail(http.StatusBadRequest, err.Error())
	}
	if err := supportedOptions(raw, "Memory NanoCpus CpuQuota CpuPeriod CpuShares CpusetCpus PidsLimit RestartPolicy"); err != nil {
		return fail(http.StatusBadRequest, err.Error()+" (docker update changes memory, CPUs, CPU shares and set, processes and the restart policy)")
	}
	if req.Memory < 0 || req.NanoCpus < 0 || req.CpuShares < 0 || req.PidsLimit != nil && *req.PidsLimit < -1 || req.NanoCpus != 0 && (req.CpuQuota != 0 || req.CpuPeriod != 0) {
		return fail(http.StatusBadRequest, "invalid resources")
	}
	if err := validateDockerCPUSet(req.CpusetCpus); err != nil {
		return fail(http.StatusBadRequest, err.Error())
	}
	release, err := s.lockContainerLifecycle(r.Context(), c)
	if err != nil {
		return err
	}
	if release != nil {
		defer release()
	}
	c.saveMu.Lock()
	s.mu.Lock()
	h := c.Config.HostConfig
	if req.Memory > 0 {
		h.Memory = req.Memory
	}
	if req.NanoCpus > 0 {
		h.NanoCpus, h.CpuQuota, h.CpuPeriod = req.NanoCpus, 0, 0
	}
	if req.CpuQuota != 0 || req.CpuPeriod != 0 {
		h.NanoCpus = 0
		if req.CpuQuota != 0 {
			h.CpuQuota = req.CpuQuota
		}
		if req.CpuPeriod != 0 {
			h.CpuPeriod = req.CpuPeriod
		}
	}
	if req.CpuShares > 0 {
		h.CpuShares = req.CpuShares
	}
	if req.CpusetCpus != "" {
		h.CpusetCpus = req.CpusetCpus
	}
	if req.PidsLimit != nil && *req.PidsLimit != 0 {
		pids := *req.PidsLimit
		if pids < 0 {
			pids = unlimitedPids
		}
		h.PidsLimit = &pids
	}
	if req.RestartPolicy != nil {
		p := *req.RestartPolicy
		if err := p.validate(h.AutoRemove); err != nil {
			s.mu.Unlock()
			c.saveMu.Unlock()
			return fail(http.StatusBadRequest, err.Error())
		}
		if p.Name == "no" {
			p.Name = ""
			c.cancelRestartLocked()
		}
		h.RestartPolicy = p
	}
	if owner := s.containers[c.CreatedBy]; c.CreatedBy != "" && owner != nil {
		h.clampTo(owner.Config.HostConfig.limits())
	}
	previous := c.Config.HostConfig
	c.Config.HostConfig = h
	snap, dir := c.dockerRecord.cloneForSave(), c.dir()
	s.mu.Unlock()
	if err := snap.saveIn(dir); err != nil {
		s.mu.Lock()
		c.Config.HostConfig = previous
		s.mu.Unlock()
		c.saveMu.Unlock()
		return err
	}
	s.mu.Lock()
	running := c.Phase == "running"
	s.containerEvent(c, "update", nil)
	s.mu.Unlock()
	c.saveMu.Unlock()
	warnings := []string{}
	if running {
		// A container whose process exited since (errProcessGone) has the
		// update in its record, as a stopped one does, and nothing to apply.
		cgroup, _, err := s.containerCgroup(r.Context(), c)
		var refused apiError
		switch {
		case err == nil:
			if err := writeCgroupLimits(cgroup, h); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("apply the new limits: %w", err)
			}
		case errors.As(err, &refused) && refused.code == http.StatusConflict:
		default:
			return err
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"Warnings": warnings})
	return nil
}

// writeCgroupLimits writes h's limits into a cgroup v2 directory, as the
// runtime sets them at start.
func writeCgroupLimits(cgroup string, h dockerHost) error {
	l := h.limits()
	write := func(file, value string) error {
		return os.WriteFile(filepath.Join(cgroup, file), []byte(value), 0)
	}
	if err := write("memory.max", strconv.FormatInt(l.memory, 10)); err != nil {
		return err
	}
	quota := "max"
	if l.quota > 0 {
		quota = strconv.FormatInt(l.quota, 10)
	}
	if err := write("cpu.max", quota+" "+strconv.FormatInt(l.period, 10)); err != nil {
		return err
	}
	// The runtime's conversion of CPU shares to a cgroup v2 weight.
	weight := 1 + ((l.shares-2)*9999)/262142
	if err := write("cpu.weight", strconv.FormatInt(weight, 10)); err != nil {
		return err
	}
	if err := write("pids.max", strconv.FormatInt(l.pids, 10)); err != nil {
		return err
	}
	if h.CpusetCpus != "" {
		return write("cpuset.cpus", h.CpusetCpus)
	}
	return nil
}

// changesContainer is GET /containers/{id}/changes: what c's writable layer
// holds against its image, as dockerd's overlay driver reports it (kind 0
// changed, 1 added, 2 deleted), read from the layer's upper directory. A
// container whose layer the engine does not keep (--rm) has no layer to
// read once it runs on the runtime's scratch; one never started (or
// --read-only) has no changes.
func (s *dockerEngine) changesContainer(w http.ResponseWriter, r *http.Request, c *dockerContainer) error {
	s.mu.Lock()
	root, retains, running := c.RootFS, c.retainsRootFS(), c.Phase == "running"
	s.mu.Unlock()
	switch {
	case root == nil && retains && !running, !retains && c.Config.HostConfig.ReadonlyRootfs:
		writeJSON(w, http.StatusOK, []any{})
		return nil
	case !retains:
		return fail(http.StatusNotImplemented, "docker diff of a container started with --rm is not available: its writable layer is the runtime's scratch, which the engine does not read")
	case root == nil || !root.Ready:
		writeJSON(w, http.StatusOK, []any{})
		return nil
	}
	client, ok := s.node.snapshots.(archiveSnapshotMountClient)
	if !ok {
		return errors.New("snapshot mount service is unavailable")
	}
	res, err := client.Mounts(dockerRootFSContext(r.Context()), &snapshotsMountsRequest{Snapshotter: dockerRootFSSnapshotter, Key: dockerRootFSKey(c.ID)})
	if err != nil {
		return err
	}
	var upper string
	var lowers []string
	for _, m := range res.GetMounts() {
		for _, o := range m.GetOptions() {
			if v, ok := strings.CutPrefix(o, "upperdir="); ok {
				upper = v
			}
			if v, ok := strings.CutPrefix(o, "lowerdir="); ok {
				lowers = strings.Split(v, ":")
			}
		}
	}
	if upper == "" {
		writeJSON(w, http.StatusOK, []any{})
		return nil
	}
	changes, err := overlayChanges(upper, lowers)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, changes)
	return nil
}

type dockerChange struct {
	Path string
	Kind int
}

// overlayChanges walks an overlay upper directory: a whiteout is a deletion,
// a path a lower layer has is a change, any other an addition. Paths the
// runtime supplies (/etc/hosts, /etc/hostname, /etc/resolv.conf, /dev, /proc,
// /sys) are left out, as their mount points are.
func overlayChanges(upper string, lowers []string) ([]dockerChange, error) {
	changes := []dockerChange{}
	inLower := func(rel string) bool {
		for _, l := range lowers {
			if _, err := os.Lstat(filepath.Join(l, rel)); err == nil {
				return true
			}
		}
		return false
	}
	opaqueDirs := []string{}
	underOpaque := func(rel string) bool {
		for _, op := range opaqueDirs {
			if strings.HasPrefix(rel, op+"/") {
				return true
			}
		}
		return false
	}
	err := filepath.WalkDir(upper, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == upper {
			return err
		}
		rel, _ := filepath.Rel(upper, path)
		abs := "/" + rel
		// The engine's own /.dockerenv, as dockerd's is in its init layer.
		if archiveReservedPath(abs) || abs == "/.dockerenv" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscallStat); ok && info.Mode()&os.ModeCharDevice != 0 && st.Rdev == 0 {
			changes = append(changes, dockerChange{abs, 2})
			return nil
		}
		if d.IsDir() {
			var xattr [4]byte
			if n, xerr := unix.Lgetxattr(path, "trusted.overlay.opaque", xattr[:]); xerr == nil && n > 0 && xattr[0] == 'y' {
				opaqueDirs = append(opaqueDirs, rel)
			}
		}
		kind := 1
		if !underOpaque(rel) && inLower(rel) {
			kind = 0
		}
		changes = append(changes, dockerChange{abs, kind})
		return nil
	})
	return changes, err
}
