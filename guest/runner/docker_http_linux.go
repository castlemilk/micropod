package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/distribution/reference"
	"golang.org/x/sys/unix"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// extraRoutes lets feature files add Docker API routes from their own init()
// without editing dispatch. They are consulted, in registration order, only
// for requests no built-in route matched, just before the 501 fallback; the
// first handler that returns handled=true wins. path has the leading slash and
// any /v1.NN prefix removed. POST and DELETE requests already hold an
// engineLease for the handler's lifetime (a hijacked connection included).
var extraRoutes []func(s *dockerEngine, w http.ResponseWriter, r *http.Request, method, path string) (handled bool, err error)

// dockerCommitUnavailable is the answer to POST /commit on either socket.
const dockerCommitUnavailable = "docker commit is not available on this engine: build the image with docker build instead"

// engineCommit is set at link time by ci/build-runner-tools.sh to the commit
// recorded in the bundle's runner/manifest.json, and reported as GitCommit.
var engineCommit = "unknown"

// The /_ping header that identifies a Micropod engine, and its value (the
// identity's version, not the engine's).
const (
	micropodEngineHeader   = "Micropod-Engine"
	micropodEngineIdentity = "1"
)

func (s *dockerEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w}
	r, span := s.traceLifecycleRequest(r)
	r, phases := s.startPhaseRecorder(r)
	var errMsg string
	if err := s.dispatch(rec, r); err != nil {
		code := 500
		var problem apiError
		if errors.As(err, &problem) {
			code = problem.code
		} else if isClientCanceled(r.Context(), err) {
			// The HTTP client closed or canceled its own request context; record
			// as 499 (Client Closed Request) rather than a 5xx server failure.
			code = 499
		}
		errMsg = err.Error()
		writeJSON(rec, code, map[string]string{"message": errMsg})
	}
	otelSampled := span != nil && span.IsRecording()
	if span != nil {
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		span.SetAttributes(attribute.Int("http.response.status_code", status))
		if status >= 400 {
			span.SetStatus(codes.Error, "")
		}
		span.End()
	}
	s.metrics.api.recordHTTPWithPhases("docker_api", r.Method, r.URL.Path, rec.status, start, time.Since(start), errMsg, phases, otelSampled)
}
func isClientCanceled(ctx context.Context, err error) bool {
	if ctx.Err() == nil {
		return false
	}
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		status.Code(err) == grpccodes.Canceled ||
		status.Code(err) == grpccodes.DeadlineExceeded
}

func (s *dockerEngine) dispatch(w http.ResponseWriter, r *http.Request) error {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if strings.HasPrefix(path, "v1.") {
		v, rest, _ := strings.Cut(path, "/")
		minor, e := strconv.Atoi(strings.TrimPrefix(v, "v1."))
		if e != nil || minor < 41 || minor > 49 {
			return fail(400, "supported Docker API versions are 1.41 through 1.49")
		}
		path = rest
	}
	method := r.Method
	if name := r.Header.Get(familyHeader); name != "" && viewerOf(r.Context()) == "" {
		if !validFamilyName(name) {
			return fail(400, "invalid "+familyHeader+": expected 1 to 128 of [A-Za-z0-9_.-], starting with a letter or digit")
		}
		r = r.WithContext(withRequestFamily(r.Context(), name))
	}
	switch {
	case path == "auth" && method == http.MethodPost:
		return registryLogin(w, r)
	case (path == "grpc" || path == "session") && method == http.MethodPost:
		return s.dockerBuildkitUpgrade(w, r, path)
	case path == "_ping" && (method == "HEAD" || method == "GET"):
		w.Header().Set("API-Version", dockerAPI)
		w.Header().Set("Ostype", "linux")
		// Says this is a Micropod engine, on every socket and through any
		// proxy that forwards /_ping (a Cuttlefish runner's): Micropod's
		// docker command keeps an ambient endpoint that sends it and
		// replaces one that does not (dockercli/internal/endpoint).
		w.Header().Set(micropodEngineHeader, micropodEngineIdentity)
		if s.buildkitSocket != "" {
			w.Header().Set("Builder-Version", "2")
		}
		w.WriteHeader(200)
		if method == "GET" {
			_, _ = io.WriteString(w, "OK")
		}
		return nil
	case path == "version" && method == "GET":
		writeJSON(w, 200, map[string]any{"Version": "micropod", "ApiVersion": dockerAPI, "MinAPIVersion": "1.41", "Os": "linux", "Arch": "arm64", "Platform": map[string]string{"Name": "Micropod"}, "GitCommit": engineCommit, "MicropodCapabilities": s.socketCapabilities(r.Context(), engineCapabilities(s.buildkitSocket != ""))})
		return nil
	case path == "events" && method == "GET":
		return s.serveEvents(w, r)
	case path == "micropod/buildkit" && method == "GET":
		if s.buildkitSocket == "" {
			return fail(503, "BuildKit is unavailable")
		}
		writeJSON(w, 200, map[string]string{"worker": "containerd", "runtime": "crun"})
		return nil
	case path == "micropod/metrics" && method == "GET":
		metrics := s.metrics.snapshot()
		network := s.metrics.networks.snapshot()
		if s.direct != nil {
			network["macvlan_quarantined_ports"] = s.direct.quarantined()
			if counts := s.direct.linkCounters(); counts != nil {
				network["published_link"] = counts
			}
		}
		metrics["network"] = network
		now := time.Now()
		metrics["anonymous_volumes"] = s.anonymousVolumeReport(now)
		metrics["service_tmpfs_volumes"] = s.serviceTmpfsReport()
		metrics["volume_reuse"] = s.volumeReuseMetrics(now)
		metrics["copy_up_cache"] = s.copyUpCache.snapshot()
		metrics["direct_retained_rootfs"] = s.directRetainedRootFSStatus()
		metrics["direct_retained_starts"] = s.directRetainedStarts.Load()
		metrics["console_inlined_starts"] = s.consoleInlinedStarts.Load()
		metrics["rootfs_prepare_commits_elided"] = s.rootfsPrepareCommitsElided.Load()
		_, osJournaled := pathJournaledExt4Device(dockerStateRoot)
		metrics["journaled_ext4_os_disk"] = osJournaled
		apiSnap, recentIssues := s.metrics.api.snapshot()
		metrics["api"] = apiSnap
		metrics["reaper"] = s.metrics.reaper.snapshot()
		metrics["recent_issues"] = recentIssues
		metrics["start_parallelism_limit"] = cap(s.startSlots)
		metrics["setup_slots_in_use"] = len(s.startSlots)
		metrics["setup_wait_usec_total"] = s.metrics.setupWaitUS.Load()
		metrics["exec_records"] = s.execRecordMetrics()
		metrics["event_streams"] = s.events.streamMetrics()
		// Who holds the image lock, who waits, and the latest wait that
		// reached imageLockSlow (image_lock.go).
		metrics["image_lock"] = s.imageLock.snapshot()
		// Builds solving through the Docker socket now: work a restart
		// would cut off though no container runs for it.
		metrics["builds"] = map[string]int{"running": s.builds.runningBuilds()}
		// The Mac's side of the published ports: the VMM's flow table and
		// the connections it refused or reset (absent from a VMM before it).
		flows, err := vmmPublishedFlows(r.Context())
		if flows != nil {
			metrics["published_flows"] = flows
		}
		if err != nil {
			metrics["published_flows_error"] = err.Error()
		}
		for k, v := range s.memoryPressure.metrics.snapshot(s.cachePolicy.get().memoryPressure()) {
			metrics[k] = v
		}
		if jbd2 := readJBD2Stats(); len(jbd2) > 0 {
			metrics["jbd2"] = jbd2
		}
		if r.URL.Query().Get("host") == "1" {
			// Walks every process: asked for by a scale run, not by the
			// host's health polls.
			metrics["host"] = hostMetrics("/proc")
		}
		writeJSON(w, 200, metrics)
		return nil
	case path == "micropod/debug/residue" && method == "GET":
		// What a privileged container could leave in the machine
		// (docker_privileged_linux.go): the machine's socket only.
		if !cacheOriginOf(r.Context()).hostFacing {
			return fail(http.StatusForbidden, "only the machine's own socket reads the machine's residue")
		}
		writeJSON(w, 200, s.residue())
		return nil
	case path == "micropod/traces" && (method == "GET" || method == "POST"):
		s.serveObservabilityTraces(w, r)
		return nil
	case path == "micropod/traces/clear" && method == "POST":
		s.serveObservabilityTraces(w, r)
		return nil
	case path == "micropod/storage" && method == "GET":
		// All snapshots, writable layers and caches live on this ext4 disk.
		// statfs stays constant-cost even when many jobs share a package cache.
		var st unix.Statfs_t
		if err := unix.Statfs(engineRoot, &st); err != nil {
			return err
		}
		block := uint64(st.Bsize)
		writeJSON(w, 200, map[string]uint64{"total_bytes": st.Blocks * block, "used_bytes": (st.Blocks - st.Bfree) * block, "available_bytes": st.Bavail * block})
		return nil
	case path == "micropod/volumes/anonymous" && method == "GET":
		return s.anonymousVolumesRoute(w, r)
	case path == "micropod/volumes/stale" && method == "GET":
		return s.staleVolumesRoute(w, r)
	case path == "micropod/volumes/prune" && method == "POST":
		return s.pruneStaleVolumesRoute(w, r)
	case path == "micropod/recommendations" && method == "GET":
		return s.recommendationsRoute(w, r)
	case path == "micropod/capacity" && method == "GET":
		writeJSON(w, 200, s.capacityReport())
		return nil
	case path == "micropod/families/prune" && method == "POST":
		return s.pruneFamilyRoute(w, r)
	case path == "micropod/containers/summary" && method == "GET":
		return s.containersSummary(w, r)
	case path == "info" && method == "GET":
		info := s.info()
		if viewer := viewerOf(r.Context()); viewer != "" {
			// A container's socket names the container it belongs to.
			info["Labels"] = append(info["Labels"].([]string), delegatedOwnerLabel+viewer)
		}
		if viewerOf(r.Context()) != "" && !privateRootless() {
			// A container's socket: a bind names a path as that container
			// sees it, in its own mounts (ownerViewBinds), and, on a
			// shared-engine rig (portsOnOwnerLoopback), a published port is
			// on its own loopback. A client that binds its own files
			// (cf-steps) keeps them in its mounts on such an engine.
			info["Labels"] = append(info["Labels"].([]string), delegatedBindsLabel)
			if s.cachePolicy.get().socketForAnyTier() {
				info["Labels"] = append(info["Labels"].([]string), delegatedPortsLabel)
			}
		}
		info["MicropodCapabilities"] = s.socketCapabilities(r.Context(), []string{"restart"})
		info["NEventsListener"] = s.events.subscribers()
		writeJSON(w, 200, info)
		return nil
	}
	// Hold the cross-process admission lock for all mutating requests. Start
	// additionally transfers its own lease to the job until its pod is gone.
	if method == "POST" || method == "DELETE" {
		lease, err := engineLease()
		if err != nil {
			return err
		}
		defer lease.Close()
	}
	switch {
	case path == "networks" || strings.HasPrefix(path, "networks/"):
		return s.networks(w, r, strings.TrimPrefix(path, "networks"))
	case strings.HasPrefix(path, "images/"):
		return s.images(w, r, strings.TrimPrefix(path, "images/"))
	case path == "volumes" || strings.HasPrefix(path, "volumes/"):
		return s.volumes(w, r, strings.TrimPrefix(path, "volumes"))
	case path == "containers/create" && method == "POST":
		platform, err := requestedPlatform(r.URL.Query().Get("platform"))
		if err != nil {
			return err
		}
		b, err := readBody(w, r)
		if err != nil {
			return err
		}
		// A buildx builder or tonistiigi/binfmt asks for a privileged
		// container: the engine serves it unprivileged (docker_standin_linux.go).
		b, standIn := standInCreate(r.URL.Query().Get("name"), b)
		if err := s.standInUnavailable(standIn); err != nil {
			return err
		}
		spec, err := parseDockerConfigWith(b, s.privilegedAllowed(r.Context()))
		if err != nil {
			return fail(400, err.Error())
		}
		spec.standIn = standIn
		c, err := s.createFor(r.Context(), spec, r.URL.Query().Get("name"), platform)
		if err != nil {
			return err
		}
		warnings := s.familyPortWarnings(c)
		if warnings == nil {
			warnings = []string{}
		}
		writeJSON(w, 201, map[string]any{"Id": c.ID, "Warnings": warnings})
		return nil
	case path == "build" && method == "POST":
		return s.classicBuild(w, r)
	case path == "containers/json" && method == "GET":
		return s.list(w, r)
	case path == "containers/prune" && method == "POST":
		return s.pruneContainers(w, r)
	case strings.HasPrefix(path, "exec/"):
		return s.exec(w, r, strings.TrimPrefix(path, "exec/"))
	case strings.HasPrefix(path, "containers/"):
		key, op, _ := strings.Cut(strings.TrimPrefix(path, "containers/"), "/")
		if method == "GET" && op == "json" {
			wantSize := truth(r.URL.Query().Get("size"))
			viewer := viewerOf(r.Context())
			s.mu.RLock()
			c, err := s.resolveContainerLocked(viewer, key)
			if err != nil {
				s.mu.RUnlock()
				return err
			}
			if err := refuseOwnerSelf(r.Context(), c, method, op); err != nil {
				s.mu.RUnlock()
				return err
			}
			v := s.inspectDockerContainer(c)
			var sizeRows []dockerContainerListRow
			var sizeLayers map[string]string
			if wantSize {
				sizeRows = []dockerContainerListRow{{ID: c.ID, ImageID: c.ImageID}}
				sizeLayers = map[string]string{c.ID: c.writableLayer()}
			}
			s.mu.RUnlock()
			if wantSize {
				s.containerListSizes(r.Context(), sizeRows, sizeLayers)
				v["SizeRw"] = sizeRows[0].SizeRw
				v["SizeRootFs"] = sizeRows[0].SizeRootFs
			}
			writeJSON(w, 200, v)
			return nil
		}
		c, err := s.lookupFor(r.Context(), key)
		if err != nil {
			return err
		}
		if err := refuseOwnerSelf(r.Context(), c, method, op); err != nil {
			return err
		}
		switch method + " " + op {
		case "GET stats":
			return s.stats(w, r, c)
		case "GET archive", "HEAD archive", "PUT archive":
			return s.serveArchive(w, r, c)
		case "POST start", "POST stop", "POST kill", "POST restart", "DELETE ":
			return s.containerLifecycle(w, r, c, op)
		case "POST wait":
			return s.wait(w, r, c)
		case "POST attach", "GET logs":
			return s.stream(w, r, c, op == "attach")
		case "POST resize":
			return s.resizeContainer(w, r, c)
		case "POST rename":
			return s.renameContainer(w, r, c)
		case "POST pause", "POST unpause":
			return s.pauseContainer(w, r, c, op == "pause")
		case "GET top":
			return s.topContainer(w, r, c)
		case "GET export":
			return s.exportContainer(w, r, c)
		case "GET changes":
			return s.changesContainer(w, r, c)
		case "POST update":
			return s.updateContainer(w, r, c)
		case "POST attach/ws", "GET attach/ws":
			return fail(501, "the WebSocket attach is not available on this engine: use POST /containers/{id}/attach")
		case "POST exec":
			return s.createExec(w, r, c)
		default:
			return fail(501, "unsupported container operation: "+op)
		}
	case path == "commit" && method == "POST":
		return fail(501, dockerCommitUnavailable)
	case path == "plugins" && method == "GET":
		writeJSON(w, 200, []any{})
		return nil
	case strings.HasPrefix(path, "plugins/") && strings.HasSuffix(path, "/json") && method == "GET":
		// This engine runs no plugins, and it is the only engine behind its
		// socket (the VMM relays the host's socket to it alone; a delegated
		// socket is a view of it): a plugin it does not hold is no plugin
		// at all, so it answers as dockerd with none installed, 404. docker
		// inspect without --type asks for a plugin of the name after the
		// container, image, network and volume (and, on a swarm manager,
		// the swarm objects), and goes on only past a 404: the 501 this
		// answered before ended the walk with "operation is unavailable"
		// where Compose, Testcontainers and an Actions container step wait
		// for "No such object".
		return fail(404, fmt.Sprintf("plugin %q not found", strings.TrimSuffix(strings.TrimPrefix(path, "plugins/"), "/json")))
	default:
		for _, route := range extraRoutes {
			// An error counts as handled: the route recognised the request.
			if handled, err := route(s, w, r, method, path); handled || err != nil {
				return err
			}
		}
		return fail(501, "operation is unavailable on the Micropod native engine")
	}
}
func truth(s string) bool { return s == "1" || s == "true" }

// Clients use either arrays (current SDK) or sets (the stock Docker CLI) in filters.
func dockerFilters(raw string, allowed ...string) (map[string][]string, error) {
	return dockerFilterValues(raw, nil, allowed)
}

func dockerFilterValues(raw string, setKeys, allowed []string) (map[string][]string, error) {
	if raw == "" {
		return nil, nil
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		return nil, fail(400, "invalid filters")
	}
	out := make(map[string][]string, len(wire))
	for key, value := range wire {
		if !slices.Contains(allowed, key) {
			return nil, fail(400, "unsupported filter: "+key)
		}
		var items []string
		if err := json.Unmarshal(value, &items); err != nil {
			var set map[string]bool
			if err := json.Unmarshal(value, &set); err != nil {
				return nil, fail(400, "invalid filter values")
			}
			for k, enabled := range set {
				if enabled || slices.Contains(setKeys, key) {
					items = append(items, k)
				}
			}
		}
		out[key] = items
	}
	return out, nil
}

type dockerContainerListHostConfig struct {
	NetworkMode string
}

type dockerContainerListRow struct {
	ID              string `json:"Id"`
	Names           []string
	Image           string
	ImageID         string
	Command         string
	Created         int64
	State           string
	Status          string
	Labels          map[string]string
	Ports           []dockerSummaryPort
	Mounts          []map[string]any
	HostConfig      dockerContainerListHostConfig
	NetworkSettings dockerNetworkSettings
	// With `size` (`docker ps -s`): containerListSizes. /system/df's rows
	// carry their own, always present.
	SizeRw     int64 `json:",omitempty"`
	SizeRootFs int64 `json:",omitempty"`
	created    time.Time
}

// containerListRowLocked is c's row in GET /containers/json (and, with its
// sizes, in /system/df). Call with s.mu held.
func (s *dockerEngine) containerListRowLocked(c *dockerContainer) dockerContainerListRow {
	status := c.dockerStatus()
	return dockerContainerListRow{
		ID: c.ID, Names: []string{"/" + c.Name}, Image: c.Config.Image, ImageID: c.ImageID,
		Command: strings.Join(append(append([]string{}, c.Config.Entrypoint...), c.Config.Cmd...), " "),
		Created: c.Created.Unix(), State: status, Status: c.dockerListStatus(time.Now()), Labels: c.Config.Labels,
		Ports: c.effectivePorts().summary(), Mounts: c.mountList(), created: c.Created,
		HostConfig:      dockerContainerListHostConfig{NetworkMode: networkName(c.Config.HostConfig.NetworkMode)},
		NetworkSettings: dockerNetworkSettings{Networks: s.dockerContainerNetworks(c)},
	}
}

func containerListOrder(at time.Time, aid string, bt time.Time, bid string) int {
	if order := bt.Compare(at); order != 0 {
		return order
	}
	return cmp.Compare(aid, bid)
}

// keepNewest inserts c into a newest-first slice bounded by its capacity.
// Once full, most candidates need only one comparison with the oldest.
func keepNewest(rows []*dockerContainer, c *dockerContainer) []*dockerContainer {
	i := len(rows)
	for i > 0 && containerListOrder(c.Created, c.ID, rows[i-1].Created, rows[i-1].ID) < 0 {
		i--
	}
	if i == cap(rows) {
		return rows
	}
	if len(rows) < cap(rows) {
		rows = rows[:len(rows)+1]
	}
	copy(rows[i+1:], rows[i:])
	rows[i] = c
	return rows
}

func (s *dockerEngine) list(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	filters, err := dockerFilterValues(q.Get("filters"), []string{"name", "ancestor", "network"},
		[]string{"label", "name", "id", "status", "ancestor", "network", "exited", "health", "volume", "before", "since", "publish", "expose", "is-task"})
	if err != nil {
		return err
	}
	more, err := s.parseListFilters(r.Context(), filters)
	if err != nil {
		return err
	}
	ancestors, filterAncestor := filters["ancestor"]
	delete(filters, "ancestor")
	names := filters["name"]
	delete(filters, "name")
	networks, filterNetwork := filters["network"]
	delete(filters, "network")
	patterns := make([]*regexp.Regexp, 0, len(names))
	for _, value := range names {
		if pattern, err := regexp.Compile(value); err == nil {
			patterns = append(patterns, pattern)
		}
	}
	// `docker ps -n N` (`-l`: 1) lists the N newest, stopped ones too, as
	// dockerd's limit does; 0 or less is no limit.
	limit := 0
	if raw := q.Get("limit"); raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil {
			return fail(http.StatusBadRequest, "invalid limit "+strconv.Quote(raw))
		}
	}
	size := truth(q.Get("size"))
	layers := map[string]string{}
	all := truth(q.Get("all")) || limit > 0 || len(filters["status"]) != 0 || len(more.exited) != 0
	list := []dockerContainerListRow{}
	viewer := viewerOf(r.Context())
	s.mu.RLock()
	// For ps -l and small -n queries, defer mount, port and network
	// expansion until we know which matches survive. Bound the insertion
	// work under RLock independently of the requested limit. Ancestor
	// matching needs the full set of image IDs after releasing the lock.
	var buf [16]*dockerContainer
	var newest []*dockerContainer
	if !filterAncestor && limit > 0 && limit <= len(buf) && limit < len(s.containers) {
		newest = buf[:0:limit]
	}
	appendRow := func(c *dockerContainer) {
		list = append(list, s.containerListRowLocked(c))
		if size {
			layers[c.ID] = c.writableLayer()
		}
	}
	for _, c := range s.containers {
		if !all && c.stopped() || !seesContainer(viewer, c) {
			continue
		}
		if len(names) != 0 && !slices.ContainsFunc(patterns, func(pattern *regexp.Regexp) bool {
			return pattern.MatchString(c.Name) || pattern.MatchString("/"+c.Name)
		}) {
			continue
		}
		if filterNetwork && !s.matchesDockerNetwork(c, networks) {
			continue
		}
		if !more.matches(c) {
			continue
		}
		match := matchesLabels(c.Config.Labels, filters["label"])
		for k, values := range filters {
			if k == "label" || len(values) == 0 {
				continue
			}
			anyMatch := false
			for _, v := range values {
				anyMatch = anyMatch || (k == "id" && strings.HasPrefix(c.ID, v)) || (k == "status" && c.dockerStatus() == v)
			}
			match = match && anyMatch
		}
		if !match {
			continue
		}
		if newest != nil {
			newest = keepNewest(newest, c)
		} else {
			appendRow(c)
		}
	}
	if newest != nil {
		list = make([]dockerContainerListRow, 0, len(newest))
		for _, c := range newest {
			appendRow(c)
		}
	}
	s.mu.RUnlock()
	if filterAncestor {
		ids := make(map[string]bool)
		for _, row := range list {
			ids[row.ImageID] = true
		}
		matching, err := s.matchContainerAncestorImages(r.Context(), ancestors, ids)
		if err != nil {
			return err
		}
		list = slices.DeleteFunc(list, func(row dockerContainerListRow) bool { return !matching[row.ImageID] })
	}
	if newest == nil {
		slices.SortFunc(list, func(a, b dockerContainerListRow) int {
			return containerListOrder(a.created, a.ID, b.created, b.ID)
		})
		if limit > 0 && len(list) > limit {
			list = list[:limit]
		}
	}
	if size {
		s.containerListSizes(r.Context(), list, layers)
	}
	writeJSON(w, 200, list)
	return nil
}

// containersSummary returns every container with published ports and cache
// metadata in a single vsock RTT, avoiding N+1 docker inspect calls on list.
func (s *dockerEngine) containersSummary(w http.ResponseWriter, r *http.Request) error {
	type summaryPort struct {
		HostIP        string `json:"hostIp,omitempty"`
		HostPort      uint32 `json:"hostPort"`
		ContainerPort uint32 `json:"containerPort"`
		Protocol      string `json:"protocol"`
	}
	type summaryRow struct {
		ID            string            `json:"id"`
		Name          string            `json:"name"`
		Image         string            `json:"image"`
		State         string            `json:"state"`
		ExitCode      int32             `json:"exitCode"`
		Created       int64             `json:"created"`
		Labels        map[string]string `json:"labels,omitempty"`
		Ports         []summaryPort     `json:"ports,omitempty"`
		MicropodCache map[string]any    `json:"micropodCache,omitempty"`
		created       time.Time
	}
	s.mu.RLock()
	rows := make([]summaryRow, 0, len(s.containers))
	for _, c := range s.containers {
		if c.removed {
			continue
		}
		var ports []summaryPort
		for key, bindings := range c.effectivePorts() {
			pStr, proto, _ := strings.Cut(key, "/")
			if proto == "" {
				proto = "tcp"
			}
			cp, _ := strconv.ParseUint(pStr, 10, 32)
			for _, b := range bindings {
				hp, _ := strconv.ParseUint(b.HostPort, 10, 32)
				if cp > 0 && hp > 0 {
					ports = append(ports, summaryPort{
						HostIP: b.HostIP, HostPort: uint32(hp), ContainerPort: uint32(cp), Protocol: proto,
					})
				}
			}
		}
		row := summaryRow{
			ID:       c.ID,
			Name:     c.Name,
			Image:    c.Config.Image,
			State:    c.dockerStatus(),
			ExitCode: c.Exit,
			Created:  c.Created.Unix(),
			Labels:   c.Config.Labels,
			Ports:    ports,
			created:  c.Created,
		}
		if c.Cache != nil {
			row.MicropodCache = map[string]any{
				"scope":    c.Cache.Scope,
				"trust":    c.Cache.Trust,
				"readOnly": c.Cache.ReadOnly,
				"tools":    c.cacheToolStates(),
			}
		}
		rows = append(rows, row)
	}
	s.mu.RUnlock()
	slices.SortFunc(rows, func(a, b summaryRow) int {
		if order := b.created.Compare(a.created); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	writeJSON(w, 200, map[string]any{"containers": rows})
	return nil
}
func (s *dockerEngine) wait(w http.ResponseWriter, r *http.Request, c *dockerContainer) error {
	condition := r.URL.Query().Get("condition")
	if condition != "" && condition != "not-running" && condition != "next-exit" && condition != "removed" {
		return fail(400, "invalid wait condition")
	}
	s.mu.Lock()
	ready := c.removed || c.Phase == "dead" || (condition != "removed" && condition != "next-exit" && !c.busy() && c.restartPending == nil)
	result := c.waitStatus()
	var pending *dockerExitReceipt
	if !ready && condition != "removed" {
		pending = c.pendingExitReceipt()
	}
	s.mu.Unlock()
	// Docker waits for this acknowledgement before it sends the start request.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	w.(http.Flusher).Flush()
	if pending != nil {
		// A not-running wait took the receipt because c was busy, so it also
		// ends when c stops being busy without an exit (awaitExit).
		var completed bool
		result, completed = s.awaitExit(r.Context(), c, pending, condition != "next-exit")
		if !completed {
			return nil
		}
	} else if !ready {
		var completed bool
		result, completed = s.waitRemoved(r.Context(), c)
		if !completed {
			return nil
		}
	}
	// Removed means the names its delegated socket's family held are free
	// too: `docker run --rm` of a job's container answers once they are.
	if condition == "removed" && !s.awaitFamily(r.Context(), c) {
		return nil
	}
	// The CLI can close its attached stream when a wait finishes. Deliver
	// the final frames before acknowledging exit to foreground clients.
	if result.readersDone != nil && (condition == "removed" || condition == "next-exit") {
		select {
		case <-result.readersDone:
		case <-r.Context().Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	payload := map[string]any{"StatusCode": result.exit}
	if result.failure != "" {
		payload["Error"] = map[string]string{"Message": result.failure}
	}
	_ = json.NewEncoder(w).Encode(payload)
	return nil
}

func (s *dockerEngine) waitRemoved(ctx context.Context, c *dockerContainer) (dockerWaitStatus, bool) {
	for {
		s.mu.RLock()
		if c.removed || c.Phase == "dead" {
			result := c.waitStatus()
			s.mu.RUnlock()
			return result, true
		}
		ch := c.changed
		s.mu.RUnlock()
		select {
		case <-ctx.Done():
			return dockerWaitStatus{}, false
		case <-ch:
		}
	}
}

// POLLHUP detects a fully closed peer. Docker may legitimately half-close its
// write side immediately after attaching a read-only stdout/stderr client.
func disconnected(peer *net.UnixConn) bool {
	return peerDisconnectError(peer) != nil
}

func peerDisconnectError(peer *net.UnixConn) error {
	raw, err := peer.SyscallConn()
	if err != nil {
		return err
	}
	var cause error
	err = raw.Control(func(fd uintptr) {
		p := []unix.PollFd{{Fd: int32(fd)}}
		_, err := unix.Poll(p, 0)
		if pollReportsDisconnection(p[0].Revents, err) {
			if err != nil {
				cause = fmt.Errorf("poll peer: %w", err)
			} else {
				cause = fmt.Errorf("poll peer revents=%#x", p[0].Revents)
			}
		}
	})
	if err != nil {
		return err
	}
	return cause
}

func pollReportsDisconnection(events int16, err error) bool {
	// Local interruption or temporary allocation failure says nothing about
	// whether this client disconnected. The next observation can retry.
	if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.ENOMEM) {
		return false
	}
	return err != nil || events&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0
}

func (s *dockerEngine) images(w http.ResponseWriter, r *http.Request, path string) error {
	q := r.URL.Query()
	imgMap := func(i *cri.Image) map[string]any {
		return map[string]any{"Id": i.Id, "RepoTags": i.RepoTags, "RepoDigests": i.RepoDigests, "Size": i.Size, "Os": "linux", "Architecture": "arm64"}
	}
	switch {
	case path == "prune" && r.Method == "POST":
		return s.pruneImages(w, r)
	case path == "load" && r.Method == "POST":
		return s.importImages(w, r, s.imageScopeOf(r.Context()))
	case path == "get" && r.Method == "GET":
		return s.exportImages(w, r, q["names"])
	case strings.HasSuffix(path, "/get") && r.Method == "GET":
		return s.exportImages(w, r, []string{strings.TrimSuffix(path, "/get")})
	case path == "json" && r.Method == "GET":
		return s.listDockerImages(w, r, imgMap)
	case strings.HasSuffix(path, "/json") && r.Method == "GET":
		rawRef := strings.TrimSuffix(path, "/json")
		release, err := s.useImages(r.Context(), "inspect "+rawRef)
		if err != nil {
			return err
		}
		defer release()
		scHint := s.imageScopeOf(r.Context())
		// Family-scoped hex ID lookups depend on which containers currently hold
		// an image (familyHeldImages), so skip negative caching for those.
		cacheMiss := !scHint.family() || !possibleImageID.MatchString(rawRef)
		missKey := imageMissKey{scopeKey: scHint.key, viewer: viewerOf(r.Context()), own: scHint.own, raw: rawRef}
		genBefore := s.imageLock.generation()
		if cacheMiss {
			if msg, ok := s.imageMisses.get(genBefore, missKey, time.Now()); ok {
				return fail(http.StatusNotFound, msg)
			}
		}
		ref, sc, err := s.resolveImageRef(r.Context(), rawRef)
		if err != nil {
			var api apiError
			if cacheMiss && errors.As(err, &api) && api.code == http.StatusNotFound && s.imageLock.generation() == genBefore {
				s.imageMisses.put(genBefore, missKey, api.message, time.Now())
			}
			return err
		}
		i, err := s.node.dockerImageStatus(r.Context(), ref, true)
		if err != nil {
			return err
		}
		if i.Image == nil {
			if cacheMiss && s.imageLock.generation() == genBefore {
				s.imageMisses.put(genBefore, missKey, "No such image", time.Now())
			}
			return fail(404, "No such image")
		}
		digests, err := s.node.inspectDockerRepoDigests(r.Context(), i.Image)
		if err != nil {
			return err
		}
		// By name, the digests of what that name targets, as dockerd's
		// containerd image store answers (repoDigestsOfTarget).
		if target, repository, err := s.node.inspectedTarget(r.Context(), ref); err != nil {
			return err
		} else if target != "" {
			own, err := s.node.repoDigestsOfTarget(r.Context(), target, repository)
			if err != nil {
				return err
			}
			if len(own) > 0 {
				digests = own
			}
		}
		view, err := s.viewOneImage(r.Context(), sc, i.Image)
		if err != nil {
			return err
		}
		v := imgMap(view)
		v["RepoDigests"] = sc.viewImageNames(digests, nil)
		if p, ok := imagePlatform(i); ok {
			v["Os"], v["Architecture"] = p.OS, p.Architecture
			if p.Variant != "" {
				v["Variant"] = p.Variant
			}
		}
		var details struct {
			ImageSpec struct {
				Config  json.RawMessage
				Created string
				RootFS  json.RawMessage `json:"rootfs"`
			}
		}
		if json.Unmarshal([]byte(i.Info["info"]), &details) == nil {
			v["Config"] = details.ImageSpec.Config
			if len(details.ImageSpec.Config) > 0 {
				config, err := s.inspectDockerImageConfig(r.Context(), i.GetImage().GetId(), details.ImageSpec.Config)
				if err != nil {
					return err
				}
				v["Config"] = config
			}
			v["Created"] = details.ImageSpec.Created
			var rootFS struct {
				Type    string   `json:"type"`
				DiffIDs []string `json:"diff_ids"`
			}
			if json.Unmarshal(details.ImageSpec.RootFS, &rootFS) == nil && rootFS.Type != "" {
				v["RootFS"] = struct {
					Type   string
					Layers []string `json:",omitempty"`
				}{Type: rootFS.Type, Layers: rootFS.DiffIDs}
			}
		}
		writeJSON(w, 200, v)
		return nil
	case strings.HasSuffix(path, "/history") && r.Method == "GET":
		return s.imageHistory(w, r, strings.TrimSuffix(path, "/history"))
	case strings.HasSuffix(path, "/tag") && r.Method == "POST":
		return s.tagImage(w, r, strings.TrimSuffix(path, "/tag"))
	case strings.HasSuffix(path, "/push") && r.Method == "POST":
		return s.pushImage(w, r, strings.TrimSuffix(path, "/push"))
	case path == "create" && r.Method == "POST":
		ref := q.Get("fromImage")
		tag := q.Get("tag")
		if ref == "" {
			return fail(400, "fromImage is required")
		}
		platform, err := requestedPlatform(q.Get("platform"))
		if err != nil {
			return err
		}
		if tag != "" {
			if strings.HasPrefix(tag, "sha256:") {
				ref += "@" + tag
			} else {
				ref += ":" + tag
			}
		}
		auth, err := registryPullCredentials(w, r, ref)
		if err != nil {
			return err
		}
		if !isNativePlatform(platform) {
			return s.pullEmulatedImage(w, r, ref, *platform, auth)
		}
		if sc := s.imageScopeOf(r.Context()); sc.own {
			if named, err := reference.ParseNormalizedNamed(ref); err == nil {
				if _, digested := named.(reference.Digested); !digested {
					return s.pullFamilyImage(w, r, sc, reference.TagNameOnly(named).(reference.NamedTagged), auth)
				}
			}
		}
		// An explicit Docker pull refreshes a tag. Credentials are scoped to
		// this call. The pull fetches and unpacks under the image lock as a
		// transfer: other jobs' creates, inspects and pulls go on meanwhile,
		// and a drop waits for it without stopping them (image_lock.go).
		release, err := s.transferImages(r.Context(), "pull "+ref)
		if err != nil {
			return err
		}
		releaseImage := sync.OnceFunc(release)
		defer releaseImage()
		// A digest-pinned image is cryptographically immutable: when containerd
		// already holds every verified blob and committed native snapshot and
		// CRI has indexed it, skip the remote registry round-trip (and skip
		// syncfs when already durable). Allowed unconditionally on the trusted
		// host-facing socket, and on job-family sockets only for anonymous
		// pulls of a digest previously proven publicly pullable (auth == nil).
		if cacheOriginOf(r.Context()).hostFacing || (auth == nil && s.node.isAnonymousDigestImage(r.Context(), ref)) {
			if localReady, localDurable := s.node.localDigestImageReady(r.Context(), ref, imageSync.DurableBefore()); localReady {
				if err := s.node.rememberPulledTag(r.Context(), ref); err != nil {
					log.Printf("pull %s: remember its tag: %v", ref, err)
				}
				s.notePulledImage(r.Context(), ref)
				releaseImage()
				imagePullsLocalDigestHits.Add(1)
				if !localDurable {
					if err := imageSync.Sync(); err != nil {
						return err
					}
				} else {
					imageSyncsSkipped.Add(1)
				}
				s.imageEvent(ref, "pull", viewerOf(r.Context()))
				writeJSON(w, 200, map[string]string{"status": "Downloaded " + ref})
				return nil
			}
		}
		started := time.Now()
		pulled, err := s.node.images.PullImage(r.Context(), &cri.PullImageRequest{Image: &cri.ImageSpec{Image: ref}, Auth: auth})
		if err != nil {
			return pullPlatformError(ref, err)
		}
		// As the transfer service's pulls are (pullPlatform): what came in,
		// and how long it took.
		log.Printf("pulled %s in %s", ref, time.Since(started).Round(time.Millisecond))
		// A tag the reference named with its digest is kept beside it
		// (pulledTagLabel), and anonymous digest pulls are marked publicly
		// reusable (pulledAnonymousLabel); without them the image is still
		// whole and usable.
		if err := s.node.rememberPulledMetadata(r.Context(), ref, auth == nil); err != nil {
			log.Printf("pull %s: remember its metadata: %v", ref, err)
		}
		alreadyDurable := s.node.pulledImageAlreadyDurable(r.Context(), ref, pulled.GetImageRef(), imageSync.DurableBefore())
		s.imageUses.note(pulled.GetImageRef())
		releaseImage()
		// The unpacked files are on the disk before the pull answers
		// (image_durability_linux.go). Release the image lock before the
		// multi-second syncfs so that drops do not wait for it. When every
		// content blob and unpacked snapshot already predates the last sync,
		// PullImage wrote no new files on ext4 so we safely skip syncfs.
		if !alreadyDurable {
			if err := imageSync.Sync(); err != nil {
				return err
			}
		} else {
			imageSyncsSkipped.Add(1)
		}
		s.imageEvent(ref, "pull", viewerOf(r.Context()))
		writeJSON(w, 200, map[string]string{"status": "Downloaded " + ref})
		return nil
	case r.Method == "DELETE":
		return s.deleteImage(w, r, path)
	default:
		return fail(501, "unsupported image operation")
	}
}

const (
	// imageMissCache is immediately invalidated whenever imageLock.generation()
	// advances (pull, build, tag, load, delete), so keeping negative entries for
	// 60s safely eliminates repeated containerd gRPC round-trips on `docker
	// inspect` 404 probes without serving stale misses after an image appears.
	imageMissCacheTTL = 60 * time.Second
	maxImageMissCache = 2048
)

type imageMissKey struct {
	scopeKey string
	viewer   string
	own      bool
	raw      string
}

type imageMissEntry struct {
	msg string
	at  time.Time
}

type imageMissTable struct {
	gen     uint64
	count   atomic.Int32
	entries sync.Map // imageMissKey -> *imageMissEntry
}

// imageMissCache memoizes short-lived GET /images/{id}/json 404 misses (such as
// `docker inspect <container-or-network>` probing /images before /networks and
// /volumes), invalidated immediately whenever imageLock.generation() advances.
// Reads and writes use atomic table swaps + sync.Map with no mutex.
type imageMissCache struct {
	table atomic.Pointer[imageMissTable]
}

func (c *imageMissCache) get(gen uint64, key imageMissKey, now time.Time) (string, bool) {
	t := c.table.Load()
	if t == nil || t.gen != gen {
		return "", false
	}
	raw, ok := t.entries.Load(key)
	if !ok {
		return "", false
	}
	e := raw.(*imageMissEntry)
	if now.Sub(e.at) >= imageMissCacheTTL {
		t.entries.CompareAndDelete(key, raw)
		return "", false
	}
	return e.msg, true
}

func (c *imageMissCache) put(gen uint64, key imageMissKey, msg string, now time.Time) {
	var t *imageMissTable
	for {
		cur := c.table.Load()
		if cur != nil && cur.gen == gen && cur.count.Load() < maxImageMissCache {
			t = cur
			break
		}
		next := &imageMissTable{gen: gen}
		if c.table.CompareAndSwap(cur, next) {
			t = next
			break
		}
	}
	entry := &imageMissEntry{msg: msg, at: now}
	if _, existed := t.entries.Swap(key, entry); !existed {
		t.count.Add(1)
	}
}
