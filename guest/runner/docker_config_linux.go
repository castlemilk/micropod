package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const engineRoot = "/var/lib/micropod/engine"
const tcpQueueSysctl = "net.ipv4.tcp_limit_output_bytes"
const dockerCPUGroupLabel = "io.micropod.ci.cpu-group"

var dockerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

type dockerMount struct {
	Type, Source, Target string
	ReadOnly             bool
	// NoCopy disables image-to-volume copy-up when set via VolumeOptions.NoCopy
	// or `:nocopy` in Binds; kept out of VolumeOptions so VolumeOptions remains
	// engine-only for Subpath.
	NoCopy bool `json:"MicropodNoCopy,omitempty"`
	// VolumeOptions.Subpath mounts a volume's directory or file below its
	// root. Only the engine sets it: a child of a delegated socket that binds
	// a path in a volume its creator mounts gets that volume's mount at the
	// path (ownerViewBinds); a request that names one is refused at parse.
	VolumeOptions *dockerVolumeOptions `json:",omitempty"`
	tmpfs         *dockerTmpfsOptions
	// root, when set, is the bind source of a delegated socket's owner that
	// this child's bind lies in (dockerRecord.BindRoots): the bind resolves
	// below it (openMountWithin), never from the workspace.
	root string
	// extraRoot, when set, is the authorized confinement root inside an extra
	// Virtio-FS share (dockerRecord.ExtraBindRoots): the bind resolves strictly
	// below it via openMount.
	extraRoot string
	// copiedFrom is the container (as --volumes-from named it) whose record
	// the mount was copied from (resolveVolumesFrom), so a bind's source is
	// already the host's spelling, which ownerView leaves as it is. Only a
	// create sets it.
	copiedFrom string
}

type dockerVolumeOptions struct {
	Subpath string `json:",omitempty"`
}

// subpath is the path below the volume's root m mounts ("" for the root).
func (m dockerMount) subpath() string {
	if m.Type != "volume" || m.VolumeOptions == nil {
		return ""
	}
	return m.VolumeOptions.Subpath
}

type dockerHost struct {
	PortBindings                          portMap
	PublishAllPorts                       bool
	Binds                                 []string
	Mounts                                []dockerMount
	Tmpfs                                 map[string]string `json:",omitempty"`
	AutoRemove, ReadonlyRootfs            bool
	ConsoleSize                           []uint16 `json:",omitempty"`
	Memory, NanoCpus, CpuQuota, CpuPeriod int64
	CpuShares                             int64  `json:",omitempty"`
	CpusetCpus                            string `json:",omitempty"`
	PidsLimit                             *int64
	NetworkMode                           string
	LogConfig                             dockerLogConfig
	CapDrop                               []string
	Sysctls                               map[string]string `json:",omitempty"`
	Ulimits                               []dockerUlimit    `json:",omitempty"`
	RestartPolicy                         dockerRestartPolicy
	ShmSize                               int64    `json:",omitempty"`
	Init                                  *bool    `json:",omitempty"`
	ExtraHosts                            []string `json:",omitempty"`
	Dns, DnsSearch, DnsOptions            []string `json:",omitempty"`
	GroupAdd                              []string `json:",omitempty"`
	Links                                 []string `json:",omitempty"`
	VolumesFrom                           []string `json:",omitempty"`
	OomScoreAdj                           int64    `json:",omitempty"`
	// CapAdd names capabilities by their names without CAP_ ("ALL" for
	// every one): only ones every container has (refusePrivilegeOptions
	// refuses any other) unless the create was allowed privileges
	// (docker_privileged_linux.go). What a CapDrop of ALL keeps (configure).
	CapAdd []string `json:",omitempty"`
	// The privileges an allowed create asked for (privilegedAllowed); a
	// create that was not allowed them has none of these set.
	Privileged    bool           `json:",omitempty"`
	SecurityOpt   []string       `json:",omitempty"`
	Devices       []dockerDevice `json:",omitempty"`
	MaskedPaths   *[]string      `json:",omitempty"`
	ReadonlyPaths *[]string      `json:",omitempty"`
}
type dockerConfig struct {
	Aliases                           []string                         `json:"MicropodAliases,omitempty"`
	Endpoints                         map[string]dockerEndpointOptions `json:"-"`
	ExposedPorts                      map[string]struct{}
	Image, WorkingDir, User, Hostname string
	Entrypoint, Cmd, Env              []string
	Domainname                        string              `json:",omitempty"`
	StopSignal                        string              `json:",omitempty"`
	StopTimeout                       *int                `json:",omitempty"`
	Volumes                           map[string]struct{} `json:",omitempty"`
	// AnonymousVolumes are the volumes the create made for Volumes and for
	// mounts that name no volume (docker_create_options_linux.go): they go
	// with the container on `rm -v` and on an AutoRemove exit.
	AnonymousVolumes []string `json:"MicropodAnonymousVolumes,omitempty"`
	// InheritedVolumes are the anonymous volumes of the containers
	// --volumes-from named (theirs, or inherited so) that the create mounts
	// (resolveVolumesFrom): they go with the container as its own do, when
	// nothing else uses them. The engine's record only, never in inspect; a
	// record without it (an older engine's) inherited none.
	InheritedVolumes                        []string            `json:"MicropodInheritedVolumes,omitempty"`
	Healthcheck                             *dockerHealthConfig `json:",omitempty"`
	Shell                                   []string            `json:",omitempty"`
	Labels                                  map[string]string
	HostConfig                              dockerHost
	AttachStdin, AttachStdout, AttachStderr bool
	Tty, OpenStdin, StdinOnce               bool
	// UnsetEnv are the names the create's bare `-e NAME` (one the client
	// does not set) unsets, kept apart from Env (splitUnsetEnv): an engine
	// from before them, after a rollback, reads Env with no bare name it
	// would set empty, and ignores this field.
	UnsetEnv []string `json:"MicropodUnsetEnv,omitempty"`
	// standIn is the stand-in a create's request is served as
	// (dockerRecord.StandIn), set by the create route; never read from or
	// written to JSON.
	standIn string
}

// clearEngineFields drops what a create body said for the fields that are the
// engine's record of a container rather than Docker options (those tagged
// Micropod..., and a mount's VolumeOptions): the engine sets them itself, from
// what the create asks for. Taken from a body, MicropodAnonymousVolumes (or
// MicropodInheritedVolumes) would name a volume, another job's or a path
// outside the volume store, for the engine to remove with the container or
// when its create fails. What a client may send in VolumeOptions (NoCopy)
// changes nothing here; a subpath only the engine sets
// (dockerMount.VolumeOptions, ownerViewBinds), and one a body names is
// refused with the rest of the mount's options.
func (c *dockerConfig) clearEngineFields() {
	c.Aliases = nil
	c.AnonymousVolumes = nil
	c.InheritedVolumes = nil
	c.UnsetEnv = nil
	for i := range c.HostConfig.Mounts {
		c.HostConfig.Mounts[i].VolumeOptions = nil
		c.HostConfig.Mounts[i].NoCopy = false
	}
}

// The CLI sends many empty defaults even for a plain "docker run". A meaningful
// unsupported option must fail before acquiring a pod, especially an isolation option.
func emptyOption(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case float64:
		return x == 0
	case string:
		return x == ""
	case map[string]any:
		for _, e := range x {
			if !emptyOption(e) {
				return false
			}
		}
		return true
	case []any:
		return len(x) == 0
	default:
		return false
	}
}
func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }
func supportedOptions(m map[string]any, names string) error {
	for k, v := range m {
		if !strings.Contains(" "+names+" ", " "+k+" ") && !emptyOption(v) {
			return fmt.Errorf("unsupported Docker option %s", k)
		}
	}
	return nil
}
func parseDockerConfig(body []byte) (dockerConfig, error) {
	return parseDockerConfigWith(body, false)
}

// parseDockerConfigWith is parseDockerConfig for a request that may
// (privileged) or may not ask for privileges: --privileged, --cap-add beyond
// what every container has, --device, --security-opt beyond
// no-new-privileges, masked and read-only paths (privilegedAllowed decides).
func parseDockerConfigWith(body []byte, privileged bool) (dockerConfig, error) {
	var spec dockerConfig
	var raw map[string]any
	if err := json.Unmarshal(body, &spec); err != nil {
		return spec, err
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return spec, err
	}
	// No Docker field, so ignored, as dockerd ignores one (and raw drops it).
	spec.clearEngineFields()
	dropUnknownDockerFields(raw, dockerConfigFields)
	delete(raw, "ArgsEscaped") // Windows only
	delete(raw, "OnBuild")     // an image's, kept by dockerd and never run
	if err := refuseSharedKernelOptions(raw); err != nil {
		return spec, err
	}
	if err := supportedOptions(raw, "ExposedPorts Image WorkingDir User Entrypoint Cmd Env Labels HostConfig AttachStdin AttachStdout AttachStderr Tty OpenStdin StdinOnce Hostname Domainname NetworkingConfig Healthcheck Shell StopSignal StopTimeout Volumes"); err != nil {
		return spec, err
	}
	if err := supportedOptions(obj(raw["Healthcheck"]), "Test Interval Timeout StartPeriod StartInterval Retries"); err != nil {
		return spec, err
	}
	if err := spec.Healthcheck.validate(); err != nil {
		return spec, err
	}
	if !validDockerHealthShell(spec.Shell) {
		return spec, errors.New("invalid Docker Shell")
	}
	if value := raw["NetworkingConfig"]; value != nil {
		netcfg, ok := value.(map[string]any)
		if !ok {
			return spec, errors.New("invalid Docker networking configuration")
		}
		if err := supportedOptions(netcfg, "EndpointsConfig"); err != nil {
			return spec, err
		}
		if err := spec.parseDockerEndpoints(netcfg["EndpointsConfig"]); err != nil {
			return spec, err
		}
	}
	if h, ok := raw["HostConfig"].(map[string]any); ok {
		// These sentinel values are sent by the Docker CLI for an ordinary container.
		if policy := obj(h["RestartPolicy"]); policy["Name"] == "no" {
			delete(policy, "Name")
		}
		if h["MemorySwappiness"] == float64(-1) {
			delete(h, "MemorySwappiness")
		}
		switch mode, _ := h["PidMode"].(string); {
		case mode == "host":
			return spec, errors.New("--pid=host is not available: a container shares the machine's kernel, not its process namespace (every container on the machine, other jobs' included, would be in its reach)")
		case mode != "":
			return spec, fmt.Errorf("unsupported PID mode %q: a container has its own process namespace", mode)
		}
		delete(h, "PidMode")
		dropUnknownDockerFields(h, dockerHostFields)
		// The CLI writes the file itself; Windows-only resources.
		for _, k := range []string{"ContainerIDFile", "CpuCount", "CpuPercent", "IOMaximumIOps", "IOMaximumBandwidth"} {
			delete(h, k)
		}
		// Privileges first, by what they ask for (docker_standin_linux.go):
		// --cap-add and --security-opt of what every container has are kept,
		// any other is refused naming it, before the shared kernel's refusals
		// below, which then refuse such a field in another letter case too.
		// A create allowed privileges keeps what it asked for
		// (docker_privileged_linux.go).
		if privileged {
			if err := takePrivilegeOptions(h); err != nil {
				return spec, err
			}
		} else if err := refusePrivilegeOptions(h); err != nil {
			return spec, err
		}
		if err := refuseSharedKernelOptions(h); err != nil {
			return spec, err
		}
		// Accepted, with no effect of their own here: the guest has no swap,
		// and one memory node.
		for _, k := range []string{"MemoryReservation", "MemorySwap", "MemorySwappiness"} {
			delete(h, k)
		}
		if mems, _ := h["CpusetMems"].(string); mems == "" || mems == "0" {
			delete(h, "CpusetMems")
		}
		if err := supportedOptions(h, "PortBindings PublishAllPorts Binds Mounts Tmpfs AutoRemove ReadonlyRootfs ConsoleSize Memory NanoCpus CpuQuota CpuPeriod CpuShares CpusetCpus PidsLimit NetworkMode LogConfig CapDrop Sysctls Ulimits RestartPolicy ShmSize Init ExtraHosts Dns DnsSearch DnsOptions GroupAdd Links VolumesFrom OomScoreAdj"); err != nil {
			return spec, err
		}
		if raw, ok := h["Ulimits"].([]any); ok {
			for _, v := range raw {
				if err := supportedOptions(obj(v), "Name Soft Hard"); err != nil {
					return spec, err
				}
			}
		}
		for k := range obj(h["LogConfig"]) {
			if k != "Type" && k != "Config" {
				return spec, fmt.Errorf("unsupported Docker log configuration field %q", k)
			}
		}
		if mounts, ok := h["Mounts"].([]any); ok {
			for idx, v := range mounts {
				if obj, ok := v.(map[string]any); ok {
					if vo, ok := obj["VolumeOptions"].(map[string]any); ok && obj["Type"] == "volume" {
						delete(vo, "Labels") // a new volume's; the engine keeps none for it
						if err := supportedOptions(vo, "NoCopy"); err != nil {
							return spec, err
						}
						if nc, _ := vo["NoCopy"].(bool); nc && idx < len(spec.HostConfig.Mounts) {
							spec.HostConfig.Mounts[idx].NoCopy = true
						}
						delete(obj, "VolumeOptions")
					}
					if bo, ok := obj["BindOptions"].(map[string]any); ok && obj["Type"] == "bind" {
						if p, _ := bo["Propagation"].(string); p == "rprivate" || p == "private" {
							delete(bo, "Propagation")
						}
						delete(bo, "CreateMountpoint")
						if err := supportedOptions(bo, ""); err != nil {
							return spec, fmt.Errorf("bind option %w", err)
						}
						delete(obj, "BindOptions")
					}
					delete(obj, "Consistency") // macOS file sharing only
					if to, ok := obj["TmpfsOptions"].(map[string]any); ok && obj["Type"] == "tmpfs" {
						if err := supportedOptions(to, "SizeBytes Mode"); err != nil {
							return spec, fmt.Errorf("tmpfs option %w", err)
						}
						delete(obj, "TmpfsOptions")
					}
					if err := supportedOptions(obj, "Type Source Target ReadOnly"); err != nil {
						return spec, err
					}
				}
			}
		}
	}
	if err := spec.normalizeDockerMounts(body); err != nil {
		return spec, err
	}
	if _, err := spec.requestedPorts(); err != nil {
		return spec, err
	}
	if spec.Image == "" {
		return spec, errors.New("image is required")
	}
	spec.HostConfig.CapAdd = capabilityNames(spec.HostConfig.CapAdd)
	if !privileged {
		// Refused above when set; what a request spelt empty changes nothing
		// (an empty MaskedPaths would unmask /proc).
		spec.HostConfig.Privileged, spec.HostConfig.SecurityOpt, spec.HostConfig.Devices = false, nil, nil
		spec.HostConfig.MaskedPaths, spec.HostConfig.ReadonlyPaths = nil, nil
	}
	if err := validateDockerDevices(spec.HostConfig.Devices); err != nil {
		return spec, err
	}
	h := spec.HostConfig
	spec.HostConfig.LogConfig = h.LogConfig.withDefault()
	if err := spec.HostConfig.LogConfig.validate(); err != nil {
		return spec, err
	}
	if size := h.ConsoleSize; len(size) != 0 {
		switch {
		case len(size) != 2:
			return spec, errors.New("console size requires a TTY and two positive dimensions")
		case !spec.Tty || (size[0] == 0 && size[1] == 0):
			// Docker CLI >=29 sends HostConfig.ConsoleSize from stdout's terminal
			// dimensions even when -t (Tty) is false; dockerd ignores it without a TTY.
			spec.HostConfig.ConsoleSize = nil
		case size[0] == 0 || size[1] == 0:
			return spec, errors.New("console size requires a TTY and two positive dimensions")
		}
	}
	if h.CpuShares < 0 {
		return spec, errors.New("CPU shares must be nonnegative")
	}
	if err := validateDockerCPUSet(h.CpusetCpus); err != nil {
		return spec, err
	}
	if err := validateDockerUlimits(h.Ulimits); err != nil {
		return spec, err
	}
	for key, raw := range h.Sysctls {
		normalized, err := validateContainerSysctl(key, raw)
		if err != nil {
			return spec, err
		}
		h.Sysctls[key] = normalized
	}
	switch {
	case h.NetworkMode == "host":
		return spec, errors.New("--network host is not available on a shared engine: the machine's network namespace, and every port on it, is shared by every job on it (publish a port with -p instead)")
	case strings.HasPrefix(h.NetworkMode, "container:"):
		return spec, errors.New("--network container:NAME is not available: a container's network namespace is its own (put both containers on one network and reach the other by name)")
	case !dockerName.MatchString(networkName(h.NetworkMode)):
		return spec, errors.New("invalid network mode")
	}
	if err := h.RestartPolicy.validate(h.AutoRemove); err != nil {
		return spec, err
	}
	if h.RestartPolicy.Name == "no" {
		spec.HostConfig.RestartPolicy.Name = ""
	}
	if _, err := dockerStopSignal(spec.StopSignal); err != nil {
		return spec, err
	}
	if spec.StopTimeout != nil && (*spec.StopTimeout < -1 || *spec.StopTimeout > 65535) {
		return spec, errors.New("invalid stop timeout: expected -1 or 0 to 65535 seconds")
	}
	if err := validateDockerExtraHosts(h.ExtraHosts); err != nil {
		return spec, err
	}
	if err := validateDockerDNS(h.Dns, h.DnsSearch, h.DnsOptions); err != nil {
		return spec, err
	}
	if err := validateDockerGroups(h.GroupAdd); err != nil {
		return spec, err
	}
	if err := validateDockerShmSize(h.ShmSize); err != nil {
		return spec, err
	}
	if h.OomScoreAdj < 0 || h.OomScoreAdj > 1000 {
		return spec, errors.New("--oom-score-adj: a container may only raise its score (0 to 1000): a lower one would make the kernel kill another job's processes first")
	}
	if spec.Domainname != "" && !dockerName.MatchString(spec.Domainname) {
		return spec, errors.New("invalid domain name")
	}
	if spec.Hostname != "" && (len(spec.Hostname) > 63 || !dockerName.MatchString(spec.Hostname)) {
		return spec, errors.New("invalid hostname: expected 1 to 63 of [A-Za-z0-9_.-]")
	}
	spec.HostConfig.CapDrop = capabilityNames(h.CapDrop)
	for _, cap := range spec.HostConfig.CapDrop {
		if cap == "" || strings.ContainsAny(cap, " \t\r\n/") {
			return spec, fmt.Errorf("invalid cap-drop capability %q", cap)
		}
	}
	if spec.WorkingDir != "" && !filepath.IsAbs(spec.WorkingDir) {
		return spec, errors.New("working directory must be absolute")
	}
	if h.Memory < 0 || h.NanoCpus < 0 || h.NanoCpus > 1e12 || h.CpuQuota < -1 || h.CpuPeriod < 0 || h.PidsLimit != nil && *h.PidsLimit < -1 || h.NanoCpus != 0 && (h.CpuQuota != 0 || h.CpuPeriod != 0) {
		return spec, errors.New("invalid requested resources")
	}
	if h.PidsLimit != nil && *h.PidsLimit == -1 {
		pids := int64(unlimitedPids)
		spec.HostConfig.PidsLimit = &pids
	}
	for _, kv := range spec.Env {
		if name, _, _ := strings.Cut(kv, "="); name == "" {
			return spec, errors.New("expected KEY=VALUE or KEY in environment")
		}
	}
	spec.Env, spec.UnsetEnv = splitUnsetEnv(spec.Env)
	if err := validateDockerUser(spec.User); err != nil {
		return spec, err
	}
	if len(h.Tmpfs) != 0 {
		if _, err := spec.mounts(); err != nil {
			return spec, err
		}
	}
	return spec, nil
}

func validateDockerCPUSet(request string) error {
	if request == "" {
		return nil
	}
	allowed, err := dockerAllowedCPUSet()
	if err != nil {
		return err
	}
	return checkDockerCPUSet(request, &allowed)
}

func dockerAllowedCPUSet() (unix.CPUSet, error) {
	controllers, err := os.ReadFile("/sys/fs/cgroup/cgroup.subtree_control")
	if err != nil || !slices.Contains(strings.Fields(string(controllers)), "cpuset") {
		return unix.CPUSet{}, errors.New("container CPU placement requires the delegated cpuset controller")
	}
	return workerCPUAffinity()
}

func workerCPUAffinity() (unix.CPUSet, error) {
	var allowed unix.CPUSet
	if err := unix.SchedGetaffinity(os.Getpid(), &allowed); err != nil {
		return allowed, fmt.Errorf("read worker CPU affinity: %w", err)
	}
	if allowed.Count() == 0 {
		return allowed, errors.New("worker has no available CPUs")
	}
	return allowed, nil
}

func dockerPlacementCPUs(allowed *unix.CPUSet) []string {
	count := allowed.Count()
	cpus := make([]string, 0, count)
	for cpu := 0; len(cpus) < count; cpu++ {
		if allowed.IsSet(cpu) {
			cpus = append(cpus, strconv.Itoa(cpu))
		}
	}
	return cpus
}

func checkDockerCPUSet(request string, allowed *unix.CPUSet) error {
	for _, item := range strings.Split(request, ",") {
		first, last, span := strings.Cut(item, "-")
		if !span {
			last = first
		}
		lo, loErr := strconv.ParseUint(first, 10, 31)
		hi, hiErr := strconv.ParseUint(last, 10, 31)
		if loErr != nil || hiErr != nil || lo > hi {
			return fmt.Errorf("invalid Docker CPU list item %q", item)
		}
		// Check the endpoint before walking a range supplied by the client.
		if !allowed.IsSet(int(hi)) {
			return fmt.Errorf("CPU %d is unavailable to the worker", hi)
		}
		for cpu := lo; cpu < hi; cpu++ {
			if !allowed.IsSet(int(cpu)) {
				return fmt.Errorf("CPU %d is unavailable to the worker", cpu)
			}
		}
	}
	return nil
}

// validateDockerUser accepts uid, name, uid:gid, name:group and mixtures.
// Names are resolved against the image at create (see runAsFor).
func validateDockerUser(user string) error {
	if user == "" {
		return nil
	}
	u, g, has := strings.Cut(user, ":")
	if !validUserToken(u) || has && !validUserToken(g) {
		return errors.New("invalid user: expected name|uid[:group|gid]")
	}
	return nil
}

func (h dockerHost) cpuBandwidth(quota, period int64) (int64, int64) {
	if h.NanoCpus > 0 {
		return max(1000, h.NanoCpus/10000), 100000
	}
	if h.CpuPeriod > 0 {
		period = h.CpuPeriod
	}
	// Docker's explicit -1 removes the child quota. Zero inherits the job default.
	return cmp.Or(h.CpuQuota, quota), period
}

// validateContainerSysctl allows strictly network-namespaced Linux sysctls
// that apply only inside the container's own netns and cannot affect the host
// or sibling containers.
func validateContainerSysctl(key, raw string) (string, error) {
	switch key {
	case tcpQueueSysctl:
		value, err := strconv.ParseUint(raw, 10, 31)
		if err != nil {
			return "", fmt.Errorf("%s requires a nonnegative 32-bit byte count", key)
		}
		return strconv.FormatUint(value, 10), nil
	case "net.ipv4.ip_unprivileged_port_start":
		value, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 16)
		if err != nil {
			return "", fmt.Errorf("%s requires a port number 0..65535", key)
		}
		return strconv.FormatUint(value, 10), nil
	case "net.core.somaxconn":
		value, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 16)
		if err != nil || value == 0 {
			return "", fmt.Errorf("%s requires a positive integer 1..65535", key)
		}
		return strconv.FormatUint(value, 10), nil
	case "net.ipv4.tcp_keepalive_time", "net.ipv4.tcp_keepalive_intvl", "net.ipv4.tcp_keepalive_probes":
		value, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 31)
		if err != nil || value == 0 {
			return "", fmt.Errorf("%s requires a positive 32-bit integer", key)
		}
		return strconv.FormatUint(value, 10), nil
	case "net.ipv4.ping_group_range":
		parts := strings.Fields(raw)
		if len(parts) != 2 {
			return "", fmt.Errorf("%s requires two nonnegative group IDs", key)
		}
		lo, err1 := strconv.ParseUint(parts[0], 10, 32)
		hi, err2 := strconv.ParseUint(parts[1], 10, 32)
		if err1 != nil || err2 != nil || lo > hi {
			return "", fmt.Errorf("%s requires valid min<=max group IDs", key)
		}
		return fmt.Sprintf("%d %d", lo, hi), nil
	case "net.ipv4.ip_local_port_range":
		parts := strings.Fields(raw)
		if len(parts) != 2 {
			return "", fmt.Errorf("%s requires two port numbers", key)
		}
		lo, err1 := strconv.ParseUint(parts[0], 10, 16)
		hi, err2 := strconv.ParseUint(parts[1], 10, 16)
		if err1 != nil || err2 != nil || lo < 1024 || lo > hi {
			return "", fmt.Errorf("%s requires 1024<=min<=max<=65535", key)
		}
		return fmt.Sprintf("%d %d", lo, hi), nil
	case "net.ipv4.conf.all.src_valid_mark",
		"net.ipv6.conf.all.disable_ipv6",
		"net.ipv6.conf.default.disable_ipv6":
		v := strings.TrimSpace(raw)
		if v != "0" && v != "1" {
			return "", fmt.Errorf("%s requires 0 or 1", key)
		}
		return v, nil
	default:
		return "", fmt.Errorf("unsupported container sysctl %q", key)
	}
}

// dockerLimits are what a container may use at most: memory bytes, CPU time
// (quota per period, a negative quota for none), processes and CPU shares.
type dockerLimits struct{ memory, quota, period, pids, shares int64 }

// limits are what configure gives a container with h, over the job's
// defaults (config: one CPU, 1 GiB, 512 processes, the runtime's 1024
// shares).
func (h dockerHost) limits() dockerLimits {
	l := dockerLimits{memory: jobMemory, pids: jobPids, shares: 1024}
	l.quota, l.period = h.cpuBandwidth(jobCPUQuota, jobCPUPeriod)
	if h.Memory > 0 {
		l.memory = h.Memory
	}
	if h.PidsLimit != nil && *h.PidsLimit > 0 {
		l.pids = *h.PidsLimit
	}
	if h.CpuShares > 0 {
		l.shares = min(max(h.CpuShares, 2), 262144)
	}
	return l
}

// applyDefaultLimits fills in what a create that names no limit gets under
// defaultLimits: none (cachePolicy.DefaultLimits): no CPU quota, the
// machine's memory and unlimitedPids processes, where the shipped default
// (limits) is one CPU, 1 GiB and 512. The values go into the container's
// record, so inspect shows them and a later policy change leaves the
// container as it was created. A limit the create names is kept. A
// privileged container gets these under either setting: a kind node or a
// Docker daemon runs a machine's worth of work, as it would under dockerd.
// Through a delegated socket the owner's limits still cap it
// (delegatedCreateLocked).
func (h *dockerHost) applyDefaultLimits(pol cachePolicy) {
	if !pol.unlimitedByDefault() && !h.Privileged {
		return
	}
	if h.NanoCpus == 0 && h.CpuQuota == 0 {
		h.CpuQuota = -1
	}
	if h.Memory == 0 {
		h.Memory = machineMemory()
	}
	if h.PidsLimit == nil || *h.PidsLimit == 0 {
		pids := int64(unlimitedPids)
		h.PidsLimit = &pids
	}
}

// unlimitedPids is the process limit of a container under defaultLimits:
// none: high enough for any build, low enough that one container's fork bomb
// leaves the machine its process table.
const unlimitedPids = 65536

// machineMemory is the machine's memory in bytes; 0 (no explicit limit, so
// the 1 GiB default) if the kernel does not say.
var machineMemory = sync.OnceValue(func() int64 {
	var sys unix.Sysinfo_t
	if unix.Sysinfo(&sys) != nil {
		return 0
	}
	return int64(sys.Totalram * uint64(sys.Unit))
})

// clampTo lowers what h asks above most to most, so the container gets at most
// those limits: a request for more, or for none (a CPU quota of -1), gets
// most's.
func (h *dockerHost) clampTo(most dockerLimits) {
	asked := h.limits()
	if asked.memory > most.memory {
		h.Memory = most.memory
	}
	if asked.pids > most.pids {
		pids := most.pids
		h.PidsLimit = &pids
	}
	if most.quota >= 0 && (asked.quota < 0 || float64(asked.quota)/float64(asked.period) > float64(most.quota)/float64(most.period)) {
		h.NanoCpus, h.CpuQuota, h.CpuPeriod = 0, most.quota, most.period
	}
	if asked.shares > most.shares {
		h.CpuShares = most.shares
	}
}

func (s dockerConfig) cpuGroup(network string) dockerCPUGroup {
	// Built-in networks have no catalog ID. Their normalized names cannot
	// collide with the IDs of user-defined networks.
	return dockerCPUGroup{network: cmp.Or(network, networkName(s.HostConfig.NetworkMode)), name: s.Labels[dockerCPUGroupLabel]}
}

func (s dockerConfig) requestedCPUGroup(network string) (dockerCPUGroup, error) {
	name, present := s.Labels[dockerCPUGroupLabel]
	if !present || s.HostConfig.CpusetCpus != "" {
		return dockerCPUGroup{}, nil
	}
	// Docker starts with config's one-CPU bandwidth. A wider explicit budget
	// takes precedence over a group that can only use one CPU.
	h := s.HostConfig
	quota, period := h.cpuBandwidth(100000, 100000)
	if h.NanoCpus > 1000000000 || quota < 0 || quota > period {
		return dockerCPUGroup{}, nil
	}
	if name == "" {
		return dockerCPUGroup{}, fail(400, dockerCPUGroupLabel+" requires a nonempty value")
	}
	return s.cpuGroup(network), nil
}

// dockerUser maps --user to CRI ids. Numeric parts need no facts; names are
// resolved through the image's passwd/group in facts.
func dockerUser(user string, facts *imageFacts) (*cri.Int64Value, *cri.Int64Value, error) {
	if user == "" {
		return nil, nil, nil
	}
	u, g, has := strings.Cut(user, ":")
	_, uNum := numericID(u)
	_, gNum := numericID(g)
	if uNum && (!has || gNum) {
		uid, _ := numericID(u)
		if !has {
			return &cri.Int64Value{Value: int64(uid)}, nil, nil
		}
		gid, _ := numericID(g)
		return &cri.Int64Value{Value: int64(uid)}, &cri.Int64Value{Value: int64(gid)}, nil
	}
	if facts == nil || !facts.OK {
		return nil, nil, errors.New("user and group names need the image's passwd and group files")
	}
	uid, gid, _, err := resolveUser(user, facts)
	if err != nil {
		return nil, nil, err
	}
	return &cri.Int64Value{Value: int64(uid)}, &cri.Int64Value{Value: int64(gid)}, nil
}

// runAsFor resolves a --user containing names once, at create. A purely
// numeric user needs no record (configure parses it). Without image facts a
// user name is left to containerd (RunAsUsername); a group name then fails.
func runAsFor(user string, facts *imageFacts) (*runAsUser, error) {
	if user == "" {
		return nil, nil
	}
	u, g, has := strings.Cut(user, ":")
	uid, uNum := numericID(u)
	gid, gNum := numericID(g)
	if uNum && (!has || gNum) {
		return nil, nil
	}
	if facts != nil && facts.OK {
		ruid, rgid, err := dockerUser(user, facts)
		if err != nil {
			return nil, err
		}
		a, b := uint32(ruid.Value), uint32(rgid.Value)
		return &runAsUser{UID: &a, GID: &b}, nil
	}
	if has && !gNum {
		return nil, fmt.Errorf("unable to find group %s: image facts unavailable", g)
	}
	r := &runAsUser{}
	if uNum {
		r.UID = &uid
	} else {
		r.Username = u
	}
	if has {
		r.GID = &gid
	}
	return r, nil
}

func (c dockerConfig) mounts() ([]dockerMount, error) {
	mounts := append([]dockerMount(nil), c.HostConfig.Mounts...)
	for _, b := range c.HostConfig.Binds {
		p := strings.Split(b, ":")
		if len(p) < 2 || len(p) > 3 {
			return nil, errors.New("expected source:destination[:ro|rw]")
		}
		m := dockerMount{Source: p[0], Target: p[1], Type: "volume"}
		if filepath.IsAbs(m.Source) {
			m.Type = "bind"
		}
		if len(p) == 3 {
			for _, tok := range strings.Split(p[2], ",") {
				switch tok {
				case "ro":
					m.ReadOnly = true
				case "rw", "cached", "delegated", "consistent", "rprivate", "private":
					// Accepted Docker Desktop/Compose mount mode hints.
				case "nocopy":
					if m.Type != "volume" {
						return nil, errors.New("unsupported mount mode")
					}
					m.NoCopy = true
				default:
					return nil, errors.New("unsupported mount mode")
				}
			}
		}
		mounts = append(mounts, m)
	}
	for _, target := range slices.Sorted(maps.Keys(c.HostConfig.Tmpfs)) {
		options, err := parseDockerTmpfs(c.HostConfig.Tmpfs[target])
		if err != nil {
			return nil, fmt.Errorf("tmpfs %q: %w", target, err)
		}
		mounts = append(mounts, dockerMount{Type: "tmpfs", Target: target,
			ReadOnly: options.flags&unix.MS_RDONLY != 0, tmpfs: &options})
	}
	seen := map[string]bool{}
	for _, m := range mounts {
		if !filepath.IsAbs(m.Target) || filepath.Clean(m.Target) != m.Target || m.Target == "/" || strings.ContainsRune(m.Target, 0) || seen[m.Target] {
			return nil, errors.New("invalid or duplicate mount target")
		}
		seen[m.Target] = true
		if sub := m.subpath(); sub != "" {
			if _, _, alias := legacyCacheVolume(m.Source); alias || !filepath.IsLocal(sub) || filepath.Clean(sub) != sub || strings.ContainsRune(sub, 0) {
				return nil, errors.New("invalid volume subpath")
			}
		}
		if m.Type == "volume" && dockerName.MatchString(m.Source) {
			continue
		}
		if m.Type == "bind" && filepath.IsAbs(m.Source) && filepath.Clean(m.Source) == m.Source {
			continue
		}
		if m.tmpfs != nil {
			continue
		}
		return nil, errors.New("expected a local named volume or a file in the shared workspace")
	}
	return mounts, nil
}

func (c dockerConfig) captureRawOutput() bool {
	if c.Tty || c.OpenStdin {
		return true
	}
	// An ordinary job could previously replace /dev. Avoid placing our
	// launcher in a caller-owned mount. Keep that configuration on CRI I/O.
	mounts, _ := c.mounts()
	return !slices.ContainsFunc(mounts, func(m dockerMount) bool { return m.Target == "/dev" })
}

type dockerTmpfsOptions struct {
	flags uintptr
	size  uint64
	mode  uint64
	uid   uint64
	gid   uint64
}

// The explicit size limit matches the `micropod ci run --scratch-mib` range.
const maxDockerTmpfsBytes = 256 << 30

func dockerTmpfsSize(value string) (uint64, error) {
	shift := uint(0)
	if value != "" {
		switch value[len(value)-1] {
		case 'k', 'K':
			shift = 10
		case 'm', 'M':
			shift = 20
		case 'g', 'G':
			shift = 30
		}
		if shift != 0 {
			value = value[:len(value)-1]
		}
	}
	count, err := strconv.ParseUint(value, 10, 64)
	if err != nil || count == 0 || count > maxDockerTmpfsBytes>>shift {
		return 0, errors.New("size must be positive and at most 256 GiB")
	}
	return count << shift, nil
}

func parseDockerTmpfs(raw string) (dockerTmpfsOptions, error) {
	options := dockerTmpfsOptions{
		flags: unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC,
		mode:  01777,
	}
	if raw == "" {
		return options, nil
	}
	for option := range strings.SplitSeq(raw, ",") {
		switch option {
		case "defaults", "nosuid", "nodev":
			continue
		case "ro":
			options.flags |= unix.MS_RDONLY
		case "rw":
			options.flags &^= unix.MS_RDONLY
		case "noexec":
			options.flags |= unix.MS_NOEXEC
		case "exec":
			options.flags &^= unix.MS_NOEXEC
		default:
			key, value, _ := strings.Cut(option, "=")
			var err error
			switch key {
			case "size":
				options.size, err = dockerTmpfsSize(value)
			case "mode":
				options.mode, err = strconv.ParseUint(value, 8, 12)
			case "uid":
				options.uid, err = strconv.ParseUint(value, 10, 32)
			case "gid":
				options.gid, err = strconv.ParseUint(value, 10, 32)
			default:
				return options, fmt.Errorf("unsupported option %q", key)
			}
			if err != nil {
				return options, fmt.Errorf("invalid %s: %w", key, err)
			}
		}
	}
	return options, nil
}

func (options dockerTmpfsOptions) ociOptions() []string {
	flags := []string{"nosuid", "nodev"}
	if options.flags&unix.MS_NOEXEC != 0 {
		flags = append(flags, "noexec")
	} else {
		flags = append(flags, "exec")
	}
	if options.flags&unix.MS_RDONLY != 0 {
		flags = append(flags, "ro")
	} else {
		flags = append(flags, "rw")
	}
	// With no size option Linux supplies the ordinary tmpfs capacity.
	if options.size != 0 {
		flags = append(flags, "size="+strconv.FormatUint(options.size, 10))
	}
	return append(flags, fmt.Sprintf("mode=%o", options.mode), fmt.Sprintf("uid=%d", options.uid), fmt.Sprintf("gid=%d", options.gid))
}

type dockerOCITmpfsMount struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type"`
	Source      string   `json:"source"`
	Options     []string `json:"options"`
}

// CRI translates all of its mounts to binds. A typed OCI tmpfs lets the
// runtime apply all requested flags together when creating the filesystem.
func (c dockerConfig) specWithTmpfs(original []byte) ([]byte, error) {
	requested, err := c.mounts()
	if err != nil {
		return nil, err
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(original, &spec); err != nil {
		return nil, err
	}
	var mounts []json.RawMessage
	if err := json.Unmarshal(spec["mounts"], &mounts); err != nil {
		return nil, fmt.Errorf("decode OCI mounts: %w", err)
	}

	destinations := make([]string, len(mounts))
	for i, raw := range mounts {
		var header struct {
			Destination string `json:"destination"`
		}
		if err := json.Unmarshal(raw, &header); err != nil || !filepath.IsAbs(header.Destination) {
			return nil, errors.New("invalid destination in containerd OCI mounts")
		}
		destinations[i] = filepath.Clean(header.Destination)
	}
	for _, m := range requested {
		if m.tmpfs == nil {
			continue
		}
		mount, err := json.Marshal(dockerOCITmpfsMount{Destination: m.Target, Type: "tmpfs", Source: "tmpfs", Options: m.tmpfs.ociOptions()})
		if err != nil {
			return nil, err
		}
		if i := slices.Index(destinations, m.Target); i >= 0 {
			mounts[i] = mount
			continue
		}
		// Preserve existing order while placing scratch before any child mount.
		i := slices.IndexFunc(destinations, func(dest string) bool { return strings.HasPrefix(dest, m.Target+"/") })
		if i < 0 {
			i = len(mounts)
		}
		mounts = slices.Insert(mounts, i, json.RawMessage(mount))
		destinations = slices.Insert(destinations, i, m.Target)
	}
	updated, err := json.Marshal(mounts)
	if err != nil {
		return nil, err
	}
	spec["mounts"] = updated
	return json.Marshal(spec)
}

// Resolve through a pinned directory and retain the exact inode until CRI has
// started the container. A renamed workspace path cannot change the bind source.
func openMount(root, path string) (*os.File, error) {
	if root == "" {
		return nil, errors.New("configure MICROPOD_CI_WORKSPACE for bind mounts")
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return nil, errors.New("bind source is outside the configured workspace")
	}
	dir, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	fd, err := unix.Openat2(int(dir.Fd()), rel, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS})
	if err != nil {
		return nil, fmt.Errorf("bind source %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err != nil || (!st.IsDir() && !st.Mode().IsRegular()) {
		f.Close()
		return nil, errors.New("bind source must be a directory or regular file")
	}
	return f, nil
}

// openVolumeSubpath opens sub, a path below the volume name's root (in the
// volumes directory root), as an O_PATH bind source. It resolves beneath the
// volume through no magic link and into no other mount: a symlink that
// leaves the volume (absolute, or one whose ".." climbs above its root) is
// refused, so a job that plants one in its workspace reaches nothing of
// another volume's or of the machine's.
func openVolumeSubpath(root, name, sub string) (*os.File, error) {
	vol, err := openMount(root, filepath.Join(root, name))
	if err != nil {
		return nil, err
	}
	defer vol.Close()
	fd, err := unix.Openat2(int(vol.Fd()), sub, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return nil, fmt.Errorf("bind source %s in volume %s: %w", sub, name, err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(name, sub))
	st, err := f.Stat()
	if err != nil || (!st.IsDir() && !st.Mode().IsRegular()) {
		f.Close()
		return nil, errors.New("bind source must be a directory or regular file")
	}
	return f, nil
}

// makeVolumeSubdirs creates, as Docker creates a missing -v source, the
// directories of sub below the volume name's root that are not there yet.
// Each is made and opened beneath the one before it through no symlink, so
// a symlink planted in the path makes nothing anywhere.
func makeVolumeSubdirs(root, name, sub string) error {
	vol, err := openMount(root, filepath.Join(root, name))
	if err != nil {
		return err
	}
	resolve := unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV
	if fd, err := unix.Openat2(int(vol.Fd()), sub, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: uint64(resolve)}); err == nil {
		unix.Close(fd)
		vol.Close()
		return nil
	} else if !errors.Is(err, unix.ENOENT) {
		vol.Close()
		return fmt.Errorf("bind source %s in volume %s: %w", sub, name, err)
	}
	dir := int(vol.Fd())
	owned := false
	defer func() {
		if owned {
			unix.Close(dir)
		}
		vol.Close()
	}()
	for _, part := range strings.Split(sub, "/") {
		how := &unix.OpenHow{Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: uint64(resolve | unix.RESOLVE_NO_SYMLINKS)}
		next, err := unix.Openat2(dir, part, how)
		if errors.Is(err, unix.ENOENT) {
			if err := unix.Mkdirat(dir, part, 0o755); err != nil && !errors.Is(err, unix.EEXIST) {
				return fmt.Errorf("create bind source %s in volume %s: %w", sub, name, err)
			}
			next, err = unix.Openat2(dir, part, how)
		}
		if err != nil {
			return fmt.Errorf("create bind source %s in volume %s: %w", sub, name, err)
		}
		if owned {
			unix.Close(dir)
		}
		dir, owned = next, true
	}
	noteVolumeWritten(name)
	return nil
}

// A volume named micropod-ci-scoped-<scope>-<kind> (any table kind) is an
// alias of the auto-attached store scopes/<scope>/<kind>. The volume
// directory is a removable Docker reference; the bytes belong to the store.
func sharedCachePath(name string) (string, bool) {
	scope, kind, ok := legacyCacheVolume(name)
	if !ok {
		return "", false
	}
	return filepath.Join(cacheRoot, "scopes", scope, kind), true
}

// openStoreBeneath opens a store path below cacheRoot as an O_PATH bind source
// without following any symlink a container may have planted.
func openStoreBeneath(p string) (*os.File, error) {
	rel, err := filepath.Rel(cacheRoot, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return nil, errors.New("cache store is outside the cache root")
	}
	root, err := os.Open(cacheRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	fd, err := unix.Openat2(int(root.Fd()), rel, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return nil, fmt.Errorf("cache store %s: %w", p, err)
	}
	return os.NewFile(uintptr(fd), p), nil
}

// cacheUnitPin names one unit exactly: with shared L0 one plan's stores live
// in two scopes (the container's and "global").
type cacheUnitPin struct {
	Scope string
	Unit  string
}

// cacheAttachment is what one start of a container gets from its plan.
type cacheAttachment struct {
	files     []*os.File // pinned bind sources and unit locks; closed when the container exits
	mounts    []*cri.Mount
	overlays  []string   // merged mount points of this start's copy-on-write views; release tears them down
	detached  bool       // detach has run; release still unmounts each view
	viewFiles []*os.File // descriptors opened in those views, closed before the views go
	scratch   []string   // private read-only fallback sources (ro-file-*, ro-empty-*), removed by release
	env       []string
	units     []string          // the plan's held and stamped unit names (kept for legacy callers)
	stamped   []cacheUnitPin    // the same units as exact (scope, unit) pairs: stamped used at start and exit
	pins      []cachePin        // every unit this start holds, as writer or reader, alias volumes and failed stores included
	access    map[string]string // tool -> accessCopyOnWrite or accessReadOnly, for this start only
	skipped   map[string]string // tool -> reason, for this start only
	// sealedPins hold the sealed Go store's generations this start's Go
	// build-cache view has as lowers (caches_sealed_linux.go); release lets
	// go of them after the view is gone.
	sealedPins []sealedGenPin
	// goView is this start's Go build-cache view (or why it has no sealed
	// lowers), for inspect and its exit record (closeGoView).
	goView *goViewState
}

// cachePin is one container's hold on a unit: its lock, held LOCK_SH from
// before anything of the container can reach the unit until the container
// exited (caches_dirty_linux.go). A writer's pin has also marked the unit
// dirty and, for an exclusive kind, holds the unit's writer slot. A reader's
// pin (an untrusted or read-only plan, the copy-on-write fallback of an
// exclusive kind, a read-only alias volume) makes no mark: nothing reaches the
// store through it but reads.
type cachePin struct {
	scope, unit string
	lock        *os.File
	slot        *os.File // the exclusive kind's writer slot (unitWriterLock), else nil
	marks       *os.File // a writer's hold of the unit's mark lock (markLock), else nil
	writer      bool
}

// drop closes the pin's mark lock, writer slot and lock, without queueing a
// clear.
func (p cachePin) drop() {
	if p.marks != nil {
		p.marks.Close()
	}
	if p.slot != nil {
		p.slot.Close()
	}
	forgetTrimHolder(p.scope, p.unit, p.lock)
	p.lock.Close()
}

// files are the descriptors a container's start keeps open until it exits.
func (p cachePin) files() []*os.File {
	out := []*os.File{p.lock}
	for _, f := range []*os.File{p.slot, p.marks} {
		if f != nil {
			out = append(out, f)
		}
	}
	return out
}

// A pin or a hold waits for a mark clearer's LOCK_EX (held for a stat and an
// unlink), a janitor trim batch (at most janitorBatchHold) or an inventory
// probe rather than leave the tool out of this start. An exclusive kind's
// writer slot is never waited for: a container holds it until it exits.
const sharedPinWait = 100 * time.Millisecond

// lockUnitWaiting takes a unit's lock (unitLock), retrying a busy one every
// millisecond for up to wait. It never holds anything while it waits.
func lockUnitWaiting(scope, unit string, exclusive bool, wait time.Duration) (*os.File, error) {
	deadline := time.Now().Add(wait)
	for {
		lock, err := unitLock(scope, unit, exclusive)
		if !errors.Is(err, unix.EWOULDBLOCK) || !time.Now().Before(deadline) {
			return lock, err
		}
		time.Sleep(time.Millisecond)
	}
}

// pinUnit makes a container a writer of a unit and marks it dirty. For an
// exclusive kind it must also win the writer slot; a slot another container
// holds is unix.EWOULDBLOCK, with nothing held (openCacheMounts falls back to
// a reader instead, claimUnit).
func pinUnit(scope, unit string, exclusive bool) (cachePin, error) {
	pin, err := claimUnit(scope, unit, exclusive)
	if err == nil && !pin.writer {
		pin.drop()
		return cachePin{}, unix.EWOULDBLOCK
	}
	return pin, err
}

// claimUnit is the one way a container takes a unit for writing. In lock
// order (caches_dirty_linux.go): the unit lock LOCK_SH (waiting up to
// sharedPinWait), then, for an exclusive kind, the writer slot LOCK_EX|LOCK_NB,
// then the unit's mark lock LOCK_SH (waiting up to sharedPinWait for a
// clearer), then the dirty mark, made while all are held and on disk before
// claimUnit returns a writer. When an exclusive kind's slot is taken the claim
// keeps the unit lock as a reader's hold and makes no mark.
func claimUnit(scope, unit string, exclusive bool) (cachePin, error) {
	marks := markBatch{}
	pin, err := claimUnitMarking(scope, unit, exclusive, marks)
	if err != nil || !pin.writer {
		return pin, err
	}
	if err := marks.sync()[scope]; err != nil {
		pin.drop()
		return cachePin{}, err
	}
	return pin, nil
}

// claimUnitMarking is claimUnit without the mark's sync: a writer's scope is
// added to marks, and the caller lets the writer at the unit only after
// marks.sync() succeeded for that scope (openCacheMounts claims all of a
// start's units first and then syncs each scope once).
func claimUnitMarking(scope, unit string, exclusive bool, marks markBatch) (cachePin, error) {
	lock, err := lockUnitWaiting(scope, unit, false, sharedPinWait)
	if err != nil {
		return cachePin{}, err
	}
	pin := cachePin{scope: scope, unit: unit, lock: lock}
	if exclusive {
		slot, err := unitWriterLock(scope, unit)
		if errors.Is(err, unix.EWOULDBLOCK) {
			return pin, nil // a reader: another container is the store's writer
		} else if err != nil {
			lock.Close()
			return cachePin{}, err
		}
		pin.slot = slot
	}
	markLock, err := markLockWaiting(scope, unit, false, sharedPinWait)
	if err != nil {
		pin.drop()
		return cachePin{}, err
	}
	pin.marks = markLock
	markPath, markID, needsSync, err := cacheDirty.attachMark(scope, unit)
	if err != nil {
		pin.drop()
		return cachePin{}, err
	}
	if needsSync {
		marks.addMark(scope, markPath, markID)
	}
	pin.writer = true
	return pin, nil
}

// holdUnit locks a unit LOCK_SH for a reader and makes no mark: nothing is
// written through the hold. The janitor and startup recovery then treat the
// unit as in use. A reader takes no mark lock (markLock), so a clearer still
// clears a writer's mark once the writers are gone; the hold's own release
// (releasePins) queues a clear like a writer's.
func holdUnit(scope, unit string) (cachePin, error) {
	lock, err := lockUnitWaiting(scope, unit, false, sharedPinWait)
	if err != nil {
		return cachePin{}, err
	}
	return cachePin{scope: scope, unit: unit, lock: lock}, nil
}

// release ends this start's hold on its stores after the container exited (or
// never started). It tears the copy-on-write views down first (each overlay
// and its upper and work directories), while their lower stores are still
// held, then drops the locks and writer slots and queues the units' dirty
// marks to be cleared once no writer is left and a sync has put the writes on
// disk. Calling it again does nothing; stamp the units (touchAll) before,
// while they are still held.
func (a *cacheAttachment) release() {
	closeMounts(a.viewFiles)
	a.viewFiles = nil
	// Detached or not, each view is unmounted here: one whose detach failed
	// is still in the mount table, and removing its directory alone would
	// walk into the mounted view and leave it mounted. For a view that is out
	// already the unmount is EINVAL, which the kernel answers from the path
	// before it takes the namespace lock.
	for i := len(a.overlays) - 1; i >= 0; i-- {
		removeCacheOverlay(a.overlays[i])
	}
	a.overlays = nil
	a.detached = false
	if a.goView != nil && a.goView.writerUpper != "" {
		// A trusted writer's upper on the cache disk: harvested into its
		// store at exit (closeGoView), removed here either way.
		os.RemoveAll(filepath.Dir(a.goView.writerUpper))
		a.goView.writerUpper = ""
	}
	if a.goView != nil && a.goView.store != nil {
		a.goView.store.Close()
		a.goView.store = nil
	}
	if a.goView != nil && a.goView.readerStore != nil {
		a.goView.readerStore.Close()
		a.goView.readerStore = nil
	}
	releaseSealedPins(a.sealedPins)
	a.sealedPins = nil
	for _, p := range a.scratch {
		os.RemoveAll(p)
	}
	a.scratch = nil
	releasePins(a.pins)
	a.pins = nil
	a.units = nil
	a.stamped = nil
}

// detach takes this start's copy-on-write views out of the machine's mount
// table once the runtime has bound each into the container (call it only
// after the container started). Every mount(2) and umount(2) on the machine
// waits for the kernel's one namespace lock, and containerd, its shims, crun
// and the CNI plugins read the whole table (mountinfo) under it for every
// container they set up or tear down, so a reader's views left there for the
// container's life (seven for a Cuttlefish attempt) made every other start
// and teardown read and wait longer. Detached, a view lives on in the
// container's own binds of it and in this attachment's descriptors (docker cp
// of the running container goes through those), its store stays held, and
// release removes its directories. Nothing may bind a view afresh after
// this: a bind source whose mount is detached is not in the binder's mount
// namespace, and crun then binds what the descriptor's path names instead.
// Only this start binds its views, before the container starts. A view
// whose unmount fails here stays in the table until release.
func (a *cacheAttachment) detach() {
	if a.detached {
		return
	}
	for _, merged := range a.overlays {
		if err := unmountCacheView(merged); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
			log.Printf("cache view %s: detach: %v", merged, err)
		}
	}
	a.detached = true
}

// close releases the attachment and closes every descriptor it still holds
// (a scheduler job, tests; a container start closes a.files with its own).
func (a *cacheAttachment) close() {
	a.release()
	closeMounts(a.files)
	a.files = nil
}

// releasePins drops each pin's lock and writer slot, then queues its unit's
// dirty mark for a clear (cacheAttachment.release).
func releasePins(pins []cachePin) {
	for _, p := range pins {
		p.drop()
		cacheDirty.release(p.scope, p.unit)
		noteCacheRelease(p.scope, p.unit)
	}
}

// adopt takes over pins taken outside the plan (legacy alias volumes), so the
// container's release drops them with its own.
func (a *cacheAttachment) adopt(pins []cachePin) {
	a.pins = append(a.pins, pins...)
	for _, p := range pins {
		a.files = append(a.files, p.files()...)
	}
}

// touchAll stamps the plan's units as used now, in their exact scopes, for the
// janitor's LRU order. Alias-volume pins are not stamped: their kind-wide unit
// is not a store the plan names.
func (a *cacheAttachment) touchAll() {
	for _, p := range a.stamped {
		_ = touchUsed(p.Scope, p.Unit)
	}
}

func (a *cacheAttachment) skip(kind, reason string) {
	if a.skipped == nil {
		a.skipped = map[string]string{}
	}
	a.skipped[kind] = reason
}

func (a *cacheAttachment) setAccess(kind, how string) {
	if a.access == nil {
		a.access = map[string]string{}
	}
	a.access[kind] = how
}

// cacheViewOptions are what a view needs beside its lowers.
type cacheViewOptions struct {
	// stamp writes a fresh trim.txt (the current Unix time) into the upper
	// before the mount: Go then skips its cache trim for a day, so a view of
	// a store whose last trim is over a day old does not scan every entry
	// and white out each one older than five days, in every view, on every
	// run (measured: 4,832 whiteouts per reader of an aged store, 0 with the
	// stamp). Only for a Go build-cache view.
	stamp bool
	// upperDir and workDir, when set, are the upper and work directories to
	// use instead of baseDir/upper and baseDir/work: a trusted writer's
	// view keeps its upper on the cache disk, beside its store, so its exit
	// moves the new entries into the store by rename (closeGoView). The
	// caller made both, empty, and removes them.
	upperDir, workDir string
	// noIndexNoMetacopy disables overlayfs index and metacopy features on
	// sealed-Go staging mounts. Seed overlays stack over hardlinked prior
	// generations; kernel defaults (index=Y, metacopy=Y) link copied-up
	// multi-link lower files into work/index/ (bumping upper nlink to 2)
	// and leave zero-byte metacopy stubs on Chtimes, causing staging
	// validation to refuse valid std/modules seed batches.
	noIndexNoMetacopy bool
}

// cacheOverlayMount mounts a per-container overlayfs over lowers (first wins:
// a sealed generation, then the store; none: an empty lower of its own) with
// upper/work/merged below baseDir, and returns the merged mount point.
// Swapped in unit tests that cannot mount.
var cacheOverlayMount = mountCacheOverlay

// mountCacheOverlay starts every view from nothing: a view an earlier start of
// the container left (a crash) is unmounted and removed first. Each lower is
// the /proc/<pid>/fd path of a directory opened without following symlinks,
// so the overlay never resolves a path a container could have redirected.
// overlayfs only ever writes to the upper directory; nothing below it is ever
// changed through the view.
func mountCacheOverlay(lowers []string, baseDir string, o cacheViewOptions) (string, error) {
	for _, p := range append(append([]string{}, lowers...), baseDir, o.upperDir, o.workDir) {
		if strings.ContainsAny(p, ",:\\") {
			return "", fmt.Errorf("overlay path %q needs escaping", p)
		}
	}
	merged := filepath.Join(baseDir, "merged")
	if _, statErr := os.Lstat(baseDir); statErr == nil {
		removeCacheOverlay(merged)
	}
	if err := os.MkdirAll(baseDir, 0700); err != nil {
		return "", err
	}
	if len(lowers) == 0 {
		empty := filepath.Join(baseDir, "lower")
		if err := os.Mkdir(empty, 0755); err != nil {
			return "", err
		}
		lowers = []string{empty}
	}
	upper, work := filepath.Join(baseDir, "upper"), filepath.Join(baseDir, "work")
	dirs := []struct {
		path string
		mode uint32
	}{{upper, 0777}, {work, 0700}, {merged, 0755}}
	if o.upperDir != "" {
		upper, work = o.upperDir, o.workDir
		dirs = dirs[2:]
	}
	for _, d := range dirs {
		if err := os.Mkdir(d.path, os.FileMode(d.mode)); err != nil {
			return "", err
		}
		if err := unix.Chmod(d.path, d.mode); err != nil {
			return "", err
		}
	}
	if o.stamp {
		if err := writeTrimStamp(upper); err != nil {
			os.RemoveAll(baseDir)
			return "", err
		}
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", strings.Join(lowers, ":"), upper, work)
	if cacheViewFeatureOptions != "" {
		opts += "," + cacheViewFeatureOptions
	}
	if o.noIndexNoMetacopy {
		opts += ",index=off,metacopy=off"
	}
	// volatile: a view's upper is discarded with the view and never mounted
	// again (a view an earlier start left is removed above), so nothing in it
	// needs to reach the disk. Without it every view's unmount syncs the
	// whole filesystem its upper is on, other containers' writes included
	// (ovl_sync_fs: a container exit with 256 MB in its upper took 0.16-0.62 s
	// against 0.07-0.09 s volatile, profiling CONFIRMED.md §3). fsync inside a
	// view is then a no-op, which no reader can tell: nothing written there
	// outlives the container. A kernel without the option mounts as before.
	if err := unix.Mount("overlay", merged, "overlay", 0, opts+",volatile"); errors.Is(err, unix.EINVAL) {
		err = unix.Mount("overlay", merged, "overlay", 0, opts)
		if err != nil {
			os.RemoveAll(baseDir)
			return "", err
		}
	} else if err != nil {
		os.RemoveAll(baseDir)
		return "", err
	}
	return merged, nil
}

// cacheViewFeatureOptions are overlay options every view is mounted with
// beyond its directories. None: the guest kernel's module defaults are what
// views run with (metacopy=Y, index=Y, redirect_dir=Y, xino_auto=Y,
// /sys/module/overlay/parameters). A test on a host kernel whose defaults
// differ sets them, so its views behave as the guest's.
var cacheViewFeatureOptions = ""

// writeTrimStamp writes Go's trim.txt (the time of the last trim, in Unix
// seconds) into a view's upper directory, 0666 so any uid's go command can
// rewrite it.
func writeTrimStamp(upper string) error {
	p := filepath.Join(upper, "trim.txt")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, 0666)
	if err != nil {
		return err
	}
	_, err = f.WriteString(strconv.FormatInt(time.Now().Unix(), 10))
	if err == nil {
		err = f.Chmod(0666)
	}
	return errors.Join(err, f.Close())
}

// removeCacheOverlay detaches a view (if mounted) and removes its directory
// (merged's parent): upper, work, an empty lower. Nothing below it is a store;
// a removal through a still-attached overlay would only whiteout in the upper.
func removeCacheOverlay(merged string) {
	if err := unmountCacheView(merged); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
		log.Printf("cache view %s: unmount: %v", merged, err)
	}
	if err := os.RemoveAll(filepath.Dir(merged)); err != nil {
		log.Printf("cache view %s: remove: %v", filepath.Dir(merged), err)
	}
}

// unmountCacheView takes a view out of the mount table (MNT_DETACH), by its
// path; a variable only so tests can fail or hold it.
var unmountCacheView = func(merged string) error { return unix.Unmount(merged, unix.MNT_DETACH) }

// copyEphemeralCacheFile gives a read-only start a private writable copy of a
// store file (cargo's lock files), read through its descriptor (never by
// path); src nil makes an empty one.
func copyEphemeralCacheFile(src *os.File, dstPath string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		return nil, err
	}
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_RDWR|syscall.O_NOFOLLOW, 0666)
	if err != nil {
		return nil, err
	}
	if src != nil {
		if _, err := io.Copy(dst, io.NewSectionReader(src, 0, 1<<40)); err != nil {
			dst.Close()
			return nil, err
		}
	}
	if err := dst.Chmod(0666); err != nil {
		dst.Close()
		return nil, err
	}
	return dst, nil
}

// cacheUnitView is how this start reaches one store.
type cacheUnitView struct {
	// base is the store directory (a writer), the root of a copy-on-write
	// view of it, or the store itself to bind read-only; nil when a reader
	// found no store yet and has no view (nothing warm, nothing writable).
	base   *os.File
	reader bool // held without a mark: never a writable path into the store
	cow    bool // base is a per-container overlay
}

// openReaderView gives a reader its view of a store it holds: an overlay
// over the store (or over an empty lower when there is no store yet), whose
// writes stay in the container's own upper directory. Without overlayfs an
// untrusted or read-only plan fails closed to the store bound read-only; a
// trusted container that lost an exclusive kind's writer slot is skipped as
// busy-exclusive, as before the copy-on-write fallback.
//
// A Go build-cache view (gobuild) also takes the sealed store's current
// generations as its top lowers when the policy turns it on (sealedLowers):
// above the project's store, so nothing a project's own writer put there can
// shadow a sealed entry, and in place of the store when the project has none
// yet. The sealed generations are only ever lowers of an overlay: a view
// that cannot be mounted leaves them out (the read-only fallback binds the
// project's store alone, or nothing).
//
// An env-mode unit with no store yet and no sealed generation is left out of
// the start (skipNoStore): its bind would go below the scope's read-only bind
// at /micropod/cache, where the runtime cannot create the mount point (the
// container would fail to start with EROFS), a reader may not create the
// store, and there is nothing warm to read. A path-mode unit is bound at a
// path of the container's own rootfs, so it still gets a view over an empty
// lower.
//
// scopeDir nil is a reader's scope that does not exist: no store to read.
// lock is the start's hold of the store (nil without one): the view is
// recorded with its upper under it before it is mounted (noteTrimHolder), so
// a live trim of the store knows the upper before anything can be copied up
// into it.
func isRealCacheOverlayMount() bool {
	return cacheOverlayMount != nil && reflect.ValueOf(cacheOverlayMount).Pointer() == reflect.ValueOf(mountCacheOverlay).Pointer()
}

// skipEmptyReaderOverlay reports whether openReaderView should bypass kernel
// overlayfs for an empty or absent non-gobuild store. Enabled in production
// (when cacheOverlayMount is the real mountCacheOverlay), disabled when a unit
// test swaps cacheOverlayMount to observe overlay mount plumbing directly.
var skipEmptyReaderOverlay = isRealCacheOverlayMount

// parallelCacheMount reports whether openCacheMounts may prepare multiple held
// cache stores concurrently. Enabled in production (with the real overlayfs
// mount), disabled when unit tests swap cacheOverlayMount with unsynchronized
// stubs.
var parallelCacheMount = isRealCacheOverlayMount

// dirEmptyFD reports whether the directory referenced by an O_PATH (or normal)
// descriptor holds no entries. Opening "." via openat stays on the exact inode
// without following any symlinks.
func dirEmptyFD(dir *os.File) bool {
	if dir == nil {
		return true
	}
	fd, err := unix.Openat(int(dir.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), dir.Name())
	defer f.Close()
	names, err := f.Readdirnames(1)
	return err == io.EOF && len(names) == 0
}

func (a *cacheAttachment) openReaderView(plan *cachePlan, scopeDir *os.File, st cacheStoreRef, storeScope, shimRoot string, lock *os.File) (cacheUnitView, string) {
	var lower *os.File
	if scopeDir != nil {
		var err error
		if lower, err = openExistingStore(scopeDir, st.Kind, st.UID); err != nil {
			log.Printf("cache store %s/%s: %v", storeScope, st.Unit, err)
			noteCacheWriteError(err)
			return cacheUnitView{}, skipStoreFailed
		}
	}
	var sealed []sealedGenPin
	if st.Kind == "gobuild" {
		sealed = a.sealedLowers(plan, shimRoot)
	}
	if lower == nil && len(sealed) == 0 && plan.Tools[st.Kind].Mode == "env" {
		return cacheUnitView{}, skipNoStore
	}
	if lower != nil {
		a.files = append(a.files, lower)
	}
	// When a non-gobuild store has no cached files to overlay and no sealed
	// lowers (either an empty store on disk, or a path-mode store that does
	// not exist yet), give the reader an ephemeral writable directory instead
	// of mounting and twice unmounting a kernel overlayfs (avoiding global
	// mount-namespace lock contention).
	if shimRoot != "" && st.Kind != "gobuild" && len(sealed) == 0 && skipEmptyReaderOverlay() && (lower == nil || dirEmptyFD(lower)) {
		base := filepath.Join(shimRoot, "cow-"+storeScope+"-"+st.Unit)
		merged := filepath.Join(base, "merged")
		if _, statErr := os.Lstat(merged); statErr == nil {
			removeCacheOverlay(merged)
		}
		if err := os.MkdirAll(merged, 0777); err == nil {
			if err := unix.Chmod(merged, 0777); err == nil {
				if root, openErr := openDirNoFollow(unix.AT_FDCWD, merged, merged); openErr == nil {
					a.scratch = append(a.scratch, base)
					a.viewFiles = append(a.viewFiles, root)
					a.files = append(a.files, root)
					a.setAccess(st.Kind, accessCopyOnWrite)
					return cacheUnitView{base: root, reader: true, cow: true}, ""
				}
			}
			_ = os.RemoveAll(base)
		}
	}
	if shimRoot != "" {
		var lowers, labels []string
		for _, p := range sealed {
			lowers = append(lowers, dockerMountFDPath(p.dir))
			labels = append(labels, p.label())
		}
		if lower != nil {
			lowers = append(lowers, dockerMountFDPath(lower))
			labels = append(labels, "scope:"+storeScope)
		}
		stamp := st.Kind == "gobuild" && plan.views.trimStamp
		base := filepath.Join(shimRoot, "cow-"+storeScope+"-"+st.Unit)
		noteTrimHolder(storeScope, st.Unit, lock, trimHolder{mode: trimHolderView, upper: filepath.Join(base, "upper"), who: shimContainer(shimRoot)})
		merged, err := cacheOverlayMount(lowers, base, cacheViewOptions{stamp: stamp})
		if err == nil {
			root, openErr := openDirNoFollow(unix.AT_FDCWD, merged, merged)
			if openErr == nil {
				a.overlays = append(a.overlays, merged)
				a.viewFiles = append(a.viewFiles, root)
				a.files = append(a.files, root)
				a.setAccess(st.Kind, accessCopyOnWrite)
				if st.Kind == "gobuild" {
					a.sealedPins = append(a.sealedPins, sealed...)
					a.goViewMounted(labels, stamp, merged, filepath.Join(base, "upper"))
					if lower != nil {
						// Its exit copies what it used into the store
						// (copyViewUseTimes).
						if fd, err := unix.Dup(int(lower.Fd())); err == nil {
							a.goView.readerStore = os.NewFile(uintptr(fd), lower.Name())
						}
					}
				}
				return cacheUnitView{base: root, reader: true, cow: true}, ""
			}
			removeCacheOverlay(merged)
			err = openErr
		}
		log.Printf("cache store %s/%s: copy-on-write view: %v", storeScope, st.Unit, err)
	}
	// No overlay: the sealed generations are never bound any other way.
	if len(sealed) > 0 {
		releaseSealedPins(sealed)
		a.goViewReason(sealedNoOverlay)
	}
	if lower == nil && plan.Tools[st.Kind].Mode == "env" {
		return cacheUnitView{}, skipNoStore
	}
	if !plan.ReadOnly {
		return cacheUnitView{}, skipBusyExclusive
	}
	a.setAccess(st.Kind, accessReadOnly)
	return cacheUnitView{base: lower, reader: true}, ""
}

// readerScopeSource is what a reader sees at a scope's mount point
// (/micropod/cache, /micropod/cache-l0) instead of the scope itself: a private
// directory, bound read-only, that holds only the mount points of the
// env-mode units this start reads through a view. So a reader sees no other
// tool's store and no other uid's partition of its scope, whatever it named,
// and the runtime never has to create a mount point below a read-only bind.
func (a *cacheAttachment) readerScopeSource(plan *cachePlan, views map[string]cacheUnitView, scope, shimRoot string) (*os.File, error) {
	if shimRoot == "" {
		return nil, errors.New("no private directory for a reader's view of the scope")
	}
	dir := filepath.Join(shimRoot, "ro-scope-"+scope)
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	a.scratch = append(a.scratch, dir)
	for _, st := range plan.Stores {
		if _, gone := a.skipped[st.Kind]; gone || plan.scopeFor(st.Scope) != scope || plan.Tools[st.Kind].Mode != "env" {
			continue
		}
		if _, ok := views[scope+"/"+st.Unit]; !ok {
			continue
		}
		if err := os.MkdirAll(filepath.Join(dir, cacheStoreSub(st.Kind, st.UID)), 0755); err != nil {
			return nil, err
		}
	}
	return openDirNoFollow(unix.AT_FDCWD, dir, dir)
}

// emptyReadOnlySource is a private empty directory bound read-only where a
// read-only start has no store to show.
func (a *cacheAttachment) emptyReadOnlySource(shimRoot, name string) (*os.File, error) {
	if shimRoot == "" {
		return nil, errors.New("no private directory for an empty read-only view")
	}
	dir := filepath.Join(shimRoot, name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	a.scratch = append(a.scratch, dir)
	return openDirNoFollow(unix.AT_FDCWD, dir, dir)
}

// sweepCacheViews removes what a crash left of copy-on-write views and
// read-only fallback sources in container directories (engine start, before
// any container of this engine runs: none of them is in use), and the private
// stand-ins of alias volumes from a boot without shared caches
// (openUncachedAlias). A view's upper directory holds everything an untrusted
// container wrote; it never outlives the boot.
func sweepCacheViews() {
	for _, pattern := range []string{"cow-*", "ro-file-*", "ro-empty-*", "ro-scope-*", "nocache-*"} {
		matches, _ := filepath.Glob(filepath.Join(engineRoot, "containers", "*", "shim", pattern))
		for _, m := range matches {
			if pattern == "cow-*" {
				removeCacheOverlay(filepath.Join(m, "merged"))
				continue
			}
			os.RemoveAll(m)
		}
	}
}

// openCacheMounts replays a plan computed at create: it holds each store,
// verifies it and opens every bind source. It never fails a start; a store
// that cannot be prepared is dropped with its variables for this start.
//
// A writer (a trusted plan; for an exclusive kind, the container that wins the
// writer slot) pins its units: unit lock plus dirty mark, then the store is
// created or repaired and bound read-write. Everyone else is a reader and
// holds its units without a mark: an untrusted or read-only plan for every
// store, and a trusted container whose exclusive kind (yarn v1) has a writer
// already. A reader gets a per-container overlayfs view of the store, so its
// writes never reach the store and leave with the container; the store below
// stays held until the view is gone, so neither the janitor nor the crash
// discard can move it. Without overlayfs an untrusted or read-only plan fails
// closed to read-only binds, and a busy exclusive kind is skipped.
//
// The scope (at /micropod/cache, or "global" at /micropod/cache-l0) is bound
// read-only; each env-mode unit of it is bound over it through that start's
// own view of the unit (the store for a writer). So no path a container gets
// is writable into a store it does not write as a pinned writer. A reader
// gets a private directory of its units' mount points there instead of the
// scope (readerScopeSource), so it sees only the stores it reads, and it
// creates nothing on the cache disk: no scope, no .meta, no lock or stamp
// for a store nobody made.
func openCacheMounts(plan *cachePlan, shimRoot string) cacheAttachment {
	var a cacheAttachment
	if !plan.attached() {
		return a
	}
	dropAll := func(reason string, err error) cacheAttachment {
		log.Printf("cache scope %s: %v", plan.Scope, err)
		a.close()
		a = cacheAttachment{}
		for _, st := range plan.Stores {
			a.skip(st.Kind, reason)
		}
		a.env = plan.env(a.skipped)
		return a
	}
	if why := cacheDiskUnavailable(); why != "" {
		return dropAll(skipNoCacheDisk, errors.New(why))
	}
	l, err := openCacheLayout()
	if err != nil {
		return dropAll(skipStoreFailed, err)
	}
	defer l.Close()
	if shimRoot != "" {
		if err := os.MkdirAll(shimRoot, 0755); err != nil {
			return dropAll(skipStoreFailed, err)
		}
	}
	scopeDirs := map[string]*os.File{}
	// A reader never creates a scope or its .meta (openExistingScope): a
	// scope nobody wrote has nothing to read (nil), so any name a reader
	// gives leaves no trace on the cache disk.
	ensureScopeDir := func(scope string) (*os.File, error) {
		if scope == "" {
			scope = plan.Scope
		}
		if d, ok := scopeDirs[scope]; ok {
			return d, nil
		}
		open := openScope
		if plan.ReadOnly {
			open = openExistingScope
		}
		d, err := open(l, scope)
		if err != nil {
			return nil, err
		}
		scopeDirs[scope] = d
		if d != nil {
			a.files = append(a.files, d)
		}
		return d, nil
	}
	if _, err := ensureScopeDir(plan.Scope); err != nil {
		return dropAll(skipStoreFailed, err)
	}
	views := map[string]cacheUnitView{} // scope/unit -> this start's way to the store
	// First every unit is held (a writer's marked), then the marks go on disk,
	// then the stores are opened: nothing of this start touches a unit before
	// its mark is durable, and one sync per scope covers all its marks.
	type heldUnit struct {
		st         cacheStoreRef
		storeScope string
		scopeDir   *os.File
		pin        cachePin
	}
	var held []heldUnit
	marks := markBatch{}
	for _, st := range plan.Stores {
		if t := cacheToolByKind(st.Kind); st.Scope == cacheL0GlobalScope && plan.Scope != cacheL0GlobalScope && (t == nil || !t.Global) {
			a.skip(st.Kind, skipRetiredShare)
			continue
		}
		storeScope := plan.scopeFor(st.Scope)
		scopeDir, err := ensureScopeDir(storeScope)
		if err != nil {
			log.Printf("cache scope %s for %s: %v", storeScope, st.Unit, err)
			noteCacheWriteError(err)
			a.skip(st.Kind, skipStoreFailed)
			continue
		}
		// Held in the store's own scope (shared L0 units live in "global")
		// before the container can reach it. A writer's mark is cleared after
		// it exits and a sync (caches_dirty_linux.go): a crash meanwhile
		// discards the unit instead of leaving torn entries for every
		// container. The janitor (caches_manage_linux.go) never touches a unit
		// held or marked like this.
		var pin cachePin
		if plan.ReadOnly {
			// A store nobody made is neither held nor stamped: a lock or a
			// stamp file for it would only be metadata a reader made.
			exists := false
			if scopeDir != nil {
				probe, err := openExistingStore(scopeDir, st.Kind, st.UID)
				if err != nil {
					log.Printf("cache store %s/%s: %v", storeScope, st.Unit, err)
					noteCacheWriteError(err)
					a.skip(st.Kind, skipStoreFailed)
					continue
				}
				if probe != nil {
					probe.Close()
					exists = true
				}
			}
			if !exists {
				view, reason := a.openReaderView(plan, nil, st, storeScope, shimRoot, nil)
				if reason != "" {
					a.skip(st.Kind, reason)
					continue
				}
				views[storeScope+"/"+st.Unit] = view
				continue
			}
			if err := ensureScopeMeta(l, storeScope); err != nil {
				log.Printf("cache store %s/%s: %v", storeScope, st.Unit, err)
				noteCacheWriteError(err)
				a.skip(st.Kind, skipStoreFailed)
				continue
			}
			pin, err = holdUnit(storeScope, st.Unit)
		} else {
			pin, err = claimUnitMarking(storeScope, st.Unit, st.Exclusive, marks)
		}
		if err != nil {
			// Still held exclusively after the bounded wait (recovery, a
			// janitor eviction in another process): busy, as before.
			reason := skipStoreFailed
			if errors.Is(err, unix.EWOULDBLOCK) {
				reason = skipBusyExclusive
			} else {
				log.Printf("cache store %s/%s: %v", storeScope, st.Unit, err)
				noteCacheWriteError(err)
			}
			a.skip(st.Kind, reason)
			continue
		}
		held = append(held, heldUnit{st, storeScope, scopeDir, pin})
	}
	unsynced := marks.sync()
	type heldOutcome struct {
		sub     cacheAttachment
		view    cacheUnitView
		skipped string
	}
	prepareHeld := func(h heldUnit) heldOutcome {
		var out heldOutcome
		st, storeScope, scopeDir, pin := h.st, h.storeScope, h.scopeDir, h.pin
		if err := unsynced[storeScope]; err != nil && pin.writer {
			// Its mark stays, not known durable: the writer is kept out.
			log.Printf("cache store %s/%s: sync dirty mark: %v", storeScope, st.Unit, err)
			noteCacheWriteError(err)
			pin.drop()
			out.skipped = skipStoreFailed
			return out
		}
		if pin.writer {
			out.sub.pins = append(out.sub.pins, pin)
			out.sub.files = append(out.sub.files, pin.files()...)
			dir, err := openStore(l, storeScope, scopeDir, st.Kind, st.UID)
			if err != nil {
				// The pin stays in a.pins, so its mark stays until a sync
				// after this release: openStore may have created or repaired
				// part of the store.
				log.Printf("cache store %s/%s: %v", storeScope, st.Unit, err)
				noteCacheWriteError(err)
				out.skipped = skipStoreFailed
				return out
			}
			out.sub.files = append(out.sub.files, dir)
			view := cacheUnitView{base: dir}
			if st.Kind == "gobuild" {
				// The sealed store's generations below its own writes,
				// which reach the store at its exit (openWriterView).
				if wv, ok := out.sub.openWriterView(plan, dir, storeScope, st, shimRoot, pin.lock); ok {
					view = wv
				}
			}
			out.view = view
			return out
		}
		// The view is made while the store is held; a reader that gets
		// none lets go of the store at once.
		view, reason := out.sub.openReaderView(plan, scopeDir, st, storeScope, shimRoot, pin.lock)
		if reason != "" {
			releasePins([]cachePin{pin})
			out.skipped = reason
			return out
		}
		out.sub.pins = append(out.sub.pins, pin)
		out.sub.files = append(out.sub.files, pin.lock)
		out.view = view
		return out
	}
	outcomes := make([]heldOutcome, len(held))
	if len(held) > 1 && parallelCacheMount() {
		var wg sync.WaitGroup
		wg.Add(len(held))
		for i, h := range held {
			go func(idx int, hu heldUnit) {
				defer wg.Done()
				outcomes[idx] = prepareHeld(hu)
			}(i, h)
		}
		wg.Wait()
	} else {
		for i, h := range held {
			outcomes[i] = prepareHeld(h)
		}
	}
	for i, h := range held {
		out := &outcomes[i]
		a.files = append(a.files, out.sub.files...)
		a.overlays = append(a.overlays, out.sub.overlays...)
		a.viewFiles = append(a.viewFiles, out.sub.viewFiles...)
		a.scratch = append(a.scratch, out.sub.scratch...)
		a.pins = append(a.pins, out.sub.pins...)
		a.sealedPins = append(a.sealedPins, out.sub.sealedPins...)
		for k, v := range out.sub.access {
			a.setAccess(k, v)
		}
		for k, v := range out.sub.skipped {
			a.skip(k, v)
		}
		if out.sub.goView != nil {
			a.goView = out.sub.goView
		}
		if out.skipped != "" {
			a.skip(h.st.Kind, out.skipped)
			continue
		}
		views[h.storeScope+"/"+h.st.Unit] = out.view
		// How Go reaches the store decides whether a live trim may take its
		// cold entries while this start holds it (caches_livetrim_linux.go).
		a.noteViewHolder(h.storeScope, h.st, h.pin, out.view, shimRoot)
		a.units = append(a.units, h.st.Unit)
		a.stamped = append(a.stamped, cacheUnitPin{Scope: h.storeScope, Unit: h.st.Unit})
	}
	// unitSource is the bind source of one unit's mount below its view, and
	// whether it is bound read-only.
	unitSource := func(i int, m cacheMount, view cacheUnitView) (*os.File, bool, error) {
		switch {
		case !view.reader:
			var f *os.File
			var err error
			switch {
			case m.Sub == "":
				return view.base, false, nil
			case m.File:
				f, err = ensureFileAt(view.base, m.Sub, 0666)
			default:
				f, err = ensureSubdirAt(view.base, m.Sub, l.trash)
			}
			return f, false, err
		case view.cow:
			// Created in the view's upper directory when the store has none;
			// a file is copied up there before it is bound writable. Nothing
			// is moved to .trash from a view (another filesystem).
			var f *os.File
			var err error
			switch {
			case m.Sub == "":
				return view.base, false, nil
			case m.File:
				f, err = ensureFileAt(view.base, m.Sub, 0666)
			default:
				f, err = ensureSubdirAt(view.base, m.Sub, nil)
			}
			if f != nil {
				a.viewFiles = append(a.viewFiles, f)
			}
			return f, false, err
		case m.File:
			// Read-only start without overlayfs: a private writable copy, as
			// cargo opens its lock files read-write.
			var src *os.File
			if view.base != nil {
				var err error
				if src, err = openExistingFile(view.base, m.Sub); err != nil {
					return nil, false, err
				}
			}
			if shimRoot == "" {
				return nil, false, errors.New("no private directory for a read-only start's file")
			}
			dst, err := copyEphemeralCacheFile(src, filepath.Join(shimRoot, fmt.Sprintf("ro-file-%d", i)))
			a.scratch = append(a.scratch, filepath.Join(shimRoot, fmt.Sprintf("ro-file-%d", i)))
			if src != nil {
				src.Close()
			}
			return dst, false, err
		default:
			var dir *os.File
			var err error
			if view.base != nil {
				dir = view.base
				if m.Sub != "" {
					dir, err = openExistingBelow(view.base, strings.Split(m.Sub, "/"))
				}
			}
			if err == nil && dir == nil {
				dir, err = a.emptyReadOnlySource(shimRoot, fmt.Sprintf("ro-empty-%d", i))
			}
			return dir, true, err
		}
	}
	type opened struct {
		m        cacheMount
		scope    string
		src      *os.File
		readonly bool
	}
	var binds []opened
	for i, m := range plan.Mounts {
		if m.Kind != "" {
			if _, gone := a.skipped[m.Kind]; gone {
				continue
			}
		}
		mountScope := plan.scopeFor(m.Scope)
		var src *os.File
		readonly := false
		switch {
		case m.Shim:
			dir := filepath.Join(shimRoot, strconv.Itoa(i))
			err := os.MkdirAll(dir, 0755)
			if err == nil {
				err = errors.Join(os.Chown(dir, int(plan.UID), int(plan.GID)), os.Chmod(dir, 0755))
			}
			if err == nil {
				src, err = os.Open(dir)
			}
			if err != nil {
				// Without the shim crun creates the parent root-owned; the
				// bind below it still works.
				log.Printf("cache shim %s: %v", m.Target, err)
				continue
			}
			a.files = append(a.files, src)
		case m.Kind == "" && plan.ReadOnly:
			// A reader's own directory of mount points; its units' views are
			// bound over it below.
			var err error
			if src, err = a.readerScopeSource(plan, views, mountScope, shimRoot); err != nil {
				log.Printf("cache scope %s: %v", mountScope, err)
				for _, st := range plan.Stores {
					if plan.scopeFor(st.Scope) == mountScope && plan.Tools[st.Kind].Mode == "env" {
						a.skip(st.Kind, skipStoreFailed)
					}
				}
				continue
			}
			a.files = append(a.files, src)
			readonly = true
		case m.Kind == "":
			// Read-only; the env-mode units are bound over it below.
			if src = scopeDirs[mountScope]; src == nil {
				continue
			}
			readonly = true
		default:
			view, ok := views[mountScope+"/"+m.Unit]
			var err error
			if !ok {
				err = fmt.Errorf("store %s/%s not opened", mountScope, m.Unit)
			} else {
				src, readonly, err = unitSource(i, m, view)
			}
			if err != nil {
				// A path-mode tool that loses one of its binds loses all of them.
				log.Printf("cache mount %s: %v", m.Target, err)
				a.skip(m.Kind, skipStoreFailed)
				continue
			}
			if src != view.base {
				a.files = append(a.files, src)
			}
		}
		binds = append(binds, opened{m, mountScope, src, readonly})
	}
	usedScopes := map[string]bool{}
	for _, st := range plan.Stores {
		if _, gone := a.skipped[st.Kind]; !gone && plan.Tools[st.Kind].Mode == "env" {
			usedScopes[plan.scopeFor(st.Scope)] = true
		}
	}
	for _, b := range binds {
		if b.m.Kind == "" && !b.m.Shim && !usedScopes[b.scope] {
			continue
		}
		if _, gone := a.skipped[b.m.Kind]; gone && b.m.Kind != "" {
			continue
		}
		a.mounts = append(a.mounts, &cri.Mount{HostPath: dockerMountFDPath(b.src), ContainerPath: b.m.Target, Readonly: b.readonly})
		if b.m.Kind != "" || b.m.Shim {
			continue
		}
		// The scope is visible read-only; each env-mode unit of that scope
		// this start holds is bound over it (deeper mounts are applied after
		// shallower ones) through its own view: the store for a writer, a
		// copy-on-write view or a read-only bind for a reader. So nothing
		// outside the units of this start, a skipped tool's or another uid's
		// partition included, can be written through this mount, and an
		// archive write (docker cp) below the scope is refused as read-only.
		for i, st := range plan.Stores {
			sc := plan.scopeFor(st.Scope)
			view, ok := views[sc+"/"+st.Unit]
			if _, gone := a.skipped[st.Kind]; gone || !ok || sc != b.scope || plan.Tools[st.Kind].Mode != "env" {
				continue
			}
			src, readonly := view.base, view.reader && !view.cow
			if src == nil {
				var err error
				if src, err = a.emptyReadOnlySource(shimRoot, fmt.Sprintf("ro-empty-unit-%d", i)); err != nil {
					log.Printf("cache unit %s/%s: %v", sc, st.Unit, err)
					continue
				}
				a.files = append(a.files, src)
			}
			a.mounts = append(a.mounts, &cri.Mount{HostPath: dockerMountFDPath(src), ContainerPath: path.Join(b.m.Target, cacheStoreSub(st.Kind, st.UID)), Readonly: readonly})
		}
	}
	a.env = plan.env(a.skipped)
	for _, p := range a.stamped {
		if err := touchUsed(p.Scope, p.Unit); err != nil {
			log.Printf("cache stamp %s/%s: %v", p.Scope, p.Unit, err)
		}
	}
	return a
}

// cacheVolumeRules is what openMounts enforces on a request's legacy alias
// volumes of cache stores: the container's tier (readOnly for every tier but
// trusted, decided at create), the machine policy's scope allow-list and,
// for a reader or a container created through a container's Docker socket
// (confined, whatever its tier), its own scope (containerScope, or the
// creator's for a confined one): such a container mounts no alias volume of
// another scope, except a store sharedL0 shares in "global", so naming a
// volume does not open another project's stores to it.
type cacheVolumeRules struct {
	readOnly bool
	confined bool
	allows   func(scope string) bool
	scope    string
	sharedL0 bool
}

// readerMay reports whether a reader may mount kind's store of scope.
func (r cacheVolumeRules) readerMay(scope, kind string) bool {
	if scope == r.scope {
		return true
	}
	t := cacheToolByKind(kind)
	return r.sharedL0 && scope == cacheL0GlobalScope && t != nil && t.Global
}

// openMounts opens the request's own mounts. For a start (createVolumes false)
// a legacy alias volume of a cache store also holds that kind's unit: a
// writable one pins it (lock plus dirty mark), a read-only one takes the lock
// alone. The caller hands the pins to the container's cache attachment, whose
// release drops them. An alias volume must name a scope the policy's
// allowedScopes admit, at create and at every start (HTTP 400 otherwise), and
// an untrusted or read-only container (rules.readOnly) may mount one only
// read-only: a writable one would be a path into a shared store that bypasses
// its copy-on-write view. While shared caches are off for the boot an alias
// volume is a directory of the container's own below privateRoot
// (openUncachedAlias), so its job runs uncached instead of failing;
// privateRoot is the container's shim directory ("" at create).
func (s *dockerEngine) openMounts(spec dockerConfig, rules cacheVolumeRules, createVolumes bool, cleanupSocket, privateRoot string) ([]*os.File, []*cri.Mount, []cachePin, error) {
	return s.openMountsWith(spec, rules, createVolumes, mountSockets{cleanup: cleanupSocket}, privateRoot)
}

// mountSockets are the per-start sockets a container's binds may name: the
// Testcontainers reaper's session cleanup socket and the delegated engine
// socket (docker_engine_socket_linux.go). "" when the start has none.
// bindRoots holds a child of a delegated socket to its creator's binds
// (dockerRecord.BindRoots): each of its binds resolves below its root, and
// creator, when set, is what its running creator holds (creatorHoldLocked),
// which each of them is then admitted to by identity.
type mountSockets struct {
	cleanup, engine string
	bindRoots       map[string]string
	extraBindRoots  map[string]string
	creator         *creatorHold
	deferVolumeSync *bool
}

// openMountsWith is openMounts with every per-start socket. A docker.sock bind
// on the shared machine is the delegated engine socket, which create granted
// (engineSocketGrant) and which is never a path into the workspace.
func (s *dockerEngine) openMountsWith(spec dockerConfig, rules cacheVolumeRules, createVolumes bool, sockets mountSockets, privateRoot string) ([]*os.File, []*cri.Mount, []cachePin, error) {
	cleanupSocket := sockets.cleanup
	requests, err := spec.mounts()
	if err != nil {
		return nil, nil, nil, err
	}
	for _, m := range requests {
		scope, kind, shared := legacyCacheVolume(m.Source)
		if !shared || m.Type != "volume" {
			continue
		}
		if rules.allows == nil || !rules.allows(scope) {
			return nil, nil, nil, fail(400, fmt.Sprintf("the cache volume %s names cache scope %s, which the machine policy does not allow", m.Source, scope))
		}
		if !m.ReadOnly && rules.readOnly {
			return nil, nil, nil, fail(400, fmt.Sprintf("an untrusted or read-only cache container cannot mount the shared cache volume %s read-write; mount it :ro", m.Source))
		}
		if rules.readOnly && !rules.readerMay(scope, kind) {
			return nil, nil, nil, fail(400, fmt.Sprintf("an untrusted or read-only cache container may mount only the cache volumes of its own scope %q, not %s", rules.scope, m.Source))
		}
		if rules.confined && !rules.readerMay(scope, kind) {
			return nil, nil, nil, fail(400, fmt.Sprintf("a container created through a container's Docker socket may mount only the cache volumes of its creator's scope %q, not %s", rules.scope, m.Source))
		}
	}
	var files []*os.File
	var mounts []*cri.Mount
	var pins []cachePin
	// A delegated child's binds as opened, admitted to its creator's once all are.
	type childBind struct {
		m dockerMount
		f *os.File
	}
	var children []childBind
	for _, m := range requests {
		if m.tmpfs != nil {
			continue
		}
		if privateRootless() && dockerSocketMount(m) {
			mounts = append(mounts, &cri.Mount{HostPath: clientSocket(dockerSocket, "docker.sock"), ContainerPath: m.Target, Readonly: m.ReadOnly})
			continue
		}
		if !privateRootless() && dockerSocketMount(m) && !spec.cleanupMount(m) {
			if createVolumes {
				continue // engineSocketGrant decided this create
			}
			if sockets.engine == "" {
				err = errors.New("this container was not granted the machine's Docker socket at create")
				break
			}
			mounts = append(mounts, &cri.Mount{HostPath: sockets.engine, ContainerPath: m.Target, Readonly: m.ReadOnly})
			continue
		}
		if spec.cleanupMount(m) {
			if !createVolumes && cleanupSocket == "" {
				err = errors.New("missing session cleanup socket")
				break
			}
			if !createVolumes {
				mounts = append(mounts, &cri.Mount{HostPath: cleanupSocket, ContainerPath: m.Target, Readonly: true})
			}
			continue
		}
		if kernelModulesBind(spec, m) {
			// The machine's kernel modules, read-only, for an allowed
			// privileged create (docker_privileged_linux.go): outside the
			// workspace and any creator's binds.
			f, e := openMount(kernelModulesPath, kernelModulesPath)
			if e != nil {
				err = e
				break
			}
			files = append(files, f)
			mounts = append(mounts, &cri.Mount{HostPath: dockerMountFDPath(f), ContainerPath: m.Target, Readonly: true})
			continue
		}
		if m.Type == "bind" && sockets.bindRoots != nil {
			if m.root = sockets.bindRoots[m.Target]; m.root == "" {
				err = errors.New("bind source " + m.Source + " was not inside the creating container's binds at create")
				break
			}
		} else if m.Type == "bind" && sockets.extraBindRoots != nil {
			m.extraRoot = sockets.extraBindRoots[m.Target]
		}
		// Only a start uses these descriptors; a create opens them to
		// validate the request and closes them at once.
		access := aliasProbe
		if !createVolumes {
			access = aliasWrite
			if m.ReadOnly {
				access = aliasRead
			}
			if _, _, shared := legacyCacheVolume(m.Source); shared && m.Type == "volume" {
				if why := cacheDiskUnavailable(); why != "" {
					log.Printf("cache volume %s at %s: no shared caches this boot (%s); the container gets a private directory", m.Source, m.Target, why)
					s.metrics.cache.skip("", "", skipNoCacheDisk)
				}
			}
		}
		f, mountPins, e := s.openDockerMountWithSync(m, createVolumes, access, privateRoot, sockets.creator, sockets.deferVolumeSync)
		pins = append(pins, mountPins...)
		if e != nil {
			err = e
			break
		}
		files = append(files, f)
		mounts = append(mounts, &cri.Mount{HostPath: dockerMountFDPath(f), ContainerPath: m.Target, Readonly: m.ReadOnly})
		if m.root != "" {
			children = append(children, childBind{m, f})
		}
		if m.Type == "bind" {
			// Never the machine's own directory: refused inside it, hidden
			// in a bind that covers it (docker_private_linux.go).
			mask, e := s.machineDir.check(f, m.Source, m.Target)
			if e != nil {
				err = e
				break
			}
			if mask != "" {
				mounts = append(mounts, s.machineDir.maskMount(mask))
			}
		}
	}
	// Once every mount is open: whether a child's writable bind covers what
	// its creator holds read-only depends on the child's other mounts.
	for i := 0; err == nil && sockets.creator != nil && i < len(children); i++ {
		err = sockets.creator.admit(children[i].m, children[i].f, !children[i].m.ReadOnly, requests)
	}
	if err != nil {
		closeMounts(files)
		releasePins(pins)
		return nil, nil, nil, err
	}
	return files, mounts, pins, nil
}

func dockerSocketMount(m dockerMount) bool {
	return m.Type == "bind" && m.Target == "/var/run/docker.sock" &&
		(m.Source == "/var/run/docker.sock" || m.Source == "/run/docker.sock")
}

func dockerMountFDPath(file *os.File) string {
	return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), file.Fd())
}

// aliasAccess is what the holder of a legacy alias volume's descriptor does
// through it.
type aliasAccess int

const (
	aliasProbe aliasAccess = iota // a create validates the request and closes the descriptor at once
	aliasRead                     // reads only: a read-only volume at start, a docker cp out of a stopped container
	aliasWrite                    // writes: a writable volume at start, a docker cp into a stopped container
)

// openDockerMount opens a request mount's source. For a legacy alias volume of
// a cache store, access says how the descriptor will be used and privateRoot
// is the container's own directory for private stand-ins (its shim directory;
// "" at create, which only probes); the caller releases the returned pins once
// nothing uses the descriptor any more.
// creator, for a delegated child's bind, is what its running creator holds
// (creatorHoldLocked; s.mu held), nil when it holds nothing.
func (s *dockerEngine) openDockerMount(m dockerMount, createVolume bool, access aliasAccess, privateRoot string, creator *creatorHold) (*os.File, []cachePin, error) {
	return s.openDockerMountWithSync(m, createVolume, access, privateRoot, creator, nil)
}

func (s *dockerEngine) openDockerMountWithSync(m dockerMount, createVolume bool, access aliasAccess, privateRoot string, creator *creatorHold, deferSync *bool) (*os.File, []cachePin, error) {
	root, source := s.workspace, m.Source
	if privateRootless() && m.Type == "bind" && m.Source == "/runner/externals" && m.ReadOnly {
		root = "/runner/externals"
	}
	if m.Type == "bind" && m.root != "" {
		f, err := openMountWithin(s.bindBaseRoot(m.root), m.root, m.Source, creator.rootOf(m.root))
		return f, nil, err
	}
	if m.Type == "bind" && m.extraRoot != "" {
		f, err := openMount(m.extraRoot, m.Source)
		return f, nil, err
	}
	if m.Type == "volume" {
		if createVolume {
			if deferSync != nil {
				created, err := ensureVolumeNoSyncLocked(m.Source, nil, "")
				if err != nil {
					return nil, nil, err
				}
				if created {
					*deferSync = true
				}
			} else if err := ensureVolume(m.Source, nil); err != nil {
				return nil, nil, err
			}
		}
		root = volumeDirRoot(m.Source)
		source = filepath.Join(root, m.Source)
		if sub := m.subpath(); sub != "" {
			f, err := openVolumeSubpath(root, m.Source, sub)
			return f, nil, err
		}
		if scope, kind, shared := legacyCacheVolume(m.Source); shared {
			f, pins, err := openAliasStore(scope, kind, access, privateRoot)
			if !errors.Is(err, errNoCacheDisk) {
				return f, pins, err
			}
			// Shared caches are off this boot: the container runs uncached
			// rather than failing, and nothing is written below cacheRoot.
			if access != aliasProbe {
				f, err = openUncachedAlias(privateRoot, m.Source)
				return f, nil, err
			}
			// A create only validates the request: the volume's own
			// reference directory (ensureVolume) is all it opens.
		}
	}
	f, err := openMount(root, source)
	return f, nil, err
}

// cacheAliasHeldHook, when set (tests), runs in openAliasStore once the unit is
// held and before the store is created, verified and opened.
var cacheAliasHeldHook func(scope, kind string)

// openAliasStore opens the store scopes/<scope>/<kind> a legacy alias volume
// names. A writer pins the kind-wide unit (lock plus dirty mark), because the
// whole kind directory, every partition included, is writable through it
// (caches_dirty_linux.go), then creates or repairs the store. A reader holds
// the lock alone, so the janitor neither evicts nor trims the store under it,
// and never creates or repairs anything in the store (it made no mark): a
// store that is not there yet is an empty private directory of the
// container's below privateRoot, and neither the scope nor a lock file is
// made for it. Either is taken before the store is opened, so a janitor pass
// cannot move the store between the two. A create's probe neither holds nor
// opens the store, nor creates its scope; its start does. With no cache disk
// mounted (cacheDiskUnavailable) it returns errNoCacheDisk.
func openAliasStore(scope, kind string, access aliasAccess, privateRoot string) (*os.File, []cachePin, error) {
	l, err := openCacheLayout()
	if err != nil {
		return nil, nil, err
	}
	defer l.Close()
	open := openExistingScope
	if access == aliasWrite {
		open = openScope // also .meta/<scope>, where the lock lives
	}
	scopeDir, err := open(l, scope)
	if err != nil {
		return nil, nil, err
	}
	if access == aliasProbe {
		if scopeDir == nil {
			// Something to close: the create only validates the request.
			f, err := openDirNoFollow(int(l.root.Fd()), "scopes", l.scopes.Name())
			return f, nil, err
		}
		return scopeDir, nil, nil // the create closes it at once
	}
	if scopeDir == nil {
		f, err := openPrivateDir(privateRoot, "ro-empty-alias-"+scope+"-"+kind, 0755)
		return f, nil, err
	}
	defer scopeDir.Close()
	hold := holdUnit
	if access == aliasWrite {
		hold = func(scope, unit string) (cachePin, error) { return pinUnit(scope, unit, false) }
	} else {
		// A reader holds only a store that is there.
		probe, err := openExistingStore(scopeDir, kind, nil)
		if err != nil {
			return nil, nil, err
		}
		if probe == nil {
			f, err := openPrivateDir(privateRoot, "ro-empty-alias-"+scope+"-"+kind, 0755)
			return f, nil, err
		}
		probe.Close()
		if err := ensureScopeMeta(l, scope); err != nil {
			return nil, nil, err
		}
	}
	pin, err := hold(scope, kind)
	if err != nil {
		return nil, nil, err
	}
	pins := []cachePin{pin}
	if cacheAliasHeldHook != nil {
		cacheAliasHeldHook(scope, kind)
	}
	var dir *os.File
	if access == aliasWrite {
		dir, err = openStore(l, scope, scopeDir, kind, nil)
	} else {
		dir, err = openExistingStore(scopeDir, kind, nil)
	}
	if err != nil {
		releasePins(pins)
		return nil, nil, err
	}
	var f *os.File
	if dir == nil {
		f, err = openPrivateDir(privateRoot, "ro-empty-alias-"+scope+"-"+kind, 0755)
	} else {
		dir.Close()
		f, err = openStoreBeneath(filepath.Join(cacheRoot, "scopes", scope, kind))
	}
	if err != nil {
		releasePins(pins)
		return nil, nil, err
	}
	return f, pins, nil
}

// openUncachedAlias stands in for a legacy alias volume while shared caches
// are off for the boot (cacheDiskUnavailable): privateRoot/nocache-<volume>,
// a directory of this container's alone that no other container shares. It
// lasts until the container is removed or the engine next starts
// (sweepCacheViews), so a docker cp into the stopped container reaches its
// next start, and nothing of it is ever a store.
func openUncachedAlias(privateRoot, volume string) (*os.File, error) {
	f, err := openPrivateDir(privateRoot, "nocache-"+volume, 0777)
	if err != nil {
		return nil, fmt.Errorf("%w: cache volume %s: %v", errNoCacheDisk, volume, err)
	}
	return f, nil
}

// openPrivateDir creates (if needed) and opens privateRoot/name with exactly
// mode: a container's own directory, outside cacheRoot.
func openPrivateDir(privateRoot, name string, mode os.FileMode) (*os.File, error) {
	if privateRoot == "" {
		return nil, errors.New("no private directory for this container")
	}
	if err := os.MkdirAll(privateRoot, 0755); err != nil {
		return nil, err
	}
	dir := filepath.Join(privateRoot, name)
	if err := os.Mkdir(dir, mode); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	f, err := openDirNoFollow(unix.AT_FDCWD, dir, dir)
	if err == nil {
		if err = f.Chmod(mode); err != nil {
			f.Close()
			f = nil
		}
	}
	return f, err
}

func closeMounts(files []*os.File) {
	for _, f := range files {
		f.Close()
	}
}

// containerExtras is what the engine adds to a request at start: the cache
// plan's variables and the --user resolved at create.
type containerExtras struct {
	Env   []string
	RunAs *runAsUser
}

func (s dockerConfig) configure(c *cri.ContainerConfig, mounts []*cri.Mount, extra containerExtras) error {
	c.Command, c.Args, c.WorkingDir = s.Entrypoint, s.Cmd, s.WorkingDir
	c.Mounts = mounts
	// The plan only sets variables the request left unset, except GOFLAGS,
	// whose merged value already contains the request's flags.
	for _, kv := range mergeEnv(s.Env, extra.Env) {
		k, v, _ := strings.Cut(kv, "=")
		c.Envs = append(c.Envs, &cri.KeyValue{Key: k, Value: v})
	}
	sec := c.Linux.SecurityContext
	// Stock Docker starts the image entrypoint as PID 1. CRI's zero value
	// joins the sandbox PID namespace, where that slot belongs to pause.
	sec.NamespaceOptions = &cri.NamespaceOption{Pid: cri.NamespaceMode_CONTAINER}
	sec.ReadonlyRootfs = s.HostConfig.ReadonlyRootfs
	var err error
	if r := extra.RunAs; r != nil {
		sec.RunAsUser, sec.RunAsGroup = nil, nil
		if r.UID != nil {
			sec.RunAsUser = &cri.Int64Value{Value: int64(*r.UID)}
		} else {
			sec.RunAsUsername = r.Username
		}
		if r.GID != nil {
			sec.RunAsGroup = &cri.Int64Value{Value: int64(*r.GID)}
		}
	} else if sec.RunAsUser, sec.RunAsGroup, err = dockerUser(s.User, nil); err != nil {
		return err
	}
	// Trusted service images initialize files and switch to their packaged service UID.
	sec.Capabilities.AddCapabilities = containerCapabilities(s.HostConfig)
	s.HostConfig.configurePrivileges(c)
	r := c.Linux.Resources
	h := s.HostConfig
	r.CpusetCpus = h.CpusetCpus
	if h.CpuShares > 0 {
		// Docker accepts positive shares. The Linux shares scale saturates at its endpoints.
		r.CpuShares = min(max(h.CpuShares, 2), 262144)
	}
	if h.Memory > 0 {
		r.MemoryLimitInBytes = h.Memory
	}
	r.CpuQuota, r.CpuPeriod = h.cpuBandwidth(r.CpuQuota, r.CpuPeriod)
	if h.PidsLimit != nil && *h.PidsLimit > 0 {
		r.Unified["pids.max"] = strconv.FormatInt(*h.PidsLimit, 10)
	}
	if h.OomScoreAdj > 0 {
		r.OomScoreAdj = h.OomScoreAdj
	}
	for _, g := range h.GroupAdd {
		if gid, err := strconv.ParseInt(g, 10, 64); err == nil {
			sec.SupplementalGroups = append(sec.SupplementalGroups, gid)
		}
	}
	return nil
}

// splitUnsetEnv splits a create's environment into the variables it sets
// and the names a bare NAME unsets (dockerd's ReplaceOrAppendEnvValues), the
// last word for a name deciding: `-e A=1 -e A` unsets A, `-e A -e A=1` sets
// it.
func splitUnsetEnv(env []string) (set, unset []string) {
	if !slices.ContainsFunc(env, func(kv string) bool { return !strings.Contains(kv, "=") }) {
		return env, nil
	}
	bare := map[string]bool{}
	for _, kv := range env {
		k, _, isSet := strings.Cut(kv, "=")
		if !isSet && !slices.Contains(unset, k) {
			unset = append(unset, k)
		}
		bare[k] = !isSet
	}
	unset = slices.DeleteFunc(unset, func(k string) bool { return !bare[k] })
	for _, kv := range env {
		if k, _, isSet := strings.Cut(kv, "="); isSet && !bare[k] {
			set = append(set, kv)
		}
	}
	return set, unset
}

// unsetEnv are the names c's process must not have: those its create
// unset, less any set since (Env's, by a volume grant) or by extra (the
// cache plan's), which come after the create's word and win.
func (c dockerConfig) unsetEnv(extra []string) []string {
	if len(c.UnsetEnv) == 0 {
		return nil
	}
	set := map[string]bool{}
	for _, kv := range append(slices.Clone(c.Env), extra...) {
		k, _, _ := strings.Cut(kv, "=")
		set[k] = true
	}
	return slices.DeleteFunc(slices.Clone(c.UnsetEnv), func(k string) bool { return set[k] })
}

// filterEffectiveUnsetEnv narrows an unset list to variables that could
// actually appear in the CRI-generated OCI spec (the image's own env plus the
// standard CRI/OCI defaults). When a container specifies `-e FOO` for a name
// neither the image nor CRI sets, we avoid rewriting config.json and taking an
// extra fsync on every container start. If imageEnv is empty (unknown), unset
// is returned unchanged.
func filterEffectiveUnsetEnv(unset, imageEnv []string) []string {
	if len(unset) == 0 || len(imageEnv) == 0 {
		return unset
	}
	present := make(map[string]struct{}, len(imageEnv)+4)
	for _, kv := range imageEnv {
		k, _, _ := strings.Cut(kv, "=")
		present[k] = struct{}{}
	}
	for _, k := range []string{"PATH", "TERM", "HOME", "HOSTNAME"} {
		present[k] = struct{}{}
	}
	var out []string
	for _, k := range unset {
		if _, ok := present[k]; ok {
			out = append(out, k)
		}
	}
	return out
}

// specWithoutEnv drops names from the OCI process's environment: a bare
// `-e NAME` the client does not set removes the image's NAME, as dockerd's
// ReplaceOrAppendEnvValues does. CRI has no way to unset a variable, so the
// spec it wrote is edited (installDockerOCI); exec inherits the result.
func specWithoutEnv(original []byte, names []string) ([]byte, error) {
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(original, &spec); err != nil {
		return nil, err
	}
	var process map[string]json.RawMessage
	if err := json.Unmarshal(spec["process"], &process); err != nil {
		return nil, fmt.Errorf("decode OCI process: %w", err)
	}
	var env []string
	if raw := process["env"]; raw != nil {
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("decode OCI env: %w", err)
		}
	}
	var err error
	if process["env"], err = json.Marshal(withoutEnv(env, names)); err != nil {
		return nil, err
	}
	if spec["process"], err = json.Marshal(process); err != nil {
		return nil, err
	}
	return json.Marshal(spec)
}
