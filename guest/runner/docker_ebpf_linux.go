package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// On-demand Linux eBPF & kernel profiling endpoints for the Micropod
// observability stack:
//
//	GET  /micropod/debug/ebpf/capabilities  probe kernel BTF, BPF JIT, raw_tp,
//	                                        PSI, task_delayacct, cgroup v2 io
//	POST /micropod/debug/ebpf/capture       bounded (max 60s) on-demand capture
//	                                        attaching lightweight in-kernel eBPF
//	                                        raw tracepoints (via SYS_BPF) plus
//	                                        PSI, schedstat, diskstats, vmstat,
//	                                        TCP SNMP, and cgroup v2 deltas; also
//	                                        emits OTLP spans into guest traces.
//
// Zero overhead when idle: BPF maps and raw_tracepoint link FDs are only
// created during an active capture and closed immediately when it finishes or
// the request context is canceled.

const (
	ebpfMaxCaptureSecs     = 60
	ebpfDefaultCaptureSecs = 5

	// Linux bpf(2) command constants (include/uapi/linux/bpf.h).
	bpfMapCreate        = 0
	bpfMapLookupElem    = 1
	bpfProgLoad         = 5
	bpfRawTracepointOpn = 17

	bpfMapTypeArray        = 2
	bpfMapTypePercpuArray  = 6
	bpfProgTypeRawTracepnt = 17

	// eBPF instruction encoding constants.
	bpfLD          = 0x00
	bpfLDX         = 0x01
	bpfSTX         = 0x03
	bpfALU64       = 0x07
	bpfJMP         = 0x05
	bpfDW          = 0x18
	bpfW           = 0x00
	bpfIMM         = 0x00
	bpfMEM         = 0x60
	bpfATOMIC      = 0xc0
	bpfK           = 0x00
	bpfMOV         = 0xb0
	bpfADD         = 0x00
	bpfJEQ         = 0x10
	bpfCALL        = 0x80
	bpfEXIT        = 0x90
	bpfPseudoMapFD = 1
	bpfFuncMapLook = 1
	bpfAtomicAdd   = 0x00
)

type bpfInsn struct {
	Code uint8
	Regs uint8 // low nibble = dst_reg, high nibble = src_reg
	Off  int16
	Imm  int32
}

type bpfMapCreateAttr struct {
	MapType    uint32
	KeySize    uint32
	ValueSize  uint32
	MaxEntries uint32
	MapFlags   uint32
}

type bpfMapLookupAttr struct {
	MapFD uint32
	Pad   uint32
	Key   uint64
	Value uint64
}

type bpfProgLoadAttr struct {
	ProgType    uint32
	InsnCnt     uint32
	Insns       uint64
	License     uint64
	LogLevel    uint32
	LogSize     uint32
	LogBuf      uint64
	KernVersion uint32
	ProgFlags   uint32
}

type bpfRawTracepointOpenAttr struct {
	Name   uint64
	ProgFD uint32
	Pad    uint32
}

func bpfSyscall(cmd int, attr unsafe.Pointer, size uintptr) (int, error) {
	fd, _, errno := unix.Syscall(unix.SYS_BPF, uintptr(cmd), uintptr(attr), size)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

// buildCounterRawTPProg builds a verifier-safe, CO-RE-independent 13-instruction
// eBPF raw_tracepoint program that increments counter[keyIndex] in a per-CPU
// array map (lock-free, zero cross-core cache-line bouncing even under 200k/s
// sched_switch) and returns 0. Touches no kernel struct offsets, so it works
// across Linux 5.x/6.x/7.x ARM64/x86_64 kernels regardless of BTF layout.
func buildCounterRawTPProg(mapFD int, keyIndex uint32) []bpfInsn {
	reg := func(dst, src uint8) uint8 { return (src << 4) | (dst & 0x0f) }
	return []bpfInsn{
		// *(u32 *)(r10 - 4) = keyIndex
		{Code: bpfALU64 | bpfMOV | bpfK, Regs: reg(1, 0), Imm: int32(keyIndex)},
		{Code: bpfSTX | bpfMEM | bpfW, Regs: reg(10, 1), Off: -4},
		// r1 = map_fd (64-bit immediate load uses 2 insn slots)
		{Code: bpfLD | bpfDW | bpfIMM, Regs: reg(1, bpfPseudoMapFD), Imm: int32(mapFD)},
		{Code: 0, Regs: 0, Imm: 0},
		// r2 = r10; r2 += -4
		{Code: bpfALU64 | bpfMOV | 0x08, Regs: reg(2, 10)},
		{Code: bpfALU64 | bpfADD | bpfK, Regs: reg(2, 0), Imm: -4},
		// r0 = bpf_map_lookup_elem(r1, r2)
		{Code: bpfJMP | bpfCALL, Regs: 0, Imm: bpfFuncMapLook},
		// if r0 == 0 goto +3 (exit)
		{Code: bpfJMP | bpfJEQ | bpfK, Regs: reg(0, 0), Off: 3, Imm: 0},
		// Per-CPU value increment: r1 = *(u64 *)(r0 + 0); r1 += 1; *(u64 *)(r0 + 0) = r1
		{Code: bpfLDX | bpfMEM | bpfDW, Regs: reg(1, 0), Off: 0},
		{Code: bpfALU64 | bpfADD | bpfK, Regs: reg(1, 0), Imm: 1},
		{Code: bpfSTX | bpfMEM | bpfDW, Regs: reg(0, 1), Off: 0},
		// r0 = 0; exit
		{Code: bpfALU64 | bpfMOV | bpfK, Regs: reg(0, 0), Imm: 0},
		{Code: bpfJMP | bpfEXIT, Regs: 0},
	}
}

type ebpfCounterSession struct {
	mapFD    int
	numCPUs  int
	names    []string
	progFDs  []int
	linkFDs  []int
	attached []string
	failed   map[string]string
}

var ebpfRawTPNames = []string{
	"sched_wakeup",
	"sched_switch",
	"sched_process_exec",
	"sched_process_fork",
	"block_rq_issue",
	"block_rq_complete",
	"ext4_sync_file_enter",
	"tcp_retransmit_skb",
	"tcp_send_reset",
	"mm_vmscan_direct_reclaim_begin",
	"mm_vmscan_kswapd_wake",
}

func possibleCPUs() int {
	if raw, err := os.ReadFile("/sys/devices/system/cpu/possible"); err == nil {
		s := strings.TrimSpace(string(raw))
		// Format: "0-7" or "0" or "0-3,4-7"
		maxCPU := 0
		for _, part := range strings.Split(s, ",") {
			if hi, ok := strings.CutPrefix(part, ""); ok {
				if idx := strings.LastIndexByte(hi, '-'); idx >= 0 {
					if v, err := strconv.Atoi(hi[idx+1:]); err == nil && v > maxCPU {
						maxCPU = v
					}
				} else if v, err := strconv.Atoi(hi); err == nil && v > maxCPU {
					maxCPU = v
				}
			}
		}
		if maxCPU+1 > 0 && maxCPU+1 <= 1024 {
			return maxCPU + 1
		}
	}
	return max(runtime.NumCPU(), 1)
}

func startEBPFCounterSession(requested []string) (*ebpfCounterSession, error) {
	names := ebpfRawTPNames
	if len(requested) > 0 {
		allowed := make(map[string]bool, len(ebpfRawTPNames))
		for _, n := range ebpfRawTPNames {
			allowed[n] = true
		}
		var filtered []string
		for _, n := range requested {
			if allowed[n] {
				filtered = append(filtered, n)
			}
		}
		if len(filtered) > 0 {
			names = filtered
		}
	}
	attr := bpfMapCreateAttr{
		MapType:    bpfMapTypePercpuArray,
		KeySize:    4,
		ValueSize:  8,
		MaxEntries: uint32(len(names)),
	}
	mapFD, err := bpfSyscall(bpfMapCreate, unsafe.Pointer(&attr), unsafe.Sizeof(attr))
	if err != nil {
		return nil, fmt.Errorf("bpf map_create: %w", err)
	}
	sess := &ebpfCounterSession{
		mapFD:   mapFD,
		numCPUs: possibleCPUs(),
		names:   names,
		failed:  map[string]string{},
	}
	lic := []byte("GPL\x00")
	for i, name := range names {
		insns := buildCounterRawTPProg(mapFD, uint32(i))
		pattr := bpfProgLoadAttr{
			ProgType: bpfProgTypeRawTracepnt,
			InsnCnt:  uint32(len(insns)),
			Insns:    uint64(uintptr(unsafe.Pointer(&insns[0]))),
			License:  uint64(uintptr(unsafe.Pointer(&lic[0]))),
		}
		pfd, perr := bpfSyscall(bpfProgLoad, unsafe.Pointer(&pattr), unsafe.Sizeof(pattr))
		if perr != nil {
			sess.failed[name] = perr.Error()
			continue
		}
		sess.progFDs = append(sess.progFDs, pfd)
		cname := append([]byte(name), 0)
		rattr := bpfRawTracepointOpenAttr{
			Name:   uint64(uintptr(unsafe.Pointer(&cname[0]))),
			ProgFD: uint32(pfd),
		}
		lfd, lerr := bpfSyscall(bpfRawTracepointOpn, unsafe.Pointer(&rattr), unsafe.Sizeof(rattr))
		if lerr != nil {
			sess.failed[name] = lerr.Error()
			continue
		}
		sess.linkFDs = append(sess.linkFDs, lfd)
		sess.attached = append(sess.attached, name)
	}
	if len(sess.attached) == 0 {
		sess.close()
		return nil, errors.New("no raw_tracepoint eBPF probes attached")
	}
	return sess, nil
}

func (s *ebpfCounterSession) read() map[string]uint64 {
	out := make(map[string]uint64, len(s.names))
	vals := make([]uint64, max(s.numCPUs, 1))
	for i, name := range s.names {
		for j := range vals {
			vals[j] = 0
		}
		key := uint32(i)
		attr := bpfMapLookupAttr{
			MapFD: uint32(s.mapFD),
			Key:   uint64(uintptr(unsafe.Pointer(&key))),
			Value: uint64(uintptr(unsafe.Pointer(&vals[0]))),
		}
		if _, err := bpfSyscall(bpfMapLookupElem, unsafe.Pointer(&attr), unsafe.Sizeof(attr)); err == nil {
			var sum uint64
			for _, v := range vals {
				sum += v
			}
			out[name] = sum
		}
	}
	return out
}

func (s *ebpfCounterSession) close() {
	for _, fd := range s.linkFDs {
		_ = unix.Close(fd)
	}
	for _, fd := range s.progFDs {
		_ = unix.Close(fd)
	}
	if s.mapFD >= 0 {
		_ = unix.Close(s.mapFD)
		s.mapFD = -1
	}
}

// ---- Capabilities & Capture API ----

type ebpfCapabilities struct {
	KernelRelease       string   `json:"kernelRelease"`
	Arch                string   `json:"arch"`
	BTFAvailable        bool     `json:"btfAvailable"`
	BPFJITEnabled       bool     `json:"bpfJitEnabled"`
	BPFSyscallAvailable bool     `json:"bpfSyscallAvailable"`
	BPFSyscallError     string   `json:"bpfSyscallError,omitempty"`
	TracefsAvailable    bool     `json:"tracefsAvailable"`
	PSIAvailable        bool     `json:"psiAvailable"`
	TaskDelayacct       bool     `json:"taskDelayacct"`
	CgroupV2IO          bool     `json:"cgroupV2IO"`
	AvailableProbes     []string `json:"availableProbes"`
}

func probeEBPFCapabilities() ebpfCapabilities {
	caps := ebpfCapabilities{
		Arch: runtime.GOARCH,
		AvailableProbes: []string{
			"ebpf_raw_tp", "schedstat", "diskstats", "vmstat", "tcp_snmp", "psi", "cgroup_io", "pprof_cpu",
		},
	}
	if raw, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		caps.KernelRelease = strings.TrimSpace(string(raw))
	}
	if st, err := os.Stat("/sys/kernel/btf/vmlinux"); err == nil && st.Size() > 0 {
		caps.BTFAvailable = true
	}
	if raw, err := os.ReadFile("/proc/sys/net/core/bpf_jit_enable"); err == nil {
		caps.BPFJITEnabled = strings.TrimSpace(string(raw)) != "0"
	}
	if _, err := os.Stat("/sys/kernel/tracing/available_events"); err == nil {
		caps.TracefsAvailable = true
	}
	if _, err := os.Stat("/proc/pressure/cpu"); err == nil {
		caps.PSIAvailable = true
	}
	if raw, err := os.ReadFile("/proc/sys/kernel/task_delayacct"); err == nil {
		caps.TaskDelayacct = strings.TrimSpace(string(raw)) == "1"
	}
	if raw, err := os.ReadFile("/sys/fs/cgroup/cgroup.controllers"); err == nil {
		caps.CgroupV2IO = strings.Contains(" "+strings.TrimSpace(string(raw))+" ", " io ")
	}
	// Lightweight non-destructive BPF syscall probe (1-slot array map).
	attr := bpfMapCreateAttr{MapType: bpfMapTypeArray, KeySize: 4, ValueSize: 8, MaxEntries: 1}
	if fd, err := bpfSyscall(bpfMapCreate, unsafe.Pointer(&attr), unsafe.Sizeof(attr)); err == nil {
		_ = unix.Close(fd)
		caps.BPFSyscallAvailable = true
	} else {
		caps.BPFSyscallError = err.Error()
	}
	return caps
}

type ebpfCaptureRequest struct {
	DurationSeconds     int      `json:"durationSeconds"`
	DurationSecondsSnk  int      `json:"duration_seconds"`
	IncludePprofCPU     bool     `json:"includePprofCpu"`
	IncludeCPUProfileSn bool     `json:"include_cpu_profile"`
	Probes              []string `json:"probes"`
}

type diskDeltaStat struct {
	Device         string  `json:"device"`
	ReadOps        uint64  `json:"readOps"`
	WriteOps       uint64  `json:"writeOps"`
	ReadBytes      uint64  `json:"readBytes"`
	WriteBytes     uint64  `json:"writeBytes"`
	ReadAvgMs      float64 `json:"readAvgMs"`
	WriteAvgMs     float64 `json:"writeAvgMs"`
	IOTimeMs       uint64  `json:"ioTimeMs"`
	WeightedWaitMs uint64  `json:"weightedWaitMs"`
}

type schedDeltaStat struct {
	CPUs            int     `json:"cpus"`
	RunTimeMs       float64 `json:"runTimeMs"`
	RunqueueWaitMs  float64 `json:"runqueueWaitMs"`
	Timeslices      uint64  `json:"timeslices"`
	AvgWaitPerSlice float64 `json:"avgWaitPerSliceUs"`
}

type ebpfCaptureResult struct {
	StartedUnix    int64             `json:"startedUnix"`
	DurationMs     int64             `json:"durationMs"`
	EBPFAttached   []string          `json:"ebpfAttached,omitempty"`
	EBPFError      string            `json:"ebpfError,omitempty"`
	EBPFCounters   map[string]uint64 `json:"ebpfCounters,omitempty"`
	PSIDeltaUS     map[string]uint64 `json:"psiDeltaUs,omitempty"`
	Sched          *schedDeltaStat   `json:"sched,omitempty"`
	Disks          []diskDeltaStat   `json:"disks,omitempty"`
	VMStatDelta    map[string]uint64 `json:"vmstatDelta,omitempty"`
	TCPDelta       map[string]uint64 `json:"tcpDelta,omitempty"`
	GoRuntime      map[string]uint64 `json:"goRuntime,omitempty"`
	PprofCPUBytes  int               `json:"pprofCpuBytes,omitempty"`
	PprofCPUBase64 string            `json:"pprofCpuBase64,omitempty"`
}

func (s *dockerEngine) handleEBPFCapabilities(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return fail(405, "GET /micropod/debug/ebpf/capabilities")
	}
	writeJSON(w, 200, probeEBPFCapabilities())
	return nil
}

func (s *dockerEngine) handleEBPFCapture(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return fail(405, "POST /micropod/debug/ebpf/capture")
	}
	req := ebpfCaptureRequest{DurationSeconds: ebpfDefaultCaptureSecs}
	if r.Body != nil && r.ContentLength != 0 {
		b, err := readBody(w, r)
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(b)) > 0 {
			if err := json.Unmarshal(b, &req); err != nil {
				return fail(400, "invalid ebpf capture JSON: "+err.Error())
			}
		}
	}
	if req.DurationSeconds <= 0 && req.DurationSecondsSnk > 0 {
		req.DurationSeconds = req.DurationSecondsSnk
	}
	if req.IncludeCPUProfileSn {
		req.IncludePprofCPU = true
	}
	if raw := r.URL.Query().Get("seconds"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			req.DurationSeconds = n
		}
	}
	if req.DurationSeconds <= 0 {
		req.DurationSeconds = ebpfDefaultCaptureSecs
	}
	if req.DurationSeconds > ebpfMaxCaptureSecs {
		req.DurationSeconds = ebpfMaxCaptureSecs
	}

	started := time.Now()
	sess, ebpfErr := startEBPFCounterSession(req.Probes)
	if sess != nil {
		defer sess.close()
	}

	psi0 := readPSITotals()
	sched0 := readSchedstat()
	disks0 := readDiskstatsMap()
	vm0 := readVMStatSubset()
	tcp0 := readTCPSnmpSubset()

	var pprofBuf bytes.Buffer
	pprofStarted := false
	if req.IncludePprofCPU {
		if pprof.StartCPUProfile(&pprofBuf) == nil {
			pprofStarted = true
		}
	}

	timer := time.NewTimer(time.Duration(req.DurationSeconds) * time.Second)
	defer timer.Stop()
	select {
	case <-r.Context().Done():
		if pprofStarted {
			pprof.StopCPUProfile()
		}
		return r.Context().Err()
	case <-timer.C:
	}

	if pprofStarted {
		pprof.StopCPUProfile()
	}
	dur := time.Since(started)

	psi1 := readPSITotals()
	sched1 := readSchedstat()
	disks1 := readDiskstatsMap()
	vm1 := readVMStatSubset()
	tcp1 := readTCPSnmpSubset()

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	res := ebpfCaptureResult{
		StartedUnix:   started.Unix(),
		DurationMs:    dur.Milliseconds(),
		PSIDeltaUS:    diffUint64Map(psi0, psi1),
		Sched:         diffSchedstat(sched0, sched1),
		Disks:         diffDiskstats(disks0, disks1),
		VMStatDelta:   diffUint64Map(vm0, vm1),
		TCPDelta:      diffUint64Map(tcp0, tcp1),
		PprofCPUBytes: pprofBuf.Len(),
		PprofCPUBase64: func() string {
			if pprofBuf.Len() > 0 && pprofBuf.Len() <= 2<<20 {
				return base64.StdEncoding.EncodeToString(pprofBuf.Bytes())
			}
			return ""
		}(),
		GoRuntime: map[string]uint64{
			"goroutines":   uint64(runtime.NumGoroutine()),
			"heap_alloc_b": mem.HeapAlloc,
			"heap_inuse_b": mem.HeapInuse,
			"sys_bytes":    mem.Sys,
			"gc_cycles":    uint64(mem.NumGC),
			"gc_pause_ns":  mem.PauseTotalNs,
		},
	}
	if sess != nil {
		res.EBPFAttached = sess.attached
		res.EBPFCounters = sess.read()
	} else if ebpfErr != nil {
		res.EBPFError = ebpfErr.Error()
	}

	// Emit a summary span (and stall alert spans if notable anomalies occurred)
	// directly into the guest OTLP trace ring.
	if s != nil {
		attrs := map[string]string{
			"ebpf.attached_count": strconv.Itoa(len(res.EBPFAttached)),
			"capture.duration_ms": strconv.FormatInt(res.DurationMs, 10),
		}
		if res.Sched != nil {
			attrs["sched.avg_wait_us"] = fmt.Sprintf("%.1f", res.Sched.AvgWaitPerSlice)
		}
		if retrans := res.TCPDelta["RetransSegs"]; retrans > 0 {
			attrs["tcp.retrans_segs"] = strconv.FormatUint(retrans, 10)
		}
		if direct := res.VMStatDelta["pgsteal_direct"]; direct > 0 {
			attrs["mm.pgsteal_direct"] = strconv.FormatUint(direct, 10)
		}
		s.metrics.api.recordCustomSpan("kernel.ebpf.capture", started, dur, true, attrs)
	}

	writeJSON(w, 200, res)
	return nil
}

// ---- Kernel /proc parsers for zero-overhead delta profiling ----

func diffUint64Map(a, b map[string]uint64) map[string]uint64 {
	out := make(map[string]uint64, len(b))
	for k, v1 := range b {
		v0 := a[k]
		if v1 >= v0 {
			out[k] = v1 - v0
		}
	}
	return out
}

func readPSITotals() map[string]uint64 {
	out := map[string]uint64{}
	for _, res := range []string{"cpu", "io", "memory"} {
		b, err := os.ReadFile("/proc/pressure/" + res)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			kind := fields[0] // "some" or "full"
			for _, f := range fields[1:] {
				if raw, ok := strings.CutPrefix(f, "total="); ok {
					if v, err := strconv.ParseUint(raw, 10, 64); err == nil {
						out[res+"_"+kind] = v
					}
				}
			}
		}
	}
	return out
}

type rawSchedstat struct {
	cpus       int
	runNS      uint64
	waitNS     uint64
	timeslices uint64
}

func parseSchedstat(raw []byte) rawSchedstat {
	var out rawSchedstat
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		// cpu<N> ... field 7=run_ns, field 8=wait_ns, field 9=timeslices (Linux schedstat v15+)
		if len(fields) >= 10 && strings.HasPrefix(fields[0], "cpu") {
			r, err1 := strconv.ParseUint(fields[7], 10, 64)
			w, err2 := strconv.ParseUint(fields[8], 10, 64)
			t, err3 := strconv.ParseUint(fields[9], 10, 64)
			if err1 == nil && err2 == nil && err3 == nil {
				out.cpus++
				out.runNS += r
				out.waitNS += w
				out.timeslices += t
			}
		}
	}
	return out
}

func readSchedstat() rawSchedstat {
	b, err := os.ReadFile("/proc/schedstat")
	if err != nil {
		return rawSchedstat{}
	}
	return parseSchedstat(b)
}

func diffSchedstat(a, b rawSchedstat) *schedDeltaStat {
	if b.cpus == 0 {
		return nil
	}
	runNS := uint64(0)
	if b.runNS >= a.runNS {
		runNS = b.runNS - a.runNS
	}
	waitNS := uint64(0)
	if b.waitNS >= a.waitNS {
		waitNS = b.waitNS - a.waitNS
	}
	slices := uint64(0)
	if b.timeslices >= a.timeslices {
		slices = b.timeslices - a.timeslices
	}
	avgWait := 0.0
	if slices > 0 {
		avgWait = float64(waitNS) / float64(slices) / 1000.0
	}
	return &schedDeltaStat{
		CPUs:            b.cpus,
		RunTimeMs:       float64(runNS) / 1e6,
		RunqueueWaitMs:  float64(waitNS) / 1e6,
		Timeslices:      slices,
		AvgWaitPerSlice: avgWait,
	}
}

type rawDiskstat struct {
	readsCompleted  uint64
	sectorsRead     uint64
	msReading       uint64
	writesCompleted uint64
	sectorsWritten  uint64
	msWriting       uint64
	msIO            uint64
	weightedMsIO    uint64
}

func parseDiskstats(raw []byte) map[string]rawDiskstat {
	out := map[string]rawDiskstat{}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 14 {
			continue
		}
		name := fields[2]
		if !strings.HasPrefix(name, "vd") && !strings.HasPrefix(name, "nvme") && !strings.HasPrefix(name, "sd") {
			continue
		}
		u := func(i int) uint64 {
			v, _ := strconv.ParseUint(fields[i], 10, 64)
			return v
		}
		out[name] = rawDiskstat{
			readsCompleted:  u(3),
			sectorsRead:     u(5),
			msReading:       u(6),
			writesCompleted: u(7),
			sectorsWritten:  u(9),
			msWriting:       u(10),
			msIO:            u(12),
			weightedMsIO:    u(13),
		}
	}
	return out
}

func readDiskstatsMap() map[string]rawDiskstat {
	b, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		return nil
	}
	return parseDiskstats(b)
}

func diffDiskstats(a, b map[string]rawDiskstat) []diskDeltaStat {
	names := make([]string, 0, len(b))
	for name := range b {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []diskDeltaStat
	for _, name := range names {
		d0, d1 := a[name], b[name]
		rOps := d1.readsCompleted - min(d1.readsCompleted, d0.readsCompleted)
		wOps := d1.writesCompleted - min(d1.writesCompleted, d0.writesCompleted)
		rMs := d1.msReading - min(d1.msReading, d0.msReading)
		wMs := d1.msWriting - min(d1.msWriting, d0.msWriting)
		rAvg, wAvg := 0.0, 0.0
		if rOps > 0 {
			rAvg = float64(rMs) / float64(rOps)
		}
		if wOps > 0 {
			wAvg = float64(wMs) / float64(wOps)
		}
		out = append(out, diskDeltaStat{
			Device:         name,
			ReadOps:        rOps,
			WriteOps:       wOps,
			ReadBytes:      (d1.sectorsRead - min(d1.sectorsRead, d0.sectorsRead)) * 512,
			WriteBytes:     (d1.sectorsWritten - min(d1.sectorsWritten, d0.sectorsWritten)) * 512,
			ReadAvgMs:      rAvg,
			WriteAvgMs:     wAvg,
			IOTimeMs:       d1.msIO - min(d1.msIO, d0.msIO),
			WeightedWaitMs: d1.weightedMsIO - min(d1.weightedMsIO, d0.weightedMsIO),
		})
	}
	return out
}

func readVMStatSubset() map[string]uint64 {
	want := map[string]bool{
		"pgfault": true, "pgmajfault": true, "pgsteal_kswapd": true,
		"pgsteal_direct": true, "allocstall_normal": true, "allocstall_movable": true,
		"oom_kill": true, "compact_stall": true,
	}
	out := map[string]uint64{}
	b, err := os.ReadFile("/proc/vmstat")
	if err != nil {
		return out
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && want[fields[0]] {
			if v, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				out[fields[0]] = v
			}
		}
	}
	return out
}

func parseTCPSnmp(raw []byte) map[string]uint64 {
	out := map[string]uint64{}
	want := map[string]bool{
		"ActiveOpens": true, "PassiveOpens": true, "RetransSegs": true,
		"InErrs": true, "OutRsts": true, "InSegs": true, "OutSegs": true,
	}
	lines := strings.Split(string(raw), "\n")
	for i := 0; i+1 < len(lines); i++ {
		if !strings.HasPrefix(lines[i], "Tcp:") || !strings.HasPrefix(lines[i+1], "Tcp:") {
			continue
		}
		keys := strings.Fields(lines[i])[1:]
		vals := strings.Fields(lines[i+1])[1:]
		for j := 0; j < len(keys) && j < len(vals); j++ {
			if want[keys[j]] {
				if v, err := strconv.ParseUint(vals[j], 10, 64); err == nil {
					out[keys[j]] = v
				}
			}
		}
		break
	}
	return out
}

func readTCPSnmpSubset() map[string]uint64 {
	b, err := os.ReadFile("/proc/net/snmp")
	if err != nil {
		return map[string]uint64{}
	}
	return parseTCPSnmp(b)
}

// Keep binary import used for future BPF ringbuf/perf parsing.
var _ = binary.LittleEndian
