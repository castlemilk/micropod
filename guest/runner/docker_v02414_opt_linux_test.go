package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriteFilesOutWritesAllFilesAndRespectsHooks(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "resolv.conf")
	b := filepath.Join(dir, "network.tmp")

	// 1. Default (unhooked) multi-file write path overlaps writeback and applies chmod.
	if err := writeFilesOut(
		fileOutSpec{path: a, data: []byte("nameserver 10.90.0.1\n"), mode: 0644, chmod: true},
		fileOutSpec{path: b, data: []byte(`{"Name":"demo"}`), mode: 0600},
	); err != nil {
		t.Fatalf("writeFilesOut default: %v", err)
	}
	gotA, err := os.ReadFile(a)
	if err != nil || string(gotA) != "nameserver 10.90.0.1\n" {
		t.Fatalf("resolv.conf = %q, %v", gotA, err)
	}
	stA, err := os.Stat(a)
	if err != nil || stA.Mode().Perm() != 0644 {
		t.Fatalf("resolv.conf mode = %v, %v; want 0644", stA.Mode().Perm(), err)
	}
	gotB, err := os.ReadFile(b)
	if err != nil || string(gotB) != `{"Name":"demo"}` {
		t.Fatalf("network.tmp = %q, %v", gotB, err)
	}

	// 2. When writeOut is hooked by observeRecordIO, writeFilesOut falls back
	// to writeFileOut so every record-IO test sees every file write.
	steps := observeRecordIO(t)
	if err := writeFilesOut(
		fileOutSpec{path: a, data: []byte("nameserver 10.90.1.1\n"), mode: 0644, chmod: true},
		fileOutSpec{path: b, data: []byte(`{"Name":"hooked"}`), mode: 0600},
	); err != nil {
		t.Fatalf("writeFilesOut hooked: %v", err)
	}
	if len(*steps) != 2 || !strings.HasPrefix((*steps)[0], "out resolv.conf ") || !strings.HasPrefix((*steps)[1], "out network.tmp ") {
		t.Fatalf("hooked writeFilesOut steps = %q, want both files recorded", *steps)
	}
}

func TestPhaseRecorderAlwaysOnMetricsAndSlowFlameSpans(t *testing.T) {
	s := &dockerEngine{}

	// 1. Fast healthy lifecycle request on a delegated socket: updates
	// lock-free api.phases counters WITHOUT adding spans to the trace ring.
	fastReq := httptest.NewRequest(http.MethodPost, "/v1.47/containers/abc123/start", nil)
	fastReq = fastReq.WithContext(withCacheOrigin(fastReq.Context(), cacheOrigin{hostFacing: false}))
	fastReq, fastPhases := s.startPhaseRecorder(fastReq)
	if fastPhases == nil {
		t.Fatal("expected phaseRecorder for delegated lifecycle route")
	}
	_, sp1 := lifecycleStep(fastReq.Context(), "container.prepare_start")
	time.Sleep(time.Millisecond)
	endStep(sp1, nil)
	s.metrics.api.recordHTTPWithPhases("docker_api", fastReq.Method, fastReq.URL.Path, http.StatusNoContent, time.Now().Add(-10*time.Millisecond), 10*time.Millisecond, "", fastPhases, false)

	snap, issues := s.metrics.api.snapshot()
	phases := snap["phases"].(map[string]phaseStats)
	if ps := phases["container.prepare_start"]; ps.Count != 1 || ps.Errors != 0 || ps.DurationUSTotal <= 0 {
		t.Fatalf("fast phase stats = %+v, want count=1 dur>0", ps)
	}
	if len(issues) != 0 || len(s.metrics.api.spans) != 0 {
		t.Fatalf("fast healthy request leaked into issues/spans: issues=%d spans=%d", len(issues), len(s.metrics.api.spans))
	}

	// 2. Slow lifecycle request (>= 50ms): flushes parent + child sub-spans
	// linked via ParentID into the guest trace ring even without OTLP.
	slowReq := httptest.NewRequest(http.MethodPost, "/v1.47/containers/abc123/start", nil)
	slowReq, slowPhases := s.startPhaseRecorder(slowReq)
	// Propagate recorder into a detached child context (matching startContainer goroutine).
	childCtx := withPhaseRecorder(context.Background(), phaseRecorderFrom(slowReq.Context()))
	_, spA := lifecycleStep(childCtx, "sandbox.acquire")
	endStep(spA, nil)
	_, spB := lifecycleStep(childCtx, "cri.StartContainer")
	endStep(spB, errors.New("boom"))
	startAt := time.Now().Add(-80 * time.Millisecond)
	s.metrics.api.recordHTTPWithPhases("docker_api", slowReq.Method, slowReq.URL.Path, http.StatusInternalServerError, startAt, 80*time.Millisecond, "boom", slowPhases, false)

	snap, issues = s.metrics.api.snapshot()
	phases = snap["phases"].(map[string]phaseStats)
	if ps := phases["cri.StartContainer"]; ps.Count != 1 || ps.Errors != 1 {
		t.Fatalf("error phase stats = %+v, want count=1 errors=1", ps)
	}
	if len(issues) != 1 {
		t.Fatalf("len(issues) = %d, want 1", len(issues))
	}
	spans := s.metrics.api.spans
	if len(spans) != 3 {
		t.Fatalf("len(spans) = %d, want 3 (parent + 2 phase children): %+v", len(spans), spans)
	}
	parent := spans[0]
	if parent.Name != "docker_api.POST /containers/{id}/start" || parent.StatusOK {
		t.Fatalf("unexpected parent span: %+v", parent)
	}
	if spans[1].Name != "sandbox.acquire" || spans[1].ParentID != parent.SpanID || !spans[1].StatusOK || spans[1].Kind != 1 {
		t.Fatalf("unexpected child[0] span: %+v", spans[1])
	}
	if spans[2].Name != "cri.StartContainer" || spans[2].ParentID != parent.SpanID || spans[2].StatusOK || spans[2].Kind != 1 {
		t.Fatalf("unexpected child[1] span: %+v", spans[2])
	}
}

func TestEBPFSyncLatencyProgEncodingAndJumpTargets(t *testing.T) {
	enter := buildSyncEnterRawTPProg(11)
	if len(enter) < 10 {
		t.Fatalf("enter prog too short: %d insns", len(enter))
	}
	if enter[0].Code != (bpfJMP|bpfCALL) || enter[0].Imm != bpfFuncPidTgid {
		t.Fatalf("enter[0] = %+v, want CALL get_current_pid_tgid", enter[0])
	}
	if enter[len(enter)-1].Code != (bpfJMP | bpfEXIT) {
		t.Fatalf("enter last insn = %+v, want BPF_EXIT", enter[len(enter)-1])
	}

	exit := buildSyncExitRawTPProg(11, 12, 13)
	if len(exit) < 40 {
		t.Fatalf("exit prog too short: %d insns", len(exit))
	}
	if exit[len(exit)-1].Code != (bpfJMP | bpfEXIT) {
		t.Fatalf("exit last insn = %+v, want BPF_EXIT", exit[len(exit)-1])
	}
	seenFDs := map[int32]bool{}
	for idx, insn := range exit {
		if insn.Code == (bpfLD|bpfDW|bpfIMM) && (insn.Regs>>4) == bpfPseudoMapFD {
			seenFDs[insn.Imm] = true
		}
		class := insn.Code & 0x07
		op := insn.Code & 0xf0
		if class == bpfJMP && op != bpfCALL && op != bpfEXIT {
			target := idx + 1 + int(insn.Off)
			if insn.Off < 0 || target < 0 || target >= len(exit) {
				t.Fatalf("invalid jump at insn %d (off=%d -> target=%d, len=%d)", idx, insn.Off, target, len(exit))
			}
		}
	}
	for _, fd := range []int32{11, 12, 13} {
		if !seenFDs[fd] {
			t.Fatalf("exit prog missing pseudo map fd %d (seen=%v)", fd, seenFDs)
		}
	}
}

func TestJBD2AndExt4FastCommitParsers(t *testing.T) {
	jbdBefore := parseJBD2Info([]byte(`9095 transactions (8915 requested), each up to 10922 blocks
average:
  0ms waiting for transaction
  4ms request delay
  468ms running transaction
  0ms transaction was being locked
  0ms flushing data (in ordered mode)
  24ms logging transaction
  46453us average transaction commit time
  3677 handles per transaction
  486 blocks per transaction
  489 logged blocks per transaction
`))
	if jbdBefore.Transactions != 9095 || jbdBefore.Requested != 8915 ||
		jbdBefore.AvgCommitUs != 46453 || jbdBefore.AvgLoggingMs != 24 ||
		jbdBefore.AvgBlocksPerTx != 486 || jbdBefore.AvgLoggedBlocksPerTx != 489 {
		t.Fatalf("unexpected jbd2 parse: %+v", jbdBefore)
	}

	jbdAfter := jbdBefore
	jbdAfter.Transactions = 9120
	jbdAfter.Requested = 8935
	jbdAfter.AvgCommitUs = 12300
	deltas := diffJBD2Stats(map[string]jbd2Stat{"vda-8": jbdBefore}, map[string]jbd2Stat{"vda-8": jbdAfter})
	if len(deltas) != 1 || deltas[0].Device != "vda-8" ||
		deltas[0].TransactionsDelta != 25 || deltas[0].RequestedDelta != 20 ||
		deltas[0].AvgCommitUs != 12300 {
		t.Fatalf("unexpected jbd2 delta: %+v", deltas)
	}

	fc := parseExt4FCInfo([]byte(`fc stats:
42 commits
3 ineligible
128 numblks
310us avg_commit_time
Ineligible reasons:
"Extended attributes changed":	3
`))
	if fc.Commits != 42 || fc.Ineligible != 3 || fc.NumBlks != 128 || fc.AvgCommitUs != 310 {
		t.Fatalf("unexpected ext4 fc_info parse: %+v", fc)
	}
}
