package main

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestIssue251GoPrimeBreakEvenSweepAndControls(t *testing.T) {
	params := GammaMeasuredGoPrimeParams()

	// 1. Primary leaf-edits sweep across 1, 2, 4, 6, 8, 20 jobs at fixed cap=4.
	sweep := RunGoPrimeBreakEvenSweep([]int{1, 2, 4, 6, 8, 20}, GoWorkloadLeafEdits, params)
	if sweep.AdmissionCap != 4 {
		t.Fatalf("expected fixed admission cap=4, got %d", sweep.AdmissionCap)
	}
	if sweep.SinglePRPolicy != "direct" || sweep.SinglePRPenaltySec <= 1.0 {
		t.Fatalf("expected single PR to favor direct with clear penalty, got policy=%s penalty=%.2fs",
			sweep.SinglePRPolicy, sweep.SinglePRPenaltySec)
	}
	if sweep.BurstPolicy != "prime-once" || sweep.SmallestPrimedWinBatch != 6 {
		t.Fatalf("expected break-even at N=6 on cap=4, got policy=%s smallest=%d",
			sweep.BurstPolicy, sweep.SmallestPrimedWinBatch)
	}
	last := sweep.Points[len(sweep.Points)-1]
	if last.BatchSize != 20 || !last.PrimedWinsBatch || last.NetMakespanDeltaSec >= -9.0 {
		t.Fatalf("expected 20-job batch to beat cold by >9s, got %+v", last)
	}

	// 2. Warm repeat control: direct and primed both execute on warm gen 1 with no penalty.
	warmSweep := RunGoPrimeBreakEvenSweep([]int{1, 4, 20}, GoWorkloadWarmRepeat, params)
	if warmSweep.SinglePRPenaltySec != 0 {
		t.Fatalf("expected zero single-PR penalty on already-warm repeat, got %.3fs", warmSweep.SinglePRPenaltySec)
	}

	// 3. Pre-publication sibling clone race: job-0 cloned BEFORE producer publishes stays on gen 0!
	raceBatch := SimulateGoPrimeBatch(4, "prime-once", GoWorkloadLeafEdits, params, true, -1, false)
	if !raceBatch.Jobs[0].ClonedBeforePublish || raceBatch.Jobs[0].ConsumedGeneration != 0 {
		t.Fatalf("expected pre-publish sibling job-0 to remain on cold gen 0, got %+v", raceBatch.Jobs[0])
	}
	if raceBatch.Jobs[0].PublishedGeneration != 1 {
		t.Fatalf("expected published generation 1, got %d", raceBatch.Jobs[0].PublishedGeneration)
	}
	for i := 1; i < len(raceBatch.Jobs); i++ {
		if raceBatch.Jobs[i].ConsumedGeneration != 1 {
			t.Fatalf("expected post-publish sibling job-%d to consume gen 1, got %+v", i, raceBatch.Jobs[i])
		}
	}

	// 4. Failed test: priming still builds cache, consumer runs -count=1 and records failure truthfully.
	failBatch := SimulateGoPrimeBatch(4, "prime-once", GoWorkloadLeafEdits, params, false, 2, false)
	if failBatch.Failures != 1 || failBatch.Jobs[2].TestPassed || !failBatch.Jobs[2].TestsExecutedFresh {
		t.Fatalf("expected job-2 fresh test failure recorded honestly, got failures=%d job2=%+v",
			failBatch.Failures, failBatch.Jobs[2])
	}

	// 5. Interrupted producer: releases lock, publishes no partial gen, consumers verify via cold fallback.
	abortBatch := SimulateGoPrimeBatch(4, "prime-once", GoWorkloadLeafEdits, params, false, -1, true)
	if abortBatch.Failures != 0 {
		t.Fatalf("expected interrupted producer to recover via cold fallback with 0 failures, got %d", abortBatch.Failures)
	}
	for _, j := range abortBatch.Jobs {
		if j.ConsumedGeneration != 0 || !j.FellBackToCold || !j.ExecutableVerified {
			t.Fatalf("expected verified cold fallback for %+v", j)
		}
	}
}

func TestIssue252DispatchReplayCrossoverAndImmutableRestore(t *testing.T) {
	keyA := WorkerCompatibilityKey{
		Project: "micropod", TrustScope: "trusted-ci", LinuxArch: "arm64",
		Toolchain: "go1.26.11", LockfileDigest: "sha256:aaa",
	}
	keyB := WorkerCompatibilityKey{
		Project: "other-proj", TrustScope: "trusted-ci", LinuxArch: "arm64",
		Toolchain: "go1.26.11", LockfileDigest: "sha256:bbb",
	}

	// Construct a trace spanning train (t < 100) and holdout (t >= 100).
	// Worker 0 is free+cold, Worker 1 is free+warm for keyA; Worker 2 is future-observed (unknown at dispatch).
	makeJob := func(id string, tSec float64, key WorkerCompatibilityKey, other bool, w1Obs float64) ReplayJobRequest {
		return ReplayJobRequest{
			JobID: id, Priority: 1, EnqueuedAtSec: tSec, Key: key, OtherProject: other,
			WarmExecSec: 0.90, ColdExecSec: 3.80, RestoreSec: 1.20,
			WorkersAtEntry: []WorkerDispatchSnapshot{
				{
					WorkerID: "w-cold", CompatibleKeys: []WorkerCompatibilityKey{keyA, keyB}, Free: true,
					ObservedAtSec: tSec - 1, CacheByKey: map[WorkerCompatibilityKey]CacheKnowledgeState{
						keyA: CacheStateCold, keyB: CacheStateWarm,
					},
				},
				{
					WorkerID: "w-warm", CompatibleKeys: []WorkerCompatibilityKey{keyA, keyB}, Free: true,
					ObservedAtSec: w1Obs, CacheByKey: map[WorkerCompatibilityKey]CacheKnowledgeState{
						keyA: CacheStateWarm, keyB: CacheStateCold,
					},
				},
			},
		}
	}

	trace := []ReplayJobRequest{
		// Train window
		makeJob("t1", 10, keyA, false, 9),
		makeJob("t2", 20, keyB, true, 19),
		// Holdout window: includes one job with future observation (must be treated as unknown!)
		makeJob("h1", 110, keyA, false, 109),
		makeJob("h2", 120, keyA, false, 119),
		makeJob("h3", 130, keyB, true, 129),
		makeJob("h4-unknown-future-obs", 140, keyA, false, 150),
	}

	firstAvail := ReplayDispatchPolicies(trace, "first-available", 100.0, true)
	rankFree := ReplayDispatchPolicies(trace, "rank-free-compatible", 100.0, true)

	if rankFree.TotalJobs != 4 || !rankFree.HoldoutWindow {
		t.Fatalf("expected 4 holdout jobs, got %+v", rankFree)
	}
	if rankFree.MedianFinishSec >= firstAvail.MedianFinishSec {
		t.Fatalf("expected rank-free-compatible (%.2fs) to beat first-available (%.2fs) on holdout",
			rankFree.MedianFinishSec, firstAvail.MedianFinishSec)
	}
	if rankFree.OtherProjectP95Sec > firstAvail.OtherProjectP95Sec {
		t.Fatalf("rank-free-compatible must not starve competing project: %.2fs vs %.2fs",
			rankFree.OtherProjectP95Sec, firstAvail.OtherProjectP95Sec)
	}

	// Two-worker warm-queue crossover calculation:
	// Warm=0.90s, Cold=3.80s, Restore=1.20s -> best immediate = 2.10s -> crossover = 1.20s!
	shortWait := EvaluateTwoWorkerCrossover(TwoWorkerCrossoverInput{
		Cohort: "one-changed-dep", WarmExecSec: 0.90, ColdExecSec: 3.80,
		RestoreTotalSec: 1.20, WarmQueueWaitSec: 0.80,
	})
	if shortWait.WinningAction != "wait-warm" || shortWait.WarmQueueCrossoverSec < 1.19 || shortWait.WarmQueueCrossoverSec > 1.21 {
		t.Fatalf("expected wait-warm below 1.20s crossover, got %+v", shortWait)
	}
	longWait := EvaluateTwoWorkerCrossover(TwoWorkerCrossoverInput{
		Cohort: "one-changed-dep", WarmExecSec: 0.90, ColdExecSec: 3.80,
		RestoreTotalSec: 1.20, WarmQueueWaitSec: 1.60,
	})
	if longWait.WinningAction != "restore-and-run" {
		t.Fatalf("expected restore-and-run above 1.20s crossover, got %+v", longWait)
	}
	expensiveRestore := EvaluateTwoWorkerCrossover(TwoWorkerCrossoverInput{
		Cohort: "fully-cold", WarmExecSec: 0.90, ColdExecSec: 3.80,
		RestoreTotalSec: 3.50, WarmQueueWaitSec: 3.50,
	})
	if expensiveRestore.WinningAction != "start-cold" {
		t.Fatalf("expected start-cold when restore+warm exceeds cold rebuild, got %+v", expensiveRestore)
	}

	// Digest-verified immutable delta restore (missing objects only + corruption/stale fallback + mutable guard).
	obj1Bytes := []byte("immutable-pkg-archive-1")
	sum1 := sha256.Sum256(obj1Bytes)
	dig1 := hex.EncodeToString(sum1[:])
	obj2Bytes := []byte("immutable-pkg-archive-2-delta")
	sum2 := sha256.Sum256(obj2Bytes)
	dig2 := hex.EncodeToString(sum2[:])

	manifest := []ImmutableRestoreObject{
		{DigestSHA256: dig1, Payload: obj1Bytes},
		{DigestSHA256: dig2, Payload: obj2Bytes},
	}
	local := map[string][]byte{dig1: obj1Bytes}
	remote := map[string][]byte{dig1: obj1Bytes, dig2: obj2Bytes}

	rec, err := MaterializeImmutableDeltaRestore(manifest, local, remote, false)
	if err != nil {
		t.Fatalf("delta restore failed: %v", err)
	}
	if rec.ObjectsAlreadyLocal != 1 || rec.ObjectsRestored != 1 || rec.TransferredBytes != int64(len(obj2Bytes)) || rec.FellBackToRebuild {
		t.Fatalf("expected only missing obj2 transferred, got %+v", rec)
	}

	// Corrupted remote object triggers clean fallback and accounts wasted bytes.
	local2 := map[string][]byte{dig1: obj1Bytes}
	badRemote := map[string][]byte{dig2: []byte("corrupted-bytes")}
	badRec, err := MaterializeImmutableDeltaRestore(manifest, local2, badRemote, false)
	if err != nil {
		t.Fatalf("corrupted restore should fall back cleanly, not return fatal error: %v", err)
	}
	if !badRec.FellBackToRebuild || badRec.WastedRestoreBytes == 0 {
		t.Fatalf("expected fallback with wasted byte accounting, got %+v", badRec)
	}

	// Live mutable directory / writer scope is strictly refused.
	if _, err := MaterializeImmutableDeltaRestore(manifest, local2, remote, true); err == nil {
		t.Fatal("expected live mutable writer scope restore to be refused")
	}
}
