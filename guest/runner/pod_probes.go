package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Startup, readiness, and liveness probe execution for externally managed Pods (#271).
//
// Controller ownership boundary:
//   - Externally managed Pods MUST run with Micropod's guest Docker restart policy
//     set to ExternalPodGuestRestartPolicy ("no") so docker_restart_linux.go never
//     races the external node agent.
//   - Micropod executes probes directly against the workload's network context
//     (HTTP/TCP without any in-image shell or wget) or via exec argv, enforces
//     startup gating, cancels probes on termination/replacement, and emits at most
//     one attempt-scoped restart decision per failed attempt for the external policy owner.

const (
	ExternalPodGuestRestartPolicy = "no"
	maxProbeOutputBytes           = 4096
	defaultMaxConcurrentProbes    = 32
)

var (
	ErrUnsupportedProbeAction = errors.New("unsupported probe action")
	ErrProbeTargetNotFound    = errors.New("probe target not registered")
)

type ProbeKind string

const (
	ProbeKindStartup   ProbeKind = "startup"
	ProbeKindReadiness ProbeKind = "readiness"
	ProbeKindLiveness  ProbeKind = "liveness"
)

type ProbeActionKind string

const (
	ProbeActionHTTPGet   ProbeActionKind = "httpGet"
	ProbeActionTCPSocket ProbeActionKind = "tcpSocket"
	ProbeActionExec      ProbeActionKind = "exec"
)

// SupportedProbeActions advertises the exact probe action types this node runner supports.
func SupportedProbeActions() []string {
	return []string{
		string(ProbeActionHTTPGet),
		string(ProbeActionTCPSocket),
		string(ProbeActionExec),
	}
}

type ProbeHTTPGetAction struct {
	Scheme  string            `json:"scheme,omitempty"` // "http" (default) or "https"
	Host    string            `json:"host,omitempty"`   // defaults to PodIP
	Port    int               `json:"port"`
	Path    string            `json:"path,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

type ProbeTCPSocketAction struct {
	Host string `json:"host,omitempty"` // defaults to PodIP
	Port int    `json:"port"`
}

type ProbeExecAction struct {
	Command []string `json:"command"`
}

// ProbeSpec configures one Kubernetes-compatible startup, readiness, or liveness probe.
type ProbeSpec struct {
	ActionKind       ProbeActionKind       `json:"actionKind"`
	HTTPGet          *ProbeHTTPGetAction   `json:"httpGet,omitempty"`
	TCPSocket        *ProbeTCPSocketAction `json:"tcpSocket,omitempty"`
	Exec             *ProbeExecAction      `json:"exec,omitempty"`
	InitialDelay     time.Duration         `json:"initialDelay"`
	Period           time.Duration         `json:"period"`
	Timeout          time.Duration         `json:"timeout"`
	SuccessThreshold int                   `json:"successThreshold"`
	FailureThreshold int                   `json:"failureThreshold"`
}

func (p *ProbeSpec) normalizeAndValidate(kind ProbeKind) error {
	if p == nil {
		return nil
	}
	switch p.ActionKind {
	case ProbeActionHTTPGet:
		if p.HTTPGet == nil || p.HTTPGet.Port <= 0 || p.HTTPGet.Port > 65535 {
			return fmt.Errorf("%s httpGet probe requires valid port", kind)
		}
		if p.HTTPGet.Scheme == "" {
			p.HTTPGet.Scheme = "http"
		}
		if p.HTTPGet.Path == "" {
			p.HTTPGet.Path = "/"
		}
	case ProbeActionTCPSocket:
		if p.TCPSocket == nil || p.TCPSocket.Port <= 0 || p.TCPSocket.Port > 65535 {
			return fmt.Errorf("%s tcpSocket probe requires valid port", kind)
		}
	case ProbeActionExec:
		if p.Exec == nil || len(p.Exec.Command) == 0 || p.Exec.Command[0] == "" {
			return fmt.Errorf("%s exec probe requires non-empty command argv", kind)
		}
	default:
		return fmt.Errorf("%w: %q (supported: %s)", ErrUnsupportedProbeAction, p.ActionKind, strings.Join(SupportedProbeActions(), ", "))
	}
	if p.Period <= 0 {
		p.Period = 10 * time.Second
	}
	if p.Timeout <= 0 {
		p.Timeout = time.Second
	}
	if p.SuccessThreshold <= 0 {
		p.SuccessThreshold = 1
	}
	if (kind == ProbeKindStartup || kind == ProbeKindLiveness) && p.SuccessThreshold != 1 {
		p.SuccessThreshold = 1
	}
	if p.FailureThreshold <= 0 {
		p.FailureThreshold = 3
	}
	return nil
}

// PodContainerProbes bundles all probes for one container attempt.
type PodContainerProbes struct {
	Owner         string
	PodUID        string
	ContainerName string
	Attempt       uint32
	PodIP         string
	StartedAt     time.Time
	Startup       *ProbeSpec
	Readiness     *ProbeSpec
	Liveness      *ProbeSpec
}

// ProbeExecutionOutcome is the result of a single probe execution bound to one attempt.
type ProbeExecutionOutcome struct {
	Owner         string        `json:"owner"`
	PodUID        string        `json:"podUID"`
	ContainerName string        `json:"containerName"`
	Attempt       uint32        `json:"attempt"`
	Kind          ProbeKind     `json:"kind"`
	Succeeded     bool          `json:"succeeded"`
	ExitCode      int32         `json:"exitCode,omitempty"`
	Duration      time.Duration `json:"duration"`
	Output        string        `json:"output,omitempty"`
	ObservedAt    time.Time     `json:"observedAt"`
}

// ProbeRestartDecision is emitted at most once per failed attempt for the external controller.
type ProbeRestartDecision struct {
	Owner         string    `json:"owner"`
	PodUID        string    `json:"podUID"`
	ContainerName string    `json:"containerName"`
	Attempt       uint32    `json:"attempt"`
	PolicyOwner   string    `json:"policyOwner"`
	Reason        string    `json:"reason"`
	DecidedAt     time.Time `json:"decidedAt"`
}

// ProbeTransition records one state transition or probe evaluation for audit/diagnostics.
type ProbeTransition struct {
	Timestamp        time.Time     `json:"timestamp"`
	PodUID           string        `json:"podUID"`
	ContainerName    string        `json:"containerName"`
	Attempt          uint32        `json:"attempt"`
	Kind             ProbeKind     `json:"kind"`
	Succeeded        bool          `json:"succeeded"`
	Duration         time.Duration `json:"duration"`
	StartupCompleted bool          `json:"startupCompleted"`
	Ready            bool          `json:"ready"`
	RestartTriggered bool          `json:"restartTriggered"`
	Message          string        `json:"message,omitempty"`
}

// ProbeContainerState summarizes the current probe state of one container attempt.
type ProbeContainerState struct {
	Owner            string    `json:"owner"`
	PodUID           string    `json:"podUID"`
	ContainerName    string    `json:"containerName"`
	Attempt          uint32    `json:"attempt"`
	StartupCompleted bool      `json:"startupCompleted"`
	Ready            bool      `json:"ready"`
	RestartRequested bool      `json:"restartRequested"`
	RestartReason    string    `json:"restartReason,omitempty"`
	LastUpdated      time.Time `json:"lastUpdated"`
}

// ProbeExecFunc executes an exec probe command inside the container honoring ctx timeout.
type ProbeExecFunc func(ctx context.Context, target PodContainerProbes, argv []string) (exitCode int32, output string, err error)

type probeAttemptEntry struct {
	cfg              PodContainerProbes
	ctx              context.Context
	cancel           context.CancelFunc
	startupDone      bool
	ready            bool
	restartRequested bool
	restartReason    string

	startupSucc   int
	startupFail   int
	readinessSucc int
	readinessFail int
	livenessSucc  int
	livenessFail  int

	lastUpdated time.Time
}

// PodProbeManager manages startup, readiness, and liveness probes for externally managed Pods.
type PodProbeManager struct {
	execFn          ProbeExecFunc
	sem             chan struct{}
	now             func() time.Time
	onRestart       func(ProbeRestartDecision)
	maxTransitions  int
	httpDialContext func(ctx context.Context, network, addr string) (net.Conn, error)

	mu          sync.Mutex
	entries     map[string]*probeAttemptEntry // key: owner/podUID/containerName
	transitions []ProbeTransition
	restarts    []ProbeRestartDecision
}

func NewPodProbeManager(maxConcurrent int, execFn ProbeExecFunc, onRestart func(ProbeRestartDecision)) *PodProbeManager {
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrentProbes
	}
	return &PodProbeManager{
		execFn:         execFn,
		sem:            make(chan struct{}, maxConcurrent),
		now:            func() time.Time { return time.Now().UTC() },
		onRestart:      onRestart,
		maxTransitions: 1024,
		entries:        make(map[string]*probeAttemptEntry),
	}
}

func probeSlotKey(owner, podUID, containerName string) string {
	return owner + "/" + podUID + "/" + containerName
}

// RegisterAttempt activates probing for a container attempt, immediately cancelling any
// previous attempt's in-flight probes so stale results can never affect the replacement.
func (m *PodProbeManager) RegisterAttempt(cfg PodContainerProbes) error {
	if strings.TrimSpace(cfg.Owner) == "" || strings.TrimSpace(cfg.PodUID) == "" || strings.TrimSpace(cfg.ContainerName) == "" {
		return errors.New("owner, podUID, and containerName are required")
	}
	if cfg.Attempt == 0 {
		return errors.New("attempt must be >= 1")
	}
	if err := cfg.Startup.normalizeAndValidate(ProbeKindStartup); err != nil {
		return err
	}
	if err := cfg.Readiness.normalizeAndValidate(ProbeKindReadiness); err != nil {
		return err
	}
	if err := cfg.Liveness.normalizeAndValidate(ProbeKindLiveness); err != nil {
		return err
	}
	if cfg.StartedAt.IsZero() {
		cfg.StartedAt = m.now()
	}

	ctx, cancel := context.WithCancel(context.Background())
	entry := &probeAttemptEntry{
		cfg:         cfg,
		ctx:         ctx,
		cancel:      cancel,
		startupDone: cfg.Startup == nil,
		// If neither startup nor readiness probe is configured, container is Ready immediately.
		ready:       cfg.Startup == nil && cfg.Readiness == nil,
		lastUpdated: m.now(),
	}

	slot := probeSlotKey(cfg.Owner, cfg.PodUID, cfg.ContainerName)
	m.mu.Lock()
	if prev, ok := m.entries[slot]; ok {
		prev.cancel()
	}
	m.entries[slot] = entry
	m.mu.Unlock()
	return nil
}

// StopAttempt cancels all in-flight probes for (owner, podUID, containerName) and unregisters it.
func (m *PodProbeManager) StopAttempt(owner, podUID, containerName string) {
	slot := probeSlotKey(owner, podUID, containerName)
	m.mu.Lock()
	if prev, ok := m.entries[slot]; ok {
		prev.cancel()
		delete(m.entries, slot)
	}
	m.mu.Unlock()
}

// State returns the current probe state for (owner, podUID, containerName).
func (m *PodProbeManager) State(owner, podUID, containerName string) (ProbeContainerState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[probeSlotKey(owner, podUID, containerName)]
	if !ok {
		return ProbeContainerState{}, false
	}
	return ProbeContainerState{
		Owner:            entry.cfg.Owner,
		PodUID:           entry.cfg.PodUID,
		ContainerName:    entry.cfg.ContainerName,
		Attempt:          entry.cfg.Attempt,
		StartupCompleted: entry.startupDone,
		Ready:            entry.ready,
		RestartRequested: entry.restartRequested,
		RestartReason:    entry.restartReason,
		LastUpdated:      entry.lastUpdated,
	}, true
}

func (m *PodProbeManager) Transitions() []ProbeTransition {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ProbeTransition, len(m.transitions))
	copy(out, m.transitions)
	return out
}

func (m *PodProbeManager) RestartDecisions() []ProbeRestartDecision {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ProbeRestartDecision, len(m.restarts))
	copy(out, m.restarts)
	return out
}

// EvaluateDueProbes executes any probe eligible at the current clock time for one container,
// honoring initialDelay and startup gating of readiness and liveness.
func (m *PodProbeManager) EvaluateDueProbes(parentCtx context.Context, owner, podUID, containerName string) ([]ProbeExecutionOutcome, error) {
	slot := probeSlotKey(owner, podUID, containerName)
	m.mu.Lock()
	entry, ok := m.entries[slot]
	if !ok {
		m.mu.Unlock()
		return nil, ErrProbeTargetNotFound
	}
	cfg := entry.cfg
	attemptCtx := entry.ctx
	startupDone := entry.startupDone
	restartReq := entry.restartRequested
	m.mu.Unlock()

	if restartReq {
		return nil, nil
	}

	now := m.now()
	var toRun []struct {
		kind ProbeKind
		spec *ProbeSpec
	}
	if !startupDone && cfg.Startup != nil {
		if now.Sub(cfg.StartedAt) >= cfg.Startup.InitialDelay {
			toRun = append(toRun, struct {
				kind ProbeKind
				spec *ProbeSpec
			}{ProbeKindStartup, cfg.Startup})
		}
	} else {
		if cfg.Readiness != nil && now.Sub(cfg.StartedAt) >= cfg.Readiness.InitialDelay {
			toRun = append(toRun, struct {
				kind ProbeKind
				spec *ProbeSpec
			}{ProbeKindReadiness, cfg.Readiness})
		}
		if cfg.Liveness != nil && now.Sub(cfg.StartedAt) >= cfg.Liveness.InitialDelay {
			toRun = append(toRun, struct {
				kind ProbeKind
				spec *ProbeSpec
			}{ProbeKindLiveness, cfg.Liveness})
		}
	}

	outcomes := make([]ProbeExecutionOutcome, 0, len(toRun))
	for _, item := range toRun {
		outcome, err := m.ExecuteProbe(parentCtx, attemptCtx, cfg, item.kind, item.spec)
		if err != nil {
			return outcomes, err
		}
		m.ApplyOutcome(outcome)
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}

// ExecuteProbe runs a single HTTPGet, TCPSocket, or Exec probe under the concurrency semaphore,
// bounded timeout, and bounded output cap (4096 bytes).
func (m *PodProbeManager) ExecuteProbe(
	parentCtx context.Context,
	attemptCtx context.Context,
	cfg PodContainerProbes,
	kind ProbeKind,
	spec *ProbeSpec,
) (ProbeExecutionOutcome, error) {
	if spec == nil {
		return ProbeExecutionOutcome{}, errors.New("probe spec is nil")
	}
	ctx, cancel := context.WithTimeout(attemptCtx, spec.Timeout)
	defer cancel()
	if parentCtx != nil {
		stop := context.AfterFunc(parentCtx, cancel)
		defer stop()
	}

	select {
	case m.sem <- struct{}{}:
		defer func() { <-m.sem }()
	case <-ctx.Done():
		return ProbeExecutionOutcome{
			Owner:         cfg.Owner,
			PodUID:        cfg.PodUID,
			ContainerName: cfg.ContainerName,
			Attempt:       cfg.Attempt,
			Kind:          kind,
			Succeeded:     false,
			Output:        truncateProbeOutput("cancelled while waiting for probe slot: " + ctx.Err().Error()),
			ObservedAt:    m.now(),
		}, nil
	}

	started := time.Now()
	var succeeded bool
	var exitCode int32
	var output string

	switch spec.ActionKind {
	case ProbeActionHTTPGet:
		succeeded, output = m.runHTTPProbe(ctx, cfg, spec.HTTPGet)
	case ProbeActionTCPSocket:
		succeeded, output = m.runTCPProbe(ctx, cfg, spec.TCPSocket)
	case ProbeActionExec:
		if m.execFn == nil {
			return ProbeExecutionOutcome{}, errors.New("exec probe handler not configured")
		}
		code, out, err := m.execFn(ctx, cfg, spec.Exec.Command)
		exitCode = code
		if err != nil {
			succeeded = false
			output = truncateProbeOutput(err.Error())
		} else {
			succeeded = code == 0
			output = truncateProbeOutput(out)
		}
	default:
		return ProbeExecutionOutcome{}, fmt.Errorf("%w: %q", ErrUnsupportedProbeAction, spec.ActionKind)
	}

	return ProbeExecutionOutcome{
		Owner:         cfg.Owner,
		PodUID:        cfg.PodUID,
		ContainerName: cfg.ContainerName,
		Attempt:       cfg.Attempt,
		Kind:          kind,
		Succeeded:     succeeded,
		ExitCode:      exitCode,
		Duration:      time.Since(started),
		Output:        output,
		ObservedAt:    m.now(),
	}, nil
}

// ApplyOutcome applies a probe result ONLY if its (Owner, PodUID, ContainerName, Attempt)
// matches the currently active attempt. Delayed results from replaced attempts are ignored.
func (m *PodProbeManager) ApplyOutcome(outcome ProbeExecutionOutcome) (applied bool) {
	var decision *ProbeRestartDecision

	m.mu.Lock()
	entry, ok := m.entries[probeSlotKey(outcome.Owner, outcome.PodUID, outcome.ContainerName)]
	if !ok || entry.cfg.Attempt != outcome.Attempt || entry.ctx.Err() != nil {
		m.mu.Unlock()
		return false
	}
	if entry.restartRequested {
		m.mu.Unlock()
		return false
	}

	restartTriggered := false
	switch outcome.Kind {
	case ProbeKindStartup:
		if entry.cfg.Startup == nil || entry.startupDone {
			m.mu.Unlock()
			return false
		}
		if outcome.Succeeded {
			entry.startupSucc++
			entry.startupFail = 0
			if entry.startupSucc >= entry.cfg.Startup.SuccessThreshold {
				entry.startupDone = true
				if entry.cfg.Readiness == nil {
					entry.ready = true
				}
			}
		} else {
			entry.startupFail++
			entry.startupSucc = 0
			if entry.startupFail >= entry.cfg.Startup.FailureThreshold {
				entry.restartRequested = true
				entry.restartReason = "StartupProbeFailed"
				restartTriggered = true
			}
		}

	case ProbeKindReadiness:
		// Startup strictly gates readiness.
		if !entry.startupDone || entry.cfg.Readiness == nil {
			m.mu.Unlock()
			return false
		}
		if outcome.Succeeded {
			entry.readinessSucc++
			entry.readinessFail = 0
			if entry.readinessSucc >= entry.cfg.Readiness.SuccessThreshold {
				entry.ready = true
			}
		} else {
			entry.readinessFail++
			entry.readinessSucc = 0
			if entry.readinessFail >= entry.cfg.Readiness.FailureThreshold {
				// Readiness failure clears Ready WITHOUT restarting the container.
				entry.ready = false
			}
		}

	case ProbeKindLiveness:
		// Startup strictly gates liveness.
		if !entry.startupDone || entry.cfg.Liveness == nil {
			m.mu.Unlock()
			return false
		}
		if outcome.Succeeded {
			entry.livenessSucc++
			entry.livenessFail = 0
		} else {
			entry.livenessFail++
			entry.livenessSucc = 0
			if entry.livenessFail >= entry.cfg.Liveness.FailureThreshold {
				entry.ready = false
				entry.restartRequested = true
				entry.restartReason = "LivenessProbeFailed"
				restartTriggered = true
			}
		}
	}

	entry.lastUpdated = outcome.ObservedAt
	if restartTriggered {
		d := ProbeRestartDecision{
			Owner:         entry.cfg.Owner,
			PodUID:        entry.cfg.PodUID,
			ContainerName: entry.cfg.ContainerName,
			Attempt:       entry.cfg.Attempt,
			PolicyOwner:   "external",
			Reason:        entry.restartReason,
			DecidedAt:     outcome.ObservedAt,
		}
		m.restarts = append(m.restarts, d)
		decision = &d
		entry.cancel() // Cancel any remaining probes for this doomed attempt.
	}

	tr := ProbeTransition{
		Timestamp:        outcome.ObservedAt,
		PodUID:           outcome.PodUID,
		ContainerName:    outcome.ContainerName,
		Attempt:          outcome.Attempt,
		Kind:             outcome.Kind,
		Succeeded:        outcome.Succeeded,
		Duration:         outcome.Duration,
		StartupCompleted: entry.startupDone,
		Ready:            entry.ready,
		RestartTriggered: restartTriggered,
		Message:          outcome.Output,
	}
	if len(m.transitions) >= m.maxTransitions {
		m.transitions = m.transitions[1:]
	}
	m.transitions = append(m.transitions, tr)
	m.mu.Unlock()

	if decision != nil && m.onRestart != nil {
		m.onRestart(*decision)
	}
	return true
}

func (m *PodProbeManager) runHTTPProbe(ctx context.Context, cfg PodContainerProbes, act *ProbeHTTPGetAction) (bool, string) {
	host := act.Host
	if host == "" {
		host = cfg.PodIP
	}
	if host == "" {
		host = "127.0.0.1"
	}
	path := act.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	rawURL := fmt.Sprintf("%s://%s%s", act.Scheme, net.JoinHostPort(host, strconv.Itoa(act.Port)), path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false, truncateProbeOutput(err.Error())
	}
	for k, v := range act.Headers {
		req.Header.Set(k, v)
	}
	transport := &http.Transport{
		DisableKeepAlives: true,
	}
	if m.httpDialContext != nil {
		transport.DialContext = m.httpDialContext
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return false, truncateProbeOutput(err.Error())
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeOutputBytes+1))
	msg := truncateProbeOutput(fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
	return resp.StatusCode >= 200 && resp.StatusCode < 400, msg
}

func (m *PodProbeManager) runTCPProbe(ctx context.Context, cfg PodContainerProbes, act *ProbeTCPSocketAction) (bool, string) {
	host := act.Host
	if host == "" {
		host = cfg.PodIP
	}
	if host == "" {
		host = "127.0.0.1"
	}
	addr := net.JoinHostPort(host, strconv.Itoa(act.Port))
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false, truncateProbeOutput(err.Error())
	}
	_ = conn.Close()
	return true, "tcp connected"
}

func truncateProbeOutput(s string) string {
	if len(s) <= maxProbeOutputBytes {
		return s
	}
	return s[:maxProbeOutputBytes]
}
