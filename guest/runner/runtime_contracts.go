package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Mount, namespace, privilege, OCI hook, and rootless runtime parity contracts (#206).
//
// Core invariant: NO security, mount, namespace, or privilege control is ever
// silently downgraded. Unsupported required controls fail closed with explicit
// capability errors; optional kernel/LSM/CRIU features advertise truthful support.

var (
	ErrUnsupportedRuntimeControl  = errors.New("unsupported runtime control")
	ErrCrossJobIsolationViolation = errors.New("cross-job isolation violation")
	ErrNamespacePolicyRefused     = errors.New("namespace mode refused by domain policy")
	ErrDevicePolicyRefused        = errors.New("device policy refused")
	ErrSysctlPolicyRefused        = errors.New("sysctl refused by namespace/privilege policy")
	ErrHookAuthorityRefused       = errors.New("OCI hook path or stage refused")
	ErrRootlessContractViolation  = errors.New("rootless runtime contract violation")
)

// HostKernelCapabilities advertises the verified Linux guest kernel features for this node.
type HostKernelCapabilities struct {
	Seccomp        bool     `json:"seccomp"`
	AppArmor       bool     `json:"appArmor"`
	SELinux        bool     `json:"seLinux"`
	IDMappedMounts bool     `json:"idMappedMounts"`
	TimeNamespace  bool     `json:"timeNamespace"`
	CgroupV2       bool     `json:"cgroupV2"`
	DelegatedCGs   []string `json:"delegatedCgroups"`
	CRIU           bool     `json:"criu"`
	RootlessKit    bool     `json:"rootlessKit"`
}

// RuntimeCapabilityMatrix separates required normative OCI controls from optional
// kernel/LSM/CRIU extensions (keeping CRIU explicitly distinct from VM disk checkpoints #172).
type RuntimeCapabilityMatrix struct {
	RequiredOCIControls map[string]bool `json:"requiredOCIControls"`
	OptionalExtensions  map[string]bool `json:"optionalExtensions"`
	CheckpointMatrix    struct {
		CRIUProcessCheckpointSupported bool   `json:"criuProcessCheckpointSupported"`
		VMDiskCheckpointOwner          string `json:"vmDiskCheckpointOwner"`
		DistinctionNote                string `json:"distinctionNote"`
	} `json:"checkpointMatrix"`
	ReleaseBlockers []string `json:"releaseBlockers,omitempty"`
}

func BuildRuntimeCapabilityMatrix(caps HostKernelCapabilities) RuntimeCapabilityMatrix {
	req := map[string]bool{
		"bindMounts":        true,
		"mountPropagation":  true,
		"tmpfsOptions":      true,
		"maskedReadonlySys": true,
		"noNewPrivileges":   true,
		"seccomp":           caps.Seccomp,
		"cgroupV2":          caps.CgroupV2,
		"ociHooks":          true,
		"rootlessUserNS":    caps.RootlessKit,
	}
	opt := map[string]bool{
		"appArmor":       caps.AppArmor,
		"seLinux":        caps.SELinux,
		"idMappedMounts": caps.IDMappedMounts,
		"timeNamespace":  caps.TimeNamespace,
		"criu":           caps.CRIU,
	}
	var blockers []string
	for k, ok := range req {
		if !ok {
			blockers = append(blockers, k)
		}
	}
	slices.Sort(blockers)

	var m RuntimeCapabilityMatrix
	m.RequiredOCIControls = req
	m.OptionalExtensions = opt
	m.CheckpointMatrix.CRIUProcessCheckpointSupported = caps.CRIU
	m.CheckpointMatrix.VMDiskCheckpointOwner = "#172"
	m.CheckpointMatrix.DistinctionNote = "CRIU process checkpoint/restore is an optional runc extension strictly distinct from APFS/VM disk checkpoints."
	m.ReleaseBlockers = blockers
	return m
}

// DefaultMaskedPaths and DefaultReadonlyPaths match OCI runtime-spec defaults.
func DefaultMaskedPaths() []string {
	return []string{
		"/proc/acpi",
		"/proc/asound",
		"/proc/kcore",
		"/proc/keys",
		"/proc/latency_stats",
		"/proc/timer_list",
		"/proc/timer_stats",
		"/proc/sched_debug",
		"/proc/scsi",
		"/sys/firmware",
	}
}

func DefaultReadonlyPaths() []string {
	return []string{
		"/proc/bus",
		"/proc/fs",
		"/proc/irq",
		"/proc/sys",
		"/proc/sysrq-trigger",
	}
}

var safeDefaultDevices = map[string]bool{
	"/dev/null":     true,
	"/dev/zero":     true,
	"/dev/full":     true,
	"/dev/random":   true,
	"/dev/urandom":  true,
	"/dev/tty":      true,
	"/dev/pts/ptmx": true,
}

var reservedHostWriteRoots = []string{"/", "/etc", "/proc", "/sys", "/dev", "/boot", "/usr", "/var/lib/micropod"}

// RuntimeMountSpec specifies a container bind, rbind, or tmpfs mount.
type RuntimeMountSpec struct {
	Type        string `json:"type"`                  // bind, rbind, tmpfs
	Source      string `json:"source,omitempty"`      // host/guest source path
	Destination string `json:"destination"`           // absolute guest path
	ReadOnly    bool   `json:"readOnly,omitempty"`    // ro
	Propagation string `json:"propagation,omitempty"` // rprivate, private, rslave, slave, rshared, shared
	IDMapped    bool   `json:"idMapped,omitempty"`
	UID         uint32 `json:"uid,omitempty"`
	GID         uint32 `json:"gid,omitempty"`
	TmpfsSize   int64  `json:"tmpfsSize,omitempty"`
	TmpfsMode   uint32 `json:"tmpfsMode,omitempty"`
	NoExec      bool   `json:"noExec,omitempty"`
	NoSUID      bool   `json:"noSUID,omitempty"`
	NoDev       bool   `json:"noDev,omitempty"`
}

// RuntimeNamespaceMode represents Linux-domain namespace scoping.
type RuntimeNamespaceMode string

const (
	NSModePrivate   RuntimeNamespaceMode = "private"
	NSModeHost      RuntimeNamespaceMode = "host"
	NSModeNone      RuntimeNamespaceMode = "none"
	NSModeContainer RuntimeNamespaceMode = "container"
)

type RuntimeNamespaceRef struct {
	Mode            RuntimeNamespaceMode `json:"mode"`
	TargetContainer string               `json:"targetContainer,omitempty"`
	TargetOwner     string               `json:"targetOwner,omitempty"`
	TargetDomainID  string               `json:"targetDomainID,omitempty"`
}

type RuntimeNamespaceConfig struct {
	PID     RuntimeNamespaceRef `json:"pid"`
	IPC     RuntimeNamespaceRef `json:"ipc"`
	UTS     RuntimeNamespaceRef `json:"uts"`
	Mount   RuntimeNamespaceRef `json:"mount"`
	Network RuntimeNamespaceRef `json:"network"`
	User    RuntimeNamespaceRef `json:"user"`
	Cgroup  RuntimeNamespaceRef `json:"cgroup"`
	Time    RuntimeNamespaceRef `json:"time"`
}

func DefaultIsolatedNamespaces() RuntimeNamespaceConfig {
	p := RuntimeNamespaceRef{Mode: NSModePrivate}
	return RuntimeNamespaceConfig{
		PID: p, IPC: p, UTS: p, Mount: p, Network: p, User: p, Cgroup: p, Time: p,
	}
}

type OCIHookStage string

const (
	HookPrestart        OCIHookStage = "prestart"
	HookCreateRuntime   OCIHookStage = "createRuntime"
	HookCreateContainer OCIHookStage = "createContainer"
	HookStartContainer  OCIHookStage = "startContainer"
	HookPoststart       OCIHookStage = "poststart"
	HookPoststop        OCIHookStage = "poststop"
)

type OCIHookSpec struct {
	Stage   OCIHookStage `json:"stage"`
	Path    string       `json:"path"`
	Args    []string     `json:"args,omitempty"`
	Timeout int          `json:"timeout,omitempty"`
}

type RuntimeSecuritySpec struct {
	Privileged         bool              `json:"privileged,omitempty"`
	AllowHostDevices   bool              `json:"allowHostDevices,omitempty"` // Must be explicit; never implied by Privileged!
	Devices            []string          `json:"devices,omitempty"`
	NoNewPrivileges    bool              `json:"noNewPrivileges,omitempty"`
	SeccompProfile     string            `json:"seccompProfile,omitempty"` // "", "default", "unconfined", "custom"
	SeccompCustomBytes []byte            `json:"seccompCustomBytes,omitempty"`
	AppArmorProfile    string            `json:"appArmorProfile,omitempty"`
	SELinuxLabel       string            `json:"seLinuxLabel,omitempty"`
	CapAdd             []string          `json:"capAdd,omitempty"`
	CapDrop            []string          `json:"capDrop,omitempty"`
	Sysctls            map[string]string `json:"sysctls,omitempty"`
	Hooks              []OCIHookSpec     `json:"hooks,omitempty"`
	MaskedPaths        []string          `json:"maskedPaths,omitempty"`
	ReadonlyPaths      []string          `json:"readonlyPaths,omitempty"`
}

// SubIDRange represents one line from /etc/subuid or /etc/subgid.
type SubIDRange struct {
	User  string
	Start uint32
	Count uint32
}

// RootlessExecutionContext describes the nonprivileged Linux identity, subordinate ranges,
// and delegated cgroup v2 controllers for rootless execution.
type RootlessExecutionContext struct {
	Enabled             bool
	HostUID             uint32
	HostGID             uint32
	SubUID              SubIDRange
	SubGID              SubIDRange
	DelegatedCgroupRoot string
	DelegatedControl    []string
	RootlessNetworkMode string // "pasta", "slirp4netns", "rootlesskit-builtin", "none"
}

// RuntimeWorkloadContract is the complete validated execution contract for one container/job.
type RuntimeWorkloadContract struct {
	Owner                string
	DomainID             string // Distinct VM or trust domain identity
	SharedEngine         bool   // Multi-tenant/shared engine disallows host namespaces & privileged host devices
	AllowHostNamespace   bool
	AllowedHookDirs      []string
	AllowedWritableRoots []string
	Namespaces           RuntimeNamespaceConfig
	Mounts               []RuntimeMountSpec
	Security             RuntimeSecuritySpec
	Rootless             *RootlessExecutionContext
}

// ObservedGuestState represents the verified state observed inside the Linux guest domain
// after applying a RuntimeWorkloadContract.
type ObservedGuestState struct {
	DomainMeaning       string
	ReachableExternally bool
	MaskedPaths         []string
	ReadonlyPaths       []string
	NoNewPrivileges     bool
	EffectiveDevices    []string
	EffectiveSysctls    map[string]string
	RootlessActive      bool
	MappedSubUIDCount   uint32
	MappedSubGIDCount   uint32
}

// ValidateAndRealizeContract validates every mount, namespace, privilege, sysctl, hook,
// and rootless rule with ZERO silent downgrades and produces the expected ObservedGuestState.
func ValidateAndRealizeContract(w RuntimeWorkloadContract, caps HostKernelCapabilities) (ObservedGuestState, error) {
	if strings.TrimSpace(w.Owner) == "" || strings.TrimSpace(w.DomainID) == "" {
		return ObservedGuestState{}, errors.New("owner and domainID are required")
	}

	rootlessActive := w.Rootless != nil && w.Rootless.Enabled
	if rootlessActive {
		if err := validateRootlessContract(*w.Rootless, w, caps); err != nil {
			return ObservedGuestState{}, err
		}
	}

	if err := validateNamespaces(w, caps, rootlessActive); err != nil {
		return ObservedGuestState{}, err
	}
	if err := validateMounts(w, caps, rootlessActive); err != nil {
		return ObservedGuestState{}, err
	}
	effectiveDevices, err := validateSecurity(w, caps, rootlessActive)
	if err != nil {
		return ObservedGuestState{}, err
	}

	masked := w.Security.MaskedPaths
	if len(masked) == 0 && !w.Security.Privileged {
		masked = DefaultMaskedPaths()
	}
	readonly := w.Security.ReadonlyPaths
	if len(readonly) == 0 && !w.Security.Privileged {
		readonly = DefaultReadonlyPaths()
	}

	domainMeaning := "guest-linux-isolated-netns"
	reachable := true
	switch w.Namespaces.Network.Mode {
	case NSModeHost:
		domainMeaning = "guest-linux-vm-host-netns (not macOS host kernel)"
	case NSModeNone:
		domainMeaning = "guest-linux-loopback-only-netns"
		reachable = false
	case NSModeContainer:
		domainMeaning = "guest-linux-shared-container-netns:" + w.Namespaces.Network.TargetContainer
	}

	sysCopy := make(map[string]string, len(w.Security.Sysctls))
	for k, v := range w.Security.Sysctls {
		sysCopy[k] = v
	}
	obs := ObservedGuestState{
		DomainMeaning:       domainMeaning,
		ReachableExternally: reachable,
		MaskedPaths:         masked,
		ReadonlyPaths:       readonly,
		NoNewPrivileges:     w.Security.NoNewPrivileges,
		EffectiveDevices:    effectiveDevices,
		EffectiveSysctls:    sysCopy,
		RootlessActive:      rootlessActive,
	}
	if rootlessActive {
		obs.MappedSubUIDCount = w.Rootless.SubUID.Count
		obs.MappedSubGIDCount = w.Rootless.SubGID.Count
	}
	return obs, nil
}

// ValidateCrossJobIsolation verifies that two independent VM/owner jobs never share
// namespaces, writable host mount roots, or privileged host devices.
func ValidateCrossJobIsolation(a, b RuntimeWorkloadContract) error {
	if a.DomainID == b.DomainID && a.Owner != b.Owner {
		return fmt.Errorf("%w: distinct owners %q and %q cannot share domain %q", ErrCrossJobIsolationViolation, a.Owner, b.Owner, a.DomainID)
	}
	checkNS := func(name string, ra, rb RuntimeNamespaceRef) error {
		if ra.Mode == NSModeHost && rb.Mode == NSModeHost && a.DomainID == b.DomainID {
			return fmt.Errorf("%w: jobs share host %s namespace in domain %q", ErrCrossJobIsolationViolation, name, a.DomainID)
		}
		if ra.Mode == NSModeContainer && rb.Mode == NSModeContainer && ra.TargetContainer != "" && ra.TargetContainer == rb.TargetContainer && a.Owner != b.Owner {
			return fmt.Errorf("%w: cross-owner jobs target same %s container %q", ErrCrossJobIsolationViolation, name, ra.TargetContainer)
		}
		return nil
	}
	for _, pair := range []struct {
		name   string
		ra, rb RuntimeNamespaceRef
	}{
		{"pid", a.Namespaces.PID, b.Namespaces.PID},
		{"ipc", a.Namespaces.IPC, b.Namespaces.IPC},
		{"network", a.Namespaces.Network, b.Namespaces.Network},
		{"mount", a.Namespaces.Mount, b.Namespaces.Mount},
	} {
		if err := checkNS(pair.name, pair.ra, pair.rb); err != nil {
			return err
		}
	}

	// Check for overlapping writable host bind roots across independent jobs.
	for _, ma := range a.Mounts {
		if ma.Type == "tmpfs" || ma.ReadOnly {
			continue
		}
		srcA := filepath.Clean(ma.Source)
		for _, mb := range b.Mounts {
			if mb.Type == "tmpfs" || mb.ReadOnly {
				continue
			}
			srcB := filepath.Clean(mb.Source)
			if runtimePathsOverlap(srcA, srcB) {
				return fmt.Errorf("%w: jobs overlap writable host root %q and %q", ErrCrossJobIsolationViolation, srcA, srcB)
			}
		}
	}

	// Check for shared non-standard host devices across jobs.
	for _, da := range a.Security.Devices {
		if safeDefaultDevices[da] {
			continue
		}
		if slices.Contains(b.Security.Devices, da) {
			return fmt.Errorf("%w: jobs share privileged host device %q", ErrCrossJobIsolationViolation, da)
		}
	}
	return nil
}

func validateMounts(w RuntimeWorkloadContract, caps HostKernelCapabilities, rootless bool) error {
	for _, m := range w.Mounts {
		if !filepath.IsAbs(m.Destination) {
			return fmt.Errorf("%w: mount destination %q must be absolute", ErrUnsupportedRuntimeControl, m.Destination)
		}
		switch m.Type {
		case "bind", "rbind":
			if strings.TrimSpace(m.Source) == "" || !filepath.IsAbs(m.Source) {
				return fmt.Errorf("%w: bind mount source %q must be absolute", ErrUnsupportedRuntimeControl, m.Source)
			}
			cleanSrc := filepath.Clean(m.Source)
			if !m.ReadOnly {
				for _, reserved := range reservedHostWriteRoots {
					if cleanSrc == reserved || (reserved != "/" && strings.HasPrefix(cleanSrc, reserved+"/")) {
						return fmt.Errorf("%w: writable bind mount of reserved host root %q is refused", ErrCrossJobIsolationViolation, cleanSrc)
					}
				}
				if len(w.AllowedWritableRoots) > 0 && !isUnderAnyRoot(cleanSrc, w.AllowedWritableRoots) {
					return fmt.Errorf("%w: writable bind mount %q is outside authorized workspace roots", ErrCrossJobIsolationViolation, cleanSrc)
				}
			}
			if m.Propagation != "" {
				switch m.Propagation {
				case "rprivate", "private", "rslave", "slave":
					// Allowed across standard and rootless engines.
				case "rshared", "shared":
					if rootless || w.SharedEngine {
						return fmt.Errorf("%w: mount propagation %q is refused in rootless or shared-engine mode (no silent downgrade)", ErrUnsupportedRuntimeControl, m.Propagation)
					}
				default:
					return fmt.Errorf("%w: unknown mount propagation %q", ErrUnsupportedRuntimeControl, m.Propagation)
				}
			}
			if m.IDMapped && !caps.IDMappedMounts {
				return fmt.Errorf("%w: idmapped mount requested for %q but kernel lacks idmapped mount support", ErrUnsupportedRuntimeControl, m.Destination)
			}
		case "tmpfs":
			if m.TmpfsSize < 0 {
				return fmt.Errorf("%w: negative tmpfs size %d", ErrUnsupportedRuntimeControl, m.TmpfsSize)
			}
			if m.TmpfsMode > 0o1777 {
				return fmt.Errorf("%w: invalid tmpfs mode 0%o", ErrUnsupportedRuntimeControl, m.TmpfsMode)
			}
			if m.Propagation != "" && m.Propagation != "private" && m.Propagation != "rprivate" {
				return fmt.Errorf("%w: tmpfs does not support propagation %q", ErrUnsupportedRuntimeControl, m.Propagation)
			}
		default:
			return fmt.Errorf("%w: unsupported mount type %q", ErrUnsupportedRuntimeControl, m.Type)
		}
	}
	return nil
}

func validateNamespaces(w RuntimeWorkloadContract, caps HostKernelCapabilities, rootless bool) error {
	checkRef := func(kind string, ref RuntimeNamespaceRef, allowNone bool) error {
		mode := ref.Mode
		if mode == "" {
			mode = NSModePrivate
		}
		switch mode {
		case NSModePrivate:
			return nil
		case NSModeNone:
			if !allowNone {
				return fmt.Errorf("%w: namespace %q does not support mode none", ErrNamespacePolicyRefused, kind)
			}
			return nil
		case NSModeHost:
			if w.SharedEngine || rootless || !w.AllowHostNamespace {
				return fmt.Errorf("%w: host %s namespace refused on shared/rootless engine", ErrNamespacePolicyRefused, kind)
			}
			return nil
		case NSModeContainer:
			if strings.TrimSpace(ref.TargetContainer) == "" {
				return fmt.Errorf("%w: container %s namespace requires targetContainer", ErrNamespacePolicyRefused, kind)
			}
			if ref.TargetOwner != "" && ref.TargetOwner != w.Owner {
				return fmt.Errorf("%w: owner %q cannot join %s namespace owned by %q", ErrCrossJobIsolationViolation, w.Owner, kind, ref.TargetOwner)
			}
			if ref.TargetDomainID != "" && ref.TargetDomainID != w.DomainID {
				return fmt.Errorf("%w: domain %q cannot join %s namespace in domain %q", ErrCrossJobIsolationViolation, w.DomainID, kind, ref.TargetDomainID)
			}
			return nil
		default:
			return fmt.Errorf("%w: unknown %s namespace mode %q", ErrUnsupportedRuntimeControl, kind, mode)
		}
	}

	if err := checkRef("pid", w.Namespaces.PID, false); err != nil {
		return err
	}
	if err := checkRef("ipc", w.Namespaces.IPC, false); err != nil {
		return err
	}
	if err := checkRef("uts", w.Namespaces.UTS, false); err != nil {
		return err
	}
	if err := checkRef("mount", w.Namespaces.Mount, false); err != nil {
		return err
	}
	if err := checkRef("network", w.Namespaces.Network, true); err != nil {
		return err
	}
	if err := checkRef("user", w.Namespaces.User, false); err != nil {
		return err
	}
	if err := checkRef("cgroup", w.Namespaces.Cgroup, false); err != nil {
		return err
	}
	if w.Namespaces.Time.Mode != "" && w.Namespaces.Time.Mode != NSModePrivate && !caps.TimeNamespace {
		return fmt.Errorf("%w: time namespace requested but kernel lacks timens support", ErrUnsupportedRuntimeControl)
	}
	return nil
}

func validateSecurity(w RuntimeWorkloadContract, caps HostKernelCapabilities, rootless bool) ([]string, error) {
	sec := w.Security

	// Privileged NEVER implies arbitrary host devices automatically; explicit devices still check policy.
	if sec.Privileged && (w.SharedEngine || rootless) {
		return nil, fmt.Errorf("%w: --privileged is refused on shared or rootless engines", ErrDevicePolicyRefused)
	}
	effectiveDevices := make([]string, 0, len(safeDefaultDevices)+len(sec.Devices))
	for d := range safeDefaultDevices {
		effectiveDevices = append(effectiveDevices, d)
	}
	for _, dev := range sec.Devices {
		cleanDev := filepath.Clean(dev)
		if safeDefaultDevices[cleanDev] {
			continue
		}
		if rootless || w.SharedEngine || !sec.AllowHostDevices {
			return nil, fmt.Errorf("%w: host device %q requires explicit single-tenant AllowHostDevices grant (not implied by --privileged)", ErrDevicePolicyRefused, cleanDev)
		}
		effectiveDevices = append(effectiveDevices, cleanDev)
	}
	slices.Sort(effectiveDevices)

	// Seccomp: never silently drop a requested seccomp profile.
	switch sec.SeccompProfile {
	case "", "unconfined":
	case "default":
		if !caps.Seccomp {
			return nil, fmt.Errorf("%w: seccomp default requested but kernel lacks seccomp support", ErrUnsupportedRuntimeControl)
		}
	case "custom":
		if !caps.Seccomp {
			return nil, fmt.Errorf("%w: custom seccomp profile requested but kernel lacks seccomp support", ErrUnsupportedRuntimeControl)
		}
		if len(sec.SeccompCustomBytes) == 0 {
			return nil, fmt.Errorf("%w: custom seccomp profile is empty", ErrUnsupportedRuntimeControl)
		}
	default:
		return nil, fmt.Errorf("%w: unknown seccomp profile %q", ErrUnsupportedRuntimeControl, sec.SeccompProfile)
	}

	// LSM policies (AppArmor / SELinux): explicit error if requested without kernel support.
	if sec.AppArmorProfile != "" && sec.AppArmorProfile != "unconfined" && !caps.AppArmor {
		return nil, fmt.Errorf("%w: AppArmor profile %q requested but kernel AppArmor LSM is unavailable", ErrUnsupportedRuntimeControl, sec.AppArmorProfile)
	}
	if sec.SELinuxLabel != "" && !caps.SELinux {
		return nil, fmt.Errorf("%w: SELinux label %q requested but kernel SELinux LSM is unavailable", ErrUnsupportedRuntimeControl, sec.SELinuxLabel)
	}

	// Capabilities validation.
	for _, capName := range append(append([]string(nil), sec.CapAdd...), sec.CapDrop...) {
		if capName == "ALL" {
			continue
		}
		if !strings.HasPrefix(capName, "CAP_") || len(capName) <= 4 {
			return nil, fmt.Errorf("%w: invalid Linux capability %q", ErrUnsupportedRuntimeControl, capName)
		}
	}

	// Sysctls: only safe namespaced sysctls are permitted in private namespaces.
	for k := range sec.Sysctls {
		if err := validateSysctl(k, w); err != nil {
			return nil, err
		}
	}

	// OCI Hooks: validate stage and strictly confine path to AllowedHookDirs.
	for _, h := range sec.Hooks {
		switch h.Stage {
		case HookPrestart, HookCreateRuntime, HookCreateContainer, HookStartContainer, HookPoststart, HookPoststop:
		default:
			return nil, fmt.Errorf("%w: unknown OCI hook stage %q", ErrHookAuthorityRefused, h.Stage)
		}
		if !filepath.IsAbs(h.Path) || strings.Contains(h.Path, "..") {
			return nil, fmt.Errorf("%w: OCI hook path %q must be a clean absolute path", ErrHookAuthorityRefused, h.Path)
		}
		cleanHook := filepath.Clean(h.Path)
		if len(w.AllowedHookDirs) == 0 || !isUnderAnyRoot(cleanHook, w.AllowedHookDirs) {
			return nil, fmt.Errorf("%w: OCI hook %q is outside authorized hook directories", ErrHookAuthorityRefused, cleanHook)
		}
	}

	return effectiveDevices, nil
}

func validateSysctl(key string, w RuntimeWorkloadContract) error {
	switch {
	case strings.HasPrefix(key, "net."):
		if w.Namespaces.Network.Mode == NSModeHost {
			return fmt.Errorf("%w: net.* sysctl %q refused when sharing host network namespace", ErrSysctlPolicyRefused, key)
		}
		return nil
	case strings.HasPrefix(key, "kernel.shm"), strings.HasPrefix(key, "kernel.msg"), key == "kernel.sem", strings.HasPrefix(key, "fs.mqueue."):
		if w.Namespaces.IPC.Mode == NSModeHost {
			return fmt.Errorf("%w: IPC sysctl %q refused when sharing host IPC namespace", ErrSysctlPolicyRefused, key)
		}
		return nil
	default:
		return fmt.Errorf("%w: host-wide/unsafe sysctl %q is refused", ErrSysctlPolicyRefused, key)
	}
}

func validateRootlessContract(rl RootlessExecutionContext, w RuntimeWorkloadContract, caps HostKernelCapabilities) error {
	if !caps.RootlessKit {
		return fmt.Errorf("%w: rootless execution requested but rootlesskit capability unavailable", ErrUnsupportedRuntimeControl)
	}
	if rl.HostUID == 0 || rl.HostGID == 0 {
		return fmt.Errorf("%w: rootless runtime must run under a nonprivileged Linux UID/GID (> 0)", ErrRootlessContractViolation)
	}
	if rl.SubUID.Count < 65536 || rl.SubGID.Count < 65536 {
		return fmt.Errorf("%w: subordinate UID/GID ranges require at least 65536 IDs (got uid=%d gid=%d)", ErrRootlessContractViolation, rl.SubUID.Count, rl.SubGID.Count)
	}
	if rl.SubUID.Start == 0 || rl.SubGID.Start == 0 {
		return fmt.Errorf("%w: subordinate ID mapping must not start at host root ID 0", ErrRootlessContractViolation)
	}
	if !caps.CgroupV2 || strings.TrimSpace(rl.DelegatedCgroupRoot) == "" {
		return fmt.Errorf("%w: rootless runtime requires delegated cgroup v2 root", ErrRootlessContractViolation)
	}
	for _, reqCG := range []string{"cpu", "memory", "pids"} {
		if !slices.Contains(rl.DelegatedControl, reqCG) {
			return fmt.Errorf("%w: missing required delegated cgroup v2 controller %q", ErrRootlessContractViolation, reqCG)
		}
	}
	switch rl.RootlessNetworkMode {
	case "pasta", "slirp4netns", "rootlesskit-builtin", "none":
	default:
		return fmt.Errorf("%w: unsupported rootless network mode %q", ErrRootlessContractViolation, rl.RootlessNetworkMode)
	}
	if w.Security.AllowHostDevices {
		return fmt.Errorf("%w: rootless jobs cannot claim implicit or explicit host device grants", ErrRootlessContractViolation)
	}
	return nil
}

// ParseSubIDFile parses `/etc/subuid` or `/etc/subgid` lines (`user:start:count`).
func ParseSubIDFile(content string) ([]SubIDRange, error) {
	var ranges []SubIDRange
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) != 3 {
			return nil, fmt.Errorf("malformed subid entry %q", line)
		}
		start, err1 := strconv.ParseUint(parts[1], 10, 32)
		count, err2 := strconv.ParseUint(parts[2], 10, 32)
		if err1 != nil || err2 != nil || count == 0 {
			return nil, fmt.Errorf("invalid subid numbers in %q", line)
		}
		ranges = append(ranges, SubIDRange{User: parts[0], Start: uint32(start), Count: uint32(count)})
	}
	return ranges, nil
}

func runtimePathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	if a == "/" || b == "/" {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func isUnderAnyRoot(path string, roots []string) bool {
	clean := filepath.Clean(path)
	for _, r := range roots {
		cr := filepath.Clean(r)
		if clean == cr || strings.HasPrefix(clean, cr+"/") {
			return true
		}
	}
	return false
}
