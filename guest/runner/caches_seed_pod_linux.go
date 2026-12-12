package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/distribution/reference"
	"golang.org/x/sys/unix"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// The seed pod: a CRI pod the engine creates itself, in the scheduler's job
// namespace and with its ownership record (so the engine's start-up recovery
// retires one a crash left, as it retires any job's), never entered in the
// Docker API's container table, so no Docker call can inspect, exec into,
// attach to, copy into, label or kill it. It has loopback only (its pod
// network's interface is deleted before the container starts), the pinned
// toolchain's image by image ID, uid 64000, a read-only root filesystem, no
// capability, no new privileges, the runtime's default seccomp profile, a CPU
// quota at weight 1, 4 GiB and 4096 processes.

type seedMount struct {
	host, container string
	readonly        bool
}

type seedPodSpec struct {
	imageID       string
	env           []string
	mounts        []seedMount
	tmpfs         map[string]string
	cpus          int
	logDir        string
	relayBase     string
	relayFallback string
	// stagingRoot is statfs'd for the disk floor; outputDirs are what the
	// seed can write (seedOutputMeter).
	stagingRoot string
	outputDirs  []string
}

type seedPodResult struct {
	exitCode       int32
	killed         string // cpu, wall, frozen-out, disk, output, download, stopped, off, unpinned
	cpuSeconds     float64
	frozenSeconds  float64
	runningSeconds float64
	relayBytes     int64
	relayMisses    int64
	// relayNoCacheOnly: the dependency proxy answered a seed request
	// without saying it served it from its store alone.
	relayNoCacheOnly bool
}

// seedPodSpecFor is the seed pod of one batch: what it mounts from its
// staging directory (the request read-only, the view over the generations it
// builds on, its output), the helper binary, a private module cache for a
// modules batch (at the path jobs of the golang images use), tmpfs scratch,
// and the environment the helper starts with. The returned func closes the
// descriptors the mounts name.
func seedPodSpecFor(j *seedJob, set sealedSettings, staging string, view *os.File, relayBase string) (seedPodSpec, func(), error) {
	var files []*os.File
	closeAll := func() { closeMounts(files) }
	open := func(p string) (*os.File, error) {
		f, err := os.OpenFile(p, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err == nil {
			files = append(files, f)
		}
		return f, err
	}
	// The engine's own binary (/proc/self/exe is a magic link: opened, not
	// followed by name).
	self, err := os.Open("/proc/self/exe")
	if err != nil {
		return seedPodSpec{}, closeAll, err
	}
	files = append(files, self)
	in, err := open(filepath.Join(staging, "in"))
	if err != nil {
		closeAll()
		return seedPodSpec{}, closeAll, err
	}
	out, err := open(filepath.Join(staging, "out"))
	if err != nil {
		closeAll()
		return seedPodSpec{}, closeAll, err
	}
	spec := seedPodSpec{
		imageID: j.imageID, cpus: set.seedCPUs, logDir: filepath.Join(staging, "log"), stagingRoot: staging,
		outputDirs: []string{filepath.Join(staging, "upper"), filepath.Join(staging, "out"), filepath.Join(staging, "gomod"), filepath.Join(staging, "log")},
		env:        []string{"HOME=/seed/home", "TMPDIR=/tmp", "GOTOOLCHAIN=local", "GOENV=off"},
		mounts: []seedMount{
			{dockerMountFDPath(self), seedHelperPath, true},
			{dockerMountFDPath(in), "/seed/in", true},
			{dockerMountFDPath(view), "/seed/gocache", false},
			{dockerMountFDPath(out), "/seed/out", false},
		},
		tmpfs: map[string]string{"/tmp": "size=1g", "/seed/work": "size=1g", "/seed/home": "size=1g"},
	}
	if j.kind == "modules" {
		gomod, err := open(filepath.Join(staging, "gomod"))
		if err != nil {
			closeAll()
			return seedPodSpec{}, closeAll, err
		}
		spec.mounts = append(spec.mounts, seedMount{dockerMountFDPath(gomod), "/go/pkg/mod", false})
		spec.relayBase = relayBase
	}
	return spec, closeAll, nil
}

// seedMonitor watches a running seed pod (every interval): it freezes the pod's
// cgroup while the machine is busy and thaws it after seedThawWindow of
// quiet, and stops it at a limit: seedMaxCPUSeconds of CPU, seedMaxRunning
// of unfrozen time (frozen time never counts), seedMaxElapsed in all, the
// cache disk below its floor, or more than seedMaxOutput written; and as soon
// as the policy stops wanting its batch (unwanted: the store switched off, the
// toolchain unpinned), frozen or not.
type seedMonitor struct {
	q        *sealedSeeder
	set      sealedSettings
	interval time.Duration
	// busy and quiet decide freezing; swapped in tests.
	busy  func(seedCPUs float64) bool
	quiet func() bool
	// unwanted says why the policy no longer wants the batch ("" while it
	// does); nil asks nothing.
	unwanted func() string
	// limits, swapped in tests.
	maxCPU     float64
	maxRunning time.Duration
	maxElapsed time.Duration
	thaw       time.Duration
}

func newSeedMonitor(q *sealedSeeder, set sealedSettings, j *seedJob) *seedMonitor {
	// Checked ten times a second: a create or start that begins freezes
	// the seed within 100 ms (two atomic loads; the CPU and pressure figures
	// are the capacity sampler's, taken once a second). Measured with a
	// one-second check, a 32-wide burst that began while a seed ran took
	// 2-17 % longer than one that did not.
	m := &seedMonitor{q: q, set: set, interval: 100 * time.Millisecond, maxCPU: seedMaxCPUSeconds, maxRunning: seedMaxRunning, maxElapsed: seedMaxElapsed, thaw: seedThawWindow}
	m.busy = func(rate float64) bool { return q.busy(set, rate) }
	m.quiet = func() bool { return q.idle(set) }
	m.unwanted = func() string { return q.unwanted(j) }
	return m
}

// watch runs until done closes; kill stops the pod. It returns why it killed
// the pod ("" when it did not) and the CPU, frozen and running seconds.
func (m *seedMonitor) watch(cgroup string, done <-chan struct{}, kill func(), extra func() string) (killed string, cpu, frozen, running float64) {
	tick := time.NewTicker(m.interval)
	defer tick.Stop()
	begin := time.Now()
	last, lastAt := cgroupCPUSeconds(cgroup), time.Now()
	var isFrozen bool
	var quietSince, frozenAt time.Time
	var frozenTotal, runningTotal time.Duration
	runningFrom := time.Now()
	freeze := func(on bool) {
		v := "0"
		if on {
			v = "1"
		}
		if err := os.WriteFile(filepath.Join(cgroup, "cgroup.freeze"), []byte(v), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("sealed seed: freeze=%s %s: %v", v, cgroup, err)
		}
	}
	defer func() {
		if isFrozen {
			freeze(false)
		}
	}()
	stop := func(why string) {
		if isFrozen {
			freeze(false)
			isFrozen = false
		}
		if killed == "" {
			killed = why
			kill()
		}
	}
	for {
		select {
		case <-done:
			if isFrozen {
				frozenTotal += time.Since(frozenAt)
			} else {
				runningTotal += time.Since(runningFrom)
			}
			// The cgroup may be gone with the container: the last figure read.
			return killed, max(last, cgroupCPUSeconds(cgroup)), frozenTotal.Seconds(), runningTotal.Seconds()
		case <-tick.C:
		}
		now := time.Now()
		cur := max(last, cgroupCPUSeconds(cgroup))
		rate := 0.0
		if dt := now.Sub(lastAt).Seconds(); dt > 0 {
			rate = (cur - last) / dt
		}
		last, lastAt = cur, now
		if killed != "" {
			continue
		}
		running := runningTotal
		if !isFrozen {
			running += now.Sub(runningFrom)
		}
		switch {
		case cur > m.maxCPU:
			stop("cpu")
			continue
		case running > m.maxRunning:
			stop("wall")
			continue
		case now.Sub(begin) > m.maxElapsed:
			stop("frozen-out")
			continue
		}
		if why := extra(); why != "" {
			stop(why)
			continue
		}
		if m.unwanted != nil {
			if why := m.unwanted(); why != "" {
				stop(why)
				continue
			}
		}
		if !isFrozen {
			if m.busy(rate) {
				freeze(true)
				isFrozen, frozenAt, quietSince = true, now, time.Time{}
				runningTotal += now.Sub(runningFrom)
			}
			continue
		}
		if !m.quiet() {
			quietSince = time.Time{}
			continue
		}
		if quietSince.IsZero() {
			quietSince = now
		}
		if now.Sub(quietSince) >= m.thaw {
			freeze(false)
			isFrozen = false
			frozenTotal += now.Sub(frozenAt)
			runningFrom = now
		}
	}
}

// seedOutputMeter measures what a seed wrote: the bytes the writable parts
// of its staging directory (its view's upper, its output, its module cache,
// its log) take on disk, walked at most every interval, never through a
// mount and stopping once past the limit. What other work writes to the
// cache disk meanwhile does not count.
type seedOutputMeter struct {
	dirs  []string
	every time.Duration
	last  time.Time
	bytes uint64
}

func (m *seedOutputMeter) over(limit uint64) bool {
	if m.last.IsZero() || time.Since(m.last) >= m.every {
		m.last = time.Now()
		m.bytes = stagingTreeBytes(m.dirs, limit)
	}
	return m.bytes > limit
}

// stagingTreeBytes is the disk bytes of the files and directories below dirs on
// each one's own filesystem, counted until past stopAt.
func stagingTreeBytes(dirs []string, stopAt uint64) uint64 {
	var total uint64
	for _, d := range dirs {
		var root unix.Stat_t
		if unix.Lstat(d, &root) != nil {
			continue
		}
		_ = filepath.WalkDir(d, func(p string, e os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			var st unix.Stat_t
			if unix.Lstat(p, &st) != nil {
				return nil
			}
			if st.Dev != root.Dev {
				if e.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			total += uint64(st.Blocks) * 512
			if total > stopAt {
				return filepath.SkipAll
			}
			return nil
		})
		if total > stopAt {
			break
		}
	}
	return total
}

// cgroupCPUSeconds is a cgroup's usage_usec in seconds (0 when it is gone).
func cgroupCPUSeconds(cgroup string) float64 {
	b, err := os.ReadFile(filepath.Join(cgroup, "cpu.stat"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "usage_usec "); ok {
			n, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return n / 1e6
		}
	}
	return 0
}

// runSeedPod runs one seed pod to its exit and removes it.
func (n node) runSeedPod(ctx context.Context, spec seedPodSpec, mon *seedMonitor) (res seedPodResult, err error) {
	st, err := n.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: spec.imageID}})
	if err != nil {
		return res, err
	}
	if st.GetImage().GetId() != spec.imageID {
		return res, fmt.Errorf("image %s is not on the machine", spec.imageID)
	}
	p, err := n.newPod(ctx, "crun")
	if err != nil {
		return res, err
	}
	defer func() {
		if cleanErr := n.cleanup(p.id); cleanErr != nil {
			err = errors.Join(err, cleanErr)
		}
	}()
	// Loopback only: what the pod's network gave it goes before anything runs.
	if _, err := configurePodNetwork(ctx, n, p.pod, nil, ""); err != nil {
		return res, fmt.Errorf("take the seed pod off the network: %w", err)
	}
	var relay *seedRelay
	if spec.relayBase != "" {
		ns, err := n.podNetwork(ctx, p.pod)
		if err != nil {
			return res, err
		}
		relay, err = startSeedRelayWithFallback(ns, spec.relayBase, spec.relayFallback, seedMaxDownload)
		ns.Close()
		if err != nil {
			return res, fmt.Errorf("seed relay: %w", err)
		}
		defer relay.close()
	}
	cfg, pod := seedContainerConfig(spec, p.id)
	made, err := n.createImageContainer(ctx, &cri.CreateContainerRequest{PodSandboxId: p.pod, Config: cfg, SandboxConfig: pod})
	if err != nil {
		return res, err
	}
	id := made.GetContainerId()
	tmpfs := dockerConfig{HostConfig: dockerHost{Tmpfs: spec.tmpfs}}
	if err := n.installDockerOCI(ctx, p.pod, id, tmpfs, "", nil, nil); err != nil {
		return res, err
	}
	if _, err := n.runtime.StartContainer(ctx, &cri.StartContainerRequest{ContainerId: id}); err != nil {
		return res, err
	}
	cgroup := dockerRuntimeCgroup(dockerRuntimeCgroupRoot, "", id)
	floor := n.policyFloor()
	output := &seedOutputMeter{dirs: spec.outputDirs, every: 5 * time.Second}
	extra := func() string {
		var now unix.Statfs_t
		if unix.Statfs(spec.stagingRoot, &now) == nil && now.Bavail*uint64(now.Bsize) < floor {
			return "disk"
		}
		if output.over(seedMaxOutput + seedMaxDownload) {
			return "output"
		}
		if relay != nil && relay.over.Load() {
			return "download"
		}
		return ""
	}
	done := make(chan struct{})
	var killed atomic.Value
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		why, cpu, frozen, running := mon.watch(cgroup, done, func() {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if _, err := n.runtime.StopContainer(stopCtx, &cri.StopContainerRequest{ContainerId: id, Timeout: 0}); err != nil {
				log.Printf("sealed seed: stop %s: %v", id, err)
			}
		}, extra)
		killed.Store(why)
		res.cpuSeconds, res.frozenSeconds, res.runningSeconds = cpu, frozen, running
	}()
	code, _, followErr := n.follow(ctx, id, criLogSource{path: filepath.Join(spec.logDir, "seed.log")}, nil, true)
	// The cgroup's last figures before the pod goes.
	close(done)
	<-watched
	res.exitCode = code
	if why, _ := killed.Load().(string); why != "" {
		res.killed = why
	}
	if relay != nil {
		res.relayBytes, res.relayMisses, res.relayNoCacheOnly = relay.bytes.Load(), relay.misses.Load(), relay.noCacheOnly.Load()
	}
	if followErr != nil {
		if ctx.Err() != nil && res.killed == "" {
			res.killed = "stopped"
		}
		return res, followErr
	}
	return res, nil
}

// seedContainerConfig is the seed container and its pod's configuration:
// the image by ID, the helper as its command, uid 64000, a read-only root
// filesystem, no capability, no new privileges, the runtime's default
// seccomp profile, a CPU quota at the lowest weight, bounded memory and
// processes, the mounts of spec and nothing else.
func seedContainerConfig(spec seedPodSpec, podID string) (*cri.ContainerConfig, *cri.PodSandboxConfig) {
	var mounts []*cri.Mount
	for _, m := range spec.mounts {
		mounts = append(mounts, &cri.Mount{HostPath: m.host, ContainerPath: m.container, Readonly: m.readonly})
	}
	var envs []*cri.KeyValue
	for _, kv := range spec.env {
		k, v, _ := strings.Cut(kv, "=")
		envs = append(envs, &cri.KeyValue{Key: k, Value: v})
	}
	pod := podConfig(podID, spec.logDir)
	profile := pod.Linux.SecurityContext.Seccomp
	uid := &cri.Int64Value{Value: seedUID}
	cfg := &cri.ContainerConfig{
		Metadata: &cri.ContainerMetadata{Name: "seed"},
		Image:    &cri.ImageSpec{Image: spec.imageID},
		Command:  []string{seedHelperPath, seedHelperCommand, "run"},
		Envs:     envs, Mounts: mounts, WorkingDir: "/seed/work", LogPath: "seed.log", Labels: pod.Labels,
		Linux: &cri.LinuxContainerConfig{
			Resources: &cri.LinuxContainerResources{CpuPeriod: jobCPUPeriod, CpuQuota: int64(max(1, spec.cpus)) * jobCPUPeriod, CpuShares: 2,
				MemoryLimitInBytes: seedMemoryBytes, Unified: map[string]string{"pids.max": strconv.Itoa(seedPids)}},
			SecurityContext: &cri.LinuxContainerSecurityContext{
				RunAsUser: uid, RunAsGroup: uid, ReadonlyRootfs: true, NoNewPrivs: true, Seccomp: profile,
				Capabilities: &cri.Capability{DropCapabilities: []string{"ALL"}},
			},
		},
	}
	return cfg, pod
}

// policyFloor is the cache disk's free-space floor a running seed keeps: its
// reserve (cacheDiskReserve), under which the cache janitor evicts the
// projects' stores, so a seed is stopped before it would make the janitor.
func (n node) policyFloor() uint64 {
	pol := defaultCachePolicy()
	if sealedSeed != nil {
		pol = sealedSeed.engine.cachePolicy.get()
	}
	total, _, _ := statfsBytes(cacheRoot)
	return cacheDiskReserve(pol, total)
}

// resolvePinnedToolchain is the image ID of a toolchain the policy pins by
// digest: the local image CRI finds for that digest (pulled by digest when
// missing and pull is set). Its digest record is labelled pinned, which
// every Docker API removal path refuses (docker_image_delete_linux.go), so a
// job with the machine's socket cannot take the toolchain away.
func (n node) resolvePinnedToolchain(ctx context.Context, ref string, pull bool) (string, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", err
	}
	canonical, ok := named.(reference.Canonical)
	if !ok {
		return "", errors.New("not a digest reference")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	carrying := func() (*cri.Image, error) {
		st, err := n.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: canonical.String()}})
		if err != nil {
			return nil, err
		}
		if img := st.GetImage(); img.GetId() != "" && slices.Contains(img.GetRepoDigests(), canonical.String()) {
			return img, nil
		}
		return nil, nil
	}
	pullByDigest := func() error {
		if _, err := n.images.PullImage(ctx, &cri.PullImageRequest{Image: &cri.ImageSpec{Image: canonical.String()}}); err != nil {
			return fmt.Errorf("pull by digest: %w", err)
		}
		return imageSync.Sync()
	}
	img, err := carrying()
	if err != nil {
		return "", err
	}
	if img == nil {
		if !pull {
			return "", errors.New("not on the machine")
		}
		if err := pullByDigest(); err != nil {
			return "", err
		}
		if img, err = carrying(); err != nil {
			return "", err
		}
	}
	if img == nil {
		return "", errors.New("the image found does not carry the pinned digest")
	}
	storeCtx := imageMetadataContext(ctx)
	id, err := n.pinnedToolchainID(storeCtx, canonical, img)
	if err != nil && pull {
		// A job's docker load under imageNames shared can write the record
		// of the pinned name over the machine's (the pinned label stops a
		// removal, not a load), and CRI's index then says the name carries
		// the digest, so nothing above pulls. CRI's pull by digest writes
		// the record again at the digest's own content
		// (createOrUpdateImageReference) and indexes it: pull once, and
		// check again. A refusal is the caller's to report.
		moved := err
		if perr := pullByDigest(); perr != nil {
			return "", fmt.Errorf("%w (%v)", moved, perr)
		}
		if img, err = carrying(); err != nil {
			return "", err
		}
		if img == nil {
			return "", fmt.Errorf("%w, and after a pull by digest the image found does not carry the pinned digest", moved)
		}
		if id, err = n.pinnedToolchainID(storeCtx, canonical, img); err == nil {
			log.Printf("sealed gobuild: toolchain %s: %v; pulled it again by digest, and it is the pinned toolchain", canonical, moved)
		}
	}
	if err != nil {
		return "", err
	}
	if err := n.labelEmulatedImage(ctx, canonical.String(), map[string]string{"io.cri-containerd.pinned": "pinned"}); err != nil {
		return id, fmt.Errorf("hold the image against removal: %w", err)
	}
	return id, nil
}

// pinnedToolchainID is the image the pinned reference canonical runs, img
// being CRI's image for it. A record's name is only a name: the one CRI found
// must point at the pinned digest itself. Under imageNames shared a job's
// docker load writes whatever record names its archive gives (ctr's import
// takes io.containerd.image.name as it is), this one included, so a record
// named golang@sha256:<pin> could point at the job's own image, and every Go
// view of every container would read what that image's compiler seeded. With
// the content store at hand the image ID is the one that digest's own content
// runs (an index's linux/arm64 manifest's config), not CRI's index of the
// name, which may lag a record that just moved.
func (n node) pinnedToolchainID(storeCtx context.Context, canonical reference.Canonical, img *cri.Image) (string, error) {
	record, err := n.imageStore.Get(storeCtx, &images.GetImageRequest{Name: canonical.String()})
	if err != nil {
		return "", fmt.Errorf("read the pinned image record: %w", err)
	}
	target := record.GetImage().GetTarget()
	if target.GetDigest() != canonical.Digest().String() {
		return "", fmt.Errorf("the image record %s points at %s, not at its own digest", canonical, target.GetDigest())
	}
	if n.content != nil {
		id, err := n.targetConfigID(storeCtx, target)
		if err != nil {
			return "", fmt.Errorf("read the pinned image's config: %w", err)
		}
		if id != img.GetId() {
			return "", fmt.Errorf("the pinned digest runs image %s here, not %s", id, img.GetId())
		}
	}
	return img.GetId(), nil
}
