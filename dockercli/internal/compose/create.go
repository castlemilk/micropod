package compose

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
)

// ContainerName is a service container's name: its container_name, or
// <project>-<service>-<number>.
func ContainerName(project string, s types.ServiceConfig, number int) string {
	if s.ContainerName != "" {
		return s.ContainerName
	}
	return strings.Join([]string{project, s.Name, strconv.Itoa(number)}, Separator)
}

// dependsOnLabel is com.docker.compose.depends_on: each dependency as
// service:condition:restart, sorted.
func dependsOnLabel(d types.DependsOnConfig) string {
	var deps []string
	for name, dep := range d {
		deps = append(deps, fmt.Sprintf("%s:%s:%t", name, dep.Condition, dep.Restart))
	}
	slices.Sort(deps)
	return strings.Join(deps, ",")
}

type createOptions struct {
	number      int
	imageID     string
	autoRemove  bool
	attachStdin bool
	oneoff      bool
	// aliases: the service's network aliases (not for a one-off run).
	aliases bool
	labels  map[string]string
	// inherit are the anonymous volumes a recreated container takes over
	// from the one it replaces (see Service.inherited).
	inherit []mountOption
}

// createBody is the container create request for container number of
// service s, with docker compose's labels and settings.
func createBody(p *types.Project, s types.ServiceConfig, o createOptions) (*createRequest, error) {
	labels := map[string]string{}
	for k, v := range s.Labels {
		labels[k] = v
	}
	for k, v := range s.CustomLabels {
		labels[k] = v
	}
	for k, v := range o.labels {
		labels[k] = v
	}
	hash, err := ServiceHash(s)
	if err != nil {
		return nil, err
	}
	labels[ConfigHashLabel] = hash
	if o.number > 0 {
		labels[ContainerNumberLabel] = strconv.Itoa(o.number)
	}
	labels[DependenciesLabel] = dependsOnLabel(s.DependsOn)
	if o.imageID != "" {
		labels[ImageDigestLabel] = o.imageID
	}
	req := &createRequest{
		Hostname:     s.Hostname,
		Domainname:   s.DomainName,
		User:         s.User,
		Tty:          s.Tty,
		OpenStdin:    s.StdinOpen,
		StdinOnce:    o.attachStdin && s.StdinOpen,
		AttachStdin:  o.attachStdin,
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          s.Command,
		Image:        ImageName(s, p.Name),
		WorkingDir:   s.WorkingDir,
		Entrypoint:   s.Entrypoint,
		Labels:       labels,
		StopSignal:   s.StopSignal,
		Env:          envList(s.Environment),
	}
	if s.NetworkMode == "disabled" {
		req.NetworkDisabled = true
	}
	if s.StopGracePeriod != nil {
		secs := int(time.Duration(*s.StopGracePeriod).Seconds())
		req.StopTimeout = &secs
	}
	if hc := s.HealthCheck; hc != nil {
		req.Healthcheck = healthOf(hc)
	}
	if exposed := exposedPorts(s); len(exposed) > 0 {
		req.ExposedPorts = exposed
	}
	h := &req.HostConfig
	h.AutoRemove = o.autoRemove
	h.Annotations = s.Annotations
	h.CapAdd, h.CapDrop = capabilities(s.CapAdd), capabilities(s.CapDrop)
	h.Init = s.Init
	h.IpcMode, h.CgroupnsMode = s.Ipc, s.Cgroup
	h.ReadonlyRootfs = s.ReadOnly
	h.RestartPolicy = restartOf(s)
	h.ShmSize = int64(s.ShmSize)
	h.Sysctls = s.Sysctls
	h.PortBindings = portBindings(s)
	h.VolumeDriver = s.VolumeDriver
	h.VolumesFrom = s.VolumesFrom
	h.DNS, h.DNSSearch, h.DNSOptions = s.DNS, s.DNSSearch, s.DNSOpts
	h.ExtraHosts = s.ExtraHosts.AsList(":")
	slices.Sort(h.ExtraHosts)
	if h.ExtraHosts == nil {
		h.ExtraHosts = []string{}
	}
	h.SecurityOpt = s.SecurityOpt
	h.StorageOpt = s.StorageOpt
	h.UsernsMode, h.UTSMode = s.UserNSMode, s.Uts
	h.Privileged = s.Privileged
	h.PidMode = s.Pid
	h.Isolation = s.Isolation
	h.Runtime = s.Runtime
	h.GroupAdd = s.GroupAdd
	h.OomScoreAdj = int(s.OomScoreAdj)
	if s.Logging != nil {
		h.LogConfig = logConfig{Type: s.Logging.Driver, Config: s.Logging.Options}
	}
	if len(s.Tmpfs) > 0 {
		h.Tmpfs = map[string]string{}
		for _, t := range s.Tmpfs {
			k, v, _ := strings.Cut(t, ":")
			h.Tmpfs[k] = v
		}
	}
	resources(s, h)
	binds, mounts, err := volumesOf(p, s, o.inherit)
	if err != nil {
		return nil, err
	}
	h.Binds, h.Mounts = binds, mounts
	mode, networking := networkSettings(p, s, o)
	h.NetworkMode = mode
	req.NetworkingConfig = networking
	return req, nil
}

// capabilities are names as docker compose sends them: CAP_ prefixed
// (ALL as it is).
func capabilities(caps []string) []string {
	var out []string
	for _, c := range caps {
		c = strings.ToUpper(c)
		if c != "ALL" && !strings.HasPrefix(c, "CAP_") {
			c = "CAP_" + c
		}
		out = append(out, c)
	}
	return out
}

func envList(env types.MappingWithEquals) []string {
	if len(env) == 0 {
		return nil
	}
	var list []string
	for k, v := range env {
		if v == nil {
			list = append(list, k)
		} else {
			list = append(list, k+"="+*v)
		}
	}
	slices.Sort(list)
	return list
}

func healthOf(hc *types.HealthCheckConfig) *healthConfig {
	if hc.Disable {
		return &healthConfig{Test: []string{"NONE"}}
	}
	out := &healthConfig{Test: hc.Test}
	d := func(v *types.Duration) int64 {
		if v == nil {
			return 0
		}
		return int64(time.Duration(*v))
	}
	out.Interval, out.Timeout, out.StartPeriod, out.StartInterval = d(hc.Interval), d(hc.Timeout), d(hc.StartPeriod), d(hc.StartInterval)
	if hc.Retries != nil {
		out.Retries = int(*hc.Retries)
	}
	return out
}

func restartOf(s types.ServiceConfig) restartPolicy {
	r := restartPolicy{}
	if s.Restart != "" {
		name, count, _ := strings.Cut(s.Restart, ":")
		r.Name = name
		if n, err := strconv.Atoi(count); err == nil {
			r.MaximumRetryCount = n
		}
		return r
	}
	if s.Deploy != nil && s.Deploy.RestartPolicy != nil {
		switch s.Deploy.RestartPolicy.Condition {
		case "none":
			r.Name = "no"
		case "on-failure":
			r.Name = "on-failure"
		case "any", "":
			r.Name = "always"
		default:
			r.Name = s.Deploy.RestartPolicy.Condition
		}
		if s.Deploy.RestartPolicy.MaxAttempts != nil {
			r.MaximumRetryCount = int(*s.Deploy.RestartPolicy.MaxAttempts)
		}
	}
	return r
}

func exposedPorts(s types.ServiceConfig) map[string]struct{} {
	set := map[string]struct{}{}
	for _, p := range s.Ports {
		set[fmt.Sprintf("%d/%s", p.Target, protocol(p.Protocol))] = struct{}{}
	}
	for _, e := range s.Expose {
		port, proto, ok := strings.Cut(e, "/")
		if !ok {
			proto = "tcp"
		}
		set[port+"/"+proto] = struct{}{}
	}
	return set
}

func protocol(p string) string {
	if p == "" {
		return "tcp"
	}
	return p
}

func portBindings(s types.ServiceConfig) map[string][]portBinding {
	out := map[string][]portBinding{}
	for _, p := range s.Ports {
		key := fmt.Sprintf("%d/%s", p.Target, protocol(p.Protocol))
		out[key] = append(out[key], portBinding{HostIP: p.HostIP, HostPort: p.Published})
	}
	return out
}

func resources(s types.ServiceConfig, h *hostConfig) {
	h.CPUShares = s.CPUShares
	h.Memory = int64(s.MemLimit)
	h.MemoryReservation = int64(s.MemReservation)
	h.MemorySwap = int64(s.MemSwapLimit)
	if s.MemSwappiness != 0 {
		v := int64(s.MemSwappiness)
		h.MemorySwappiness = &v
	}
	if s.CPUS > 0 {
		h.NanoCPUs = int64(s.CPUS * 1e9)
	}
	h.CPUPeriod, h.CPUQuota = s.CPUPeriod, s.CPUQuota
	h.CPURealtimePeriod, h.CPURealtimeRuntime = s.CPURTPeriod, s.CPURTRuntime
	h.CpusetCpus = s.CPUSet
	h.CPUCount, h.CPUPercent = s.CPUCount, int64(s.CPUPercent)
	h.CgroupParent = s.CgroupParent
	h.OomKillDisable = boolPtr(s.OomKillDisable)
	if s.PidsLimit != 0 {
		v := s.PidsLimit
		h.PidsLimit = &v
	}
	h.DeviceCgroupRules = s.DeviceCgroupRules
	if s.Deploy != nil && s.Deploy.Resources.Limits != nil {
		l := s.Deploy.Resources.Limits
		if l.MemoryBytes != 0 {
			h.Memory = int64(l.MemoryBytes)
		}
		if l.NanoCPUs != 0 {
			h.NanoCPUs = int64(float64(l.NanoCPUs) * 1e9)
		}
		if l.Pids != 0 {
			v := l.Pids
			h.PidsLimit = &v
		}
	}
	if s.Deploy != nil && s.Deploy.Resources.Reservations != nil && s.Deploy.Resources.Reservations.MemoryBytes != 0 {
		h.MemoryReservation = int64(s.Deploy.Resources.Reservations.MemoryBytes)
	}
	for name, u := range s.Ulimits {
		if u.Single != 0 {
			h.Ulimits = append(h.Ulimits, &ulimit{Name: name, Hard: int64(u.Single), Soft: int64(u.Single)})
		} else {
			h.Ulimits = append(h.Ulimits, &ulimit{Name: name, Hard: int64(u.Hard), Soft: int64(u.Soft)})
		}
	}
	slices.SortFunc(h.Ulimits, func(a, b *ulimit) int { return strings.Compare(a.Name, b.Name) })
}

func boolPtr(b bool) *bool {
	if !b {
		return nil
	}
	return &b
}

// volumesOf are the service's binds (a volume or a bind docker's short
// syntax says) and mounts (what needs the long syntax).
func volumesOf(p *types.Project, s types.ServiceConfig, inherit []mountOption) ([]string, []mountOption, error) {
	var binds []string
	var mounts []mountOption
	// As docker compose: an inherited volume takes the place of the
	// service's anonymous volume at its target, and gives way to any other
	// volume the service mounts there; a secret or config gives way to a
	// volume at its target.
	inherited := map[string]bool{}
	for _, m := range inherit {
		inherited[m.Target] = true
	}
	targets := map[string]bool{}
	for _, v := range s.Volumes {
		if v.Type == types.VolumeTypeVolume && v.Source == "" && inherited[v.Target] {
			continue
		}
		targets[v.Target] = true
	}
	for _, m := range inherit {
		if !targets[m.Target] {
			mounts = append(mounts, m)
		}
	}
	for _, v := range s.Volumes {
		if v.Type == types.VolumeTypeVolume && v.Source == "" && inherited[v.Target] {
			continue
		}
		switch v.Type {
		case types.VolumeTypeBind:
			if b := v.Bind; b != nil && (!bool(b.CreateHostPath) || b.Propagation != "" || b.Recursive != "") {
				m := mountOption{Type: "bind", Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly}
				opts := map[string]any{}
				if b.Propagation != "" {
					opts["Propagation"] = b.Propagation
				}
				if !bool(b.CreateHostPath) {
					opts["CreateMountpoint"] = false
				}
				if len(opts) > 0 {
					m.BindOptions = opts
				}
				mounts = append(mounts, m)
				continue
			}
			binds = append(binds, bindString(v.Source, v))
		case types.VolumeTypeVolume:
			source := v.Source
			if source == "" {
				mounts = append(mounts, mountOption{Type: "volume", Target: v.Target, ReadOnly: v.ReadOnly})
				continue
			}
			if vol, ok := p.Volumes[source]; ok {
				source = vol.Name
			}
			if vv := v.Volume; vv != nil && (len(vv.Labels) > 0 || vv.Subpath != "" || vv.NoCopy) {
				m := mountOption{Type: "volume", Source: source, Target: v.Target, ReadOnly: v.ReadOnly}
				opts := map[string]any{}
				if vv.NoCopy {
					opts["NoCopy"] = true
				}
				if vv.Subpath != "" {
					opts["Subpath"] = vv.Subpath
				}
				if len(vv.Labels) > 0 {
					opts["Labels"] = vv.Labels
				}
				m.VolumeOptions = opts
				mounts = append(mounts, m)
				continue
			}
			binds = append(binds, bindString(source, v))
		case types.VolumeTypeTmpfs:
			m := mountOption{Type: "tmpfs", Target: v.Target, ReadOnly: v.ReadOnly}
			if v.Tmpfs != nil && v.Tmpfs.Size != 0 {
				m.TmpfsOptions = map[string]any{"SizeBytes": int64(v.Tmpfs.Size)}
			}
			mounts = append(mounts, m)
		default:
			return nil, nil, fmt.Errorf("service %s: volume type %q is not supported yet", s.Name, v.Type)
		}
	}
	// File secrets and configs: read-only bind mounts (the Mounts API).
	for _, sec := range s.Secrets {
		def, ok := p.Secrets[sec.Source]
		if !ok || def.File == "" {
			continue
		}
		target := sec.Target
		if target == "" {
			target = "/run/secrets/" + sec.Source
		} else if !strings.HasPrefix(target, "/") {
			target = "/run/secrets/" + target
		}
		if targets[target] {
			continue
		}
		mounts = append(mounts, mountOption{Type: "bind", Source: def.File, Target: target, ReadOnly: true})
	}
	for _, cfg := range s.Configs {
		def, ok := p.Configs[cfg.Source]
		if !ok || def.File == "" {
			continue
		}
		target := cfg.Target
		if target == "" {
			target = "/" + cfg.Source
		}
		if targets[target] {
			continue
		}
		mounts = append(mounts, mountOption{Type: "bind", Source: def.File, Target: target, ReadOnly: true})
	}
	slices.SortStableFunc(mounts, func(a, b mountOption) int { return strings.Compare(a.Target, b.Target) })
	return binds, mounts, nil
}

// bindString is a bind or volume in docker's short syntax:
// source:target:access[,selinux][,propagation][,nocopy].
func bindString(source string, v types.ServiceVolumeConfig) string {
	opts := []string{"rw"}
	if v.ReadOnly {
		opts[0] = "ro"
	}
	if v.Bind != nil && v.Bind.SELinux != "" {
		opts = append(opts, v.Bind.SELinux)
	}
	if v.Bind != nil && v.Bind.Propagation != "" {
		opts = append(opts, v.Bind.Propagation)
	}
	if v.Volume != nil && v.Volume.NoCopy {
		opts = append(opts, "nocopy")
	}
	return source + ":" + v.Target + ":" + strings.Join(opts, ",")
}

// networkSettings are the container's network mode and its endpoints.
func networkSettings(p *types.Project, s types.ServiceConfig, o createOptions) (string, *networkingConfig) {
	if s.NetworkMode != "" {
		return s.NetworkMode, nil
	}
	if len(p.Networks) == 0 {
		return "none", nil
	}
	keys := s.NetworksByPriority()
	primary := "default"
	var rest []string
	if len(keys) > 0 {
		primary, rest = keys[0], keys[1:]
	}
	endpoint := func(key string) *endpointSettings {
		cfg := s.Networks[key]
		ep := &endpointSettings{Aliases: []string{ContainerName(p.Name, s, o.number)}}
		if o.aliases {
			if cfg.ServiceNameAliasEnabled() {
				ep.Aliases = append(ep.Aliases, s.Name)
			}
			if cfg != nil {
				ep.Aliases = append(ep.Aliases, cfg.Aliases...)
			}
		}
		if cfg != nil {
			if cfg.Ipv4Address != "" || cfg.Ipv6Address != "" || len(cfg.LinkLocalIPs) > 0 {
				ep.IPAMConfig = &endpointIPAM{IPv4Address: cfg.Ipv4Address, IPv6Address: cfg.Ipv6Address, LinkLocalIPs: cfg.LinkLocalIPs}
			}
			ep.MacAddress = cfg.MacAddress
			ep.GwPriority = cfg.GatewayPriority
			if len(cfg.DriverOpts) > 0 {
				ep.DriverOpts = cfg.DriverOpts
			}
		}
		return ep
	}
	main := endpoint(primary)
	if main.MacAddress == "" {
		main.MacAddress = s.MacAddress
	}
	eps := map[string]*endpointSettings{p.Networks[primary].Name: main}
	for _, key := range rest {
		eps[p.Networks[key].Name] = endpoint(key)
	}
	return p.Networks[primary].Name, &networkingConfig{EndpointsConfig: eps}
}
