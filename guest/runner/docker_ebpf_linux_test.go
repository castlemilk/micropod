package main

import (
	"testing"
)

func TestEBPFCounterProgEncoding(t *testing.T) {
	insns := buildCounterRawTPProg(7, 3)
	if len(insns) != 13 {
		t.Fatalf("expected 13 eBPF instructions, got %d", len(insns))
	}
	if insns[0].Imm != 3 {
		t.Fatalf("expected keyIndex=3 in insn[0], got %d", insns[0].Imm)
	}
	if insns[2].Imm != 7 || insns[2].Regs != ((bpfPseudoMapFD<<4)|1) {
		t.Fatalf("expected pseudo map_fd=7 load into r1, got %+v", insns[2])
	}
	if insns[8].Code != (bpfLDX | bpfMEM | bpfDW) {
		t.Fatalf("expected per-CPU LDX DW at insn[8], got %#x", insns[8].Code)
	}
	if insns[len(insns)-1].Code != (bpfJMP | bpfEXIT) {
		t.Fatalf("expected final BPF_EXIT instruction, got %#x", insns[len(insns)-1].Code)
	}
}

func TestKernelProfileParsers(t *testing.T) {
	schedA := parseSchedstat([]byte("version 15\ncpu0 0 0 0 0 0 0 1000000 50000 100\ncpu1 0 0 0 0 0 0 2000000 100000 200\n"))
	schedB := parseSchedstat([]byte("version 15\ncpu0 0 0 0 0 0 0 3000000 150000 200\ncpu1 0 0 0 0 0 0 5000000 200000 300\n"))
	sd := diffSchedstat(schedA, schedB)
	if sd == nil || sd.CPUs != 2 || sd.Timeslices != 200 || sd.AvgWaitPerSlice != 1.0 {
		t.Fatalf("unexpected schedstat delta: %+v", sd)
	}

	diskA := parseDiskstats([]byte(" 254 0 vda 100 0 2000 50 200 0 4000 100 0 80 150\n"))
	diskB := parseDiskstats([]byte(" 254 0 vda 110 0 2080 70 220 0 4160 140 0 110 210\n"))
	dd := diffDiskstats(diskA, diskB)
	if len(dd) != 1 || dd[0].Device != "vda" || dd[0].ReadOps != 10 || dd[0].WriteOps != 20 || dd[0].ReadAvgMs != 2.0 || dd[0].WriteAvgMs != 2.0 {
		t.Fatalf("unexpected diskstat delta: %+v", dd)
	}

	tcp := parseTCPSnmp([]byte("Tcp: RtoAlgorithm ActiveOpens PassiveOpens RetransSegs InErrs OutRsts\nTcp: 1 42 7 3 1 5\n"))
	if tcp["ActiveOpens"] != 42 || tcp["RetransSegs"] != 3 || tcp["OutRsts"] != 5 {
		t.Fatalf("unexpected tcp snmp: %+v", tcp)
	}
}
