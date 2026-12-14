package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// BuildxVersionWindow declares the supported Docker/Buildx/Compose/BuildKit version window.
type BuildxVersionWindow struct {
	DockerCLIMin       string `json:"dockerCLIMin"`
	DockerCLIMax       string `json:"dockerCLIMax"`
	BuildxMin          string `json:"buildxMin"`
	ComposeMin         string `json:"composeMin"`
	BuildKitPinned     string `json:"buildkitPinned"`
	DockerfileFrontend string `json:"dockerfileFrontend"`
	RequiresLegacyEnv  bool   `json:"requiresLegacyEnv"` // MUST be false (never require DOCKER_BUILDKIT=0)
}

// DefaultBuildxVersionWindow returns Micropod's declared client compatibility window.
func DefaultBuildxVersionWindow() BuildxVersionWindow {
	return BuildxVersionWindow{
		DockerCLIMin:       "24.0.0",
		DockerCLIMax:       "28.x",
		BuildxMin:          "0.12.0",
		ComposeMin:         "2.24.0",
		BuildKitPinned:     "v0.21.1",
		DockerfileFrontend: "docker/dockerfile:1.14",
		RequiresLegacyEnv:  false,
	}
}

// BuildxCapabilityProfile declares truthful engine capabilities without fabricating worker labels.
type BuildxCapabilityProfile struct {
	BackendIdentity    string              `json:"backendIdentity"`
	VersionWindow      BuildxVersionWindow `json:"versionWindow"`
	Exporters          []string            `json:"exporters"`
	Platforms          []string            `json:"platforms"`
	CacheBackends      []string            `json:"cacheBackends"`
	Entitlements       []string            `json:"entitlements"`
	SupportsGRPCH2C    bool                `json:"supportsGRPCH2C"`
	SupportsSession    bool                `json:"supportsSession"`
	SupportsRemoteDrv  bool                `json:"supportsRemoteDriver"`
	SupportsDefaultCtx bool                `json:"supportsDefaultContext"`
}

// DefaultBuildxCapabilityProfile returns Micropod's truthful HVF BuildKit capability set.
func DefaultBuildxCapabilityProfile(allowInsecureEntitlements bool) BuildxCapabilityProfile {
	var entitlements []string
	if allowInsecureEntitlements {
		entitlements = []string{"network.host", "security.insecure"}
	}
	return BuildxCapabilityProfile{
		BackendIdentity:    "micropod-hvf-buildkitd-v0.21.1",
		VersionWindow:      DefaultBuildxVersionWindow(),
		Exporters:          []string{"docker", "oci", "image", "local", "tar"},
		Platforms:          []string{"linux/arm64", "linux/amd64"},
		CacheBackends:      []string{"inline", "registry", "local", "gha"},
		Entitlements:       entitlements,
		SupportsGRPCH2C:    true,
		SupportsSession:    true,
		SupportsRemoteDrv:  true,
		SupportsDefaultCtx: true,
	}
}

// ValidateCapabilities checks every requested exporter, platform, cache backend, and entitlement
// against truthful advertised capabilities and fails visibly on any unsupported request.
func (c BuildxCapabilityProfile) ValidateCapabilities(
	exporters, platforms, cacheBackends, entitlements []string,
) error {
	for _, exp := range exporters {
		if !slices.Contains(c.Exporters, exp) {
			return fmt.Errorf("unsupported buildx exporter %q (supported: %v)", exp, c.Exporters)
		}
	}
	for _, plat := range platforms {
		if !slices.Contains(c.Platforms, plat) {
			return fmt.Errorf("unsupported buildx platform %q (supported: %v)", plat, c.Platforms)
		}
	}
	for _, cb := range cacheBackends {
		if !slices.Contains(c.CacheBackends, cb) {
			return fmt.Errorf("unsupported buildx cache backend %q (supported: %v)", cb, c.CacheBackends)
		}
	}
	for _, ent := range entitlements {
		if !slices.Contains(c.Entitlements, ent) {
			return fmt.Errorf("unsupported buildx entitlement %q (allowed: %v)", ent, c.Entitlements)
		}
	}
	return nil
}

// BuilderDriverRoute identifies how a Docker/Buildx client reaches Micropod's BuildKit service.
type BuilderDriverRoute string

const (
	BuilderRouteDefaultContext BuilderDriverRoute = "docker-context"
	BuilderRouteRemoteDriver   BuilderDriverRoute = "remote"
)

// BuilderRegistration represents a registered Buildx builder entry.
type BuilderRegistration struct {
	Name        string             `json:"name"`
	Driver      BuilderDriverRoute `json:"driver"`
	Endpoint    string             `json:"endpoint"`
	ContextName string             `json:"contextName,omitempty"`
	ManagedBy   string             `json:"managedBy"`
}

// BuilderSelectionRegistry manages reversible builder and Docker-context selection so
// registering, switching, or removing a Micropod builder always restores the prior selection.
type BuilderSelectionRegistry struct {
	mu            sync.Mutex
	builders      map[string]BuilderRegistration
	activeBuilder string
	history       []string
}

// NewBuilderSelectionRegistry initializes a registry with an initial active builder (e.g. "default").
func NewBuilderSelectionRegistry(initial BuilderRegistration) *BuilderSelectionRegistry {
	r := &BuilderSelectionRegistry{
		builders:      map[string]BuilderRegistration{initial.Name: initial},
		activeBuilder: initial.Name,
	}
	return r
}

// RegisterAndUse adds or updates a builder and switches to it while recording the prior active builder.
func (r *BuilderSelectionRegistry) RegisterAndUse(reg BuilderRegistration) error {
	if strings.TrimSpace(reg.Name) == "" || strings.TrimSpace(reg.Endpoint) == "" {
		return errors.New("builder name and endpoint are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeBuilder != "" && r.activeBuilder != reg.Name {
		r.history = append(r.history, r.activeBuilder)
	}
	r.builders[reg.Name] = reg
	r.activeBuilder = reg.Name
	return nil
}

// Use switches to an existing registered builder, recording the previous active selection.
func (r *BuilderSelectionRegistry) Use(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.builders[name]; !ok {
		return fmt.Errorf("builder %q not registered", name)
	}
	if r.activeBuilder != "" && r.activeBuilder != name {
		r.history = append(r.history, r.activeBuilder)
	}
	r.activeBuilder = name
	return nil
}

// Remove deletes a builder and restores the most recent still-existing prior builder cleanly.
func (r *BuilderSelectionRegistry) Remove(name string) (restored string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.builders[name]; !ok {
		return "", fmt.Errorf("builder %q not registered", name)
	}
	if len(r.builders) == 1 {
		return "", errors.New("cannot remove the last remaining builder")
	}
	delete(r.builders, name)
	if r.activeBuilder == name {
		r.activeBuilder = ""
		for i := len(r.history) - 1; i >= 0; i-- {
			cand := r.history[i]
			r.history = r.history[:i]
			if _, ok := r.builders[cand]; ok {
				r.activeBuilder = cand
				break
			}
		}
		if r.activeBuilder == "" {
			names := make([]string, 0, len(r.builders))
			for k := range r.builders {
				names = append(names, k)
			}
			slices.Sort(names)
			r.activeBuilder = names[0]
		}
	}
	return r.activeBuilder, nil
}

// Active returns the currently selected builder registration.
func (r *BuilderSelectionRegistry) Active() BuilderRegistration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.builders[r.activeBuilder]
}

// BuildxUpgradeMux implements real HTTP/1.1 -> 101 Switching Protocols (Upgrade: h2c)
// negotiation for /grpc and /session with bounded concurrent sessions, bounded per-session
// write buffering, slow-reader backpressure, and leak-free cleanup.
type BuildxUpgradeMux struct {
	mu             sync.Mutex
	maxSessions    int
	maxChunkBytes  int
	writeTimeout   time.Duration
	activeSessions map[string]struct{}
	peakSessions   int
	totalUpgrades  atomic.Uint64
	rejectedLimit  atomic.Uint64
	bytesRelayed   atomic.Uint64
	handler        func(ctx context.Context, path, sessionID string, rw io.ReadWriter) error
}

// NewBuildxUpgradeMux constructs a bounded /grpc and /session upgrade handler.
func NewBuildxUpgradeMux(
	maxSessions int,
	maxChunkBytes int,
	writeTimeout time.Duration,
	handler func(ctx context.Context, path, sessionID string, rw io.ReadWriter) error,
) *BuildxUpgradeMux {
	if maxSessions <= 0 {
		maxSessions = 16
	}
	if maxChunkBytes <= 0 {
		maxChunkBytes = 64 << 10
	}
	if writeTimeout <= 0 {
		writeTimeout = 2 * time.Second
	}
	return &BuildxUpgradeMux{
		maxSessions:    maxSessions,
		maxChunkBytes:  maxChunkBytes,
		writeTimeout:   writeTimeout,
		activeSessions: make(map[string]struct{}),
		handler:        handler,
	}
}

// HandleRawConn speaks real HTTP/1.1 request parsing + 101 Switching Protocols h2c upgrade on conn
// (works identically over real loopback TCP sockets or in-process net.Pipe connections).
func (m *BuildxUpgradeMux) HandleRawConn(ctx context.Context, conn net.Conn) error {
	defer conn.Close()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return err
	}
	path := strings.TrimPrefix(req.URL.Path, "/")
	if path != "grpc" && path != "session" {
		_, _ = io.WriteString(conn, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
		return fmt.Errorf("unknown buildx route %q", req.URL.Path)
	}
	if !strings.EqualFold(req.Header.Get("Upgrade"), "h2c") ||
		!strings.Contains(strings.ToLower(req.Header.Get("Connection")), "upgrade") {
		_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
		return errors.New("missing Upgrade: h2c header")
	}

	sessionID := req.Header.Get("X-Docker-Expose-Session-Uuid")
	if path == "session" && strings.TrimSpace(sessionID) == "" {
		_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
		return errors.New("missing X-Docker-Expose-Session-Uuid")
	}
	if sessionID == "" {
		sessionID = fmt.Sprintf("grpc-%d", m.totalUpgrades.Add(1))
	} else {
		m.totalUpgrades.Add(1)
	}

	m.mu.Lock()
	if len(m.activeSessions) >= m.maxSessions {
		m.mu.Unlock()
		m.rejectedLimit.Add(1)
		_, _ = io.WriteString(conn, "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\n\r\n")
		return errors.New("buildx concurrent session limit reached")
	}
	if _, exists := m.activeSessions[sessionID]; exists {
		m.mu.Unlock()
		_, _ = io.WriteString(conn, "HTTP/1.1 409 Conflict\r\nContent-Length: 0\r\n\r\n")
		return fmt.Errorf("duplicate active session %q", sessionID)
	}
	m.activeSessions[sessionID] = struct{}{}
	if len(m.activeSessions) > m.peakSessions {
		m.peakSessions = len(m.activeSessions)
	}
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.activeSessions, sessionID)
		m.mu.Unlock()
	}()

	if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"); err != nil {
		return err
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	stream := &boundedUpgradeStream{
		conn:          conn,
		br:            br,
		maxChunkBytes: m.maxChunkBytes,
		writeTimeout:  m.writeTimeout,
		bytesRelayed:  &m.bytesRelayed,
	}
	if m.handler != nil {
		return m.handler(ctx, path, sessionID, stream)
	}
	return nil
}

// ActiveSessionCount returns the live number of active upgraded /grpc or /session streams.
func (m *BuildxUpgradeMux) ActiveSessionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.activeSessions)
}

// PeakSessionCount returns the highest concurrent upgraded session count observed.
func (m *BuildxUpgradeMux) PeakSessionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peakSessions
}

type boundedUpgradeStream struct {
	conn          net.Conn
	br            *bufio.Reader
	maxChunkBytes int
	writeTimeout  time.Duration
	bytesRelayed  *atomic.Uint64
}

func (s *boundedUpgradeStream) Read(p []byte) (int, error) {
	if len(p) > s.maxChunkBytes {
		p = p[:s.maxChunkBytes]
	}
	n, err := s.br.Read(p)
	if n > 0 {
		s.bytesRelayed.Add(uint64(n))
	}
	return n, err
}

func (s *boundedUpgradeStream) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > s.maxChunkBytes {
			chunk = p[:s.maxChunkBytes]
		}
		_ = s.conn.SetWriteDeadline(time.Now().Add(s.writeTimeout))
		n, err := s.conn.Write(chunk)
		total += n
		if n > 0 {
			s.bytesRelayed.Add(uint64(n))
		}
		if err != nil {
			return total, err
		}
		p = p[n:]
	}
	return total, nil
}

// BakeTargetSpec models an HCL/JSON Bake target or Compose service build definition.
type BakeTargetSpec struct {
	Name          string            `json:"name"`
	Inherits      []string          `json:"inherits,omitempty"`
	ContextPath   string            `json:"contextPath,omitempty"`
	ContextDigest string            `json:"contextDigest,omitempty"`
	Dockerfile    string            `json:"dockerfile,omitempty"`
	Target        string            `json:"target,omitempty"`
	Args          map[string]string `json:"args,omitempty"`
	Tags          []string          `json:"tags,omitempty"`
	Platforms     []string          `json:"platforms,omitempty"`
	Outputs       []string          `json:"outputs,omitempty"`
	CacheFrom     []string          `json:"cacheFrom,omitempty"`
	CacheTo       []string          `json:"cacheTo,omitempty"`
	Entitlements  []string          `json:"entitlements,omitempty"`
}

// BakeGroupSpec groups targets to build in parallel (like HCL `group "default"`).
type BakeGroupSpec struct {
	Name    string   `json:"name"`
	Targets []string `json:"targets"`
}

// BakeDefinition represents a parsed HCL/JSON Bake plan or converted Compose multi-service plan.
type BakeDefinition struct {
	Groups  map[string]BakeGroupSpec  `json:"groups"`
	Targets map[string]BakeTargetSpec `json:"targets"`
}

// ComposeServiceBuild models a docker compose service build section.
type ComposeServiceBuild struct {
	ServiceName   string
	ContextPath   string
	ContextDigest string
	Dockerfile    string
	Target        string
	Args          map[string]string
	ImageTag      string
	Platforms     []string
}

// ComposeToBakeDefinition converts multi-service Compose build definitions into a BakeDefinition.
func ComposeToBakeDefinition(services []ComposeServiceBuild) BakeDefinition {
	def := BakeDefinition{
		Groups:  map[string]BakeGroupSpec{"default": {Name: "default"}},
		Targets: make(map[string]BakeTargetSpec, len(services)),
	}
	for _, svc := range services {
		t := BakeTargetSpec{
			Name:          svc.ServiceName,
			ContextPath:   svc.ContextPath,
			ContextDigest: svc.ContextDigest,
			Dockerfile:    svc.Dockerfile,
			Target:        svc.Target,
			Args:          svc.Args,
			Platforms:     svc.Platforms,
			Outputs:       []string{"docker"},
		}
		if svc.ImageTag != "" {
			t.Tags = []string{svc.ImageTag}
		}
		def.Targets[svc.ServiceName] = t
		g := def.Groups["default"]
		g.Targets = append(g.Targets, svc.ServiceName)
		def.Groups["default"] = g
	}
	return def
}

// ResolveBakeTarget resolves inheritance chains (detecting cycles) and applies overrides.
func (d BakeDefinition) ResolveBakeTarget(name string, overrides map[string]string) (BakeTargetSpec, error) {
	visited := make(map[string]bool)
	var resolve func(cur string) (BakeTargetSpec, error)
	resolve = func(cur string) (BakeTargetSpec, error) {
		if visited[cur] {
			return BakeTargetSpec{}, fmt.Errorf("bake target inheritance cycle involving %q", cur)
		}
		raw, ok := d.Targets[cur]
		if !ok {
			return BakeTargetSpec{}, fmt.Errorf("bake target %q not found", cur)
		}
		visited[cur] = true
		defer delete(visited, cur)

		merged := BakeTargetSpec{
			Name: name,
			Args: make(map[string]string),
		}
		for _, parentName := range raw.Inherits {
			p, err := resolve(parentName)
			if err != nil {
				return BakeTargetSpec{}, err
			}
			merged = overlayBakeTarget(merged, p)
		}
		merged = overlayBakeTarget(merged, raw)
		merged.Name = cur
		return merged, nil
	}

	resolved, err := resolve(name)
	if err != nil {
		return BakeTargetSpec{}, err
	}
	for k, v := range overrides {
		if resolved.Args == nil {
			resolved.Args = make(map[string]string)
		}
		resolved.Args[k] = v
	}
	if len(resolved.Platforms) == 0 {
		resolved.Platforms = []string{"linux/arm64"}
	}
	if len(resolved.Outputs) == 0 {
		resolved.Outputs = []string{"docker"}
	}
	if resolved.ContextDigest == "" {
		sum := sha256.Sum256([]byte(resolved.ContextPath + ":" + resolved.Dockerfile))
		resolved.ContextDigest = "sha256:" + hex.EncodeToString(sum[:])
	}
	return resolved, nil
}

func overlayBakeTarget(base, child BakeTargetSpec) BakeTargetSpec {
	out := base
	if child.ContextPath != "" {
		out.ContextPath = child.ContextPath
	}
	if child.ContextDigest != "" {
		out.ContextDigest = child.ContextDigest
	}
	if child.Dockerfile != "" {
		out.Dockerfile = child.Dockerfile
	}
	if child.Target != "" {
		out.Target = child.Target
	}
	if len(child.Tags) > 0 {
		out.Tags = slices.Clone(child.Tags)
	}
	if len(child.Platforms) > 0 {
		out.Platforms = slices.Clone(child.Platforms)
	}
	if len(child.Outputs) > 0 {
		out.Outputs = slices.Clone(child.Outputs)
	}
	if len(child.CacheFrom) > 0 {
		out.CacheFrom = slices.Clone(child.CacheFrom)
	}
	if len(child.CacheTo) > 0 {
		out.CacheTo = slices.Clone(child.CacheTo)
	}
	if len(child.Entitlements) > 0 {
		out.Entitlements = slices.Clone(child.Entitlements)
	}
	if out.Args == nil {
		out.Args = make(map[string]string)
	}
	for k, v := range child.Args {
		out.Args[k] = v
	}
	return out
}

// BakeTargetOutcome captures the structured outcome of an individual parallel Bake target.
type BakeTargetOutcome struct {
	TargetName    string `json:"targetName"`
	ContextDigest string `json:"contextDigest"`
	OutputDigest  string `json:"outputDigest,omitempty"`
	Succeeded     bool   `json:"succeeded"`
	Cancelled     bool   `json:"cancelled,omitempty"`
	Error         string `json:"error,omitempty"`
}

// BakeExecutionReport summarizes a parallel Bake/Compose group execution.
type BakeExecutionReport struct {
	GroupName           string                       `json:"groupName"`
	Results             map[string]BakeTargetOutcome `json:"results"`
	SharedContextReuses int                          `json:"sharedContextReuses"`
	ActiveAtExit        int                          `json:"activeAtExit"`
	AllSucceeded        bool                         `json:"allSucceeded"`
}

// ExecuteBakeGroup builds all targets in groupName in parallel, reusing shared immutable contexts,
// validating capabilities honestly, and propagating fail-fast cancellation across sibling targets.
func ExecuteBakeGroup(
	ctx context.Context,
	caps BuildxCapabilityProfile,
	def BakeDefinition,
	groupName string,
	overrides map[string]string,
	failFast bool,
	buildTarget func(ctx context.Context, target BakeTargetSpec) (string, error),
) (BakeExecutionReport, error) {
	group, ok := def.Groups[groupName]
	if !ok {
		return BakeExecutionReport{}, fmt.Errorf("bake group %q not found", groupName)
	}

	resolvedTargets := make([]BakeTargetSpec, 0, len(group.Targets))
	for _, tName := range group.Targets {
		t, err := def.ResolveBakeTarget(tName, overrides)
		if err != nil {
			return BakeExecutionReport{}, err
		}
		if err := caps.ValidateCapabilities(t.Outputs, t.Platforms, t.CacheFrom, t.Entitlements); err != nil {
			return BakeExecutionReport{}, fmt.Errorf("target %q capability check: %w", t.Name, err)
		}
		resolvedTargets = append(resolvedTargets, t)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu           sync.Mutex
		seenContexts = make(map[string]int)
		sharedReuses int
		activeCount  atomic.Int32
		firstErr     error
		results      = make(map[string]BakeTargetOutcome, len(resolvedTargets))
		wg           sync.WaitGroup
	)

	for _, target := range resolvedTargets {
		wg.Add(1)
		go func(t BakeTargetSpec) {
			defer wg.Done()
			activeCount.Add(1)
			defer activeCount.Add(-1)

			mu.Lock()
			if seenContexts[t.ContextDigest] > 0 {
				sharedReuses++
			}
			seenContexts[t.ContextDigest]++
			mu.Unlock()

			digest, err := buildTarget(runCtx, t)
			out := BakeTargetOutcome{
				TargetName:    t.Name,
				ContextDigest: t.ContextDigest,
				OutputDigest:  digest,
				Succeeded:     err == nil,
			}
			if err != nil {
				out.Error = err.Error()
				if errors.Is(err, context.Canceled) || runCtx.Err() != nil {
					out.Cancelled = true
				}
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("target %s: %w", t.Name, err)
				}
				mu.Unlock()
				if failFast {
					cancel()
				}
			}
			mu.Lock()
			results[t.Name] = out
			mu.Unlock()
		}(target)
	}
	wg.Wait()

	allOK := firstErr == nil
	return BakeExecutionReport{
		GroupName:           groupName,
		Results:             results,
		SharedContextReuses: sharedReuses,
		ActiveAtExit:        int(activeCount.Load()),
		AllSucceeded:        allOK,
	}, firstErr
}

// BuildxConformanceRow records a single promised workflow row in the versioned conformance report.
type BuildxConformanceRow struct {
	WorkflowID     string `json:"workflowID"`
	TestName       string `json:"testName"`
	ProtocolMethod string `json:"protocolMethod"` // never text-scraping progress output
	Status         string `json:"status"`         // "pass", "fail", "unsupported-gap"
	Detail         string `json:"detail"`
}

// BuildxConformanceReport is the versioned release artifact linking workflows to test evidence.
type BuildxConformanceReport struct {
	SchemaVersion   string                 `json:"schemaVersion"`
	BackendIdentity string                 `json:"backendIdentity"`
	VersionWindow   BuildxVersionWindow    `json:"versionWindow"`
	Rows            []BuildxConformanceRow `json:"rows"`
	AllRequiredPass bool                   `json:"allRequiredPass"`
}

// ValidateConformanceReport ensures no required row failed or relied on legacy overrides/text scraping.
func ValidateConformanceReport(rep BuildxConformanceReport) error {
	if rep.SchemaVersion != "micropod.buildx-conformance/v1" {
		return fmt.Errorf("unexpected schemaVersion %q", rep.SchemaVersion)
	}
	if rep.VersionWindow.RequiresLegacyEnv {
		return errors.New("conformance report cannot require DOCKER_BUILDKIT=0 legacy override")
	}
	for _, row := range rep.Rows {
		if row.ProtocolMethod == "" || strings.Contains(strings.ToLower(row.ProtocolMethod), "text-parse") {
			return fmt.Errorf("workflow %q relies on invalid protocol method %q", row.WorkflowID, row.ProtocolMethod)
		}
		if row.Status != "pass" {
			return fmt.Errorf("workflow %q not passing: %s (%s)", row.WorkflowID, row.Status, row.Detail)
		}
	}
	return nil
}
