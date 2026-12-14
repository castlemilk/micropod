package main

import "testing"

func TestNotSentLowatDecisionEvaluatorAndTolerances(t *testing.T) {
	tol := DefaultNotSentLowatTolerance()

	// 1. Slow-reader mixed condition where 128 KiB threshold binds and cuts unsent queue >80% within tolerances.
	dec, err := EvaluateNotSentLowat(tol, NotSentLowatArmMetrics{
		Condition:             "31-healthy-1-slow",
		PerSocketReadback:     128 << 10,
		NamespaceDefault:      -1,
		SocketsBoundCount:     32,
		SocketsTotalCount:     32,
		ControlUnsentP95Bytes: []float64{2_800_000, 2_750_000, 2_900_000},
		CandUnsentP95Bytes:    []float64{134_000, 131_000, 138_000},
		ControlThroughputMiBs: []float64{8600, 8650, 8620},
		CandThroughputMiBs:    []float64{8590, 8640, 8615},
		ControlFreshP95Ms:     3.2,
		CandFreshP95Ms:        2.9,
		ControlBuildsPerSec:   4.2,
		CandBuildsPerSec:      4.2,
	})
	if err != nil || dec.Decision != "advance" || dec.QueueReductionRatio < 0.90 {
		t.Fatalf("expected advance with >90%% queue drop, got dec=%+v err=%v", dec, err)
	}

	// 2. Threshold never binds -> explicit "never-bound" result.
	neverBound, err := EvaluateNotSentLowat(tol, NotSentLowatArmMetrics{
		Condition:             "all-32-draining",
		SocketsBoundCount:     0,
		SocketsTotalCount:     32,
		ControlUnsentP95Bytes: []float64{32000, 31000},
		CandUnsentP95Bytes:    []float64{32000, 31000},
		ControlThroughputMiBs: []float64{8600, 8650},
		CandThroughputMiBs:    []float64{8600, 8650},
	})
	if err != nil || neverBound.Decision != "never-bound" {
		t.Fatalf("expected never-bound, got %+v err=%v", neverBound, err)
	}

	// 3. Throughput regression past 3% tolerance -> retain control.
	regressed, err := EvaluateNotSentLowat(tol, NotSentLowatArmMetrics{
		Condition:             "all-32-draining",
		SocketsBoundCount:     32,
		SocketsTotalCount:     32,
		ControlUnsentP95Bytes: []float64{2_000_000, 2_000_000},
		CandUnsentP95Bytes:    []float64{131_000, 131_000},
		ControlThroughputMiBs: []float64{8600, 8600},
		CandThroughputMiBs:    []float64{8000, 8000},
	})
	if err != nil || regressed.Decision != "retain-control" {
		t.Fatalf("expected retain-control on throughput loss, got %+v err=%v", regressed, err)
	}
}

func TestZeroCopyCompletionAccountingAndPrereqDecision(t *testing.T) {
	tr := NewZeroCopyCompletionTracker()
	id0 := tr.RecordSend(64 << 10)
	id1 := tr.RecordSend(64 << 10)
	id2 := tr.RecordSend(64 << 10)
	if tr.CanRecycleBuffer(id0) || tr.CanRecycleBuffer(id1) {
		t.Fatal("buffer marked recyclable before completion notification")
	}

	// Coalesced range [0..1] completed with copied=true -> min=1, max=2; id2 still pending!
	reclaimed := tr.ApplyCompletionRange(id0, id1, true)
	if reclaimed != 2 || !tr.CanRecycleBuffer(id0) || !tr.CanRecycleBuffer(id1) || tr.CanRecycleBuffer(id2) {
		t.Fatalf("unexpected completion state after [0..1]: reclaimed=%d sum=%+v", reclaimed, tr.Summary())
	}
	tr.ApplyCompletionRange(id2, id2, false)
	sum := tr.Summary()
	if sum.PendingIDs != 0 || sum.RetainedBytes != 0 || sum.HighWaterBytes != 192<<10 || sum.CompletedCopiedMin != 1 || sum.CompletedCopiedMax != 2 || sum.CompletedZeroCopy != 1 {
		t.Fatalf("unexpected final zero-copy summary: %+v", sum)
	}

	// Copied fallback dominates (2/3 = 66.7%) -> decision keeps ordinary sendmsg.
	dec := EvaluateZeroCopyDecision(18.0, 100.0, 0.05, sum, 0)
	if dec.Decision != "keep-ordinary-send" {
		t.Fatalf("expected keep-ordinary-send when copies dominate, got %+v", dec)
	}

	// Immaterial copy CPU saving (< resolvable effect) -> keep ordinary sendmsg.
	lowCopy := EvaluateZeroCopyDecision(1.5, 100.0, 0.05, ZeroCopySummary{CompletedZeroCopy: 100}, 0)
	if lowCopy.Decision != "keep-ordinary-send" {
		t.Fatalf("expected keep-ordinary-send when recoverable CPU is immaterial, got %+v", lowCopy)
	}
}
