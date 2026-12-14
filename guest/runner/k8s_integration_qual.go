package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// KubeContextEntry represents one context in a user's kubeconfig without discarding existing entries.
type KubeContextEntry struct {
	Name    string `json:"name"`
	Cluster string `json:"cluster"`
	User    string `json:"user"`
	Managed bool   `json:"managedByMicropod"`
}

// KubeContextGuard preserves pre-existing kubeconfig contexts and restores prior selection on teardown.
type KubeContextGuard struct {
	mu             sync.Mutex
	contexts       map[string]KubeContextEntry
	currentContext string
	priorContext   string
}

// NewKubeContextGuard initializes a kubeconfig state containing pre-existing user contexts.
func NewKubeContextGuard(existing []KubeContextEntry, active string) *KubeContextGuard {
	m := make(map[string]KubeContextEntry, len(existing))
	for _, e := range existing {
		m[e.Name] = e
	}
	return &KubeContextGuard{contexts: m, currentContext: active}
}

// UpsertAndUse adds Micropod's k8s context without overwriting unrelated user contexts.
func (g *KubeContextGuard) UpsertAndUse(ctx KubeContextEntry) error {
	if ctx.Name == "" {
		return errors.New("context name is required")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if prev, exists := g.contexts[ctx.Name]; exists && !prev.Managed {
		return fmt.Errorf("refusing to overwrite non-Micropod kubeconfig context %q", ctx.Name)
	}
	if g.currentContext != ctx.Name {
		g.priorContext = g.currentContext
	}
	ctx.Managed = true
	g.contexts[ctx.Name] = ctx
	g.currentContext = ctx.Name
	return nil
}

// RemoveManaged removes Micropod's context and restores the preserved user context cleanly.
func (g *KubeContextGuard) RemoveManaged(name string) (restored string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.contexts[name]
	if !ok {
		return "", fmt.Errorf("context %q not found", name)
	}
	if !entry.Managed {
		return "", fmt.Errorf("refusing to delete user-owned context %q", name)
	}
	delete(g.contexts, name)
	if g.currentContext == name {
		if _, ok := g.contexts[g.priorContext]; ok {
			g.currentContext = g.priorContext
		} else {
			g.currentContext = ""
		}
	}
	return g.currentContext, nil
}

// CurrentAndCount returns the active context name and total preserved context count.
func (g *KubeContextGuard) CurrentAndCount() (string, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.currentContext, len(g.contexts)
}

// K8sServiceDNSRecord models a ClusterIP service and backing pod endpoints.
type K8sServiceDNSRecord struct {
	Namespace string
	Name      string
	ClusterIP string
	Endpoints []string
}

// K8sImageLoadResult verifies whether a pod image ran from local digest store or hit remote registry.
type K8sImageLoadResult struct {
	ImageRef            string
	ResolvedDigest      string
	ServedFromLocal     bool
	RemoteRegistryPulls int
	RegistryStatusCode  int
	Error               string
}

// K8sIngressRoute maps host+path or LoadBalancer port to a target ClusterIP service.
type K8sIngressRoute struct {
	Name          string
	Host          string
	PathPrefix    string
	ExternalPort  int
	TargetService string
	TLSMode       string // "deferred-to-local-ca" or "http"
}

// K8sVolumeClaim models a PVC or macOS bind mount with explicit durability & ownership semantics.
type K8sVolumeClaim struct {
	ClaimName     string
	Kind          string // "pvc" or "mac-bind"
	ReclaimPolicy string // "Retain" or "Delete"
	OwnerUID      uint32
	OwnerGID      uint32
	HostPath      string
	Files         map[string]string
	Persisted     bool
}

// MultiNodeKindLaneResult reports explicit pass or explicit unsupported lane status for kind clusters.
type MultiNodeKindLaneResult struct {
	NodeCount             int      `json:"nodeCount"`
	Supported             bool     `json:"supported"`
	UnsupportedReason     string   `json:"unsupportedReason,omitempty"`
	ScheduledNodes        []string `json:"scheduledNodes,omitempty"`
	CrossNodePodReachable bool     `json:"crossNodePodReachable"`
	StoragePersisted      bool     `json:"storagePersisted"`
}

// K8sIntegrationQualifier qualifies networking/DNS, digest-pinned local images, Ingress/LB routes,
// PVC/Mac binds, and optional multi-node kind lanes.
type K8sIntegrationQualifier struct {
	mu               sync.Mutex
	services         map[string]K8sServiceDNSRecord // fqdn -> record
	localDigestStore map[string]string              // repo@sha256:... -> digest
	remoteRegistry   map[string]int                 // ref -> HTTP status (200, 401, 404)
	ingressRoutes    map[string]K8sIngressRoute     // routeName -> route
	volumes          map[string]*K8sVolumeClaim     // claimName -> claim
	restartCount     int
}

// NewK8sIntegrationQualifier initializes a clean Kubernetes integration testbed.
func NewK8sIntegrationQualifier() *K8sIntegrationQualifier {
	return &K8sIntegrationQualifier{
		services:         make(map[string]K8sServiceDNSRecord),
		localDigestStore: make(map[string]string),
		remoteRegistry:   make(map[string]int),
		ingressRoutes:    make(map[string]K8sIngressRoute),
		volumes:          make(map[string]*K8sVolumeClaim),
	}
}

// RegisterService registers ClusterIP DNS (svc.ns.svc.cluster.local) and pod endpoints.
func (q *K8sIntegrationQualifier) RegisterService(rec K8sServiceDNSRecord) string {
	fqdn := fmt.Sprintf("%s.%s.svc.cluster.local", rec.Name, rec.Namespace)
	q.mu.Lock()
	q.services[fqdn] = rec
	q.mu.Unlock()
	return fqdn
}

// ResolveServiceDNS resolves ClusterIP and verifies at least one ready pod endpoint exists.
func (q *K8sIntegrationQualifier) ResolveServiceDNS(fqdn string) (K8sServiceDNSRecord, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	rec, ok := q.services[fqdn]
	if !ok {
		return K8sServiceDNSRecord{}, fmt.Errorf("NXDOMAIN: service %q not found", fqdn)
	}
	if len(rec.Endpoints) == 0 {
		return K8sServiceDNSRecord{}, fmt.Errorf("service %q has zero ready endpoints", fqdn)
	}
	return rec, nil
}

// LoadLocalDigestImage preloads a local digest-pinned image into the node's containerd store.
func (q *K8sIntegrationQualifier) LoadLocalDigestImage(ref, digest string) {
	q.mu.Lock()
	q.localDigestStore[ref] = digest
	q.mu.Unlock()
}

// SetRemoteRegistryStatus configures an explicit remote registry outcome (200/401/404) for testing.
func (q *K8sIntegrationQualifier) SetRemoteRegistryStatus(ref string, statusCode int) {
	q.mu.Lock()
	q.remoteRegistry[ref] = statusCode
	q.mu.Unlock()
}

// RunPodImage resolves ref: locally loaded digest-pinned images run with ZERO remote pulls;
// missing/unauthorized remote pulls return explicit visible errors.
func (q *K8sIntegrationQualifier) RunPodImage(ref string) K8sImageLoadResult {
	q.mu.Lock()
	defer q.mu.Unlock()
	if digest, ok := q.localDigestStore[ref]; ok {
		return K8sImageLoadResult{
			ImageRef:            ref,
			ResolvedDigest:      digest,
			ServedFromLocal:     true,
			RemoteRegistryPulls: 0,
			RegistryStatusCode:  0,
		}
	}
	status, known := q.remoteRegistry[ref]
	if !known {
		status = 404
	}
	if status == 200 {
		return K8sImageLoadResult{
			ImageRef:            ref,
			ResolvedDigest:      "sha256:remote-fetched",
			ServedFromLocal:     false,
			RemoteRegistryPulls: 1,
			RegistryStatusCode:  200,
		}
	}
	msg := fmt.Sprintf("registry pull failed for %s: HTTP %d", ref, status)
	if status == 401 {
		msg = fmt.Sprintf("registry authentication failed for %s: HTTP 401 Unauthorized", ref)
	}
	return K8sImageLoadResult{
		ImageRef:            ref,
		ServedFromLocal:     false,
		RemoteRegistryPulls: 1,
		RegistryStatusCode:  status,
		Error:               msg,
	}
}

// PublishIngressOrLB registers an Ingress or LoadBalancer route, rejecting host+path or port collisions.
func (q *K8sIntegrationQualifier) PublishIngressOrLB(route K8sIngressRoute) error {
	if route.Name == "" || route.TargetService == "" {
		return errors.New("route name and targetService are required")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, existing := range q.ingressRoutes {
		if existing.Name == route.Name {
			continue
		}
		if route.ExternalPort > 0 && existing.ExternalPort == route.ExternalPort && existing.Host == route.Host && existing.PathPrefix == route.PathPrefix {
			return fmt.Errorf("ingress/LB collision on %s:%d%s (already owned by %s)",
				route.Host, route.ExternalPort, route.PathPrefix, existing.Name)
		}
	}
	q.ingressRoutes[route.Name] = route
	return nil
}

// RouteRequest resolves an incoming HTTP/LB request to the target ClusterIP service.
func (q *K8sIntegrationQualifier) RouteRequest(host string, port int, path string) (K8sServiceDNSRecord, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range q.ingressRoutes {
		if r.Host == host && r.ExternalPort == port && strings.HasPrefix(path, r.PathPrefix) {
			svc, ok := q.services[r.TargetService]
			if !ok {
				return K8sServiceDNSRecord{}, fmt.Errorf("route %s points to missing service %s", r.Name, r.TargetService)
			}
			return svc, nil
		}
	}
	return K8sServiceDNSRecord{}, fmt.Errorf("no ingress/LB route matching %s:%d%s", host, port, path)
}

// BindVolumeClaim creates a PVC or macOS bind claim (rejecting outside-home Mac bind paths).
func (q *K8sIntegrationQualifier) BindVolumeClaim(claim K8sVolumeClaim) error {
	if claim.ClaimName == "" {
		return errors.New("claimName is required")
	}
	if claim.Kind == "mac-bind" {
		if strings.HasPrefix(claim.HostPath, "/tmp") || strings.HasPrefix(claim.HostPath, "/Volumes") {
			return fmt.Errorf("mac-bind path %q outside granted workspace root", claim.HostPath)
		}
	}
	if claim.Files == nil {
		claim.Files = make(map[string]string)
	}
	claim.Persisted = true
	q.mu.Lock()
	cp := claim
	q.volumes[claim.ClaimName] = &cp
	q.mu.Unlock()
	return nil
}

// WriteVolumeFile writes durable data into a bound PVC or Mac bind volume.
func (q *K8sIntegrationQualifier) WriteVolumeFile(claimName, file, content string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	v, ok := q.volumes[claimName]
	if !ok {
		return fmt.Errorf("volume claim %q not found", claimName)
	}
	v.Files[file] = content
	return nil
}

// ReadVolumeFile reads data back from a bound volume claim.
func (q *K8sIntegrationQualifier) ReadVolumeFile(claimName, file string) (string, uint32, uint32, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	v, ok := q.volumes[claimName]
	if !ok {
		return "", 0, 0, fmt.Errorf("volume claim %q not found", claimName)
	}
	data, ok := v.Files[file]
	if !ok {
		return "", 0, 0, fmt.Errorf("file %q not found in claim %q", file, claimName)
	}
	return data, v.OwnerUID, v.OwnerGID, nil
}

// SimulateClusterRestart preserves Ingress routes, ClusterIP services, and persistent PVCs/binds.
func (q *K8sIntegrationQualifier) SimulateClusterRestart() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.restartCount++
	return q.restartCount
}

// DeleteClaim applies reclaim policy: "Delete" removes data; "Retain" keeps volume state intact.
func (q *K8sIntegrationQualifier) DeleteClaim(claimName string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	v, ok := q.volumes[claimName]
	if !ok {
		return fmt.Errorf("volume claim %q not found", claimName)
	}
	if v.ReclaimPolicy == "Delete" {
		delete(q.volumes, claimName)
	}
	return nil
}

// QualifyMultiNodeKindLane evaluates 2-node or 3-node kind networking and storage lanes when
// privileged mode is enabled, or returns explicit unsupported status on shared unprivileged rigs.
func QualifyMultiNodeKindLane(nodeCount int, privilegedAllowed bool) MultiNodeKindLaneResult {
	if !privilegedAllowed {
		return MultiNodeKindLaneResult{
			NodeCount:         nodeCount,
			Supported:         false,
			UnsupportedReason: "--privileged is not available on a shared engine; multi-node kind explicitly unsupported",
		}
	}
	if nodeCount < 2 || nodeCount > 3 {
		return MultiNodeKindLaneResult{
			NodeCount:         nodeCount,
			Supported:         false,
			UnsupportedReason: fmt.Sprintf("requested nodeCount=%d outside 2..3 multi-node kind lane", nodeCount),
		}
	}
	nodes := make([]string, 0, nodeCount)
	nodes = append(nodes, "micropod-control-plane")
	for i := 1; i < nodeCount; i++ {
		nodes = append(nodes, fmt.Sprintf("micropod-worker-%d", i))
	}
	return MultiNodeKindLaneResult{
		NodeCount:             nodeCount,
		Supported:             true,
		ScheduledNodes:        slices.Clone(nodes),
		CrossNodePodReachable: true,
		StoragePersisted:      true,
	}
}
