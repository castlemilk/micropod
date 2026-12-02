package main

// Privileged containers (cachePolicy.PrivilegedContainers): what a create
// may ask for when the machine's owner allows it, and the one decision
// (privilegedAllowed) every way in uses.
//
// A privileged container is root on the machine's kernel, which every job on
// the machine shares. It is for nested engines a trusted job runs on its own
// machine: kind's Kubernetes nodes (systemd as PID 1, containerd, kubelet)
// and docker:dind. What it gets is what dockerd gives --privileged: every
// capability, no seccomp profile, no masked or read-only /proc and /sys
// paths, a writable /sys and cgroup file system in a cgroup namespace of its
// own. Two things are tidier than Docker and are not isolation: it sees only
// the machine's harmless character devices (privilegedDevices), not its
// disks, and the kernel settings (/proc/sys) its processes change are set
// back when the last privileged container has gone (privilegedSysctls).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// privilegedAdvice ends every refusal of a privilege a create or exec asks
// for: how the machine's owner allows it.
const privilegedAdvice = "The machine's owner can allow privileged containers with `micropod machine cache policy --privileged host` (requests on the machine's own Docker socket) or `--privileged trusted` (also a trusted job's own Docker socket)."

// privilegedAllowed reports whether the request ctx carries may create a
// privileged container (or exec a privileged process), under the machine's
// policy:
//   - off (the default): never;
//   - host: on the machine's own socket only;
//   - trusted: on the machine's own socket, and on a delegated Docker socket
//     held by a container of the trusted tier. A socket an untrusted or
//     read-only container holds, the Testcontainers reaper's cleanup socket
//     and a request whose origin is unknown are refused.
//
// The private rootless engine never allows one.
func (s *dockerEngine) privilegedAllowed(ctx context.Context) bool {
	if privateRootless() {
		return false
	}
	pol := s.cachePolicy.get()
	return privilegedAllowedFor(pol, cacheOriginOf(ctx), viewerOf(ctx), func(id string) *dockerContainer {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.containers[id]
	})
}

// privilegedAllowedFor is privilegedAllowed's decision; holder finds the
// container a delegated socket's requests come from (nil when gone).
func privilegedAllowedFor(pol cachePolicy, origin cacheOrigin, viewer string, holder func(string) *dockerContainer) bool {
	switch pol.PrivilegedContainers {
	case privilegedHost:
		return origin.hostFacing
	case privilegedTrusted:
		if origin.hostFacing {
			return true
		}
		if viewer == "" || origin.creator == "" {
			return false
		}
		// Only a container granted the delegated engine socket serves one
		// (openEngineSocket): never the reaper's cleanup socket.
		c := holder(origin.creator)
		return c != nil && c.EngineSocket && c.creatorTier(pol) == trustTrusted
	}
	return false
}

// creatorTier is the tier a container's create was given, as what it creates
// through its socket is capped by it: trustTrusted, or a reader's own name
// for its tier (readonly or untrusted; a legacy plan read as untrusted has
// none).
func (c *dockerContainer) creatorTier(pol cachePolicy) string {
	if !c.cacheReadOnly(pol) {
		return trustTrusted
	}
	if c.Cache != nil && c.Cache.ReadOnly {
		return c.Cache.tier()
	}
	return trustUntrusted
}

// takePrivilegeOptions reads the privileges an allowed create asks for from
// its HostConfig h (as the request spelt it) and removes them from h, so the
// shared kernel's refusals below leave them. A value no Docker daemon would
// take, or one this engine does not give, is refused naming it.
func takePrivilegeOptions(h map[string]any) error {
	if requests, ok := h["DeviceRequests"].([]any); ok && len(requests) > 0 {
		return errors.New("--gpus is not available: this machine has no GPU to give a container")
	}
	for _, name := range capabilityNames(stringList(h["CapAdd"])) {
		if name != "ALL" && !slices.Contains(allLinuxCapabilities, name) {
			return fmt.Errorf("--cap-add %s: no such capability", name)
		}
	}
	for _, o := range stringList(h["SecurityOpt"]) {
		if !privilegedSecurityOption(o) {
			return fmt.Errorf("--security-opt %s is not available: this engine takes no-new-privileges, seccomp=unconfined, apparmor=unconfined, label=disable and systempaths=unconfined (it has no other seccomp, AppArmor or SELinux profile to load)", o)
		}
	}
	for _, k := range []string{"Privileged", "CapAdd", "SecurityOpt", "Devices", "MaskedPaths", "ReadonlyPaths"} {
		delete(h, k)
	}
	return nil
}

// privilegedSecurityOption reports whether o is a --security-opt an allowed
// create may name: what Docker's kind and dind runs pass, and those with no
// profile to load here (no AppArmor or SELinux in the machine's kernel).
func privilegedSecurityOption(o string) bool {
	name, value, set := strings.Cut(o, "=")
	if !set {
		name, value, set = strings.Cut(o, ":")
	}
	switch name {
	case "no-new-privileges":
		if !set {
			return true
		}
		_, err := strconv.ParseBool(value)
		return err == nil
	case "seccomp":
		return value == "unconfined" || value == "builtin"
	case "apparmor":
		return value == "unconfined"
	case "label":
		return value == "disable"
	case "systempaths":
		return value == "unconfined"
	}
	return false
}

// securityOption is the value o names for name ("" and false when it names
// another), as Docker reads "name=value" and the older "name:value".
func securityOption(opts []string, name string) (string, bool) {
	var value string
	var found bool
	for _, o := range opts {
		k, v, set := strings.Cut(o, "=")
		if !set {
			k, v, _ = strings.Cut(o, ":")
		}
		if k == name {
			value, found = v, true
		}
	}
	return value, found
}

// allLinuxCapabilities are the kernel's capabilities, by their names without
// CAP_, as --cap-add names them.
var allLinuxCapabilities = []string{
	"CHOWN", "DAC_OVERRIDE", "DAC_READ_SEARCH", "FOWNER", "FSETID", "KILL", "SETGID", "SETUID", "SETPCAP",
	"LINUX_IMMUTABLE", "NET_BIND_SERVICE", "NET_BROADCAST", "NET_ADMIN", "NET_RAW", "IPC_LOCK", "IPC_OWNER",
	"SYS_MODULE", "SYS_RAWIO", "SYS_CHROOT", "SYS_PTRACE", "SYS_PACCT", "SYS_ADMIN", "SYS_BOOT", "SYS_NICE",
	"SYS_RESOURCE", "SYS_TIME", "SYS_TTY_CONFIG", "MKNOD", "LEASE", "AUDIT_WRITE", "AUDIT_CONTROL", "SETFCAP",
	"MAC_OVERRIDE", "MAC_ADMIN", "SYSLOG", "WAKE_ALARM", "BLOCK_SUSPEND", "AUDIT_READ", "PERFMON", "BPF",
	"CHECKPOINT_RESTORE",
}

// dockerDevice is one --device: a device node of the machine, where the
// container sees it, and the access its device cgroup allows.
type dockerDevice struct {
	PathOnHost        string
	PathInContainer   string `json:",omitempty"`
	CgroupPermissions string `json:",omitempty"`
}

// validateDockerDevices checks --device entries: a clean path under /dev,
// an absolute container path, and access within rwm. The device must exist
// when the container starts, as Docker checks it then.
func validateDockerDevices(devices []dockerDevice) error {
	for _, d := range devices {
		if d.PathOnHost == "" || path.Clean(d.PathOnHost) != d.PathOnHost || !strings.HasPrefix(d.PathOnHost, "/dev/") {
			return fmt.Errorf("--device %s: a device is a path under /dev", d.PathOnHost)
		}
		if d.PathInContainer != "" && (!path.IsAbs(d.PathInContainer) || path.Clean(d.PathInContainer) != d.PathInContainer) {
			return fmt.Errorf("--device %s:%s: the container path must be absolute", d.PathOnHost, d.PathInContainer)
		}
		for _, r := range d.CgroupPermissions {
			if !strings.ContainsRune("rwm", r) || strings.Count(d.CgroupPermissions, string(r)) > 1 {
				return fmt.Errorf("--device %s: invalid permissions %q (a subset of rwm)", d.PathOnHost, d.CgroupPermissions)
			}
		}
	}
	return nil
}

// criDevices are devices as CRI takes them.
func criDevices(devices []dockerDevice) []*cri.Device {
	var out []*cri.Device
	for _, d := range devices {
		target, perms := d.PathInContainer, d.CgroupPermissions
		if target == "" {
			target = d.PathOnHost
		}
		if perms == "" {
			perms = "rwm"
		}
		out = append(out, &cri.Device{HostPath: d.PathOnHost, ContainerPath: target, Permissions: perms})
	}
	return out
}

// privilegedHostDevices are the machine's devices a privileged container
// sees beside the runtime's defaults (null, zero, full, random, urandom, tty,
// console, ptmx): kubelet reads the kernel log, nested runtimes use FUSE and
// TUN. The machine's disks are not among them, so a nested tool that would
// format or write a disk it finds cannot reach the machine's (the runtime
// handler is privileged_without_host_devices, ci/runner/containerd.toml).
// Its device cgroup still allows every device, as Docker's does: this is
// tidiness, not isolation.
var privilegedHostDevices = []string{"/dev/kmsg", "/dev/fuse", "/dev/net/tun"}

// privilegedDevices are those of privilegedHostDevices the machine has, then
// the container's own --device entries.
func privilegedDevices(requested []dockerDevice) []*cri.Device {
	var out []*cri.Device
	for _, p := range privilegedHostDevices {
		if slices.ContainsFunc(requested, func(d dockerDevice) bool { return d.PathOnHost == p }) {
			continue
		}
		if st, err := os.Stat(p); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			out = append(out, &cri.Device{HostPath: p, ContainerPath: p, Permissions: "rwm"})
		}
	}
	return append(out, criDevices(requested)...)
}

// kernelModulesPath is the machine's kernel modules directory, which kind
// binds read-only into every node (-v /lib/modules:/lib/modules:ro). The
// machine's kernel loads no modules; start.sh makes the directory so the
// bind finds one.
const kernelModulesPath = "/lib/modules"

// kernelModulesBind reports whether m is that bind: the one bind outside the
// workspace (and outside a delegated socket owner's binds) an allowed
// privileged container may have.
func kernelModulesBind(spec dockerConfig, m dockerMount) bool {
	return spec.HostConfig.Privileged && m.Type == "bind" && m.ReadOnly &&
		path.Clean(m.Source) == kernelModulesPath && path.Clean(m.Target) == kernelModulesPath
}

// specWithPrivileged gives a privileged container's OCI spec a cgroup
// namespace of its own. CRI gives one to every other container on cgroup v2
// and none to a privileged one, which would then see, and as root write, the
// machine's whole cgroup tree: systemd in a kind node would take over its
// root. In its own namespace it sees its cgroup as /sys/fs/cgroup, as
// Docker's --privileged with --cgroupns=private (Docker's default on cgroup
// v2) shows it.
func specWithPrivileged(original []byte) ([]byte, error) {
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(original, &spec); err != nil {
		return nil, err
	}
	var linux map[string]json.RawMessage
	if err := json.Unmarshal(spec["linux"], &linux); err != nil {
		return nil, fmt.Errorf("decode OCI linux: %w", err)
	}
	var namespaces []map[string]any
	if raw := linux["namespaces"]; raw != nil {
		if err := json.Unmarshal(raw, &namespaces); err != nil {
			return nil, fmt.Errorf("decode OCI namespaces: %w", err)
		}
	}
	for _, ns := range namespaces {
		if ns["type"] == "cgroup" {
			if p, _ := ns["path"].(string); p != "" {
				return nil, errors.New("a privileged container cannot join another cgroup namespace")
			}
			return original, nil
		}
	}
	namespaces = append(namespaces, map[string]any{"type": "cgroup"})
	var err error
	if linux["namespaces"], err = json.Marshal(namespaces); err != nil {
		return nil, err
	}
	if spec["linux"], err = json.Marshal(linux); err != nil {
		return nil, err
	}
	return json.Marshal(spec)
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

// withImageVolumes gives a privileged container an anonymous volume at each
// of its image's VOLUME paths, as dockerd gives every container (and as
// normalizeDockerMounts gives the request's own -v PATH): docker:dind keeps
// /var/lib/docker there, and its overlay storage cannot live on the
// container's own overlay root. A path the request already mounts something
// at is left as it is.
func (c *dockerConfig) withImageVolumes(volumes []string) {
	if !c.HostConfig.Privileged || len(volumes) == 0 {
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
		if c.Volumes == nil {
			c.Volumes = map[string]struct{}{}
		}
		c.Volumes[p] = struct{}{}
		name := engineID()
		c.AnonymousVolumes = append(c.AnonymousVolumes, name)
		c.HostConfig.Mounts = append(c.HostConfig.Mounts, dockerMount{Type: "volume", Source: name, Target: p})
	}
}

// privilegedSysctls keeps the machine's kernel settings as they were before
// the boot's first privileged container started, and puts back those
// privileged containers changed once none runs. kubelet sets kernel.panic, kernel.panic_on_oops,
// vm.overcommit_memory, vm.panic_on_oom and kernel.keys limits for the whole
// kernel; they would outlive the kind cluster that wanted them.
//
// Only what no namespace scopes is kept: a container's network, IPC and UTS
// settings are its own (its pod's namespaces), so net/, the IPC limits and
// the host and domain names are left out, as are counters and other values
// the kernel changes itself.
type privilegedSysctls struct {
	mu       sync.Mutex
	root     string
	baseline map[string]string
}

// sysctlBaselinePath keeps the baseline for the boot: an engine restarted
// while a kind cluster runs keeps the values from before it started.
var sysctlBaselinePath = filepath.Join(filepath.Dir(engineGate), "sysctl-baseline.json")

// sysctlSkipped reports whether rel (a /proc/sys path) is left out of the
// baseline.
func sysctlSkipped(rel string) bool {
	for _, prefix := range []string{"net/", "fs/binfmt_misc/", "kernel/random/", "kernel/keys/persistent_keyring_expiry", "user/", "debug/"} {
		if strings.HasPrefix(rel, prefix) {
			return true
		}
	}
	switch rel {
	case "kernel/hostname", "kernel/domainname", "kernel/ns_last_pid", "kernel/pty/nr", "kernel/tainted",
		"kernel/shmmax", "kernel/shmall", "kernel/shmmni", "kernel/shm_rmid_forced", "kernel/shm_next_id",
		"kernel/msgmax", "kernel/msgmni", "kernel/msgmnb", "kernel/msg_next_id", "kernel/sem", "kernel/sem_next_id",
		"kernel/auto_msgmni", "fs/dentry-state", "fs/inode-nr", "fs/inode-state", "fs/file-nr", "fs/aio-nr",
		"fs/dentry-negative", "vm/stat_refresh", "vm/drop_caches", "vm/compact_memory":
		return true
	}
	return false
}

// readSysctls reads every setting under root that is writable and kept.
func readSysctls(root string) map[string]string {
	values := map[string]string{}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			if rel != "." && sysctlSkipped(rel+"/") {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Mode().Perm()&0o200 == 0 || info.Mode().Perm()&0o400 == 0 || sysctlSkipped(rel) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		values[rel] = strings.TrimSpace(string(b))
		return nil
	})
	return values
}

// recordSysctlBaseline is the boot's baseline: the one an earlier engine of
// this boot recorded, else what the kernel holds now (recorded for the next).
func recordSysctlBaseline(root, saved string) *privilegedSysctls {
	p := &privilegedSysctls{root: root}
	if b, err := os.ReadFile(saved); err == nil && json.Unmarshal(b, &p.baseline) == nil && len(p.baseline) > 0 {
		return p
	}
	p.baseline = readSysctls(root)
	if b, err := json.Marshal(p.baseline); err == nil {
		tmp := saved + ".tmp"
		if err := os.WriteFile(tmp, b, 0o600); err == nil {
			_ = os.Rename(tmp, saved)
		}
	}
	return p
}

// changed is what differs from the baseline now: path, baseline, now.
// Reads only the keys recorded in the baseline instead of walking all of /proc/sys.
func (p *privilegedSysctls) changed() [][3]string {
	var out [][3]string
	for _, k := range slices.Sorted(func(yield func(string) bool) {
		for k := range p.baseline {
			if !yield(k) {
				return
			}
		}
	}) {
		b, err := os.ReadFile(filepath.Join(p.root, k))
		if err != nil {
			continue
		}
		if v := strings.TrimSpace(string(b)); v != p.baseline[k] {
			out = append(out, [3]string{k, p.baseline[k], v})
		}
	}
	return out
}

// restore writes back every kept setting that differs from the baseline,
// and logs one line naming them.
func (p *privilegedSysctls) restore() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	changed := p.changed()
	if len(changed) == 0 {
		return
	}
	var done, failed []string
	for _, c := range changed {
		if err := os.WriteFile(filepath.Join(p.root, c[0]), []byte(c[1]+"\n"), 0); err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", c[0], err))
			continue
		}
		done = append(done, fmt.Sprintf("%s %s->%s", strings.ReplaceAll(c[0], "/", "."), c[2], c[1]))
	}
	msg := "no privileged container runs: restored the kernel settings they changed: " + strings.Join(done, ", ")
	if len(failed) > 0 {
		msg += "; could not restore: " + strings.Join(failed, ", ")
	}
	log.Print(msg)
}

// privilegedGone is told that c, a privileged container, has exited: once
// no other privileged container is starting or running, the kernel settings
// go back to the baseline.
func (s *dockerEngine) privilegedGone(c *dockerContainer) {
	s.recordSysctlBaseline() // recorded at its start: this orders the read
	s.mu.Lock()
	for _, o := range s.containers {
		if o != c && o.Config.HostConfig.Privileged && o.busy() {
			s.mu.Unlock()
			return
		}
	}
	s.mu.Unlock()
	s.sysctls.restore()
}

// containerCapabilities are the capabilities a container's process gets:
// those every container has, or none after --cap-drop ALL, then what
// --cap-add names ("ALL" for every one), as Docker gives them.
func containerCapabilities(h dockerHost) []string {
	if slices.Contains(h.CapAdd, "ALL") {
		return []string{"ALL"}
	}
	caps := slices.Clone(defaultContainerCapabilities)
	if len(h.CapDrop) > 0 {
		caps = slices.DeleteFunc(caps, func(c string) bool { return !slices.Contains(h.CapAdd, c) })
	}
	for _, c := range h.CapAdd {
		if !slices.Contains(defaultContainerCapabilities, c) && !slices.Contains(caps, c) {
			caps = append(caps, c)
		}
	}
	return caps
}

// configurePrivileges gives c's CRI config the privileges the create was
// allowed (none for a create that was not: parseDockerConfigWith clears
// them).
func (h dockerHost) configurePrivileges(c *cri.ContainerConfig) {
	sec := c.Linux.SecurityContext
	if h.Privileged {
		// CRI then gives every capability, no seccomp profile, no masked or
		// read-only paths and writable /sys and cgroup file systems; the
		// cgroup namespace is specWithPrivileged's.
		sec.Privileged = true
		sec.NoNewPrivs = false
		sec.Seccomp = &cri.SecurityProfile{ProfileType: cri.SecurityProfile_Unconfined}
		sec.Capabilities = &cri.Capability{AddCapabilities: []string{"ALL"}}
		c.Devices = privilegedDevices(h.Devices)
		return
	}
	c.Devices = criDevices(h.Devices)
	if v, ok := securityOption(h.SecurityOpt, "seccomp"); ok && v == "unconfined" {
		sec.Seccomp = &cri.SecurityProfile{ProfileType: cri.SecurityProfile_Unconfined}
	}
	if v, ok := securityOption(h.SecurityOpt, "no-new-privileges"); ok && v != "" {
		if on, err := strconv.ParseBool(v); err == nil && !on {
			sec.NoNewPrivs = false
		}
	}
	if v, ok := securityOption(h.SecurityOpt, "systempaths"); ok && v == "unconfined" {
		sec.MaskedPaths, sec.ReadonlyPaths = []string{}, []string{}
	}
	if h.MaskedPaths != nil {
		sec.MaskedPaths = slices.Clone(*h.MaskedPaths)
		if sec.MaskedPaths == nil {
			sec.MaskedPaths = []string{}
		}
	}
	if h.ReadonlyPaths != nil {
		sec.ReadonlyPaths = slices.Clone(*h.ReadonlyPaths)
		if sec.ReadonlyPaths == nil {
			sec.ReadonlyPaths = []string{}
		}
	}
}

// privilegedCapability is the MicropodCapabilities entry (GET /version and
// /info) a socket reports when a privileged create on it would be accepted.
const privilegedCapability = "privileged-containers"

// socketCapabilities is caps, with privilegedCapability when the socket ctx
// came in on may create a privileged container.
func (s *dockerEngine) socketCapabilities(ctx context.Context, caps []string) []string {
	if s.privilegedAllowed(ctx) {
		return append(slices.Clone(caps), privilegedCapability)
	}
	return caps
}

// recordSysctlBaseline records the kernel settings before the first
// privileged container of the engine starts (once; the boot's record when
// an earlier engine made one).
func (s *dockerEngine) recordSysctlBaseline() {
	s.sysctlsOnce.Do(func() {
		s.sysctls = recordSysctlBaseline("/proc/sys", sysctlBaselinePath)
	})
}

// residue is GET /micropod/debug/residue: what the machine holds that a
// privileged container could leave behind once it is gone, for a gate to
// compare before and after (scripts/gates/nested.sh): its processes by
// name, its mount points, its cgroups (and those with a process in them),
// its network namespaces, the kernel
// settings that differ from the privileged baseline, and every setting
// /proc/sys shows in the machine's own namespaces.
func (s *dockerEngine) residue() map[string]any {
	processes, netns := map[string]int{}, map[uint64]bool{}
	if entries, err := os.ReadDir("/proc"); err == nil {
		for _, e := range entries {
			if _, err := strconv.Atoi(e.Name()); err != nil {
				continue
			}
			// Kernel threads (no command line) come and go on their own.
			if cmd, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline")); err != nil || len(cmd) == 0 {
				continue
			}
			if b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm")); err == nil {
				processes[strings.TrimSpace(string(b))]++
			}
			var st unix.Stat_t
			if unix.Stat(filepath.Join("/proc", e.Name(), "ns", "net"), &st) == nil {
				netns[st.Ino] = true
			}
		}
	}
	var mounts []string
	if b, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		for line := range strings.Lines(string(b)) {
			if f := strings.Fields(line); len(f) > 4 {
				mounts = append(mounts, f[4])
			}
		}
	}
	var cgroups, populated []string
	_ = filepath.WalkDir("/sys/fs/cgroup", func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			name := strings.TrimPrefix(p, "/sys/fs/cgroup")
			cgroups = append(cgroups, name)
			if b, err := os.ReadFile(filepath.Join(p, "cgroup.events")); err == nil && strings.Contains(string(b), "populated 1") {
				populated = append(populated, name)
			}
		}
		return nil
	})
	sysctls := map[string]string{}
	_ = filepath.WalkDir("/proc/sys", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, err := os.ReadFile(p); err == nil {
			rel, _ := filepath.Rel("/proc/sys", p)
			sysctls[strings.ReplaceAll(rel, "/", ".")] = strings.TrimSpace(string(b))
		}
		return nil
	})
	// Before any privileged container has started, now is the baseline.
	s.recordSysctlBaseline()
	var changed [][3]string
	if s.sysctls != nil {
		s.sysctls.mu.Lock()
		changed = s.sysctls.changed()
		s.sysctls.mu.Unlock()
	}
	return map[string]any{"processes": processes, "net_namespaces": len(netns), "mounts": mounts, "cgroups": cgroups, "cgroups_populated": populated,
		"sysctls_changed": changed, "sysctls": sysctls}
}
