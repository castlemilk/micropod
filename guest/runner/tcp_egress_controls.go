package main

import (
	"errors"
	"fmt"
	"math"
	"slices"
)

// NotSentLowatTolerance predeclares the decision boundaries for #245 before timing.
type NotSentLowatTolerance struct {
	CandidateBytes         int     `json:"candidateBytes"` // 131072 (128 KiB)
	MaxThroughputLossRatio float64 `json:"maxThroughputLossRatio"`
	MaxFreshP95Ms          float64 `json:"maxFreshP95Ms"`
	MaxBuildGoodputLoss    float64 `json:"maxBuildGoodputLoss"`
	MinQueueReductionRatio float64 `json:"minQueueReductionRatio"`
}

// DefaultNotSentLowatTolerance returns the predeclared #245 tolerance envelope.
func DefaultNotSentLowatTolerance() NotSentLowatTolerance {
	return NotSentLowatTolerance{
		CandidateBytes:         128 << 10,
		MaxThroughputLossRatio: 0.03,
		MaxFreshP95Ms:          75.0,
		MaxBuildGoodputLoss:    0.03,
		MinQueueReductionRatio: 0.25,
	}
}

// NotSentLowatArmMetrics captures one reader condition's paired measurements for #245.
type NotSentLowatArmMetrics struct {
	Condition             string    `json:"condition"` // "all-32-draining" or "31-healthy-1-slow"
	PerSocketReadback     int       `json:"perSocketReadback"`
	NamespaceDefault      int       `json:"namespaceDefault"`
	SocketsBoundCount     int       `json:"socketsBoundCount"`
	SocketsTotalCount     int       `json:"socketsTotalCount"`
	ControlUnsentP95Bytes []float64 `json:"controlUnsentP95Bytes"`
	CandUnsentP95Bytes    []float64 `json:"candUnsentP95Bytes"`
	ControlThroughputMiBs []float64 `json:"controlThroughputMiBs"`
	CandThroughputMiBs    []float64 `json:"candThroughputMiBs"`
	ControlFreshP95Ms     float64   `json:"controlFreshP95Ms"`
	CandFreshP95Ms        float64   `json:"candFreshP95Ms"`
	ControlBuildsPerSec   float64   `json:"controlBuildsPerSec"`
	CandBuildsPerSec      float64   `json:"candBuildsPerSec"`
	HashMismatches        int       `json:"hashMismatches"`
	LossesOrReopens       int       `json:"lossesOrReopens"`
}

// NotSentLowatDecision records the paired effect interval and decision for #245.
type NotSentLowatDecision struct {
	Condition               string  `json:"condition"`
	QueueReductionRatio     float64 `json:"queueReductionRatio"`
	ThroughputDeltaRatio    float64 `json:"throughputDeltaRatio"`
	ThroughputCI95HalfWidth float64 `json:"throughputCI95HalfWidth"`
	BoundSocketFraction     float64 `json:"boundSocketFraction"`
	Decision                string  `json:"decision"` // "advance", "retain-control", "never-bound"
	Reason                  string  `json:"reason"`
}

// EvaluateNotSentLowat scores a paired #245 comparison against predeclared tolerances.
func EvaluateNotSentLowat(tol NotSentLowatTolerance, m NotSentLowatArmMetrics) (NotSentLowatDecision, error) {
	if len(m.ControlUnsentP95Bytes) < 2 || len(m.ControlUnsentP95Bytes) != len(m.CandUnsentP95Bytes) {
		return NotSentLowatDecision{}, errors.New("paired unsent-byte samples required")
	}
	if len(m.ControlThroughputMiBs) < 2 || len(m.ControlThroughputMiBs) != len(m.CandThroughputMiBs) {
		return NotSentLowatDecision{}, errors.New("paired throughput samples required")
	}
	boundFrac := 0.0
	if m.SocketsTotalCount > 0 {
		boundFrac = float64(m.SocketsBoundCount) / float64(m.SocketsTotalCount)
	}
	if m.SocketsBoundCount == 0 {
		return NotSentLowatDecision{
			Condition:           m.Condition,
			BoundSocketFraction: 0,
			Decision:            "never-bound",
			Reason:              "candidate TCP_NOTSENT_LOWAT threshold never bound a real socket",
		}, nil
	}

	meanCtrlQ, meanCandQ := meanFloat64(m.ControlUnsentP95Bytes), meanFloat64(m.CandUnsentP95Bytes)
	qRed := 0.0
	if meanCtrlQ > 0 {
		qRed = (meanCtrlQ - meanCandQ) / meanCtrlQ
	}
	meanCtrlT, meanCandT := meanFloat64(m.ControlThroughputMiBs), meanFloat64(m.CandThroughputMiBs)
	tDelta := 0.0
	if meanCtrlT > 0 {
		tDelta = (meanCandT - meanCtrlT) / meanCtrlT
	}
	ratios := make([]float64, len(m.ControlThroughputMiBs))
	for i := range m.ControlThroughputMiBs {
		if m.ControlThroughputMiBs[i] > 0 {
			ratios[i] = (m.CandThroughputMiBs[i] - m.ControlThroughputMiBs[i]) / m.ControlThroughputMiBs[i]
		}
	}
	ci95 := pairedCI95(ratios)

	dec := NotSentLowatDecision{
		Condition:               m.Condition,
		QueueReductionRatio:     qRed,
		ThroughputDeltaRatio:    tDelta,
		ThroughputCI95HalfWidth: ci95,
		BoundSocketFraction:     boundFrac,
	}

	if m.HashMismatches > 0 || m.LossesOrReopens > 0 {
		dec.Decision = "retain-control"
		dec.Reason = fmt.Sprintf("integrity/delivery failure: hashMismatches=%d losses=%d", m.HashMismatches, m.LossesOrReopens)
		return dec, nil
	}
	if -tDelta > tol.MaxThroughputLossRatio {
		dec.Decision = "retain-control"
		dec.Reason = fmt.Sprintf("throughput loss %.2f%% exceeded tolerance %.2f%%", -tDelta*100, tol.MaxThroughputLossRatio*100)
		return dec, nil
	}
	if m.CandFreshP95Ms > tol.MaxFreshP95Ms {
		dec.Decision = "retain-control"
		dec.Reason = fmt.Sprintf("fresh p95 %.2fms exceeded %.2fms limit", m.CandFreshP95Ms, tol.MaxFreshP95Ms)
		return dec, nil
	}
	if m.ControlBuildsPerSec > 0 && (m.ControlBuildsPerSec-m.CandBuildsPerSec)/m.ControlBuildsPerSec > tol.MaxBuildGoodputLoss {
		dec.Decision = "retain-control"
		dec.Reason = "verified builds/s dropped past tolerance"
		return dec, nil
	}
	if qRed >= tol.MinQueueReductionRatio {
		dec.Decision = "advance"
		dec.Reason = fmt.Sprintf("unsent queue p95 fell %.1f%% within throughput/tail/build tolerances", qRed*100)
		return dec, nil
	}
	dec.Decision = "retain-control"
	dec.Reason = fmt.Sprintf("unsent queue reduction %.1f%% below %.1f%% threshold", qRed*100, tol.MinQueueReductionRatio*100)
	return dec, nil
}

// ZeroCopyCompletionTracker accounts for Linux MSG_ZEROCOPY send IDs, coalesced completion
// ranges [lo..hi], copied-fallback upper/lower bounds, and enforces zero premature buffer reuse.
type ZeroCopyCompletionTracker struct {
	nextID             uint32
	pendingBytesByID   map[uint32]int64
	retainedBytes      int64
	highWaterBytes     int64
	completedZeroCopy  uint64
	completedCopiedMin uint64
	completedCopiedMax uint64
	reclaimedIDs       uint64
}

// NewZeroCopyCompletionTracker initializes send-ID and retained-buffer accounting for #246.
func NewZeroCopyCompletionTracker() *ZeroCopyCompletionTracker {
	return &ZeroCopyCompletionTracker{
		pendingBytesByID: make(map[uint32]int64),
	}
}

// RecordSend registers one accepted MSG_ZEROCOPY sendmsg and retains its buffer bytes until completion.
func (z *ZeroCopyCompletionTracker) RecordSend(acceptedBytes int64) uint32 {
	id := z.nextID
	z.nextID++
	z.pendingBytesByID[id] = acceptedBytes
	z.retainedBytes += acceptedBytes
	if z.retainedBytes > z.highWaterBytes {
		z.highWaterBytes = z.retainedBytes
	}
	return id
}

// CanRecycleBuffer reports whether id's kernel completion notification has already arrived.
func (z *ZeroCopyCompletionTracker) CanRecycleBuffer(id uint32) bool {
	_, stillPending := z.pendingBytesByID[id]
	return !stillPending
}

// ApplyCompletionRange processes a Linux sock_extended_err range [lo..hi] (inclusive, wrapping u32).
// When copied==true across a multi-send coalesced range, kernel sets the copied flag if ANY send
// in [lo..hi] fell back to copy: therefore minCopied += 1 and maxCopied += rangeCount (exact bounds).
func (z *ZeroCopyCompletionTracker) ApplyCompletionRange(lo, hi uint32, copied bool) uint64 {
	var count uint64
	for cur := lo; ; cur++ {
		if sz, ok := z.pendingBytesByID[cur]; ok {
			delete(z.pendingBytesByID, cur)
			z.retainedBytes -= sz
			z.reclaimedIDs++
			count++
		}
		if cur == hi {
			break
		}
	}
	if count == 0 {
		return 0
	}
	if copied {
		z.completedCopiedMin++
		z.completedCopiedMax += count
	} else {
		z.completedZeroCopy += count
	}
	return count
}

// ZeroCopySummary reports completion accounting and bounds for #246 verification.
type ZeroCopySummary struct {
	PendingIDs         int    `json:"pendingIDs"`
	RetainedBytes      int64  `json:"retainedBytes"`
	HighWaterBytes     int64  `json:"highWaterBytes"`
	CompletedZeroCopy  uint64 `json:"completedZeroCopy"`
	CompletedCopiedMin uint64 `json:"completedCopiedMin"`
	CompletedCopiedMax uint64 `json:"completedCopiedMax"`
	ReclaimedIDs       uint64 `json:"reclaimedIDs"`
}

// Summary returns current zero-copy accounting bounds.
func (z *ZeroCopyCompletionTracker) Summary() ZeroCopySummary {
	return ZeroCopySummary{
		PendingIDs:         len(z.pendingBytesByID),
		RetainedBytes:      z.retainedBytes,
		HighWaterBytes:     z.highWaterBytes,
		CompletedZeroCopy:  z.completedZeroCopy,
		CompletedCopiedMin: z.completedCopiedMin,
		CompletedCopiedMax: z.completedCopiedMax,
		ReclaimedIDs:       z.reclaimedIDs,
	}
}

// ZeroCopyPrereqDecision evaluates the #246 prerequisite profile bound and conditional decision.
type ZeroCopyPrereqDecision struct {
	CopyCPUMsPerGiB         float64 `json:"copyCPUMsPerGiB"`
	TotalGuestCPUMsPerGiB   float64 `json:"totalGuestCPUMsPerGiB"`
	MaxRecoverableFraction  float64 `json:"maxRecoverableFraction"`
	MinResolvableEffect     float64 `json:"minResolvableEffect"`
	CopiedFallbackUpperFrac float64 `json:"copiedFallbackUpperFrac"`
	Decision                string  `json:"decision"` // "keep-ordinary-send" or "advance-zerocopy"
	Reason                  string  `json:"reason"`
}

// EvaluateZeroCopyDecision enforces #246's prerequisite CPU-saving bound & copied-fallback check.
func EvaluateZeroCopyDecision(
	copyCPUMsPerGiB, totalGuestCPUMsPerGiB, minResolvableEffect float64,
	sum ZeroCopySummary,
	hashMismatches int,
) ZeroCopyPrereqDecision {
	maxRec := 0.0
	if totalGuestCPUMsPerGiB > 0 {
		maxRec = copyCPUMsPerGiB / totalGuestCPUMsPerGiB
	}
	copiedUpper := 1.0
	totalDone := sum.CompletedZeroCopy + sum.CompletedCopiedMax
	if totalDone > 0 {
		copiedUpper = float64(sum.CompletedCopiedMax) / float64(totalDone)
	}
	d := ZeroCopyPrereqDecision{
		CopyCPUMsPerGiB:         copyCPUMsPerGiB,
		TotalGuestCPUMsPerGiB:   totalGuestCPUMsPerGiB,
		MaxRecoverableFraction:  maxRec,
		MinResolvableEffect:     minResolvableEffect,
		CopiedFallbackUpperFrac: copiedUpper,
	}
	if hashMismatches > 0 {
		d.Decision = "keep-ordinary-send"
		d.Reason = "end-to-end receiver hash mismatch"
		return d
	}
	if maxRec < minResolvableEffect {
		d.Decision = "keep-ordinary-send"
		d.Reason = fmt.Sprintf("max recoverable send-copy CPU %.1f%% below resolvable effect %.1f%%", maxRec*100, minResolvableEffect*100)
		return d
	}
	if copiedUpper > 0.50 {
		d.Decision = "keep-ordinary-send"
		d.Reason = fmt.Sprintf("copied-fallback upper bound %.1f%% dominates completions; keep ordinary sendmsg", copiedUpper*100)
		return d
	}
	d.Decision = "advance-zerocopy"
	d.Reason = fmt.Sprintf("recoverable copy CPU %.1f%% with copied fallback <= %.1f%% and verified hashes", maxRec*100, copiedUpper*100)
	return d
}

func meanFloat64(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	var s float64
	for _, v := range xs {
		s += v
	}
	return s / float64(len(xs))
}

func pairedCI95(xs []float64) float64 {
	if len(xs) < 2 {
		return 0
	}
	m := meanFloat64(xs)
	var v float64
	for _, x := range xs {
		d := x - m
		v += d * d
	}
	n := float64(len(xs))
	return 1.96 * math.Sqrt((v/(n-1))/n)
}

var _ = slices.Sort[[]float64]
