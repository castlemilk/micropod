package compose

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"

	"github.com/castlemilk/micropod/dockercli/internal/engine"
)

// Engine is what compose asks of the engine: the Engine API client.
type Engine interface {
	JSON(ctx context.Context, method, path string, query url.Values, in, out any) error
	GetJSON(ctx context.Context, path string, query url.Values, out any) error
	Request(ctx context.Context, method, path string, query url.Values, body io.Reader, header http.Header) (*http.Response, error)
}

var _ Engine = (*engine.Client)(nil)

// notFound reports an engine's 404.
func notFound(err error) bool {
	var apiErr *engine.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

// conflict reports an engine's 409.
func conflict(err error) bool {
	var apiErr *engine.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict
}

// labelFilter is a list query's filters argument for labels ("key" or
// "key=value"), as docker compose's client encodes it.
func labelFilter(all bool, labels ...string) url.Values {
	set := map[string]bool{}
	for _, l := range labels {
		set[l] = true
	}
	data, _ := json.Marshal(map[string]map[string]bool{"label": set})
	q := url.Values{"filters": {string(data)}}
	if all {
		q.Set("all", "1")
	}
	return q
}

func projectFilter(project string) string { return ProjectLabel + "=" + project }

// The Engine API's container create body, in the form docker compose's
// client (moby API v1.57 types) sends it: every field, as it marshals them.
type createRequest struct {
	Hostname     string              `json:"Hostname"`
	Domainname   string              `json:"Domainname"`
	User         string              `json:"User"`
	AttachStdin  bool                `json:"AttachStdin"`
	AttachStdout bool                `json:"AttachStdout"`
	AttachStderr bool                `json:"AttachStderr"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	Tty          bool                `json:"Tty"`
	OpenStdin    bool                `json:"OpenStdin"`
	StdinOnce    bool                `json:"StdinOnce"`
	Env          []string            `json:"Env"`
	Cmd          []string            `json:"Cmd"`
	Healthcheck  *healthConfig       `json:"Healthcheck,omitempty"`
	Image        string              `json:"Image"`
	Volumes      map[string]struct{} `json:"Volumes"`
	WorkingDir   string              `json:"WorkingDir"`
	Entrypoint   []string            `json:"Entrypoint"`
	// NetworkDisabled is network_mode: disabled.
	NetworkDisabled  bool              `json:"NetworkDisabled,omitempty"`
	Labels           map[string]string `json:"Labels"`
	StopSignal       string            `json:"StopSignal,omitempty"`
	StopTimeout      *int              `json:"StopTimeout,omitempty"`
	HostConfig       hostConfig        `json:"HostConfig"`
	NetworkingConfig *networkingConfig `json:"NetworkingConfig"`
}

type healthConfig struct {
	Test          []string `json:",omitempty"`
	Interval      int64    `json:",omitempty"`
	Timeout       int64    `json:",omitempty"`
	StartPeriod   int64    `json:",omitempty"`
	StartInterval int64    `json:",omitempty"`
	Retries       int      `json:",omitempty"`
}

type logConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config"`
}

type restartPolicy struct {
	Name              string `json:"Name"`
	MaximumRetryCount int    `json:"MaximumRetryCount"`
}

type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type ulimit struct {
	Name string `json:"Name"`
	Hard int64  `json:"Hard"`
	Soft int64  `json:"Soft"`
}

type mountOption struct {
	Type          string         `json:"Type,omitempty"`
	Source        string         `json:"Source,omitempty"`
	Target        string         `json:"Target,omitempty"`
	ReadOnly      bool           `json:"ReadOnly,omitempty"`
	Consistency   string         `json:"Consistency,omitempty"`
	BindOptions   map[string]any `json:"BindOptions,omitempty"`
	VolumeOptions map[string]any `json:"VolumeOptions,omitempty"`
	TmpfsOptions  map[string]any `json:"TmpfsOptions,omitempty"`
}

type hostConfig struct {
	Binds           []string                 `json:"Binds"`
	ContainerIDFile string                   `json:"ContainerIDFile"`
	LogConfig       logConfig                `json:"LogConfig"`
	NetworkMode     string                   `json:"NetworkMode"`
	PortBindings    map[string][]portBinding `json:"PortBindings"`
	RestartPolicy   restartPolicy            `json:"RestartPolicy"`
	AutoRemove      bool                     `json:"AutoRemove"`
	VolumeDriver    string                   `json:"VolumeDriver"`
	VolumesFrom     []string                 `json:"VolumesFrom"`
	ConsoleSize     [2]uint                  `json:"ConsoleSize"`
	Annotations     map[string]string        `json:"Annotations,omitempty"`
	CapAdd          []string                 `json:"CapAdd"`
	CapDrop         []string                 `json:"CapDrop"`
	CgroupnsMode    string                   `json:"CgroupnsMode"`
	DNS             []string                 `json:"Dns"`
	DNSOptions      []string                 `json:"DnsOptions"`
	DNSSearch       []string                 `json:"DnsSearch"`
	ExtraHosts      []string                 `json:"ExtraHosts"`
	GroupAdd        []string                 `json:"GroupAdd"`
	IpcMode         string                   `json:"IpcMode"`
	Cgroup          string                   `json:"Cgroup"`
	Links           []string                 `json:"Links"`
	OomScoreAdj     int                      `json:"OomScoreAdj"`
	PidMode         string                   `json:"PidMode"`
	Privileged      bool                     `json:"Privileged"`
	PublishAllPorts bool                     `json:"PublishAllPorts"`
	ReadonlyRootfs  bool                     `json:"ReadonlyRootfs"`
	SecurityOpt     []string                 `json:"SecurityOpt"`
	StorageOpt      map[string]string        `json:"StorageOpt,omitempty"`
	Tmpfs           map[string]string        `json:"Tmpfs,omitempty"`
	UTSMode         string                   `json:"UTSMode"`
	UsernsMode      string                   `json:"UsernsMode"`
	ShmSize         int64                    `json:"ShmSize"`
	Sysctls         map[string]string        `json:"Sysctls,omitempty"`
	Runtime         string                   `json:"Runtime,omitempty"`
	Isolation       string                   `json:"Isolation"`

	CPUShares            int64            `json:"CpuShares"`
	Memory               int64            `json:"Memory"`
	NanoCPUs             int64            `json:"NanoCpus"`
	CgroupParent         string           `json:"CgroupParent"`
	BlkioWeight          uint16           `json:"BlkioWeight"`
	BlkioWeightDevice    []map[string]any `json:"BlkioWeightDevice"`
	BlkioDeviceReadBps   []map[string]any `json:"BlkioDeviceReadBps"`
	BlkioDeviceWriteBps  []map[string]any `json:"BlkioDeviceWriteBps"`
	BlkioDeviceReadIOps  []map[string]any `json:"BlkioDeviceReadIOps"`
	BlkioDeviceWriteIOps []map[string]any `json:"BlkioDeviceWriteIOps"`
	CPUPeriod            int64            `json:"CpuPeriod"`
	CPUQuota             int64            `json:"CpuQuota"`
	CPURealtimePeriod    int64            `json:"CpuRealtimePeriod"`
	CPURealtimeRuntime   int64            `json:"CpuRealtimeRuntime"`
	CpusetCpus           string           `json:"CpusetCpus"`
	CpusetMems           string           `json:"CpusetMems"`
	Devices              []map[string]any `json:"Devices"`
	DeviceCgroupRules    []string         `json:"DeviceCgroupRules"`
	DeviceRequests       []map[string]any `json:"DeviceRequests"`
	MemoryReservation    int64            `json:"MemoryReservation"`
	MemorySwap           int64            `json:"MemorySwap"`
	MemorySwappiness     *int64           `json:"MemorySwappiness"`
	OomKillDisable       *bool            `json:"OomKillDisable"`
	PidsLimit            *int64           `json:"PidsLimit"`
	Ulimits              []*ulimit        `json:"Ulimits"`
	CPUCount             int64            `json:"CpuCount"`
	CPUPercent           int64            `json:"CpuPercent"`
	IOMaximumIOps        uint64           `json:"IOMaximumIOps"`
	IOMaximumBandwidth   uint64           `json:"IOMaximumBandwidth"`

	Mounts        []mountOption `json:"Mounts,omitempty"`
	MaskedPaths   []string      `json:"MaskedPaths"`
	ReadonlyPaths []string      `json:"ReadonlyPaths"`
	Init          *bool         `json:"Init,omitempty"`
}

type endpointIPAM struct {
	IPv4Address  string   `json:"IPv4Address,omitempty"`
	IPv6Address  string   `json:"IPv6Address,omitempty"`
	LinkLocalIPs []string `json:"LinkLocalIPs,omitempty"`
}

// endpointSettings is moby's EndpointSettings as its client marshals it:
// the zero addresses as "".
type endpointSettings struct {
	IPAMConfig          *endpointIPAM     `json:"IPAMConfig"`
	Links               []string          `json:"Links"`
	Aliases             []string          `json:"Aliases"`
	DriverOpts          map[string]string `json:"DriverOpts"`
	GwPriority          int               `json:"GwPriority"`
	NetworkID           string            `json:"NetworkID"`
	EndpointID          string            `json:"EndpointID"`
	Gateway             string            `json:"Gateway"`
	IPAddress           string            `json:"IPAddress"`
	MacAddress          string            `json:"MacAddress"`
	IPPrefixLen         int               `json:"IPPrefixLen"`
	IPv6Gateway         string            `json:"IPv6Gateway"`
	GlobalIPv6Address   string            `json:"GlobalIPv6Address"`
	GlobalIPv6PrefixLen int               `json:"GlobalIPv6PrefixLen"`
	DNSNames            []string          `json:"DNSNames"`
}

type networkingConfig struct {
	EndpointsConfig map[string]*endpointSettings `json:"EndpointsConfig"`
}

// networkCreate is POST /networks/create's body as docker compose sends it.
type networkCreate struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Scope      string            `json:"Scope"`
	EnableIPv4 *bool             `json:"EnableIPv4,omitempty"`
	EnableIPv6 *bool             `json:"EnableIPv6,omitempty"`
	IPAM       *ipam             `json:"IPAM"`
	Internal   bool              `json:"Internal"`
	Attachable bool              `json:"Attachable"`
	Ingress    bool              `json:"Ingress"`
	ConfigOnly bool              `json:"ConfigOnly"`
	ConfigFrom *struct{}         `json:"ConfigFrom"`
	Options    map[string]string `json:"Options"`
	Labels     map[string]string `json:"Labels"`
}

type ipam struct {
	Driver  string            `json:"Driver"`
	Options map[string]string `json:"Options"`
	Config  []ipamConfig      `json:"Config"`
}

type ipamConfig struct {
	Subnet     string            `json:"Subnet,omitempty"`
	IPRange    string            `json:"IPRange,omitempty"`
	Gateway    string            `json:"Gateway,omitempty"`
	AuxAddress map[string]string `json:"AuxiliaryAddresses,omitempty"`
}

// volumeCreate is POST /volumes/create's body.
type volumeCreate struct {
	ClusterVolumeSpec *struct{}         `json:"ClusterVolumeSpec,omitempty"`
	Driver            string            `json:"Driver,omitempty"`
	DriverOpts        map[string]string `json:"DriverOpts,omitempty"`
	Labels            map[string]string `json:"Labels,omitempty"`
	Name              string            `json:"Name,omitempty"`
}

// Container is a container as the engine lists it.
type Container struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"`
	ImageID string            `json:"ImageID"`
	Command string            `json:"Command"`
	Created int64             `json:"Created"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`
	Labels  map[string]string `json:"Labels"`
	Ports   []struct {
		IP          string `json:"IP"`
		PrivatePort int    `json:"PrivatePort"`
		PublicPort  int    `json:"PublicPort"`
		Type        string `json:"Type"`
	} `json:"Ports"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
	NetworkSettings struct {
		Networks map[string]json.RawMessage `json:"Networks"`
	} `json:"NetworkSettings"`
}

// Name is a container's name without its leading slash.
func (c Container) Name() string {
	if len(c.Names) == 0 {
		return ""
	}
	n := c.Names[0]
	if len(n) > 0 && n[0] == '/' {
		return n[1:]
	}
	return n
}

// Service is the compose service the container runs.
func (c Container) Service() string { return c.Labels[ServiceLabel] }

// Number is the container's number in its service.
func (c Container) Number() string { return c.Labels[ContainerNumberLabel] }

type networkSummary struct {
	ID     string            `json:"Id"`
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
	// Containers are those attached (an inspection's).
	Containers map[string]json.RawMessage `json:"Containers"`
}

type volumeSummary struct {
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
}

// containers lists the containers with all of labels.
func containers(ctx context.Context, e Engine, all bool, labels ...string) ([]Container, error) {
	var list []Container
	if err := e.GetJSON(ctx, "/containers/json", labelFilter(all, labels...), &list); err != nil {
		return nil, err
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Created < list[j].Created })
	return list, nil
}
