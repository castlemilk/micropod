package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
)

// =============================================================================
// #251 — Go Cache Priming Break-Even with Fixed Admission Cap & Private Clones
// =============================================================================

// GoPrimeWorkloadClass classifies the revision cohort under test (#251).
type GoPrimeWorkloadClass string

const (
	GoWorkloadLeafEdits        GoPrimeWorkloadClass = "leaf-edits"
	GoWorkloadWarmRepeat       GoPrimeWorkloadClass = "warm-repeat"
	GoWorkloadDependencyChange GoPrimeWorkloadClass = "dependency-or-toolchain-change"
)

// GoPrimeTimingParams anchors batch timings to measured Gamma 4-vCPU / 4-GiB
// receipts (docs/benchmarks/2026-11-20/go-cache-fanout.md).
type GoPrimeTimingParams struct {
	AdmissionCap           int     // held fixed (4) across both arms
	LookupSec              float64 // cache generation lookup overhead
	ProducerPrimeSec       float64 // micropod ci warm-go duration (~5.207s cold)
	PublishVisibleSec      float64 // time until cloneable generation is published
	AsyncPublishDelaySec   float64 // counted only when delaying a consumer
	CloneSec               float64 // private per-job clone setup
	ColdJobWallSec         float64 // single job wall time on cold cache
	PrimedJobWallSec       float64 // single job wall time on primed cache
	ColdJobCPUSec          float64
	PrimedJobCPUSec        float64
	ProducerCPUSec         float64
	ProducerCompilers      int
	ProducerVets           int
	ColdCompilersPerJob    int
	ColdVetsPerJob         int
	PrimedCompilersPerJob  int
	PrimedVetsPerJob       int
	LinksPerJob            int
	UnrelatedJobBaseP95Sec float64
}

// GammaMeasuredGoPrimeParams returns parameters calibrated to Gamma's 20-job
// 4-vCPU / 4-GiB measurements (18.99s cold cap=4 vs 9.48s primed: 5.207s prime
// + 4.275s consumers; 67.74 vs 25.95 CPU-s).
func GammaMeasuredGoPrimeParams() GoPrimeTimingParams {
	return GoPrimeTimingParams{
		AdmissionCap:           4,
		LookupSec:              0.015,
		ProducerPrimeSec:       5.207,
		PublishVisibleSec:      0.040,
		AsyncPublishDelaySec:   0.0,
		CloneSec:               0.025,
		ColdJobWallSec:         3.798, // 5 waves of 4 = 18.99s
		PrimedJobWallSec:       0.855, // 5 waves of 4 = 4.275s
		ColdJobCPUSec:          3.387, // 20 * 3.387 = 67.74 CPU-s
		PrimedJobCPUSec:        0.585, // 20 * 0.585 + 14.25 producer = 25.95 CPU-s
		ProducerCPUSec:         14.25,
		ProducerCompilers:      133,
		ProducerVets:           226,
		ColdCompilersPerJob:    21, // 20 * 21 = 420
		ColdVetsPerJob:         26, // ~513
		PrimedCompilersPerJob:  3,  // 133 + 60 = 193 (~194)
		PrimedVetsPerJob:       2,  // 226 + 40 = 266
		LinksPerJob:            3,
		UnrelatedJobBaseP95Sec: 0.420,
	}
}

// CloneableCacheGenerationStore models immutable generation publication so a
// sibling cloned BEFORE producer publication stays strictly on the earlier
// generation and never acquires later writes to its parent (#251).
type CloneableCacheGenerationStore struct {
	mu                sync.Mutex
	currentGeneration int
	publishedData     map[int]map[string]string
	producerActive    bool
}

func NewCloneableCacheGenerationStore() *CloneableCacheGenerationStore {
	return &CloneableCacheGenerationStore{
		currentGeneration: 0,
		publishedData: map[int]map[string]string{
			0: {}, // cold empty generation
		},
	}
}

// BeginProducer acquires exclusive producer admission on an empty/stale scope.
func (s *CloneableCacheGenerationStore) BeginProducer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.producerActive {
		return false
	}
	s.producerActive = true
	return true
}

// AbortProducer simulates an interrupted producer: releases lock without
// publishing a partial generation so waiting consumers fall back cleanly.
func (s *CloneableCacheGenerationStore) AbortProducer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.producerActive = false
}

// Publish atomically exposes a new immutable cache generation and releases
// the producer lock.
func (s *CloneableCacheGenerationStore) Publish(artifacts map[string]string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	nextGen := s.currentGeneration + 1
	cp := make(map[string]string, len(artifacts))
	for k, v := range artifacts {
		cp[k] = v
	}
	s.publishedData[nextGen] = cp
	s.currentGeneration = nextGen
	s.producerActive = false
	return nextGen
}

// PrivateJobClone is a private per-job copy bound to the generation visible at
// clone time; subsequent parent publications are never visible inside this clone.
type PrivateJobClone struct {
	JobID              string
	ConsumedGeneration int
	Artifacts          map[string]string
}

// CloneForJob materializes a private clone of the currently published generation.
func (s *CloneableCacheGenerationStore) CloneForJob(jobID string) PrivateJobClone {
	s.mu.Lock()
	defer s.mu.Unlock()
	gen := s.currentGeneration
	src := s.publishedData[gen]
	cp := make(map[string]string, len(src))
	for k, v := range src {
		cp[k] = v
	}
	return PrivateJobClone{
		JobID:              jobID,
		ConsumedGeneration: gen,
		Artifacts:          cp,
	}
}

// GoPrimeJobReceipt records per-job execution, generation, and test verification.
type GoPrimeJobReceipt struct {
	JobID               string
	Revision            string
	PublishedGeneration int
	ConsumedGeneration  int
	ClonedBeforePublish bool
	TestsExecutedFresh  bool // -count=1
	TestPassed          bool
	ExecutableVerified  bool
	FellBackToCold      bool
	EnqueueToFinishSec  float64
}

// GoPrimeBatchResult summarizes one arm (no-prime or prime-once) at a fixed cap.
type GoPrimeBatchResult struct {
	BatchSize                 int
	Arm                       string // "direct-cold" or "prime-once"
	WorkloadClass             GoPrimeWorkloadClass
	AdmissionCap              int
	EnqueueToFirstVerifiedSec float64
	EnqueueToLastVerifiedSec  float64
	LookupSec                 float64
	ProducerSec               float64
	PublishVisibleSec         float64
	CloneSec                  float64
	RemainingWorkSec          float64
	WholeBatchCPUSec          float64
	CompilerCount             int
	VetCount                  int
	LinkCount                 int
	Failures                  int
	UnrelatedJobP95Sec        float64
	Jobs                      []GoPrimeJobReceipt
}

// GoPrimeSweepPoint pairs the direct and primed arms for a given batch size.
type GoPrimeSweepPoint struct {
	BatchSize           int
	Direct              GoPrimeBatchResult
	Primed              GoPrimeBatchResult
	NetMakespanDeltaSec float64 // Primed - Direct (negative means primed wins)
	FirstJobPenaltySec  float64 // Primed.First - Direct.First
	PrimedWinsBatch     bool
	DirectWinsFirstJob  bool
}

// GoPrimeSweepSummary captures the full 1/2/4/8/20 sweep decision (#251).
type GoPrimeSweepSummary struct {
	AdmissionCap           int
	WorkloadClass          GoPrimeWorkloadClass
	Points                 []GoPrimeSweepPoint
	SmallestPrimedWinBatch int // 0 if direct wins all batch sizes
	SinglePRPenaltySec     float64
	SinglePRPolicy         string // "direct" or "prime-once"
	BurstPolicy            string // "prime-once" or "direct"
}

// SimulateGoPrimeBatch runs a fixed-admission-cap private-clone batch for either
// direct execution or prime-once (with optional pre-publish sibling, failing
// test revision, or interrupted producer fallback).
func SimulateGoPrimeBatch(
	batchSize int,
	arm string,
	workload GoPrimeWorkloadClass,
	params GoPrimeTimingParams,
	prePublishSibling bool,
	failingTestIndex int, // -1 for none
	interruptedProducer bool,
) GoPrimeBatchResult {
	capN := params.AdmissionCap
	if capN <= 0 {
		capN = 4
	}
	res := GoPrimeBatchResult{
		BatchSize:     batchSize,
		Arm:           arm,
		WorkloadClass: workload,
		AdmissionCap:  capN,
		LookupSec:     params.LookupSec,
		CloneSec:      params.CloneSec,
		Jobs:          make([]GoPrimeJobReceipt, 0, batchSize),
	}

	store := NewCloneableCacheGenerationStore()
	alreadyWarm := workload == GoWorkloadWarmRepeat
	if alreadyWarm {
		store.BeginProducer()
		store.Publish(map[string]string{"stdlib.a": "warm-v1", "runtime-spec.a": "warm-v1"})
	}

	// Simulate pre-publication sibling race: job 0 clones before producer publishes.
	var earlyClone *PrivateJobClone
	if arm == "prime-once" && prePublishSibling && batchSize > 0 {
		c := store.CloneForJob("job-0")
		earlyClone = &c
	}

	publishedGen := store.currentGeneration
	producerFailed := false
	if arm == "prime-once" && !alreadyWarm {
		store.BeginProducer()
		if interruptedProducer {
			// Producer killed mid-prime -> lock released, no generation published.
			res.ProducerSec = params.ProducerPrimeSec * 0.40
			res.WholeBatchCPUSec += params.ProducerCPUSec * 0.40
			store.AbortProducer()
			producerFailed = true
		} else {
			res.ProducerSec = params.ProducerPrimeSec
			res.PublishVisibleSec = params.PublishVisibleSec + params.AsyncPublishDelaySec
			res.WholeBatchCPUSec += params.ProducerCPUSec
			res.CompilerCount += params.ProducerCompilers
			res.VetCount += params.ProducerVets
			publishedGen = store.Publish(map[string]string{
				"stdlib.a":       "primed-gen1",
				"runtime-spec.a": "primed-gen1",
				"vet-facts.bin":  "primed-gen1",
			})
		}
	}

	// Schedule consumer jobs across fixed admission slots (cap=4).
	slotFreeAt := make([]float64, capN)
	baseStart := res.LookupSec + res.ProducerSec + res.PublishVisibleSec
	for i := range slotFreeAt {
		slotFreeAt[i] = baseStart
	}

	firstVerified := math.MaxFloat64
	lastVerified := 0.0

	for i := 0; i < batchSize; i++ {
		var clone PrivateJobClone
		clonedEarly := false
		if i == 0 && earlyClone != nil {
			clone = *earlyClone
			clonedEarly = true
		} else {
			clone = store.CloneForJob(fmt.Sprintf("job-%d", i))
		}

		// Pick earliest available slot under fixed admission cap.
		bestSlot := 0
		for s := 1; s < capN; s++ {
			if slotFreeAt[s] < slotFreeAt[bestSlot] {
				bestSlot = s
			}
		}

		hasWarmArtifacts := len(clone.Artifacts) > 0
		jobStart := slotFreeAt[bestSlot]
		if clonedEarly {
			// Cloned at t=lookup before producer finished; runs immediately on cold store.
			jobStart = res.LookupSec
		}

		var workSec, cpuSec float64
		if hasWarmArtifacts {
			workSec = params.PrimedJobWallSec
			cpuSec = params.PrimedJobCPUSec
			res.CompilerCount += params.PrimedCompilersPerJob
			res.VetCount += params.PrimedVetsPerJob
		} else {
			workSec = params.ColdJobWallSec
			cpuSec = params.ColdJobCPUSec
			res.CompilerCount += params.ColdCompilersPerJob
			res.VetCount += params.ColdVetsPerJob
		}
		res.LinkCount += params.LinksPerJob
		res.WholeBatchCPUSec += cpuSec

		finish := jobStart + params.CloneSec + workSec
		if !clonedEarly {
			slotFreeAt[bestSlot] = finish
		}

		testPassed := i != failingTestIndex
		execVerified := testPassed
		if !testPassed {
			res.Failures++
		}

		rec := GoPrimeJobReceipt{
			JobID:               clone.JobID,
			Revision:            fmt.Sprintf("rev-%02d", i+1),
			PublishedGeneration: publishedGen,
			ConsumedGeneration:  clone.ConsumedGeneration,
			ClonedBeforePublish: clonedEarly,
			TestsExecutedFresh:  true,
			TestPassed:          testPassed,
			ExecutableVerified:  execVerified,
			FellBackToCold:      producerFailed || clonedEarly || !hasWarmArtifacts,
			EnqueueToFinishSec:  finish,
		}
		res.Jobs = append(res.Jobs, rec)

		if execVerified {
			if finish < firstVerified {
				firstVerified = finish
			}
			if finish > lastVerified {
				lastVerified = finish
			}
		}
	}

	if firstVerified == math.MaxFloat64 {
		firstVerified = 0
	}
	res.EnqueueToFirstVerifiedSec = firstVerified
	res.EnqueueToLastVerifiedSec = lastVerified
	if lastVerified > baseStart {
		res.RemainingWorkSec = lastVerified - baseStart
	}

	// Unrelated concurrent job p95 rises slightly under cold parallel compilation contention.
	contentionFactor := 1.0
	if arm == "direct-cold" && !alreadyWarm && batchSize >= capN {
		contentionFactor = 1.45
	} else if arm == "prime-once" && !alreadyWarm {
		contentionFactor = 1.12
	}
	res.UnrelatedJobP95Sec = params.UnrelatedJobBaseP95Sec * contentionFactor
	return res
}

// RunGoPrimeBreakEvenSweep sweeps batch sizes (e.g. 1, 2, 4, 6, 8, 20) at a
// fixed admission cap and identifies the exact break-even batch size and
// single-PR penalty (#251).
func RunGoPrimeBreakEvenSweep(
	batchSizes []int,
	workload GoPrimeWorkloadClass,
	params GoPrimeTimingParams,
) GoPrimeSweepSummary {
	summary := GoPrimeSweepSummary{
		AdmissionCap:  params.AdmissionCap,
		WorkloadClass: workload,
		Points:        make([]GoPrimeSweepPoint, 0, len(batchSizes)),
	}

	for _, n := range batchSizes {
		direct := SimulateGoPrimeBatch(n, "direct-cold", workload, params, false, -1, false)
		primed := SimulateGoPrimeBatch(n, "prime-once", workload, params, false, -1, false)
		delta := primed.EnqueueToLastVerifiedSec - direct.EnqueueToLastVerifiedSec
		firstPenalty := primed.EnqueueToFirstVerifiedSec - direct.EnqueueToFirstVerifiedSec
		pt := GoPrimeSweepPoint{
			BatchSize:           n,
			Direct:              direct,
			Primed:              primed,
			NetMakespanDeltaSec: delta,
			FirstJobPenaltySec:  firstPenalty,
			PrimedWinsBatch:     delta < -0.10, // repeatable >100ms net win
			DirectWinsFirstJob:  firstPenalty > 0,
		}
		summary.Points = append(summary.Points, pt)
		if n == 1 {
			summary.SinglePRPenaltySec = firstPenalty
		}
		if pt.PrimedWinsBatch && summary.SmallestPrimedWinBatch == 0 {
			summary.SmallestPrimedWinBatch = n
		}
	}

	if summary.SinglePRPenaltySec > 0 {
		summary.SinglePRPolicy = "direct"
	} else {
		summary.SinglePRPolicy = "prime-once"
	}
	if summary.SmallestPrimedWinBatch > 0 {
		summary.BurstPolicy = "prime-once"
	} else {
		summary.BurstPolicy = "direct"
	}
	return summary
}

// =============================================================================
// #252 — Cache Locality vs Immutable Delta Restore vs Cold Rebuild
// =============================================================================

// WorkerCompatibilityKey isolates scheduling by project, trust scope, Linux
// architecture, toolchain, and lockfile (#252).
type WorkerCompatibilityKey struct {
	Project        string
	TrustScope     string
	LinuxArch      string
	Toolchain      string
	LockfileDigest string
}

// CacheKnowledgeState reflects strictly what is known at dispatch time.
type CacheKnowledgeState string

const (
	CacheStateWarm    CacheKnowledgeState = "warm"
	CacheStateCold    CacheKnowledgeState = "cold"
	CacheStateUnknown CacheKnowledgeState = "unknown" // missing inventory, lost event, uncertain publish
)

// WorkerDispatchSnapshot represents one worker's state visible at job enqueue.
type WorkerDispatchSnapshot struct {
	WorkerID        string
	CompatibleKeys  []WorkerCompatibilityKey
	Free            bool
	QueueWaitSec    float64
	CacheByKey      map[WorkerCompatibilityKey]CacheKnowledgeState
	ObservedAtSec   float64 // must be <= job EnqueuedAtSec to be usable
	MutableDirLocal bool    // installed mutable dirs and live writer scopes stay local
}

// ReplayJobRequest is one job in an offline CI trace replay (#252).
type ReplayJobRequest struct {
	JobID          string
	Priority       int
	EnqueuedAtSec  float64
	Key            WorkerCompatibilityKey
	OtherProject   bool // tracked separately for starvation / p95 impact
	WarmExecSec    float64
	ColdExecSec    float64
	RestoreSec     float64
	RestoreBytes   int64
	WorkersAtEntry []WorkerDispatchSnapshot
}

// ReplayPolicyMetrics captures #252 evaluation outputs for a dispatch policy.
type ReplayPolicyMetrics struct {
	Policy                string
	HoldoutWindow         bool
	TotalJobs             int
	KnownInventoryJobs    int
	TraceCoverageFraction float64
	MedianFinishSec       float64
	P95FinishSec          float64
	P95QueueWaitSec       float64
	OtherProjectP95Sec    float64
	VerifiedJobsPerMin    float64
	TotalNetworkBytes     int64
	WastedRestoreBytes    int64
}

// ReplayDispatchPolicies evaluates "first-available" vs "rank-free-compatible"
// over a chronological trace while preserving priority, FIFO tie-breaks,
// trust-scope boundaries, unknown-inventory conservatism, and train/holdout split.
func ReplayDispatchPolicies(
	trace []ReplayJobRequest,
	policy string,
	holdoutStartSec float64,
	holdoutOnly bool,
) ReplayPolicyMetrics {
	// Filter to requested window while preserving priority + FIFO enqueue order.
	filtered := make([]ReplayJobRequest, 0, len(trace))
	for _, j := range trace {
		inHoldout := j.EnqueuedAtSec >= holdoutStartSec
		if holdoutOnly && !inHoldout {
			continue
		}
		if !holdoutOnly && inHoldout {
			continue
		}
		filtered = append(filtered, j)
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		if filtered[i].Priority != filtered[j].Priority {
			return filtered[i].Priority > filtered[j].Priority
		}
		return filtered[i].EnqueuedAtSec < filtered[j].EnqueuedAtSec
	})

	metrics := ReplayPolicyMetrics{
		Policy:        policy,
		HoldoutWindow: holdoutOnly,
		TotalJobs:     len(filtered),
	}
	if len(filtered) == 0 {
		return metrics
	}

	finishes := make([]float64, 0, len(filtered))
	queues := make([]float64, 0, len(filtered))
	otherFinishes := make([]float64, 0)
	maxEndSec := 0.0
	minStartSec := filtered[0].EnqueuedAtSec

	for _, job := range filtered {
		compatibleFree := make([]WorkerDispatchSnapshot, 0, len(job.WorkersAtEntry))
		knownAtDispatch := false

		for _, w := range job.WorkersAtEntry {
			if !workerSupportsKey(w, job.Key) {
				continue
			}
			// Only use cache observations known strictly at or before dispatch!
			state := CacheStateUnknown
			if w.ObservedAtSec <= job.EnqueuedAtSec {
				if st, ok := w.CacheByKey[job.Key]; ok && st != CacheStateUnknown {
					state = st
					knownAtDispatch = true
				}
			}
			if w.Free {
				wCopy := w
				wCopy.CacheByKey = map[WorkerCompatibilityKey]CacheKnowledgeState{job.Key: state}
				compatibleFree = append(compatibleFree, wCopy)
			}
		}
		if knownAtDispatch {
			metrics.KnownInventoryJobs++
		}

		// Select worker among free compatible workers only (rank-only never stalls on busy workers).
		var chosen *WorkerDispatchSnapshot
		if len(compatibleFree) > 0 {
			if policy == "rank-free-compatible" {
				bestIdx := 0
				bestExpected := expectedFinishSec(job, compatibleFree[0].CacheByKey[job.Key])
				for i := 1; i < len(compatibleFree); i++ {
					cand := expectedFinishSec(job, compatibleFree[i].CacheByKey[job.Key])
					if cand < bestExpected {
						bestExpected = cand
						bestIdx = i
					}
				}
				chosen = &compatibleFree[bestIdx]
			} else {
				// first-available preserves input worker order
				chosen = &compatibleFree[0]
			}
		}

		var queueSec, execSec float64
		if chosen != nil {
			queueSec = 0
			if chosen.CacheByKey[job.Key] == CacheStateWarm {
				execSec = job.WarmExecSec
			} else {
				execSec = job.ColdExecSec
			}
		} else {
			// All compatible workers busy: pick minimum queue wait among compatible workers.
			bestWait := math.MaxFloat64
			bestState := CacheStateUnknown
			for _, w := range job.WorkersAtEntry {
				if !workerSupportsKey(w, job.Key) {
					continue
				}
				if w.QueueWaitSec < bestWait {
					bestWait = w.QueueWaitSec
					if w.ObservedAtSec <= job.EnqueuedAtSec {
						if st, ok := w.CacheByKey[job.Key]; ok {
							bestState = st
						}
					}
				}
			}
			if bestWait == math.MaxFloat64 {
				bestWait = 0
			}
			queueSec = bestWait
			if bestState == CacheStateWarm {
				execSec = job.WarmExecSec
			} else {
				execSec = job.ColdExecSec
			}
		}

		totalSec := queueSec + execSec
		finishes = append(finishes, totalSec)
		queues = append(queues, queueSec)
		if job.OtherProject {
			otherFinishes = append(otherFinishes, totalSec)
		}
		if end := job.EnqueuedAtSec + totalSec; end > maxEndSec {
			maxEndSec = end
		}
	}

	metrics.TraceCoverageFraction = float64(metrics.KnownInventoryJobs) / float64(metrics.TotalJobs)
	metrics.MedianFinishSec = percentileFloat(finishes, 0.50)
	metrics.P95FinishSec = percentileFloat(finishes, 0.95)
	metrics.P95QueueWaitSec = percentileFloat(queues, 0.95)
	if len(otherFinishes) > 0 {
		metrics.OtherProjectP95Sec = percentileFloat(otherFinishes, 0.95)
	}
	spanSec := maxEndSec - minStartSec
	if spanSec > 0 {
		metrics.VerifiedJobsPerMin = (float64(metrics.TotalJobs) / spanSec) * 60.0
	}
	return metrics
}

func workerSupportsKey(w WorkerDispatchSnapshot, key WorkerCompatibilityKey) bool {
	for _, k := range w.CompatibleKeys {
		if k.Project == key.Project &&
			k.TrustScope == key.TrustScope &&
			k.LinuxArch == key.LinuxArch &&
			k.Toolchain == key.Toolchain {
			return true
		}
	}
	return false
}

func expectedFinishSec(job ReplayJobRequest, state CacheKnowledgeState) float64 {
	if state == CacheStateWarm {
		return job.WarmExecSec
	}
	return job.ColdExecSec
}

func percentileFloat(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	cp := append([]float64(nil), values...)
	sort.Float64s(cp)
	idx := int(math.Ceil(p*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

// TwoWorkerCrossoverInput evaluates when queuing behind a busy warm worker
// stops beating immediate execution on a free worker (cold or immutable restore).
type TwoWorkerCrossoverInput struct {
	Cohort           string // "fully-cold", "fully-warm", "one-changed-dep"
	WarmExecSec      float64
	ColdExecSec      float64
	RestoreTotalSec  float64 // lookup + transfer + verify + decompress + unpack
	WarmQueueWaitSec float64
}

// TwoWorkerCrossoverDecision reports the winning dispatch action and exact
// wait threshold where warm queuing stops winning (#252).
type TwoWorkerCrossoverDecision struct {
	Cohort                string
	WinningAction         string // "wait-warm", "restore-and-run", "start-cold"
	WaitWarmTotalSec      float64
	RestoreAndRunTotalSec float64
	StartColdTotalSec     float64
	WarmQueueCrossoverSec float64 // max wait_warm before immediate option wins
}

func EvaluateTwoWorkerCrossover(in TwoWorkerCrossoverInput) TwoWorkerCrossoverDecision {
	waitWarm := in.WarmQueueWaitSec + in.WarmExecSec
	restoreRun := in.RestoreTotalSec + in.WarmExecSec
	startCold := in.ColdExecSec

	bestImmediate := math.Min(startCold, restoreRun)
	crossover := bestImmediate - in.WarmExecSec
	if crossover < 0 {
		crossover = 0
	}

	winner := "start-cold"
	bestTotal := startCold
	if restoreRun < bestTotal {
		bestTotal = restoreRun
		winner = "restore-and-run"
	}
	if waitWarm < bestTotal {
		winner = "wait-warm"
	}

	return TwoWorkerCrossoverDecision{
		Cohort:                in.Cohort,
		WinningAction:         winner,
		WaitWarmTotalSec:      waitWarm,
		RestoreAndRunTotalSec: restoreRun,
		StartColdTotalSec:     startCold,
		WarmQueueCrossoverSec: crossover,
	}
}

// ImmutableRestoreObject describes one content-addressed artifact in a manifest.
type ImmutableRestoreObject struct {
	DigestSHA256 string
	Payload      []byte
	MutableScope bool // mutable installed dirs or live writer scopes must NEVER be transferred
}

// ImmutableRestoreReceipt breaks down every phase required by #252 step 3.
type ImmutableRestoreReceipt struct {
	LookupMs            float64
	QueueMs             float64
	TransferMs          float64
	VerifyMs            float64
	DecompressMs        float64
	UnpackMs            float64
	RemainingExecMs     float64
	ObjectsRequested    int
	ObjectsAlreadyLocal int
	ObjectsRestored     int
	TransferredBytes    int64
	WastedRestoreBytes  int64
	FellBackToRebuild   bool
	FallbackReason      string
}

// MaterializeImmutableDeltaRestore transfers ONLY missing digest-verified
// immutable objects into localObjects, refusing mutable live-writer scopes and
// falling back cleanly to origin rebuild on stale/missing/corrupted objects (#252).
func MaterializeImmutableDeltaRestore(
	manifest []ImmutableRestoreObject,
	localObjects map[string][]byte,
	remoteStore map[string][]byte,
	liveWriterMutableScope bool,
) (ImmutableRestoreReceipt, error) {
	rec := ImmutableRestoreReceipt{
		LookupMs:         1.2,
		QueueMs:          0.4,
		ObjectsRequested: len(manifest),
	}
	if liveWriterMutableScope {
		return rec, errors.New("refused restore: installed mutable directories and live writer scopes stay local")
	}

	staged := make(map[string][]byte)
	for _, obj := range manifest {
		if obj.MutableScope {
			return rec, errors.New("refused restore: manifest entry marked mutable")
		}
		if _, exists := localObjects[obj.DigestSHA256]; exists {
			rec.ObjectsAlreadyLocal++
			continue
		}
		raw, ok := remoteStore[obj.DigestSHA256]
		if !ok {
			// Stale or missing object: trigger origin rebuild and account wasted transfer.
			rec.WastedRestoreBytes = rec.TransferredBytes
			rec.FellBackToRebuild = true
			rec.FallbackReason = fmt.Sprintf("missing immutable object %s; falling back to origin rebuild", obj.DigestSHA256)
			rec.RemainingExecMs = 3798.0
			return rec, nil
		}
		rec.TransferredBytes += int64(len(raw))
		rec.TransferMs += float64(len(raw)) / (500.0 * 1024.0) // ~500 MiB/s local link model

		sum := sha256.Sum256(raw)
		got := hex.EncodeToString(sum[:])
		rec.VerifyMs += 0.15
		if got != obj.DigestSHA256 {
			rec.WastedRestoreBytes = rec.TransferredBytes
			rec.FellBackToRebuild = true
			rec.FallbackReason = fmt.Sprintf("digest mismatch for %s (got %s); falling back to origin rebuild", obj.DigestSHA256, got)
			rec.RemainingExecMs = 3798.0
			return rec, nil
		}
		rec.DecompressMs += 0.35
		rec.UnpackMs += 0.45
		staged[obj.DigestSHA256] = append([]byte(nil), raw...)
		rec.ObjectsRestored++
	}

	// Atomically publish verified objects into the local store.
	for k, v := range staged {
		localObjects[k] = v
	}
	rec.RemainingExecMs = 855.0
	return rec, nil
}
