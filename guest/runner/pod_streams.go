package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"time"
)

// Workload-identity-routed Pod logs, previous-attempt logs, exec, and port-forward (#273).
//
// Security & lifetime guarantees:
//   - Every stream (logs, previous logs, follow, exec, port-forward) is scoped strictly
//     to (Owner, PodUID, ContainerName, Attempt).
//   - Deleting and recreating a Pod under the SAME name gives it a new PodUID; any
//     active stream against the old UID terminates cleanly against the old UID and
//     never silently jumps to the replacement Pod or attempt.
//   - Bounded log retention returns ErrLogHistoryExpired when requested history rotated out.
//   - Scoped audit events record access metadata without logging command arguments,
//     stdin/stdout payloads, or secret values.

var (
	ErrLogHistoryExpired = errors.New("requested log history has expired or been rotated out")
	ErrNoPreviousAttempt = errors.New("no previous container attempt available")
	ErrStreamClosedByUID = errors.New("stream closed: target pod UID or attempt ended")
)

type PodLogLine struct {
	Sequence  uint64    `json:"sequence"`
	Timestamp time.Time `json:"timestamp"`
	Stream    string    `json:"stream"` // "stdout" or "stderr"
	Text      string    `json:"text"`
}

type PodLogPolicy struct {
	MaxBytesPerAttempt  int
	MaxRetainedAttempts int
}

func (p PodLogPolicy) withDefaults() PodLogPolicy {
	if p.MaxBytesPerAttempt <= 0 {
		p.MaxBytesPerAttempt = 4 << 20
	}
	if p.MaxRetainedAttempts <= 0 {
		p.MaxRetainedAttempts = 2
	}
	return p
}

type PodLogReadRequest struct {
	Owner         string
	PodUID        string
	ContainerName string
	Attempt       uint32 // 0 selects current attempt (or current-1 when Previous=true)
	Previous      bool
	TailLines     int
	AfterSequence uint64
	SinceTime     *time.Time
}

type PodLogReadResult struct {
	PodUID           string                 `json:"podUID"`
	ContainerName    string                 `json:"containerName"`
	Attempt          uint32                 `json:"attempt"`
	Lines            []PodLogLine           `json:"lines"`
	ExitEvidence     *ContainerExitEvidence `json:"exitEvidence,omitempty"`
	TruncatedBytes   int                    `json:"truncatedBytes,omitempty"`
	EarliestSequence uint64                 `json:"earliestSequence,omitempty"`
}

type PodStreamAuditEvent struct {
	Timestamp     time.Time `json:"timestamp"`
	Owner         string    `json:"owner"`
	PodUID        string    `json:"podUID"`
	ContainerName string    `json:"containerName,omitempty"`
	Attempt       uint32    `json:"attempt,omitempty"`
	Operation     string    `json:"operation"` // logs, logs-previous, logs-follow, exec, port-forward
	Allowed       bool      `json:"allowed"`
	Reason        string    `json:"reason,omitempty"`
}

type PodExecRequest struct {
	Owner         string
	PodUID        string
	ContainerName string
	Attempt       uint32
	Command       []string // Never written to audit logs!
	MaxOutputSize int
}

type PodExecResult struct {
	PodUID        string `json:"podUID"`
	ContainerName string `json:"containerName"`
	Attempt       uint32 `json:"attempt"`
	ExitCode      int32  `json:"exitCode"`
	Stdout        string `json:"stdout"`
	Stderr        string `json:"stderr"`
	Truncated     bool   `json:"truncated,omitempty"`
}

type PodExecRunner func(ctx context.Context, podUID, containerName string, attempt uint32, argv []string) (exitCode int32, stdout, stderr []byte, err error)

type PodPortForwardDialer func(ctx context.Context, podUID string, port int) (net.Conn, error)

type attemptLogBuffer struct {
	attempt        uint32
	lines          []PodLogLine
	bytesUsed      int
	nextSeq        uint64
	earliestSeq    uint64
	truncatedBytes int
	ended          bool
	exitEvidence   *ContainerExitEvidence
	subs           map[uint64]chan PodLogLine
	nextSubID      uint64
}

type containerStreamState struct {
	currentAttempt uint32
	attempts       map[uint32]*attemptLogBuffer
	evictedUpTo    uint32
}

type podStreamRecord struct {
	owner      string
	podUID     string
	podName    string
	ctx        context.Context
	cancel     context.CancelFunc
	deleted    bool
	containers map[string]*containerStreamState
}

// PodStreamRouter routes logs, previous-attempt logs, follow streams, exec, and
// TCP port-forwards strictly by (Owner, PodUID, ContainerName, Attempt).
type PodStreamRouter struct {
	policy  PodLogPolicy
	execFn  PodExecRunner
	dialFn  PodPortForwardDialer
	now     func() time.Time
	mu      sync.Mutex
	pods    map[string]*podStreamRecord // key: podUID
	audits  []PodStreamAuditEvent
	maxLogs int
}

func NewPodStreamRouter(policy PodLogPolicy, execFn PodExecRunner, dialFn PodPortForwardDialer) *PodStreamRouter {
	return &PodStreamRouter{
		policy:  policy.withDefaults(),
		execFn:  execFn,
		dialFn:  dialFn,
		now:     func() time.Time { return time.Now().UTC() },
		pods:    make(map[string]*podStreamRecord),
		maxLogs: 2048,
	}
}

func (r *PodStreamRouter) RegisterPod(owner, podUID, podName string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.pods[podUID]; exists {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.pods[podUID] = &podStreamRecord{
		owner:      owner,
		podUID:     podUID,
		podName:    podName,
		ctx:        ctx,
		cancel:     cancel,
		containers: make(map[string]*containerStreamState),
	}
}

// DeletePod terminates all open log follow, exec, and port-forward streams bound to podUID.
func (r *PodStreamRouter) DeletePod(owner, podUID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.pods[podUID]
	if !ok {
		return nil
	}
	if rec.owner != owner {
		return ErrUnauthorizedOwner
	}
	rec.deleted = true
	rec.cancel()
	for _, cs := range rec.containers {
		for _, ab := range cs.attempts {
			ab.ended = true
			for id, ch := range ab.subs {
				close(ch)
				delete(ab.subs, id)
			}
		}
	}
	delete(r.pods, podUID)
	return nil
}

// StartContainerAttempt initializes bounded log storage for a container attempt and
// rotates out older attempts exceeding policy.MaxRetainedAttempts.
func (r *PodStreamRouter) StartContainerAttempt(owner, podUID, containerName string, attempt uint32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.pods[podUID]
	if !ok {
		return ErrPodNotFound
	}
	if rec.owner != owner {
		return ErrUnauthorizedOwner
	}
	cs, ok := rec.containers[containerName]
	if !ok {
		cs = &containerStreamState{attempts: make(map[uint32]*attemptLogBuffer)}
		rec.containers[containerName] = cs
	}
	cs.currentAttempt = attempt
	cs.attempts[attempt] = &attemptLogBuffer{
		attempt: attempt,
		nextSeq: 1,
		subs:    make(map[uint64]chan PodLogLine),
	}
	// Evict oldest attempts past MaxRetainedAttempts.
	if len(cs.attempts) > r.policy.MaxRetainedAttempts {
		keys := make([]uint32, 0, len(cs.attempts))
		for k := range cs.attempts {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for len(keys) > r.policy.MaxRetainedAttempts {
			oldest := keys[0]
			keys = keys[1:]
			if ab := cs.attempts[oldest]; ab != nil {
				for id, ch := range ab.subs {
					close(ch)
					delete(ab.subs, id)
				}
			}
			delete(cs.attempts, oldest)
			if oldest > cs.evictedUpTo {
				cs.evictedUpTo = oldest
			}
		}
	}
	return nil
}

// AppendLog appends one timestamped line to a specific container attempt, enforcing MaxBytesPerAttempt.
func (r *PodStreamRouter) AppendLog(owner, podUID, containerName string, attempt uint32, stream, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.pods[podUID]
	if !ok {
		return ErrPodNotFound
	}
	if rec.owner != owner {
		return ErrUnauthorizedOwner
	}
	cs := rec.containers[containerName]
	if cs == nil {
		return ErrContainerNotFound
	}
	ab := cs.attempts[attempt]
	if ab == nil || ab.ended {
		return ErrStreamClosedByUID
	}

	line := PodLogLine{
		Sequence:  ab.nextSeq,
		Timestamp: r.now(),
		Stream:    stream,
		Text:      text,
	}
	ab.nextSeq++
	if ab.earliestSeq == 0 {
		ab.earliestSeq = line.Sequence
	}
	lineBytes := len(text) + len(stream) + 32
	ab.lines = append(ab.lines, line)
	ab.bytesUsed += lineBytes

	for ab.bytesUsed > r.policy.MaxBytesPerAttempt && len(ab.lines) > 1 {
		dropped := ab.lines[0]
		ab.lines = ab.lines[1:]
		droppedBytes := len(dropped.Text) + len(dropped.Stream) + 32
		ab.bytesUsed -= droppedBytes
		ab.truncatedBytes += droppedBytes
		ab.earliestSeq = ab.lines[0].Sequence
	}

	for _, ch := range ab.subs {
		select {
		case ch <- line:
		default:
			// Bounded per-subscriber buffer prevents slow reader from stalling logging.
		}
	}
	return nil
}

// FinishContainerAttempt marks an attempt ended with exit evidence and closes its follow subscribers.
func (r *PodStreamRouter) FinishContainerAttempt(owner, podUID, containerName string, attempt uint32, exitEv ContainerExitEvidence) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.pods[podUID]
	if !ok {
		return ErrPodNotFound
	}
	if rec.owner != owner {
		return ErrUnauthorizedOwner
	}
	cs := rec.containers[containerName]
	if cs == nil {
		return ErrContainerNotFound
	}
	ab := cs.attempts[attempt]
	if ab == nil {
		return ErrLogHistoryExpired
	}
	evCopy := exitEv
	ab.ended = true
	ab.exitEvidence = &evCopy
	for id, ch := range ab.subs {
		close(ch)
		delete(ab.subs, id)
	}
	return nil
}

// ReadLogs returns bounded logs for the current or previous attempt, failing explicitly with
// ErrLogHistoryExpired if requested history has rotated out.
func (r *PodStreamRouter) ReadLogs(req PodLogReadRequest) (PodLogReadResult, error) {
	op := "logs"
	if req.Previous {
		op = "logs-previous"
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.pods[req.PodUID]
	if !ok {
		r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, req.Attempt, op, false, "pod not found")
		return PodLogReadResult{}, ErrPodNotFound
	}
	if rec.owner != req.Owner {
		r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, req.Attempt, op, false, "unauthorized owner")
		return PodLogReadResult{}, ErrUnauthorizedOwner
	}
	cs := rec.containers[req.ContainerName]
	if cs == nil {
		r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, req.Attempt, op, false, "container not found")
		return PodLogReadResult{}, ErrContainerNotFound
	}

	targetAttempt := req.Attempt
	if targetAttempt == 0 {
		if req.Previous {
			if cs.currentAttempt <= 1 {
				r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, 0, op, false, "no previous attempt")
				return PodLogReadResult{}, ErrNoPreviousAttempt
			}
			targetAttempt = cs.currentAttempt - 1
		} else {
			targetAttempt = cs.currentAttempt
		}
	}

	ab, ok := cs.attempts[targetAttempt]
	if !ok {
		if targetAttempt <= cs.evictedUpTo {
			r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, targetAttempt, op, false, "expired")
			return PodLogReadResult{}, ErrLogHistoryExpired
		}
		r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, targetAttempt, op, false, "attempt not found")
		return PodLogReadResult{}, ErrNoPreviousAttempt
	}

	if req.AfterSequence > 0 && ab.earliestSeq > 0 && req.AfterSequence+1 < ab.earliestSeq {
		r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, targetAttempt, op, false, "sequence rotated out")
		return PodLogReadResult{}, ErrLogHistoryExpired
	}

	filtered := make([]PodLogLine, 0, len(ab.lines))
	for _, line := range ab.lines {
		if req.AfterSequence > 0 && line.Sequence <= req.AfterSequence {
			continue
		}
		if req.SinceTime != nil && line.Timestamp.Before(*req.SinceTime) {
			continue
		}
		filtered = append(filtered, line)
	}
	if req.TailLines > 0 && len(filtered) > req.TailLines {
		filtered = filtered[len(filtered)-req.TailLines:]
	}

	r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, targetAttempt, op, true, "")
	return PodLogReadResult{
		PodUID:           req.PodUID,
		ContainerName:    req.ContainerName,
		Attempt:          targetAttempt,
		Lines:            filtered,
		ExitEvidence:     ab.exitEvidence,
		TruncatedBytes:   ab.truncatedBytes,
		EarliestSequence: ab.earliestSeq,
	}, nil
}

// FollowLogs streams buffered + live lines for ONE pinned (Owner, PodUID, ContainerName, Attempt)
// without duplicates on reconnect (AfterSequence) and without silently jumping to a new attempt/UID.
func (r *PodStreamRouter) FollowLogs(ctx context.Context, req PodLogReadRequest) (<-chan PodLogLine, uint32, error) {
	r.mu.Lock()
	rec, ok := r.pods[req.PodUID]
	if !ok {
		r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, req.Attempt, "logs-follow", false, "pod not found")
		r.mu.Unlock()
		return nil, 0, ErrPodNotFound
	}
	if rec.owner != req.Owner {
		r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, req.Attempt, "logs-follow", false, "unauthorized owner")
		r.mu.Unlock()
		return nil, 0, ErrUnauthorizedOwner
	}
	cs := rec.containers[req.ContainerName]
	if cs == nil {
		r.mu.Unlock()
		return nil, 0, ErrContainerNotFound
	}
	attempt := req.Attempt
	if attempt == 0 {
		attempt = cs.currentAttempt
	}
	ab, ok := cs.attempts[attempt]
	if !ok {
		r.mu.Unlock()
		if attempt <= cs.evictedUpTo {
			return nil, 0, ErrLogHistoryExpired
		}
		return nil, 0, ErrNoPreviousAttempt
	}

	// Snapshot backlog past AfterSequence before subscribing to live lines.
	var backlog []PodLogLine
	for _, line := range ab.lines {
		if req.AfterSequence > 0 && line.Sequence <= req.AfterSequence {
			continue
		}
		backlog = append(backlog, line)
	}
	if req.TailLines > 0 && len(backlog) > req.TailLines {
		backlog = backlog[len(backlog)-req.TailLines:]
	}

	out := make(chan PodLogLine, len(backlog)+64)
	for _, line := range backlog {
		out <- line
	}

	r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, attempt, "logs-follow", true, "")
	if ab.ended {
		close(out)
		r.mu.Unlock()
		return out, attempt, nil
	}

	ab.nextSubID++
	subID := ab.nextSubID
	liveCh := make(chan PodLogLine, 64)
	ab.subs[subID] = liveCh
	podCtx := rec.ctx
	r.mu.Unlock()

	go func() {
		defer close(out)
		defer func() {
			r.mu.Lock()
			if curRec := r.pods[req.PodUID]; curRec != nil {
				if curCS := curRec.containers[req.ContainerName]; curCS != nil {
					if curAB := curCS.attempts[attempt]; curAB != nil {
						delete(curAB.subs, subID)
					}
				}
			}
			r.mu.Unlock()
		}()
		var lastSeq uint64
		if len(backlog) > 0 {
			lastSeq = backlog[len(backlog)-1].Sequence
		} else {
			lastSeq = req.AfterSequence
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-podCtx.Done():
				return
			case line, open := <-liveCh:
				if !open {
					return
				}
				if line.Sequence <= lastSeq {
					continue
				}
				lastSeq = line.Sequence
				select {
				case out <- line:
				case <-ctx.Done():
					return
				case <-podCtx.Done():
					return
				}
			}
		}
	}()
	return out, attempt, nil
}

// Exec runs a noninteractive command inside the authorized (Owner, PodUID, ContainerName, Attempt).
// Audit events record access metadata ONLY — never logging command argv or secret values.
func (r *PodStreamRouter) Exec(ctx context.Context, req PodExecRequest) (PodExecResult, error) {
	if r.execFn == nil {
		return PodExecResult{}, errors.New("exec runner not configured")
	}
	r.mu.Lock()
	rec, ok := r.pods[req.PodUID]
	if !ok {
		r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, req.Attempt, "exec", false, "pod not found")
		r.mu.Unlock()
		return PodExecResult{}, ErrPodNotFound
	}
	if rec.owner != req.Owner {
		r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, req.Attempt, "exec", false, "unauthorized owner")
		r.mu.Unlock()
		return PodExecResult{}, ErrUnauthorizedOwner
	}
	cs := rec.containers[req.ContainerName]
	if cs == nil {
		r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, req.Attempt, "exec", false, "container not found")
		r.mu.Unlock()
		return PodExecResult{}, ErrContainerNotFound
	}
	attempt := req.Attempt
	if attempt == 0 {
		attempt = cs.currentAttempt
	}
	podCtx := rec.ctx
	r.recordAuditLocked(req.Owner, req.PodUID, req.ContainerName, attempt, "exec", true, "")
	r.mu.Unlock()

	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopPod := context.AfterFunc(podCtx, cancel)
	defer stopPod()

	exitCode, stdout, stderr, err := r.execFn(execCtx, req.PodUID, req.ContainerName, attempt, req.Command)
	if err != nil {
		if podCtx.Err() != nil {
			return PodExecResult{}, ErrStreamClosedByUID
		}
		return PodExecResult{}, err
	}
	capBytes := req.MaxOutputSize
	if capBytes <= 0 {
		capBytes = 1 << 20
	}
	truncated := false
	if len(stdout) > capBytes {
		stdout = stdout[:capBytes]
		truncated = true
	}
	if len(stderr) > capBytes {
		stderr = stderr[:capBytes]
		truncated = true
	}
	return PodExecResult{
		PodUID:        req.PodUID,
		ContainerName: req.ContainerName,
		Attempt:       attempt,
		ExitCode:      exitCode,
		Stdout:        string(stdout),
		Stderr:        string(stderr),
		Truncated:     truncated,
	}, nil
}

// PortForward bridges clientConn to the authorized Pod UID's target port, propagating
// cancellation, TCP CloseWrite half-close, and bounded copy backpressure, and ending
// immediately if the original Pod UID is deleted.
func (r *PodStreamRouter) PortForward(ctx context.Context, owner, podUID string, targetPort int, clientConn net.Conn) error {
	if r.dialFn == nil {
		return errors.New("port-forward dialer not configured")
	}
	r.mu.Lock()
	rec, ok := r.pods[podUID]
	if !ok {
		r.recordAuditLocked(owner, podUID, "", 0, "port-forward", false, "pod not found")
		r.mu.Unlock()
		return ErrPodNotFound
	}
	if rec.owner != owner {
		r.recordAuditLocked(owner, podUID, "", 0, "port-forward", false, "unauthorized owner")
		r.mu.Unlock()
		return ErrUnauthorizedOwner
	}
	podCtx := rec.ctx
	r.recordAuditLocked(owner, podUID, "", 0, "port-forward", true, fmt.Sprintf("port=%d", targetPort))
	r.mu.Unlock()

	pfCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopPod := context.AfterFunc(podCtx, cancel)
	defer stopPod()

	backendConn, err := r.dialFn(pfCtx, podUID, targetPort)
	if err != nil {
		return err
	}
	defer backendConn.Close()

	// Cancel / Pod-deletion closes both ends immediately to unblock active reads.
	stopClose := context.AfterFunc(pfCtx, func() {
		_ = clientConn.Close()
		_ = backendConn.Close()
	})
	defer stopClose()

	type halfCloser interface {
		CloseWrite() error
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		_, _ = io.CopyBuffer(backendConn, clientConn, buf)
		if hc, ok := backendConn.(halfCloser); ok {
			_ = hc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		_, _ = io.CopyBuffer(clientConn, backendConn, buf)
		if hc, ok := clientConn.(halfCloser); ok {
			_ = hc.CloseWrite()
		}
	}()
	wg.Wait()
	if podCtx.Err() != nil {
		return ErrStreamClosedByUID
	}
	return nil
}

func (r *PodStreamRouter) AuditEvents() []PodStreamAuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]PodStreamAuditEvent, len(r.audits))
	copy(out, r.audits)
	return out
}

func (r *PodStreamRouter) recordAuditLocked(owner, podUID, container string, attempt uint32, op string, allowed bool, reason string) {
	if len(r.audits) >= r.maxLogs {
		r.audits = r.audits[1:]
	}
	r.audits = append(r.audits, PodStreamAuditEvent{
		Timestamp:     r.now(),
		Owner:         owner,
		PodUID:        podUID,
		ContainerName: container,
		Attempt:       attempt,
		Operation:     op,
		Allowed:       allowed,
		Reason:        reason,
	})
}
