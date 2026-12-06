package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/distribution/reference"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/opts"
	"github.com/castlemilk/micropod/dockercli/internal/stream"
)

// containerOptions are `docker run` and `docker create`'s flags.
type containerOptions struct {
	name, platform, pull, workdir, user, entrypoint, hostname, restart, stopSignal  string
	healthCmd, cidfile                                                              string
	memory, memorySwap, shmSize, cpus                                               int64
	healthInterval, healthTimeout, healthStartPeriod                                time.Duration
	env, envFile, volumes, mounts, publish, labels, labelFile, addHost, networks    []string
	aliases, capAdd, capDrop, securityOpt, tmpfs, expose, dns, dnsSearch, dnsOption []string
	ulimits, volumesFrom, groupAdd, sysctls, links                                  []string
	detach, rm, interactive, tty, init, privileged, publishAll, readOnly, quiet     bool
	noHealthcheck, sigProxy                                                         bool
	healthRetries, stopTimeout, pidsLimit, cpuShares, oomScoreAdj                   int
	attach                                                                          []string
}

// notServedRunFlags are docker run flags this command does not serve yet:
// given, they fail loudly instead of being ignored.
var notServedRunFlags = []string{
	"annotation", "blkio-weight", "blkio-weight-device", "cgroup-parent", "cgroupns", "cpu-count", "cpu-percent",
	"cpu-period", "cpu-quota", "cpu-rt-period", "cpu-rt-runtime", "cpuset-cpus", "cpuset-mems", "detach-keys",
	"device", "device-cgroup-rule", "device-read-bps", "device-read-iops", "device-write-bps", "device-write-iops",
	"disable-content-trust", "domainname", "gpus", "health-start-interval", "io-maxbandwidth", "io-maxiops", "ip",
	"ip6", "ipc", "isolation", "link-local-ip", "log-driver", "log-opt", "mac-address", "memory-reservation",
	"memory-swappiness", "oom-kill-disable", "pid", "runtime", "storage-opt", "use-api-socket", "userns", "uts",
	"volume-driver",
}

func addContainerFlags(fl *pflag.FlagSet, o *containerOptions, run bool) {
	fl.SetInterspersed(false)
	fl.Bool("help", false, "Print usage")
	fl.StringArrayVar(&o.addHost, "add-host", nil, "Add a custom host-to-IP mapping (host:ip)")
	fl.StringArrayVarP(&o.attach, "attach", "a", nil, "Attach to STDIN, STDOUT or STDERR")
	fl.StringArrayVar(&o.capAdd, "cap-add", nil, "Add Linux capabilities")
	fl.StringArrayVar(&o.capDrop, "cap-drop", nil, "Drop Linux capabilities")
	fl.StringVar(&o.cidfile, "cidfile", "", "Write the container ID to the file")
	fl.IntVarP(&o.cpuShares, "cpu-shares", "c", 0, "CPU shares (relative weight)")
	fl.Var(opts.CPUs{V: &o.cpus}, "cpus", "Number of CPUs")
	fl.StringArrayVar(&o.dns, "dns", nil, "Set custom DNS servers")
	fl.StringArrayVar(&o.dnsOption, "dns-option", nil, "Set DNS options")
	fl.StringArrayVar(&o.dnsSearch, "dns-search", nil, "Set custom DNS search domains")
	fl.StringVar(&o.entrypoint, "entrypoint", "", "Overwrite the default ENTRYPOINT of the image")
	fl.StringArrayVarP(&o.env, "env", "e", nil, "Set environment variables")
	fl.StringArrayVar(&o.envFile, "env-file", nil, "Read in a file of environment variables")
	fl.StringArrayVar(&o.expose, "expose", nil, "Expose a port or a range of ports")
	fl.StringArrayVar(&o.groupAdd, "group-add", nil, "Add additional groups to join")
	fl.StringVar(&o.healthCmd, "health-cmd", "", "Command to run to check health")
	fl.DurationVar(&o.healthInterval, "health-interval", 0, "Time between running the check (ms|s|m|h) (default 0s)")
	fl.IntVar(&o.healthRetries, "health-retries", 0, "Consecutive failures needed to report unhealthy")
	fl.DurationVar(&o.healthStartPeriod, "health-start-period", 0, "Start period for the container to initialize before starting health-retries countdown (ms|s|m|h) (default 0s)")
	fl.DurationVar(&o.healthTimeout, "health-timeout", 0, "Maximum time to allow one check to run (ms|s|m|h) (default 0s)")
	fl.StringVarP(&o.hostname, "hostname", "h", "", "Container host name")
	fl.BoolVar(&o.init, "init", false, "Run an init inside the container that forwards signals and reaps processes")
	fl.BoolVarP(&o.interactive, "interactive", "i", false, "Keep STDIN open even if not attached")
	fl.StringArrayVarP(&o.labels, "label", "l", nil, "Set meta data on a container")
	fl.StringArrayVar(&o.labelFile, "label-file", nil, "Read in a line delimited file of labels")
	fl.StringArrayVar(&o.links, "link", nil, "Add link to another container")
	fl.VarP(opts.MemBytes{V: &o.memory}, "memory", "m", "Memory limit")
	fl.Var(opts.MemSwapBytes{MemBytes: opts.MemBytes{V: &o.memorySwap}}, "memory-swap", "Swap limit equal to memory plus swap: '-1' to enable unlimited swap")
	fl.StringArrayVar(&o.mounts, "mount", nil, "Attach a filesystem mount to the container")
	fl.StringVar(&o.name, "name", "", "Assign a name to the container")
	fl.StringArrayVar(&o.networks, "network", nil, "Connect a container to a network")
	fl.StringArrayVar(&o.networks, "net", nil, "Connect a container to a network")
	_ = fl.MarkHidden("net")
	fl.StringArrayVar(&o.aliases, "network-alias", nil, "Add network-scoped alias for the container")
	fl.StringArrayVar(&o.aliases, "net-alias", nil, "Add network-scoped alias for the container")
	_ = fl.MarkHidden("net-alias")
	fl.BoolVar(&o.noHealthcheck, "no-healthcheck", false, "Disable any container-specified HEALTHCHECK")
	fl.IntVar(&o.oomScoreAdj, "oom-score-adj", 0, "Tune host's OOM preferences (-1000 to 1000)")
	fl.IntVar(&o.pidsLimit, "pids-limit", 0, "Tune container pids limit (set -1 for unlimited)")
	fl.StringVar(&o.platform, "platform", os.Getenv("DOCKER_DEFAULT_PLATFORM"), "Set platform if server is multi-platform capable")
	fl.BoolVar(&o.privileged, "privileged", false, "Give extended privileges to this container")
	fl.StringArrayVarP(&o.publish, "publish", "p", nil, "Publish a container's port(s) to the host")
	fl.BoolVarP(&o.publishAll, "publish-all", "P", false, "Publish all exposed ports to random ports")
	fl.StringVar(&o.pull, "pull", "missing", `Pull image before running ("always", "missing", "never")`)
	fl.BoolVarP(&o.quiet, "quiet", "q", false, "Suppress the pull output")
	fl.BoolVar(&o.readOnly, "read-only", false, "Mount the container's root filesystem as read only")
	fl.StringVar(&o.restart, "restart", "no", "Restart policy to apply when a container exits")
	fl.BoolVar(&o.rm, "rm", false, "Automatically remove the container and its associated anonymous volumes when it exits")
	fl.StringArrayVar(&o.securityOpt, "security-opt", nil, "Security Options")
	fl.Var(opts.MemBytes{V: &o.shmSize}, "shm-size", "Size of /dev/shm")
	fl.StringVar(&o.stopSignal, "stop-signal", "", "Signal to stop the container")
	fl.IntVar(&o.stopTimeout, "stop-timeout", 0, "Timeout (in seconds) to stop a container")
	fl.StringArrayVar(&o.sysctls, "sysctl", nil, "Sysctl options")
	fl.StringArrayVar(&o.tmpfs, "tmpfs", nil, "Mount a tmpfs directory")
	fl.BoolVarP(&o.tty, "tty", "t", false, "Allocate a pseudo-TTY")
	fl.StringArrayVar(&o.ulimits, "ulimit", nil, "Ulimit options")
	fl.StringVarP(&o.user, "user", "u", "", "Username or UID (format: <name|uid>[:<group|gid>])")
	fl.StringArrayVarP(&o.volumes, "volume", "v", nil, "Bind mount a volume")
	fl.StringArrayVar(&o.volumesFrom, "volumes-from", nil, "Mount volumes from the specified container(s)")
	fl.StringVarP(&o.workdir, "workdir", "w", "", "Working directory inside the container")
	if run {
		fl.BoolVarP(&o.detach, "detach", "d", false, "Run container in background and print container ID")
		fl.BoolVar(&o.sigProxy, "sig-proxy", true, "Proxy received signals to the process")
	}
	for _, name := range notServedRunFlags {
		fl.String(name, "", "not served yet")
		_ = fl.MarkHidden(name)
	}
}

// notServedFlag fails loudly on a flag this command does not serve yet.
func notServedFlag(cmd *cobra.Command, names []string) error {
	for _, name := range names {
		if cmd.Flags().Changed(name) {
			return &engine.UnsupportedError{What: fmt.Sprintf("`%s --%s`", cmd.CommandPath(), name)}
		}
	}
	return nil
}

// createRequest is POST /containers/create's body, as docker sends it.
type createRequest struct {
	Hostname         string              `json:"Hostname"`
	Domainname       string              `json:"Domainname"`
	User             string              `json:"User"`
	AttachStdin      bool                `json:"AttachStdin"`
	AttachStdout     bool                `json:"AttachStdout"`
	AttachStderr     bool                `json:"AttachStderr"`
	ExposedPorts     map[string]struct{} `json:"ExposedPorts,omitempty"`
	Tty              bool                `json:"Tty"`
	OpenStdin        bool                `json:"OpenStdin"`
	StdinOnce        bool                `json:"StdinOnce"`
	Env              []string            `json:"Env"`
	Cmd              []string            `json:"Cmd"`
	Healthcheck      *healthConfig       `json:"Healthcheck,omitempty"`
	Image            string              `json:"Image"`
	Volumes          map[string]struct{} `json:"Volumes"`
	WorkingDir       string              `json:"WorkingDir"`
	Entrypoint       []string            `json:"Entrypoint"`
	Labels           map[string]string   `json:"Labels"`
	StopSignal       string              `json:"StopSignal,omitempty"`
	StopTimeout      *int                `json:"StopTimeout,omitempty"`
	HostConfig       hostConfig          `json:"HostConfig"`
	NetworkingConfig networkingConfig    `json:"NetworkingConfig"`
}

type healthConfig struct {
	Test        []string      `json:",omitempty"`
	Interval    time.Duration `json:",omitempty"`
	Timeout     time.Duration `json:",omitempty"`
	StartPeriod time.Duration `json:",omitempty"`
	Retries     int           `json:",omitempty"`
}

type ulimit struct {
	Name string
	Hard int64
	Soft int64
}

type restartPolicy struct {
	Name              string
	MaximumRetryCount int
}

type hostConfig struct {
	Binds            []string                      `json:"Binds"`
	ContainerIDFile  string                        `json:"ContainerIDFile"`
	NetworkMode      string                        `json:"NetworkMode"`
	PortBindings     map[string][]opts.PortBinding `json:"PortBindings"`
	RestartPolicy    restartPolicy                 `json:"RestartPolicy"`
	AutoRemove       bool                          `json:"AutoRemove"`
	VolumesFrom      []string                      `json:"VolumesFrom"`
	ConsoleSize      [2]uint                       `json:"ConsoleSize"`
	CapAdd           []string                      `json:"CapAdd"`
	CapDrop          []string                      `json:"CapDrop"`
	DNS              []string                      `json:"Dns"`
	DNSOptions       []string                      `json:"DnsOptions"`
	DNSSearch        []string                      `json:"DnsSearch"`
	ExtraHosts       []string                      `json:"ExtraHosts"`
	GroupAdd         []string                      `json:"GroupAdd"`
	Links            []string                      `json:"Links"`
	OomScoreAdj      int                           `json:"OomScoreAdj"`
	Privileged       bool                          `json:"Privileged"`
	PublishAllPorts  bool                          `json:"PublishAllPorts"`
	ReadonlyRootfs   bool                          `json:"ReadonlyRootfs"`
	SecurityOpt      []string                      `json:"SecurityOpt"`
	Tmpfs            map[string]string             `json:"Tmpfs,omitempty"`
	ShmSize          int64                         `json:"ShmSize"`
	Sysctls          map[string]string             `json:"Sysctls,omitempty"`
	CPUShares        int64                         `json:"CpuShares"`
	Memory           int64                         `json:"Memory"`
	NanoCPUs         int64                         `json:"NanoCpus"`
	MemorySwap       int64                         `json:"MemorySwap"`
	MemorySwappiness *int64                        `json:"MemorySwappiness"`
	PidsLimit        *int64                        `json:"PidsLimit"`
	Ulimits          []ulimit                      `json:"Ulimits"`
	Mounts           []opts.Mount                  `json:"Mounts,omitempty"`
	Init             *bool                         `json:"Init,omitempty"`
	Unused           map[string]json.RawMessage    `json:"-"`
}

type endpointSettings struct {
	Aliases []string `json:"Aliases,omitempty"`
}

type networkingConfig struct {
	EndpointsConfig map[string]*endpointSettings `json:"EndpointsConfig"`
}

// parseContainer turns run/create flags into the create request, as
// docker's parse does.
func (c *CLI) parseContainer(cmd *cobra.Command, o *containerOptions, args []string) (*createRequest, error) {
	if err := notServedFlag(cmd, notServedRunFlags); err != nil {
		return nil, err
	}
	req := &createRequest{Image: args[0], Volumes: map[string]struct{}{}}
	if len(args) > 1 {
		req.Cmd = args[1:]
	}
	attach := map[string]bool{}
	for _, a := range o.attach {
		a = strings.ToLower(a)
		if a != "stdin" && a != "stdout" && a != "stderr" {
			return nil, fmt.Errorf("valid streams are STDIN, STDOUT and STDERR")
		}
		attach[a] = true
	}
	req.AttachStdin, req.AttachStdout, req.AttachStderr = attach["stdin"], attach["stdout"], attach["stderr"]
	if o.interactive {
		req.AttachStdin = true
	}
	if len(o.attach) == 0 {
		req.AttachStdout, req.AttachStderr = true, true
	}
	for _, v := range o.volumes {
		vol, err := opts.ParseVolume(v, "")
		if err != nil {
			return nil, err
		}
		if vol.Source == "" {
			req.Volumes[v] = struct{}{}
			continue
		}
		bind := v
		if host, target, ok := strings.Cut(v, ":"); ok && !filepath.IsAbs(host) && strings.HasPrefix(host, ".") {
			if abs, err := filepath.Abs(host); err == nil {
				bind = abs + ":" + target
			}
		}
		req.HostConfig.Binds = append(req.HostConfig.Binds, bind)
	}
	for _, m := range o.mounts {
		mount, err := opts.ParseMount(m)
		if err != nil {
			return nil, fmt.Errorf("invalid argument %q for \"--mount\" flag: %w", m, err)
		}
		req.HostConfig.Mounts = append(req.HostConfig.Mounts, mount)
	}
	if len(o.tmpfs) > 0 {
		req.HostConfig.Tmpfs = map[string]string{}
		for _, t := range o.tmpfs {
			k, v, _ := strings.Cut(t, ":")
			req.HostConfig.Tmpfs[k] = v
		}
	}
	if o.entrypoint != "" {
		req.Entrypoint = []string{o.entrypoint}
	} else if cmd.Flags().Changed("entrypoint") {
		req.Entrypoint = []string{""}
	}
	exposed, bindings, err := opts.Ports(o.publish)
	if err != nil {
		return nil, err
	}
	for _, e := range o.expose {
		ex, _, err := opts.Ports([]string{e})
		if err != nil {
			return nil, fmt.Errorf("invalid range format for --expose: %w", err)
		}
		for p := range ex {
			exposed[p] = struct{}{}
		}
	}
	if len(exposed) > 0 {
		req.ExposedPorts = exposed
	}
	req.HostConfig.PortBindings = bindings
	envs, err := c.containerEnv(o)
	if err != nil {
		return nil, err
	}
	req.Env = envs
	var labels []string
	for _, f := range o.labelFile {
		lines, err := opts.EnvFile(f, func(string) (string, bool) { return "", false })
		if err != nil {
			return nil, fmt.Errorf("--label-file: %w", err)
		}
		labels = append(labels, lines...)
	}
	req.Labels = opts.Labels(append(labels, o.labels...))
	req.User, req.Tty, req.OpenStdin, req.WorkingDir, req.Hostname = o.user, o.tty, o.interactive, o.workdir, o.hostname
	req.StopSignal = o.stopSignal
	if cmd.Flags().Changed("stop-timeout") {
		req.StopTimeout = &o.stopTimeout
	}
	haveHealth := o.healthCmd != "" || o.healthInterval != 0 || o.healthTimeout != 0 || o.healthStartPeriod != 0 ||
		o.healthRetries != 0
	switch {
	case o.noHealthcheck && haveHealth:
		return nil, errors.New("--no-healthcheck conflicts with --health-* options")
	case o.noHealthcheck:
		req.Healthcheck = &healthConfig{Test: []string{"NONE"}}
	case haveHealth:
		for _, d := range []struct {
			v    time.Duration
			name string
		}{{o.healthInterval, "interval"}, {o.healthTimeout, "timeout"}} {
			if d.v < 0 {
				return nil, fmt.Errorf("--health-%s cannot be negative", d.name)
			}
		}
		if o.healthRetries < 0 {
			return nil, errors.New("--health-retries cannot be negative")
		}
		if o.healthStartPeriod < 0 {
			return nil, errors.New("--health-start-period cannot be negative")
		}
		hc := &healthConfig{Interval: o.healthInterval, Timeout: o.healthTimeout, StartPeriod: o.healthStartPeriod,
			Retries: o.healthRetries}
		if o.healthCmd != "" {
			hc.Test = []string{"CMD-SHELL", o.healthCmd}
		}
		req.Healthcheck = hc
	}
	h := &req.HostConfig
	h.AutoRemove, h.Privileged, h.PublishAllPorts, h.ReadonlyRootfs = o.rm, o.privileged, o.publishAll, o.readOnly
	h.VolumesFrom, h.DNS, h.DNSSearch, h.DNSOptions = o.volumesFrom, o.dns, o.dnsSearch, o.dnsOption
	h.ExtraHosts, h.GroupAdd, h.Links, h.SecurityOpt = o.addHost, o.groupAdd, o.links, o.securityOpt
	h.OomScoreAdj, h.CPUShares, h.ContainerIDFile = o.oomScoreAdj, int64(o.cpuShares), o.cidfile
	h.CapAdd, h.CapDrop = capabilities(o.capAdd), capabilities(o.capDrop)
	if len(o.sysctls) > 0 {
		h.Sysctls = opts.Labels(o.sysctls)
	}
	h.Memory, h.MemorySwap, h.ShmSize, h.NanoCPUs = o.memory, o.memorySwap, o.shmSize, o.cpus
	swappiness := int64(-1)
	h.MemorySwappiness = &swappiness
	pids := int64(o.pidsLimit)
	h.PidsLimit = &pids
	for _, u := range o.ulimits {
		ul, err := parseUlimit(u)
		if err != nil {
			return nil, fmt.Errorf("invalid argument %q for \"--ulimit\" flag: %w", u, err)
		}
		h.Ulimits = append(h.Ulimits, ul)
	}
	if h.RestartPolicy, err = parseRestart(o.restart); err != nil {
		return nil, err
	}
	if o.rm && h.RestartPolicy.Name != "no" && h.RestartPolicy.Name != "" {
		// docker's RestartPolicy.IsNone: "" or "no".
		return nil, errors.New("conflicting options: cannot specify both --restart and --rm")
	}
	if cmd.Flags().Changed("init") {
		h.Init = &o.init
	}
	if req.OpenStdin && req.AttachStdin {
		req.StdinOnce = true
	}
	h.NetworkMode = "default"
	if len(o.networks) > 0 {
		h.NetworkMode = o.networks[0]
	}
	req.NetworkingConfig.EndpointsConfig = map[string]*endpointSettings{}
	targets := o.networks
	if len(targets) == 0 {
		targets = []string{"default"}
	}
	userDefined, other := false, false
	for i, n := range targets {
		if userDefinedNetwork(n) {
			userDefined = true
		} else {
			other = true
		}
		ep := &endpointSettings{}
		if i == 0 && len(o.aliases) > 0 {
			ep.Aliases = o.aliases
		}
		if strings.TrimSpace(n) == "" {
			return nil, errors.New("no name set for network")
		}
		if !userDefinedNetwork(n) && len(ep.Aliases) > 0 {
			return nil, errors.New("network-scoped aliases are only supported for user-defined networks")
		}
		if _, dup := req.NetworkingConfig.EndpointsConfig[n]; dup {
			return nil, fmt.Errorf("network %q is specified multiple times", n)
		}
		if i == 0 && len(o.networks) == 1 && len(ep.Aliases) == 0 {
			continue
		}
		req.NetworkingConfig.EndpointsConfig[n] = ep
	}
	if userDefined && other {
		return nil, errors.New("conflicting options: cannot attach both user-defined and non-user-defined network-modes")
	}
	return req, nil
}

// userDefinedNetwork is a network other than default, bridge, host,
// none and container:<id>.
func userDefinedNetwork(n string) bool {
	switch {
	case n == "default", n == "bridge", n == "host", n == "none", strings.HasPrefix(n, "container:"):
		return false
	}
	return true
}

// capabilities are the moby client's: CAP_ prefixed, upper case, sorted,
// once each (ALL as is).
func capabilities(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, c := range in {
		c = strings.ToUpper(c)
		if c != "ALL" && !strings.HasPrefix(c, "CAP_") {
			c = "CAP_" + c
		}
		out = append(out, c)
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// containerEnv is docker's environment for a new container: the
// --env-file entries, then -e (a bare name takes this environment's
// value; one name once, its last value), then config.json's proxies for
// the engine's host that -e did not set.
func (c *CLI) containerEnv(o *containerOptions) ([]string, error) {
	values := map[string]*string{}
	var order []string
	for _, e := range o.env {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			v, ok = os.LookupEnv(k)
		}
		if _, seen := values[k]; !seen {
			order = append(order, k)
		}
		if ok {
			values[k] = &v
		} else {
			values[k] = nil
		}
	}
	for _, p := range c.proxies() {
		for _, k := range []string{p[0], strings.ToLower(p[0])} {
			if _, set := values[k]; !set {
				v := p[1]
				values[k] = &v
				order = append(order, k)
			}
		}
	}
	var envs []string
	for _, f := range o.envFile {
		lines, err := opts.EnvFile(f, os.LookupEnv)
		if err != nil {
			return nil, fmt.Errorf("--env-file: %w", err)
		}
		envs = append(envs, lines...)
	}
	for _, k := range order {
		if v := values[k]; v != nil {
			envs = append(envs, k+"="+*v)
		} else {
			envs = append(envs, k)
		}
	}
	return envs, nil
}

// proxies are config.json's proxy settings for the engine's host (else
// its default ones), as NAME, value pairs.
func (c *CLI) proxies() [][2]string {
	cfg, err := c.Config()
	if err != nil {
		return nil
	}
	var all map[string]struct {
		HTTPProxy  string `json:"httpProxy"`
		HTTPSProxy string `json:"httpsProxy"`
		NoProxy    string `json:"noProxy"`
		FTPProxy   string `json:"ftpProxy"`
		AllProxy   string `json:"allProxy"`
	}
	if !cfg.Decode("proxies", &all) {
		return nil
	}
	host := ""
	if c.client != nil {
		host = c.client.Host()
	}
	p, ok := all[host]
	if !ok {
		p = all["default"]
	}
	var out [][2]string
	for _, kv := range [][2]string{{"HTTP_PROXY", p.HTTPProxy}, {"HTTPS_PROXY", p.HTTPSProxy}, {"NO_PROXY", p.NoProxy},
		{"FTP_PROXY", p.FTPProxy}, {"ALL_PROXY", p.AllProxy}} {
		if kv[1] != "" {
			out = append(out, kv)
		}
	}
	return out
}

func parseUlimit(s string) (ulimit, error) {
	name, values, ok := strings.Cut(s, "=")
	if !ok {
		return ulimit{}, fmt.Errorf("invalid ulimit argument: %s", s)
	}
	soft, hard, hasHard := strings.Cut(values, ":")
	sv, err := strconv.ParseInt(soft, 10, 64)
	if err != nil {
		return ulimit{}, fmt.Errorf("invalid ulimit soft value: %s", soft)
	}
	hv := sv
	if hasHard {
		if hv, err = strconv.ParseInt(hard, 10, 64); err != nil {
			return ulimit{}, fmt.Errorf("invalid ulimit hard value: %s", hard)
		}
	}
	return ulimit{Name: name, Soft: sv, Hard: hv}, nil
}

func parseRestart(s string) (restartPolicy, error) {
	if s == "" {
		return restartPolicy{}, nil
	}
	name, count, ok := strings.Cut(s, ":")
	if ok && name == "" {
		return restartPolicy{}, errors.New("invalid restart policy format: no policy provided before colon")
	}
	p := restartPolicy{Name: name}
	if count != "" {
		n, err := strconv.Atoi(count)
		if err != nil {
			return restartPolicy{}, errors.New("invalid restart policy format: maximum retry count must be an integer")
		}
		p.MaximumRetryCount = n
	}
	return p, nil
}

// createContainer creates the container, pulling the image first when it
// is missing (or with --pull always); the pull's progress goes to stderr.
func (c *CLI) createContainer(ctx context.Context, client *engine.Client, o *containerOptions,
	req *createRequest) (string, error) {
	var named reference.Named
	if ref, err := reference.ParseAnyReference(req.Image); err != nil {
		return "", err
	} else if n, ok := ref.(reference.Named); ok {
		named = reference.TagNameOnly(n)
	}
	if o.cidfile != "" {
		if _, err := os.Stat(o.cidfile); err == nil {
			return "", fmt.Errorf("container ID file found, make sure the other container isn't running or delete %s", o.cidfile)
		}
	}
	if o.pull == "always" {
		if err := c.pullForCreate(ctx, client, req.Image, o); err != nil {
			return "", err
		}
	}
	rows, cols := stream.Size(c.streams.Out)
	req.HostConfig.ConsoleSize = [2]uint{uint(rows), uint(cols)}
	q := url.Values{}
	if o.platform != "" {
		q.Set("platform", o.platform)
	}
	if o.name != "" {
		q.Set("name", o.name)
	}
	var resp struct {
		ID       string `json:"Id"`
		Warnings []string
	}
	err := client.JSON(ctx, "POST", "/containers/create", q, req, &resp)
	if err != nil && isNotFound(err) && named != nil && o.pull == "missing" {
		if !o.quiet {
			fmt.Fprintf(c.streams.Err, "Unable to find image '%s' locally\n", reference.FamiliarString(named))
		}
		if err := c.pullForCreate(ctx, client, req.Image, o); err != nil {
			return "", err
		}
		err = client.JSON(ctx, "POST", "/containers/create", q, req, &resp)
	}
	if err != nil {
		return "", err
	}
	for _, w := range resp.Warnings {
		fmt.Fprintln(c.streams.Err, "WARNING:", w)
	}
	if o.cidfile != "" {
		if err := os.WriteFile(o.cidfile, []byte(resp.ID), 0o644); err != nil {
			return "", fmt.Errorf("failed to write the container ID to the file: %w", err)
		}
	}
	return resp.ID, nil
}

func (c *CLI) pullForCreate(ctx context.Context, client *engine.Client, image string, o *containerOptions) error {
	var out io.Writer = c.streams.Err
	if o.quiet {
		out = io.Discard
	}
	return c.pullImage(ctx, client, image, o.platform, out)
}

func (c *CLI) createCommand(name string) *cobra.Command {
	o := &containerOptions{}
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] IMAGE [COMMAND] [ARG...]",
		Short: "Create a new container",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validatePull(o.pull); err != nil {
				return withHelp(err, "create")
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			req, err := c.parseContainer(cmd, o, args)
			if err != nil {
				return withHelp(err, "create")
			}
			id, err := c.createContainer(ctx, client, o, req)
			if err != nil {
				return err
			}
			fmt.Fprintln(c.streams.Out, id)
			return nil
		},
	}
	addContainerFlags(cmd.Flags(), o, false)
	return cmd
}

// validatePull is docker's check of --pull.
func validatePull(v string) error {
	switch v {
	case "always", "missing", "never", "":
		return nil
	}
	return fmt.Errorf("invalid pull option: '%s': must be one of \"always\", \"missing\" or \"never\"", v)
}

// withHelp is docker's exit 125 with the command's help hint.
func withHelp(err error, command string) error {
	var se *StatusError
	if errors.As(err, &se) {
		return err
	}
	msg := err.Error()
	var ue *engine.UnsupportedError
	if errors.As(err, &ue) {
		msg = ue.What + " is not supported yet; Micropod's docker serves: " + strings.Join(servedNames(), ", ") +
			" (" + DocsURL + ")"
	}
	return &StatusError{Status: fmt.Sprintf("docker: %s\n\nRun 'docker %s --help' for more information", msg, command),
		Code: exitUsage}
}

// runStatusError is docker's error for a run that failed before its
// container ran: 127 when the command was not found, 126 when it could not
// be executed, 125 otherwise, with docker's prefix and hint.
func runStatusError(err error) error {
	var se *StatusError
	if errors.As(err, &se) {
		return err
	}
	msg := err.Error()
	code := exitUsage
	switch {
	case strings.Contains(msg, "executable file not found") || strings.Contains(msg, "no such file or directory") ||
		strings.Contains(msg, "system cannot find the file specified"):
		code = 127
	case strings.Contains(msg, syscall.EACCES.Error()) || strings.Contains(msg, syscall.EISDIR.Error()):
		code = 126
	}
	return &StatusError{Status: "docker: " + msg + "\n\nRun 'docker run --help' for more information", Code: code}
}

func (c *CLI) runCommand(name string) *cobra.Command {
	o := &containerOptions{}
	cmd := &cobra.Command{
		Use:   name + " " + strings.TrimPrefix(runUsage, "run "),
		Short: "Create and run a new container from an image",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validatePull(o.pull); err != nil {
				return withHelp(err, "run")
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			req, err := c.parseContainer(cmd, o, args)
			if err != nil {
				return withHelp(err, "run")
			}
			return c.runContainer(context.WithoutCancel(ctx), client, o, req)
		},
	}
	addContainerFlags(cmd.Flags(), o, true)
	return cmd
}

func (c *CLI) runContainer(ctx context.Context, client *engine.Client, o *containerOptions, req *createRequest) error {
	if !o.detach {
		if req.AttachStdin && req.Tty && !stream.IsTerminal(c.streams.In) {
			return errors.New("cannot attach stdin to a TTY-enabled container because stdin is not a terminal")
		}
	} else {
		if len(o.attach) > 0 {
			return errors.New("conflicting options: cannot specify both --attach and --detach")
		}
		req.AttachStdin, req.AttachStdout, req.AttachStderr, req.StdinOnce = false, false, false, false
	}
	id, err := c.createContainer(ctx, client, o, req)
	if err != nil {
		return runStatusError(err)
	}
	if o.sigProxy && !o.detach {
		stop := c.forwardSignals(ctx, client, id)
		defer stop()
	}
	attach := req.AttachStdin || req.AttachStdout || req.AttachStderr
	if !attach {
		// docker prints a detached container's ID before starting it.
		fmt.Fprintln(c.streams.Out, id)
	}
	var attached *hijacked
	if attach {
		q := url.Values{}
		q.Set("stream", "1")
		if req.AttachStdin {
			q.Set("stdin", "1")
		}
		if req.AttachStdout {
			q.Set("stdout", "1")
		}
		if req.AttachStderr {
			q.Set("stderr", "1")
		}
		conn, br, err := client.Hijack(ctx, "POST", "/containers/"+id+"/attach", q, nil)
		if err != nil {
			return err
		}
		attached = c.stream(conn, br, req.AttachStdin, req.AttachStdout, req.AttachStderr, req.Tty)
		defer conn.Close()
	}
	condition := "next-exit"
	if o.rm {
		condition = "removed"
	}
	status := c.waitStatus(ctx, client, id, condition)
	if err := client.JSON(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil); err != nil {
		if attached != nil {
			attached.conn.Close()
			<-attached.done
		}
		if o.rm {
			<-status
		}
		return runStatusError(err)
	}
	if !attach {
		return nil
	}
	if req.Tty && stream.IsTerminal(c.streams.Out) {
		c.monitorTTY(ctx, client, "/containers/"+id+"/resize")
	}
	select {
	case err := <-attached.done:
		if err != nil {
			return err
		}
		if code := <-status; code != 0 {
			return &StatusError{Code: code}
		}
	case code := <-status:
		<-attached.done
		if code != 0 {
			return &StatusError{Code: code}
		}
	}
	return nil
}

// waitStatus waits for the container's exit (or removal) and sends its
// exit code; 125 when the wait itself failed.
func (c *CLI) waitStatus(ctx context.Context, client *engine.Client, id, condition string) <-chan int {
	out := make(chan int, 1)
	q := url.Values{}
	q.Set("condition", condition)
	resp, err := client.Request(ctx, "POST", "/containers/"+id+"/wait", q, nil, nil)
	if err != nil {
		fmt.Fprintln(c.streams.Err, "error waiting for container:", err)
		out <- 125
		return out
	}
	go func() {
		defer resp.Body.Close()
		var res struct {
			StatusCode int
			Error      *struct{ Message string }
		}
		if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
			out <- 125
			return
		}
		if res.Error != nil && res.Error.Message != "" {
			fmt.Fprintln(c.streams.Err, "Error waiting for container:", res.Error.Message)
			out <- 125
			return
		}
		out <- res.StatusCode
	}()
	return out
}

// hijacked is an attached stream being copied.
type hijacked struct {
	conn net.Conn
	done chan error
}

// stream copies a hijacked connection: stdin in (closing the write side
// at its end), the output demultiplexed (or raw for a TTY) out.
func (c *CLI) stream(conn net.Conn, br io.Reader, stdin, stdout, stderr, tty bool) *hijacked {
	h := &hijacked{conn: conn, done: make(chan error, 1)}
	var restore func()
	if stdin && tty {
		restore, _ = stream.Raw(c.streams.In)
	}
	var outW, errW io.Writer = io.Discard, io.Discard
	if stdout {
		outW = c.streams.Out
	}
	if stderr {
		errW = c.streams.Err
		if tty {
			errW = c.streams.Out
		}
	}
	outputDone := make(chan error, 1)
	go func() {
		var err error
		if tty {
			_, err = io.Copy(outW, br)
		} else {
			err = stream.Demux(outW, errW, br)
		}
		outputDone <- err
	}()
	inputDone := make(chan struct{})
	if stdin {
		go func() {
			_, _ = io.Copy(conn, c.streams.In)
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
			close(inputDone)
		}()
	}
	go func() {
		err := <-outputDone
		if restore != nil {
			restore()
		}
		h.done <- err
	}()
	return h
}

// signalNames are the signals' names the engine knows (docker's map for
// this platform; the engine reads names, whose numbers differ on Linux).
var signalNames = map[syscall.Signal]string{
	syscall.SIGABRT: "ABRT", syscall.SIGALRM: "ALRM", syscall.SIGBUS: "BUS", syscall.SIGCONT: "CONT",
	syscall.SIGFPE: "FPE", syscall.SIGHUP: "HUP", syscall.SIGILL: "ILL", syscall.SIGINT: "INT", syscall.SIGIO: "IO",
	syscall.SIGKILL: "KILL", syscall.SIGPROF: "PROF", syscall.SIGQUIT: "QUIT", syscall.SIGSEGV: "SEGV",
	syscall.SIGSTOP: "STOP", syscall.SIGSYS: "SYS", syscall.SIGTERM: "TERM", syscall.SIGTRAP: "TRAP",
	syscall.SIGTSTP: "TSTP", syscall.SIGTTIN: "TTIN", syscall.SIGTTOU: "TTOU", syscall.SIGUSR1: "USR1",
	syscall.SIGUSR2: "USR2", syscall.SIGVTALRM: "VTALRM", syscall.SIGWINCH: "WINCH", syscall.SIGXCPU: "XCPU",
	syscall.SIGXFSZ: "XFSZ",
}

// forwardSignals sends every signal this process receives to the
// container by name, as docker's --sig-proxy does (not SIGCHLD, SIGPIPE
// or the Go runtime's SIGURG).
func (c *CLI) forwardSignals(ctx context.Context, client *engine.Client, id string) func() {
	ch := make(chan os.Signal, 128)
	signal.Notify(ch)
	var once sync.Once
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case s := <-ch:
				sig, ok := s.(syscall.Signal)
				if !ok || sig == syscall.SIGCHLD || sig == syscall.SIGPIPE || sig == syscall.SIGURG {
					continue
				}
				name, ok := signalNames[sig]
				if !ok {
					continue
				}
				q := url.Values{}
				q.Set("signal", name)
				_ = client.JSON(ctx, "POST", "/containers/"+id+"/kill", q, nil, nil)
			}
		}
	}()
	return func() {
		once.Do(func() {
			signal.Stop(ch)
			close(stop)
		})
	}
}

// monitorTTY keeps the remote terminal the size of this one.
func (c *CLI) monitorTTY(ctx context.Context, client *engine.Client, resizePath string) {
	resize := func() {
		rows, cols := stream.Size(c.streams.Out)
		if rows == 0 && cols == 0 {
			return
		}
		q := url.Values{}
		q.Set("h", strconv.Itoa(rows))
		q.Set("w", strconv.Itoa(cols))
		_ = client.JSON(ctx, "POST", resizePath, q, nil, nil)
	}
	resize()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	go func() {
		for range ch {
			resize()
		}
	}()
}

func (c *CLI) startCommand(name string) *cobra.Command {
	var attach, interactive bool
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] CONTAINER [CONTAINER...]",
		Short: "Start one or more stopped containers",
		Args:  requireArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if attach || interactive {
				return &engine.UnsupportedError{What: "`docker start --attach/--interactive`"}
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var failed []string
			for _, ctr := range args {
				if err := client.JSON(ctx, "POST", "/containers/"+ctr+"/start", nil, nil, nil); err != nil {
					fmt.Fprintln(c.streams.Err, err)
					failed = append(failed, ctr)
					continue
				}
				fmt.Fprintln(c.streams.Out, ctr)
			}
			if len(failed) > 0 {
				return errors.New("failed to start containers: " + strings.Join(failed, ", "))
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&attach, "attach", "a", false, "Attach STDOUT/STDERR and forward signals")
	cmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "Attach container's STDIN")
	return cmd
}

func (c *CLI) execCommand(name string) *cobra.Command {
	var detach, interactive, tty, privileged bool
	var env, envFile []string
	var workdir, user string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] CONTAINER COMMAND [ARG...]",
		Short: "Execute a command in a running container",
		Args:  requireArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			ctx = context.WithoutCancel(ctx)
			getenv := func(k string) (string, bool) { return os.LookupEnv(k) }
			var envs []string
			for _, f := range envFile {
				lines, err := opts.EnvFile(f, getenv)
				if err != nil {
					return err
				}
				envs = append(envs, lines...)
			}
			for _, e := range env {
				if !strings.Contains(e, "=") {
					if v, ok := getenv(e); ok {
						e += "=" + v
					}
				}
				envs = append(envs, e)
			}
			if err := client.JSON(ctx, "GET", "/containers/"+args[0]+"/json", nil, nil, nil); err != nil {
				return err
			}
			attachStdin := !detach && interactive
			if !detach && attachStdin && tty && !stream.IsTerminal(c.streams.In) {
				return errors.New("cannot attach stdin to a TTY-enabled container because stdin is not a terminal")
			}
			var console *[2]uint
			if tty {
				if rows, cols := stream.Size(c.streams.Out); rows != 0 || cols != 0 {
					console = &[2]uint{uint(rows), uint(cols)}
				}
			}
			create := map[string]any{
				"User": user, "Privileged": privileged, "Tty": tty, "AttachStdin": attachStdin,
				"AttachStderr": !detach, "AttachStdout": !detach, "Env": envs, "WorkingDir": workdir, "Cmd": args[1:],
			}
			if console != nil {
				create["ConsoleSize"] = console
			}
			var created struct {
				ID string `json:"Id"`
			}
			if err := client.JSON(ctx, "POST", "/containers/"+args[0]+"/exec", nil, create, &created); err != nil {
				return err
			}
			if created.ID == "" {
				return errors.New("exec ID empty")
			}
			start := map[string]any{"Detach": detach, "Tty": tty}
			if console != nil {
				start["ConsoleSize"] = console
			}
			if detach {
				return client.JSON(ctx, "POST", "/exec/"+created.ID+"/start", nil, start, nil)
			}
			conn, br, err := client.Hijack(ctx, "POST", "/exec/"+created.ID+"/start", nil, start)
			if err != nil {
				return err
			}
			defer conn.Close()
			h := c.stream(conn, br, attachStdin, true, true, tty)
			if tty && stream.IsTerminal(c.streams.In) {
				c.monitorTTY(ctx, client, "/exec/"+created.ID+"/resize")
			}
			if err := <-h.done; err != nil {
				return err
			}
			var inspect struct{ ExitCode int }
			if err := client.GetJSON(ctx, "/exec/"+created.ID+"/json", nil, &inspect); err != nil {
				return err
			}
			if inspect.ExitCode != 0 {
				return &StatusError{Code: inspect.ExitCode}
			}
			return nil
		},
	}
	fl := cmd.Flags()
	fl.SetInterspersed(false)
	fl.BoolVarP(&detach, "detach", "d", false, "Detached mode: run command in the background")
	fl.StringArrayVarP(&env, "env", "e", nil, "Set environment variables")
	fl.StringArrayVar(&envFile, "env-file", nil, "Read in a file of environment variables")
	fl.BoolVarP(&interactive, "interactive", "i", false, "Keep STDIN open even if not attached")
	fl.BoolVar(&privileged, "privileged", false, "Give extended privileges to the command")
	fl.BoolVarP(&tty, "tty", "t", false, "Allocate a pseudo-TTY")
	fl.StringVarP(&user, "user", "u", "", "Username or UID (format: \"<name|uid>[:<group|gid>]\")")
	fl.StringVarP(&workdir, "workdir", "w", "", "Working directory inside the container")
	fl.String("detach-keys", "", "Override the key sequence for detaching a container")
	return cmd
}

func (c *CLI) logsCommand(name string) *cobra.Command {
	var follow, timestamps, details bool
	var since, until, tail string
	cmd := &cobra.Command{
		Use:   name + " [OPTIONS] CONTAINER",
		Short: "Fetch the logs of a container",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			var inspect struct {
				ID     string `json:"Id"`
				Config struct{ Tty bool }
			}
			if err := client.GetJSON(ctx, "/containers/"+args[0]+"/json", nil, &inspect); err != nil {
				return err
			}
			q := url.Values{}
			q.Set("stdout", "1")
			q.Set("stderr", "1")
			now := time.Now()
			if since != "" {
				ts, err := timestamp(since, now)
				if err != nil {
					return err
				}
				q.Set("since", ts)
			}
			if until != "" {
				ts, err := timestamp(until, now)
				if err != nil {
					return err
				}
				q.Set("until", ts)
			}
			if timestamps {
				q.Set("timestamps", "1")
			}
			if details {
				q.Set("details", "1")
			}
			if follow {
				q.Set("follow", "1")
			}
			if tail != "" && tail != "all" {
				q.Set("tail", tail)
			}
			resp, err := client.Request(ctx, "GET", "/containers/"+inspect.ID+"/logs", q, nil, nil)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if inspect.Config.Tty {
				_, err = io.Copy(c.streams.Out, resp.Body)
				return err
			}
			return stream.Demux(c.streams.Out, c.streams.Err, resp.Body)
		},
	}
	fl := cmd.Flags()
	fl.BoolVar(&details, "details", false, "Show extra details provided to logs")
	fl.BoolVarP(&follow, "follow", "f", false, "Follow log output")
	fl.StringVar(&since, "since", "", "Show logs since timestamp (e.g. \"2013-01-02T13:23:37Z\") or relative (e.g. \"42m\" for 42 minutes)")
	fl.StringVarP(&tail, "tail", "n", "all", "Number of lines to show from the end of the logs")
	fl.BoolVarP(&timestamps, "timestamps", "t", false, "Show timestamps")
	fl.StringVar(&until, "until", "", "Show logs before a timestamp (e.g. \"2013-01-02T13:23:37Z\") or relative (e.g. \"42m\" for 42 minutes)")
	return cmd
}

// timestamp is docker's reading of --since and --until: a duration back
// from now, an RFC 3339 date or time (local when it names no zone), or a
// Unix timestamp passed through.
func timestamp(value string, ref time.Time) (string, error) {
	if d, err := time.ParseDuration(value); value != "0" && err == nil {
		return strconv.FormatInt(ref.Add(-d).Unix(), 10), nil
	}
	var layout string
	local := !strings.ContainsAny(value, "zZ+") && strings.Count(value, "-") != 3
	switch {
	case strings.Contains(value, "."):
		layout = time.RFC3339Nano
		if local {
			layout = "2006-01-02T15:04:05.999999999"
		}
	case strings.Contains(value, "T"):
		colons := strings.Count(value, ":")
		if !local && !strings.ContainsAny(value, "zZ") && colons > 0 {
			colons--
		}
		layouts := []string{"2006-01-02T15Z07:00", "2006-01-02T15:04Z07:00", time.RFC3339}
		if local {
			layouts = []string{"2006-01-02T15", "2006-01-02T15:04", "2006-01-02T15:04:05"}
		}
		layout = layouts[min(colons, 2)]
	case local:
		layout = "2006-01-02"
	default:
		layout = "2006-01-02Z07:00"
	}
	var t time.Time
	var err error
	if local {
		t, err = time.ParseInLocation(layout, value, time.FixedZone(ref.Zone()))
	} else {
		t, err = time.Parse(layout, value)
	}
	if err != nil {
		if strings.Contains(value, "-") {
			return "", err
		}
		sec, frac, _ := strings.Cut(value, ".")
		if _, err := strconv.ParseInt(sec, 10, 64); err != nil {
			return "", fmt.Errorf("failed to parse value as time or duration: %q", value)
		}
		if frac != "" {
			if _, err := strconv.ParseInt(frac, 10, 64); err != nil {
				return "", fmt.Errorf("failed to parse value as time or duration: %q", value)
			}
		}
		return value, nil
	}
	return fmt.Sprintf("%d.%09d", t.Unix(), int64(t.Nanosecond())), nil
}

// absPath is a path made absolute against the working directory.
func absPath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}
