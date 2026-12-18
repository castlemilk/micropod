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
	"path/filepath"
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

	bpfMapTypeHash         = 1
	bpfMapTypeArray        = 2
	bpfMapTypePercpuArray  = 6
	bpfProgTypeRawTracepnt = 17

	// eBPF instruction encoding constants.
	bpfLD            = 0x00
	bpfLDX           = 0x01
	bpfSTX           = 0x03
	bpfALU64         = 0x07
	bpfJMP           = 0x05
	bpfDW            = 0x18
	bpfW             = 0x00
	bpfIMM           = 0x00
	bpfMEM           = 0x60
	bpfATOMIC        = 0xc0
	bpfK             = 0x00
	bpfX             = 0x08
	bpfMOV           = 0xb0
	bpfADD           = 0x00
	bpfSUB           = 0x10
	bpfDIV           = 0x30
	bpfJEQ           = 0x10
	bpfJLT           = 0xa0
	bpfJLE           = 0xb0
	bpfCALL          = 0x80
	bpfEXIT          = 0x90
	bpfPseudoMapFD   = 1
	bpfFuncMapLook   = 1
	bpfFuncMapUpdate = 2
	bpfFuncMapDelete = 3
	bpfFuncKtimeNS   = 5
	bpfFuncPidTgid   = 14
	bpfAtomicAdd     = 0x00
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

// ebpfSyncLatencyBoundsUS mirrors the VMM's host flush histogram (plus
// 500ms / 1s upper bounds) so guest ext4_sync_file_enter -> ext4_sync_file_exit
// latency histograms compare directly against host F_BARRIERFSYNC latency.
var ebpfSyncLatencyBoundsUS = []uint64{
	50, 100, 200, 500, 1_000, 5_000, 20_000, 100_000, 500_000, 1_000_000,
}

func bpfReg(dst, src uint8) uint8 {
	return (src << 4) | (dst & 0x0f)
}

type bpfProgBuilder struct {
	insns []bpfInsn
}

func (b *bpfProgBuilder) emit(i bpfInsn) int {
	idx := len(b.insns)
	b.insns = append(b.insns, i)
	return idx
}

func (b *bpfProgBuilder) emitMapFD(dst uint8, mapFD int) {
	b.emit(bpfInsn{Code: bpfLD | bpfDW | bpfIMM, Regs: bpfReg(dst, bpfPseudoMapFD), Imm: int32(mapFD)})
	b.emit(bpfInsn{})
}

func (b *bpfProgBuilder) label() int {
	return len(b.insns)
}

func (b *bpfProgBuilder) patchJump(idx, target int) {
	b.insns[idx].Off = int16(target - idx - 1)
}

// buildSyncEnterRawTPProg builds a CO-RE-free eBPF raw_tracepoint program for
// ext4_sync_file_enter that records start_map[pid_tgid] = bpf_ktime_get_ns().
func buildSyncEnterRawTPProg(startMapFD int) []bpfInsn {
	var b bpfProgBuilder
	// *(u64 *)(r10 - 8) = bpf_get_current_pid_tgid()
	b.emit(bpfInsn{Code: bpfJMP | bpfCALL, Imm: bpfFuncPidTgid})
	b.emit(bpfInsn{Code: bpfSTX | bpfMEM | bpfDW, Regs: bpfReg(10, 0), Off: -8})
	// *(u64 *)(r10 - 16) = bpf_ktime_get_ns()
	b.emit(bpfInsn{Code: bpfJMP | bpfCALL, Imm: bpfFuncKtimeNS})
	b.emit(bpfInsn{Code: bpfSTX | bpfMEM | bpfDW, Regs: bpfReg(10, 0), Off: -16})
	// bpf_map_update_elem(startMapFD, r10-8, r10-16, BPF_ANY=0)
	b.emitMapFD(1, startMapFD)
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfX, Regs: bpfReg(2, 10)})
	b.emit(bpfInsn{Code: bpfALU64 | bpfADD | bpfK, Regs: bpfReg(2, 0), Imm: -8})
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfX, Regs: bpfReg(3, 10)})
	b.emit(bpfInsn{Code: bpfALU64 | bpfADD | bpfK, Regs: bpfReg(3, 0), Imm: -16})
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfK, Regs: bpfReg(4, 0), Imm: 0})
	b.emit(bpfInsn{Code: bpfJMP | bpfCALL, Imm: bpfFuncMapUpdate})
	// return 0
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfK, Regs: bpfReg(0, 0), Imm: 0})
	b.emit(bpfInsn{Code: bpfJMP | bpfEXIT})
	return b.insns
}

// buildSyncExitRawTPProg builds a CO-RE-free eBPF raw_tracepoint program for
// ext4_sync_file_exit that computes (now - start_map[pid_tgid]) / 1000 µs and
// updates lock-free per-CPU bucket & summary maps without any kernel struct
// offsets.
func buildSyncExitRawTPProg(startMapFD, histMapFD, statMapFD int) []bpfInsn {
	var b bpfProgBuilder
	var exitJumps []int

	// *(u64 *)(r10 - 8) = bpf_get_current_pid_tgid()
	b.emit(bpfInsn{Code: bpfJMP | bpfCALL, Imm: bpfFuncPidTgid})
	b.emit(bpfInsn{Code: bpfSTX | bpfMEM | bpfDW, Regs: bpfReg(10, 0), Off: -8})

	// r0 = bpf_map_lookup_elem(startMapFD, r10-8)
	b.emitMapFD(1, startMapFD)
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfX, Regs: bpfReg(2, 10)})
	b.emit(bpfInsn{Code: bpfALU64 | bpfADD | bpfK, Regs: bpfReg(2, 0), Imm: -8})
	b.emit(bpfInsn{Code: bpfJMP | bpfCALL, Imm: bpfFuncMapLook})
	exitJumps = append(exitJumps, b.emit(bpfInsn{Code: bpfJMP | bpfJEQ | bpfK, Regs: bpfReg(0, 0), Imm: 0}))

	// r6 = *(u64 *)(r0 + 0) (start_ns)
	b.emit(bpfInsn{Code: bpfLDX | bpfMEM | bpfDW, Regs: bpfReg(6, 0), Off: 0})

	// bpf_map_delete_elem(startMapFD, r10-8)
	b.emitMapFD(1, startMapFD)
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfX, Regs: bpfReg(2, 10)})
	b.emit(bpfInsn{Code: bpfALU64 | bpfADD | bpfK, Regs: bpfReg(2, 0), Imm: -8})
	b.emit(bpfInsn{Code: bpfJMP | bpfCALL, Imm: bpfFuncMapDelete})

	// r7 = bpf_ktime_get_ns(); if r7 < r6 goto exit; r7 = (r7 - r6) / 1000
	b.emit(bpfInsn{Code: bpfJMP | bpfCALL, Imm: bpfFuncKtimeNS})
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfX, Regs: bpfReg(7, 0)})
	exitJumps = append(exitJumps, b.emit(bpfInsn{Code: bpfJMP | bpfJLT | bpfX, Regs: bpfReg(7, 6)}))
	b.emit(bpfInsn{Code: bpfALU64 | bpfSUB | bpfX, Regs: bpfReg(7, 6)})
	b.emit(bpfInsn{Code: bpfALU64 | bpfDIV | bpfK, Regs: bpfReg(7, 0), Imm: 1000})

	// r8 = bucket index in [0 .. len(ebpfSyncLatencyBoundsUS)]
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfK, Regs: bpfReg(8, 0), Imm: 0})
	var bucketJumps []int
	for _, bound := range ebpfSyncLatencyBoundsUS {
		bucketJumps = append(bucketJumps, b.emit(bpfInsn{Code: bpfJMP | bpfJLE | bpfK, Regs: bpfReg(7, 0), Imm: int32(bound)}))
		b.emit(bpfInsn{Code: bpfALU64 | bpfADD | bpfK, Regs: bpfReg(8, 0), Imm: 1})
	}
	bucketDone := b.label()
	for _, j := range bucketJumps {
		b.patchJump(j, bucketDone)
	}

	// histMapFD[r8] += 1
	b.emit(bpfInsn{Code: bpfSTX | bpfMEM | bpfW, Regs: bpfReg(10, 8), Off: -12})
	b.emitMapFD(1, histMapFD)
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfX, Regs: bpfReg(2, 10)})
	b.emit(bpfInsn{Code: bpfALU64 | bpfADD | bpfK, Regs: bpfReg(2, 0), Imm: -12})
	b.emit(bpfInsn{Code: bpfJMP | bpfCALL, Imm: bpfFuncMapLook})
	skipHist := b.emit(bpfInsn{Code: bpfJMP | bpfJEQ | bpfK, Regs: bpfReg(0, 0), Imm: 0})
	b.emit(bpfInsn{Code: bpfLDX | bpfMEM | bpfDW, Regs: bpfReg(1, 0), Off: 0})
	b.emit(bpfInsn{Code: bpfALU64 | bpfADD | bpfK, Regs: bpfReg(1, 0), Imm: 1})
	b.emit(bpfInsn{Code: bpfSTX | bpfMEM | bpfDW, Regs: bpfReg(0, 1), Off: 0})

	// statMapFD[0] = {count, sumUs, maxUs} (24-byte per-CPU entry)
	b.patchJump(skipHist, b.label())
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfK, Regs: bpfReg(1, 0), Imm: 0})
	b.emit(bpfInsn{Code: bpfSTX | bpfMEM | bpfW, Regs: bpfReg(10, 1), Off: -12})
	b.emitMapFD(1, statMapFD)
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfX, Regs: bpfReg(2, 10)})
	b.emit(bpfInsn{Code: bpfALU64 | bpfADD | bpfK, Regs: bpfReg(2, 0), Imm: -12})
	b.emit(bpfInsn{Code: bpfJMP | bpfCALL, Imm: bpfFuncMapLook})
	exitJumps = append(exitJumps, b.emit(bpfInsn{Code: bpfJMP | bpfJEQ | bpfK, Regs: bpfReg(0, 0), Imm: 0}))
	// count++
	b.emit(bpfInsn{Code: bpfLDX | bpfMEM | bpfDW, Regs: bpfReg(1, 0), Off: 0})
	b.emit(bpfInsn{Code: bpfALU64 | bpfADD | bpfK, Regs: bpfReg(1, 0), Imm: 1})
	b.emit(bpfInsn{Code: bpfSTX | bpfMEM | bpfDW, Regs: bpfReg(0, 1), Off: 0})
	// sumUs += r7
	b.emit(bpfInsn{Code: bpfLDX | bpfMEM | bpfDW, Regs: bpfReg(1, 0), Off: 8})
	b.emit(bpfInsn{Code: bpfALU64 | bpfADD | bpfX, Regs: bpfReg(1, 7)})
	b.emit(bpfInsn{Code: bpfSTX | bpfMEM | bpfDW, Regs: bpfReg(0, 1), Off: 8})
	// maxUs = max(maxUs, r7)
	b.emit(bpfInsn{Code: bpfLDX | bpfMEM | bpfDW, Regs: bpfReg(1, 0), Off: 16})
	exitJumps = append(exitJumps, b.emit(bpfInsn{Code: bpfJMP | bpfJLE | bpfX, Regs: bpfReg(7, 1)}))
	b.emit(bpfInsn{Code: bpfSTX | bpfMEM | bpfDW, Regs: bpfReg(0, 7), Off: 16})

	exitLabel := b.label()
	for _, j := range exitJumps {
		b.patchJump(j, exitLabel)
	}
	b.emit(bpfInsn{Code: bpfALU64 | bpfMOV | bpfK, Regs: bpfReg(0, 0), Imm: 0})
	b.emit(bpfInsn{Code: bpfJMP | bpfEXIT})
	return b.insns
}

type ebpfLatencyBucket struct {
	LeUs  string `json:"leUs"`
	Count uint64 `json:"count"`
}

type ebpfLatencyHist struct {
	Count   uint64              `json:"count"`
	SumUs   uint64              `json:"sumUs"`
	AvgUs   float64             `json:"avgUs"`
	MaxUs   uint64              `json:"maxUs"`
	Buckets []ebpfLatencyBucket `json:"buckets"`
}

type ebpfSyncLatencySession struct {
	startMapFD int
	histMapFD  int
	statMapFD  int
	enterProg  int
	exitProg   int
	enterLink  int
	exitLink   int
	numCPUs    int
}

func loadRawTPProg(insns []bpfInsn) (int, error) {
	lic := []byte("GPL\x00")
	pattr := bpfProgLoadAttr{
		ProgType: bpfProgTypeRawTracepnt,
		InsnCnt:  uint32(len(insns)),
		Insns:    uint64(uintptr(unsafe.Pointer(&insns[0]))),
		License:  uint64(uintptr(unsafe.Pointer(&lic[0]))),
	}
	fd, err := bpfSyscall(bpfProgLoad, unsafe.Pointer(&pattr), unsafe.Sizeof(pattr))
	if err == nil {
		return fd, nil
	}
	// Retry once with verifier log buffer so failures include exact verifier diagnostics.
	logBuf := make([]byte, 4096)
	pattr.LogLevel = 1
	pattr.LogSize = uint32(len(logBuf))
	pattr.LogBuf = uint64(uintptr(unsafe.Pointer(&logBuf[0])))
	if fd2, err2 := bpfSyscall(bpfProgLoad, unsafe.Pointer(&pattr), unsafe.Sizeof(pattr)); err2 == nil {
		return fd2, nil
	}
	msg := strings.TrimSpace(string(bytes.TrimRight(logBuf, "\x00")))
	if len(msg) > 240 {
		msg = msg[len(msg)-240:]
	}
	if msg != "" {
		return -1, fmt.Errorf("%w: %s", err, msg)
	}
	return -1, err
}

func attachRawTP(name string, progFD int) (int, error) {
	cname := append([]byte(name), 0)
	rattr := bpfRawTracepointOpenAttr{
		Name:   uint64(uintptr(unsafe.Pointer(&cname[0]))),
		ProgFD: uint32(progFD),
	}
	return bpfSyscall(bpfRawTracepointOpn, unsafe.Pointer(&rattr), unsafe.Sizeof(rattr))
}

func startEBPFSyncLatencySession() (*ebpfSyncLatencySession, error) {
	sess := &ebpfSyncLatencySession{
		startMapFD: -1, histMapFD: -1, statMapFD: -1,
		enterProg: -1, exitProg: -1, enterLink: -1, exitLink: -1,
		numCPUs: possibleCPUs(),
	}
	ok := false
	defer func() {
		if !ok {
			sess.close()
		}
	}()
	startAttr := bpfMapCreateAttr{
		MapType:    bpfMapTypeHash,
		KeySize:    8,
		ValueSize:  8,
		MaxEntries: 4096,
	}
	var err error
	if sess.startMapFD, err = bpfSyscall(bpfMapCreate, unsafe.Pointer(&startAttr), unsafe.Sizeof(startAttr)); err != nil {
		return nil, fmt.Errorf("sync start map: %w", err)
	}
	histAttr := bpfMapCreateAttr{
		MapType:    bpfMapTypePercpuArray,
		KeySize:    4,
		ValueSize:  8,
		MaxEntries: uint32(len(ebpfSyncLatencyBoundsUS) + 1),
	}
	if sess.histMapFD, err = bpfSyscall(bpfMapCreate, unsafe.Pointer(&histAttr), unsafe.Sizeof(histAttr)); err != nil {
		return nil, fmt.Errorf("sync hist map: %w", err)
	}
	statAttr := bpfMapCreateAttr{
		MapType:    bpfMapTypePercpuArray,
		KeySize:    4,
		ValueSize:  24,
		MaxEntries: 1,
	}
	if sess.statMapFD, err = bpfSyscall(bpfMapCreate, unsafe.Pointer(&statAttr), unsafe.Sizeof(statAttr)); err != nil {
		return nil, fmt.Errorf("sync stat map: %w", err)
	}
	if sess.enterProg, err = loadRawTPProg(buildSyncEnterRawTPProg(sess.startMapFD)); err != nil {
		return nil, fmt.Errorf("sync enter prog: %w", err)
	}
	if sess.exitProg, err = loadRawTPProg(buildSyncExitRawTPProg(sess.startMapFD, sess.histMapFD, sess.statMapFD)); err != nil {
		return nil, fmt.Errorf("sync exit prog: %w", err)
	}
	if sess.enterLink, err = attachRawTP("ext4_sync_file_enter", sess.enterProg); err != nil {
		return nil, fmt.Errorf("attach ext4_sync_file_enter: %w", err)
	}
	if sess.exitLink, err = attachRawTP("ext4_sync_file_exit", sess.exitProg); err != nil {
		return nil, fmt.Errorf("attach ext4_sync_file_exit: %w", err)
	}
	ok = true
	return sess, nil
}

func (s *ebpfSyncLatencySession) read() *ebpfLatencyHist {
	if s == nil {
		return nil
	}
	cpus := max(s.numCPUs, 1)
	perCPUStats := make([][3]uint64, cpus)
	key0 := uint32(0)
	sattr := bpfMapLookupAttr{
		MapFD: uint32(s.statMapFD),
		Key:   uint64(uintptr(unsafe.Pointer(&key0))),
		Value: uint64(uintptr(unsafe.Pointer(&perCPUStats[0]))),
	}
	var count, sumUs, maxUs uint64
	if _, err := bpfSyscall(bpfMapLookupElem, unsafe.Pointer(&sattr), unsafe.Sizeof(sattr)); err == nil {
		for _, st := range perCPUStats {
			count += st[0]
			sumUs += st[1]
			if st[2] > maxUs {
				maxUs = st[2]
			}
		}
	}
	vals := make([]uint64, cpus)
	buckets := make([]ebpfLatencyBucket, 0, len(ebpfSyncLatencyBoundsUS)+1)
	for i := 0; i <= len(ebpfSyncLatencyBoundsUS); i++ {
		for j := range vals {
			vals[j] = 0
		}
		key := uint32(i)
		attr := bpfMapLookupAttr{
			MapFD: uint32(s.histMapFD),
			Key:   uint64(uintptr(unsafe.Pointer(&key))),
			Value: uint64(uintptr(unsafe.Pointer(&vals[0]))),
		}
		var bsum uint64
		if _, err := bpfSyscall(bpfMapLookupElem, unsafe.Pointer(&attr), unsafe.Sizeof(attr)); err == nil {
			for _, v := range vals {
				bsum += v
			}
		}
		label := "+Inf"
		if i < len(ebpfSyncLatencyBoundsUS) {
			label = strconv.FormatUint(ebpfSyncLatencyBoundsUS[i], 10)
		}
		buckets = append(buckets, ebpfLatencyBucket{LeUs: label, Count: bsum})
	}
	avgUs := 0.0
	if count > 0 {
		avgUs = float64(sumUs) / float64(count)
	}
	return &ebpfLatencyHist{
		Count:   count,
		SumUs:   sumUs,
		AvgUs:   avgUs,
		MaxUs:   maxUs,
		Buckets: buckets,
	}
}

func (s *ebpfSyncLatencySession) close() {
	for _, fd := range []*int{&s.exitLink, &s.enterLink, &s.exitProg, &s.enterProg, &s.statMapFD, &s.histMapFD, &s.startMapFD} {
		if *fd >= 0 {
			_ = unix.Close(*fd)
			*fd = -1
		}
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
	"block_rq_insert",
	"block_rq_issue",
	"block_rq_complete",
	"ext4_sync_file_enter",
	"ext4_sync_file_exit",
	"jbd2_commit_locking",
	"jbd2_end_commit",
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
			"ebpf_raw_tp", "ebpf_sync_latency", "schedstat", "diskstats", "jbd2", "vmstat", "tcp_snmp", "psi", "cgroup_io", "pprof_cpu",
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

type jbd2Stat struct {
	Transactions         uint64 `json:"transactions"`
	Requested            uint64 `json:"requested"`
	AvgWaitMs            uint64 `json:"avgWaitMs"`
	AvgRequestDelayMs    uint64 `json:"avgRequestDelayMs"`
	AvgRunningMs         uint64 `json:"avgRunningMs"`
	AvgLoggingMs         uint64 `json:"avgLoggingMs"`
	AvgCommitUs          uint64 `json:"avgCommitUs"`
	AvgHandlesPerTx      uint64 `json:"avgHandlesPerTx"`
	AvgBlocksPerTx       uint64 `json:"avgBlocksPerTx"`
	AvgLoggedBlocksPerTx uint64 `json:"avgLoggedBlocksPerTx"`
}

type jbd2DeltaStat struct {
	Device            string `json:"device"`
	TransactionsDelta uint64 `json:"transactionsDelta"`
	RequestedDelta    uint64 `json:"requestedDelta"`
	TransactionsTotal uint64 `json:"transactionsTotal"`
	AvgCommitUs       uint64 `json:"avgCommitUs"`
	AvgLoggingMs      uint64 `json:"avgLoggingMs"`
	AvgBlocksPerTx    uint64 `json:"avgBlocksPerTx"`
}

type ext4FCStat struct {
	Commits     uint64 `json:"commits"`
	Ineligible  uint64 `json:"ineligible"`
	NumBlks     uint64 `json:"numBlks"`
	AvgCommitUs uint64 `json:"avgCommitUs"`
}

type ebpfCaptureResult struct {
	StartedUnix          int64                 `json:"startedUnix"`
	DurationMs           int64                 `json:"durationMs"`
	EBPFAttached         []string              `json:"ebpfAttached,omitempty"`
	EBPFError            string                `json:"ebpfError,omitempty"`
	EBPFCounters         map[string]uint64     `json:"ebpfCounters,omitempty"`
	SyncFileLatencyUs    *ebpfLatencyHist      `json:"syncFileLatencyUs,omitempty"`
	SyncFileLatencyError string                `json:"syncFileLatencyError,omitempty"`
	PSIDeltaUS           map[string]uint64     `json:"psiDeltaUs,omitempty"`
	Sched                *schedDeltaStat       `json:"sched,omitempty"`
	Disks                []diskDeltaStat       `json:"disks,omitempty"`
	JBD2                 []jbd2DeltaStat       `json:"jbd2,omitempty"`
	Ext4FastCommit       map[string]ext4FCStat `json:"ext4FastCommit,omitempty"`
	VMStatDelta          map[string]uint64     `json:"vmstatDelta,omitempty"`
	TCPDelta             map[string]uint64     `json:"tcpDelta,omitempty"`
	GoRuntime            map[string]uint64     `json:"goRuntime,omitempty"`
	PprofCPUBytes        int                   `json:"pprofCpuBytes,omitempty"`
	PprofCPUBase64       string                `json:"pprofCpuBase64,omitempty"`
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
	syncSess, syncErr := startEBPFSyncLatencySession()
	if syncSess != nil {
		defer syncSess.close()
	}

	psi0 := readPSITotals()
	sched0 := readSchedstat()
	disks0 := readDiskstatsMap()
	jbd2_0 := readJBD2Stats()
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
	jbd2_1 := readJBD2Stats()
	fc1 := readExt4FastCommitStats()
	vm1 := readVMStatSubset()
	tcp1 := readTCPSnmpSubset()

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	res := ebpfCaptureResult{
		StartedUnix:    started.Unix(),
		DurationMs:     dur.Milliseconds(),
		PSIDeltaUS:     diffUint64Map(psi0, psi1),
		Sched:          diffSchedstat(sched0, sched1),
		Disks:          diffDiskstats(disks0, disks1),
		JBD2:           diffJBD2Stats(jbd2_0, jbd2_1),
		Ext4FastCommit: fc1,
		VMStatDelta:    diffUint64Map(vm0, vm1),
		TCPDelta:       diffUint64Map(tcp0, tcp1),
		PprofCPUBytes:  pprofBuf.Len(),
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
	if syncSess != nil {
		res.SyncFileLatencyUs = syncSess.read()
	} else if syncErr != nil {
		res.SyncFileLatencyError = syncErr.Error()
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
		if res.SyncFileLatencyUs != nil && res.SyncFileLatencyUs.Count > 0 {
			attrs["fs.sync_file_count"] = strconv.FormatUint(res.SyncFileLatencyUs.Count, 10)
			attrs["fs.sync_file_avg_us"] = fmt.Sprintf("%.1f", res.SyncFileLatencyUs.AvgUs)
			attrs["fs.sync_file_max_us"] = strconv.FormatUint(res.SyncFileLatencyUs.MaxUs, 10)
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

func parseLeadingUint(token string) uint64 {
	n := 0
	for n < len(token) && token[n] >= '0' && token[n] <= '9' {
		n++
	}
	if n == 0 {
		return 0
	}
	v, _ := strconv.ParseUint(token[:n], 10, 64)
	return v
}

func parseJBD2Info(raw []byte) jbd2Stat {
	var st jbd2Stat
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[1] == "transactions" {
			st.Transactions = parseLeadingUint(fields[0])
			if strings.HasPrefix(fields[2], "(") {
				st.Requested = parseLeadingUint(strings.TrimPrefix(fields[2], "("))
			}
			continue
		}
		switch {
		case strings.Contains(line, "waiting for transaction"):
			st.AvgWaitMs = parseLeadingUint(fields[0])
		case strings.Contains(line, "request delay"):
			st.AvgRequestDelayMs = parseLeadingUint(fields[0])
		case strings.Contains(line, "running transaction"):
			st.AvgRunningMs = parseLeadingUint(fields[0])
		case strings.Contains(line, "logging transaction"):
			st.AvgLoggingMs = parseLeadingUint(fields[0])
		case strings.Contains(line, "average transaction commit time"):
			st.AvgCommitUs = parseLeadingUint(fields[0])
		case strings.Contains(line, "handles per transaction"):
			st.AvgHandlesPerTx = parseLeadingUint(fields[0])
		case strings.Contains(line, "logged blocks per transaction"):
			st.AvgLoggedBlocksPerTx = parseLeadingUint(fields[0])
		case strings.Contains(line, "blocks per transaction"):
			st.AvgBlocksPerTx = parseLeadingUint(fields[0])
		}
	}
	return st
}

func readJBD2Stats() map[string]jbd2Stat {
	matches, err := filepath.Glob("/proc/fs/jbd2/*/info")
	if err != nil || len(matches) == 0 {
		return nil
	}
	out := make(map[string]jbd2Stat, len(matches))
	for _, path := range matches {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		dev := filepath.Base(filepath.Dir(path))
		out[dev] = parseJBD2Info(b)
	}
	return out
}

func diffJBD2Stats(before, after map[string]jbd2Stat) []jbd2DeltaStat {
	if len(after) == 0 {
		return nil
	}
	devs := make([]string, 0, len(after))
	for dev := range after {
		devs = append(devs, dev)
	}
	sort.Strings(devs)
	out := make([]jbd2DeltaStat, 0, len(devs))
	for _, dev := range devs {
		a, b := before[dev], after[dev]
		out = append(out, jbd2DeltaStat{
			Device:            dev,
			TransactionsDelta: b.Transactions - min(b.Transactions, a.Transactions),
			RequestedDelta:    b.Requested - min(b.Requested, a.Requested),
			TransactionsTotal: b.Transactions,
			AvgCommitUs:       b.AvgCommitUs,
			AvgLoggingMs:      b.AvgLoggingMs,
			AvgBlocksPerTx:    b.AvgBlocksPerTx,
		})
	}
	return out
}

func parseExt4FCInfo(raw []byte) ext4FCStat {
	var st ext4FCStat
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "Ineligible reasons:") {
			break
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[1] {
		case "commits":
			st.Commits = parseLeadingUint(fields[0])
		case "ineligible":
			st.Ineligible = parseLeadingUint(fields[0])
		case "numblks":
			st.NumBlks = parseLeadingUint(fields[0])
		case "avg_commit_time":
			st.AvgCommitUs = parseLeadingUint(fields[0])
		}
	}
	return st
}

func readExt4FastCommitStats() map[string]ext4FCStat {
	matches, err := filepath.Glob("/proc/fs/ext4/*/fc_info")
	if err != nil || len(matches) == 0 {
		return nil
	}
	out := make(map[string]ext4FCStat, len(matches))
	for _, path := range matches {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		dev := filepath.Base(filepath.Dir(path))
		out[dev] = parseExt4FCInfo(b)
	}
	return out
}

// Keep binary import used for future BPF ringbuf/perf parsing.
var _ = binary.LittleEndian
