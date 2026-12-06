package cli

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/docker/go-units"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/castlemilk/micropod/dockercli/internal/opts"
)

// The rest of docker run's and create's flags. Every one reaches the
// engine as docker sends it; the engine refuses what it cannot do on a
// shared machine (devices, GPUs, other runtimes, …) with its own reason.

type logConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config"`
}

type weightDevice struct {
	Path   string
	Weight uint16
}

type throttleDevice struct {
	Path string
	Rate uint64
}

type deviceMapping struct {
	PathOnHost        string
	PathInContainer   string
	CgroupPermissions string
}

type deviceRequest struct {
	Driver       string
	Count        int
	DeviceIDs    []string
	Capabilities [][]string
	Options      map[string]string
}

// networkAttachment is one --network: a name, or docker's
// name=…,alias=…,ip=…,ip6=…,mac-address=…,link-local-ip=…,driver-opt=…,gw-priority=… form.
type networkAttachment struct {
	target       string
	aliases      []string
	driverOpts   map[string]string
	ipv4, ipv6   string
	linkLocalIPs []string
	macAddress   string
	gwPriority   int
}

// networkValue is --network.
type networkValue struct{ list []networkAttachment }

var networkLongSyntax = regexp.MustCompile(`\w+=\w+(,\w+=\w+)*`)

func (n *networkValue) String() string { return "" }
func (n *networkValue) Type() string   { return "network" }

// Set reads a name or the long form, as docker's NetworkOpt does.
func (n *networkValue) Set(value string) error {
	var a networkAttachment
	if !networkLongSyntax.MatchString(value) {
		a.target = value
		n.list = append(n.list, a)
		return nil
	}
	fields, err := csv.NewReader(strings.NewReader(value)).Read()
	if err != nil {
		return err
	}
	a.aliases = []string{}
	for _, field := range fields {
		key, val, ok := strings.Cut(strings.ToLower(field), "=")
		if !ok || key == "" {
			return fmt.Errorf("invalid field %s", field)
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		switch key {
		case "name":
			a.target = val
		case "alias":
			a.aliases = append(a.aliases, val)
		case "ip", "ip6", "link-local-ip":
			addr, err := netip.ParseAddr(val)
			if err != nil {
				return err
			}
			switch key {
			case "ip":
				a.ipv4 = addr.String()
			case "ip6":
				a.ipv6 = addr.String()
			default:
				a.linkLocalIPs = append(a.linkLocalIPs, addr.String())
			}
		case "mac-address":
			a.macAddress = val
		case "driver-opt":
			k, v, ok := strings.Cut(strings.ToLower(val), "=")
			if !ok || k == "" {
				return errors.New("invalid key value pair format in driver options")
			}
			if a.driverOpts == nil {
				a.driverOpts = map[string]string{}
			}
			a.driverOpts[strings.TrimSpace(k)] = strings.TrimSpace(v)
		case "gw-priority":
			p, err := strconv.Atoi(val)
			if err != nil {
				var numErr *strconv.NumError
				if errors.As(err, &numErr) {
					err = numErr.Err
				}
				return fmt.Errorf("invalid gw-priority (%s): %w", val, err)
			}
			a.gwPriority = p
		default:
			return errors.New("invalid field key " + key)
		}
	}
	if a.target == "" {
		return errors.New("network name/id is not specified")
	}
	n.list = append(n.list, a)
	return nil
}

// listValue is a validated list flag.
type listValue struct {
	list  *[]string
	check func(string) (string, error)
	typ   string
}

func (l listValue) String() string { return "" }
func (l listValue) Type() string   { return l.typ }
func (l listValue) Set(v string) error {
	if l.check != nil {
		var err error
		if v, err = l.check(v); err != nil {
			return err
		}
	}
	*l.list = append(*l.list, v)
	return nil
}

// ipValue is docker's --ip/--ip6 (pflag's IP flag).
type ipValue struct{ v *string }

func (i ipValue) String() string { return *i.v }
func (i ipValue) Type() string   { return "ip" }
func (i ipValue) Set(s string) error {
	ip := net.ParseIP(strings.TrimSpace(s))
	if ip == nil {
		return fmt.Errorf("failed to parse IP: %q", s)
	}
	*i.v = ip.String()
	return nil
}

var deviceCgroupRule = regexp.MustCompile(`^[acb] ([0-9]+|\*):([0-9]+|\*) [rwm]{1,3}$`)

func weightDeviceOf(val string) (*weightDevice, error) {
	k, v, ok := strings.Cut(val, ":")
	if !ok || k == "" {
		return nil, fmt.Errorf("bad format: %s", val)
	}
	if !strings.HasPrefix(k, "/dev/") {
		return nil, fmt.Errorf("bad format for device path: %s", val)
	}
	w, err := strconv.ParseUint(v, 10, 16)
	if err != nil || w > 0 && (w < 10 || w > 1000) {
		return nil, fmt.Errorf("invalid weight for device: %s", val)
	}
	return &weightDevice{Path: k, Weight: uint16(w)}, nil
}

func throttleDeviceOf(val string, bytes bool) (*throttleDevice, error) {
	k, v, ok := strings.Cut(val, ":")
	if !ok || k == "" {
		return nil, fmt.Errorf("bad format: %s", val)
	}
	if !strings.HasPrefix(k, "/dev/") {
		return nil, fmt.Errorf("bad format for device path: %s", val)
	}
	if bytes {
		rate, err := units.RAMInBytes(v)
		if err != nil || rate < 0 {
			return nil, fmt.Errorf("invalid rate for device: %s. The correct format is <device-path>:<number>[<unit>]. Number must be a positive integer. Unit is optional and can be kb, mb, or gb", val)
		}
		return &throttleDevice{Path: k, Rate: uint64(rate)}, nil
	}
	rate, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid rate for device: %s. The correct format is <device-path>:<number>. Number must be a positive integer", val)
	}
	return &throttleDevice{Path: k, Rate: rate}, nil
}

// gpuValue is docker's --gpus.
type gpuValue struct{ list *[]deviceRequest }

func (g gpuValue) String() string { return "" }
func (g gpuValue) Type() string   { return "gpu-request" }
func (g gpuValue) Set(value string) error {
	fields, err := csv.NewReader(strings.NewReader(value)).Read()
	if err != nil {
		return err
	}
	req := deviceRequest{}
	seen := map[string]bool{}
	for _, field := range fields {
		key, val, withValue := strings.Cut(field, "=")
		if !withValue {
			key, val = "count", key
		}
		if seen[key] {
			return fmt.Errorf("gpu request key '%s' can be specified only once", key)
		}
		seen[key] = true
		switch key {
		case "driver":
			req.Driver = val
		case "count":
			if val == "all" {
				req.Count = -1
				break
			}
			n, err := strconv.Atoi(val)
			if err != nil {
				var numErr *strconv.NumError
				if errors.As(err, &numErr) {
					err = numErr.Err
				}
				return fmt.Errorf(`invalid count (%s): value must be either "all" or an integer: %w`, val, err)
			}
			req.Count = n
		case "device":
			req.DeviceIDs = strings.Split(val, ",")
		case "capabilities":
			req.Capabilities = [][]string{append(strings.Split(val, ","), "gpu")}
		case "options":
			f, err := csv.NewReader(strings.NewReader(val)).Read()
			if err != nil {
				return fmt.Errorf("failed to read gpu options: %w", err)
			}
			req.Options = opts.Labels(f)
		default:
			return fmt.Errorf("unexpected key '%s' in '%s'", key, field)
		}
	}
	if !seen["count"] && req.DeviceIDs == nil {
		req.Count = 1
	}
	if req.Options == nil {
		req.Options = map[string]string{}
	}
	if req.Capabilities == nil {
		req.Capabilities = [][]string{{"gpu"}}
	}
	*g.list = append(*g.list, req)
	return nil
}

// runExtras are the flags beyond the common ones.
type runExtras struct {
	networks                                                                    networkValue
	ipv4, ipv6, macAddress, domainname, cgroupParent, cgroupns, ipc, pid, uts   string
	userns, runtime, isolation, logDriver, volumeDriver, cpusetCpus, cpusetMems string
	linkLocalIPs, logOpts, storageOpts, annotations, devices, cgroupRules       []string
	blkioWeight                                                                 uint16
	weightDevices, readBps, writeBps, readIOps, writeIOps                       []string
	gpus                                                                        []deviceRequest
	cpuCount, cpuPercent, cpuPeriod, cpuQuota, cpuRtPeriod, cpuRtRuntime        int64
	memoryReservation, ioMaxBandwidth                                           int64
	ioMaxIOps                                                                   uint64
	swappiness                                                                  int64
	oomKillDisable, useAPISocket                                                bool
	healthStartInterval                                                         time.Duration
	umask, kernelMemory                                                         string
}

func addExtraFlags(fl *pflag.FlagSet, e *runExtras, run bool) {
	fl.Var(listValue{list: &e.annotations, typ: "map"}, "annotation", "Add an annotation to the container (passed through to the OCI runtime)")
	fl.Uint16Var(&e.blkioWeight, "blkio-weight", 0, "Block IO (relative weight), between 10 and 1000, or 0 to disable (default 0)")
	fl.Var(listValue{list: &e.weightDevices, typ: "list", check: func(v string) (string, error) { _, err := weightDeviceOf(v); return v, err }},
		"blkio-weight-device", "Block IO weight (relative device weight)")
	fl.StringVar(&e.cgroupParent, "cgroup-parent", "", "Optional parent cgroup for the container")
	fl.StringVar(&e.cgroupns, "cgroupns", "", "Cgroup namespace to use (host|private)\n'host':    Run the container in the Docker host's cgroup namespace\n'private': Run the container in its own private cgroup namespace\n'':        Use the cgroup namespace as configured by the\n           default-cgroupns-mode option on the daemon (default)")
	fl.Int64Var(&e.cpuCount, "cpu-count", 0, "CPU count (Windows only)")
	fl.Int64Var(&e.cpuPercent, "cpu-percent", 0, "CPU percent (Windows only)")
	fl.Int64Var(&e.cpuPeriod, "cpu-period", 0, "Limit CPU CFS (Completely Fair Scheduler) period")
	fl.Int64Var(&e.cpuQuota, "cpu-quota", 0, "Limit CPU CFS (Completely Fair Scheduler) quota")
	fl.Int64Var(&e.cpuRtPeriod, "cpu-rt-period", 0, "Limit CPU real-time period in microseconds")
	fl.Int64Var(&e.cpuRtRuntime, "cpu-rt-runtime", 0, "Limit CPU real-time runtime in microseconds")
	fl.StringVar(&e.cpusetCpus, "cpuset-cpus", "", "CPUs in which to allow execution (0-3, 0,1)")
	fl.StringVar(&e.cpusetMems, "cpuset-mems", "", "MEMs in which to allow execution (0-3, 0,1)")
	fl.Var(listValue{list: &e.devices, typ: "list"}, "device", "Add a host device to the container")
	fl.Var(listValue{list: &e.cgroupRules, typ: "list", check: func(v string) (string, error) {
		if !deviceCgroupRule.MatchString(v) {
			return v, fmt.Errorf("invalid device cgroup format '%s'", v)
		}
		return v, nil
	}}, "device-cgroup-rule", "Add a rule to the cgroup allowed devices list")
	fl.Var(listValue{list: &e.readBps, typ: "list", check: func(v string) (string, error) { _, err := throttleDeviceOf(v, true); return v, err }},
		"device-read-bps", "Limit read rate (bytes per second) from a device")
	fl.Var(listValue{list: &e.readIOps, typ: "list", check: func(v string) (string, error) { _, err := throttleDeviceOf(v, false); return v, err }},
		"device-read-iops", "Limit read rate (IO per second) from a device")
	fl.Var(listValue{list: &e.writeBps, typ: "list", check: func(v string) (string, error) { _, err := throttleDeviceOf(v, true); return v, err }},
		"device-write-bps", "Limit write rate (bytes per second) to a device")
	fl.Var(listValue{list: &e.writeIOps, typ: "list", check: func(v string) (string, error) { _, err := throttleDeviceOf(v, false); return v, err }},
		"device-write-iops", "Limit write rate (IO per second) to a device")
	fl.Bool("disable-content-trust", true, "Skip image verification (deprecated)")
	_ = fl.MarkDeprecated("disable-content-trust", "support for docker content trust was removed")
	fl.StringVar(&e.domainname, "domainname", "", "Container NIS domain name")
	fl.Var(gpuValue{list: &e.gpus}, "gpus", "GPU devices to add to the container ('all' to pass all GPUs)")
	fl.DurationVar(&e.healthStartInterval, "health-start-interval", 0, "Time between running the check during the start period (ms|s|m|h) (default 0s)")
	fl.Var(opts.MemBytes{V: &e.ioMaxBandwidth}, "io-maxbandwidth", "Maximum IO bandwidth limit for the system drive (Windows only)")
	fl.Uint64Var(&e.ioMaxIOps, "io-maxiops", 0, "Maximum IOps limit for the system drive (Windows only)")
	fl.Var(ipValue{&e.ipv4}, "ip", "IPv4 address (e.g., 172.30.100.104)")
	fl.Var(ipValue{&e.ipv6}, "ip6", "IPv6 address (e.g., 2001:db8::33)")
	fl.StringVar(&e.ipc, "ipc", "", "IPC mode to use")
	fl.StringVar(&e.isolation, "isolation", "", "Container isolation technology")
	fl.StringVar(&e.kernelMemory, "kernel-memory", "", "Kernel memory limit (deprecated)")
	_ = fl.MarkDeprecated("kernel-memory", "and no longer supported by the kernel")
	fl.Var(listValue{list: &e.linkLocalIPs, typ: "list"}, "link-local-ip", "Container IPv4/IPv6 link-local addresses")
	fl.StringVar(&e.logDriver, "log-driver", "", "Logging driver for the container")
	fl.Var(listValue{list: &e.logOpts, typ: "list"}, "log-opt", "Log driver options")
	fl.StringVar(&e.macAddress, "mac-address", "", "Container MAC address (e.g., 92:d0:c6:0a:29:33)")
	fl.Var(opts.MemBytes{V: &e.memoryReservation}, "memory-reservation", "Memory soft limit")
	fl.Int64Var(&e.swappiness, "memory-swappiness", -1, "Tune container memory swappiness (0 to 100)")
	fl.BoolVar(&e.oomKillDisable, "oom-kill-disable", false, "Disable OOM Killer")
	fl.StringVar(&e.pid, "pid", "", "PID namespace to use")
	fl.StringVar(&e.runtime, "runtime", "", "Runtime to use for this container")
	fl.Var(listValue{list: &e.storageOpts, typ: "list"}, "storage-opt", "Storage driver options for the container")
	fl.StringVar(&e.umask, "umask", "", "Set umask for the container")
	_ = fl.SetAnnotation("umask", "version", []string{"1.56"})
	fl.StringVar(&e.userns, "userns", "", "User namespace to use")
	fl.StringVar(&e.uts, "uts", "", "UTS namespace to use")
	fl.StringVar(&e.volumeDriver, "volume-driver", "", "Optional volume driver for the container")
	fl.BoolVar(&e.useAPISocket, "use-api-socket", false, "Bind mount Docker API socket and required auth")
}

func validNamespace(mode string, container bool) bool {
	return mode == "" || mode == "host" || container && strings.HasPrefix(mode, "container:") && len(mode) > len("container:")
}

// securityOpts are docker's --security-opt: key=value (or key:value),
// a seccomp profile file read and compacted, systempaths=unconfined as
// empty masked and read-only path lists.
func securityOpts(in []string) (out, masked, readonly []string, err error) {
	for _, opt := range in {
		k, v, ok := strings.Cut(opt, "=")
		if !ok && k != "no-new-privileges" {
			k, v, ok = strings.Cut(opt, ":")
		}
		if (!ok || v == "") && k != "no-new-privileges" {
			return nil, nil, nil, fmt.Errorf("invalid --security-opt: %q", opt)
		}
		if k == "seccomp" && v != "builtin" && v != "unconfined" {
			f, err := os.ReadFile(v)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("opening seccomp profile (%s) failed: %w", v, err)
			}
			var b bytes.Buffer
			if err := json.Compact(&b, f); err != nil {
				return nil, nil, nil, fmt.Errorf("compacting json for seccomp profile (%s) failed: %w", v, err)
			}
			opt = "seccomp=" + b.String()
		}
		if opt == "systempaths=unconfined" {
			masked, readonly = []string{}, []string{}
			continue
		}
		out = append(out, opt)
	}
	return out, masked, readonly, nil
}

// linuxDevice is docker's --device: /dev/x[:/dev/y][:rwm].
func linuxDevice(val string) (deviceMapping, error) {
	if strings.Count(val, ":") > 2 {
		return deviceMapping{}, fmt.Errorf("bad format for path: %s", val)
	}
	parts := strings.SplitN(val, ":", 3)
	if parts[0] == "" {
		return deviceMapping{}, fmt.Errorf("bad format for path: %s", val)
	}
	validMode := func(m string) bool {
		if m == "" {
			return false
		}
		seen := map[rune]bool{}
		for _, ch := range m {
			if !strings.ContainsRune("rwm", ch) || seen[ch] {
				return false
			}
			seen[ch] = true
		}
		return true
	}
	d := deviceMapping{PathOnHost: parts[0], CgroupPermissions: "rwm"}
	containerPath := parts[0]
	switch len(parts) {
	case 2:
		if validMode(parts[1]) {
			d.CgroupPermissions = parts[1]
		} else {
			d.PathInContainer, containerPath = parts[1], parts[1]
		}
	case 3:
		if !validMode(parts[2]) {
			return d, fmt.Errorf("bad mode specified: %s", parts[2])
		}
		d.PathInContainer, d.CgroupPermissions, containerPath = parts[1], parts[2], parts[1]
	}
	if !path.IsAbs(containerPath) {
		return d, fmt.Errorf("%s is not an absolute path", containerPath)
	}
	if d.PathInContainer == "" {
		d.PathInContainer = d.PathOnHost
	}
	return d, nil
}

// applyExtras puts the extra flags, the networks and the security options
// into the create request, with docker's checks and words.
func (c *CLI) applyExtras(cmd *cobra.Command, o *containerOptions, req *createRequest) error {
	e := &o.extra
	h := &req.HostConfig
	if e.macAddress != "" {
		if _, err := net.ParseMAC(strings.TrimSpace(e.macAddress)); err != nil {
			return fmt.Errorf("%s is not a valid mac address", e.macAddress)
		}
	}
	if e.swappiness != -1 && (e.swappiness < 0 || e.swappiness > 100) {
		return fmt.Errorf("invalid value: %d. Valid memory swappiness range is 0-100", e.swappiness)
	}
	for _, d := range e.devices {
		dev, err := linuxDevice(d)
		if err != nil {
			return err
		}
		h.Devices = append(h.Devices, dev)
	}
	switch {
	case !validNamespace(e.pid, true):
		return errors.New("--pid: invalid PID mode")
	case !validNamespace(e.uts, false):
		return errors.New("--uts: invalid UTS mode")
	case !validNamespace(e.userns, false):
		return errors.New("--userns: invalid USER mode")
	case e.cgroupns != "" && e.cgroupns != "host" && e.cgroupns != "private":
		return errors.New("--cgroupns: invalid CGROUP mode")
	}
	if e.logDriver == "none" && len(e.logOpts) > 0 {
		return fmt.Errorf("invalid logging opts for driver %s", e.logDriver)
	}
	secOpts, masked, readonly, err := securityOpts(o.securityOpt)
	if err != nil {
		return err
	}
	storage := map[string]string{}
	for _, s := range e.storageOpts {
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			return errors.New("invalid storage option")
		}
		storage[k] = v
	}
	h.SecurityOpt, h.MaskedPaths, h.ReadonlyPaths = secOpts, masked, readonly
	if len(storage) > 0 {
		h.StorageOpt = storage
	}
	h.LogConfig = logConfig{Type: e.logDriver, Config: opts.Labels(e.logOpts)}
	h.VolumeDriver, h.CgroupnsMode, h.IpcMode, h.PidMode, h.UTSMode = e.volumeDriver, e.cgroupns, e.ipc, e.pid, e.uts
	h.UsernsMode, h.Runtime, h.Isolation, h.CgroupParent = e.userns, e.runtime, e.isolation, e.cgroupParent
	h.BlkioWeight, h.CPUPeriod, h.CPUQuota = e.blkioWeight, e.cpuPeriod, e.cpuQuota
	h.CPURealtimePeriod, h.CPURealtimeRuntime, h.CpusetCpus, h.CpusetMems = e.cpuRtPeriod, e.cpuRtRuntime, e.cpusetCpus, e.cpusetMems
	h.DeviceCgroupRules, h.DeviceRequests, h.MemoryReservation = e.cgroupRules, e.gpus, e.memoryReservation
	h.CPUCount, h.CPUPercent, h.IOMaximumIOps, h.IOMaximumBandwidth = e.cpuCount, e.cpuPercent, e.ioMaxIOps, uint64(e.ioMaxBandwidth)
	oom := e.oomKillDisable
	h.OomKillDisable = &oom
	swappiness := e.swappiness
	h.MemorySwappiness = &swappiness
	if len(e.annotations) > 0 {
		h.Annotations = opts.Labels(e.annotations)
	}
	for _, w := range e.weightDevices {
		d, _ := weightDeviceOf(w)
		h.BlkioWeightDevice = append(h.BlkioWeightDevice, d)
	}
	for _, t := range []struct {
		in    []string
		out   *[]*throttleDevice
		bytes bool
	}{{e.readBps, &h.BlkioDeviceReadBps, true}, {e.writeBps, &h.BlkioDeviceWriteBps, true},
		{e.readIOps, &h.BlkioDeviceReadIOps, false}, {e.writeIOps, &h.BlkioDeviceWriteIOps, false}} {
		for _, v := range t.in {
			d, _ := throttleDeviceOf(v, t.bytes)
			*t.out = append(*t.out, d)
		}
	}
	req.Domainname = e.domainname
	if e.useAPISocket {
		h.Mounts = append(h.Mounts, opts.Mount{Type: "bind", Source: "/var/run/docker.sock", Target: "/var/run/docker.sock",
			BindOptions: map[string]any{}})
	}
	return c.applyNetworks(o, req)
}

// applyNetworks is docker's parseNetworkOpts: the first network takes the
// container-wide --network-alias, --ip, --ip6, --mac-address and
// --link-local-ip.
func (c *CLI) applyNetworks(o *containerOptions, req *createRequest) error {
	e := &o.extra
	h := &req.HostConfig
	list := e.networks.list
	h.NetworkMode = "default"
	if len(list) > 0 {
		h.NetworkMode = list[0].target
	}
	req.NetworkingConfig.EndpointsConfig = map[string]*endpointSettings{}
	defaulted := len(list) == 0
	if defaulted {
		list = []networkAttachment{{target: "default"}}
	}
	userDefined, other := false, false
	for i, n := range list {
		if userDefinedNetwork(n.target) {
			userDefined = true
		} else {
			other = true
		}
		if i == 0 {
			switch {
			case len(n.aliases) > 0 && len(o.aliases) > 0:
				return errors.New("conflicting options: cannot specify both --network-alias and per-network alias")
			case n.ipv4 != "" && e.ipv4 != "":
				return errors.New("conflicting options: cannot specify both --ip and per-network IPv4 address")
			case n.ipv6 != "" && e.ipv6 != "":
				return errors.New("conflicting options: cannot specify both --ip6 and per-network IPv6 address")
			case n.macAddress != "" && e.macAddress != "":
				return errors.New("conflicting options: cannot specify both --mac-address and per-network MAC address")
			case len(n.linkLocalIPs) > 0 && len(e.linkLocalIPs) > 0:
				return errors.New("conflicting options: cannot specify both --link-local-ip and per-network link-local IP addresses")
			}
			if len(o.aliases) > 0 {
				n.aliases = append([]string(nil), o.aliases...)
			}
			if e.ipv4 != "" {
				n.ipv4 = e.ipv4
			}
			if e.ipv6 != "" {
				n.ipv6 = e.ipv6
			}
			if e.macAddress != "" {
				n.macAddress = e.macAddress
			}
			if len(e.linkLocalIPs) > 0 {
				n.linkLocalIPs = e.linkLocalIPs
			}
		}
		if strings.TrimSpace(n.target) == "" {
			return errors.New("no name set for network")
		}
		var links []string
		if userDefinedNetwork(n.target) && i == 0 && len(o.links) > 0 {
			links = o.links
		}
		if !userDefinedNetwork(n.target) {
			if len(n.aliases) > 0 {
				return errors.New("network-scoped aliases are only supported for user-defined networks")
			}
			if len(links) > 0 {
				return errors.New("links are only supported for user-defined networks")
			}
		}
		ep := &endpointSettings{Aliases: n.aliases, DriverOpts: n.driverOpts, GwPriority: n.gwPriority, Links: links}
		if n.ipv4 != "" || n.ipv6 != "" || len(n.linkLocalIPs) > 0 {
			ep.IPAMConfig = &endpointIPAM{IPv4Address: n.ipv4, IPv6Address: n.ipv6, LinkLocalIPs: n.linkLocalIPs}
		}
		if n.macAddress != "" {
			mac, err := net.ParseMAC(strings.TrimSpace(n.macAddress))
			if err != nil {
				return fmt.Errorf("%s is not a valid mac address", n.macAddress)
			}
			ep.MacAddress = mac.String()
		}
		if _, dup := req.NetworkingConfig.EndpointsConfig[n.target]; dup {
			return fmt.Errorf("network %q is specified multiple times", n.target)
		}
		if !defaulted && i == 0 && len(e.networks.list) == 1 && ep.empty() {
			continue
		}
		req.NetworkingConfig.EndpointsConfig[n.target] = ep
	}
	if userDefined && other {
		return errors.New("conflicting options: cannot attach both user-defined and non-user-defined network-modes")
	}
	return nil
}

func (e *endpointSettings) empty() bool {
	return e.IPAMConfig == nil && len(e.Links) == 0 && len(e.Aliases) == 0 && len(e.DriverOpts) == 0 &&
		e.GwPriority == 0 && e.MacAddress == ""
}
