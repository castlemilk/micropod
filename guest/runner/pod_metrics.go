package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Attempt-scoped Pod and node resource metrics reusing one shared sampler (#270).
//
// Accounting contract:
//   - Working set follows Kubernetes cgroup v2 semantics:
//     workingSet = max(0, memory.current - inactive_file)
//   - Container samples report the container cgroup's own CPU and working set,
//     excluding Pod sandbox pause overhead (reported separately as
//     SandboxOverheadBytes).
//   - Node samples report aggregate host/node CPU and working set including
//     sandbox pause overhead.
//   - Missing or unavailable observations remain nil (never coerced to 0).
//   - CPU rate deltas are computed ONLY across consecutive samples matching the
//     exact same (Owner, PodUID, ContainerName, Attempt, BootID) tuple.

const (
	podMetricsSchema             = "micropod.pod-metrics.v1"
	podMetricsMemoryAccounting   = "cgroupv2-working-set (memory.current - inactive_file); node includes sandbox overhead, container excludes sandbox overhead"
	podMetricsDefaultStaleWindow = 30 * time.Second
	podMetricsDefaultMaxPods     = 256
)

type PodMetricsAvailability string

const (
	MetricsAvailable   PodMetricsAvailability = "ok"
	MetricsUnavailable PodMetricsAvailability = "unavailable"
	MetricsStale       PodMetricsAvailability = "stale"
	MetricsPartial     PodMetricsAvailability = "partial"
)

// PodContainerTarget identifies one active container attempt to sample.
type PodContainerTarget struct {
	Owner         string
	Namespace     string
	PodName       string
	PodUID        string
	ContainerName string
	ContainerID   string
	Attempt       uint32
	SandboxID     string
}

// RawCgroupObservation is one raw cgroup v2 reading returned by the sampler source.
// Nil pointer fields explicitly represent missing/unavailable observations (never 0).
type RawCgroupObservation struct {
	CPUNanoseconds       *uint64
	WorkingSetBytes      *uint64
	SandboxOverheadBytes *uint64
	ObservedAt           time.Time
	Unavailable          bool
	Partial              bool
}

// RawNodeObservation is one raw node-level cgroup/kernel reading.
type RawNodeObservation struct {
	CPUNanoseconds  *uint64
	WorkingSetBytes *uint64
	ObservedAt      time.Time
	Unavailable     bool
}

// PodMetricsSource performs the actual cgroup v2 reads for one sampling cycle.
type PodMetricsSource interface {
	ReadNode(ctx context.Context) (RawNodeObservation, error)
	ReadContainer(ctx context.Context, target PodContainerTarget) (RawCgroupObservation, error)
}

// PodContainerMetricSample is one attempt-scoped container resource sample.
type PodContainerMetricSample struct {
	Owner                string                 `json:"owner"`
	Namespace            string                 `json:"namespace"`
	PodName              string                 `json:"podName"`
	PodUID               string                 `json:"podUID"`
	ContainerName        string                 `json:"containerName"`
	ContainerID          string                 `json:"containerID"`
	Attempt              uint32                 `json:"attempt"`
	BootID               string                 `json:"bootID"`
	SourceTime           time.Time              `json:"sourceTime"`
	WindowNS             int64                  `json:"windowNS"`
	Availability         PodMetricsAvailability `json:"availability"`
	Idle                 bool                   `json:"idle"`
	CPUNanoseconds       *uint64                `json:"cpuNanoseconds,omitempty"`
	CPUCores             *float64               `json:"cpuCores,omitempty"`
	WorkingSetBytes      *uint64                `json:"workingSetBytes,omitempty"`
	SandboxOverheadBytes *uint64                `json:"sandboxOverheadBytes,omitempty"`
}

// NodeMetricSample is the node-level aggregate resource sample.
type NodeMetricSample struct {
	NodeName                  string                 `json:"nodeName"`
	BootID                    string                 `json:"bootID"`
	SourceTime                time.Time              `json:"sourceTime"`
	WindowNS                  int64                  `json:"windowNS"`
	Availability              PodMetricsAvailability `json:"availability"`
	CPUNanoseconds            *uint64                `json:"cpuNanoseconds,omitempty"`
	CPUCores                  *float64               `json:"cpuCores,omitempty"`
	WorkingSetBytes           *uint64                `json:"workingSetBytes,omitempty"`
	TotalSandboxOverheadBytes uint64                 `json:"totalSandboxOverheadBytes"`
	MemoryAccountingModel     string                 `json:"memoryAccountingModel"`
}

// PodMetricsBatch is a bounded, owner-scoped snapshot produced by one sampler cycle.
type PodMetricsBatch struct {
	Schema         string                     `json:"schema"`
	Owner          string                     `json:"owner"`
	NodeName       string                     `json:"nodeName"`
	BootID         string                     `json:"bootID"`
	GeneratedAt    time.Time                  `json:"generatedAt"`
	Truncated      bool                       `json:"truncated,omitempty"`
	Node           NodeMetricSample           `json:"node"`
	Containers     []PodContainerMetricSample `json:"containers"`
	BytesPerUpdate int                        `json:"bytesPerUpdate"`
}

// PodMetricsSubscriber receives non-blocking batch updates for one owner.
type PodMetricsSubscriber struct {
	id     uint64
	owner  string
	ch     chan PodMetricsBatch
	hub    *PodMetricsHub
	closed atomic.Bool
}

func (s *PodMetricsSubscriber) C() <-chan PodMetricsBatch { return s.ch }

func (s *PodMetricsSubscriber) Close() {
	if s.closed.CompareAndSwap(false, true) {
		s.hub.unsubscribe(s.id)
	}
}

type attemptPrevSample struct {
	cpuNS      uint64
	observedAt time.Time
}

type attemptSeriesKey struct {
	owner         string
	podUID        string
	containerName string
	attempt       uint32
	bootID        string
}

// PodMetricsHub runs one shared cgroup sampler and fans out bounded owner-scoped
// batches to any number of readers without multiplying cgroup scans.
type PodMetricsHub struct {
	nodeName       string
	source         PodMetricsSource
	staleThreshold time.Duration
	maxPods        int
	now            func() time.Time

	mu             sync.Mutex
	bootID         string
	targets        map[string]PodContainerTarget // key: owner/podUID/containerName
	prevContainers map[attemptSeriesKey]attemptPrevSample
	prevNode       *attemptPrevSample
	prevNodeBootID string
	latestByOwner  map[string]PodMetricsBatch
	subscribers    map[uint64]*PodMetricsSubscriber
	nextSubID      uint64

	totalScans        atomic.Int64
	droppedDeliveries atomic.Int64
}

func NewPodMetricsHub(nodeName, bootID string, source PodMetricsSource) (*PodMetricsHub, error) {
	if strings.TrimSpace(nodeName) == "" || strings.TrimSpace(bootID) == "" {
		return nil, errors.New("nodeName and bootID are required")
	}
	if source == nil {
		return nil, errors.New("PodMetricsSource is required")
	}
	return &PodMetricsHub{
		nodeName:       nodeName,
		bootID:         bootID,
		source:         source,
		staleThreshold: podMetricsDefaultStaleWindow,
		maxPods:        podMetricsDefaultMaxPods,
		now:            func() time.Time { return time.Now().UTC() },
		targets:        make(map[string]PodContainerTarget),
		prevContainers: make(map[attemptSeriesKey]attemptPrevSample),
		latestByOwner:  make(map[string]PodMetricsBatch),
		subscribers:    make(map[uint64]*PodMetricsSubscriber),
	}, nil
}

// SetBootID updates the node boot identity (e.g. after a node restart) and invalidates
// prior CPU delta baselines so no pre-reboot sample can be attributed to a new boot.
func (h *PodMetricsHub) SetBootID(bootID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.bootID != bootID {
		h.bootID = bootID
		h.prevContainers = make(map[attemptSeriesKey]attemptPrevSample)
		h.prevNode = nil
		h.prevNodeBootID = ""
		h.latestByOwner = make(map[string]PodMetricsBatch)
	}
}

// RegisterTarget registers or updates a container attempt to be sampled.
// Replacing an attempt or Pod UID immediately purges older attempt baselines for that slot.
func (h *PodMetricsHub) RegisterTarget(target PodContainerTarget) {
	h.mu.Lock()
	defer h.mu.Unlock()
	slot := fmt.Sprintf("%s/%s/%s", target.Owner, target.PodUID, target.ContainerName)
	if old, ok := h.targets[slot]; ok && old.Attempt != target.Attempt {
		for k := range h.prevContainers {
			if k.owner == target.Owner && k.podUID == target.PodUID && k.containerName == target.ContainerName && k.attempt != target.Attempt {
				delete(h.prevContainers, k)
			}
		}
	}
	h.targets[slot] = target
}

// RemovePod removes all sampling targets and cached baselines for (owner, podUID).
func (h *PodMetricsHub) RemovePod(owner, podUID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	prefix := owner + "/" + podUID + "/"
	for slot := range h.targets {
		if strings.HasPrefix(slot, prefix) {
			delete(h.targets, slot)
		}
	}
	for k := range h.prevContainers {
		if k.owner == owner && k.podUID == podUID {
			delete(h.prevContainers, k)
		}
	}
}

// Subscribe attaches a non-blocking reader for one owner. Slow readers drop stale
// intermediate batches rather than stalling the shared sampler or Pod reconciliation.
func (h *PodMetricsHub) Subscribe(owner string, buffer int) *PodMetricsSubscriber {
	if buffer < 1 {
		buffer = 2
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextSubID++
	sub := &PodMetricsSubscriber{
		id:    h.nextSubID,
		owner: owner,
		ch:    make(chan PodMetricsBatch, buffer),
		hub:   h,
	}
	h.subscribers[sub.id] = sub
	return sub
}

func (h *PodMetricsHub) unsubscribe(id uint64) {
	h.mu.Lock()
	sub, ok := h.subscribers[id]
	if ok {
		delete(h.subscribers, id)
	}
	h.mu.Unlock()
	if ok {
		close(sub.ch)
	}
}

func (h *PodMetricsHub) TotalScans() int64        { return h.totalScans.Load() }
func (h *PodMetricsHub) DroppedDeliveries() int64 { return h.droppedDeliveries.Load() }

// LatestBatch returns the most recently sampled batch for owner, marking stale
// samples explicitly if they exceed staleThreshold.
func (h *PodMetricsHub) LatestBatch(owner string) (PodMetricsBatch, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b, ok := h.latestByOwner[owner]
	if !ok {
		return PodMetricsBatch{}, false
	}
	now := h.now()
	if now.Sub(b.Node.SourceTime) > h.staleThreshold && b.Node.Availability == MetricsAvailable {
		b.Node.Availability = MetricsStale
	}
	containers := make([]PodContainerMetricSample, len(b.Containers))
	for i, c := range b.Containers {
		if now.Sub(c.SourceTime) > h.staleThreshold && c.Availability == MetricsAvailable {
			c.Availability = MetricsStale
		}
		containers[i] = c
	}
	b.Containers = containers
	return b, true
}

// SampleOnce executes exactly ONE cgroup scan across all registered targets and
// broadcasts owner-scoped batches to every subscriber without blocking.
func (h *PodMetricsHub) SampleOnce(ctx context.Context) error {
	h.totalScans.Add(1)

	h.mu.Lock()
	bootID := h.bootID
	targets := make([]PodContainerTarget, 0, len(h.targets))
	owners := make(map[string]struct{})
	for _, t := range h.targets {
		targets = append(targets, t)
		owners[t.Owner] = struct{}{}
	}
	for _, sub := range h.subscribers {
		owners[sub.owner] = struct{}{}
	}
	h.mu.Unlock()

	slices.SortFunc(targets, func(a, b PodContainerTarget) int {
		if a.Owner != b.Owner {
			return strings.Compare(a.Owner, b.Owner)
		}
		if a.PodUID != b.PodUID {
			return strings.Compare(a.PodUID, b.PodUID)
		}
		return strings.Compare(a.ContainerName, b.ContainerName)
	})

	now := h.now()
	nodeObs, nodeErr := h.source.ReadNode(ctx)
	if nodeObs.ObservedAt.IsZero() {
		nodeObs.ObservedAt = now
	}

	type rawPair struct {
		target PodContainerTarget
		obs    RawCgroupObservation
		err    error
	}
	readings := make([]rawPair, len(targets))
	for i, t := range targets {
		obs, err := h.source.ReadContainer(ctx, t)
		if obs.ObservedAt.IsZero() {
			obs.ObservedAt = now
		}
		readings[i] = rawPair{target: t, obs: obs, err: err}
	}

	h.mu.Lock()
	// Abort state update if BootID changed concurrently mid-scan.
	if h.bootID != bootID {
		h.mu.Unlock()
		return nil
	}

	// Build node sample.
	nodeSample := NodeMetricSample{
		NodeName:              h.nodeName,
		BootID:                bootID,
		SourceTime:            nodeObs.ObservedAt,
		Availability:          MetricsAvailable,
		MemoryAccountingModel: podMetricsMemoryAccounting,
	}
	if nodeErr != nil || nodeObs.Unavailable {
		nodeSample.Availability = MetricsUnavailable
	} else {
		if nodeObs.CPUNanoseconds != nil {
			v := *nodeObs.CPUNanoseconds
			nodeSample.CPUNanoseconds = &v
			if h.prevNode != nil && h.prevNodeBootID == bootID && nodeObs.ObservedAt.After(h.prevNode.observedAt) && v >= h.prevNode.cpuNS {
				dt := nodeObs.ObservedAt.Sub(h.prevNode.observedAt)
				nodeSample.WindowNS = dt.Nanoseconds()
				cores := float64(v-h.prevNode.cpuNS) / float64(dt.Nanoseconds())
				nodeSample.CPUCores = &cores
			}
			h.prevNode = &attemptPrevSample{cpuNS: v, observedAt: nodeObs.ObservedAt}
			h.prevNodeBootID = bootID
		}
		if nodeObs.WorkingSetBytes != nil {
			v := *nodeObs.WorkingSetBytes
			nodeSample.WorkingSetBytes = &v
		}
		if nodeSample.CPUNanoseconds == nil || nodeSample.WorkingSetBytes == nil {
			nodeSample.Availability = MetricsPartial
		}
		if now.Sub(nodeObs.ObservedAt) > h.staleThreshold {
			nodeSample.Availability = MetricsStale
		}
	}

	// Build attempt-scoped container samples grouped by owner.
	byOwner := make(map[string][]PodContainerMetricSample)
	seenSandboxes := make(map[string]struct{})
	var totalSandboxOverhead uint64

	for _, r := range readings {
		// Ensure target is still registered at the exact same attempt (prevents stale attribution on concurrent restart).
		slot := fmt.Sprintf("%s/%s/%s", r.target.Owner, r.target.PodUID, r.target.ContainerName)
		curTarget, stillPresent := h.targets[slot]
		if !stillPresent || curTarget.Attempt != r.target.Attempt || curTarget.PodUID != r.target.PodUID {
			continue
		}

		sample := PodContainerMetricSample{
			Owner:         r.target.Owner,
			Namespace:     r.target.Namespace,
			PodName:       r.target.PodName,
			PodUID:        r.target.PodUID,
			ContainerName: r.target.ContainerName,
			ContainerID:   r.target.ContainerID,
			Attempt:       r.target.Attempt,
			BootID:        bootID,
			SourceTime:    r.obs.ObservedAt,
			Availability:  MetricsAvailable,
		}
		if r.err != nil || r.obs.Unavailable {
			sample.Availability = MetricsUnavailable
		} else {
			key := attemptSeriesKey{
				owner:         r.target.Owner,
				podUID:        r.target.PodUID,
				containerName: r.target.ContainerName,
				attempt:       r.target.Attempt,
				bootID:        bootID,
			}
			if r.obs.CPUNanoseconds != nil {
				v := *r.obs.CPUNanoseconds
				sample.CPUNanoseconds = &v
				if prev, ok := h.prevContainers[key]; ok && r.obs.ObservedAt.After(prev.observedAt) && v >= prev.cpuNS {
					dt := r.obs.ObservedAt.Sub(prev.observedAt)
					sample.WindowNS = dt.Nanoseconds()
					cores := float64(v-prev.cpuNS) / float64(dt.Nanoseconds())
					sample.CPUCores = &cores
					sample.Idle = cores == 0
				}
				h.prevContainers[key] = attemptPrevSample{cpuNS: v, observedAt: r.obs.ObservedAt}
			}
			if r.obs.WorkingSetBytes != nil {
				v := *r.obs.WorkingSetBytes
				sample.WorkingSetBytes = &v
			}
			if r.obs.SandboxOverheadBytes != nil {
				v := *r.obs.SandboxOverheadBytes
				sample.SandboxOverheadBytes = &v
				if r.target.SandboxID != "" {
					if _, counted := seenSandboxes[r.target.SandboxID]; !counted {
						seenSandboxes[r.target.SandboxID] = struct{}{}
						totalSandboxOverhead += v
					}
				}
			}
			if r.obs.Partial || sample.CPUNanoseconds == nil || sample.WorkingSetBytes == nil {
				sample.Availability = MetricsPartial
			}
			if now.Sub(r.obs.ObservedAt) > h.staleThreshold {
				sample.Availability = MetricsStale
			}
		}
		byOwner[r.target.Owner] = append(byOwner[r.target.Owner], sample)
	}
	nodeSample.TotalSandboxOverheadBytes = totalSandboxOverhead

	// Construct bounded batches per owner and fan out to subscribers non-blockingly.
	batches := make(map[string]PodMetricsBatch, len(owners))
	for owner := range owners {
		items := byOwner[owner]
		truncated := false
		if h.maxPods > 0 {
			podSet := make(map[string]struct{})
			kept := make([]PodContainerMetricSample, 0, len(items))
			for _, it := range items {
				if _, ok := podSet[it.PodUID]; !ok && len(podSet) >= h.maxPods {
					truncated = true
					continue
				}
				podSet[it.PodUID] = struct{}{}
				kept = append(kept, it)
			}
			items = kept
		}
		batch := PodMetricsBatch{
			Schema:      podMetricsSchema,
			Owner:       owner,
			NodeName:    h.nodeName,
			BootID:      bootID,
			GeneratedAt: now,
			Truncated:   truncated,
			Node:        nodeSample,
			Containers:  items,
		}
		if encoded, err := json.Marshal(batch); err == nil {
			batch.BytesPerUpdate = len(encoded)
		}
		h.latestByOwner[owner] = batch
		batches[owner] = batch
	}

	subs := make([]*PodMetricsSubscriber, 0, len(h.subscribers))
	for _, sub := range h.subscribers {
		subs = append(subs, sub)
	}
	h.mu.Unlock()

	for _, sub := range subs {
		if sub.closed.Load() {
			continue
		}
		batch, ok := batches[sub.owner]
		if !ok {
			continue
		}
		select {
		case sub.ch <- batch:
		default:
			// Drop oldest unread batch so a slow subscriber never blocks the sampler.
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- batch:
			default:
			}
			h.droppedDeliveries.Add(1)
		}
	}
	return nil
}

// ParseCgroupV2Usage parses Linux cgroup v2 `cpu.stat`, `memory.current`, and
// `memory.stat` text into cumulative CPU nanoseconds and Kubernetes working-set bytes.
func ParseCgroupV2Usage(cpuStat, memCurrent, memStat string) (cpuNS *uint64, workingSet *uint64) {
	for _, line := range strings.Split(cpuStat, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "usage_usec" {
			if usec, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				ns := usec * 1000
				cpuNS = &ns
			}
		}
	}
	curVal, curErr := strconv.ParseUint(strings.TrimSpace(memCurrent), 10, 64)
	if curErr == nil {
		var inactiveFile uint64
		for _, line := range strings.Split(memStat, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[0] == "inactive_file" {
				if v, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
					inactiveFile = v
				}
			}
		}
		var ws uint64
		if curVal > inactiveFile {
			ws = curVal - inactiveFile
		}
		workingSet = &ws
	}
	return cpuNS, workingSet
}

// RenderMetricsResourcePrometheus renders Kubernetes Metrics Server compatible
// `/metrics/resource` Prometheus exposition text. Missing/unavailable counters
// are omitted rather than emitted as misleading zeros.
func RenderMetricsResourcePrometheus(batch PodMetricsBatch) string {
	var b strings.Builder
	b.WriteString("# HELP node_cpu_usage_seconds_total Cumulative cpu time consumed by the node in core-seconds\n")
	b.WriteString("# TYPE node_cpu_usage_seconds_total counter\n")
	if batch.Node.Availability == MetricsAvailable || batch.Node.Availability == MetricsPartial {
		ts := batch.Node.SourceTime.UnixMilli()
		if batch.Node.CPUNanoseconds != nil {
			secs := float64(*batch.Node.CPUNanoseconds) / 1e9
			fmt.Fprintf(&b, "node_cpu_usage_seconds_total %.9f %d\n", secs, ts)
		}
	}
	b.WriteString("# HELP node_memory_working_set_bytes Current working set of the node in bytes\n")
	b.WriteString("# TYPE node_memory_working_set_bytes gauge\n")
	if batch.Node.Availability == MetricsAvailable || batch.Node.Availability == MetricsPartial {
		ts := batch.Node.SourceTime.UnixMilli()
		if batch.Node.WorkingSetBytes != nil {
			fmt.Fprintf(&b, "node_memory_working_set_bytes %d %d\n", *batch.Node.WorkingSetBytes, ts)
		}
	}
	b.WriteString("# HELP container_cpu_usage_seconds_total Cumulative cpu time consumed by the container in core-seconds\n")
	b.WriteString("# TYPE container_cpu_usage_seconds_total counter\n")
	for _, c := range batch.Containers {
		if (c.Availability != MetricsAvailable && c.Availability != MetricsPartial) || c.CPUNanoseconds == nil {
			continue
		}
		secs := float64(*c.CPUNanoseconds) / 1e9
		fmt.Fprintf(&b, "container_cpu_usage_seconds_total{container=%q,namespace=%q,pod=%q,uid=%q,attempt=%q} %.9f %d\n",
			c.ContainerName, c.Namespace, c.PodName, c.PodUID, strconv.FormatUint(uint64(c.Attempt), 10),
			secs, c.SourceTime.UnixMilli())
	}
	b.WriteString("# HELP container_memory_working_set_bytes Current working set of the container in bytes\n")
	b.WriteString("# TYPE container_memory_working_set_bytes gauge\n")
	for _, c := range batch.Containers {
		if (c.Availability != MetricsAvailable && c.Availability != MetricsPartial) || c.WorkingSetBytes == nil {
			continue
		}
		fmt.Fprintf(&b, "container_memory_working_set_bytes{container=%q,namespace=%q,pod=%q,uid=%q,attempt=%q} %d %d\n",
			c.ContainerName, c.Namespace, c.PodName, c.PodUID, strconv.FormatUint(uint64(c.Attempt), 10),
			*c.WorkingSetBytes, c.SourceTime.UnixMilli())
	}
	return b.String()
}

// TopPodContainerRow represents one row comparable to `kubectl top pod --containers`.
type TopPodContainerRow struct {
	Namespace     string
	PodName       string
	ContainerName string
	CPUMillicores *int64
	MemoryMiB     *int64
}

// FormatTopPodContainers maps a PodMetricsBatch into `kubectl top pod --containers` rows.
func FormatTopPodContainers(batch PodMetricsBatch) []TopPodContainerRow {
	rows := make([]TopPodContainerRow, 0, len(batch.Containers))
	for _, c := range batch.Containers {
		row := TopPodContainerRow{
			Namespace:     c.Namespace,
			PodName:       c.PodName,
			ContainerName: c.ContainerName,
		}
		if c.CPUCores != nil {
			m := int64(math.Round(*c.CPUCores * 1000))
			row.CPUMillicores = &m
		}
		if c.WorkingSetBytes != nil {
			mib := int64(*c.WorkingSetBytes / (1 << 20))
			row.MemoryMiB = &mib
		}
		rows = append(rows, row)
	}
	return rows
}

// newPodMetricsHTTPHandler exposes `/micropod/pods/metrics` (JSON) and `/metrics/resource` (Prometheus).
func newPodMetricsHTTPHandler(hub *PodMetricsHub) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/micropod/pods/metrics", func(w http.ResponseWriter, r *http.Request) {
		owner := strings.TrimSpace(r.Header.Get("X-Micropod-Owner"))
		if owner == "" {
			http.Error(w, "missing X-Micropod-Owner header", http.StatusBadRequest)
			return
		}
		batch, ok := hub.LatestBatch(owner)
		if !ok {
			http.Error(w, "no metrics sampled yet for owner", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(batch)
	})
	mux.HandleFunc("/metrics/resource", func(w http.ResponseWriter, r *http.Request) {
		owner := strings.TrimSpace(r.Header.Get("X-Micropod-Owner"))
		if owner == "" {
			owner = strings.TrimSpace(r.URL.Query().Get("owner"))
		}
		if owner == "" {
			http.Error(w, "missing X-Micropod-Owner header or owner query parameter", http.StatusBadRequest)
			return
		}
		batch, ok := hub.LatestBatch(owner)
		if !ok {
			http.Error(w, "no metrics sampled yet", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(RenderMetricsResourcePrometheus(batch)))
	})
	return mux
}
