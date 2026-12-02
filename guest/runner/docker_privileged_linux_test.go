package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// The policy key is a string: absent, "" and "off" are the default, host and
// trusted are read as such, and anything else (a bool an older draft wrote
// included) fails the whole policy closed.
func TestPrivilegedContainersPolicyParses(t *testing.T) {
	for _, tc := range []struct {
		body, want string
		fails      bool
	}{
		{`{}`, "", false},
		{`{"privilegedContainers":""}`, "", false},
		{`{"privilegedContainers":"off"}`, "", false},
		{`{"privilegedContainers":"host"}`, privilegedHost, false},
		{`{"privilegedContainers":"trusted"}`, privilegedTrusted, false},
		{`{"privilegedContainers":"Trusted"}`, "", true},
		{`{"privilegedContainers":"all"}`, "", true},
		{`{"privilegedContainers":true}`, "", true},
	} {
		pol, err := parseCachePolicy([]byte(tc.body))
		if (err != nil) != tc.fails {
			t.Errorf("%s: err %v, want failure %v", tc.body, err, tc.fails)
		}
		if pol.PrivilegedContainers != tc.want {
			t.Errorf("%s: privilegedContainers %q, want %q", tc.body, pol.PrivilegedContainers, tc.want)
		}
		// The machine's policy loader reads a policy that fails as closed.
		if loaded := engineForPolicy(t, tc.body).cachePolicy.get(); tc.fails && (loaded.DefaultTrust != trustUntrusted || loaded.PrivilegedContainers != "") {
			t.Errorf("%s: a policy that fails is not read closed: %+v", tc.body, loaded)
		} else if !tc.fails && loaded.PrivilegedContainers != tc.want {
			t.Errorf("%s: loaded privilegedContainers %q, want %q", tc.body, loaded.PrivilegedContainers, tc.want)
		}
	}
}

// The guest's cache status report gives the host the policy back; the host
// decodes privilegedContainers strictly as one of its strings, or omitted.
func TestCacheStatusCarriesPrivilegedAsString(t *testing.T) {
	for _, value := range []string{privilegedHost, privilegedTrusted} {
		pol, err := parseCachePolicy([]byte(`{"privilegedContainers":"` + value + `"}`))
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(cacheInspection{Policy: pol})
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Policy map[string]json.RawMessage `json:"policy"`
		}
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatal(err)
		}
		if got := string(wire.Policy["privilegedContainers"]); got != `"`+value+`"` {
			t.Errorf("status report privilegedContainers %s, want the string %q", got, value)
		}
	}
	b, err := json.Marshal(cacheInspection{Policy: defaultCachePolicy()})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "privilegedContainers") {
		t.Errorf("the default policy's report names privilegedContainers: %s", b)
	}
}

// One decision: who may create a privileged container under each setting.
func TestPrivilegedAllowedPerSocketAndTier(t *testing.T) {
	pol := func(value string) cachePolicy {
		p := defaultCachePolicy()
		p.DefaultTrust = trustUntrusted
		p.PrivilegedContainers = value
		return p
	}
	trusted := &dockerContainer{dockerRecord: dockerRecord{ID: "trusted", EngineSocket: true, Cache: &cachePlan{Trust: trustTrusted, TrustFrom: trustFromLabel}}}
	untrusted := &dockerContainer{dockerRecord: dockerRecord{ID: "untrusted", EngineSocket: true, Cache: &cachePlan{Trust: trustUntrusted, ReadOnly: true, TrustFrom: trustFromPolicy}}}
	readonly := &dockerContainer{dockerRecord: dockerRecord{ID: "readonly", EngineSocket: true, Cache: &cachePlan{Trust: trustReadOnly, ReadOnly: true, TrustFrom: trustFromLabel}}}
	legacy := &dockerContainer{dockerRecord: dockerRecord{ID: "legacy", EngineSocket: true, Cache: &cachePlan{}}}
	reaper := &dockerContainer{dockerRecord: dockerRecord{ID: "reaper", Cache: &cachePlan{Trust: trustTrusted, TrustFrom: trustFromLabel}}}
	containers := map[string]*dockerContainer{"trusted": trusted, "untrusted": untrusted, "readonly": readonly, "legacy": legacy, "reaper": reaper}
	find := func(id string) *dockerContainer { return containers[id] }
	type socket struct {
		name   string
		origin cacheOrigin
		viewer string
	}
	host := socket{"host", cacheOrigin{hostFacing: true}, ""}
	sockets := []socket{
		host,
		{"trusted family", cacheOrigin{creator: "trusted"}, "trusted"},
		{"trusted sibling's shared socket", cacheOrigin{creator: "trusted"}, "owner"},
		{"untrusted family", cacheOrigin{creator: "untrusted"}, "untrusted"},
		{"readonly family", cacheOrigin{creator: "readonly"}, "readonly"},
		{"legacy plan under an untrusted default", cacheOrigin{creator: "legacy"}, "legacy"},
		{"reaper cleanup socket", cacheOrigin{creator: "reaper"}, "trusted"},
		{"gone holder", cacheOrigin{creator: "gone"}, "gone"},
		{"unknown origin", cacheOrigin{}, ""},
		{"holder without a family view", cacheOrigin{creator: "trusted"}, ""},
	}
	want := map[string]map[string]bool{
		"":                {},
		privilegedHost:    {"host": true},
		privilegedTrusted: {"host": true, "trusted family": true, "trusted sibling's shared socket": true},
	}
	for value, allowed := range want {
		for _, s := range sockets {
			if got := privilegedAllowedFor(pol(value), s.origin, s.viewer, find); got != allowed[s.name] {
				t.Errorf("policy %q, %s: allowed %v, want %v", value, s.name, got, allowed[s.name])
			}
		}
	}
	// The engine's own entry: the private rootless engine never allows one,
	// and a policy file that says nothing allows none.
	s := engineForPolicy(t, `{"privilegedContainers":"host"}`)
	ctx := withCacheOrigin(context.Background(), cacheOrigin{hostFacing: true})
	if !s.privilegedAllowed(ctx) {
		t.Error("policy host: the machine's socket was refused")
	}
	if caps := s.socketCapabilities(ctx, []string{"restart"}); !slices.Contains(caps, privilegedCapability) {
		t.Errorf("policy host: the machine's socket does not report %s: %v", privilegedCapability, caps)
	}
	if caps := engineForPolicy(t, "").socketCapabilities(ctx, []string{"restart"}); slices.Contains(caps, privilegedCapability) {
		t.Errorf("no policy: the machine's socket reports %s", privilegedCapability)
	}
}

// kind v0.32's node create, as its docker run sends it.
const kindNodeCreate = `{"Image":"kindest/node:v1.36.1","Hostname":"kind-control-plane","Tty":true,
"Env":["KUBECONFIG=/etc/kubernetes/admin.conf","KIND_EXPERIMENTAL_CONTAINERD_SNAPSHOTTER"],
"Labels":{"io.x-k8s.kind.cluster":"kind","io.x-k8s.kind.role":"control-plane"},
"Volumes":{"/var":{}},"ExposedPorts":{"6443/tcp":{}},
"HostConfig":{"Binds":["/lib/modules:/lib/modules:ro"],"NetworkMode":"kind","RestartPolicy":{"Name":"on-failure","MaximumRetryCount":1},
"Privileged":true,"SecurityOpt":["seccomp=unconfined","apparmor=unconfined"],"CgroupnsMode":"private","Init":false,
"Tmpfs":{"/run":"","/tmp":""},"PortBindings":{"6443/tcp":[{"HostIp":"127.0.0.1","HostPort":"40123"}]}}}`

// Without the allowance every privilege is refused by name, with how the
// machine's owner allows it; with it, kind's node create is taken whole.
func TestCreateParsesPrivilegesOnlyWhenAllowed(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{`"Privileged":true`, "--privileged is not available on a shared engine"},
		{`"CapAdd":["NET_ADMIN"]`, "--cap-add NET_ADMIN is not available"},
		{`"Devices":[{"PathOnHost":"/dev/fuse"}]`, "--device /dev/fuse is not available"},
		{`"SecurityOpt":["seccomp=unconfined"]`, "--security-opt seccomp=unconfined is not available"},
		{`"MaskedPaths":["/proc/kcore"]`, "masked paths cannot be changed"},
	} {
		_, err := parseDockerConfigWith([]byte(`{"Image":"a","HostConfig":{`+tc.host+`}}`), false)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "micropod machine cache policy --privileged host") {
			t.Errorf("%s not allowed: %v, want %q and the owner's advice", tc.host, err, tc.want)
		}
	}
	if _, err := parseDockerConfigWith([]byte(kindNodeCreate), false); err == nil {
		t.Fatal("kind's node create was taken without the allowance")
	}
	spec, err := parseDockerConfigWith([]byte(kindNodeCreate), true)
	if err != nil {
		t.Fatalf("kind's node create: %v", err)
	}
	h := spec.HostConfig
	if !h.Privileged || !slices.Equal(h.SecurityOpt, []string{"seccomp=unconfined", "apparmor=unconfined"}) || h.Init == nil || *h.Init {
		t.Errorf("kind's node: %+v", h)
	}
	mounts, err := spec.mounts()
	if err != nil {
		t.Fatal(err)
	}
	var modules, varVolume bool
	for _, m := range mounts {
		modules = modules || kernelModulesBind(spec, m)
		varVolume = varVolume || m.Type == "volume" && m.Target == "/var" && anonymousVolumeName(m.Source)
	}
	if !modules || !varVolume {
		t.Errorf("kind's node mounts (modules %v, /var volume %v): %+v", modules, varVolume, mounts)
	}

	// Allowed, still named refusals: what no setting gives.
	for _, tc := range []struct{ host, want string }{
		{`"Privileged":true,"PidMode":"host"`, "--pid=host is not available"},
		{`"Privileged":true,"IpcMode":"host"`, "--ipc=host is not available"},
		{`"Privileged":true,"UTSMode":"host"`, "--uts=host is not available"},
		{`"Privileged":true,"UsernsMode":"host"`, "--userns=host is not available"},
		{`"Privileged":true,"CgroupnsMode":"host"`, "--cgroupns=host is not available"},
		{`"Privileged":true,"NetworkMode":"host"`, "--network host is not available"},
		{`"Privileged":true,"DeviceCgroupRules":["c 1:3 rwm"]`, "--device-cgroup-rule is not available"},
		{`"Privileged":true,"DeviceRequests":[{"Count":-1}]`, "--gpus is not available"},
		{`"CapAdd":["NOT_A_CAP"]`, "--cap-add NOT_A_CAP: no such capability"},
		{`"SecurityOpt":["seccomp=/profile.json"]`, "--security-opt seccomp=/profile.json is not available"},
		{`"SecurityOpt":["apparmor=docker-default"]`, "--security-opt apparmor=docker-default is not available"},
		{`"Devices":[{"PathOnHost":"/etc/passwd"}]`, "a device is a path under /dev"},
		{`"Devices":[{"PathOnHost":"/dev/../etc"}]`, "a device is a path under /dev"},
		{`"Devices":[{"PathOnHost":"/dev/fuse","CgroupPermissions":"rwx"}]`, "invalid permissions"},
		{`"Privileged":true,"Binds":["/etc:/etc:ro"]`, ""},
	} {
		_, err := parseDockerConfigWith([]byte(`{"Image":"a","HostConfig":{`+tc.host+`}}`), true)
		if tc.want == "" {
			continue // a bind outside the workspace is openMounts' to refuse
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s allowed: %v, want %q", tc.host, err, tc.want)
		}
	}

	// A request that names no privilege keeps none, and an empty list it
	// sent unmasks nothing.
	spec, err = parseDockerConfigWith([]byte(`{"Image":"a","HostConfig":{"MaskedPaths":[],"ReadonlyPaths":[],"SecurityOpt":["no-new-privileges"],"CapAdd":["CHOWN"]}}`), false)
	if err != nil {
		t.Fatal(err)
	}
	if h := spec.HostConfig; h.Privileged || h.MaskedPaths != nil || h.ReadonlyPaths != nil || h.SecurityOpt != nil || h.Devices != nil || !slices.Equal(h.CapAdd, []string{"CHOWN"}) {
		t.Errorf("an unprivileged create kept privileges: %+v", h)
	}
}

// What an allowed create's privileges become in the CRI config.
func TestConfigurePrivileges(t *testing.T) {
	newConfig := func() *cri.ContainerConfig {
		return &cri.ContainerConfig{Linux: &cri.LinuxContainerConfig{Resources: &cri.LinuxContainerResources{Unified: map[string]string{}},
			SecurityContext: &cri.LinuxContainerSecurityContext{NoNewPrivs: true, Seccomp: &cri.SecurityProfile{ProfileType: cri.SecurityProfile_RuntimeDefault},
				Capabilities: &cri.Capability{DropCapabilities: []string{"ALL"}}}}}
	}
	spec, err := parseDockerConfigWith([]byte(kindNodeCreate), true)
	if err != nil {
		t.Fatal(err)
	}
	c := newConfig()
	if err := spec.configure(c, nil, containerExtras{}); err != nil {
		t.Fatal(err)
	}
	sec := c.Linux.SecurityContext
	if !sec.Privileged || sec.NoNewPrivs || sec.Seccomp.ProfileType != cri.SecurityProfile_Unconfined || !slices.Equal(sec.Capabilities.AddCapabilities, []string{"ALL"}) {
		t.Errorf("a privileged container's security context: %+v", sec)
	}
	for _, d := range c.Devices {
		if !slices.Contains(privilegedHostDevices, d.HostPath) {
			t.Errorf("a privileged container sees the machine's %s", d.HostPath)
		}
	}

	spec, err = parseDockerConfigWith([]byte(`{"Image":"a","HostConfig":{"CapAdd":["NET_ADMIN","SYS_ADMIN"],"SecurityOpt":["no-new-privileges=false","seccomp=unconfined"],
		"Devices":[{"PathOnHost":"/dev/fuse"}]}}`), true)
	if err != nil {
		t.Fatal(err)
	}
	c = newConfig()
	if err := spec.configure(c, nil, containerExtras{}); err != nil {
		t.Fatal(err)
	}
	sec = c.Linux.SecurityContext
	want := append(slices.Clone(defaultContainerCapabilities), "NET_ADMIN", "SYS_ADMIN")
	if sec.Privileged || sec.NoNewPrivs || sec.Seccomp.ProfileType != cri.SecurityProfile_Unconfined || !slices.Equal(sec.Capabilities.AddCapabilities, want) {
		t.Errorf("--cap-add and --security-opt: %+v, want caps %v", sec, want)
	}
	if len(c.Devices) != 1 || c.Devices[0].HostPath != "/dev/fuse" || c.Devices[0].ContainerPath != "/dev/fuse" || c.Devices[0].Permissions != "rwm" {
		t.Errorf("--device /dev/fuse: %+v", c.Devices)
	}
	// --cap-drop ALL then --cap-add: only what is added back.
	if got := containerCapabilities(dockerHost{CapDrop: []string{"ALL"}, CapAdd: []string{"NET_RAW"}}); !slices.Equal(got, []string{"NET_RAW"}) {
		t.Errorf("cap-drop ALL, cap-add NET_RAW: %v", got)
	}
	if got := containerCapabilities(dockerHost{}); !slices.Equal(got, defaultContainerCapabilities) {
		t.Errorf("no cap options: %v", got)
	}
}

// kind's --tmpfs /run and /tmp get Docker's options, for a privileged
// container as for any: noexec, nosuid, nodev (dockerd's own default).
func TestPrivilegedTmpfsKeepsDockerDefaults(t *testing.T) {
	spec, err := parseDockerConfigWith([]byte(kindNodeCreate), true)
	if err != nil {
		t.Fatal(err)
	}
	mounts, err := spec.mounts()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range mounts {
		if m.tmpfs == nil {
			continue
		}
		if got := m.tmpfs.ociOptions(); !slices.Contains(got, "noexec") || !slices.Contains(got, "nosuid") || !slices.Contains(got, "nodev") {
			t.Errorf("tmpfs %s: %v", m.Target, got)
		}
	}
	if o, err := parseDockerTmpfs("exec,size=64m"); err != nil || o.flags&unix.MS_NOEXEC != 0 {
		t.Errorf("--tmpfs /run:exec: %+v %v", o, err)
	}
	// Bind modes: what kind sends, and what the engine does not give.
	for _, tc := range []struct {
		bind string
		ok   bool
	}{
		{"/lib/modules:/lib/modules:ro", true},
		{"/ws/a:/a:rw", true},
		{"/ws/a:/a:rshared", false},
		{"/ws/a:/a:ro,z", false},
	} {
		_, err := (dockerConfig{HostConfig: dockerHost{Binds: []string{tc.bind}}}).mounts()
		if (err == nil) != tc.ok {
			t.Errorf("bind %s: %v, want ok %v", tc.bind, err, tc.ok)
		}
	}
	m := dockerMount{Type: "bind", Source: "/lib/modules", Target: "/lib/modules", ReadOnly: true}
	if kernelModulesBind(dockerConfig{}, m) {
		t.Error("the kernel modules bind is exempt for an unprivileged container")
	}
	privileged := dockerConfig{HostConfig: dockerHost{Privileged: true}}
	if !kernelModulesBind(privileged, m) {
		t.Error("the kernel modules bind is not exempt for a privileged container")
	}
	for _, other := range []dockerMount{
		{Type: "bind", Source: "/lib/modules", Target: "/lib/modules"},
		{Type: "bind", Source: "/lib", Target: "/lib/modules", ReadOnly: true},
		{Type: "bind", Source: "/lib/modules", Target: "/modules", ReadOnly: true},
		{Type: "bind", Source: "/lib/modules/../../etc", Target: "/lib/modules", ReadOnly: true},
	} {
		if kernelModulesBind(privileged, other) {
			t.Errorf("exempt: %+v", other)
		}
	}
}

// Signals as Docker names them, systemd's SIGRTMIN+3 among them.
func TestLinuxSignalNames(t *testing.T) {
	for raw, want := range map[string]unix.Signal{
		"SIGTERM": unix.SIGTERM, "TERM": unix.SIGTERM, "term": unix.SIGTERM, "15": unix.SIGTERM, "9": unix.SIGKILL,
		"SIGRTMIN": 34, "RTMIN": 34, "SIGRTMIN+3": 37, "rtmin+3": 37, "SIGRTMAX": 64, "SIGRTMAX-1": 63, "RTMAX-30": 34, "64": 64,
	} {
		got, ok := linuxSignal(raw)
		if !ok || got != want {
			t.Errorf("%s: %d %v, want %d", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "0", "65", "-1", "SIGNOPE", "SIGRTMIN+31", "SIGRTMAX-31", "SIGRTMIN-1", "SIGRTMAX+1", "RTMIN+", "RTMIN+x", "RTMIN+03"} {
		if got, ok := linuxSignal(raw); ok {
			t.Errorf("%q: %d, want refused", raw, got)
		}
	}
	if sig, err := dockerStopSignal("SIGRTMIN+3"); err != nil || sig != 37 {
		t.Errorf("--stop-signal SIGRTMIN+3: %d %v", sig, err)
	}
	if sig, err := dockerPID1Signal("RTMIN+3"); err != nil || sig != 37 {
		t.Errorf("docker kill -s RTMIN+3: %d %v", sig, err)
	}
}

// A container's cgroup, from a process at its root or below it (systemd
// moves PID 1 to init.scope in its own cgroup namespace).
func TestContainerCgroupRoot(t *testing.T) {
	id := strings.Repeat("ab", 32)
	for cg, want := range map[string]string{
		"/k8s.io/" + id:                                    "/k8s.io/" + id,
		"/k8s.io/" + id + "/init.scope":                    "/k8s.io/" + id,
		"/k8s.io/" + id + "/kubelet.slice/kubelet-x.slice": "/k8s.io/" + id,
		"/mp-job/parent/" + id + "/init.scope":             "/mp-job/parent/" + id,
		"/" + id:                                           "/" + id,
	} {
		if got, ok := containerCgroupRoot(cg, id); !ok || got != want {
			t.Errorf("%s: %q %v, want %q", cg, got, ok, want)
		}
	}
	for _, cg := range []string{"", "/", "/k8s.io/other", "/k8s.io/" + id + "x", "k8s.io/" + id, "/k8s.io/../" + id, "/k8s.io//" + id} {
		if got, ok := containerCgroupRoot(cg, id); ok {
			t.Errorf("%q: %q, want refused", cg, got)
		}
	}
	if _, ok := containerCgroupRoot("/k8s.io/x", ""); ok {
		t.Error("an empty id matched")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "42"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "42", "cgroup"), []byte("0::/k8s.io/"+id+"/init.scope\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := processCgroup(dir, 42, id); err != nil || got != "/k8s.io/"+id {
		t.Errorf("processCgroup: %q %v", got, err)
	}
}

// A network create that asks for IPv6 is answered, on every socket and
// whatever the policy, with words kind reads as "IPv6 is off here": it then
// creates the network IPv4 only, which is answered.
func TestNetworkCreateAnswersIPv6Unavailable(t *testing.T) {
	const kindPrefix = "Cannot read IPv6 setup for bridge"
	s := &dockerEngine{}
	for _, ctx := range []context.Context{
		withCacheOrigin(context.Background(), cacheOrigin{hostFacing: true}),
		withViewer(withCacheOrigin(context.Background(), cacheOrigin{creator: "x"}), "x"),
	} {
		body := `{"Name":"kind","Driver":"bridge","EnableIPv6":true,"IPAM":{"Config":[{"Subnet":"fc00:f853:ccd:e793::/64"}]},"Options":{"com.docker.network.bridge.enable_ip_masquerade":"true","com.docker.network.driver.mtu":"1500"}}`
		err := s.createNetwork(httptest.NewRecorder(), httptest.NewRequest("POST", "/networks/create", strings.NewReader(body)).WithContext(ctx))
		var api apiError
		if !errors.As(err, &api) || api.code != http.StatusBadRequest || !strings.HasPrefix(api.Error(), kindPrefix) {
			t.Errorf("IPv6 network create: %v, want 400 starting %q", err, kindPrefix)
		}
	}
	if !strings.HasPrefix(ipv6UnavailableMessage("kind"), kindPrefix) {
		t.Error(ipv6UnavailableMessage("kind"))
	}
}

// A privileged container's OCI spec gets a cgroup namespace of its own,
// once; one that names another's is refused.
func TestSpecWithPrivilegedAddsCgroupNamespace(t *testing.T) {
	base := `{"ociVersion":"1.2.0","process":{},"linux":{"namespaces":[{"type":"pid"},{"type":"network","path":"/proc/1/ns/net"}],"cgroupsPath":"/k8s.io/x"}}`
	out, err := specWithPrivileged([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Linux struct {
			Namespaces  []map[string]string
			CgroupsPath string
		}
	}
	if err := json.Unmarshal(out, &spec); err != nil {
		t.Fatal(err)
	}
	var cgroups int
	for _, ns := range spec.Linux.Namespaces {
		if ns["type"] == "cgroup" {
			cgroups++
			if ns["path"] != "" {
				t.Errorf("cgroup namespace joins %s", ns["path"])
			}
		}
	}
	if cgroups != 1 || len(spec.Linux.Namespaces) != 3 || spec.Linux.CgroupsPath != "/k8s.io/x" {
		t.Errorf("edited spec: %s", out)
	}
	again, err := specWithPrivileged(out)
	if err != nil || string(again) != string(out) {
		t.Errorf("a second edit changed the spec: %v %s", err, again)
	}
	if _, err := specWithPrivileged([]byte(`{"linux":{"namespaces":[{"type":"cgroup","path":"/proc/1/ns/cgroup"}]}}`)); err == nil {
		t.Error("a privileged container joined another cgroup namespace")
	}
}

// An image's VOLUMEs become a privileged container's anonymous volumes
// (docker:dind's /var/lib/docker), except where the request mounts.
func TestPrivilegedImageVolumes(t *testing.T) {
	info := `{"imageSpec":{"config":{"Volumes":{"/var/lib/docker":{},"/data":{},"relative":{}}}}}`
	vols := imageVolumes(info)
	if !slices.Equal(vols, []string{"/data", "/var/lib/docker"}) {
		t.Fatalf("image volumes %v", vols)
	}
	spec := dockerConfig{HostConfig: dockerHost{Privileged: true, Binds: []string{"/ws/d:/data"}}}
	spec.withImageVolumes(vols)
	if len(spec.AnonymousVolumes) != 1 || len(spec.HostConfig.Mounts) != 1 || spec.HostConfig.Mounts[0].Target != "/var/lib/docker" ||
		spec.HostConfig.Mounts[0].Source != spec.AnonymousVolumes[0] || !anonymousVolumeName(spec.AnonymousVolumes[0]) {
		t.Errorf("privileged: %+v %v", spec.HostConfig.Mounts, spec.AnonymousVolumes)
	}
	plain := dockerConfig{}
	plain.withImageVolumes(vols)
	if len(plain.AnonymousVolumes) != 0 || len(plain.HostConfig.Mounts) != 0 {
		t.Errorf("unprivileged: %+v", plain.HostConfig.Mounts)
	}
}

// The kernel settings a privileged container changed go back once none
// runs; counters and namespaced settings are not kept.
func TestPrivilegedSysctlsRestore(t *testing.T) {
	root := t.TempDir()
	write := func(rel, value string, mode os.FileMode) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(value+"\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("kernel/panic", "0", 0o644)
	write("kernel/panic_on_oops", "0", 0o644)
	write("vm/overcommit_memory", "1", 0o644)
	write("kernel/osrelease", "7.3.5", 0o444)
	write("fs/file-nr", "1 0 9", 0o644)
	write("net/ipv4/ip_forward", "0", 0o644)
	write("kernel/hostname", "machine", 0o644)
	saved := filepath.Join(t.TempDir(), "baseline.json")
	p := recordSysctlBaseline(root, saved)
	for _, k := range []string{"kernel/osrelease", "fs/file-nr", "net/ipv4/ip_forward", "kernel/hostname"} {
		if _, ok := p.baseline[k]; ok {
			t.Errorf("%s is kept", k)
		}
	}
	write("kernel/panic", "10", 0o644)
	write("kernel/panic_on_oops", "1", 0o644)
	write("net/ipv4/ip_forward", "1", 0o644)
	// An engine restarted in the same boot keeps the first baseline.
	if again := recordSysctlBaseline(root, saved); again.baseline["kernel/panic"] != "0" {
		t.Errorf("a restarted engine's baseline: %v", again.baseline)
	}
	if got := p.changed(); len(got) != 2 || got[0] != [3]string{"kernel/panic", "0", "10"} || got[1] != [3]string{"kernel/panic_on_oops", "0", "1"} {
		t.Errorf("changed %v", got)
	}
	p.restore()
	for rel, want := range map[string]string{"kernel/panic": "0", "kernel/panic_on_oops": "0", "vm/overcommit_memory": "1", "net/ipv4/ip_forward": "1"} {
		if b, _ := os.ReadFile(filepath.Join(root, rel)); strings.TrimSpace(string(b)) != want {
			t.Errorf("%s after restore: %q, want %q", rel, b, want)
		}
	}
	var none *privilegedSysctls
	none.restore() // no privileged container has started: nothing to do
}

// A privileged container that names no limit gets none, under either
// defaultLimits; a job's socket still caps it at the job's own.
func TestPrivilegedDefaultLimits(t *testing.T) {
	pol := defaultCachePolicy()
	h := dockerHost{Privileged: true}
	h.applyDefaultLimits(pol)
	if h.CpuQuota != -1 || h.PidsLimit == nil || *h.PidsLimit != unlimitedPids || (machineMemory() > 0 && h.Memory != machineMemory()) {
		t.Errorf("privileged under defaultLimits job: %+v", h)
	}
	plain := dockerHost{}
	plain.applyDefaultLimits(pol)
	if plain.CpuQuota != 0 || plain.PidsLimit != nil || plain.Memory != 0 {
		t.Errorf("unprivileged under defaultLimits job: %+v", plain)
	}
	named := dockerHost{Privileged: true, Memory: 256 << 20, NanoCpus: 2e9}
	named.applyDefaultLimits(pol)
	if named.Memory != 256<<20 || named.CpuQuota != 0 {
		t.Errorf("a privileged container's own limits: %+v", named)
	}
	owner := dockerHost{Memory: 2 << 30, NanoCpus: 2e9}
	h.clampTo(owner.limits())
	got := h.limits()
	if got.memory != 2<<30 || got.pids != jobPids || got.quota <= 0 {
		t.Errorf("privileged child clamped to its owner's limits: %+v", got)
	}
}

// A privileged container's new anonymous volume gets what its image has at
// the path: files with their modes, links, pipes and hard links; a path the
// image has as a link to elsewhere resolves inside the image.
func TestCopyImagePathFillsAVolume(t *testing.T) {
	root, dst := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(root, "var/lib/dpkg/alternatives"), 0o755))
	must(os.WriteFile(filepath.Join(root, "var/lib/dpkg/alternatives/iptables"), []byte("manual\n"), 0o644))
	must(os.WriteFile(filepath.Join(root, "var/suid"), []byte("x"), 0o755))
	must(unix.Chmod(filepath.Join(root, "var/suid"), 0o4755))
	must(os.Link(filepath.Join(root, "var/suid"), filepath.Join(root, "var/suid-link")))
	must(os.Symlink("../etc/passwd", filepath.Join(root, "var/rel")))
	must(unix.Mkfifo(filepath.Join(root, "var/pipe"), 0o600))
	must(os.Mkdir(filepath.Join(root, "var/sticky"), 0o1777))
	must(unix.Chmod(filepath.Join(root, "var/sticky"), 0o1777))
	files, size, err := copyImagePath(root, "/var", dst)
	if err != nil || files != 5 || size != int64(len("manual\n")+1) {
		t.Fatalf("copy: %d files, %d bytes, %v", files, size, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "lib/dpkg/alternatives/iptables")); string(b) != "manual\n" {
		t.Errorf("file content %q", b)
	}
	if st, err := os.Stat(filepath.Join(dst, "suid")); err != nil || st.Mode()&os.ModeSetuid == 0 || st.Mode().Perm() != 0o755 {
		t.Errorf("setuid file: %v %v", st, err)
	}
	var a, b unix.Stat_t
	if unix.Stat(filepath.Join(dst, "suid"), &a) != nil || unix.Stat(filepath.Join(dst, "suid-link"), &b) != nil || a.Ino != b.Ino {
		t.Error("the hard link was copied as a second file")
	}
	if l, err := os.Readlink(filepath.Join(dst, "rel")); err != nil || l != "../etc/passwd" {
		t.Errorf("symlink %q %v", l, err)
	}
	if st, err := os.Lstat(filepath.Join(dst, "pipe")); err != nil || st.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("pipe: %v %v", st, err)
	}
	if st, err := os.Stat(filepath.Join(dst, "sticky")); err != nil || st.Mode()&os.ModeSticky == 0 {
		t.Errorf("sticky directory: %v %v", st, err)
	}
	// /data is a link out of the image: it resolves in the image, where
	// /etc is not, so nothing is copied, and nothing of the machine's.
	must(os.Symlink("/etc", filepath.Join(root, "data")))
	other := t.TempDir()
	if files, _, err := copyImagePath(root, "/data", other); err != nil || files != 0 {
		t.Errorf("a link out of the image: %d files, %v", files, err)
	}
	if files, _, err := copyImagePath(root, "/absent", other); err != nil || files != 0 {
		t.Errorf("a path the image lacks: %d files, %v", files, err)
	}
}

// kind looks its network up with `--filter name=^kind$`: Docker's name filter
// is the name itself or a regular expression found in it.
func TestNetworkNameFilterIsDockers(t *testing.T) {
	for _, c := range []struct {
		value, name string
		want        bool
	}{
		{"^kind$", "kind", true},
		{"^kind$", "kind-2", false},
		{"kind", "my-kind-net", true},
		{"[", "[", true},
		{"[", "x[", false},
		{"^other$", "kind", false},
	} {
		if got := dockerNameFilterMatch(c.value, c.name); got != c.want {
			t.Errorf("name filter %q on %q: %v, want %v", c.value, c.name, got, c.want)
		}
	}
}

// systemd as PID 1 hangs up its console and opens it again; what it writes
// after (kind waits for "Reached target Multi-User System") is still the
// container's output.
func TestTTYOutputOutlivesAHangup(t *testing.T) {
	master, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals here: %v", err)
	}
	if err := unix.IoctlSetPointerInt(master, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetUint32(master, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	pts := "/dev/pts/" + strconv.Itoa(int(n))
	open := func() *os.File {
		f, err := os.OpenFile(pts, os.O_WRONLY|unix.O_NOCTTY, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	if err := unix.SetNonblock(master, true); err != nil {
		t.Fatal(err)
	}
	p := &dockerPID1{tty: true, closed: make(chan struct{}), files: []*os.File{os.NewFile(uintptr(master), "master")}}
	var mu sync.Mutex
	var got strings.Builder
	p.startCopies(func(stream string, data []byte) error {
		mu.Lock()
		defer mu.Unlock()
		got.Write(data)
		return nil
	}, func() {})
	output := func() string {
		mu.Lock()
		defer mu.Unlock()
		return got.String()
	}
	wait := func(want string) {
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(output(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("output %q never had %q", output(), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	first := open()
	first.WriteString("before\n")
	wait("before")
	first.Close() // the hangup: no process has the terminal open
	time.Sleep(300 * time.Millisecond)
	second := open()
	second.WriteString("Reached target multi-user.target - Multi-User System.\n")
	wait("Multi-User System")
	second.Close()
	close(p.closed)
	select {
	case <-p.output.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader did not stop once the generation finished")
	}
	p.files[0].Close()
	if p.err != nil {
		t.Errorf("reader error: %v", p.err)
	}
}
