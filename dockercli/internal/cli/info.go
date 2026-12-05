package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"sort"
	"strings"

	"github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/buildinfo"
	"github.com/castlemilk/micropod/dockercli/internal/format"
)

func runtimeOS() string   { return runtime.GOOS }
func runtimeArch() string { return runtime.GOARCH }

type pluginsInfo struct {
	Volume        []string
	Network       []string
	Authorization []string
	Log           []string
}

type commitInfo struct{ ID string }

type swarmInfo struct {
	NodeID           string
	NodeAddr         string
	LocalNodeState   string
	ControlAvailable bool
	Error            string
	RemoteManagers   []json.RawMessage
	Nodes            int             `json:",omitempty"`
	Managers         int             `json:",omitempty"`
	Cluster          json.RawMessage `json:",omitempty"`
}

type indexInfo struct {
	Name     string
	Mirrors  []string
	Secure   bool
	Official bool
}

type registryConfig struct {
	InsecureRegistryCIDRs []string
	IndexConfigs          map[string]*indexInfo
	Mirrors               []string
}

type addressPool struct {
	Base string
	Size int
}

// systemInfo is GET /info as docker 29 keeps it, plus the fields only a
// Micropod engine sends.
type systemInfo struct {
	ID                  string
	Containers          int
	ContainersRunning   int
	ContainersPaused    int
	ContainersStopped   int
	Images              int
	Driver              string
	DriverStatus        [][2]string
	SystemStatus        [][2]string `json:",omitempty"`
	Plugins             pluginsInfo
	MemoryLimit         bool
	SwapLimit           bool
	KernelMemoryTCP     bool `json:",omitempty"`
	CPUCfsPeriod        bool `json:"CpuCfsPeriod"`
	CPUCfsQuota         bool `json:"CpuCfsQuota"`
	CPUShares           bool
	CPUSet              bool
	PidsLimit           bool
	IPv4Forwarding      bool
	Debug               bool
	NFd                 int
	OomKillDisable      bool
	NGoroutines         int
	SystemTime          string
	LoggingDriver       string
	CgroupDriver        string
	CgroupVersion       string `json:",omitempty"`
	NEventsListener     int
	KernelVersion       string
	OperatingSystem     string
	OSVersion           string
	OSType              string
	Architecture        string
	IndexServerAddress  string
	RegistryConfig      *registryConfig
	NCPU                int
	MemTotal            int64
	GenericResources    []json.RawMessage
	DockerRootDir       string
	HTTPProxy           string `json:"HttpProxy"`
	HTTPSProxy          string `json:"HttpsProxy"`
	NoProxy             string
	Name                string
	Labels              []string
	ExperimentalBuild   bool
	ServerVersion       string
	Runtimes            map[string]json.RawMessage
	DefaultRuntime      string
	Swarm               swarmInfo
	LiveRestoreEnabled  bool
	Isolation           string
	InitBinary          string
	ContainerdCommit    commitInfo
	RuncCommit          commitInfo
	InitCommit          commitInfo
	SecurityOptions     []string
	ProductLicense      string        `json:",omitempty"`
	DefaultAddressPools []addressPool `json:",omitempty"`
	CDISpecDirs         []string
	Warnings            []string

	MicropodCapabilities []string        `json:",omitempty"`
	MicropodEmulation    json.RawMessage `json:",omitempty"`
}

type pluginSummary struct {
	Name             string
	ShortDescription string
	Vendor           string
	Version          string
	Path             string
}

type clientInfo struct {
	Debug             bool
	Platform          *platformInfo `json:",omitempty"`
	Version           string        `json:",omitempty"`
	DefaultAPIVersion string        `json:",omitempty"`
	GitCommit         string        `json:",omitempty"`
	GoVersion         string        `json:",omitempty"`
	Os                string        `json:",omitempty"`
	Arch              string        `json:",omitempty"`
	BuildTime         string        `json:",omitempty"`
	Context           string
	Plugins           []pluginSummary
	Warnings          []string
}

type dockerInfo struct {
	*systemInfo
	ClientInfo   *clientInfo `json:",omitempty"`
	ServerErrors []string    `json:",omitempty"`
}

func (c *CLI) infoCommand() *cobra.Command {
	var formatFlag string
	cmd := &cobra.Command{
		Use:   "info [OPTIONS]",
		Short: "Display system-wide information",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.runInfo(cmd.Context(), formatFlag)
		},
	}
	cmd.Flags().StringVarP(&formatFlag, "format", "f", "", "Format output using a custom template:\n'json':             Print in JSON format\n'TEMPLATE':         Print output using the given Go template.")
	return cmd
}

func (c *CLI) runInfo(ctx context.Context, f string) error {
	var tmplText string
	if f != "" {
		tmplText = format.Prepare(f)
		if format.IsJSON(f) {
			tmplText = format.JSONTemplate
		}
		if _, err := format.Parse("", tmplText); err != nil {
			return err
		}
	}
	d, err := c.Decide(ctx)
	if err != nil {
		return err
	}
	info := dockerInfo{ClientInfo: &clientInfo{
		Debug: c.debug, Platform: &platformInfo{Name: buildinfo.PlatformName}, Version: buildinfo.ClientVersion(),
		DefaultAPIVersion: buildinfo.MaxAPIVersion, GitCommit: buildinfo.ShortRevision(),
		GoVersion: buildinfo.GoVersion(), Os: runtimeOS(), Arch: runtimeArch(), BuildTime: buildTime(),
		Context: d.Context, Plugins: []pluginSummary{},
	}}
	var serverErr error
	client, err := c.Client(ctx)
	if err != nil {
		serverErr = err
	} else {
		var si systemInfo
		if serverErr = client.GetJSON(ctx, "/info", nil, &si); serverErr == nil {
			info.systemInfo = &si
		}
	}
	if f != "" {
		var buf bytes.Buffer
		var execErr error
		if info.systemInfo == nil {
			// The template still runs, over an empty server part.
			info.systemInfo = &systemInfo{}
		}
		execErr = format.Execute(&buf, "", tmplText, info)
		_, _ = c.streams.Out.Write(buf.Bytes())
		if serverErr != nil {
			return serverErr
		}
		return execErr
	}
	out := c.streams.Out
	fmt.Fprintln(out, "Client:"+platformSuffix(info.ClientInfo.Platform))
	prettyPrintClientInfo(out, c.streams.Err, *info.ClientInfo)
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Server:")
	if serverErr != nil {
		return serverErr
	}
	var errs []string
	for _, e := range prettyPrintServerInfo(out, c.streams.Err, info.systemInfo) {
		errs = append(errs, e.Error())
	}
	for _, e := range errs {
		fmt.Fprintln(c.streams.Err, "ERROR:", e)
	}
	if len(errs) > 0 {
		return &StatusError{Code: exitFailure}
	}
	return nil
}

func platformSuffix(p *platformInfo) string {
	if p == nil || p.Name == "" {
		return ""
	}
	return " " + p.Name
}

func fprintlnNonEmpty(w io.Writer, label, value string) {
	if value != "" {
		fmt.Fprintln(w, label, value)
	}
}

func prettyPrintClientInfo(out, errOut io.Writer, info clientInfo) {
	fprintlnNonEmpty(out, " Version:   ", info.Version)
	fmt.Fprintln(out, " Context:   ", info.Context)
	fmt.Fprintln(out, " Debug Mode:", info.Debug)
	if len(info.Plugins) > 0 {
		fmt.Fprintln(out, " Plugins:")
		for _, p := range info.Plugins {
			fmt.Fprintf(out, "  %s: %s (%s)\n", p.Name, p.ShortDescription, p.Vendor)
			fprintlnNonEmpty(out, "    Version: ", p.Version)
			fprintlnNonEmpty(out, "    Path:    ", p.Path)
		}
	}
	if len(info.Warnings) > 0 {
		fmt.Fprintln(errOut, strings.Join(info.Warnings, "\n"))
	}
}

type securityOption struct {
	Name    string
	Options [][2]string
}

func decodeSecurityOptions(opts []string) ([]securityOption, error) {
	var out []securityOption
	for _, opt := range opts {
		if !strings.HasPrefix(opt, "name=") {
			out = append(out, securityOption{Name: opt})
			continue
		}
		var so securityOption
		for _, kv := range strings.Split(opt, ",") {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return nil, fmt.Errorf("invalid security option %q", kv)
			}
			if k == "name" {
				so.Name = v
				continue
			}
			so.Options = append(so.Options, [2]string{k, v})
		}
		out = append(out, so)
	}
	return out, nil
}

// prettyPrintServerInfo is docker's `docker info` Server section.
func prettyPrintServerInfo(out, errOut io.Writer, info *systemInfo) []error {
	var errs []error
	fmt.Fprintln(out, " Containers:", info.Containers)
	fmt.Fprintln(out, "  Running:", info.ContainersRunning)
	fmt.Fprintln(out, "  Paused:", info.ContainersPaused)
	fmt.Fprintln(out, "  Stopped:", info.ContainersStopped)
	fmt.Fprintln(out, " Images:", info.Images)
	fprintlnNonEmpty(out, " Server Version:", info.ServerVersion)
	fprintlnNonEmpty(out, " Storage Driver:", info.Driver)
	for _, pair := range info.DriverStatus {
		fmt.Fprintf(out, "  %s: %s\n", pair[0], pair[1])
	}
	for _, pair := range info.SystemStatus {
		fmt.Fprintf(out, " %s: %s\n", pair[0], pair[1])
	}
	fprintlnNonEmpty(out, " Logging Driver:", info.LoggingDriver)
	fprintlnNonEmpty(out, " Cgroup Driver:", info.CgroupDriver)
	fprintlnNonEmpty(out, " Cgroup Version:", info.CgroupVersion)
	fmt.Fprintln(out, " Plugins:")
	fmt.Fprintln(out, "  Volume:", strings.Join(info.Plugins.Volume, " "))
	fmt.Fprintln(out, "  Network:", strings.Join(info.Plugins.Network, " "))
	if len(info.Plugins.Authorization) != 0 {
		fmt.Fprintln(out, "  Authorization:", strings.Join(info.Plugins.Authorization, " "))
	}
	fmt.Fprintln(out, "  Log:", strings.Join(info.Plugins.Log, " "))
	if len(info.CDISpecDirs) > 0 {
		fmt.Fprintln(out, " CDI spec directories:")
		for _, dir := range info.CDISpecDirs {
			fmt.Fprintf(out, "  %s\n", dir)
		}
	}
	fmt.Fprintln(out, " Swarm:", info.Swarm.LocalNodeState)
	if info.Swarm.LocalNodeState != "inactive" && info.Swarm.LocalNodeState != "locked" {
		fmt.Fprintln(out, "  NodeID:", info.Swarm.NodeID)
		if info.Swarm.Error != "" {
			fmt.Fprintln(out, "  Error:", info.Swarm.Error)
		}
		fmt.Fprintln(out, "  Is Manager:", info.Swarm.ControlAvailable)
		fmt.Fprintln(out, "  Node Address:", info.Swarm.NodeAddr)
	}
	if len(info.Runtimes) > 0 {
		names := make([]string, 0, len(info.Runtimes))
		for name := range info.Runtimes {
			names = append(names, name)
		}
		sort.Strings(names)
		fmt.Fprintln(out, " Runtimes:", strings.Join(names, " "))
		fmt.Fprintln(out, " Default Runtime:", info.DefaultRuntime)
	}
	if info.OSType == "linux" {
		fmt.Fprintln(out, " Init Binary:", info.InitBinary)
		for _, ci := range []struct {
			name string
			id   string
		}{{"containerd", info.ContainerdCommit.ID}, {"runc", info.RuncCommit.ID}, {"init", info.InitCommit.ID}} {
			fmt.Fprintf(out, " %s version: %s\n", ci.name, ci.id)
		}
		if len(info.SecurityOptions) != 0 {
			kvs, err := decodeSecurityOptions(info.SecurityOptions)
			if err != nil {
				errs = append(errs, err)
			} else {
				fmt.Fprintln(out, " Security Options:")
				for _, so := range kvs {
					fmt.Fprintln(out, "  "+so.Name)
					for _, o := range so.Options {
						if o[0] == "profile" {
							fmt.Fprintln(out, "   Profile:", o[1])
						}
					}
				}
			}
		}
	}
	if info.OSType == "windows" {
		fmt.Fprintln(out, " Default Isolation:", info.Isolation)
	}
	fprintlnNonEmpty(out, " Kernel Version:", info.KernelVersion)
	fprintlnNonEmpty(out, " Operating System:", info.OperatingSystem)
	fprintlnNonEmpty(out, " OSType:", info.OSType)
	fprintlnNonEmpty(out, " Architecture:", info.Architecture)
	fmt.Fprintln(out, " CPUs:", info.NCPU)
	fmt.Fprintln(out, " Total Memory:", units.BytesSize(float64(info.MemTotal)))
	fprintlnNonEmpty(out, " Name:", info.Name)
	fprintlnNonEmpty(out, " ID:", info.ID)
	fmt.Fprintln(out, " Docker Root Dir:", info.DockerRootDir)
	fmt.Fprintln(out, " Debug Mode:", info.Debug)
	if info.Debug {
		fmt.Fprintln(out, "  File Descriptors:", info.NFd)
		fmt.Fprintln(out, "  Goroutines:", info.NGoroutines)
		fmt.Fprintln(out, "  System Time:", info.SystemTime)
		fmt.Fprintln(out, "  EventsListeners:", info.NEventsListener)
	}
	fprintlnNonEmpty(out, " HTTP Proxy:", info.HTTPProxy)
	fprintlnNonEmpty(out, " HTTPS Proxy:", info.HTTPSProxy)
	fprintlnNonEmpty(out, " No Proxy:", info.NoProxy)
	if len(info.Labels) > 0 {
		fmt.Fprintln(out, " Labels:")
		for _, lbl := range info.Labels {
			fmt.Fprintln(out, "  "+lbl)
		}
	}
	fmt.Fprintln(out, " Experimental:", info.ExperimentalBuild)
	if rc := info.RegistryConfig; rc != nil && (len(rc.InsecureRegistryCIDRs) > 0 || len(rc.IndexConfigs) > 0) {
		fmt.Fprintln(out, " Insecure Registries:")
		names := make([]string, 0, len(rc.IndexConfigs))
		for name := range rc.IndexConfigs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if reg := rc.IndexConfigs[name]; reg != nil && !reg.Secure {
				fmt.Fprintln(out, "  "+reg.Name)
			}
		}
		for _, cidr := range rc.InsecureRegistryCIDRs {
			fmt.Fprintf(out, "  %s\n", cidr)
		}
	}
	if rc := info.RegistryConfig; rc != nil && len(rc.Mirrors) > 0 {
		fmt.Fprintln(out, " Registry Mirrors:")
		for _, m := range rc.Mirrors {
			fmt.Fprintln(out, "  "+m)
		}
	}
	fmt.Fprintln(out, " Live Restore Enabled:", info.LiveRestoreEnabled)
	if info.ProductLicense != "" {
		fmt.Fprintln(out, " Product License:", info.ProductLicense)
	}
	if len(info.DefaultAddressPools) > 0 {
		fmt.Fprintln(out, " Default Address Pools:")
		for _, pool := range info.DefaultAddressPools {
			fmt.Fprintf(out, "   Base: %s, Size: %d\n", pool.Base, pool.Size)
		}
	}
	fmt.Fprintln(out)
	for _, w := range info.Warnings {
		fmt.Fprintln(errOut, w)
	}
	return errs
}
