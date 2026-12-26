package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/trace"

	containers "github.com/containerd/containerd/api/services/containers/v1"
	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const dockerSocket = "/var/lib/micropod/docker.sock"
const engineGate = "/run/micropod-oci/engine.lock"
const dockerAPI = "1.47"

type dockerRecord struct {
	NetworkID, NetworkIP                         string
	SecondaryNetworks                            []dockerSecondaryEndpoint `json:",omitempty"`
	BridgeGeneration                             *dockerBridgeGeneration   `json:",omitempty"`
	OOMKilled                                    bool
	CPUGrouped                                   bool `json:",omitempty"`
	ID, Name, ImageID, Phase, RuntimeID, Failure string
	Created, Started, Finished                   time.Time
	Exit                                         int32
	Exits                                        uint64
	LogOffset                                    int64              `json:",omitempty"`
	LogError                                     string             `json:",omitempty"`
	Health                                       *dockerHealthState `json:",omitempty"`
	Config                                       dockerConfig
	RootFS                                       *dockerRootFS        `json:",omitempty"`
	RootFSBinding                                *dockerRootFSBinding `json:",omitempty"`
	// Cache is the attach decision made once at create and replayed on every
	// start; CacheSkipped lists tools the latest start had to leave out.
	Cache        *cachePlan        `json:",omitempty"`
	CacheSkipped map[string]string `json:",omitempty"`
	// CacheAccess lists tools the latest start reached through a
	// copy-on-write view or read-only (accessCopyOnWrite, accessReadOnly):
	// an untrusted or read-only plan, or an exclusive kind another container
	// writes.
	CacheAccess map[string]string `json:",omitempty"`
	// CacheGoView is the latest start's Go build-cache view: its lowers (the
	// sealed store's generations, the project's store), or why it has no
	// sealed lower, and, once the container exited, what its upper held and
	// what the sealed store's harvest made of it (caches_sealed_view_linux.go).
	CacheGoView *goViewState `json:",omitempty"`
	// CacheProxy lists the dependency proxies the latest start left out
	// although the create injected them, because they did not answer then
	// (tool kind -> proxySkipUnreachable; cachePlan.unreachableProxies).
	CacheProxy map[string]string `json:",omitempty"`
	// RunAs is a --user containing names, resolved against the image at create.
	RunAs *runAsUser `json:",omitempty"`
	// EngineSocket: the host granted this trusted container the machine's
	// Docker API at create (engineSocketGrant); every start serves it a
	// socket of its own at its docker.sock bind (openEngineSocket).
	EngineSocket bool `json:",omitempty"`
	// ImageEnv is the image's own environment at create: what inspect shows
	// under the container's (Docker reports the two merged, and a client
	// such as a GitHub Actions runner reads the container's PATH there).
	ImageEnv []string `json:",omitempty"`
	// CreatedBy is the container whose delegated socket created this one
	// ("" for the host's): its family on that socket (docker_delegated_linux.go).
	CreatedBy string `json:",omitempty"`
	// VolumesFilled: copyUpVolumes has filled this container's new anonymous
	// volumes from its image, and never does again, as dockerd fills them
	// once, at the create: a volume the container itself emptied stays
	// empty at its next start.
	VolumesFilled bool `json:",omitempty"`
	// BindRoots maps each bind target of a container made through a
	// delegated socket to its creator's bind source it lies in; every open
	// of the bind resolves below that root (openMountWithin).
	BindRoots map[string]string `json:",omitempty"`
	// ExtraBindRoots maps each bind target backed by an extra Virtio-FS share
	// to the authorized confinement root (share root or grant subpath) decided
	// at create (volumes_policy_linux.go).
	ExtraBindRoots map[string]string `json:",omitempty"`
	// GrantedVolumes lists the volume grant IDs (or share defaults) applied to
	// this container at create.
	GrantedVolumes []string `json:",omitempty"`
	// ImagePlatform is the image's platform ("linux/amd64" for an emulated
	// container); "" for a record an older engine wrote, which is linux/arm64.
	ImagePlatform string `json:",omitempty"`
	// RestartCount is how many times the restart policy has started c again
	// (docker_restart_linux.go).
	RestartCount int `json:",omitempty"`
	// Interrupted: the machine's stop interrupted c. It ended c's run (an
	// exit the engine saw once the stop began, or found unrecorded at the
	// next start), or a restart c's policy had pending. The next engine start
	// starts c again if its policy says so (restartInterrupted); a start, a
	// stop or kill asked for, or that start's decision not to, clears it.
	// Engines before this field recorded such exits as c's own.
	Interrupted bool `json:",omitempty"`
	// StandIn is what the engine serves this container as, in place of the
	// privileged one its create asked for (standInBuildkitd, standInBinfmt;
	// docker_standin_linux.go); "" for an ordinary container.
	StandIn string `json:",omitempty"`
	// PressureKill is why the engine killed the latest start: it thrashed at
	// its memory limit (docker_memory_pressure_linux.go). Inspect reports it
	// as State.Error, with OOMKilled.
	PressureKill string `json:",omitempty"`
}
type dockerContainer struct {
	outputBytes int64
	IP          string
	primaryMAC  string
	// pod is the running start's pod sandbox ("" when not running): whose
	// network namespace its family's published ports listen in
	// (publishFamilyPorts).
	pod string
	// familyPorts: the running start published its ports as its job's
	// (portsOnOwnerLoopback), and gatewayPorts are the ones of them it
	// holds at the default network's gateway, which another job's fixed
	// port then is not (familyPortWarnings).
	familyPorts  bool
	gatewayPorts []uint16
	// lateRelays are relays of the running start's family ports that it
	// did not open itself: at the gateway of a network its family created
	// after it published them (relayFamilyPortsAt). familyRelaysOpen is
	// true from that start's publish until its retirement, which closes
	// them (closeLateRelays).
	lateRelays       []lateRelay
	familyRelaysOpen bool
	Ports            portMap
	dockerRecord
	changed            chan struct{}
	lifecycle          chan struct{}
	saveMu             sync.Mutex
	bridgeOps          sync.Mutex
	bridge             *dockerRunningBridge
	archive            *dockerLiveArchive
	console            *dockerPID1
	healthMonitor      *dockerHealthMonitor
	killEventDone      chan struct{}
	exitReceipt        *dockerExitReceipt
	foregroundReaders  int
	readersDone        chan struct{}
	generationLogError string
	removed            bool
	// startFailures counts the starts that failed while c was not running
	// (giveBackLocked, failedStart): an attach taken before one ends then.
	startFailures uint64
	// taskEnded: the running start's process has exited and its teardown
	// (CRI container, pod, caches) is under way; RuntimeID and Phase still
	// say running until the exit is recorded. Stats does not ask CRI for the
	// counters of a task it knows has gone (docker_stats_linux.go).
	taskEnded bool
	// binds are the descriptors the running start opened, from before the
	// container runs until it has exited: what a child of its delegated
	// socket is held to by identity (creatorHoldLocked).
	binds *heldBinds
	// reaped closes once what c's delegated socket created is gone, after
	// c's removal (reapFamily); nil for a container that owns no family.
	reaped chan struct{}
	// finalized closes once c's removal is on the disk: its remover ran
	// retireContainerLocked's finalize, which commits the volumes c took.
	// nil until c is removed.
	finalized chan struct{}
	// The restart policy's state (docker_restart_linux.go): a stop asked for
	// (no restart follows the exit it causes), the pending restart and its
	// backoff.
	manualStop     bool
	restartPending *time.Timer
	restartDelay   time.Duration
	// paused: the container's processes are frozen (docker_pause_linux.go).
	paused bool
	// dropVolumes: its removal takes its anonymous volumes (`rm -v`).
	dropVolumes bool
	// forceRemoving: transient flag set by `remove(..., force=true)` before
	// stopping a running container so its exit teardown skips throwaway Go
	// view harvests and durable exited-state saves right before deletion.
	forceRemoving bool
	// restarts: the restarts of an AutoRemove c under way. Its exits keep it
	// meanwhile (removedAtExit), as dockerd's HasBeenManuallyRestarted, and
	// the last one to end removes it unless it runs (endAutoRemoveRestart).
	// A count, as such restarts take no lifecycle lock and may overlap.
	restarts int
}
type dockerEngine struct {
	// anonymous is what the engine knows of the anonymous volumes no
	// container references (docker_anonymous_volumes_linux.go).
	anonymous danglingAnonymous
	// autoRemovedAtRecovery are the AutoRemove containers recover removed,
	// whose anonymous volumes go once every container is back
	// (dropRecoveredAutoRemoveVolumes).
	autoRemovedAtRecovery []*dockerContainer
	// interruptedAtRecovery are the containers the machine's stop
	// interrupted (recoverInterruption), whose restart policy may start them
	// again once the socket is open (restartInterrupted).
	interruptedAtRecovery []*dockerContainer
	// machineStopping: the machine's stop has begun (beginMachineStop), so
	// an exit is the machine's doing and no restart policy starts anything.
	// Guarded by mu.
	machineStopping bool
	lifecycle       trace.Tracer
	buildkitSocket  string
	// sysctls is the kernel settings' baseline privileged containers'
	// changes go back to (docker_privileged_linux.go), recorded before the
	// first one starts.
	sysctls     *privilegedSysctls
	sysctlsOnce sync.Once
	// execSpecCache caches the immutable base OCI Process map (map[string]json.RawMessage)
	// keyed by CRI RuntimeID so repeated `docker exec` and HEALTHCHECK probes skip
	// containerd containers.Get + full OCI spec unmarshaling.
	execSpecCache sync.Map
	// statsCgroupCache caches verified (pid, cgroup) keyed by CRI RuntimeID so
	// repeated `docker stats` ticks skip ContainerStatus(Verbose: true) gRPC calls.
	statsCgroupCache sync.Map
	// builds records the socket each build solved through the Docker
	// socket proxy came from, so a delegated socket reaches only its own
	// (dockerBuildRefs). sessions tracks active BuildKit session UUIDs per
	// caller so a delegated socket cannot hijack or solve against another
	// caller's file/secret/SSH/auth session (dockerBuildSessions).
	builds        dockerBuildRefs
	sessions      dockerBuildSessions
	direct        *directNetwork
	networkMu     sync.Mutex
	namedNetworks map[string]*workerNetwork
	startSlots    chan struct{}
	jobParents    dockerJobParents
	metrics       dockerMetrics
	// janitorLog is the cache janitor's last shortfall logged and when
	// (caches_janitor_linux.go janitorReport).
	janitorLog struct {
		sync.Mutex
		key string
		at  time.Time
	}
	// cacheMeasured is the cache disk's last measured breakdown (what a
	// pass could free, what is pinned), and janitorClock when the janitor
	// runs next and whether a pass runs now (caches_pressure_linux.go).
	cacheMeasured cacheMeasure
	// cacheInspectFlight coalesces concurrent HTTP GET /micropod/caches?stats=1
	// walks into a single traversal and serves a short 3s memoized snapshot so
	// parallel/periodic scrapers never stampede disk I/O.
	cacheInspectFlight struct {
		mu         sync.Mutex
		call       *cacheInspectCall
		cachedSnap cacheInspection
		cachedAt   time.Time
		cachedRoot string
	}
	janitorClock janitorClock
	node         node
	// imageLock guards the engine's image names: uses and transfers share
	// it, a drop holds it alone (image_lock.go).
	imageLock    imageLock
	healthImages dockerImageHealthCache
	// statsSeries: the per-container and machine resource series of GET
	// /micropod/stats/* (stats_sampler_linux.go); nil until serveEngine
	// starts the sampler.
	statsSeries *containerStats
	// imageConfigs remembers each listed image's config creation time and
	// layer chain (docker_image_list_linux.go).
	imageConfigs dockerImageConfigCache
	// imageUses is when each image was last used here
	// (docker_image_use_linux.go).
	imageUses imageUses
	// imageMisses memoizes short-lived GET /images/{id}/json 404 misses,
	// invalidated immediately whenever imageLock.generation() advances.
	imageMisses imageMissCache
	// layerSizes caches immutable unpacked image layer snapshot sizes (sha256:...)
	// across GET /containers/json?size=1 and GET /system/df calls; invalidated
	// whenever imageLock completes a drop.
	layerSizes immutableLayerSizeCache
	// imageBlobDigests caches resolved OCI index/manifest blob digest lists per
	// immutable content-addressed target descriptor across GET /system/df calls.
	imageBlobDigests imageBlobDigestCache
	// rwLayerSizes caches container writable upperdir sizes across
	// GET /containers/json?size=1 and GET /system/df calls for a short TTL
	// validated against upperdir stat(2), with per-key singleflight coalescing.
	rwLayerSizes rwLayerSizeCache
	// buildCacheUsage memoizes GET /system/df?type=build-cache for a short TTL
	// with singleflight coalescing, invalidated on BuildKit solve/prune/restart.
	buildCacheUsage buildCacheUsageCache
	// dfFlight coalesces concurrent GET /system/df polls for identical scope
	// and requested object types into a single pass without introducing stale
	// responses for sequential callers.
	dfFlight dfSingleFlight
	// copyUpCache memoizes immutable empty-directory and absent-path volume
	// copy-up metadata per content-addressed image digest so repeated starts
	// (e.g. Postgres, Redis, anonymous volumes) skip containerd lease/view
	// BoltDB commits and overlayfs mounts.
	copyUpCache copyUpMetaCache
	// verifiedRootFSParents caches committed parent image snapshot chain IDs
	// verified present in containerd's overlayfs snapshotter (dropGen-scoped).
	verifiedRootFSParents rootFSParentCache
	// directRetainedRootFS tracks whether containerd supports attaching an
	// existing durable snapshot directly via io.micropod.cri.snapshot-key
	// (0 = unprobed, 1 = supported, -1 = legacy swap/detach fallback).
	directRetainedRootFS       atomic.Int32
	directRetainedStarts       atomic.Int64
	consoleInlinedStarts       atomic.Int64
	rootfsPrepareCommitsElided atomic.Int64
	// infoStatic caches host/kernel/cgroup/sysinfo facts read once by GET /info.
	infoStaticOnce sync.Once
	infoStatic     struct {
		workspaceHash   string
		cpuSharesOK     bool
		cpuShares       bool
		kernelVersion   string
		memTotalOK      bool
		memTotal        uint64
		securityOptions []string
	}
	// infoImages memoizes CRI ListImages count for GET /info (invalidated on
	// every imageLock transfer/drop and after infoImageCountTTL) with a lock-free
	// atomic snapshot pointer.
	infoImages atomic.Pointer[infoImagesSnapshot]
	workspace  string
	// machineDir guards the machine's own directory inside the workspace
	// (docker_private_linux.go); nil when it is outside or unknown.
	machineDir *privateRoot
	// relayed are the gateway relays' connections, rechecked when a
	// network change can withdraw their admission (recheckRelaysLocked).
	relayed          relayedConns
	events           dockerEventLog
	mu               sync.RWMutex
	containers       map[string]*dockerContainer
	containersByName map[string]*dockerContainer
	creating         map[string]*dockerContainer
	execs            map[string]*dockerExec
	execTable        execRecords
	execPipeDir      string
	cachePolicy      policyLoader
	volumesPolicy    volumesPolicyLoader
	imageFacts       factsLoader
	// depProxyPrunedOnce / depProxyPrunedBytes skip full caches/proxy directory
	// walks on non-pressure janitor passes when nothing was fetched since last check.
	depProxyPrunedOnce  atomic.Bool
	depProxyPrunedBytes atomic.Uint64
	// capacity: the kernel's figures and the start latencies GET
	// /micropod/capacity answers from (docker_capacity_linux.go).
	capacity capacityState
	// memoryPressure: the running containers the memory-pressure rule
	// follows (docker_memory_pressure_linux.go).
	memoryPressure memoryPressureWatch
	// networkCleanupWG tracks background RCU netlink.LinkDel + dir removals
	// launched by removeNetwork so orderly engine shutdown drains them cleanly.
	networkCleanupWG   sync.WaitGroup
	syncNetworkCleanup bool
}

type dockerCPUGroup struct {
	network, name string
}

func (c *dockerContainer) cpuGroup() dockerCPUGroup {
	return c.Config.cpuGroup(c.NetworkID)
}

// Call with s.mu held, or during recovery before the API opens. The persisted
// catalog is the reservation, including stopped containers that can restart.
func (s *dockerEngine) cpuGroups() map[dockerCPUGroup][]*dockerContainer {
	groups := make(map[dockerCPUGroup][]*dockerContainer)
	for _, c := range s.containers {
		if c.CPUGrouped {
			key := c.cpuGroup()
			groups[key] = append(groups[key], c)
		}
	}
	return groups
}

func leastAssignedCPU(cpus []string, counts map[string]int) string {
	best := cpus[0]
	for _, cpu := range cpus[1:] {
		if counts[cpu] < counts[best] {
			best = cpu
		}
	}
	return best
}

func (s *dockerEngine) chooseGroupCPULocked(group dockerCPUGroup, cpus []string) (string, error) {
	groups := s.cpuGroups()
	if members := groups[group]; len(members) > 0 {
		cpu := members[0].Config.HostConfig.CpusetCpus
		if slices.Contains(cpus, cpu) && !slices.ContainsFunc(members[1:], func(c *dockerContainer) bool {
			return c.Config.HostConfig.CpusetCpus != cpu
		}) {
			return cpu, nil
		}
		return "", fail(409, "CPU group placement changed or is unavailable. Restart the worker to reconcile the group")
	}
	counts := make(map[string]int, len(cpus))
	for _, members := range groups {
		counts[members[0].Config.HostConfig.CpusetCpus]++
	}
	return leastAssignedCPU(cpus, counts), nil
}

func (s *dockerEngine) groupCPULocked(group dockerCPUGroup) (string, error) {
	allowed, err := dockerAllowedCPUSet()
	if err != nil {
		return "", fail(400, err.Error())
	}
	return s.chooseGroupCPULocked(group, dockerPlacementCPUs(&allowed))
}

func recoverCPUGroupAssignments(groups map[dockerCPUGroup][]*dockerContainer, cpus []string) map[*dockerContainer]string {
	assignments := make(map[dockerCPUGroup]string, len(groups))
	counts := make(map[string]int, len(cpus))
	var unplaced []dockerCPUGroup
	for key, members := range groups {
		// A crash during recovery can commit one member before another. Keep an
		// already persisted available CPU, using the lowest if more than one fits.
		for _, cpu := range cpus {
			if slices.ContainsFunc(members, func(c *dockerContainer) bool { return c.Config.HostConfig.CpusetCpus == cpu }) {
				assignments[key] = cpu
				counts[cpu]++
				break
			}
		}
		if assignments[key] == "" {
			unplaced = append(unplaced, key)
		}
	}
	slices.SortFunc(unplaced, func(a, b dockerCPUGroup) int {
		if a.network != b.network {
			return strings.Compare(a.network, b.network)
		}
		return strings.Compare(a.name, b.name)
	})
	for _, key := range unplaced {
		cpu := leastAssignedCPU(cpus, counts)
		assignments[key] = cpu
		counts[cpu]++
	}
	changes := make(map[*dockerContainer]string)
	for key, members := range groups {
		for _, c := range members {
			if cpu := assignments[key]; c.Config.HostConfig.CpusetCpus != cpu {
				changes[c] = cpu
			}
		}
	}
	return changes
}

func (s *dockerEngine) recoverCPUGroupPlacements() error {
	groups := s.cpuGroups()
	if len(groups) == 0 {
		return nil
	}
	// The node has already retired interrupted processes. An offline CPU can
	// now be replaced for the entire group before any member starts again.
	allowed, err := workerCPUAffinity()
	if err != nil {
		return fmt.Errorf("recover Docker CPU group placements: %w", err)
	}
	for c, cpu := range recoverCPUGroupAssignments(groups, dockerPlacementCPUs(&allowed)) {
		c.Config.HostConfig.CpusetCpus = cpu
		if err := c.save(); err != nil {
			return fmt.Errorf("save recovered Docker CPU group placement: %w", err)
		}
	}
	return nil
}

var dockerStateRoot = engineRoot

func engineID() string                 { var id [32]byte; rand.Read(id[:]); return hex.EncodeToString(id[:]) }
func (c *dockerContainer) dir() string { return filepath.Join(dockerStateRoot, "containers", c.ID) }

// stateError is inspect's State.Error: why the runtime failed c, else why the
// engine killed it.
func (c *dockerContainer) stateError() string {
	if c.Failure != "" {
		return c.Failure
	}
	return c.PressureKill
}
func (c *dockerContainer) signal() {
	c.completeExitReceipt()
	close(c.changed)
	c.changed = make(chan struct{})
}
func (c *dockerContainer) busy() bool { return c.Phase == "starting" || c.Phase == "running" }

// stopped reports whether c neither runs nor is about to: not starting or
// running, and no restart of its policy pending. dockerd counts a container
// it is restarting as running: `ps` lists it, a stop or kill of it cancels
// the restart. Call with s.mu held.
func (c *dockerContainer) stopped() bool { return !c.busy() && c.restartPending == nil }

// removedAtExit reports whether c's exit removes it: an AutoRemove c, unless
// a restart of it is under way.
func (c *dockerContainer) removedAtExit() bool {
	return c.Config.HostConfig.AutoRemove && c.restarts == 0
}

// save makes c's record durable before it returns (only whole, for an
// AutoRemove container: commitIn).
func (c *dockerContainer) save() error {
	return c.dockerRecord.saveIn(c.dir())
}

// saveContainerRecord persists c's current record without holding s.mu,
// serialized with every other record write and directory retirement of c by
// c.saveMu (lock order: lifecycle -> c.saveMu -> s.mu).
func (s *dockerEngine) saveContainerRecord(c *dockerContainer) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	s.mu.Lock()
	if c.removed {
		s.mu.Unlock()
		return nil
	}
	snap, dir := c.dockerRecord.cloneForSave(), c.dir()
	s.mu.Unlock()
	return snap.saveIn(dir)
}

// saveVisible replaces c's record whole without waiting for the disk: a crash
// leaves this record or the one before it, never a torn one. Only for a write
// that a durable save repeats before anything depends on it surviving a
// crash, or that recovery does not need; each caller says which.
func (c *dockerContainer) saveVisible() error {
	_, err := writeRecord(c.dockerRecord, c.dir(), false)
	return err
}

// cloneForSave returns a copy of r whose mutable pointer, slice, and map
// fields are detached from live in-memory state so json.Marshal and disk I/O
// can run without holding s.mu.
func (r dockerRecord) cloneForSave() dockerRecord {
	if len(r.SecondaryNetworks) > 0 {
		r.SecondaryNetworks = slices.Clone(r.SecondaryNetworks)
		for i := range r.SecondaryNetworks {
			r.SecondaryNetworks[i].Aliases = slices.Clone(r.SecondaryNetworks[i].Aliases)
		}
	}
	if r.BridgeGeneration != nil {
		b := *r.BridgeGeneration
		r.BridgeGeneration = &b
	}
	if r.Health != nil {
		h := r.Health.snapshot()
		r.Health = &h
	}
	if r.Config.HostConfig.PidsLimit != nil {
		p := *r.Config.HostConfig.PidsLimit
		r.Config.HostConfig.PidsLimit = &p
	}
	if r.RootFS != nil {
		root := *r.RootFS
		r.RootFS = &root
	}
	if r.RootFSBinding != nil {
		b := *r.RootFSBinding
		r.RootFSBinding = &b
	}
	if r.Cache != nil {
		p := *r.Cache
		p.Stores = slices.Clone(p.Stores)
		r.Cache = &p
	}
	if r.CacheSkipped != nil {
		r.CacheSkipped = maps.Clone(r.CacheSkipped)
	}
	if r.CacheAccess != nil {
		r.CacheAccess = maps.Clone(r.CacheAccess)
	}
	if r.CacheGoView != nil {
		v := *r.CacheGoView
		v.Lowers = slices.Clone(v.Lowers)
		r.CacheGoView = &v
	}
	if r.CacheProxy != nil {
		r.CacheProxy = maps.Clone(r.CacheProxy)
	}
	return r
}

func (r dockerRecord) saveStartIntentIn(directory string) error {
	if r.usesPreparedRootFS() {
		_, err := writeRecord(r, directory, false)
		return err
	}
	return r.saveIn(directory)
}

// saveStartIntent saves a start's record (Phase starting). The intent must be
// durable before the process can run, so that recovery never reports an
// earlier exit for an interrupted run. A retained rootfs puts it on the disk
// with its attachment record (bindDockerRootFS), durably and before CRI starts
// the task, so until then this record need only be whole: losing it in a
// crash loses a start nobody was told about. Any other container saves it as
// save does (an AutoRemove one is never durable: recovery removes it).
func (c *dockerContainer) saveStartIntent() error {
	return c.dockerRecord.saveStartIntentIn(c.dir())
}

func (r dockerRecord) saveIn(directory string) error {
	_, err := r.commitIn(directory)
	return err
}

func (r dockerRecord) commitIn(directory string) (bool, error) {
	// Ephemeral AutoRemove containers are deleted on exit and cleaned up on
	// crash recovery: their record must be whole, never durable.
	return writeRecord(r, directory, !r.Config.HostConfig.AutoRemove)
}

// writeRecord is dockerRecord.writeIn; a variable only so tests can see which
// saves are durable.
var writeRecord = dockerRecord.writeIn

// writeIn replaces directory/state with r. The new record's data is on the
// disk before the rename (writeOut), so a crash leaves the old record or the
// new one, whole. durable then syncs the directory, so the new one survives a
// crash: on the journaled OS disk that is the save's only journal commit.
func (r dockerRecord) writeIn(directory string, durable bool) (bool, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return false, err
	}
	path := filepath.Join(directory, "state")
	f, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return false, err
	}
	_, err = f.Write(b)
	if err == nil {
		err = writeOut(f)
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return false, err
	}
	if err = os.Rename(path+".tmp", path); err != nil {
		return false, err
	}
	if !durable {
		recordWrites.Add(1)
		return true, nil
	}
	recordCommits.Add(1)
	return true, syncRecordDir(directory)
}

// syncRecordDir is syncDir for the records' directories; a variable only so
// tests can see when a record becomes durable.
var syncRecordDir = syncDir

func (s *dockerEngine) recover(ctx context.Context) error {
	lease, err := engineRecoveryLease()
	if err != nil {
		return err
	}
	defer lease.Close()
	retired := filepath.Join(engineRoot, "retired")
	old, err := os.ReadDir(retired)
	if err != nil {
		return err
	}
	for _, e := range old {
		if !e.IsDir() || !fullContainerID.MatchString(e.Name()) {
			continue
		}
		path := filepath.Join(retired, e.Name())
		c, err := loadDockerRecord(retired, e.Name())
		if errors.Is(err, os.ErrNotExist) {
			err = os.RemoveAll(path)
		} else if err == nil {
			err = s.reclaimDockerRootFS(ctx, c, path)
		}
		if err != nil {
			return err
		}
	}
	dir := filepath.Join(engineRoot, "containers")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !fullContainerID.MatchString(e.Name()) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		c, err := loadDockerRecord(dir, e.Name())
		if errors.Is(err, os.ErrNotExist) {
			if err := os.RemoveAll(p); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := s.node.recoverDockerRootFSBinding(ctx, c); err != nil {
			return fmt.Errorf("recover Docker container %s: %w", c.ID, err)
		}
		if err := c.recoverDockerNetworkPod(ctx, p, s.node.removeOwnedPod); err != nil {
			return fmt.Errorf("recover named network sandbox for %s: %w", c.ID, err)
		}
		if c.Phase == "removing" || (c.Config.HostConfig.AutoRemove && c.Phase != "created") {
			if c.RootFS != nil {
				if c.Phase == "removing" {
					return errors.New("retired rootfs record remains in the active Docker catalog")
				}
				if err := s.reclaimDockerRootFS(ctx, c, p); err != nil {
					return err
				}
			} else if err := os.RemoveAll(p); err != nil {
				return err
			}
			if c.Phase != "removing" {
				// Its anonymous volumes go too, once every container is
				// back (dropRecoveredAutoRemoveVolumes), as dockerd's
				// restore removes an AutoRemove container with its volumes.
				// A removal a crash interrupted keeps them: whether it
				// asked for them is not known.
				s.autoRemovedAtRecovery = append(s.autoRemovedAtRecovery, c)
			}
			continue
		}
		// The node reconciles all owned pods before this socket opens. The exit
		// of an interrupted process is unknown and must never become success:
		// it is exited with 255, and its restart policy may start it again
		// once the socket is open (restartInterrupted).
		if s.recoverInterruption(c, time.Now().UTC()) {
			if err := c.save(); err != nil {
				return err
			}
		}
		if err := c.recoverDockerOutput(p); err != nil {
			return fmt.Errorf("recover Docker log for %s: %w", c.ID, err)
		}
		if err := removeDockerRuntimeLog(p); err != nil {
			return fmt.Errorf("remove retired CRI log for %s: %w", c.ID, err)
		}
		s.containers[c.ID] = c
		s.indexContainerNameLocked(c)
	}
	if err := s.verifyDockerNetworkReservations(); err != nil {
		return err
	}
	return s.recoverCPUGroupPlacements()
}
func serveEngine(ctx context.Context, n node) error {
	// Everything up to the open socket is bounded (startup_watchdog.go).
	watch := armStartupWatchdog(startupBudget, os.Exit)
	defer watch.disarm()
	// start.sh runs everything under umask 077. Directories the engine creates
	// (named volumes, cache scopes) set their modes explicitly as well.
	unix.Umask(022)
	if privateRootless() && !inAllocationUserNS() {
		return errors.New("private engine requires the allocation user namespace")
	}
	dockerSocket := clientSocket(dockerSocket, "docker.sock")
	for _, d := range []string{filepath.Join(engineRoot, "containers"), filepath.Join(engineRoot, "volumes"), filepath.Join(engineRoot, "volume-meta"), filepath.Join(engineRoot, "retired"), filepath.Dir(engineGate)} {
		if err := os.MkdirAll(d, 0700); err != nil {
			return err
		}
	}
	owner, err := os.OpenFile(filepath.Join(filepath.Dir(engineGate), "docker.owner"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer owner.Close()
	if err := syscall.Flock(int(owner.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("Docker API already has an owner")
	}
	if kernelPublishedPorts() && os.Getenv("MICROPOD_CI_PUBLISH_IPV4") != "" && os.Getenv("MICROPOD_CI_PORT_THROUGHPUT") == "1" {
		if err := pacePublishedLink(); err != nil {
			log.Printf("published interface fair queuing: %v", err)
		}
	}
	if kernelPublishedPorts() {
		// The exclusive API owner recovers interrupted jobs below. Discard their
		// mappings before either a pod address or a guest port can be reused.
		if out, err := exec.CommandContext(ctx, "iptables", "-w", "5", "-t", "nat", "-F", "MP-PUB-IN").CombinedOutput(); err != nil {
			return fmt.Errorf("recover published ports: %w: %.512s", err, out)
		}
		if _, err := netlink.ConntrackTableList(netlink.ConntrackTable, netlink.FAMILY_V4); err != nil && !errors.Is(err, netlink.ErrDumpInterrupted) {
			log.Printf("published flows unavailable, using guest TCP relay: %v", err)
			if err := os.Unsetenv("MICROPOD_PUBLISH_IPV4"); err != nil {
				return err
			}
		}
	}
	g, err := os.OpenFile(engineGate, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	g.Close()
	logWatcher, watchErr := newCRILogWatcher()
	if watchErr != nil {
		log.Printf("CRI log notifications unavailable: %v", watchErr)
	} else {
		defer logWatcher.close()
		n.watchLog = logWatcher.watch
	}
	s := &dockerEngine{node: n, workspace: os.Getenv("MICROPOD_ENGINE_WORKSPACE"), containers: make(map[string]*dockerContainer), execs: make(map[string]*dockerExec)}
	tp := lifecycleProvider(ctx, &s.metrics.api)
	defer closeLifecycleProvider(tp)
	s.lifecycle = tp.Tracer("micropod.lifecycle")
	s.metrics.started.Store(time.Now().Unix())
	if !privateRootless() {
		s.machineDir = engineMachineDir()
		s.volumesPolicy.initExtraShares(s.workspace)
	}
	if !privateRootless() && os.Getenv("MICROPOD_CI_PUBLISHED_PATH") == "macvlan" {
		s.direct, err = newDirectNetwork(ctx)
		if err != nil {
			return fmt.Errorf("initialize direct published ports: %w", err)
		}
	}
	if raw := os.Getenv("MICROPOD_CI_MAX_STARTING"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 0 || limit > 32 {
			return errors.New("invalid native container start limit")
		}
		if limit > 0 {
			s.startSlots = make(chan struct{}, limit)
		}
	}
	s.namedNetworks = make(map[string]*workerNetwork)
	if !privateRootless() {
		if err := guardHostOutput(ctx); err != nil {
			return fmt.Errorf("refuse the machine's own connections into container networks: %w", err)
		}
		if _, err := prepareDockerBridgeResolver(); err != nil {
			return fmt.Errorf("prepare the native bridge resolver: %w", err)
		}
	}
	if !privateRootless() {
		// Before the socket opens and before buildkitd can start: BuildKit
		// lists the platforms it builds by running a test binary of each,
		// once (emulation_linux.go). Needs no containerd.
		watch.enter("setting up linux/amd64 emulation")
		setupAmd64Emulation(ctx)
	}
	// start.sh starts the engine beside containerd: what is above needs no
	// containerd, and overlaps its start. Recovery does need it, and the
	// socket opens only after recovery, so a _ping is never answered by an
	// engine that cannot serve yet.
	watch.enter("waiting for containerd's CRI")
	if err := awaitRuntime(ctx, systemClock{}, runtimeWaitInterval, runtimeWaitBudget, n.runtimeReady); err != nil {
		return err
	}
	// Before anything can use an image: after an unclean stop, what may not
	// have reached the disk goes (image_durability_linux.go).
	var repull []string
	buildkitOK := true
	if !privateRootless() {
		watch.enter("checking the image store")
		if repull, buildkitOK, err = n.recoverImageStore(ctx); err != nil {
			return err
		}
	}
	// The scheduler jobs a previous boot left, as `job recover` did before
	// start.sh started the engine.
	watch.enter("recovering interrupted jobs")
	if err := n.recover(ctx); err != nil {
		return fmt.Errorf("recover interrupted jobs: %w", err)
	}
	watch.enter("recovering networks")
	if err := s.recoverNetworks(ctx); err != nil {
		return err
	}
	watch.enter("recovering containers")
	if err := s.recover(ctx); err != nil {
		return err
	}
	watch.enter("sweeping what the previous engine left")
	// Recovery has retired the previous owner's tasks. Their transient FIFO
	// names can be reclaimed while this engine still owns the worker lock.
	s.execPipeDir = filepath.Join(filepath.Dir(engineGate), "exec")
	if err := os.RemoveAll(s.execPipeDir); err != nil {
		return err
	}
	if err := os.Mkdir(s.execPipeDir, 0700); err != nil {
		return err
	}
	// Before any volume is removed, so the sweep deletes only what an
	// earlier engine left.
	sweepVolumeTrash()
	s.dropRecoveredAutoRemoveVolumes()
	if !privateRootless() {
		// Before the socket opens, so a job of the same project finds the
		// names free; for orphanReapWait at most, within startupBudget.
		s.reapOrphanFamilies(ctx)
	}
	if !privateRootless() {
		// Before the socket opens, so no probe of this engine can be swept
		// and no container of this engine holds a cache unit yet (a unit a
		// scheduler job still holds is left alone).
		sweepProbes(ctx, n.probeKeys, unmountProbe)
		sweepCacheViews()
		if cacheDiskUnavailable() == "" {
			// A seed or a trusted writer's view a crash left; the sealed
			// store's own recovery (caches_sealed_linux.go). The seed pods
			// themselves went with the jobs' recovery (n.recover).
			sweepWriterViews()
			if restored, removed := sweepLiveTrimQuarantine(); restored+removed > 0 {
				log.Printf("cache live trim: start-up put back %d entries an interrupted trim left in quarantine (%d could not go back and were removed)", restored, removed)
			}
			if removed := sweepSealedStore(); len(removed) > 0 {
				log.Printf("sealed gobuild: start-up removed %s", strings.Join(removed, ", "))
			}
		}
		os.RemoveAll(filepath.Join(engineRoot, "sealed-harvest"))
		// The crash fence's recovery completes before the janitor exists:
		// it discards what an unclean stop left marked, then empties .trash
		// (earlier boots' and its own) in the background. Recovery and every
		// janitor or prune pass also hold the cache maintenance lock
		// (caches_manage_linux.go), so they never overlap in any process.
		// Guest init mounted the cache disk before it started the engine, so
		// recovery reads the marks and the clean-stop record on the disk that
		// holds the stores; without that disk it and the janitor do nothing.
		if why := cacheDiskUnavailable(); why != "" {
			log.Printf("shared caches are off this boot: %s", why)
		}
		watch.enter("recovering the shared caches (dirty marks)")
		discardDirtyCaches()
		go cacheDirty.run(ctx)
		go s.runCacheJanitor(ctx)
		if cacheDiskUnavailable() == "" {
			pol := s.cachePolicy.get()
			goUp := firstProxyURL(pol.GoProxy)
			if strings.Contains(goUp, "127.0.0.1:7677") || strings.Contains(goUp, "10.42.0.2:7677") {
				goUp = ""
			}
			npmUp := pol.NpmRegistry
			if strings.Contains(npmUp, "127.0.0.1:7677") || strings.Contains(npmUp, "10.42.0.2:7677") {
				npmUp = ""
			}
			dp := newDepProxyServer(cacheRoot, goUp, npmUp, "")
			dp.policy = s.cachePolicy.get
			if err := dp.start(ctx); err != nil {
				log.Printf("depproxy start: %v", err)
			} else {
				builtinDepproxy = dp
			}
		}
		sealedSeed = newSealedSeeder(s)
		go sealedSeed.run(ctx)
	}
	raiseFileLimit()
	s.capacity.proc = "/proc"
	go s.capacity.run(ctx.Done())
	// What the engine keeps of families' pulls yields to a short OS disk
	// (docker_image_retain_linux.go), in the background: a collection must
	// not hold up the socket.
	if !privateRootless() {
		go s.node.runPulledPressure(ctx)
		go s.runOSDiskPressureGC(ctx)
	}
	// Anonymous volumes nothing references go after a grace period
	// (docker_anonymous_volumes_linux.go): a rig runs no volume prune.
	go s.runAnonymousVolumeSweep(ctx)
	// Per-container and machine resource series (stats_sampler_linux.go):
	// it reads the engine's table and the cgroups, never a start or stop.
	s.statsSeries = newContainerStats(s)
	go s.statsSeries.run(ctx)
	// After the sampler is set: the rule reads s.statsSeries to tell
	// whether to read memory.events for the sampler.
	go s.runMemoryPressure(ctx)
	if st, err := os.Lstat(dockerSocket); err == nil && st.Mode()&os.ModeSocket == 0 {
		return errors.New("Docker API path is occupied")
	}
	if err := os.Remove(dockerSocket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l, err := net.Listen("unix", dockerSocket)
	if err != nil {
		return err
	}
	defer l.Close()
	if err := os.Chmod(dockerSocket, 0600); err != nil {
		return err
	}
	watch.enter("starting the BuildKit socket")
	// A BuildKit that still holds cache records recovery could not have it
	// prune would build on files that may never have reached the disk.
	if buildkitOK {
		s.buildkitSocket, err = serveBuildKit(ctx)
		if err != nil {
			return err
		}
	}
	watch.disarm()
	if len(repull) > 0 {
		go n.repullPinnedImages(ctx, repull)
	}
	// The containers the machine's stop interrupted start again by their
	// restart policies in the background: the socket's readiness waits for
	// none of them (restartInterrupted).
	interrupted := s.interruptedAtRecovery
	s.interruptedAtRecovery = nil
	go s.restartInterrupted(ctx, interrupted, s.restartAtEngineStart)
	var standbyDone chan struct{}
	if !privateRootless() && standbyPoolTarget > 0 {
		standbyDone = make(chan struct{})
		go func() {
			defer close(standbyDone)
			s.runStandbyPodPool(ctx, standbyPoolTarget)
		}()
	}
	// Every request on this socket is the host's (cacheOrigin): only guest
	// init's vsock bridge reaches it. In the rootless engine the socket is
	// also bound into the job's containers (dockerSocketMount), which have
	// no shared caches at all (planRootless).
	origin := cacheOrigin{hostFacing: true}
	server := &http.Server{Handler: s, BaseContext: func(net.Listener) context.Context { return withCacheOrigin(ctx, origin) },
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	// The engine's SIGTERM (or SIGINT) comes only with the machine's stop:
	// start.sh's exit sends it, before containerd's, when guest init stops
	// start.sh for a poweroff, or when containerd or the OCI service ended
	// and the machine resets. Exits from then on are the machine's.
	go func() {
		<-ctx.Done()
		s.beginMachineStop()
		server.Close()
	}()
	err = server.Serve(l)
	s.beginMachineStop()
	if standbyDone != nil {
		select {
		case <-standbyDone:
		case <-time.After(10 * time.Second):
		}
	}
	netDone := make(chan struct{})
	go func() {
		s.networkCleanupWG.Wait()
		close(netDone)
	}()
	select {
	case <-netDone:
	case <-time.After(5 * time.Second):
	}
	if !privateRootless() {
		// An orderly stop: units no writer holds are synced and unmarked.
		// Containers still running keep theirs marked; guest init's
		// clean-stop record clears them at the next start.
		cacheDirty.shutdown()
		// The image store's record then covers everything this boot
		// committed, whether or not guest init records a clean stop.
		syncImageStoreAtStop()
	}
	return err
}

// cachedEngineLease coalesces concurrent in-process shared-flock leases on
// engineGate so high-concurrency Docker API bursts skip per-request open+flock+close
// syscalls, while still releasing the underlying LOCK_SH immediately when the last
// active request completes so external LOCK_EX drainers work identically.
var cachedEngineLease struct {
	mu   sync.Mutex
	path string
	file *os.File
	refs int
}

type engineLeaseHandle struct {
	mu     *sync.Mutex
	file   *os.File
	closed bool
}

func (h *engineLeaseHandle) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	var toClose *os.File
	if cachedEngineLease.file == h.file {
		cachedEngineLease.refs--
		if cachedEngineLease.refs <= 0 {
			toClose = cachedEngineLease.file
			cachedEngineLease.file = nil
			cachedEngineLease.path = ""
			cachedEngineLease.refs = 0
		}
	} else {
		toClose = h.file
	}
	h.mu.Unlock()
	if toClose != nil {
		return toClose.Close()
	}
	return nil
}

func engineLease() (io.Closer, error) {
	gate := engineGate
	cachedEngineLease.mu.Lock()
	if cachedEngineLease.file != nil && cachedEngineLease.path == gate {
		cachedEngineLease.refs++
		f := cachedEngineLease.file
		cachedEngineLease.mu.Unlock()
		return &engineLeaseHandle{mu: &cachedEngineLease.mu, file: f}, nil
	}
	cachedEngineLease.mu.Unlock()

	f, err := os.Open(gate)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fail(409, "worker is draining")
	}
	cachedEngineLease.mu.Lock()
	if cachedEngineLease.file != nil && cachedEngineLease.path == gate {
		// Another goroutine won the open race; share its descriptor.
		cachedEngineLease.refs++
		shared := cachedEngineLease.file
		cachedEngineLease.mu.Unlock()
		f.Close()
		return &engineLeaseHandle{mu: &cachedEngineLease.mu, file: shared}, nil
	}
	if cachedEngineLease.file == nil {
		cachedEngineLease.file = f
		cachedEngineLease.path = gate
		cachedEngineLease.refs = 1
		cachedEngineLease.mu.Unlock()
		return &engineLeaseHandle{mu: &cachedEngineLease.mu, file: f}, nil
	}
	// engineGate path changed while another path is still leased (tests): return standalone.
	cachedEngineLease.mu.Unlock()
	return f, nil
}

// Recovery can run in a separate job process. Keep both startup and its job
// sweep out of the window between binding intent and CRI cleanup.
func engineRecoveryLease() (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(engineGate), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(engineGate, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("cannot reconcile while the native engine is active: %w", err)
	}
	return f, nil
}

type apiError struct {
	code    int
	message string
}

func (e apiError) Error() string      { return e.message }
func fail(code int, msg string) error { return apiError{code, msg} }
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func (s *dockerEngine) clearCachedRuntimeState(runtimeID string) {
	if runtimeID == "" {
		return
	}
	s.execSpecCache.Delete(runtimeID)
	s.statsCgroupCache.Delete(runtimeID)
}

func (s *dockerEngine) lookup(key string) (*dockerContainer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resolveContainerLocked("", key)
}

// indexContainerNameLocked / unindexContainerNameLocked keep the O(1) name
// lookup table aligned with s.containers while tolerating tests that populate
// s.containers directly (resolveContainerLocked falls back cleanly on miss).
func (s *dockerEngine) indexContainerNameLocked(c *dockerContainer) {
	if c == nil || c.Name == "" {
		return
	}
	if s.containersByName == nil {
		s.containersByName = make(map[string]*dockerContainer, len(s.containers)+4)
	}
	s.containersByName[c.Name] = c
}

func (s *dockerEngine) unindexContainerNameLocked(c *dockerContainer, name string) {
	if s.containersByName == nil || name == "" {
		return
	}
	if s.containersByName[name] == c {
		delete(s.containersByName, name)
	}
}

// resolveContainerLocked is the container key names among those viewer sees
// (seesContainer; all of them for the host's ""), in dockerd's order
// (GetContainer): the full ID, then the name, then an ID prefix of at least
// 4 characters that only one container has. A name wins over any prefix
// match, whichever the map yields first, so ambiguity is decided after the
// loop. On the machine's socket a buildx builder made through a job's socket
// is that job's by its name (builderOfAnotherSocket): it is named by its ID.
// Caller holds s.mu (read or write).
func (s *dockerEngine) resolveContainerLocked(viewer, key string) (*dockerContainer, error) {
	if c := s.containers[key]; c != nil && seesContainer(viewer, c) {
		return c, nil
	}
	if c := s.containersByName[key]; c != nil && c.Name == key && s.containers[c.ID] == c && seesContainer(viewer, c) && (viewer != "" || c.StandIn != standInBuildkitd || c.CreatedBy == "") {
		return c, nil
	}
	var prefixed *dockerContainer
	ambiguous := false
	for _, c := range s.containers {
		if !seesContainer(viewer, c) {
			continue
		}
		if c.Name == key && (viewer != "" || c.StandIn != standInBuildkitd || c.CreatedBy == "") {
			return c, nil
		}
		if len(key) >= 4 && strings.HasPrefix(c.ID, key) {
			ambiguous = ambiguous || prefixed != nil
			prefixed = c
		}
	}
	switch {
	case ambiguous:
		return nil, fail(409, "ambiguous container ID")
	case prefixed == nil:
		return nil, fail(404, "no such container: "+key)
	}
	return prefixed, nil
}
func (s *dockerEngine) create(ctx context.Context, spec dockerConfig, name string) (*dockerContainer, error) {
	return s.createFor(ctx, spec, name, nil)
}

// dockerImageCreateExtras holds only image defaults. Request ports, mount
// exclusions, volume names and the container's environment stay per create.
type dockerImageCreateExtras struct {
	infoHash [sha256.Size]byte
	ports    []string
	volumes  []string
}

// imageConfigForCreate runs after scoped resolution and a fresh CRI lookup.
// Match both the full config ID and the current verbose response: a missing,
// malformed or changed response must never inherit an earlier create's data.
// Return true to publish a new config after the platform check.
func (s *dockerEngine) imageConfigForCreate(img *cri.ImageStatusResponse) (dockerImageConfig, bool) {
	info := img.GetInfo()["info"]
	if info == "" {
		return dockerImageConfig{}, false
	}
	data := []byte(info)
	id := img.GetImage().GetId()
	var hash [sha256.Size]byte
	if fullDockerImageID(id) {
		hash = sha256.Sum256(data)
		if raw, ok := s.imageConfigs.configs.Load(id); ok {
			c := raw.(dockerImageConfig)
			if c.create != nil && c.create.infoHash == hash {
				return c, false
			}
		}
	}
	var details dockerImageConfigSpec
	if json.Unmarshal(data, &details) != nil || details.ImageSpec == nil {
		// A malformed unrelated field must not bypass platform checks.
		p, _ := imagePlatform(img)
		return dockerImageConfig{platform: p}, false
	}
	c := details.config()
	if cfg := details.ImageSpec.Config; cfg != nil {
		extra := &dockerImageCreateExtras{infoHash: hash}
		if len(cfg.ExposedPorts) > 0 {
			extra.ports = make([]string, 0, len(cfg.ExposedPorts))
			for key := range cfg.ExposedPorts {
				if port, valid := parseDockerSummaryPort(key); valid {
					extra.ports = append(extra.ports, port.key())
				}
			}
		}
		if len(cfg.Volumes) > 0 {
			extra.volumes = make([]string, 0, len(cfg.Volumes))
			for p := range cfg.Volumes {
				if path.IsAbs(p) {
					extra.volumes = append(extra.volumes, path.Clean(p))
				}
			}
			slices.Sort(extra.volumes)
		}
		c.create = extra
	}
	return c, true
}

// createFor creates a container from the image ref means for platform (nil:
// the request names none).
func (s *dockerEngine) createFor(ctx context.Context, spec dockerConfig, name string, platform *ocispec.Platform) (*dockerContainer, error) {
	if name != "" && !dockerName.MatchString(name) {
		return nil, fail(400, "invalid container name")
	}
	s.capacity.creating.Add(1)
	defer s.capacity.creating.Add(-1)
	spec.Labels = stampFamily(ctx, spec.Labels)
	if len(spec.HostConfig.VolumesFrom) > 0 {
		if err := s.resolveVolumesFrom(ctx, &spec); err != nil {
			return nil, err
		}
	}
	spec.HostConfig.applyDefaultLimits(s.cachePolicy.get())
	// Held until the container that names its image is the engine's: rmi
	// and a family's reap then see that it holds the image.
	releaseImage, err := s.useImages(ctx, "create "+spec.Image)
	if err != nil {
		return nil, err
	}
	defer releaseImage()
	imageCtx, imageSpan := lifecycleStep(ctx, "image.resolve")
	img, err := s.createImage(imageCtx, spec.Image, platform)
	endStep(imageSpan, err)
	if err != nil {
		return nil, err
	}
	if img.GetImage().GetId() == "" {
		return nil, fail(404, "No such image: "+spec.Image)
	}
	s.imageUses.note(img.GetImage().GetId())
	// An image of another platform runs only through emulation; without it,
	// say so now rather than with an exec format error at start.
	imageConfig, remember := s.imageConfigForCreate(img)
	imagePlatformName := ""
	if p := imageConfig.platform; p.Architecture != "" {
		if runs, why := runsHere(p); !runs {
			return nil, fail(http.StatusBadRequest, "cannot create a container from "+spec.Image+": "+why)
		}
		imagePlatformName = platforms.Format(p)
	}
	if remember {
		s.imageConfigs.store(img.GetImage().GetId(), imageConfig)
	}
	var imageVolumePaths []string
	if extra := imageConfig.create; extra != nil {
		imageVolumePaths = extra.volumes
		if extra.ports != nil {
			ports := maps.Clone(spec.ExposedPorts)
			if ports == nil {
				ports = make(map[string]struct{}, len(extra.ports))
			}
			for _, key := range extra.ports {
				ports[key] = struct{}{}
			}
			spec.ExposedPorts = ports
		}
	}
	if err := s.configureDockerHealth(ctx, &spec, img.GetImage().GetId()); err != nil {
		return nil, err
	}
	if spec.HostConfig.PublishAllPorts {
		if _, err := spec.requestedPorts(); err != nil {
			return nil, fail(400, err.Error())
		}
	}
	// Before s.mu: a first probe of an image mounts it (tens of ms, seconds
	// when containerd must unpack it first).
	cacheCtx, cacheSpan := lifecycleStep(ctx, "container.cache_plan")
	plan, runAs, err := s.cacheDecisionFor(cacheCtx, spec, img.Image.Id, imagePlatformName)
	endStep(cacheSpan, err)
	if err != nil {
		return nil, err
	}
	engineSocket, err := s.engineSocketGrant(ctx, spec)
	if err != nil {
		return nil, err
	}
	id := engineID()
	if name == "" {
		name = "mp-" + id[:12]
	}
	// A create through a container's delegated socket: its child sees only
	// what that container may hand it (docker_delegated_linux.go).
	var createdBy string
	if viewer := viewerOf(ctx); viewer != "" && !privateRootless() {
		createdBy = viewer
	}
	s.mu.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			s.mu.Unlock()
		}
	}
	defer unlock()
	checkNameConflict := func(existing *dockerContainer) error {
		if existing.Name != name || builderOfAnotherSocket(spec.standIn, createdBy, existing) {
			return nil
		}
		if !seesContainer(viewerOf(ctx), existing) {
			// Names are the machine's; another job's container is not there.
			return fail(http.StatusConflict, fmt.Sprintf("Conflict. The container name %q is already in use by another job's container. %s", "/"+existing.Name, ownNamesAdvice))
		}
		return fail(http.StatusConflict, fmt.Sprintf("Conflict. The container name %q is already in use by container %q. You have to remove (or rename) that container to be able to reuse that name.", "/"+existing.Name, existing.ID))
	}
	for _, c := range s.containers {
		if err := checkNameConflict(c); err != nil {
			return nil, err
		}
	}
	for _, c := range s.creating {
		if err := checkNameConflict(c); err != nil {
			return nil, err
		}
	}
	network, ip, endpoints, err := s.selectNetworkFor(&spec, viewerOf(ctx))
	if err != nil {
		return nil, err
	}
	var bindRoots map[string]string
	var extraBindRoots map[string]string
	var grantedVolumes []string
	if createdBy == "" && !privateRootless() {
		extraBindRoots, grantedVolumes, err = s.applyProjectVolumes(&spec, name, plan, s.cachePolicy.get())
		if err != nil {
			return nil, err
		}
	}
	spec.withImageVolumes(imageVolumePaths, engineMountTargets(plan))
	if err := inheritedVolumesGone(spec); err != nil {
		return nil, err
	}
	useServiceTmpfs, serviceTmpfsCap := shouldUseServiceTmpfs(s.cachePolicy.get(), spec, imageConfig.entrypoint, imageConfig.cmd)
	anonymous, anonCreated, err := s.makeAnonymousVolumesWithBackingNoSyncLocked(ctx, spec, useServiceTmpfs, serviceTmpfsCap)
	created := false
	defer func() {
		if !created {
			if !locked {
				s.mu.Lock()
				locked = true
			}
			delete(s.creating, id)
			s.discardAnonymousVolumesLocked(anonymous)
		}
	}()
	if err != nil {
		return nil, err
	}
	if viewer := viewerOf(ctx); createdBy != "" {
		if bindRoots, err = s.delegatedCreateLocked(viewer, &spec); err != nil {
			return nil, err
		}
	} else if viewer == "" {
		if err := s.hostJoinLocked("", append([]string{network}, endpointNetworks(endpoints)...), &spec); err != nil {
			return nil, err
		}
	}
	if _, err := s.requestedJobParent(spec, network); err != nil {
		return nil, err
	}
	group, err := spec.requestedCPUGroup(network)
	if err != nil {
		return nil, err
	}
	if group.name != "" {
		spec.HostConfig.CpusetCpus, err = s.groupCPULocked(group)
		if err != nil {
			return nil, err
		}
	}
	creator, err := s.creatorHoldLocked(createdBy, createdBy, bindRoots)
	if err != nil {
		return nil, err
	}
	needVolumeSync := anonCreated
	_, mountSpan := lifecycleStep(ctx, "container.open_mounts")
	files, _, _, err := s.openMountsWith(spec, containerVolumeRules(s.cachePolicy.get(), spec, plan, createdBy), true, mountSockets{bindRoots: bindRoots, extraBindRoots: extraBindRoots, creator: creator, deferVolumeSync: &needVolumeSync}, "")
	endStep(mountSpan, err)
	if err != nil {
		var api apiError
		if !errors.As(err, &api) {
			err = fail(400, err.Error())
		}
		return nil, err
	}
	closeMounts(files)
	c := &dockerContainer{dockerRecord: dockerRecord{ID: id, Name: name, NetworkID: network, NetworkIP: ip, SecondaryNetworks: endpoints, ImageID: img.Image.Id, ImagePlatform: imagePlatformName, ImageEnv: slices.Clone(imageConfig.env), Phase: "created", Created: time.Now().UTC(), Config: spec, CPUGrouped: group.name != "", Cache: plan, RunAs: runAs, EngineSocket: engineSocket, CreatedBy: createdBy, BindRoots: bindRoots, ExtraBindRoots: extraBindRoots, GrantedVolumes: grantedVolumes, StandIn: spec.standIn}, changed: make(chan struct{})}
	if s.creating == nil {
		s.creating = make(map[string]*dockerContainer)
	}
	s.creating[id] = c
	// Release s.mu before container directory creation, state persistence and
	// journaled ext4 fsyncs so concurrent API calls and creates scale across vCPUs.
	unlock()

	_, saveSpan := lifecycleStep(ctx, "container.save_create")
	var diskErr error
	if diskErr = os.Mkdir(c.dir(), 0700); diskErr == nil {
		var f *os.File
		f, diskErr = os.OpenFile(c.logPath(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if diskErr == nil {
			diskErr = f.Close()
		}
		if diskErr == nil {
			diskErr = c.save()
		}
		if diskErr == nil && !c.Config.HostConfig.AutoRemove {
			if !syncedByEarlierCommit(c.dir(), filepath.Dir(c.dir())) {
				diskErr = syncDir(filepath.Dir(c.dir()))
			}
		}
		if diskErr == nil && needVolumeSync {
			if c.Config.HostConfig.AutoRemove || !syncedByEarlierCommit(c.dir(), filepath.Join(volumeStore, "volume-meta")) || !syncedByEarlierCommit(c.dir(), filepath.Join(volumeStore, "volumes")) {
				diskErr = syncVolumeNames()
			}
		}
		if diskErr != nil {
			os.RemoveAll(c.dir())
		}
	}
	endStep(saveSpan, diskErr)

	s.mu.Lock()
	locked = true
	delete(s.creating, id)
	if diskErr != nil {
		return nil, diskErr
	}
	s.containers[id] = c
	s.indexContainerNameLocked(c)
	s.containerEvent(c, "create", nil)
	s.metrics.creates.Add(1)
	mounts, _ := spec.mounts()
	now := time.Now()
	for _, m := range mounts {
		if m.Type == "volume" {
			noteVolumeUsed(m.Source, now)
			if _, ok := sharedCachePath(m.Source); ok {
				s.metrics.sharedMounts.Add(1)
			}
		}
	}
	s.metrics.cache.recordPlan(plan)
	created = true
	return c, nil
}

// volumeRules is what openMounts enforces on alias volumes for a container
// with this request and plan under this policy.
func volumeRules(pol cachePolicy, spec dockerConfig, plan *cachePlan) cacheVolumeRules {
	c := dockerContainer{dockerRecord: dockerRecord{Config: spec, Cache: plan}}
	scope := containerScope(pol, spec)
	if plan != nil && plan.Scope != "" {
		scope = plan.Scope // decided at create, as the tier
	}
	return cacheVolumeRules{readOnly: c.cacheReadOnly(pol), allows: pol.allows, scope: scope, sharedL0: pol.SharedL0}
}

// containerVolumeRules is volumeRules for a container createdBy made through
// its Docker socket ("" for the host): such a child is held to its scope, its
// creator's (decideCachesFor), whatever its tier.
func containerVolumeRules(pol cachePolicy, spec dockerConfig, plan *cachePlan, createdBy string) cacheVolumeRules {
	rules := volumeRules(pol, spec, plan)
	rules.confined = createdBy != ""
	return rules
}

// cacheDecision loads the image facts when anything needs them and makes the
// attach decision. Only a disallowed scope, an unknown tool name or trust
// value or an unresolvable user fails the create; a failed probe attaches
// nothing. The request's origin (withCacheOrigin; none is a container's
// socket) bounds its trust: a create through a socket bound into a container
// is never more trusted than that container's own plan.
func (s *dockerEngine) cacheDecision(ctx context.Context, spec dockerConfig, imageID string) (*cachePlan, *runAsUser, error) {
	return s.cacheDecisionFor(ctx, spec, imageID, "")
}

// cacheDecisionFor is cacheDecision for an image of the platform named ("":
// the engine's own). An emulated container gets the same scope, trust, read-
// only views and stores as a native one, except a store that holds programs
// of the architecture that wrote it (cacheTool.NativeOnly).
func (s *dockerEngine) cacheDecisionFor(ctx context.Context, spec dockerConfig, imageID, platform string) (*cachePlan, *runAsUser, error) {
	pol := s.cachePolicy.get()
	req := cacheRequest{origin: cacheOriginOf(ctx), proxyUp: dependencyProxies.up}
	if platform != "" && platform != enginePlatform {
		req.emulated = true
	}
	if !req.origin.hostFacing && req.origin.creator != "" {
		s.mu.Lock()
		if creator := s.containers[req.origin.creator]; creator != nil {
			req.origin.creatorScope = containerScope(pol, creator.Config)
			if creator.Cache != nil && creator.Cache.Scope != "" {
				req.origin.creatorScope = creator.Cache.Scope // decided at its create
			}
			req.origin.creatorTier = creator.creatorTier(pol)
		}
		s.mu.Unlock()
	}
	off := pol.Mode == "off" || isOff(requestCacheValue(spec)) || strings.EqualFold(spec.Labels["micropod.cache.shared"], "false")
	u, g, _ := strings.Cut(spec.User, ":")
	_, uNum := numericID(u)
	_, gNum := numericID(g)
	named := spec.User != "" && (!uNum || g != "" && !gNum)
	needFacts := !privateRootless() && (!off || named)
	var facts imageFacts
	if needFacts {
		var probed bool
		facts, probed = s.imageFacts.loadForEngineLocked(ctx, s, imageID)
		if probed {
			s.metrics.cache.recordProbe(facts.ProbeMS, facts.OK)
		}
	}
	runAs, err := runAsFor(spec.User, &facts)
	if err != nil {
		return nil, nil, fail(400, err.Error())
	}
	// The config files the container's tools would read, where a request's
	// bind or volume puts them: a registry or a GOPROXY they set wins over
	// the policy's proxy as the image's own files do (decideProxy).
	env := append(withoutEnv(slices.Clone(facts.Env), spec.unsetEnv(nil)), spec.Env...)
	user := spec.User
	if user == "" {
		user = facts.User
	}
	var roots *childProbeRoots
	var probeMounts []dockerMount
	// Gate host/virtio-fs proxy config probes so containers with no bind/volume
	// mounts (e.g. postgres/redis/sidecar testcontainers), containers with
	// explicit proxy env overrides, or non-Node images (for .yarnrc.yml) skip
	// s.probeRoots (s.mu + FD dups) and virtio-fs ancestor lookups.
	builtinRunning := builtinDepproxy != nil && builtinDepproxy.running.Load()
	haveNpmProxy := pol.NpmRegistry != "" || builtinRunning
	haveGoProxy := pol.GoProxy != "" || builtinRunning
	if !off && (haveNpmProxy || haveGoProxy) {
		if mounts, err := spec.mounts(); err == nil {
			for _, m := range mounts {
				if (m.Type == "bind" && m.tmpfs == nil) || m.Type == "volume" {
					probeMounts = mounts
					break
				}
			}
		}
	}
	hasMountSource := len(probeMounts) != 0
	needNpmProbe := hasMountSource && haveNpmProxy && !envSet(env, "npm_config_registry", true)
	needYarnProbe := needNpmProbe && !envSet(env, "YARN_NPM_REGISTRY_SERVER", false)
	if needYarnProbe && facts.OK && requestCacheValue(spec) == "" && !facts.Binaries["node"] && !facts.Binaries["yarn"] && !facts.Binaries["corepack"] {
		needYarnProbe = false
	}
	needGoProbe := hasMountSource && haveGoProxy && !envSet(env, "GOPROXY", false) && !requestGoEnvFile(spec.Env)
	if needNpmProbe || needYarnProbe || needGoProbe {
		roots = s.probeRoots(ctx, spec)
		defer roots.close()
		if roots != nil && roots.spec != nil {
			// A child's mounts as its create will hold them: a bind of a
			// path in its creator's workspace volume is that volume's
			// mount there (ownerViewBinds).
			// Never fall back to the original mounts on a validation error.
			probeMounts, _ = roots.spec.mounts()
		}
	}
	if needNpmProbe || needYarnProbe {
		wd := spec.WorkingDir
		if wd == "" {
			wd = facts.WorkingDir
		}
		// The probes over npmrcCandidates/yarnrcCandidates already walk
		// wd and every ancestor directory up to / across binds and named volumes,
		// avoiding a duplicate virtio-fs ancestor walk via projectNpmRegistry.
		if needNpmProbe {
			req.projectNpmRegistry = s.probeConfigFiles(probeMounts, npmrcCandidates(env, facts.Passwd, user, wd), npmrcSetsRegistry, roots)
		}
		if needYarnProbe {
			req.projectYarnRegistry = s.probeConfigFiles(probeMounts, yarnrcCandidates(env, facts.Passwd, user, wd), yarnrcSetsRegistry, roots)
		}
	}
	if needGoProbe {
		req.projectGoProxy = s.probeConfigFiles(probeMounts, goEnvCandidates(env, facts.Passwd, user), goEnvSetsProxy, roots)
	}
	plan, err := decideCachesFor(pol, spec, facts, req)
	if err != nil {
		return nil, nil, err
	}
	return &plan, runAs, nil
}

// childProbeRoots holds the config probes of a create through a delegated
// socket (projectNpmRegistry, probeConfigFiles) to what its child may bind:
// each bind's root (ownerViewBinds, then delegatedBinds, on a copy of the
// request; empty when its binds are not inside its creator's mounts, so no
// probe reads outside them: whether a probe found a setting shows in the
// child's environment), that copy (spec, nil when it was refused), and a
// copy of the descriptor the running creator binds each root from, so a
// probe resolves a root as the creator binds it (openMountWithin).
type childProbeRoots struct {
	roots map[string]string
	spec  *dockerConfig
	held  map[string]*os.File
}

func (r *childProbeRoots) close() {
	if r == nil {
		return
	}
	for _, f := range r.held {
		f.Close()
	}
}

// probeRoots is the childProbeRoots of a create: nil for the host's socket,
// whose binds resolve from the workspace. Close it once the probes are done.
func (s *dockerEngine) probeRoots(ctx context.Context, spec dockerConfig) *childProbeRoots {
	viewer := viewerOf(ctx)
	if viewer == "" || privateRootless() {
		return nil
	}
	spec.HostConfig.Binds = slices.Clone(spec.HostConfig.Binds)
	spec.HostConfig.Mounts = slices.Clone(spec.HostConfig.Mounts)
	s.mu.Lock()
	defer s.mu.Unlock()
	probe := &childProbeRoots{roots: map[string]string{}, held: map[string]*os.File{}}
	owner := s.containers[viewer]
	if owner == nil {
		return probe
	}
	// As delegatedCreateLocked will hold the request, making nothing.
	if err := ownerView(owner, &spec, false); err != nil {
		return probe
	}
	roots, err := delegatedBinds(owner, &spec)
	if err != nil {
		return probe
	}
	probe.roots, probe.spec = roots, &spec
	creator, err := s.creatorHoldLocked(viewer, viewer, roots)
	if err != nil {
		return probe
	}
	for _, root := range roots {
		if f := creator.rootOf(root); f != nil && probe.held[root] == nil {
			if fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0); err == nil {
				probe.held[root] = os.NewFile(uintptr(fd), root)
			}
		}
	}
	return probe
}

// openConfigFile opens the file at p, which the request mount m covers, for a
// config probe: below m's root for a child of a delegated socket (roots, nil
// for the host's), else below the workspace for a bind, and below the volume
// itself for a named one (p is in the volume's directory as if the mount
// showed its root), below the mount's subpath for a mount of a volume's
// directory, so a symlink a mount carries cannot lead a probe into another
// job's files, nor into a part of the volume the mount does not show.
func (s *dockerEngine) openConfigFile(m dockerMount, p string, roots *childProbeRoots) (*os.File, error) {
	switch {
	case m.Type == "bind" && roots != nil:
		root := roots.roots[m.Target]
		if root == "" {
			return nil, errors.New("bind source is outside the creating container's binds")
		}
		return openMountWithin(s.bindBaseRoot(root), root, p, roots.held[root])
	case m.Type == "bind":
		return openMount(s.workspace, p)
	case m.Type == "volume" && dockerName.MatchString(m.Source) && m.subpath() != "":
		rel, err := filepath.Rel(filepath.Join(configVolumesDir, m.Source), p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return nil, errors.New("config file is outside the volume")
		}
		dir, err := openVolumeSubpath(configVolumesDir, m.Source, m.subpath())
		if err != nil || rel == "." {
			return dir, err // the mount's own file (a bound go env file)
		}
		defer dir.Close()
		fd, err := unix.Openat2(int(dir.Fd()), rel, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV})
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(fd), p), nil
	case m.Type == "volume" && dockerName.MatchString(m.Source):
		return openMount(filepath.Join(configVolumesDir, m.Source), p)
	}
	return nil, errors.New("not a bind or a named volume")
}

// projectNpmRegistry reports whether the project a container works in sets
// its own npm registry: an unscoped registry= in a .npmrc in its working
// directory (the request's, else the image's) or in any directory above it
// that the same workspace bind covers. Files are opened below the workspace
// (below roots, openConfigFile) without following symlinks out of it; a
// missing or unreadable file counts as no setting.
func (s *dockerEngine) projectNpmRegistry(spec dockerConfig, imageWorkDir string, roots *childProbeRoots) bool {
	return s.projectConfigFileMatches(spec, imageWorkDir, ".npmrc", npmrcSetsRegistry, roots)
}

func (s *dockerEngine) projectYarnRegistry(spec dockerConfig, imageWorkDir string, roots *childProbeRoots) bool {
	return s.projectConfigFileMatches(spec, imageWorkDir, ".yarnrc.yml", yarnrcSetsRegistry, roots)
}

func (s *dockerEngine) projectConfigFileMatches(spec dockerConfig, imageWorkDir, fileName string, match func([]byte) bool, roots *childProbeRoots) bool {
	wd := spec.WorkingDir
	if wd == "" {
		wd = imageWorkDir
	}
	if s.workspace == "" || !filepath.IsAbs(wd) {
		return false
	}
	wd = filepath.Clean(wd)
	mounts, _ := spec.mounts()
	var bind *dockerMount
	for i, m := range mounts {
		if m.Type != "bind" || m.tmpfs != nil || !filepath.IsAbs(m.Target) {
			continue
		}
		t := filepath.Clean(m.Target)
		if (wd == t || strings.HasPrefix(wd, t+"/") || t == "/") && (bind == nil || len(t) > len(filepath.Clean(bind.Target))) {
			bind = &mounts[i]
		}
	}
	if bind == nil {
		return false
	}
	target := filepath.Clean(bind.Target)
	rel, err := filepath.Rel(target, wd)
	if err != nil || strings.HasPrefix(rel, "..") {
		return false
	}
	dir := filepath.Join(bind.Source, rel)
	for i := 0; i < 32; i++ {
		if f, err := s.openConfigFile(*bind, filepath.Join(dir, fileName), roots); err == nil {
			b := readNpmrc(f)
			f.Close()
			if match(b) {
				return true
			}
		}
		if dir == filepath.Clean(bind.Source) || dir == "/" {
			break
		}
		dir = filepath.Dir(dir)
	}
	return false
}

// configVolumesDir is where probeConfigFiles finds named volumes (volumePath);
// a variable only so tests can point it at a temporary directory.
var configVolumesDir = filepath.Join(engineRoot, "volumes")

// probeConfigFiles reports whether one of the files at the container paths
// comes from a bind or a named volume of the request (the mount with the
// longest target that covers the path decides) and match accepts what it
// holds now. Files are opened below the bind (openConfigFile) or the volume
// without following symlinks out of it; a missing or unreadable file counts
// as no setting. A file a step writes after create (a clone into a volume, a
// cd into a subproject) is not seen: the policy's proxy then wins over it.
// Only pass mounts from dockerConfig.mounts for this create. Their targets
// are clean, absolute and never "/". Read the files anew on every request.
func (s *dockerEngine) probeConfigFiles(mounts []dockerMount, paths []string, match func([]byte) bool, roots *childProbeRoots) bool {
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			continue
		}
		p = filepath.Clean(p)
		var cover *dockerMount
		for i := range mounts {
			t := mounts[i].Target
			if cover != nil && len(t) <= len(cover.Target) {
				continue
			}
			if strings.HasPrefix(p, t) && (len(p) == len(t) || p[len(t)] == '/') {
				cover = &mounts[i]
			}
		}
		if cover == nil || cover.tmpfs != nil {
			continue
		}
		rel, err := filepath.Rel(cover.Target, p)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		var f *os.File
		switch {
		case cover.Type == "bind" && s.workspace != "":
			f, err = s.openConfigFile(*cover, filepath.Join(cover.Source, rel), roots)
		case cover.Type == "volume" && dockerName.MatchString(cover.Source):
			if _, _, shared := legacyCacheVolume(cover.Source); shared {
				continue
			}
			f, err = s.openConfigFile(*cover, filepath.Join(configVolumesDir, cover.Source, rel), roots)
		default:
			continue
		}
		if err != nil {
			continue
		}
		b := readNpmrc(f)
		f.Close()
		if match(b) {
			return true
		}
	}
	return false
}

// readNpmrc reads up to 64 KiB of a config file (an npmrc, a go env file)
// opened O_PATH by openMount.
func readNpmrc(f *os.File) []byte {
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil
	}
	r, err := os.Open(dockerMountFDPath(f))
	if err != nil {
		return nil
	}
	defer r.Close()
	b, _ := io.ReadAll(io.LimitReader(r, 64<<10))
	return b
}

// start starts c; viewer is the container whose delegated socket asked for
// it ("" for the host's socket).
func (s *dockerEngine) start(c *dockerContainer, restart bool, viewer string) error {
	return s.startWithContext(context.Background(), c, restart, viewer)
}
func (s *dockerEngine) startWithContext(request context.Context, c *dockerContainer, restart bool, viewer string) (startErr error) {
	begun := time.Now()
	s.capacity.starting.Add(1)
	// ran: prepareStart succeeded, and the run below records how it ends.
	ran := false
	defer func() {
		s.capacity.starting.Add(-1)
		if startErr == nil {
			s.capacity.recordStart(time.Since(begun))
			s.metrics.startPhase.observe(time.Since(begun))
			return
		}
		// Refused because another start has c (304): that start ends c, even
		// one that gives c back created after its cache mounts (unclaim).
		var api apiError
		if ran || errors.As(startErr, &api) && api.code == 304 {
			return
		}
		// The failure is on c's record already (failedStart, unclaim). As
		// dockerd does, an AutoRemove container whose start failed goes.
		c.saveMu.Lock()
		s.mu.Lock()
		if !c.Config.HostConfig.AutoRemove || c.removed || c.busy() || c.Phase == "removing" {
			s.mu.Unlock()
			c.saveMu.Unlock()
			return
		}
		finalize, remErr := s.retireContainerLocked(c)
		if remErr != nil {
			// One that cannot go is dead, as the run's exit leaves it, so a
			// wait for its removal (`docker run --rm`) answers, and recovery
			// removes it.
			startErr = errors.Join(startErr, remErr)
			c.Phase, c.Exit, c.Failure = "dead", -1, startErr.Error()
			snap, dir := c.dockerRecord.cloneForSave(), c.dir()
			s.mu.Unlock()
			if saveErr := snap.saveIn(dir); saveErr != nil {
				startErr = errors.Join(startErr, saveErr)
			}
			s.mu.Lock()
		}
		c.signal()
		s.mu.Unlock()
		c.saveMu.Unlock()
		if finalize != nil {
			startErr = errors.Join(startErr, finalize())
		}
	}()
	lease, err := startLease()
	if err != nil {
		return s.failedStart(c, err)
	}
	_, copySpan := lifecycleStep(request, "container.copy_up_volumes")
	err = s.copyUpVolumes(c)
	endStep(copySpan, err)
	if err != nil {
		lease.Close()
		return s.failedStart(c, err)
	}
	_, setupSpan := lifecycleStep(request, "container.prepare_start")
	p, err := s.prepareStart(c, viewer)
	endStep(setupSpan, err)
	if err != nil {
		lease.Close()
		return err
	}
	ran = true
	closeSocket, caches, files, mounts, f, console := p.closeSocket, p.caches, p.files, p.mounts, p.log, p.console
	jobParent, namedPrimary, bridgeEnabled, held := p.jobParent, p.namedPrimary, p.bridgeEnabled, p.held
	write, sealLog, ctx, cancel, before := p.write, p.sealLog, p.ctx, p.cancel, p.before
	// The container keeps its own cancellation lifetime after the start request returns.
	ctx = trace.ContextWithSpan(ctx, trace.SpanFromContext(request))
	ctx = withPhaseRecorder(ctx, phaseRecorderFrom(request))
	started := make(chan error, 1)
	go func() {
		defer lease.Close()
		defer closeSocket()
		// release is idempotent: the exit path below releases the caches
		// itself once it has stamped them; this covers every other way out.
		defer func() { caches.release(); closeMounts(files) }()
		defer f.Close()
		defer cancel()
		var forwards []*publishedPort
		launched := false
		var slotHeld bool
		releaseStart := func() {
			if slotHeld {
				<-s.startSlots
				slotHeld = false
			}
		}
		defer releaseStart()
		j := job{Trust: "trusted", Image: c.ImageID}
		// A start whose cgroup crun creates at the boosted weight, and the
		// timer that gives the default weight back (docker_start_boost_linux.go).
		var boosted bool
		var boostEnd *time.Timer
		// runtimeID is the runtime container this start runs, once started:
		// the memory-pressure rule follows it until its exit.
		var runtimeID string
		var parentHeld bool
		var bridgeRetireErr error
		var directPrepared bool
		unset := filterEffectiveUnsetEnv(c.Config.unsetEnv(caches.env), c.ImageEnv)
		needsOtherOCI := len(c.Config.HostConfig.Tmpfs) != 0 || jobParent != "" || len(c.Config.HostConfig.Ulimits) != 0 || c.Config.needsOCISpec() || c.Config.HostConfig.Privileged || len(unset) != 0
		needsOCI := console != nil || needsOtherOCI
		usesPrepared := c.usesPreparedRootFS()
		var resolvedImage string
		if _, cached := s.imageConfigs.configs.Load(c.ImageID); cached && c.ImageID != "" {
			resolvedImage = c.ImageID
		}
		hooks := processHooks{
			resolvedImage: resolvedImage,
			retire: func() error {
				if bridgeEnabled {
					bridgeRetireErr = s.retireDockerBridge(c)
				}
				if c.Config.Healthcheck != nil {
					s.stopDockerHealth(c)
				}
				s.retireDockerArchive(c)
				err := s.closeLateRelays(c, "")
				for i := len(forwards) - 1; i >= 0; i-- {
					err = errors.Join(err, forwards[i].close())
				}
				return err
			},
			podRetired: func() {
				if !namedPrimary {
					return
				}
				if bridgeRetireErr != nil {
					log.Printf("cleaned up bridge sandbox for %s with CRI: %v", c.ID, bridgeRetireErr)
					bridgeRetireErr = nil
				}
				s.acknowledgeDockerPodRetirement(c)
			},
			configure: func(startCtx context.Context, pod ownedPod, cfg *cri.ContainerConfig) error {
				if s.startSlots != nil {
					begin := time.Now()
					select {
					case s.startSlots <- struct{}{}:
						slotHeld = true
						s.metrics.setupWaitUS.Add(time.Since(begin).Microseconds())
					case <-startCtx.Done():
						return startCtx.Err()
					}
				}
				if len(c.Config.HostConfig.Sysctls) > 0 {
					if err := s.node.setPodSysctls(startCtx, pod.pod, c.Config.HostConfig.Sysctls); err != nil {
						return err
					}
				}
				var err error
				if namedPrimary {
					_, claimSpan := lifecycleStep(startCtx, "container.claim_network_pod")
					// On full-journal ext4, when this start will run prepareDirectDockerRootFS
					// + cri.CreateContainer (which syncs meta.db on the same filesystem before
					// starting the process), piggyback the BridgeGeneration record commit onto
					// that jbd2 commit instead of paying an extra ~40ms syncDir here.
					durableClaim := !(usesPrepared && canElideRootFSPrepareCommit(c.dir()))
					err = s.claimDockerNetworkPodWithDurability(c, pod, durableClaim)
					endStep(claimSpan, err)
					if err != nil {
						return err
					}
				}
				forwards, err = s.publish(startCtx, c, pod.pod)
				if err != nil {
					return err
				}
				resolver, err := s.configureDockerBridge(startCtx, c, pod)
				if err != nil {
					return err
				}
				// Its hostname, hosts and resolver (docker_etc_files_linux.go).
				etc, err := s.dockerEtcFiles(startCtx, c, pod.pod, resolver)
				if err != nil {
					return err
				}
				mounts = append(mounts, etc...)
				if err := c.Config.configure(cfg, mounts, containerExtras{Env: caches.env, RunAs: c.RunAs}); err != nil {
					return err
				}
				if console != nil && !needsOtherOCI {
					var imgCfg dockerImageConfig
					if console.command == nil {
						imgCfg, _ = s.imageConfigFor(startCtx, c.ImageID)
					}
					if console.configureCRI(cfg, imgCfg) {
						needsOCI = false
						s.consoleInlinedStarts.Add(1)
					}
				}
				if usesPrepared {
					prepCtx, prepSpan := lifecycleStep(startCtx, "rootfs.prepare")
					snapKey, directOK, prepErr := s.prepareDirectDockerRootFS(prepCtx, c)
					endStep(prepSpan, prepErr)
					if prepErr != nil {
						return prepErr
					}
					if directOK {
						directPrepared = true
						if cfg.Annotations == nil {
							cfg.Annotations = map[string]string{}
						}
						cfg.Annotations[criExistingSnapshotAnnotation] = snapKey
					}
				} else if !writesLayerFilesystem(mounts) {
					// CRI's scratch snapshot is this container's rootfs, and it
					// goes when the container does. One that writes a volume
					// keeps the sync its exit gives that volume
					// (rootfs_volatile_linux.go).
					cfg.Annotations = withVolatileRootFS(cfg.Annotations)
				}
				if boostStartShares(cfg.Linux.Resources, startBoostWindow) {
					s.metrics.startBoost.boosted.Add(1)
					boosted = true
				}
				return nil
			},
			started: func(id string) {
				releaseStart()
				if boosted {
					boostEnd = s.scheduleStartBoostEnd(dockerRuntimeCgroup(dockerRuntimeCgroupRoot, jobParent, id), startBoostWindow)
				}
				runtimeID = id
				s.memoryPressure.add(c, id, dockerRuntimeCgroup(dockerRuntimeCgroupRoot, jobParent, id), write)
				s.mu.Lock()
				c.RuntimeID = id
				c.taskEnded = false
				c.archive = newDockerLiveArchive(files, mounts)
				c.Started = time.Now().UTC()
				c.Phase = "running"
				s.publishDockerBridgeNames(c, true)
				s.containerEvent(c, "start", nil)
				if restart {
					s.containerEvent(c, "restart", nil)
				}
				s.startDockerHealth(ctx, c)
				// A durable start intent already exists. Recovery treats both starting
				// and running as interrupted if there is no committed exit status.
				c.signal()
				s.mu.Unlock()
				launched = true
				started <- nil
				// The runtime has bound the views into the container: they
				// leave the machine's mount table now, not at the exit, and
				// after the start has answered (each umount waits for the
				// kernel's namespace lock and an RCU grace period).
				caches.detach()
			},
		}
		if console != nil {
			hooks.startConsole = func(ctx context.Context, id string) error {
				return console.accept(ctx, s.node, id, write, cancel)
			}
		} else {
			hooks.output = write
			hooks.runtimeLogDir = c.dir()
		}
		hooks.tornDown = s.metrics.teardownPhase.observe
		if c.Config.HostConfig.Privileged {
			// CRI admits a privileged container only into a privileged pod.
			hooks.privileged = true
			s.recordSysctlBaseline()
		}
		hooks.exited = func() {
			s.memoryPressure.remove(runtimeID)
			s.mu.Lock()
			c.taskEnded = true
			c.signal()
			s.mu.Unlock()
		}
		if usesPrepared {
			hooks.bindRootFS = func(ctx context.Context, pod ownedPod, id string) (*dockerRootFSBinding, error) {
				var mutateOCI func(*containers.Container) error
				if needsOCI {
					mutateOCI = func(record *containers.Container) error {
						if jobParent != "" {
							if err := s.jobParents.retain(jobParent); err != nil {
								return err
							}
							parentHeld = true
						}
						return mutateDockerOCISpec(record, pod.pod, id, c.Config, jobParent, console, unset)
					}
				}
				if directPrepared {
					if s.directRetainedRootFS.Load() == 1 {
						s.directRetainedStarts.Add(1)
						if !needsOCI {
							return nil, nil
						}
						if jobParent != "" {
							if err := s.jobParents.retain(jobParent); err != nil {
								return nil, err
							}
							parentHeld = true
						}
						ociCtx, ociSpan := lifecycleStep(ctx, "container.install_oci")
						err := s.node.installDockerOCI(ociCtx, pod.pod, id, c.Config, jobParent, console, unset)
						endStep(ociSpan, err)
						return nil, err
					}
					return s.verifyDirectRetainedRootFS(ctx, c, pod, id, mutateOCI)
				}
				return s.bindDockerRootFSWithOCI(ctx, c, pod, id, mutateOCI)
			}
			hooks.directRetireFailed = func(pod ownedPod, criID string) {
				if directPrepared {
					s.recordDirectRetireFence(c, pod, criID)
				}
			}
			hooks.clearRootFS = func() error {
				// The exit's save below makes this durable. A crash before it
				// leaves the attachment recorded, and recovery repeats the
				// cleanup, which finds nothing left to do.
				c.saveMu.Lock()
				defer c.saveMu.Unlock()
				s.mu.Lock()
				previous := c.RootFSBinding
				c.RootFSBinding = nil
				snap, dir := c.dockerRecord.cloneForSave(), c.dir()
				s.mu.Unlock()
				if _, err := writeRecord(snap, dir, false); err != nil {
					s.mu.Lock()
					c.RootFSBinding = previous
					s.mu.Unlock()
					return err
				}
				return nil
			}
		} else if needsOCI {
			hooks.skipCreated = func() bool { return !needsOCI }
			hooks.created = func(ctx context.Context, podID, id string) error {
				if jobParent != "" {
					if err := s.jobParents.retain(jobParent); err != nil {
						return err
					}
					parentHeld = true
				}
				return s.node.installDockerOCI(ctx, podID, id, c.Config, jobParent, console, unset)
			}
		}
		res, runErr := s.node.runProcess(ctx, j, "crun", hooks)
		if runtimeID != "" {
			s.memoryPressure.remove(runtimeID)
			s.clearCachedRuntimeState(runtimeID)
		}
		if boostEnd != nil {
			boostEnd.Stop() // the container and its cgroup are gone
		}
		runErr = errors.Join(runErr, bridgeRetireErr)
		if console != nil {
			runErr = errors.Join(runErr, console.finish(ctx))
		} else if err := removeDockerRuntimeLog(c.dir()); err != nil {
			log.Printf("remove runtime log for Docker container %s: %v", c.ID, err)
		}
		logOffset, logPersisted := sealLog()
		if parentHeld {
			runErr = errors.Join(runErr, s.jobParents.release(dockerRuntimeCgroupRoot, jobParent))
		}
		// Stamp the units in their own scopes while still held, then unpin
		// them and queue their marks for a clear. The Go build-cache view
		// first: what it left is counted, a writer's entries go into its
		// store (still held), a reader's may be harvested by the sealed
		// store's seeder. When docker rm -f is already tearing down a killed
		// container, skip harvesting its interrupted upper so release() reclaims
		// it immediately.
		s.mu.RLock()
		forceRemoving := c.forceRemoving
		s.mu.RUnlock()
		caches.touchAll()
		var goView *goViewState
		if !forceRemoving {
			goView = caches.closeGoView(s.goViewExit(c, held, res.ExitKnown))
		}
		caches.release()
		if goView != nil {
			s.recordGoViewExit(c, goView)
		}
		// An admitted explicit kill publishes only after its CRI acknowledgement.
		// Wait for that acknowledgement before taking c.saveMu.
		s.mu.Lock()
		for c.killEventDone != nil {
			done := c.killEventDone
			s.mu.Unlock()
			<-done
			s.mu.Lock()
		}
		s.mu.Unlock()

		c.saveMu.Lock()
		s.mu.Lock()
		if goView != nil {
			c.CacheGoView = goView
		}
		if c.binds == held {
			c.binds = nil // its files close as this goroutine returns
		}
		for c.killEventDone != nil {
			done := c.killEventDone
			s.mu.Unlock()
			<-done
			s.mu.Lock()
		}
		s.publishDockerBridgeNames(c, false)
		c.IP = ""
		c.primaryMAC = ""
		c.pod = ""
		c.Ports = nil
		c.RuntimeID = ""
		c.paused = false
		c.console = nil
		// Its execs can no longer start or run: they age out from now.
		s.endContainerExecsLocked(c)
		if logPersisted {
			c.LogOffset = logOffset
		}
		noteVolumesWritten(c.volumeRefs())
		// Persist the exited record off s.mu while c stays busy() in memory so
		// removeContainer cannot retire c.dir() mid-save and wait() never
		// wakes before the exit record is durable. Skip the throwaway exited
		// commit when docker rm -f holds the lifecycle lock and is about to
		// retire c.dir() immediately.
		var saveErr error
		if !c.removedAtExit() && !c.forceRemoving {
			stopping := s.machineStopping
			tmp := &dockerContainer{dockerRecord: c.dockerRecord.cloneForSave(), manualStop: c.manualStop}
			if launched {
				s.recordExitLocked(tmp, res, runErr)
			} else {
				tmp.giveBackLocked(before, runErr)
			}
			snap, dir := tmp.dockerRecord, c.dir()
			s.mu.Unlock()
			saveErr = snap.saveIn(dir)
			s.mu.Lock()
			c.Phase = tmp.Phase
			c.Started = tmp.Started
			c.Finished = tmp.Finished
			c.Exit = tmp.Exit
			c.Exits = tmp.Exits
			c.OOMKilled = tmp.OOMKilled
			c.PressureKill = tmp.PressureKill
			c.Failure = tmp.Failure
			c.Interrupted = tmp.Interrupted
			if !launched {
				c.startFailures++
			}
			if saveErr == nil && launched && s.machineStopping != stopping && !c.manualStop {
				if s.exitByMachineStopLocked(c) {
					snap2 := c.dockerRecord.cloneForSave()
					s.mu.Unlock()
					saveErr = snap2.saveIn(dir)
					s.mu.Lock()
				}
			}
		} else if launched {
			s.recordExitLocked(c, res, runErr)
		} else {
			// The command never ran (the runtime or the console refused
			// it): no exit, and c is again what it was before this start.
			c.giveBackLocked(before, runErr)
		}
		s.metrics.record(res, runErr)
		if res.ExitKnown {
			if c.OOMKilled {
				s.containerEvent(c, "oom", nil)
			}
			s.containerEvent(c, "die", map[string]string{
				"exitCode":     strconv.Itoa(int(res.ExitCode)),
				"execDuration": strconv.FormatInt(max(0, int64(c.Finished.Sub(c.Started)/time.Second)), 10),
			})
		}
		var finalizeRemove func() error
		var finishRetireAfterReclaim func(bool) error
		if c.removedAtExit() {
			var err error
			if finalizeRemove, finishRetireAfterReclaim, err = s.retireContainerForReclaimLocked(c, true); err != nil {
				c.Phase = "dead"
				if !res.ExitKnown || runErr != nil {
					c.Exit = -1
					c.Failure = err.Error()
				}
				log.Printf("remove Docker container %s after exit %d: %v", c.ID, c.Exit, err)
				runErr = errors.Join(runErr, err)
				if c.BridgeGeneration != nil {
					snap, dir := c.dockerRecord.cloneForSave(), c.dir()
					s.mu.Unlock()
					saveErr = snap.saveIn(dir)
					s.mu.Lock()
					runErr = errors.Join(runErr, saveErr)
				}
			}
		} else if saveErr != nil {
			c.Phase = "dead"
			if !res.ExitKnown || runErr != nil {
				c.Exit = -1
				c.Failure = saveErr.Error()
			}
			log.Printf("save Docker container %s after exit %d: %v", c.ID, c.Exit, saveErr)
			runErr = errors.Join(runErr, saveErr)
		} else if res.ExitKnown {
			s.scheduleRestartLocked(c, c.Exit)
		}
		c.signal()
		if !launched {
			started <- runErr
		}
		restorePrivilegedSysctls := false
		if c.Config.HostConfig.Privileged {
			restorePrivilegedSysctls = !s.hasOtherBusyPrivilegedLocked(c)
		}
		s.mu.Unlock()
		c.saveMu.Unlock()
		if restorePrivilegedSysctls {
			s.recordSysctlBaseline()
			s.sysctls.restore()
		}
		if finalizeRemove != nil || finishRetireAfterReclaim != nil {
			var ferr error
			if finalizeRemove != nil {
				ferr = finalizeRemove()
			}
			if ferr != nil {
				if finishRetireAfterReclaim != nil {
					_ = finishRetireAfterReclaim(false)
				}
				log.Printf("remove Docker container %s after exit %d: %v", c.ID, c.Exit, ferr)
			} else if c.RootFS != nil {
				if _, rerr := s.reclaimDockerRootFSWithCommit(context.Background(), c, filepath.Join(dockerStateRoot, "retired", c.ID), finishRetireAfterReclaim); rerr != nil {
					log.Printf("reclaim rootfs for Docker container %s after exit %d: %v", c.ID, c.Exit, rerr)
				} else {
					s.mu.Lock()
					s.containerEvent(c, "destroy", nil)
					s.mu.Unlock()
				}
			} else if finishRetireAfterReclaim != nil {
				if cerr := finishRetireAfterReclaim(false); cerr != nil {
					log.Printf("remove Docker container %s after exit %d: %v", c.ID, c.Exit, cerr)
				}
			}
		}
	}()
	return <-started
}

// recordExitLocked records the exit of c's run, which launched and has
// ended with res (runErr: how it ended is unknown). Once the machine's stop
// began, the exit is the machine's (containerd going away, guest init's
// SIGTERM to every process): exited with 255, and left to the next engine
// start (exitByMachineStopLocked). Call with s.mu held.
func (s *dockerEngine) recordExitLocked(c *dockerContainer, res result, runErr error) {
	c.Finished = time.Now().UTC()
	c.Exits++
	c.Exit = res.ExitCode
	c.settleOOMKill(res)
	c.Phase = "exited"
	if runErr != nil {
		// The command ran, and how it ended is unknown.
		c.Exit = -1
		c.Failure = runErr.Error()
		c.Phase = "dead"
	}
	s.exitByMachineStopLocked(c)
}

// preparedStart is what prepareStart opened for one start of a container:
// what the goroutine that runs it uses and closes.
type preparedStart struct {
	closeSocket   func()
	caches        cacheAttachment
	files         []*os.File
	mounts        []*cri.Mount
	log           *os.File
	console       *dockerPID1
	jobParent     string
	namedPrimary  bool
	bridgeEnabled bool
	held          *heldBinds
	write         outputSink
	sealLog       func() (int64, bool)
	ctx           context.Context
	cancel        context.CancelFunc
	before        startBefore
}

// startBefore is c's record as a start claimed it: what a start that fails
// before its command runs gives back (giveBackLocked).
type startBefore struct {
	phase             string
	started, finished time.Time
	exit              int32
	oomKilled         bool
}

// giveBackLocked ends a start that failed before c's command ran as dockerd
// ends one (daemon/start.go): c is created or exited again, as it was, no
// exit is counted, and State.Error and the exit code say why
// (recordStartFailure). The exit receipt stays for the next exit, which a
// next-exit wait waits for, as on dockerd; a not-running wait or a follower
// that saw c busy answers once the caller's signal shows it is not
// (noExitComing), and an attach taken before the start ends (startFailures).
// Call with s.mu held.
func (c *dockerContainer) giveBackLocked(b startBefore, err error) {
	c.Phase, c.Started, c.Finished, c.Exit, c.OOMKilled = b.phase, b.started, b.finished, b.exit, b.oomKilled
	c.recordStartFailure(err)
	c.startFailures++
}

// recordStartFailure records a failed start on r as dockerd does: the error
// is State.Error, and the exit code the one the runtime's error maps to
// (execFailure), else the one r had unless 0, else 128.
func (r *dockerRecord) recordStartFailure(err error) {
	r.Failure = err.Error()
	var exec dockerExecError
	switch {
	case errors.As(err, &exec):
		r.Exit = exec.exit
	case r.Exit == 0:
		r.Exit = 128
	}
}

// failedStart ends a start that failed before it claimed c, which keeps its
// phase. A failure of the machine (a socket, a mount it could not open) is
// recorded (recordStartFailure), as dockerd records one; a refusal of the
// request (an API error: a CPU set, a draining worker, a record that needs
// recovery) leaves the state as it is, as dockerd's checks before a start do.
// One refused because c is gone or another start has it (404, 304) leaves c
// to that; any other ends an attach that waited for this start.
func (s *dockerEngine) failedStart(c *dockerContainer, err error) error {
	var api apiError
	refused := errors.As(err, &api) && api.code < 500
	if refused && (api.code == 304 || api.code == 404) {
		return err
	}
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	s.mu.Lock()
	if c.removed || c.busy() || c.Phase == "removing" {
		s.mu.Unlock()
		return err
	}
	if !refused {
		c.recordStartFailure(err)
		if !c.Config.HostConfig.AutoRemove {
			snap, dir := c.dockerRecord.cloneForSave(), c.dir()
			s.mu.Unlock()
			if saveErr := snap.saveIn(dir); saveErr != nil {
				err = errors.Join(err, saveErr)
			}
			s.mu.Lock()
		}
	}
	c.startFailures++
	c.signal()
	s.mu.Unlock()
	return err
}

// startCacheMounts is openCacheMounts as a start calls it, without s.mu; a
// variable only so tests can hold a start there.
var startCacheMounts = openCacheMounts

// startLease is engineLease as a start takes it; a variable only so tests
// can hold a start where it gives the lease back.
var startLease = func() (io.Closer, error) {
	f, err := engineLease()
	if err != nil {
		return nil, err
	}
	return f, nil
}

// prepareStart is a start up to its run, everything that needs no runtime.
// Under s.mu it checks c, opens the start's sockets and mounts and claims c
// (Phase starting); without s.mu it opens c's cache mounts; under s.mu again
// it opens the log and console and saves the start intent. On an error it
// has closed what it opened, given c back its phase and recorded the failure
// (failedStart before the claim, unclaim after it).
func (s *dockerEngine) prepareStart(c *dockerContainer, viewer string) (_ *preparedStart, err error) {
	claimed := false
	defer func() {
		if err != nil && !claimed {
			err = s.failedStart(c, err)
		}
	}()
	// Before s.mu (a check waits up to proxyProbeTimeout): the proxies the
	// create injected that do not answer now are left out of this start. The
	// plan's proxy fields are written only at create.
	proxyDown := c.Cache.unreachableProxies(dependencyProxies.up)
	s.mu.Lock()
	if c.removed || c.Phase == "removing" {
		s.mu.Unlock()
		return nil, fail(404, "container removed")
	}
	if c.busy() {
		s.mu.Unlock()
		return nil, fail(304, "already started")
	}
	if c.RootFSBinding != nil {
		s.mu.Unlock()
		return nil, fail(409, "previous writable rootfs attachment needs worker recovery")
	}
	if c.BridgeGeneration != nil {
		s.mu.Unlock()
		return nil, fail(409, "previous named network sandbox needs worker recovery")
	}
	namedPrimary := c.NetworkID != ""
	bridgeEnabled := s.namedNetworks[c.NetworkID].secondaryBridge()
	jobParent, err := s.requestedJobParent(c.Config, c.NetworkID)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	// A persisted container may be restarted on a differently sized worker.
	if err := validateDockerCPUSet(c.Config.HostConfig.CpusetCpus); err != nil {
		grouped := c.CPUGrouped
		s.mu.Unlock()
		if grouped {
			return nil, fail(409, "CPU group placement is unavailable. Restart the worker to reconcile the group. "+err.Error())
		}
		return nil, fail(400, err.Error())
	}
	socket, closeSocket, err := s.openCleanupSocket(c)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	engineSocket, closeEngineSocket, err := s.openEngineSocket(c)
	if err != nil {
		s.mu.Unlock()
		closeSocket()
		return nil, err
	}
	// From here every path that closes the cleanup socket closes both.
	if closeCleanup := closeSocket; engineSocket != "" {
		closeSocket = func() { closeEngineSocket(); closeCleanup() }
	}
	pol := s.cachePolicy.get()
	// A plan an older engine made has no tier of its own yet, or an older
	// table's exclusive kinds.
	c.Cache.applyCurrentRules(pol)
	creator, err := s.creatorHoldLocked(c.CreatedBy, viewer, c.BindRoots)
	if err != nil {
		s.mu.Unlock()
		closeSocket()
		return nil, err
	}
	files, mounts, aliasPins, err := s.openMountsWith(c.Config, containerVolumeRules(pol, c.Config, c.Cache, c.CreatedBy), false,
		mountSockets{cleanup: socket, engine: engineSocket, bindRoots: c.delegatedBindRoots(), extraBindRoots: c.ExtraBindRoots, creator: creator}, filepath.Join(c.dir(), "shim"))
	if err != nil {
		s.mu.Unlock()
		closeSocket()
		return nil, err
	}
	held := &heldBinds{byTarget: mountFiles(files, mounts)}
	// The claim. From here c is busy, so nothing changes what this start
	// uses while s.mu is free below: stop, remove and prune wait or refuse, a
	// second start is 304, a network change 409, a new docker cp pin is
	// refused. Only in memory (the start intent below is its record), and no
	// signal: nothing a waiter waits for has happened yet. The sockets, the
	// creator's hold and the mounts above stay in the one section, as the
	// creator's descriptors stay open only while s.mu is held.
	before := startBefore{phase: c.Phase, started: c.Started, finished: c.Finished, exit: c.Exit, oomKilled: c.OOMKilled}
	c.Phase = "starting"
	claimed = true
	plan, shimRoot := c.Cache, filepath.Join(c.dir(), "shim")
	s.mu.Unlock()
	// Replay the create-time decision; never recompute it. The unit locks and
	// pinned store directories stay open until the container exits. Without
	// s.mu: in the churn2000 profiles it was 3.81 s of the 4.18 s of CPU that
	// start spent under the lock (reader views' overlay mounts and mkdirs),
	// and start's unlock was 87 % of all the engine's mutex wait. It also
	// waits up to sharedPinWait for each busy unit lock and makes a writer's
	// dirty-mark fsync. It cannot fail: what it cannot attach it skips.
	caches := startCacheMounts(plan, shimRoot)
	s.mu.Lock()
	// unclaim gives c back the phase it had before the claim, after a failure
	// below, with the failure (giveBackLocked); the rest of the record stays
	// as it is now: another path may have saved c while s.mu was free (docker
	// cp's saveArchiveRootFS), from the live record, so with Phase starting.
	// A retained container is saved again, or the next boot would report a
	// run that never happened as dead (recover); an AutoRemove one is removed
	// by start's deferred handler. Whoever saw c busy is woken: a stop or a
	// forced remove by the signal. No exit is coming: the exit receipt stays
	// for the next exit, which a next-exit wait waits for; a not-running wait
	// or a follower that saw c busy sees it no longer busy at the signal and
	// answers with what c has now (awaitExit), and an attach taken before the
	// claim ends (startFailures).
	// abandon ends the start after a failure below: called with s.mu held, it
	// returns with s.mu free. The cache views go while c is still claimed, and
	// only then is c given back (unclaim). Their release unmounts and removes
	// by path (shim/cow-<scope>-<unit>), so once c is free a second start of
	// it (an AutoRemove container takes no lifecycle lock) could mount its own
	// views at the same paths, and this release would detach them and delete
	// their upper directories under that start, whose binds would then name
	// what a detached view's descriptor names: the guest's root. A forced
	// remove woken by the unclaim could also move c's directory, views and
	// all, to retired/ before they were unmounted. s.mu is free while they go,
	// as it is while they are mounted: each umount waits for the kernel's
	// namespace lock.
	//
	// Keeping c claimed (Phase "starting") while writing the restored record
	// under c.saveMu off s.mu serializes this write with concurrent docker cp
	// saves (saveArchiveRootFS) and prevents a second start or forced remove
	// from observing c free until its restored state is durable on disk.
	abandon := func(err error) error {
		s.mu.Unlock()
		caches.release()
		c.saveMu.Lock()
		s.mu.Lock()
		needSave := !c.Config.HostConfig.AutoRemove
		var snap dockerRecord
		var dir string
		if needSave {
			snap = c.dockerRecord.cloneForSave()
			snap.Phase, snap.Started, snap.Finished, snap.Exit, snap.OOMKilled = before.phase, before.started, before.finished, before.exit, before.oomKilled
			snap.recordStartFailure(err)
			dir = c.dir()
		}
		s.mu.Unlock()
		if needSave {
			if saveErr := snap.saveIn(dir); saveErr != nil {
				err = errors.Join(err, saveErr)
			}
		}
		s.mu.Lock()
		c.giveBackLocked(before, err)
		c.signal()
		s.mu.Unlock()
		c.saveMu.Unlock()
		return err
	}
	caches.env = withoutProxies(caches.env, proxyDown)
	// The attachment's descriptors close with the start's own; release()
	// (on every failure below, before c is given back, and after the
	// container exits) first tears down its copy-on-write views, then drops
	// its holds and pins.
	caches.adopt(aliasPins)
	files = append(files, caches.files...)
	mounts = append(mounts, caches.mounts...)
	if m := dockerEnvMount(c.Config); m != nil {
		mounts = append(mounts, m)
	}
	for kind, reason := range caches.skipped {
		s.metrics.cache.skip(c.Cache.storeScope(kind), kind, reason)
	}
	if c.Cache != nil {
		for kind, st := range c.Cache.Tools {
			if _, gone := caches.skipped[kind]; gone || st.Mode == "skipped" {
				continue
			}
			access := caches.access[kind]
			if access == "" {
				access = accessReadWrite
			}
			s.metrics.cache.attached(c.Cache.storeScope(kind), kind, access)
		}
	}
	f, err := os.OpenFile(c.logPath(), os.O_APPEND|os.O_WRONLY, 0)
	if err == nil && c.LogError != "" {
		// A previous failed write may have left bytes beyond the last complete
		// frame. Remove that suffix before this generation can append.
		err = f.Truncate(c.outputBytes)
		if err != nil {
			f.Close()
		}
	}
	if err != nil {
		err = abandon(err)
		closeSocket()
		closeMounts(files)
		return nil, err
	}
	var console *dockerPID1
	if c.Config.captureRawOutput() || c.StandIn != "" {
		console, err = newDockerPID1(s.execPipeDir, c.Config)
		if err != nil {
			err = abandon(err)
			closeSocket()
			f.Close()
			closeMounts(files)
			return nil, err
		}
		if c.StandIn != "" {
			// The engine's launcher, not the image's command
			// (docker_standin_linux.go).
			console.command = standInArgv(c)
		}
	}
	// Release s.mu before acquiring c.saveMu (lock order: c.saveMu -> s.mu)
	// so the start intent record write/fsync never holds the global engine lock.
	s.mu.Unlock()
	c.saveMu.Lock()
	s.mu.Lock()
	// Taken now, after s.mu was free, so that restoring it keeps what was
	// saved meanwhile. Phase is starting since the claim.
	previous := c.dockerRecord
	c.CacheSkipped = caches.skipped
	c.CacheAccess = caches.access
	c.CacheGoView = nil
	if caches.goView != nil {
		v := *caches.goView
		v.store = nil
		c.CacheGoView = &v
	}
	c.CacheProxy = proxyDown
	c.OOMKilled = false
	c.PressureKill = ""
	c.Failure = ""
	c.RuntimeID = ""
	c.Finished = time.Time{}
	c.Started = time.Time{}
	c.Exit = 0
	// This start is what a restart due at the next engine start would do.
	c.Interrupted = false
	noteVolumesWritten(c.volumeRefs())
	startSnap, startDir := c.dockerRecord.cloneForSave(), c.dir()
	s.mu.Unlock()
	err = startSnap.saveStartIntentIn(startDir)
	s.mu.Lock()
	if err != nil {
		c.dockerRecord = previous
		s.mu.Unlock()
		c.saveMu.Unlock()
		s.mu.Lock()
		err = abandon(err)
		closeSocket()
		f.Close()
		closeMounts(files)
		if console != nil {
			_ = console.finish(context.Background())
		}
		return nil, err
	}
	c.console = console
	c.binds = held // until the exit below, before its files close
	c.generationLogError = ""
	write, sealLog := s.appendDockerOutput(c, f, c.outputBytes)
	ctx, cancel := context.WithCancel(context.Background())
	c.signal()
	s.mu.Unlock()
	c.saveMu.Unlock()
	return &preparedStart{
		closeSocket: closeSocket, caches: caches, files: files, mounts: mounts, log: f, console: console,
		jobParent: jobParent, namedPrimary: namedPrimary, bridgeEnabled: bridgeEnabled, held: held,
		write: write, sealLog: sealLog, ctx: ctx, cancel: cancel, before: before,
	}, nil
}

// mutateDockerOCISpec applies Micropod's OCI spec edits (what CRI cannot ask
// for) onto record.Spec in memory, validating that record matches (podID, id).
func mutateDockerOCISpec(record *containers.Container, podID, id string, config dockerConfig, jobParent string, console *dockerPID1, unset []string) error {
	if record.GetID() != id || record.GetSandbox() != podID ||
		record.GetSpec().GetTypeUrl() != dockerExecSpecType {
		return errors.New("containerd OCI spec does not match the owned CRI container")
	}
	var err error
	if config.HostConfig.Privileged {
		record.Spec.Value, err = specWithPrivileged(record.Spec.Value)
		if err != nil {
			return fmt.Errorf("configure OCI cgroup namespace: %w", err)
		}
	}
	if len(config.HostConfig.Tmpfs) != 0 {
		record.Spec.Value, err = config.specWithTmpfs(record.Spec.Value)
		if err != nil {
			return fmt.Errorf("configure OCI tmpfs: %w", err)
		}
	}
	if len(config.HostConfig.Ulimits) != 0 {
		record.Spec.Value, err = config.specWithUlimits(record.Spec.Value)
		if err != nil {
			return fmt.Errorf("configure OCI rlimits: %w", err)
		}
	}
	// --shm-size and --init (docker_init_linux.go), before the console
	// wraps the process.
	if config.needsOCISpec() {
		record.Spec.Value, err = config.specWithShmAndInit(record.Spec.Value)
		if err != nil {
			return fmt.Errorf("configure OCI shm and init: %w", err)
		}
	}
	if jobParent != "" {
		record.Spec.Value, err = specWithJobParent(record.Spec.Value, jobParent, id)
		if err != nil {
			return fmt.Errorf("configure OCI job parent: %w", err)
		}
	}
	if console != nil {
		record.Spec.Value, err = console.spec(record.Spec.Value)
		if err != nil {
			return fmt.Errorf("configure OCI console: %w", err)
		}
	}
	// Last, so a bare TERM unsets the console's TERM=xterm too, as dockerd's.
	if len(unset) != 0 {
		record.Spec.Value, err = specWithoutEnv(record.Spec.Value, unset)
		if err != nil {
			return fmt.Errorf("configure OCI environment: %w", err)
		}
	}
	return nil
}

// installDockerOCI edits the OCI spec CRI wrote for the container: what CRI
// cannot ask for. unset are the variables its process must not have
// (envUnset of its request's and its cache plan's environment).
func (n node) installDockerOCI(ctx context.Context, podID, id string, config dockerConfig, jobParent string, console *dockerPID1, unset []string) error {
	// CRI creates this owned container in k8s.io. The task service reads the
	// OCI spec from container metadata when CRI subsequently starts the task.
	ctx = metadata.AppendToOutgoingContext(ctx, "containerd-namespace", dockerRuntimeNamespace)
	response, err := n.containers.Get(ctx, &containers.GetContainerRequest{ID: id})
	if err != nil {
		return fmt.Errorf("read owned OCI spec: %w", err)
	}
	record := response.GetContainer()
	if err := mutateDockerOCISpec(record, podID, id, config, jobParent, console, unset); err != nil {
		return err
	}
	_, err = n.containers.Update(ctx, &containers.UpdateContainerRequest{
		Container:  &containers.Container{ID: id, Spec: record.Spec},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"spec"}},
	})
	if err != nil {
		return fmt.Errorf("install owned OCI spec: %w", err)
	}
	return nil
}

func (s *dockerEngine) removeLocked(c *dockerContainer) error {
	finalize, err := s.retireContainerLocked(c)
	if err != nil {
		return err
	}
	return finalize()
}

// retireContainerLocked detaches c from the engine and atomically renames its
// state directory into retired/ while s.mu is held. The returned finalize
// function runs directory fsyncs and recursive cleanup after s.mu is released
// so disk syncs and directory unlinks never stall unrelated API requests.
func (s *dockerEngine) retireContainerLocked(c *dockerContainer) (finalize func() error, err error) {
	finalize, _, err = s.retireContainerForReclaimLocked(c, false)
	return finalize, err
}

func (s *dockerEngine) retireContainerForReclaimLocked(c *dockerContainer, allowDeferSync bool) (finalize func() error, finalizeAfterReclaim func(committed bool) error, err error) {
	if c.RootFSBinding != nil {
		return nil, nil, fail(409, "previous writable rootfs attachment needs worker recovery")
	}
	if c.BridgeGeneration != nil {
		return nil, nil, fail(409, "previous named network sandbox needs worker recovery")
	}
	defer func() {
		if err == nil && c.RootFS == nil {
			s.containerEvent(c, "destroy", nil)
		}
	}()
	// Retire the catalog entry atomically. An already attached log reader
	// retains its open inode while the next boot can finish any interrupted unlink.
	retired := filepath.Join(dockerStateRoot, "retired", c.ID)
	containersDir := filepath.Dir(c.dir())
	if err := os.Rename(c.dir(), retired); err != nil {
		return nil, nil, err
	}
	c.Phase = "removing"
	delete(s.containers, c.ID)
	s.imageUses.note(c.ImageID)
	s.unindexContainerNameLocked(c, c.Name)
	c.removed = true
	c.cancelRestartLocked()
	dropped := s.volumeRemovalLocked()
	s.dropAnonymousVolumesLocked(c, dropped)
	copyUpLocks.Delete(c.ID)
	s.dropContainerExecsLocked(c)
	if c.ownsFamily() {
		// What its socket created goes with it (docker_family_linux.go). A
		// removal on exit does not wait for it; every answer that c is
		// removed (remove, a wait for removal) does (awaitFamily), for the
		// first reaping of the containers, networks and volumes only. The
		// family's image names go after it, and what that leaves is retried,
		// in the background.
		c.reaped = make(chan struct{})
		go func() {
			err := s.reapFamilyResources(context.Background(), c.ID)
			close(c.reaped)
			err = errors.Join(err, s.reapFamilyImages(context.Background(), c.ID))
			s.retryReap(context.Background(), c.ID, err)
		}()
	}
	// Set before the signal: a waiter woken by it finds it (awaitFamily).
	finalized := make(chan struct{})
	c.finalized = finalized
	c.signal()
	autoRemove := c.Config.HostConfig.AutoRemove
	hasRootFS := c.RootFS != nil
	// When retiring a container with a durable rootfs on the same full-journal
	// ext4 device as containerd's meta.db, snapshots.Remove's meta.db fdatasync
	// forces a full jbd2 commit strictly after our os.Rename(containers/id ->
	// retired/id) (and any removed anonymous volume renames on the same OS disk)
	// and before containerd GC can remove the snapshot files. Piggybacking onto
	// that commit eliminates a redundant ~38 ms pre-remove jbd2 flush; if
	// snapshots.Remove did not commit (e.g. snapshot already NotFound), we fall
	// back to syncDirs before discarding volume trash and closing finalized.
	if allowDeferSync && hasRootFS && s.node.snapshots != nil && canElideRootFSRetireCommit(containersDir) &&
		(!dropped.needsSync() || sameJournaledExt4Device(containersDir, filepath.Join(volumeStore, "volumes"))) {
		var closeOnce sync.Once
		return nil, func(committed bool) error {
			defer closeOnce.Do(func() { close(finalized) })
			var syncErr error
			if !committed {
				if dropped.needsSync() {
					syncErr = syncHookedDirs(syncRecordDir, syncDir,
						filepath.Join(volumeStore, "volume-meta"),
						filepath.Join(volumeStore, "volumes"),
						containersDir,
						filepath.Dir(retired))
				} else {
					syncErr = syncDirs(containersDir, filepath.Dir(retired))
				}
			}
			if dropped.needsSync() {
				dropped.discardAsync()
			} else if dErr := dropped.commit(false); dErr != nil {
				syncErr = errors.Join(syncErr, dErr)
			}
			return syncErr
		}, nil
	}
	return func() error {
		// Every answer that c is removed waits for this (awaitFamily),
		// whoever removed it: closed however finalize ends, a panic included.
		defer close(finalized)
		if autoRemove && !hasRootFS {
			return errors.Join(removeAllParallel(retired), dropped.commit(false))
		}
		if dropped.needsSync() {
			// Coalesce container-retirement and anonymous-volume directory syncs
			// into a single ext4 journal commit on the OS disk while keeping
			// volume-meta/volumes first when syncRecordDir is hooked in tests.
			var err error
			if hasRootFS {
				err = syncHookedDirs(syncRecordDir, syncDir,
					filepath.Join(volumeStore, "volume-meta"),
					filepath.Join(volumeStore, "volumes"),
					containersDir,
					filepath.Dir(retired))
			} else {
				err = errors.Join(
					syncHookedDirs(syncRecordDir, syncDir,
						filepath.Join(volumeStore, "volume-meta"),
						filepath.Join(volumeStore, "volumes"),
						containersDir),
					removeAllParallel(retired))
			}
			dropped.discardAsync()
			return err
		}
		if hasRootFS {
			// Commit both sides of the rename before deleting the snapshot. A
			// crash must leave a tombstone, never a live record with a lost layer.
			return errors.Join(syncDirs(containersDir, filepath.Dir(retired)), dropped.commit(false))
		}
		return errors.Join(syncDir(containersDir), removeAllParallel(retired), dropped.commit(false))
	}, nil, nil
}
func (s *dockerEngine) stop(ctx context.Context, c *dockerContainer, timeout int64, action string) error {
	return s.stopWith(ctx, c, timeout, action, 0)
}

// stopWith is stop sending signal first (`docker stop --signal`) in place of
// c's stop signal; 0 sends c's.
func (s *dockerEngine) stopWith(ctx context.Context, c *dockerContainer, timeout int64, action string, signal unix.Signal) error {
	s.thawForStop(ctx, c)
	s.mu.Lock()
	// Asked for: no restart policy starts c again after this exit, nor at
	// the next engine start.
	c.manualStop = true
	c.cancelRestartLocked()
	droppedRestart := s.dropRestartDueLocked(c)
	if droppedRestart {
		s.mu.Unlock()
		if err := s.saveContainerRecord(c); err != nil {
			log.Printf("save Docker container %s: %v", c.ID, err)
		}
		s.mu.Lock()
	}
	// Starting and running share the same exit count. A replacement can start
	// before this waiter observes the original runtime's exit notification.
	exits := c.Exits
	requested := false
	for c.Exits == exits && c.busy() {
		id, changed := c.RuntimeID, c.changed
		var killDone chan struct{}
		if !requested && id != "" && action == "kill" && timeout == 0 {
			if pending := c.killEventDone; pending != nil {
				s.mu.Unlock()
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-pending:
				}
				s.mu.Lock()
				continue
			}
			killDone = make(chan struct{})
			c.killEventDone = killDone
		}
		s.mu.Unlock()
		if !requested && id != "" {
			if err := s.requestContainerStop(ctx, c, id, timeout, signal, killDone); err != nil {
				return err
			}
			requested = true
		}
		_, waitSpan := lifecycleStep(ctx, "stop.wait_exit")
		var waitErr error
		select {
		case <-ctx.Done():
			waitErr = ctx.Err()
		case <-changed:
		}
		endStep(waitSpan, waitErr)
		if waitErr != nil {
			return waitErr
		}
		s.mu.Lock()
	}
	if requested && c.Exits != exits && action == "stop" {
		s.containerEvent(c, "stop", nil)
	}
	s.mu.Unlock()
	return nil
}

func (s *dockerEngine) requestContainerStop(ctx context.Context, c *dockerContainer, id string, timeout int64, sig unix.Signal, killDone chan struct{}) error {
	if killDone != nil {
		// Exit publication is waiting for this response. A stalled CRI RPC
		// must not hold the container in its running phase indefinitely.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
	}
	// The stop's own signal, else c's (--stop-signal, compose's stop_signal),
	// goes first; CRI's stop sends the image's.
	if sig == 0 {
		sig = c.stopSignal()
	}
	if sig != 0 && killDone == nil && timeout > 0 {
		sigCtx, sigSpan := lifecycleStep(ctx, "stop.signal")
		exited := s.stopWithSignal(sigCtx, c, id, sig, timeout)
		endStep(sigSpan, nil)
		if exited {
			return nil
		}
		timeout = 0
	}
	criCtx, criSpan := lifecycleStep(ctx, "stop.cri_stop")
	_, err := s.node.runtime.StopContainer(criCtx, &cri.StopContainerRequest{ContainerId: id, Timeout: timeout})
	endStep(criSpan, err)
	if killDone != nil {
		s.mu.Lock()
		if err == nil {
			s.containerEvent(c, "kill", map[string]string{"signal": "9"})
		}
		c.killEventDone = nil
		close(killDone)
		s.mu.Unlock()
	}
	return err
}

// awaitFamily waits, once c is removed, until its removal is on the disk
// (c.finalized), so that a crash after the answer never brings back the
// volumes it took, and until the containers, networks and volumes its
// delegated socket created are gone too (c.reaped), so that the next job of
// the same compose project finds the names free when it learns c is gone;
// false when ctx ends first. The family's image names go afterwards: no
// other job sees them (reapFamilyImages). Every
// answer that c is removed waits here: the remove that removed it, one that
// found it removed by its exit or another request, and a wait for removal
// (`docker run --rm`). It takes s.mu only to read the channels.
func (s *dockerEngine) awaitFamily(ctx context.Context, c *dockerContainer) bool {
	s.mu.Lock()
	finalized, reaped := c.finalized, c.reaped
	if !c.removed {
		finalized, reaped = nil, nil
	}
	s.mu.Unlock()
	for _, done := range []chan struct{}{finalized, reaped} {
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

func (s *dockerEngine) remove(ctx context.Context, c *dockerContainer, force bool) error {
	recoveredBinding := false
	for {
		c.saveMu.Lock()
		s.mu.Lock()
		if c.removed {
			// Removed meanwhile: on its exit (AutoRemove) or by another
			// request. This answer, too, waits for its family.
			s.mu.Unlock()
			c.saveMu.Unlock()
			s.awaitFamily(ctx, c)
			return nil
		}
		if !c.busy() {
			if b := c.RootFSBinding; b != nil && b.AttachAcknowledged && !recoveredBinding {
				// An acknowledged attachment left behind after a transient save
				// failure at exit (such as ENOSPC on a full OS disk) can be
				// verified and cleared in-boot once space returns; an
				// unacknowledged attachment still waits for a reboot fence.
				binding := *b
				recoveredBinding = true
				s.mu.Unlock()
				c.saveMu.Unlock()
				if err := s.node.cleanupDockerRootFSBinding(ctx, binding, true); err == nil {
					c.saveMu.Lock()
					s.mu.Lock()
					if !c.removed && !c.busy() && c.RootFSBinding != nil && *c.RootFSBinding == binding {
						prev := c.RootFSBinding
						c.RootFSBinding = nil
						snap, dir := c.dockerRecord.cloneForSave(), c.dir()
						s.mu.Unlock()
						if err := snap.saveIn(dir); err != nil {
							s.mu.Lock()
							c.RootFSBinding = prev
							s.mu.Unlock()
						}
					} else {
						s.mu.Unlock()
					}
					c.saveMu.Unlock()
				}
				continue
			}
			finalize, finishAfterReclaim, err := s.retireContainerForReclaimLocked(c, true)
			s.mu.Unlock()
			c.saveMu.Unlock()
			if err == nil && finalize != nil {
				_, syncSpan := lifecycleStep(ctx, "container.retire_sync")
				err = finalize()
				endStep(syncSpan, err)
			}
			if err != nil && finishAfterReclaim != nil {
				_ = finishAfterReclaim(false)
			}
			if err == nil && c.RootFS != nil {
				reclaimCtx, reclaimSpan := lifecycleStep(context.WithoutCancel(ctx), "rootfs.reclaim")
				_, reclaimErr := s.reclaimDockerRootFSWithCommit(reclaimCtx, c, filepath.Join(dockerStateRoot, "retired", c.ID), finishAfterReclaim)
				endStep(reclaimSpan, reclaimErr)
				if reclaimErr != nil {
					return reclaimErr
				}
				s.rwLayerSizes.delete(dockerRootFSKey(c.ID))
				osDiskReclaim.noteFreed(4 << 20)
				s.mu.Lock()
				s.containerEvent(c, "destroy", nil)
				s.mu.Unlock()
			} else if err == nil && finishAfterReclaim != nil {
				err = finishAfterReclaim(false)
			}
			if err == nil {
				if c.RuntimeID != "" {
					s.rwLayerSizes.delete(c.RuntimeID)
				}
				_, awaitSpan := lifecycleStep(ctx, "container.await_family")
				s.awaitFamily(ctx, c)
				endStep(awaitSpan, nil)
			}
			return err
		}
		if !force {
			s.mu.Unlock()
			c.saveMu.Unlock()
			return fail(409, "container is running")
		}
		c.forceRemoving = true
		s.mu.Unlock()
		c.saveMu.Unlock()
		stopCtx, stopSpan := lifecycleStep(ctx, "container.stop_for_remove")
		stopErr := s.stop(stopCtx, c, 0, "")
		endStep(stopSpan, stopErr)
		if stopErr != nil {
			s.mu.Lock()
			c.forceRemoving = false
			s.mu.Unlock()
			return stopErr
		}
	}
}
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if e != nil {
		return nil, fail(400, "invalid or oversized request body")
	}
	return b, nil
}
func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
func (c *dockerContainer) effectivePorts() portMap {
	if c.Phase != "running" || networkName(c.Config.HostConfig.NetworkMode) == "none" {
		return portMap{}
	}
	return c.Ports.withExposed(c.Config.ExposedPorts)
}

// dockerStatus maps internal engine phases onto valid Docker Engine API v1.47
// container states ("created", "running", "paused", "restarting", "removing",
// "exited", "dead"). Moby keeps a container in "created" (or "exited" on
// restart) until start transitions it directly into "running"; exposing the
// internal "starting" phase breaks stock clients such as testcontainers-go
// during concurrent Ryuk startup races.
// dockerListStatus is the Status of a container's row in GET
// /containers/json, as Docker words it ("Up 3 seconds", "Up 2 minutes
// (healthy)", "Exited (0) 2 minutes ago", "Created"). State, the field
// programs read, and inspect's State.Status stay dockerStatus.
func (c *dockerContainer) dockerListStatus(now time.Time) string {
	switch status := c.dockerStatus(); status {
	case "running":
		up := "Up " + dockerHumanDuration(now.Sub(c.Started))
		if h := c.Health; h != nil && h.Status != "" {
			health := h.Status
			if health == dockerHealthStarting {
				health = "health: starting"
			}
			up += " (" + health + ")"
		}
		return up
	case "exited":
		if c.Finished.IsZero() {
			return fmt.Sprintf("Exited (%d)", c.Exit)
		}
		return fmt.Sprintf("Exited (%d) %s ago", c.Exit, dockerHumanDuration(now.Sub(c.Finished)))
	case "paused":
		return "Up " + dockerHumanDuration(now.Sub(c.Started)) + " (Paused)"
	case "restarting":
		return fmt.Sprintf("Restarting (%d) %s ago", c.Exit, dockerHumanDuration(now.Sub(c.Finished)))
	case "created":
		return "Created"
	case "dead":
		return "Dead"
	case "removing":
		return "Removal In Progress"
	default:
		return status
	}
}

// dockerHumanDuration words d as Docker's ps does (go-units HumanDuration).
func dockerHumanDuration(d time.Duration) string {
	if seconds := int(d.Seconds()); seconds < 1 {
		return "Less than a second"
	} else if seconds == 1 {
		return "1 second"
	} else if seconds < 60 {
		return fmt.Sprintf("%d seconds", seconds)
	} else if minutes := int(d.Minutes()); minutes == 1 {
		return "About a minute"
	} else if minutes < 60 {
		return fmt.Sprintf("%d minutes", minutes)
	} else if hours := int(math.Round(d.Hours())); hours == 1 {
		return "About an hour"
	} else if hours < 48 {
		return fmt.Sprintf("%d hours", hours)
	} else if hours < 24*7*2 {
		return fmt.Sprintf("%d days", hours/24)
	} else if hours < 24*30*2 {
		return fmt.Sprintf("%d weeks", hours/24/7)
	} else if hours < 24*365*2 {
		return fmt.Sprintf("%d months", hours/24/30)
	}
	return fmt.Sprintf("%d years", int(d.Hours())/24/365)
}

func (c *dockerContainer) dockerStatus() string {
	switch {
	case c.Phase == "starting":
		if c.Exits > 0 {
			return "exited"
		}
		return "created"
	case c.Phase == "running" && c.paused:
		return "paused"
	case c.Phase == "exited" && c.restartPending != nil:
		return "restarting"
	}
	return c.Phase
}

func (c *dockerContainer) inspect() map[string]any {
	network := networkName(c.Config.HostConfig.NetworkMode)
	config := c.Config
	// The names the create unset show bare, in place of the image's value,
	// as on dockerd; the engine's own field does not show.
	config.Env = mergeEnv(mergeEnv(c.ImageEnv, append(slices.Clone(c.Config.Env), c.Config.unsetEnv(nil)...)), withoutProxies(c.Cache.env(c.CacheSkipped), c.CacheProxy))
	config.UnsetEnv = nil
	config.HostConfig.LogConfig = config.HostConfig.LogConfig.withDefault()
	config.Hostname = c.hostname()
	if config.HostConfig.RestartPolicy.Name == "" {
		config.HostConfig.RestartPolicy.Name = "no"
	}
	if config.HostConfig.ShmSize == 0 {
		config.HostConfig.ShmSize = dockerShmDefault
	}
	// The engine's own record of what --volumes-from gave: no Docker field.
	config.InheritedVolumes = nil
	// Running while restarting too, as dockerd's State.Running.
	state := map[string]any{"Status": c.dockerStatus(), "Running": c.Phase == "running" || c.restartPending != nil, "Paused": c.Phase == "running" && c.paused, "Restarting": c.restartPending != nil, "Dead": c.Phase == "dead", "OOMKilled": c.OOMKilled, "Pid": 0, "ExitCode": c.Exit, "StartedAt": formatTime(c.Started), "FinishedAt": formatTime(c.Finished), "Error": c.stateError(), "LogError": c.LogError}
	if c.Health != nil {
		state["Health"] = c.Health.snapshot()
	}
	var cmdPath string
	var cmdArgs []string
	argv := append(append([]string(nil), config.Entrypoint...), config.Cmd...)
	if len(argv) > 0 {
		cmdPath = argv[0]
		if len(argv) > 1 {
			cmdArgs = argv[1:]
		} else {
			cmdArgs = []string{}
		}
	}
	v := map[string]any{"Id": c.ID, "Name": "/" + c.Name, "Created": formatTime(c.Created), "Path": cmdPath, "Args": cmdArgs, "Image": c.ImageID, "Config": config, "HostConfig": config.HostConfig, "Driver": "overlayfs", "Platform": "linux", "RestartCount": c.RestartCount,
		"State":           state,
		"NetworkSettings": map[string]any{"Ports": c.effectivePorts(), "IPAddress": c.IP, "Networks": map[string]any{network: map[string]any{"IPAddress": c.IP, "NetworkID": c.NetworkID, "Aliases": c.Config.Aliases}}},
		"Mounts":          c.mountList()}
	if c.Cache != nil {
		mc := map[string]any{"scope": c.Cache.Scope, "uid": c.Cache.UID, "tools": c.cacheToolStates()}
		if c.Cache.Reason != "" {
			mc["reason"] = c.Cache.Reason
		}
		if c.Cache.Trust != "" {
			mc["trust"] = c.Cache.Trust
		}
		if c.Cache.TrustFrom != "" {
			mc["trustFrom"] = c.Cache.TrustFrom
		}
		if c.Cache.PolicyDigest != "" {
			// The policy the plan was decided under (create), not the one
			// in force now: a later hot-apply does not rewrite it.
			mc["policyDigest"] = c.Cache.PolicyDigest
		}
		if len(c.Cache.Proxy) > 0 {
			// The create's decisions, with what the latest start left out.
			proxy := map[string]string{}
			for k, why := range c.Cache.Proxy {
				proxy[k] = why
			}
			for k, why := range c.CacheProxy {
				proxy[k] = why
			}
			mc["proxy"] = proxy
		}
		v["MicropodCache"] = mc
	}
	if len(c.GrantedVolumes) > 0 {
		v["MicropodVolumes"] = c.GrantedVolumes
	}
	return v
}

// cacheToolStates is the plan's per-tool decision as the latest start applied
// it: a tool that start had to leave out shows as skipped with its reason, and
// one it reached copy-on-write or read-only carries that access.
func (c *dockerContainer) cacheToolStates() map[string]cacheToolState {
	tools := map[string]cacheToolState{}
	for k, st := range c.Cache.Tools {
		if reason, gone := c.CacheSkipped[k]; gone {
			st = cacheToolState{Mode: "skipped", Path: st.Path, Reason: reason}
		} else if how := c.CacheAccess[k]; how != "" && st.Mode != "skipped" {
			st.Access = how
		}
		if k == "gobuild" && st.Mode != "skipped" {
			st.View = c.CacheGoView
		}
		tools[k] = st
	}
	return tools
}

// mountList is Docker's inspect Mounts: the request's mounts, then the cache
// binds the latest start used.
func (c *dockerContainer) mountList() []map[string]any {
	list := []map[string]any{}
	user, _ := c.Config.mounts()
	for _, m := range user {
		e := map[string]any{"Type": m.Type, "Source": m.Source, "Destination": m.Target, "RW": !m.ReadOnly, "Mode": "", "Propagation": "rprivate"}
		if m.Type == "volume" {
			e["Name"], e["Driver"], e["Source"] = m.Source, "local", volumePath(m.Source)
			if sub := m.subpath(); sub != "" {
				e["Source"] = filepath.Join(volumePath(m.Source), sub)
			}
			if p, ok := sharedCachePath(m.Source); ok {
				e["Source"] = p
			}
		}
		list = append(list, e)
	}
	p := c.Cache
	if !p.attached() {
		return list
	}
	scopeUsed := false
	for _, st := range p.Stores {
		if _, gone := c.CacheSkipped[st.Kind]; !gone && p.Tools[st.Kind].Mode == "env" {
			scopeUsed = true
		}
	}
	for i, m := range p.Mounts {
		// A unit in "global" (shared L0) lives in that scope, not the plan's.
		scope := p.scopeFor(m.Scope)
		scopeDir := filepath.Join(cacheRoot, "scopes", scope)
		e := map[string]any{"Type": "volume", "Driver": "local", "Destination": m.Target, "RW": true, "Mode": "", "Propagation": "rprivate"}
		switch {
		case m.Shim:
			e["Type"], e["Source"] = "bind", filepath.Join(c.dir(), "shim", strconv.Itoa(i))
		case m.Kind == "":
			if !scopeUsed {
				continue
			}
			// Bound read-only; the units this start uses are bound over it.
			// A reader sees its own directory of their mount points instead.
			e["Name"], e["Source"], e["RW"] = "micropod-cache-"+scope, scopeDir, false
			if p.ReadOnly {
				e["Source"] = filepath.Join(c.dir(), "shim", "ro-scope-"+scope)
			}
		default:
			if _, gone := c.CacheSkipped[m.Kind]; gone {
				continue
			}
			var uid *uint32
			for _, st := range p.Stores {
				if st.Unit == m.Unit {
					uid = st.UID
				}
			}
			e["Name"], e["Source"] = "micropod-cache-"+scope+"-"+m.Kind, filepath.Join(scopeDir, cacheStoreSub(m.Kind, uid), m.Sub)
			if c.CacheAccess[m.Kind] == accessReadOnly && !m.File {
				e["RW"] = false
			}
		}
		list = append(list, e)
	}
	return list
}

// infoImages is immediately invalidated on every imageLock.generation() bump
// (pull, build, tag, load, delete), so a 60s fallback TTL matches
// imageMissCacheTTL and avoids repetitive CRI ListImages gRPC round-trips on
// frequent GET /info polling.
const infoImageCountTTL = 60 * time.Second

func (s *dockerEngine) loadInfoStatic() {
	s.infoStaticOnce.Do(func() {
		if s.workspace != "" {
			s.infoStatic.workspaceHash = fmt.Sprintf("io.micropod.workspace-sha256=%x", sha256.Sum256([]byte(s.workspace)))
		}
		if controllers, err := os.ReadFile("/sys/fs/cgroup/cgroup.subtree_control"); err == nil {
			s.infoStatic.cpuSharesOK = true
			s.infoStatic.cpuShares = slices.Contains(strings.Fields(string(controllers)), "cpu")
		}
		if release, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
			s.infoStatic.kernelVersion = strings.TrimSpace(string(release))
		}
		var sys unix.Sysinfo_t
		if unix.Sysinfo(&sys) == nil {
			s.infoStatic.memTotalOK = true
			s.infoStatic.memTotal = sys.Totalram * uint64(sys.Unit)
		}
		if privateRootless() {
			s.infoStatic.securityOptions = []string{"name=rootless", "name=no-new-privileges", "name=seccomp,profile=builtin"}
		} else {
			// Every container runs with no_new_privs and the runtime's default
			// seccomp profile, in a cgroup namespace of its own.
			s.infoStatic.securityOptions = []string{"name=seccomp,profile=builtin", "name=no-new-privileges", "name=cgroupns"}
		}
	})
}

type infoImagesSnapshot struct {
	count int
	gen   uint64
	at    time.Time
}

func (s *dockerEngine) cachedImageCount() int {
	if s.node.images == nil {
		return 0
	}
	gen := s.imageLock.generation()
	now := time.Now()
	if snap := s.infoImages.Load(); snap != nil && snap.gen == gen && now.Sub(snap.at) < infoImageCountTTL {
		return snap.count
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	listed, err := s.node.images.ListImages(ctx, &cri.ListImagesRequest{})
	cancel()
	if err != nil {
		return 0
	}
	n := len(listed.GetImages())
	s.infoImages.Store(&infoImagesSnapshot{count: n, gen: gen, at: time.Now()})
	return n
}

func (s *dockerEngine) info() map[string]any {
	s.loadInfoStatic()
	labels := make([]string, 0, 5)
	labels = append(labels, "io.micropod.instance="+os.Getenv("MICROPOD_CI_INSTANCE"))
	if s.infoStatic.workspaceHash != "" {
		labels = append(labels, s.infoStatic.workspaceHash)
	}
	if s.direct != nil {
		labels = append(labels, "io.micropod.published-path=macvlan")
	}
	// The platforms containers run on, and how linux/amd64 runs (or why not).
	labels = append(labels, "io.micropod.platforms="+strings.Join(enginePlatforms(), ","))
	emulation := currentEmulation()
	if emulation.available() {
		labels = append(labels, "io.micropod.amd64="+emulation.Emulator)
	} else {
		labels = append(labels, "io.micropod.amd64=unavailable")
	}
	info := map[string]any{
		"ID": os.Getenv("MICROPOD_CI_WORKER_ID"), "Name": "micropod", "OSType": "linux",
		"Architecture": "aarch64", "Driver": "overlayfs", "CgroupDriver": "cgroupfs",
		"CgroupVersion": "2", "DefaultRuntime": "crun", "ServerVersion": "micropod",
		"NCPU": runtime.NumCPU(), "Labels": labels,
		"LoggingDriver":   dockerDefaultLogDriver,
		"SecurityOptions": slices.Clone(s.infoStatic.securityOptions),
		"OperatingSystem": "Micropod", "OSVersion": "",
		// The guest's clock, the one event times are stamped with: compose's
		// foreground `up` subscribes to /events from it (since=SystemTime) and
		// refuses a daemon that reports none.
		"SystemTime": time.Now().Format(time.RFC3339Nano),
	}
	if emulation != nil {
		info["MicropodEmulation"] = emulation
	}
	if s.infoStatic.cpuSharesOK {
		info["CPUShares"] = s.infoStatic.cpuShares
	}
	if s.infoStatic.kernelVersion != "" {
		info["KernelVersion"] = s.infoStatic.kernelVersion
	}
	if s.infoStatic.memTotalOK {
		info["MemTotal"] = s.infoStatic.memTotal
	}
	s.mu.Lock()
	total, running, paused, stopped := len(s.containers), 0, 0, 0
	for _, c := range s.containers {
		switch {
		case c.Phase == "running" && c.paused:
			paused++
		case c.Phase == "running":
			running++
		case c.Phase == "exited" || c.Phase == "dead":
			stopped++
		}
	}
	s.mu.Unlock()
	info["Containers"], info["ContainersRunning"], info["ContainersPaused"], info["ContainersStopped"] = total, running, paused, stopped
	info["Images"] = s.cachedImageCount()
	return info
}
