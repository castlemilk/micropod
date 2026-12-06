// Package opts parses the docker command line's compound values: port
// publications, volumes and mounts, environment and label files, filters,
// memory sizes and CPU counts, the way the docker CLI reads them.
package opts

import (
	"bufio"
	"encoding/json"
	"fmt"
	"github.com/docker/go-units"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// PortBinding is one host side of a published port.
type PortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// Ports parses -p values into ExposedPorts and PortBindings.
func Ports(specs []string) (exposed map[string]struct{}, bindings map[string][]PortBinding, err error) {
	exposed = map[string]struct{}{}
	bindings = map[string][]PortBinding{}
	for _, spec := range specs {
		ip, hostPort, containerPort, proto, err := splitPort(spec)
		if err != nil {
			return nil, nil, err
		}
		cStart, cEnd, err := portRange(containerPort)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid containerPort: %s", containerPort)
		}
		var hStart, hEnd int
		if hostPort != "" {
			hStart, hEnd, err = portRange(hostPort)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid hostPort: %s", hostPort)
			}
			if hEnd-hStart != cEnd-cStart && hStart != hEnd {
				return nil, nil, fmt.Errorf("invalid ranges specified for container and host Ports: %s and %s",
					containerPort, hostPort)
			}
		}
		for i := 0; i <= cEnd-cStart; i++ {
			port := fmt.Sprintf("%d/%s", cStart+i, proto)
			exposed[port] = struct{}{}
			host := ""
			if hostPort != "" {
				switch {
				case hStart == hEnd && cEnd != cStart:
					host = strconv.Itoa(hStart)
				case hStart != hEnd && cEnd == cStart:
					host = fmt.Sprintf("%d-%d", hStart, hEnd)
				default:
					host = strconv.Itoa(hStart + i)
				}
			}
			bindings[port] = append(bindings[port], PortBinding{HostIP: ip, HostPort: host})
		}
	}
	return exposed, bindings, nil
}

// splitPort reads [ip:][hostPort:]containerPort[/proto].
func splitPort(spec string) (ip, host, container, proto string, err error) {
	proto = "tcp"
	raw := spec
	if i := strings.LastIndex(raw, "/"); i >= 0 {
		proto = strings.ToLower(raw[i+1:])
		raw = raw[:i]
		if proto != "tcp" && proto != "udp" && proto != "sctp" {
			return "", "", "", "", fmt.Errorf("invalid proto: %s", proto)
		}
	}
	if strings.HasPrefix(raw, "[") {
		end := strings.Index(raw, "]")
		if end < 0 {
			return "", "", "", "", fmt.Errorf("invalid IP address: %s", raw)
		}
		ip = raw[1:end]
		raw = strings.TrimPrefix(raw[end+1:], ":")
		parts := strings.Split(raw, ":")
		switch len(parts) {
		case 1:
			return ip, "", parts[0], proto, nil
		case 2:
			return ip, parts[0], parts[1], proto, nil
		}
		return "", "", "", "", fmt.Errorf("invalid port format for --publish: %s", spec)
	}
	parts := strings.Split(raw, ":")
	switch len(parts) {
	case 1:
		container = parts[0]
	case 2:
		host, container = parts[0], parts[1]
	case 3:
		ip, host, container = parts[0], parts[1], parts[2]
	default:
		return "", "", "", "", fmt.Errorf("invalid port format for --publish: %s", spec)
	}
	if container == "" {
		return "", "", "", "", fmt.Errorf("no port specified: %s<empty>", spec)
	}
	return ip, host, container, proto, nil
}

func portRange(s string) (int, int, error) {
	lo, hi, found := strings.Cut(s, "-")
	start, err := strconv.ParseUint(lo, 10, 16)
	if err != nil {
		return 0, 0, err
	}
	end := start
	if found {
		end, err = strconv.ParseUint(hi, 10, 16)
		if err != nil || end < start {
			return 0, 0, fmt.Errorf("invalid range %s", s)
		}
	}
	return int(start), int(end), nil
}

// Volume is a -v value split: a bind (Source is a path), a named volume
// (Source a name) or an anonymous volume (no Source).
type Volume struct {
	Source, Target, Options string
}

// ParseVolume reads -v source:target[:options] or -v target. A relative
// bind source (./x) is made absolute against dir, as docker does.
func ParseVolume(spec, dir string) (Volume, error) {
	parts := strings.Split(spec, ":")
	var v Volume
	switch len(parts) {
	case 1:
		v.Target = parts[0]
	case 2:
		v.Source, v.Target = parts[0], parts[1]
	case 3:
		v.Source, v.Target, v.Options = parts[0], parts[1], parts[2]
	default:
		return v, fmt.Errorf("invalid volume specification: '%s'", spec)
	}
	if v.Target == "" || !strings.HasPrefix(v.Target, "/") {
		if len(parts) == 1 {
			return v, fmt.Errorf("invalid volume specification: '%s'", spec)
		}
		return v, fmt.Errorf("invalid volume specification: '%s': invalid mount config for type \"bind\": invalid mount path: '%s' mount path must be absolute", spec, v.Target)
	}
	if strings.HasPrefix(v.Source, ".") {
		v.Source = filepath.Join(dir, v.Source)
	}
	return v, nil
}

// Bind is the HostConfig.Binds entry for a volume with a source.
func (v Volume) Bind() string {
	out := v.Source + ":" + v.Target
	if v.Options != "" {
		out += ":" + v.Options
	}
	return out
}

// Mount is a --mount value as the Engine API takes it.
type Mount struct {
	Type          string         `json:"Type,omitempty"`
	Source        string         `json:"Source,omitempty"`
	Target        string         `json:"Target,omitempty"`
	ReadOnly      bool           `json:"ReadOnly,omitempty"`
	Consistency   string         `json:"Consistency,omitempty"`
	BindOptions   map[string]any `json:"BindOptions,omitempty"`
	VolumeOptions map[string]any `json:"VolumeOptions,omitempty"`
	TmpfsOptions  map[string]any `json:"TmpfsOptions,omitempty"`
}

// ParseMount reads --mount type=…,source=…,target=…[,readonly][,…].
func ParseMount(spec string) (Mount, error) {
	m := Mount{Type: "volume"}
	r := csvFields(spec)
	for _, field := range r {
		key, value, hasValue := strings.Cut(field, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		switch key {
		case "type":
			m.Type = value
		case "source", "src":
			m.Source = value
		case "target", "dst", "destination":
			m.Target = value
		case "readonly", "ro":
			if !hasValue {
				m.ReadOnly = true
				continue
			}
			b, err := strconv.ParseBool(value)
			if err != nil {
				return m, fmt.Errorf("invalid value for %s: %s", key, value)
			}
			m.ReadOnly = b
		case "consistency":
			m.Consistency = value
		case "bind-propagation":
			if m.BindOptions == nil {
				m.BindOptions = map[string]any{}
			}
			m.BindOptions["Propagation"] = value
		case "volume-nocopy":
			if m.VolumeOptions == nil {
				m.VolumeOptions = map[string]any{}
			}
			m.VolumeOptions["NoCopy"] = !hasValue || value == "true" || value == "1"
		case "tmpfs-size":
			n, err := RAMInBytes(value)
			if err != nil {
				return m, fmt.Errorf("invalid value for %s: %s", key, value)
			}
			if m.TmpfsOptions == nil {
				m.TmpfsOptions = map[string]any{}
			}
			m.TmpfsOptions["SizeBytes"] = n
		case "tmpfs-mode":
			mode, err := strconv.ParseUint(value, 8, 32)
			if err != nil {
				return m, fmt.Errorf("invalid value for %s: %s", key, value)
			}
			if m.TmpfsOptions == nil {
				m.TmpfsOptions = map[string]any{}
			}
			m.TmpfsOptions["Mode"] = mode
		default:
			return m, fmt.Errorf("unexpected key '%s' in '%s'", key, field)
		}
	}
	if m.Target == "" {
		return m, fmt.Errorf("target is required")
	}
	return m, nil
}

func csvFields(s string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
		case r == ',' && !quoted:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	return append(out, cur.String())
}

// Env expands -e values: NAME=value as is; NAME alone takes the
// environment's value, and is left out when the environment has none.
func Env(values []string, getenv func(string) (string, bool)) []string {
	var out []string
	for _, v := range values {
		if strings.Contains(v, "=") {
			out = append(out, v)
			continue
		}
		if val, ok := getenv(v); ok {
			out = append(out, v+"="+val)
		}
	}
	return out
}

// EnvFile reads a --env-file: NAME=value lines, # comments and blank
// lines skipped, a NAME alone taken from the environment.
func EnvFile(path string, getenv func(string) (string, bool)) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimLeftFunc(sc.Text(), unicode.IsSpace)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		name, value, hasValue := strings.Cut(text, "=")
		if name == "" {
			return nil, fmt.Errorf("no variable name on line '%s'", text)
		}
		if strings.ContainsAny(name, " \t") {
			return nil, fmt.Errorf("variable '%s' contains whitespaces", name)
		}
		if hasValue {
			out = append(out, name+"="+value)
		} else if val, ok := getenv(name); ok {
			out = append(out, name+"="+val)
		}
	}
	return out, sc.Err()
}

// Labels reads --label NAME=value (NAME alone is an empty value).
func Labels(values []string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, v := range values {
		k, val, _ := strings.Cut(v, "=")
		out[k] = val
	}
	return out
}

// Filters is --filter key=value, as the Engine API's filters query.
type Filters map[string]map[string]bool

// ParseFilters reads --filter values.
func ParseFilters(values []string) (Filters, error) {
	f := Filters{}
	for _, v := range values {
		k, val, ok := strings.Cut(v, "=")
		if !ok {
			return nil, fmt.Errorf("bad format of filter (expected name=value)")
		}
		f.Add(strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(val))
	}
	return f, nil
}

// Clone is a copy.
func (f Filters) Clone() Filters {
	out := Filters{}
	for k, vs := range f {
		for v := range vs {
			out.Add(k, v)
		}
	}
	return out
}

// FilterValue is --filter as docker's flag reads it: key=value, the key
// lower-cased, checked as the flag is parsed.
type FilterValue struct{ f Filters }

// NewFilterValue is an empty --filter.
func NewFilterValue() *FilterValue { return &FilterValue{f: Filters{}} }

func (v *FilterValue) String() string {
	if v == nil || len(v.f) == 0 {
		return ""
	}
	return v.f.Encode()
}

// Set adds one key=value.
func (v *FilterValue) Set(value string) error {
	if value == "" {
		return nil
	}
	if !strings.Contains(value, "=") {
		return fmt.Errorf("bad format of filter (expected name=value)")
	}
	k, val, _ := strings.Cut(value, "=")
	v.f.Add(strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(val))
	return nil
}

// Type is the flag's type in help.
func (v *FilterValue) Type() string { return "filter" }

// Parsed is a copy of the filters given.
func (v *FilterValue) Parsed() (Filters, error) { return v.f.Clone(), nil }

// Add adds one value.
func (f Filters) Add(key, value string) {
	if f[key] == nil {
		f[key] = map[string]bool{}
	}
	f[key][value] = true
}

// Encode is the query value; "" for no filters.
func (f Filters) Encode() string {
	if len(f) == 0 {
		return ""
	}
	b, _ := json.Marshal(map[string]map[string]bool(f))
	return string(b)
}

// Values is a key's values, sorted.
func (f Filters) Values(key string) []string {
	var out []string
	for v := range f[key] {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// RAMInBytes reads 512m, 1g, 1024 (bytes) as docker does: binary units.
func RAMInBytes(s string) (int64, error) { return units.RAMInBytes(s) }

// MemBytes is docker's bytes flag (--memory, --shm-size).
type MemBytes struct{ V *int64 }

func (m MemBytes) String() string {
	if *m.V == 0 {
		return ""
	}
	return units.BytesSize(float64(*m.V))
}

// Set reads a size.
func (m MemBytes) Set(value string) error {
	v, err := units.RAMInBytes(value)
	*m.V = v
	return err
}

// Type is the flag's type in help.
func (m MemBytes) Type() string { return "bytes" }

// MemSwapBytes is --memory-swap: a size, or -1 for unlimited.
type MemSwapBytes struct{ MemBytes }

// Set reads a size or -1.
func (m MemSwapBytes) Set(value string) error {
	if value == "-1" {
		*m.V = -1
		return nil
	}
	return m.MemBytes.Set(value)
}

// CPUs is docker's --cpus: a decimal, held as nano CPUs.
type CPUs struct{ V *int64 }

func (c CPUs) String() string {
	if *c.V == 0 {
		return ""
	}
	return big.NewRat(*c.V, 1e9).FloatString(3)
}

// Set reads a decimal.
func (c CPUs) Set(value string) error {
	v, err := NanoCPUs(value)
	*c.V = v
	return err
}

// Type is the flag's type in help.
func (c CPUs) Type() string { return "decimal" }

// NanoCPUs reads --cpus 1.5 as 1500000000.
func NanoCPUs(s string) (int64, error) {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, fmt.Errorf("failed to parse %v as a rational number", s)
	}
	nano := r.Mul(r, big.NewRat(1e9, 1))
	if !nano.IsInt() {
		return 0, fmt.Errorf("value is too precise")
	}
	return nano.Num().Int64(), nil
}
