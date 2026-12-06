// Package apitypes is the Engine API's inspect objects as Go values, for
// `docker inspect --format` and the like: docker runs a template over its
// typed value first and over the raw JSON only when that fails, so a
// template sees docker's Go field names (ID, DNS), zero values for what
// the engine left out, nil for absent optional objects, and prints whole
// objects as Go structs.
//
// The types declare the Engine API's objects with the Go field names,
// field order, value types and JSON tags of moby's api/types package
// (Apache-2.0): docker's templates name those Go fields, so a command that
// runs the same templates must present the same names. They were written
// for Micropod (no moby source file was copied; the comments and code are
// Micropod's own), no Docker or moby package is imported, and the
// conformance suite checks them against the docker 29.10.1 CLI.
package apitypes

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// Port is a container port and protocol, "80/tcp".
type Port struct {
	num   uint16
	proto string
}

// ParsePort reads "80/tcp" ("80" is tcp).
func ParsePort(s string) (Port, error) {
	num, proto, _ := strings.Cut(s, "/")
	if proto == "" {
		proto = "tcp"
	}
	n, err := strconv.ParseUint(num, 10, 16)
	if err != nil {
		return Port{}, fmt.Errorf("invalid port '%s': %w", num, err)
	}
	return Port{num: uint16(n), proto: strings.ToLower(proto)}, nil
}

func (p Port) String() string {
	if p.proto == "" {
		return "invalid port"
	}
	return strconv.Itoa(int(p.num)) + "/" + p.proto
}

// Num is the port number.
func (p Port) Num() uint16 { return p.num }

// Proto is the protocol.
func (p Port) Proto() string { return p.proto }

// MarshalText is "80/tcp".
func (p Port) MarshalText() ([]byte, error) { return []byte(p.String()), nil }

// UnmarshalText reads "80/tcp".
func (p *Port) UnmarshalText(text []byte) error {
	if len(text) == 0 {
		*p = Port{}
		return nil
	}
	port, err := ParsePort(string(text))
	if err != nil {
		return err
	}
	*p = port
	return nil
}

// PortSet is a set of ports.
type PortSet = map[Port]struct{}

// PortBinding is a published port.
type PortBinding struct {
	HostIP   netip.Addr `json:"HostIp"`
	HostPort string     `json:"HostPort"`
}

// PortMap is the published ports by container port.
type PortMap = map[Port][]PortBinding

// HardwareAddr is a MAC address.
type HardwareAddr net.HardwareAddr

func (m HardwareAddr) String() string { return net.HardwareAddr(m).String() }

// MarshalText is the address.
func (m HardwareAddr) MarshalText() ([]byte, error) { return []byte(m.String()), nil }

// UnmarshalText reads an address ("" is none).
func (m *HardwareAddr) UnmarshalText(text []byte) error {
	if len(text) == 0 {
		*m = nil
		return nil
	}
	hw, err := net.ParseMAC(string(text))
	if err != nil {
		return err
	}
	*m = HardwareAddr(hw)
	return nil
}

// Containers.

// ContainerInspect is GET /containers/{id}/json.
type ContainerInspect struct {
	ID                      string `json:"Id"`
	Created                 string
	Path                    string
	Args                    []string
	State                   *State
	Image                   string
	ResolvConfPath          string
	HostnamePath            string
	HostsPath               string
	LogPath                 string
	Name                    string
	RestartCount            int
	Driver                  string
	Platform                string
	MountLabel              string
	ProcessLabel            string
	AppArmorProfile         string
	ExecIDs                 []string
	HostConfig              *HostConfig
	GraphDriver             *DriverData `json:"GraphDriver,omitempty"`
	Storage                 *Storage    `json:"Storage,omitempty"`
	SizeRw                  *int64      `json:",omitempty"`
	SizeRootFs              *int64      `json:",omitempty"`
	Mounts                  []MountPoint
	Config                  *Config
	NetworkSettings         *NetworkSettings
	ImageManifestDescriptor *Descriptor `json:"ImageManifestDescriptor,omitempty"`
}

// State is a container's state.
type State struct {
	Status     string
	Running    bool
	Paused     bool
	Restarting bool
	OOMKilled  bool
	Dead       bool
	Pid        int
	ExitCode   int
	Error      string
	StartedAt  string
	FinishedAt string
	Health     *Health `json:",omitempty"`
}

// Health is a container's health check state.
type Health struct {
	Status        string
	FailingStreak int
	Log           []*HealthcheckResult
}

// HealthcheckResult is one health check.
type HealthcheckResult struct {
	Start    time.Time
	End      time.Time
	ExitCode int
	Output   string
}

// RestartPolicy is a restart policy.
type RestartPolicy struct {
	Name              string
	MaximumRetryCount int
}

// LogConfig is a log driver and its options.
type LogConfig struct {
	Type   string
	Config map[string]string
}

// DeviceMapping is a host device in the container.
type DeviceMapping struct {
	PathOnHost        string
	PathInContainer   string
	CgroupPermissions string
}

// DeviceRequest asks a driver for devices.
type DeviceRequest struct {
	Driver       string
	Count        int
	DeviceIDs    []string
	Capabilities [][]string
	Options      map[string]string
}

// WeightDevice is a block device weight.
type WeightDevice struct {
	Path   string
	Weight uint16
}

// ThrottleDevice is a block device rate limit.
type ThrottleDevice struct {
	Path string
	Rate uint64
}

// Ulimit is a resource limit.
type Ulimit struct {
	Name string
	Hard int64
	Soft int64
}

// Resources are a container's cgroup settings.
type Resources struct {
	CPUShares            int64 `json:"CpuShares"`
	Memory               int64
	NanoCPUs             int64 `json:"NanoCpus"`
	CgroupParent         string
	BlkioWeight          uint16
	BlkioWeightDevice    []*WeightDevice
	BlkioDeviceReadBps   []*ThrottleDevice
	BlkioDeviceWriteBps  []*ThrottleDevice
	BlkioDeviceReadIOps  []*ThrottleDevice
	BlkioDeviceWriteIOps []*ThrottleDevice
	CPUPeriod            int64 `json:"CpuPeriod"`
	CPUQuota             int64 `json:"CpuQuota"`
	CPURealtimePeriod    int64 `json:"CpuRealtimePeriod"`
	CPURealtimeRuntime   int64 `json:"CpuRealtimeRuntime"`
	CpusetCpus           string
	CpusetMems           string
	Devices              []DeviceMapping
	DeviceCgroupRules    []string
	DeviceRequests       []DeviceRequest
	MemoryReservation    int64
	MemorySwap           int64
	MemorySwappiness     *int64
	OomKillDisable       *bool
	PidsLimit            *int64
	Ulimits              []*Ulimit
	CPUCount             int64 `json:"CpuCount"`
	CPUPercent           int64 `json:"CpuPercent"`
	IOMaximumIOps        uint64
	IOMaximumBandwidth   uint64
}

// HostConfig is a container's host-dependent configuration.
type HostConfig struct {
	Binds           []string
	ContainerIDFile string
	LogConfig       LogConfig
	NetworkMode     string
	PortBindings    PortMap
	RestartPolicy   RestartPolicy
	AutoRemove      bool
	VolumeDriver    string
	VolumesFrom     []string
	ConsoleSize     [2]uint
	Annotations     map[string]string `json:",omitempty"`
	CapAdd          []string
	CapDrop         []string
	CgroupnsMode    string
	DNS             []netip.Addr `json:"Dns"`
	DNSOptions      []string     `json:"DnsOptions"`
	DNSSearch       []string     `json:"DnsSearch"`
	ExtraHosts      []string
	GroupAdd        []string
	IpcMode         string
	Cgroup          string
	Links           []string
	OomScoreAdj     int
	PidMode         string
	Privileged      bool
	PublishAllPorts bool
	ReadonlyRootfs  bool
	SecurityOpt     []string
	StorageOpt      map[string]string `json:",omitempty"`
	Tmpfs           map[string]string `json:",omitempty"`
	UTSMode         string
	UsernsMode      string
	ShmSize         int64
	Sysctls         map[string]string `json:",omitempty"`
	Runtime         string            `json:",omitempty"`
	Umask           *uint32           `json:",omitempty"`
	Isolation       string
	Resources
	Mounts        []Mount `json:",omitempty"`
	MaskedPaths   []string
	ReadonlyPaths []string
	Init          *bool `json:",omitempty"`
}

// Mount is a mount asked for at create (--mount).
type Mount struct {
	Type           string          `json:",omitempty"`
	Source         string          `json:",omitempty"`
	Target         string          `json:",omitempty"`
	ReadOnly       bool            `json:",omitempty"`
	Consistency    string          `json:",omitempty"`
	BindOptions    *BindOptions    `json:",omitempty"`
	VolumeOptions  *VolumeOptions  `json:",omitempty"`
	ImageOptions   *ImageOptions   `json:",omitempty"`
	TmpfsOptions   *TmpfsOptions   `json:",omitempty"`
	ClusterOptions *ClusterOptions `json:",omitempty"`
}

// BindOptions are a bind mount's options.
type BindOptions struct {
	Propagation            string `json:",omitempty"`
	NonRecursive           bool   `json:",omitempty"`
	CreateMountpoint       bool   `json:",omitempty"`
	ReadOnlyNonRecursive   bool   `json:",omitempty"`
	ReadOnlyForceRecursive bool   `json:",omitempty"`
}

// VolumeOptions are a volume mount's options.
type VolumeOptions struct {
	NoCopy       bool              `json:",omitempty"`
	Labels       map[string]string `json:",omitempty"`
	Subpath      string            `json:",omitempty"`
	DriverConfig *VolumeDriver     `json:",omitempty"`
}

// VolumeDriver is a volume driver and its options.
type VolumeDriver struct {
	Name    string            `json:",omitempty"`
	Options map[string]string `json:",omitempty"`
}

// ImageOptions are an image mount's options.
type ImageOptions struct {
	Subpath string `json:",omitempty"`
}

// TmpfsOptions are a tmpfs mount's options.
type TmpfsOptions struct {
	SizeBytes int64       `json:",omitempty"`
	Mode      os.FileMode `json:",omitempty"`
	Options   [][]string  `json:",omitempty"`
}

// ClusterOptions are a swarm cluster volume's (none here).
type ClusterOptions struct{}

// MountPoint is a mount as a container has it.
type MountPoint struct {
	Type        string `json:",omitempty"`
	Name        string `json:",omitempty"`
	Source      string
	Destination string
	Driver      string `json:",omitempty"`
	Mode        string
	RW          bool
	Propagation string
}

// HealthConfig is a health check.
type HealthConfig struct {
	Test          []string      `json:",omitempty"`
	Interval      time.Duration `json:",omitempty"`
	Timeout       time.Duration `json:",omitempty"`
	StartPeriod   time.Duration `json:",omitempty"`
	StartInterval time.Duration `json:",omitempty"`
	Retries       int           `json:",omitempty"`
}

// Config is a container's configuration.
type Config struct {
	Hostname        string
	Domainname      string
	User            string
	AttachStdin     bool
	AttachStdout    bool
	AttachStderr    bool
	ExposedPorts    PortSet `json:",omitempty"`
	Tty             bool
	OpenStdin       bool
	StdinOnce       bool
	Env             []string
	Cmd             []string
	Healthcheck     *HealthConfig `json:",omitempty"`
	ArgsEscaped     bool          `json:",omitempty"`
	Image           string
	Volumes         map[string]struct{}
	WorkingDir      string
	Entrypoint      []string
	NetworkDisabled bool     `json:",omitempty"`
	OnBuild         []string `json:",omitempty"`
	Labels          map[string]string
	StopSignal      string   `json:",omitempty"`
	StopTimeout     *int     `json:",omitempty"`
	Shell           []string `json:",omitempty"`
}

// NetworkSettings are a container's networks.
type NetworkSettings struct {
	SandboxID  string
	SandboxKey string
	Ports      PortMap
	Networks   map[string]*EndpointSettings
}

// EndpointSettings are a container's place on a network.
type EndpointSettings struct {
	IPAMConfig          *EndpointIPAMConfig
	Links               []string
	Aliases             []string
	DriverOpts          map[string]string
	GwPriority          int
	NetworkID           string
	EndpointID          string
	Gateway             netip.Addr
	IPAddress           netip.Addr
	MacAddress          HardwareAddr
	IPPrefixLen         int
	IPv6Gateway         netip.Addr
	GlobalIPv6Address   netip.Addr
	GlobalIPv6PrefixLen int
	DNSNames            []string
}

// EndpointIPAMConfig are the addresses asked for on a network.
type EndpointIPAMConfig struct {
	IPv4Address  netip.Addr   `json:"IPv4Address,omitzero"`
	IPv6Address  netip.Addr   `json:"IPv6Address,omitzero"`
	LinkLocalIPs []netip.Addr `json:"LinkLocalIPs,omitempty"`
}

// DriverData is a storage driver's data.
type DriverData struct {
	Data map[string]string `json:"Data"`
	Name string            `json:"Name"`
}

// Storage is the containerd store's data (API 1.52; absent here).
type Storage struct {
	RootFS *json.RawMessage `json:"RootFS,omitempty"`
}

// Descriptor is an OCI content descriptor.
type Descriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       string            `json:"digest"`
	Size         int64             `json:"size"`
	URLs         []string          `json:"urls,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	Data         []byte            `json:"data,omitempty"`
	Platform     *Platform         `json:"platform,omitempty"`
	ArtifactType string            `json:"artifactType,omitempty"`
}

// Platform is an OCI platform.
type Platform struct {
	Architecture string   `json:"architecture"`
	OS           string   `json:"os"`
	OSVersion    string   `json:"os.version,omitempty"`
	OSFeatures   []string `json:"os.features,omitempty"`
	Variant      string   `json:"variant,omitempty"`
}

// Images.

// ImageInspect is GET /images/{name}/json.
type ImageInspect struct {
	ID           string `json:"Id"`
	RepoTags     []string
	RepoDigests  []string
	Comment      string `json:",omitempty"`
	Created      string `json:",omitempty"`
	Author       string `json:",omitempty"`
	Config       *ImageConfig
	Architecture string
	Variant      string `json:",omitempty"`
	Os           string
	OsVersion    string `json:",omitempty"`
	Size         int64
	GraphDriver  *DriverData `json:"GraphDriver,omitempty"`
	RootFS       RootFS
	Metadata     Metadata
	Descriptor   *Descriptor       `json:"Descriptor,omitempty"`
	Manifests    []json.RawMessage `json:"Manifests,omitempty"`
	Identity     *json.RawMessage  `json:"Identity,omitempty"`
}

// ImageInspectResult is an image as docker's client returns it.
type ImageInspectResult struct {
	ImageInspect
}

// OCIImageConfig is the OCI image configuration's runtime part.
type OCIImageConfig struct {
	User         string              `json:"User,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	Env          []string            `json:"Env,omitempty"`
	Entrypoint   []string            `json:"Entrypoint,omitempty"`
	Cmd          []string            `json:"Cmd,omitempty"`
	Volumes      map[string]struct{} `json:"Volumes,omitempty"`
	WorkingDir   string              `json:"WorkingDir,omitempty"`
	Labels       map[string]string   `json:"Labels,omitempty"`
	StopSignal   string              `json:"StopSignal,omitempty"`
	ArgsEscaped  bool                `json:"ArgsEscaped,omitempty"`
}

// ImageConfigExt is what docker's image configuration adds to the OCI one.
type ImageConfigExt struct {
	Healthcheck *HealthConfig `json:",omitempty"`
	OnBuild     []string      `json:",omitempty"`
	Shell       []string      `json:",omitempty"`
}

// ImageConfig is an image's configuration.
type ImageConfig struct {
	OCIImageConfig
	ImageConfigExt
}

// RootFS is an image's layers.
type RootFS struct {
	Type   string   `json:",omitempty"`
	Layers []string `json:",omitempty"`
}

// Metadata is the engine's local data about an image.
type Metadata struct {
	LastTagTime time.Time `json:",omitempty"`
}

// Networks.

// Network is a network.
type Network struct {
	Name       string            `json:"Name"`
	ID         string            `json:"Id"`
	Created    time.Time         `json:"Created"`
	Scope      string            `json:"Scope"`
	Driver     string            `json:"Driver"`
	EnableIPv4 bool              `json:"EnableIPv4"`
	EnableIPv6 bool              `json:"EnableIPv6"`
	IPAM       IPAM              `json:"IPAM"`
	Internal   bool              `json:"Internal"`
	Attachable bool              `json:"Attachable"`
	Ingress    bool              `json:"Ingress"`
	ConfigFrom ConfigReference   `json:"ConfigFrom"`
	ConfigOnly bool              `json:"ConfigOnly"`
	Options    map[string]string `json:"Options"`
	Labels     map[string]string `json:"Labels"`
	Peers      []PeerInfo        `json:"Peers,omitempty"`
}

// NetworkInspect is GET /networks/{id}.
type NetworkInspect struct {
	Network
	Containers map[string]EndpointResource `json:"Containers"`
	Services   map[string]ServiceInfo      `json:"Services,omitempty"`
	Status     *NetworkStatus              `json:"Status,omitempty"`
}

// IPAM is a network's address management.
type IPAM struct {
	Driver  string
	Options map[string]string
	Config  []IPAMConfig
}

// IPAMConfig is one subnet.
type IPAMConfig struct {
	Subnet     netip.Prefix          `json:"Subnet,omitzero"`
	IPRange    netip.Prefix          `json:"IPRange,omitzero"`
	Gateway    netip.Addr            `json:"Gateway,omitzero"`
	AuxAddress map[string]netip.Addr `json:"AuxiliaryAddresses,omitempty"`
}

// EndpointResource is a container on a network.
type EndpointResource struct {
	Name        string       `json:"Name"`
	EndpointID  string       `json:"EndpointID"`
	MacAddress  HardwareAddr `json:"MacAddress"`
	IPv4Address netip.Prefix `json:"IPv4Address"`
	IPv6Address netip.Prefix `json:"IPv6Address"`
}

// ConfigReference is the network a config-only network came from.
type ConfigReference struct {
	Network string `json:"Network"`
}

// PeerInfo is a swarm peer.
type PeerInfo struct {
	Name string     `json:"Name"`
	IP   netip.Addr `json:"IP"`
}

// ServiceInfo is a swarm service on a network.
type ServiceInfo struct {
	VIP          netip.Addr        `json:"VIP"`
	Ports        []string          `json:"Ports"`
	LocalLBIndex int               `json:"LocalLBIndex"`
	Tasks        []json.RawMessage `json:"Tasks"`
}

// NetworkStatus is a network's address use (API 1.52).
type NetworkStatus struct {
	IPAM json.RawMessage `json:"IPAM"`
}

// Volumes.

// Volume is a volume.
type Volume struct {
	ClusterVolume *json.RawMessage  `json:"ClusterVolume,omitempty"`
	CreatedAt     string            `json:"CreatedAt,omitempty"`
	Driver        string            `json:"Driver"`
	Labels        map[string]string `json:"Labels"`
	Mountpoint    string            `json:"Mountpoint"`
	Name          string            `json:"Name"`
	Options       map[string]string `json:"Options"`
	Scope         string            `json:"Scope"`
	Status        map[string]any    `json:"Status,omitempty"`
	UsageData     *UsageData        `json:"UsageData,omitempty"`
}

// UsageData is a volume's use.
type UsageData struct {
	RefCount int64 `json:"RefCount"`
	Size     int64 `json:"Size"`
}

// Decode decodes an engine object of a kind ("container", "image",
// "network", "volume") into its typed value; nil for another kind.
func Decode(kind string, raw []byte) (any, error) {
	var v any
	switch kind {
	case "container":
		v = &ContainerInspect{}
	case "image":
		v = &ImageInspect{}
	case "network":
		v = &NetworkInspect{}
	case "volume":
		v = &Volume{}
	default:
		return nil, nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return nil, err
	}
	switch t := v.(type) {
	case *ContainerInspect:
		return *t, nil
	case *ImageInspect:
		// docker's client hands the image over wrapped: `{{.}}` shows it.
		return ImageInspectResult{*t}, nil
	case *NetworkInspect:
		return *t, nil
	case *Volume:
		return *t, nil
	}
	return v, nil
}
