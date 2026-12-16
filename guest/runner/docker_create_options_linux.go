package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// What a container create may carry, beside what docker_config_linux.go
// parses: the fields dockerd knows, those this engine refuses on a shared
// kernel (each with its reason), and the options CI jobs pass that it
// implements here (restart policy, stop signal and timeout, --init,
// --shm-size, --add-host, --dns, --group-add, --link, --volumes-from,
// anonymous volumes, tmpfs mounts).

// dockerConfigFields and dockerHostFields are every field of a create's
// Config and HostConfig that dockerd reads (API 1.44 to 1.47). A key outside
// them is no Docker option, and dockerd ignores it (as Go's JSON decoder
// does); one inside them that this engine does not implement is refused when
// it is set, so that no option meant to change the container is lost.
const dockerConfigFields = "Hostname Domainname User AttachStdin AttachStdout AttachStderr ExposedPorts Tty OpenStdin StdinOnce Env Cmd Healthcheck ArgsEscaped Image Volumes WorkingDir Entrypoint NetworkDisabled MacAddress OnBuild Labels StopSignal StopTimeout Shell HostConfig NetworkingConfig"

const dockerHostFields = "Binds ContainerIDFile LogConfig NetworkMode PortBindings RestartPolicy AutoRemove VolumeDriver VolumesFrom ConsoleSize Annotations CapAdd CapDrop CgroupnsMode Dns DnsOptions DnsSearch ExtraHosts GroupAdd IpcMode Cgroup Links OomScoreAdj PidMode Privileged PublishAllPorts ReadonlyRootfs SecurityOpt StorageOpt Tmpfs UTSMode UsernsMode ShmSize Sysctls Runtime Isolation CpuShares Memory NanoCpus CgroupParent BlkioWeight BlkioWeightDevice BlkioDeviceReadBps BlkioDeviceWriteBps BlkioDeviceReadIOps BlkioDeviceWriteIOps CpuPeriod CpuQuota CpuRealtimePeriod CpuRealtimeRuntime CpusetCpus CpusetMems Devices DeviceCgroupRules DeviceRequests KernelMemory KernelMemoryTCP MemoryReservation MemorySwap MemorySwappiness OomKillDisable PidsLimit Ulimits CpuCount CpuPercent IOMaximumIOps IOMaximumBandwidth Mounts MaskedPaths ReadonlyPaths Init"

// dockerKnownField reports whether key names one of fields, as Go's JSON
// decoder matches it (case-insensitively).
func dockerKnownField(fields, key string) bool {
	for f := range strings.FieldsSeq(fields) {
		if strings.EqualFold(f, key) {
			return true
		}
	}
	return false
}

// dropUnknownDockerFields removes from m the keys that name no Docker field:
// dockerd ignores them (testcontainers-node sends the container's name in the
// body as "name", beside the query parameter).
func dropUnknownDockerFields(m map[string]any, fields string) {
	for k := range m {
		if !dockerKnownField(fields, k) {
			delete(m, k)
		}
	}
}

// dockerSharedKernelRefusals are the create options this engine refuses
// whatever their value, because each would reach past the container into the
// machine's kernel, which every job on the machine shares, or into another
// job's: the reason is the refusal's message.
var dockerSharedKernelRefusals = map[string]string{
	"Privileged":         "--privileged is not available on a shared engine: a privileged container has every capability and device of the machine's kernel, which every job on the machine shares (build images with the default builder, or run the job on a machine of its own). " + privilegedAdvice,
	"CapAdd":             "--cap-add is not available on a shared engine: the added capabilities act on the machine's kernel, which every job on the machine shares. " + privilegedAdvice,
	"Devices":            "--device is not available on a shared engine: a host device is the machine's, shared by every job on it. " + privilegedAdvice,
	"DeviceCgroupRules":  "--device-cgroup-rule is not available on a shared engine: device access is the machine's, shared by every job on it",
	"DeviceRequests":     "--gpus is not available: the machine has no GPU to share",
	"SecurityOpt":        "--security-opt is not available on a shared engine: every container keeps the machine's seccomp, no-new-privileges and LSM profile, which keep it from reaching the kernel every job shares. " + privilegedAdvice,
	"CgroupParent":       "--cgroup-parent is not available on a shared engine: a container's cgroup is placed by the engine, beside other jobs' and never inside them",
	"Cgroup":             "--cgroup is not available on a shared engine: a container's cgroup is its own",
	"MaskedPaths":        "masked paths cannot be changed on a shared engine: the kernel's /proc and /sys files they hide are the machine's. " + privilegedAdvice,
	"ReadonlyPaths":      "read-only paths cannot be changed on a shared engine: the kernel's /proc and /sys files they protect are the machine's. " + privilegedAdvice,
	"OomKillDisable":     "--oom-kill-disable is not available on a shared engine: a container that cannot be killed when out of memory would take the machine's memory from every job",
	"Runtime":            "--runtime is not available: this engine runs every container with its own runtime",
	"Isolation":          "--isolation is not available: this engine runs Linux containers only",
	"StorageOpt":         "--storage-opt is not available: this engine's storage takes no per-container options",
	"VolumeDriver":       "--volume-driver is not available: this engine's volumes are local only",
	"CpuRealtimePeriod":  "real-time CPU scheduling is not available on a shared engine: it would preempt every job's processes",
	"CpuRealtimeRuntime": "real-time CPU scheduling is not available on a shared engine: it would preempt every job's processes",
	"KernelMemory":       "--kernel-memory is not available: the kernel no longer accounts it separately",
	"KernelMemoryTCP":    "kernel TCP memory limits are not available: the kernel no longer accounts them separately",
	"MacAddress":         "--mac-address is not available: the engine assigns each endpoint its address",
	"NetworkDisabled":    "--network-disabled is not available: use --network none",
}

// dockerNamespaceRefusals are the namespace modes a container may not ask
// for: each joins a namespace another container or the machine owns.
func dockerNamespaceRefusal(field, mode string) error {
	switch {
	case mode == "" || mode == "private" && (field == "IpcMode" || field == "CgroupnsMode") || mode == "shareable" && field == "IpcMode" || mode == "none" && field == "IpcMode":
		return nil
	case mode == "host":
		return fmt.Errorf("%s=host is not available on a shared engine: the machine's %s namespace is shared by every job on it", dockerNamespaceFlag(field), dockerNamespaceName(field))
	case strings.HasPrefix(mode, "container:"):
		return fmt.Errorf("%s=%s is not available: a container's %s namespace is its own, never another container's", dockerNamespaceFlag(field), mode, dockerNamespaceName(field))
	}
	return fmt.Errorf("unsupported %s %q", dockerNamespaceFlag(field), mode)
}

func dockerNamespaceFlag(field string) string {
	switch field {
	case "IpcMode":
		return "--ipc"
	case "UTSMode":
		return "--uts"
	case "UsernsMode":
		return "--userns"
	case "CgroupnsMode":
		return "--cgroupns"
	}
	return field
}

func dockerNamespaceName(field string) string {
	switch field {
	case "IpcMode":
		return "IPC"
	case "UTSMode":
		return "UTS"
	case "UsernsMode":
		return "user"
	case "CgroupnsMode":
		return "cgroup"
	}
	return field
}

// refuseSharedKernelOptions answers the named refusal of the first set
// option h holds that the engine refuses on a shared kernel; nil when none.
func refuseSharedKernelOptions(h map[string]any) error {
	for k, v := range h {
		if emptyOption(v) {
			continue
		}
		for field, why := range dockerSharedKernelRefusals {
			if strings.EqualFold(field, k) {
				return fmt.Errorf("%s", why)
			}
		}
	}
	for _, field := range []string{"IpcMode", "UTSMode", "UsernsMode", "CgroupnsMode"} {
		for k, v := range h {
			if strings.EqualFold(field, k) {
				mode, _ := v.(string)
				if err := dockerNamespaceRefusal(field, mode); err != nil {
					return err
				}
				delete(h, k)
			}
		}
	}
	return nil
}

// dockerRestartPolicy is HostConfig.RestartPolicy (docker_restart_linux.go).
type dockerRestartPolicy struct {
	Name              string
	MaximumRetryCount int
}

func (p dockerRestartPolicy) none() bool { return p.Name == "" || p.Name == "no" }

func (p dockerRestartPolicy) validate(autoRemove bool) error {
	switch p.Name {
	case "", "no", "always", "unless-stopped":
		if p.MaximumRetryCount != 0 {
			return fmt.Errorf("invalid restart policy: maximum retry count can only be used with 'on-failure'")
		}
	case "on-failure":
		if p.MaximumRetryCount < 0 {
			return fmt.Errorf("invalid restart policy: maximum retry count cannot be negative")
		}
	default:
		return fmt.Errorf("invalid restart policy: unknown policy '%s'; use one of 'no', 'always', 'on-failure', or 'unless-stopped'", p.Name)
	}
	if autoRemove && !p.none() {
		return fmt.Errorf("can't create 'AutoRemove' container with restart policy")
	}
	return nil
}

// dockerStopSignal is a stop signal as Docker names one: SIGTERM, TERM, 15
// or a real-time one (SIGRTMIN+3, systemd's, which kind's node image names).
func dockerStopSignal(raw string) (unix.Signal, error) {
	if raw == "" {
		return unix.SIGTERM, nil
	}
	if sig, ok := linuxSignal(raw); ok {
		return sig, nil
	}
	return 0, fmt.Errorf("invalid stop signal %q", raw)
}

// The real-time signals as Linux numbers them for a process (glibc and musl
// keep 32 and 33 for themselves, so SIGRTMIN is 34).
const (
	linuxSIGRTMIN = 34
	linuxSIGRTMAX = 64
)

// linuxSignal is a signal by number (1 to 64), by name with or without SIG
// (TERM, SIGTERM), or real-time by offset (RTMIN, SIGRTMIN+3, RTMAX-2), as
// Docker reads one.
func linuxSignal(raw string) (unix.Signal, bool) {
	if n, err := strconv.Atoi(raw); err == nil {
		return unix.Signal(n), n > 0 && n <= linuxSIGRTMAX
	}
	name := strings.TrimPrefix(strings.ToUpper(raw), "SIG")
	for _, rt := range []struct {
		prefix string
		base   int
		sign   int
	}{{"RTMIN", linuxSIGRTMIN, 1}, {"RTMAX", linuxSIGRTMAX, -1}} {
		rest, ok := strings.CutPrefix(name, rt.prefix)
		if !ok {
			continue
		}
		if rest == "" {
			return unix.Signal(rt.base), true
		}
		op := "+"
		if rt.sign < 0 {
			op = "-"
		}
		off, ok := strings.CutPrefix(rest, op)
		n, err := strconv.Atoi(off)
		if !ok || err != nil || n < 0 || off != strconv.Itoa(n) {
			return 0, false
		}
		sig := rt.base + rt.sign*n
		return unix.Signal(sig), sig >= linuxSIGRTMIN && sig <= linuxSIGRTMAX
	}
	if sig := unix.SignalNum("SIG" + name); sig != 0 {
		return sig, true
	}
	return 0, false
}

// validateDockerExtraHosts checks --add-host entries: NAME:ADDRESS or
// NAME=ADDRESS (the CLI sends either), the address an IP or host-gateway.
func validateDockerExtraHosts(hosts []string) error {
	for _, entry := range hosts {
		name, address, ok := dockerExtraHost(entry)
		if !ok || name == "" || strings.ContainsAny(name, " \t\n#") {
			return fmt.Errorf("invalid extra host %q: expected NAME:ADDRESS", entry)
		}
		if address == "host-gateway" {
			continue
		}
		if _, err := netip.ParseAddr(strings.Trim(address, "[]")); err != nil {
			return fmt.Errorf("invalid IP address in extra host %q", entry)
		}
	}
	return nil
}

func dockerExtraHost(entry string) (string, string, bool) {
	if name, address, ok := strings.Cut(entry, "="); ok {
		return name, address, true
	}
	return strings.Cut(entry, ":")
}

func validateDockerDNS(servers, search, options []string) error {
	for _, s := range servers {
		if _, err := netip.ParseAddr(s); err != nil {
			return fmt.Errorf("invalid DNS server %q: expected an IP address", s)
		}
	}
	for _, s := range append(append([]string(nil), search...), options...) {
		if s == "" || strings.ContainsAny(s, " \t\n#;") {
			return fmt.Errorf("invalid DNS search domain or option %q", s)
		}
	}
	return nil
}

// validateDockerGroups checks --group-add: numeric groups, as a name would be
// resolved against the image's /etc/group, which the engine does not read.
func validateDockerGroups(groups []string) error {
	for _, g := range groups {
		if _, err := strconv.ParseUint(g, 10, 32); err != nil {
			return fmt.Errorf("--group-add %q: this engine adds groups by number (a GID); a group name is not resolved", g)
		}
	}
	return nil
}

// dockerShmDefault is the size of /dev/shm dockerd gives a container that
// names none.
const dockerShmDefault = 64 << 20

func validateDockerShmSize(size int64) error {
	if size < 0 || size > maxDockerTmpfsBytes {
		return fmt.Errorf("invalid --shm-size %d: expected a positive size of at most 256 GiB", size)
	}
	return nil
}

// normalizeDockerMounts turns the mounts a create names that the engine
// keeps in another form into that form: a tmpfs mount (--mount type=tmpfs,
// compose's long syntax) into a Tmpfs entry, and an anonymous volume (-v
// /data, Config.Volumes, a volume mount that names no source) into a volume
// of its own, named as dockerd names one (64 hex digits) and removed with
// the container on `rm -v` or an AutoRemove exit. Like an image's VOLUME's
// (withImageVolumes), it is filled with what the image has at its path
// before the container first runs (copyUpVolumes).
func (c *dockerConfig) normalizeDockerMounts(body []byte) error {
	var wire struct {
		HostConfig struct {
			Mounts []struct {
				Type, Target string
				TmpfsOptions *struct {
					SizeBytes int64
					Mode      uint32
				}
			}
		}
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return err
	}
	kept := c.HostConfig.Mounts[:0]
	for i, m := range c.HostConfig.Mounts {
		switch {
		case m.Type == "tmpfs":
			var opts []string
			if i < len(wire.HostConfig.Mounts) && wire.HostConfig.Mounts[i].TmpfsOptions != nil {
				o := wire.HostConfig.Mounts[i].TmpfsOptions
				if o.SizeBytes > 0 {
					opts = append(opts, "size="+strconv.FormatInt(o.SizeBytes, 10))
				}
				if o.Mode != 0 {
					opts = append(opts, "mode="+strconv.FormatUint(uint64(o.Mode), 8))
				}
			}
			if m.ReadOnly {
				opts = append(opts, "ro")
			}
			if _, dup := c.HostConfig.Tmpfs[m.Target]; dup {
				return fmt.Errorf("duplicate mount point: %s", m.Target)
			}
			if c.HostConfig.Tmpfs == nil {
				c.HostConfig.Tmpfs = map[string]string{}
			}
			c.HostConfig.Tmpfs[m.Target] = strings.Join(opts, ",")
			continue
		case m.Type == "volume" && m.Source == "":
			m.Source = engineID()
			c.AnonymousVolumes = append(c.AnonymousVolumes, m.Source)
		}
		kept = append(kept, m)
	}
	c.HostConfig.Mounts = kept
	if len(c.Volumes) > 0 {
		targets := map[string]bool{}
		for _, b := range c.HostConfig.Binds {
			if parts := strings.Split(b, ":"); len(parts) >= 2 {
				targets[filepath.Clean(parts[1])] = true
			}
		}
		for _, m := range c.HostConfig.Mounts {
			targets[filepath.Clean(m.Target)] = true
		}
		for target := range c.HostConfig.Tmpfs {
			targets[filepath.Clean(target)] = true
		}
		for _, target := range slices.Sorted(maps.Keys(c.Volumes)) {
			if targets[filepath.Clean(target)] {
				continue
			}
			name := engineID()
			c.AnonymousVolumes = append(c.AnonymousVolumes, name)
			c.HostConfig.Mounts = append(c.HostConfig.Mounts, dockerMount{Type: "volume", Source: name, Target: filepath.Clean(target)})
		}
	}
	return nil
}

// imageVolumes are the VOLUME paths an image's config declares, from the
// image status's verbose info; nil when it declares none or the info cannot
// be read.
func imageVolumes(info string) []string {
	if info == "" {
		return nil
	}
	var details struct {
		ImageSpec struct {
			Config struct {
				Volumes map[string]struct{}
			}
		}
	}
	if err := json.Unmarshal([]byte(info), &details); err != nil {
		return nil
	}
	var out []string
	for p := range details.ImageSpec.Config.Volumes {
		if path.IsAbs(p) {
			out = append(out, path.Clean(p))
		}
	}
	slices.Sort(out)
	return out
}

// imageEntrypointAndCmd extracts the OCI image's default Entrypoint and Cmd
// from containerd's image info JSON without mounting the rootfs.
func imageEntrypointAndCmd(info string) (ep, cmd []string) {
	if info == "" {
		return nil, nil
	}
	var details struct {
		ImageSpec struct {
			Config struct {
				Entrypoint []string
				Cmd        []string
			}
		}
	}
	if err := json.Unmarshal([]byte(info), &details); err != nil {
		return nil, nil
	}
	return details.ImageSpec.Config.Entrypoint, details.ImageSpec.Config.Cmd
}

// withImageVolumes gives the container an anonymous volume at each of its
// image's VOLUME paths, as dockerd gives every container (and as
// normalizeDockerMounts gives the request's own -v PATH): named with 64 hex
// digits, labelled com.docker.volume.anonymous, filled at the container's
// first start with what the image has at the path (copyUpVolumes), and
// removed with the container by `rm -v` or an AutoRemove exit; `rm` alone
// leaves it, as dockerd does. Without it the path is in the container's
// layer, and a recreated container (compose up after a change) starts
// without what the old one wrote there.
//
// A path the request already mounts something at (a bind, a volume, a
// tmpfs, its own -v PATH) is left as it is, as on dockerd; so is a path at,
// inside or above one of the engine's own mounts (avoid: the dependency
// caches the container's cache plan mounts, /micropod), so that an image
// that declares VOLUME /root/.m2 keeps the shared Maven cache there.
func (c *dockerConfig) withImageVolumes(volumes, avoid []string) {
	if len(volumes) == 0 {
		return
	}
	mounts, err := c.mounts()
	if err != nil {
		return // the create's own checks report it
	}
	for _, p := range volumes {
		if slices.ContainsFunc(mounts, func(m dockerMount) bool { return path.Clean(m.Target) == p }) {
			continue
		}
		if _, ok := c.HostConfig.Tmpfs[p]; ok {
			continue
		}
		if slices.ContainsFunc(avoid, func(a string) bool { return pathsOverlap(a, p) }) {
			continue
		}
		if c.Volumes == nil {
			c.Volumes = map[string]struct{}{}
		}
		c.Volumes[p] = struct{}{}
		name := engineID()
		c.AnonymousVolumes = append(c.AnonymousVolumes, name)
		c.HostConfig.Mounts = append(c.HostConfig.Mounts, dockerMount{Type: "volume", Source: name, Target: p})
	}
}

// engineMountTargets are the paths the engine mounts into a container of
// its own accord (its cache plan's dependency caches, and the cache root
// under /micropod): an image VOLUME there gets no volume.
func engineMountTargets(plan *cachePlan) []string {
	targets := []string{cacheMountRoot}
	if plan == nil {
		return targets
	}
	for _, m := range plan.Mounts {
		if m.Target != "" {
			targets = append(targets, path.Clean(m.Target))
		}
	}
	return targets
}

// dockerAnonymousVolumeLabel marks a volume dockerd made for a container
// rather than one a client named.
const dockerAnonymousVolumeLabel = "com.docker.volume.anonymous"

// anonymousVolumeName reports whether name is one normalizeDockerMounts gives
// an anonymous volume (engineID: 64 hex digits). No other name is ever made,
// or removed, as one: a path ("../x") or another job's named volume is not.
func anonymousVolumeName(name string) bool { return fullContainerID.MatchString(name) }

// makeAnonymousVolumesLocked makes a create's anonymous volumes before its
// mounts are opened: created by its socket's owner, as any volume a create
// names, and labelled anonymous. Each is new: a name that is not an
// anonymous volume's, or that a volume already has, fails the create rather
// than adopt that volume. It returns the volumes it made, those too when it
// fails, for the create to discard if it does not go through. Call with s.mu
// held.
func (s *dockerEngine) makeAnonymousVolumesLocked(ctx context.Context, spec dockerConfig) ([]string, error) {
	made, created, err := s.makeAnonymousVolumesNoSyncLocked(ctx, spec)
	if err != nil || !created {
		return made, err
	}
	if err := syncVolumeNames(); err != nil {
		return made, err
	}
	return made, nil
}

// makeAnonymousVolumesNoSyncLocked creates every anonymous volume without
// calling syncVolumeNames under s.mu; the caller syncs once after unlocking.
func (s *dockerEngine) makeAnonymousVolumesNoSyncLocked(ctx context.Context, spec dockerConfig) ([]string, bool, error) {
	return s.makeAnonymousVolumesWithBackingNoSyncLocked(ctx, spec, false, 0)
}

func (s *dockerEngine) makeAnonymousVolumesWithBackingNoSyncLocked(ctx context.Context, spec dockerConfig, useTmpfs bool, tmpfsCap uint64) ([]string, bool, error) {
	createdBy := viewerOf(ctx)
	if privateRootless() {
		createdBy = ""
	}
	tmpfsReady := false
	if useTmpfs && len(spec.AnonymousVolumes) > 0 && !privateRootless() {
		if ensureTmpfsVolumeStore(tmpfsCap) {
			if ok, why := tmpfsVolumeHeadroomFn(); ok {
				tmpfsReady = true
			} else {
				serviceTmpfsFallbacks.Add(1)
				warnServiceTmpfsFallback("%s", why)
			}
		} else {
			serviceTmpfsFallbacks.Add(1)
		}
	}
	var made []string
	anyExt4Created := false
	for _, name := range spec.AnonymousVolumes {
		if !anonymousVolumeName(name) {
			return made, anyExt4Created, fmt.Errorf("invalid anonymous volume name %q", name)
		}
		switch _, err := os.Lstat(volumePath(name)); {
		case err == nil:
			return made, anyExt4Created, fmt.Errorf("anonymous volume %s already exists", name)
		case !errors.Is(err, os.ErrNotExist):
			return made, anyExt4Created, err
		}
		labels := map[string]string{dockerAnonymousVolumeLabel: ""}
		if createdBy == "" {
			labels = stampFamily(ctx, labels)
		}
		if tmpfsReady {
			_, span := lifecycleStep(ctx, "volume.create_anonymous_tmpfs")
			_, err := ensureTmpfsVolumeLocked(name, labels, createdBy)
			endStep(span, err)
			if err == nil {
				made = append(made, name)
				continue
			}
			// Fall back to ext4 on tmpfs allocation error (e.g. ENOSPC).
			serviceTmpfsFallbacks.Add(1)
			warnServiceTmpfsFallback("create tmpfs volume %s: %v", name, err)
			tmpfsReady = false
		}
		_, span := lifecycleStep(ctx, "volume.create_anonymous")
		created, err := ensureVolumeNoSyncLocked(name, labels, createdBy)
		endStep(span, err)
		if err != nil {
			return made, anyExt4Created, err
		}
		if created {
			anyExt4Created = true
		}
		made = append(made, name)
	}
	return made, anyExt4Created, nil
}

// discardAnonymousVolumesLocked removes the anonymous volumes a create that
// failed made (makeAnonymousVolumesLocked). Call with s.mu held.
func (s *dockerEngine) discardAnonymousVolumesLocked(made []string) {
	if len(made) == 0 {
		return
	}
	removal := s.volumeRemovalLocked()
	for _, name := range made {
		if anonymousVolumeName(name) {
			_ = removal.remove(name)
		}
	}
	// The failed create says nothing of them: committed in the background,
	// without s.mu.
	go func() {
		if err := removal.commit(false); err != nil {
			log.Printf("remove the anonymous volumes of a failed create: %v", err)
		}
	}()
}

// ownAnonymousVolume reports whether name is an anonymous volume c's create
// made: named as one, labelled anonymous, and created by c's socket's owner
// (makeAnonymousVolumesLocked). Only such a volume goes with c.
func ownAnonymousVolume(c *dockerContainer, name string) bool {
	if !anonymousVolumeName(name) {
		return false
	}
	v, err := inspectVolume(name)
	if err != nil {
		return false
	}
	_, anonymous := v.Labels[dockerAnonymousVolumeLabel]
	return anonymous && v.createdBy == c.CreatedBy
}

// dropAnonymousVolumesLocked removes into removal c's anonymous volumes as c
// goes, when its removal asks for that (`rm -v`, compose down -v) or c was
// AutoRemove: those its create made, and those it mounts through
// --volumes-from (dockerConfig.InheritedVolumes). dockerd's copy of such a
// mount keeps its spec, which names no volume, so its removeMountPoints
// takes it as it takes the container's own (daemon/volumes.go,
// daemon/mounts.go). One another container still uses stays, as dockerd
// ignores that in-use error. The caller commits removal once s.mu is
// released, before c's removal is answered. Call with s.mu held, c already
// out of s.containers.
func (s *dockerEngine) dropAnonymousVolumesLocked(c *dockerContainer, removal *volumeRemoval) {
	if !c.dropVolumes && !c.Config.HostConfig.AutoRemove {
		return
	}
	for _, name := range slices.Concat(c.Config.AnonymousVolumes, c.Config.InheritedVolumes) {
		if ownAnonymousVolume(c, name) {
			_ = removal.remove(name) // 409: another container uses it
		}
	}
}

// dropRecoveredAutoRemoveVolumes removes the anonymous volumes of the
// AutoRemove containers an engine start removed (recover: they had run, and
// their exit's removal never happened), as their exit would have and as
// dockerd's restore does (it removes them with RemoveVolume). Those another
// container mounts stay. Call once every container is back, after
// sweepVolumeTrash.
func (s *dockerEngine) dropRecoveredAutoRemoveVolumes() {
	s.mu.Lock()
	removal := s.volumeRemovalLocked()
	for _, c := range s.autoRemovedAtRecovery {
		s.dropAnonymousVolumesLocked(c, removal)
	}
	s.autoRemovedAtRecovery = nil
	s.mu.Unlock()
	if err := removal.commit(false); err != nil {
		log.Printf("remove the anonymous volumes of AutoRemove containers: %v", err)
	}
}

// resolveVolumesFrom gives spec the mounts of each container its
// --volumes-from names (NAME or NAME:ro|rw), among the containers its socket
// sees, as dockerd does: their volumes and binds at the same targets (a
// volume's directory as that directory), read only with :ro, writable with
// :rw, as the source has them otherwise. A mount at a target spec names
// itself is its own. An anonymous volume of the source's (its own, or one it
// inherited so) stays anonymous: spec.InheritedVolumes.
func (s *dockerEngine) resolveVolumesFrom(ctx context.Context, spec *dockerConfig) error {
	own, err := spec.mounts()
	if err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, m := range own {
		taken[m.Target] = true
	}
	for _, entry := range spec.HostConfig.VolumesFrom {
		name, mode, _ := strings.Cut(entry, ":")
		if mode != "" && mode != "ro" && mode != "rw" && mode != "z" && mode != "Z" {
			return fail(http.StatusBadRequest, fmt.Sprintf("invalid --volumes-from mode %q: expected ro or rw", mode))
		}
		source, err := s.lookupFor(ctx, name)
		if err != nil {
			return err
		}
		s.mu.Lock()
		mounts, err := source.Config.mounts()
		anonymous := slices.Concat(source.Config.AnonymousVolumes, source.Config.InheritedVolumes)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		for _, m := range mounts {
			if m.tmpfs != nil || taken[m.Target] {
				continue
			}
			taken[m.Target] = true
			if m.Type == "volume" && slices.Contains(anonymous, m.Source) && !slices.Contains(spec.InheritedVolumes, m.Source) {
				spec.InheritedVolumes = append(spec.InheritedVolumes, m.Source)
			}
			switch mode {
			case "ro":
				m.ReadOnly = true
			case "rw":
				m.ReadOnly = false
			}
			// A mount of a volume's directory (VolumeOptions.Subpath, which
			// the engine set on the source: ownerViewBinds) stays that
			// directory, never the whole volume.
			var options *dockerVolumeOptions
			if m.VolumeOptions != nil {
				copied := *m.VolumeOptions
				options = &copied
			}
			spec.HostConfig.Mounts = append(spec.HostConfig.Mounts, dockerMount{Type: m.Type, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly, VolumeOptions: options, copiedFrom: name})
		}
	}
	return nil
}

// inheritedVolumesGone refuses a create whose --volumes-from gave it an
// anonymous volume that is gone: removed with its container (`rm -v`) after
// resolveVolumesFrom read that container, before the create took s.mu.
// Opening the mount would make it again (openDockerMount), empty and without
// the anonymous label, so that nothing would ever remove it. Call with s.mu
// held: once the create is in s.containers, its mount keeps the volume.
func inheritedVolumesGone(spec dockerConfig) error {
	for _, m := range spec.HostConfig.Mounts {
		if m.Type != "volume" || m.copiedFrom == "" || !slices.Contains(spec.InheritedVolumes, m.Source) {
			continue
		}
		if _, err := os.Stat(volumePath(m.Source)); errors.Is(err, os.ErrNotExist) {
			return fail(http.StatusNotFound, fmt.Sprintf("no such volume: %s (the anonymous volume --volumes-from %s gives at %s was removed meanwhile)", m.Source, m.copiedFrom, m.Target))
		}
	}
	return nil
}
