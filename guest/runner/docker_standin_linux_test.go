package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// buildxBuilderCreate is the create buildx v0.38's docker-container driver
// sends for builder node name (driver/docker-container/driver.go create):
// privileged, an init, restart unless-stopped, its state volume, the
// buildkitd flags setup-buildx-action passes by default, network=host from a
// driver-opt, and the cgroup parent it picks for a cgroupfs daemon. The
// zero-valued fields are the ones the Docker client always sends.
func buildxBuilderCreate(name string) string {
	return `{"Hostname":"","Domainname":"","User":"","AttachStdin":false,"AttachStdout":false,"AttachStderr":false,` +
		`"Tty":false,"OpenStdin":false,"StdinOnce":false,"Env":["BUILDKIT_STEP_LOG_MAX_SIZE=10485760"],` +
		`"Cmd":["--allow-insecure-entitlement","security.insecure","--allow-insecure-entitlement","network.host"],` +
		`"Image":"moby/buildkit:buildx-stable-1","Volumes":null,"WorkingDir":"","Entrypoint":null,"OnBuild":null,"Labels":null,` +
		`"HostConfig":{"Binds":null,"ContainerIDFile":"","LogConfig":{"Type":"","Config":null},"NetworkMode":"host",` +
		`"PortBindings":null,"RestartPolicy":{"Name":"unless-stopped","MaximumRetryCount":0},"AutoRemove":false,` +
		`"VolumeDriver":"","VolumesFrom":null,"ConsoleSize":[0,0],"CapAdd":null,"CapDrop":null,"CgroupnsMode":"",` +
		`"Dns":null,"DnsOptions":null,"DnsSearch":null,"ExtraHosts":null,"GroupAdd":null,"IpcMode":"","Cgroup":"",` +
		`"Links":null,"OomScoreAdj":0,"PidMode":"","Privileged":true,"PublishAllPorts":false,"ReadonlyRootfs":false,` +
		`"SecurityOpt":null,"UTSMode":"","UsernsMode":"","ShmSize":0,"Isolation":"","CpuShares":0,"Memory":0,"NanoCpus":0,` +
		`"CgroupParent":"/docker/buildx","BlkioWeight":0,"CpuPeriod":0,"CpuQuota":0,"CpusetCpus":"","CpusetMems":"",` +
		`"Devices":null,"DeviceCgroupRules":null,"DeviceRequests":null,"MemoryReservation":0,"MemorySwap":0,` +
		`"OomKillDisable":null,"PidsLimit":null,"Ulimits":null,` +
		`"Mounts":[{"Type":"volume","Source":"` + name + `_state","Target":"/var/lib/buildkit"}],"MaskedPaths":null,"ReadonlyPaths":null,"Init":true},` +
		`"NetworkingConfig":{"EndpointsConfig":null}}`
}

// A buildx builder's create is served as an unprivileged, offline container
// of the image it names, with nothing of the job's mounted, no capabilities
// and no dependency caches; the same create under any other name is refused
// for --privileged, by that name.
func TestStandInServesABuildxBuilderUnprivileged(t *testing.T) {
	const name = "buildx_buildkit_builder-6d9f0"
	body, kind := standInCreate(name, []byte(buildxBuilderCreate(name)))
	if kind != standInBuildkitd {
		t.Fatalf("buildx builder create served as %q", kind)
	}
	spec, err := parseDockerConfig(body)
	if err != nil {
		t.Fatalf("the stand-in's create was refused: %v", err)
	}
	h := spec.HostConfig
	if mounts, _ := spec.mounts(); len(mounts) != 0 || len(h.Binds) != 0 {
		t.Errorf("a stand-in mounts %v %v", mounts, h.Binds)
	}
	if h.NetworkMode != "none" || !slices.Equal(h.CapDrop, []string{"ALL"}) || len(h.PortBindings) != 0 {
		t.Errorf("stand-in host configuration %+v", h)
	}
	var raw struct{ HostConfig map[string]any }
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	for _, option := range []string{"Privileged", "Init", "RestartPolicy", "CgroupParent", "Mounts", "UsernsMode", "DeviceRequests"} {
		if _, kept := raw.HostConfig[option]; kept {
			t.Errorf("the stand-in kept %s", option)
		}
	}
	if spec.Labels[standInLabel] != standInBuildkitd || spec.Labels["io.micropod.cache"] != "off" {
		t.Errorf("stand-in labels %v", spec.Labels)
	}
	if spec.Image != "moby/buildkit:buildx-stable-1" || !slices.Equal(spec.Env, []string{"BUILDKIT_STEP_LOG_MAX_SIZE=10485760"}) {
		t.Errorf("stand-in image and environment %q %v", spec.Image, spec.Env)
	}
	// A job's own labels stay, a cache selection does not.
	withLabels := strings.Replace(buildxBuilderCreate(name), `"Labels":null`, `"Labels":{"mine":"x","io.micropod.cache":"go"}`, 1)
	body, _ = standInCreate(name, []byte(withLabels))
	if spec, err = parseDockerConfig(body); err != nil || spec.Labels["mine"] != "x" || spec.Labels["io.micropod.cache"] != "off" {
		t.Errorf("labels %v %v", spec.Labels, err)
	}

	for _, other := range []string{"app", "buildx_buildkit_", "my_buildx_buildkit_x0"} {
		body, kind := standInCreate(other, []byte(buildxBuilderCreate(other)))
		if kind != "" {
			t.Errorf("%q served as a stand-in", other)
		}
		if _, err := parseDockerConfig(body); err == nil || !strings.Contains(err.Error(), "--privileged is not available") {
			t.Errorf("%q: %v", other, err)
		}
	}
	// Unprivileged, a builder name is an ordinary container.
	unprivileged := strings.Replace(buildxBuilderCreate(name), `"Privileged":true`, `"Privileged":false`, 1)
	if _, kind := standInCreate(name, []byte(unprivileged)); kind != "" {
		t.Errorf("an unprivileged create served as %q", kind)
	}
}

// A stand-in drops every HostConfig option that would give it a mount, a
// network name or a process setting of the job's: what docker-api-routes
// made the engine accept for other containers (VolumesFrom, Links,
// ExtraHosts, Dns*, GroupAdd, ShmSize, OomScoreAdj) as much as what a
// builder's create sends. With VolumesFrom kept, a stand-in mounted the
// named container's volumes and binds (resolveVolumesFrom runs after the
// rewrite); with Links kept, its start on network none failed.
func TestAStandInKeepsNoMountOrNetworkOptionOfTheJob(t *testing.T) {
	const name = "buildx_buildkit_builder0"
	extra := strings.NewReplacer(
		`"VolumesFrom":null`, `"VolumesFrom":["job-child"]`,
		`"Links":null`, `"Links":["job-db:db"]`,
		`"ExtraHosts":null`, `"ExtraHosts":["registry:10.0.0.9"]`,
		`"Dns":null`, `"Dns":["10.0.0.53"]`,
		`"DnsOptions":null`, `"DnsOptions":["ndots:1"]`,
		`"DnsSearch":null`, `"DnsSearch":["corp.example"]`,
		`"GroupAdd":null`, `"GroupAdd":["docker"]`,
		`"ShmSize":0`, `"ShmSize":1073741824`,
		`"OomScoreAdj":0`, `"OomScoreAdj":-500`,
	).Replace(buildxBuilderCreate(name))
	for _, kind := range []string{"builder", "binfmt"} {
		create, standIn := extra, standInBuildkitd
		if kind == "binfmt" {
			create, standIn = strings.Replace(extra, `"Image":"moby/buildkit:buildx-stable-1"`, `"Image":"tonistiigi/binfmt"`, 1), standInBinfmt
		}
		at := name
		if kind == "binfmt" {
			at = ""
		}
		body, got := standInCreate(at, []byte(create))
		if got != standIn {
			t.Fatalf("%s: served as %q", kind, got)
		}
		var raw struct{ HostConfig map[string]any }
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatal(err)
		}
		for _, option := range []string{"VolumesFrom", "Links", "ExtraHosts", "Dns", "DnsOptions", "DnsSearch", "GroupAdd", "ShmSize", "OomScoreAdj"} {
			if v, kept := raw.HostConfig[option]; kept {
				t.Errorf("%s: the stand-in kept %s %v", kind, option, v)
			}
		}
		spec, err := parseDockerConfig(body)
		if err != nil {
			t.Fatalf("%s: the stand-in's create was refused: %v", kind, err)
		}
		if h := spec.HostConfig; len(h.VolumesFrom) != 0 || len(h.Links) != 0 || len(h.ExtraHosts) != 0 || h.ShmSize != 0 || h.OomScoreAdj != 0 {
			t.Errorf("%s: stand-in host configuration %+v", kind, h)
		}
	}
}

// tonistiigi/binfmt from any registry or mirror, by tag or digest, is
// served; another image named binfmt is not.
func TestStandInRecognisesBinfmt(t *testing.T) {
	for image, want := range map[string]string{
		"tonistiigi/binfmt":                      standInBinfmt,
		"docker.io/tonistiigi/binfmt:latest":     standInBinfmt,
		"mirror.gcr.io/tonistiigi/binfmt:latest": standInBinfmt,
		"tonistiigi/binfmt:qemu-v10.2.3@sha256:400a4873b838d1b89194d982c45e5fb3cda4593fbfd7e08a02e76b03b21166f0": standInBinfmt,
		"example/binfmt":             "",
		"tonistiigi/binfmt-dev":      "",
		"multiarch/qemu-user-static": "",
	} {
		// As `docker run --rm --privileged IMAGE --install all` sends it.
		create := `{"Image":"` + image + `","Cmd":["--install","all"],"AttachStdout":true,"AttachStderr":true,` +
			`"HostConfig":{"Privileged":true,"AutoRemove":true,"NetworkMode":"default"},"NetworkingConfig":{"EndpointsConfig":{"default":{}}}}`
		body, kind := standInCreate("", []byte(create))
		if kind != want {
			t.Errorf("%s served as %q, want %q", image, kind, want)
			continue
		}
		spec, err := parseDockerConfig(body)
		if want == "" {
			if err == nil || !strings.Contains(err.Error(), "--privileged is not available") {
				t.Errorf("%s: %v", image, err)
			}
			continue
		}
		if err != nil || !spec.HostConfig.AutoRemove || spec.HostConfig.NetworkMode != "none" || len(spec.Endpoints) != 0 || !slices.Equal(spec.Cmd, []string{"--install", "all"}) {
			t.Errorf("%s: %+v %v", image, spec, err)
		}
	}
}

// What would give a container more of the shared kernel is refused, naming
// the option; what every container already has is accepted.
func TestPrivilegeOptionsAreRefusedByName(t *testing.T) {
	for hostConfig, want := range map[string]string{
		`{"Privileged":true}`:                         "--privileged is not available",
		`{"CapAdd":["NET_ADMIN","CHOWN"]}`:            "--cap-add NET_ADMIN is not available",
		`{"CapAdd":["SYS_PTRACE"]}`:                   "--cap-add SYS_PTRACE is not available",
		`{"CapAdd":["CAP_NET_ADMIN"]}`:                "--cap-add NET_ADMIN is not available",
		`{"CapAdd":["ALL"]}`:                          "--cap-add ALL is not available",
		`{"SecurityOpt":["seccomp=unconfined"]}`:      "--security-opt seccomp=unconfined is not available",
		`{"SecurityOpt":["apparmor:unconfined"]}`:     "--security-opt apparmor:unconfined is not available",
		`{"SecurityOpt":["no-new-privileges=false"]}`: "--security-opt no-new-privileges=false is not available",
		`{"Devices":[{"PathOnHost":"/dev/kvm","PathInContainer":"/dev/kvm","CgroupPermissions":"rwm"}]}`: "--device /dev/kvm is not available",
		`{"DeviceRequests":[{"Driver":"","Count":-1,"Capabilities":[["gpu"]]}]}`:                         "--gpus is not available",
		`{"CapAdd":["CHOWN","cap_setuid"],"SecurityOpt":["no-new-privileges"]}`:                          "",
		`{"SecurityOpt":["no-new-privileges:true"],"Privileged":false,"CapAdd":null,"Devices":[]}`:       "",
	} {
		_, err := parseDockerConfig([]byte(`{"Image":"alpine","HostConfig":` + hostConfig + `}`))
		switch {
		case want == "" && err != nil:
			t.Errorf("%s refused: %v", hostConfig, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: %v, want %q", hostConfig, err, want)
		}
	}
}

// --cap-add of capabilities every container has: alone it changes nothing,
// after --cap-drop ALL it keeps those (compose's cap_drop: [ALL] with cap_add:
// [CHOWN, SETGID, SETUID], as a hardened postgres or nginx service has), as
// Docker does.
func TestCapDropAllKeepsTheCapabilitiesCapAddNames(t *testing.T) {
	added := func(hostConfig string) []string {
		t.Helper()
		spec, err := parseDockerConfig([]byte(`{"Image":"postgres:17","HostConfig":` + hostConfig + `}`))
		if err != nil {
			t.Fatalf("%s refused: %v", hostConfig, err)
		}
		_, cfg, err := config("x", t.TempDir(), "img", job{Trust: "trusted"})
		if err == nil {
			err = spec.configure(cfg, nil, containerExtras{})
		}
		if err != nil {
			t.Fatal(err)
		}
		caps := cfg.GetLinux().GetSecurityContext().GetCapabilities()
		if !slices.Equal(caps.GetDropCapabilities(), []string{"ALL"}) {
			t.Errorf("%s: drops %v", hostConfig, caps.GetDropCapabilities())
		}
		return caps.GetAddCapabilities()
	}
	for hostConfig, want := range map[string][]string{
		`{"CapDrop":["ALL"],"CapAdd":["CHOWN","SETGID","SETUID"]}`:        {"CHOWN", "SETGID", "SETUID"},
		`{"CapDrop":["all"],"CapAdd":["CAP_SETUID","cap_chown","CHOWN"]}`: {"CHOWN", "SETUID"},
		`{"CapDrop":["ALL"]}`:  nil,
		`{"CapAdd":["CHOWN"]}`: defaultContainerCapabilities,
		`{}`:                   defaultContainerCapabilities,
	} {
		if got := added(hostConfig); !slices.Equal(got, want) {
			t.Errorf("%s: adds %v, want %v", hostConfig, got, want)
		}
	}
}

// Two jobs that run at once name their builders alike (a workflow's own
// builder name: setup-buildx-action's name with cleanup false), and buildx
// uses the container its inspect finds by that name, or after a create's
// conflict, as its own: each job's create of buildx_buildkit_<name>0 makes
// the job's own builder, which its own socket alone finds by that name; the
// host's socket finds only its own builder by it, and a job's by its ID.
// Within a socket, and for any other container, a name is still taken once.
func TestEachJobsBuilderNameIsItsOwn(t *testing.T) {
	needRoot(t)
	if err := os.MkdirAll(filepath.Join(engineRoot, "containers"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, owner, _, other, _ := delegatedFixture(t)
	imageID := healthConfigDigest([]byte("{}"))
	s.node = node{images: dockerHealthTestImages{id: imageID}, imageStore: dockerHealthTestImageStore{}}
	s.healthImages = dockerImageHealthCache{byID: map[string]dockerImageHealth{imageID: {}}}
	const name = "buildx_buildkit_shorted-builder0"
	// As the create route makes it (docker_http_linux.go).
	create := func(ctx context.Context, name, body string) (*dockerContainer, error) {
		t.Helper()
		b, kind := standInCreate(name, []byte(body))
		spec, err := parseDockerConfig(b)
		if err != nil {
			t.Fatal(err)
		}
		spec.standIn = kind
		c, err := s.createFor(ctx, spec, name, nil)
		if c != nil {
			t.Cleanup(func() { os.RemoveAll(c.dir()) })
		}
		return c, err
	}
	jobA := withViewer(withCacheOrigin(context.Background(), cacheOrigin{creator: owner.ID}), owner.ID)
	jobB := withViewer(withCacheOrigin(context.Background(), cacheOrigin{creator: other.ID}), other.ID)
	host := context.Background()
	a, err := create(jobA, name, buildxBuilderCreate(name))
	if err != nil {
		t.Fatalf("job A's builder: %v", err)
	}
	b, err := create(jobB, name, buildxBuilderCreate(name))
	if err != nil {
		t.Fatalf("job B's builder of the same name: %v", err)
	}
	if a.StandIn != standInBuildkitd || b.StandIn != standInBuildkitd || a.ID == b.ID {
		t.Fatalf("builders %+v %+v", a.dockerRecord, b.dockerRecord)
	}
	for _, by := range []struct {
		ctx  context.Context
		want *dockerContainer
	}{{jobA, a}, {jobB, b}} {
		if got, err := s.lookupFor(by.ctx, name); err != nil || got != by.want {
			t.Errorf("%s by name on its job's socket: %v %v", name, got, err)
		}
	}
	// The host's socket names the jobs' builders by their IDs: by the name, a
	// buildx on the host finds none, and makes its own.
	if got, err := s.lookupFor(host, name); apiCode(err) != http.StatusNotFound {
		t.Errorf("%s by name on the host's socket: %v %v, want 404", name, got, err)
	}
	for _, c := range []*dockerContainer{a, b} {
		if got, err := s.lookupFor(host, c.ID[:12]); err != nil || got != c {
			t.Errorf("a job's builder by its ID on the host's socket: %v %v", got, err)
		}
	}
	if _, err := create(jobA, name, buildxBuilderCreate(name)); apiCode(err) != http.StatusConflict || !strings.Contains(err.Error(), a.ID) {
		t.Errorf("job A's second builder of its name: %v, want 409 naming its own", err)
	}
	if _, err := create(host, name, `{"Image":"alpine","Labels":{"io.micropod.cache":"off"}}`); apiCode(err) != http.StatusConflict {
		t.Errorf("the host's container of a job's builder name: %v, want 409", err)
	}
	mine, err := create(host, name, buildxBuilderCreate(name))
	if err != nil {
		t.Fatalf("the host's builder of the same name: %v", err)
	}
	if got, err := s.lookupFor(host, name); err != nil || got != mine {
		t.Errorf("%s by name on the host's socket: %v %v, want its own", name, got, err)
	}
	if _, err := create(host, name, buildxBuilderCreate(name)); apiCode(err) != http.StatusConflict || !strings.Contains(err.Error(), mine.ID) {
		t.Errorf("the host's second builder of its name: %v, want 409 naming its own", err)
	}
	if got, err := s.lookupFor(jobA, name); err != nil || got != a {
		t.Errorf("%s by name on job A's socket: %v %v", name, got, err)
	}
	// Any other container's name is the machine's.
	const plain = "buildx_buildkit_plain0"
	if _, err := create(jobA, plain, buildxBuilderCreate(plain)); err != nil {
		t.Fatal(err)
	}
	if _, err := create(jobB, plain, `{"Image":"alpine","Labels":{"io.micropod.cache":"off"}}`); apiCode(err) != http.StatusConflict ||
		!strings.Contains(err.Error(), "another job's") {
		t.Errorf("job B's ordinary container of job A's builder name: %v, want 409", err)
	}
}

// binfmt's answers on a machine that runs linux/arm64 and, through its own
// emulator, linux/amd64: nothing is registered or removed; a platform the
// machine runs installs as OK, one it cannot run fails naming it, and
// --install all lists what it skips.
func TestBinfmtAnswersFromTheMachinesEmulators(t *testing.T) {
	platforms, emulators := []string{"linux/arm64", "linux/amd64"}, []string{binfmtEntryName}
	status := func(t *testing.T, out string) []string {
		t.Helper()
		var got struct{ Supported, Emulators []string }
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &got); err != nil {
			t.Fatalf("status %q: %v", out, err)
		}
		if !slices.Equal(got.Emulators, emulators) {
			t.Errorf("emulators %v", got.Emulators)
		}
		return got.Supported
	}
	out, errOut, code := binfmtAnswer([]string{"--version"}, platforms, emulators)
	if code != 0 || !strings.HasPrefix(out, "binfmt/") || errOut != "" {
		t.Errorf("--version: %q %q %d", out, errOut, code)
	}
	// setup-qemu-action's "Extracting available platforms": the status alone.
	out, errOut, code = binfmtAnswer(nil, platforms, emulators)
	if code != 0 || errOut != "" || !slices.Equal(status(t, out), platforms) {
		t.Errorf("status: %q %q %d", out, errOut, code)
	}
	for _, args := range [][]string{{"--install", "amd64"}, {"--install=linux/amd64,linux/arm64"}, {"-install", "x86_64"}, {"/usr/bin/binfmt", "--install", "arm64"}} {
		out, errOut, code := binfmtAnswer(args, platforms, emulators)
		if code != 0 || !strings.Contains(errOut, "OK") || strings.Contains(errOut, "cannot") || !slices.Equal(status(t, out), platforms) {
			t.Errorf("%v: %q %q %d", args, out, errOut, code)
		}
	}
	out, errOut, code = binfmtAnswer([]string{"--install", "all"}, platforms, emulators)
	if code != 0 || !strings.Contains(errOut, "installing: amd64 OK") || !strings.Contains(errOut, "installing: riscv64 skipped") || !slices.Equal(status(t, out), platforms) {
		t.Errorf("--install all: %q %q %d", out, errOut, code)
	}
	out, errOut, code = binfmtAnswer([]string{"--install", "arm64,riscv64"}, platforms, emulators)
	if code != 1 || !strings.Contains(errOut, "installing: riscv64 cannot register an emulator") || !strings.Contains(errOut, "linux/arm64 and linux/amd64") {
		t.Errorf("--install riscv64: %q %q %d", out, errOut, code)
	}
	out, errOut, code = binfmtAnswer([]string{"--uninstall", "qemu-*"}, platforms, emulators)
	if code != 0 || !strings.Contains(errOut, "left in place") || !slices.Equal(status(t, out), platforms) {
		t.Errorf("--uninstall: %q %q %d", out, errOut, code)
	}
	// Without emulation linux/amd64 is a platform the machine cannot run.
	_, errOut, code = binfmtAnswer([]string{"--install", "amd64"}, []string{"linux/arm64"}, []string{})
	if code != 1 || !strings.Contains(errOut, "runs linux/arm64 only") {
		t.Errorf("--install amd64 without emulation: %q %d", errOut, code)
	}
}

func TestBuilderExecKinds(t *testing.T) {
	for cmd, want := range map[string]string{
		"buildctl dial-stdio":                       builderDialStdio,
		"/usr/bin/buildctl dial-stdio":              builderDialStdio,
		"buildctl --addr unix:///x.sock dial-stdio": builderDialStdio,
		"buildctl --debug dial-stdio":               builderDialStdio,
		"buildctl debug workers":                    builderWorkers,
		"buildctl debug workers -v":                 builderWorkers,
		"buildkitd --version":                       builderVersion,
		"buildkitd -v":                              builderVersion,
		"buildctl build --frontend dockerfile.v0":   "",
		"buildctl debug info":                       "",
		"buildkitd":                                 "",
		"sh -c buildctl dial-stdio":                 "",
		"cat /etc/buildkit/buildkitd.toml":          "",
	} {
		if got := builderExecKind(strings.Fields(cmd)); got != want {
			t.Errorf("%q: %q, want %q", cmd, got, want)
		}
	}
}

// A stand-in's console runs the launcher in the stand-in's mode instead of
// the image's command (buildkitd and its flags).
func TestStandInConsoleRunsTheLauncher(t *testing.T) {
	p, err := newDockerPID1(t.TempDir(), dockerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.listener.Close() })
	c := &dockerContainer{dockerRecord: dockerRecord{StandIn: standInBuildkitd,
		Config: dockerConfig{Image: "moby/buildkit:buildx-stable-1", Cmd: []string{"--allow-insecure-entitlement", "security.insecure"}}}}
	p.command = standInArgv(c)
	raw, err := p.spec([]byte(`{"process":{"args":["buildkitd","--allow-insecure-entitlement","security.insecure"],"env":["PATH=/usr/bin"]},` +
		`"mounts":[{"destination":"/dev","type":"tmpfs","source":"tmpfs"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Process struct{ Args []string }
		Mounts  []struct{ Destination, Source string }
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	launch := "/dev/.micropod-" + filepath.Base(p.dir) + "/launch"
	args := spec.Process.Args
	if len(args) < 7 || args[0] != launch || args[1] != dockerPID1Command || args[4] != launch || args[5] != standInCommand || args[6] != "idle" ||
		slices.Contains(args, "buildkitd") || slices.Contains(args, "security.insecure") {
		t.Fatalf("stand-in process %q", args)
	}
	binfmt := &dockerContainer{dockerRecord: dockerRecord{StandIn: standInBinfmt, Config: dockerConfig{Cmd: []string{"--install", "riscv64"}}}}
	if argv := standInArgv(binfmt); len(argv) != 5 || argv[0] != standInCommand || argv[1] != "print" || argv[2] != "1" || !strings.Contains(argv[4], "riscv64") {
		t.Fatalf("binfmt stand-in %q", argv)
	}
}

// The launcher inside a stand-in: print writes its answer and exits with its
// code; idle runs until it is told to stop, and exits 0.
func TestStandInLauncher(t *testing.T) {
	if mode := os.Getenv("MICROPOD_TEST_STAND_IN"); mode != "" {
		var args []string
		if err := json.Unmarshal([]byte(mode), &args); err != nil {
			os.Exit(126)
		}
		os.Exit(runStandIn(args))
	}
	run := func(args ...string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestStandInLauncher$")
		encoded, _ := json.Marshal(args)
		cmd.Env = append(os.Environ(), "MICROPOD_TEST_STAND_IN="+string(encoded))
		return cmd
	}
	var stdout, stderr strings.Builder
	cmd := run("print", "3", "{\"supported\":[]}\n", "installing: riscv64 cannot\n")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 || stdout.String() != "{\"supported\":[]}\n" || stderr.String() != "installing: riscv64 cannot\n" {
		t.Fatalf("print: %v %q %q", err, stdout.String(), stderr.String())
	}
	idle := run("idle", "serving")
	out, err := idle.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := idle.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "serving\n" {
		t.Fatalf("idle said %q: %v", line, err)
	}
	exited := waitCmd(idle)
	select {
	case <-time.After(300 * time.Millisecond):
	case <-exited:
		t.Fatal("idle stand-in exited on its own")
	}
	if err := idle.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("idle stand-in after SIGTERM: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("idle stand-in did not stop on SIGTERM")
	}
}

func waitCmd(cmd *exec.Cmd) <-chan error {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return done
}

// builderExecHarness is an engine with a buildx builder stand-in running in
// viewer's family, in front of the fake buildkitd.
type builderExecHarness struct {
	*proxyHarness
	builder *dockerContainer
}

func newBuilderExecHarness(t *testing.T, viewer string) *builderExecHarness {
	t.Helper()
	h := newProxyHarness(t)
	h.engine.execs = map[string]*dockerExec{}
	h.engine.cachePolicy = policyLoader{path: filepath.Join(t.TempDir(), "absent.json")}
	builder := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("e", 64), Name: "buildx_buildkit_builder-1f0", RuntimeID: "cri-builder",
		Phase: "running", StandIn: standInBuildkitd, CreatedBy: viewer, Config: dockerConfig{Image: "moby/buildkit:buildx-stable-1"}}}
	h.engine.containers = map[string]*dockerContainer{builder.ID: builder}
	if viewer != "" {
		h.engine.containers[viewer] = &dockerContainer{dockerRecord: dockerRecord{ID: viewer,
			Cache: &cachePlan{Scope: "default", ReadOnly: true, Trust: trustUntrusted, TrustFrom: trustFromLabel}}}
	}
	return &builderExecHarness{proxyHarness: h, builder: builder}
}

// exec creates cmd in the builder and starts it as buildx does (attached,
// Upgrade: tcp) through a socket whose requests are viewer's.
func (h *builderExecHarness) exec(t *testing.T, viewer string, cmd ...string) (id string, conn *net.UnixConn, frames *bufio.Reader, done <-chan error) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"Cmd": cmd, "AttachStdin": true, "AttachStdout": true, "AttachStderr": true})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/containers/"+h.builder.ID+"/exec", strings.NewReader(string(body)))
	if err := h.engine.createExec(w, r, h.builder); err != nil || w.Code != http.StatusCreated {
		t.Fatalf("exec create %d: %v", w.Code, err)
	}
	var created struct{ Id string }
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	id = created.Id
	finished := make(chan error, 1)
	sock := filepath.Join(h.dir, id[:8]+".exec.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finished <- h.engine.exec(w, r.WithContext(withViewer(r.Context(), viewer)), id+"/start")
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	conn, err = net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := fmt.Fprintf(conn, "POST /exec/%s/start HTTP/1.1\r\nHost: docker\r\nContent-Type: application/json\r\nContent-Length: 2\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n{}", id); err != nil {
		t.Fatal(err)
	}
	frames = bufio.NewReader(conn)
	resp, err := http.ReadResponse(frames, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Content-Type") != "application/vnd.docker.multiplexed-stream" {
		t.Fatalf("exec start: %v %v", resp, err)
	}
	return id, conn, frames, finished
}

// stdoutConn is a dial-stdio exec's stream as buildx's demuxConn makes it a
// connection: writes go to stdin as they are, reads are the stdout frames.
type stdoutConn struct {
	*net.UnixConn
	frames *bufio.Reader
	rest   []byte
}

func (c *stdoutConn) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		var header [8]byte
		if _, err := io.ReadFull(c.frames, header[:]); err != nil {
			return 0, err
		}
		payload := make([]byte, binary.BigEndian.Uint32(header[4:]))
		if _, err := io.ReadFull(c.frames, payload); err != nil {
			return 0, err
		}
		if header[0] == 1 {
			c.rest = payload
		}
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

// `buildctl dial-stdio` in a builder stand-in is the caller's BuildKit
// connection through the engine's proxy: its Solve is rewritten and its
// cache mounts namespaced as on the caller's /grpc, a build that is not its
// own is not there, and the exec ends with exit 0 when buildx closes it.
func TestABuilderStandInsDialStdioIsTheCallersBuildkit(t *testing.T) {
	viewer := strings.Repeat("b", 64)
	h := newBuilderExecHarness(t, viewer)
	old := buildkitRefWait
	buildkitRefWait = 200 * time.Millisecond
	t.Cleanup(func() { buildkitRefWait = old })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// The host's own build, which the job's builder must not reach.
	if _, err := control.NewControlClient(h.client(t)).Solve(ctx, &control.SolveRequest{Ref: "host-build"}); err != nil {
		t.Fatal(err)
	}

	id, conn, frames, done := h.exec(t, viewer, "buildctl", "dial-stdio")
	_ = conn.SetDeadline(time.Time{})
	var dialed bool
	cc, err := grpc.NewClient("passthrough:///buildx", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			if dialed {
				return nil, errors.New("one exec, one connection")
			}
			dialed = true
			return &stdoutConn{UnixConn: conn, frames: frames}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	bk := control.NewControlClient(cc)
	workers, err := bk.ListWorkers(ctx, &control.ListWorkersRequest{})
	if err != nil || len(workers.GetRecord()) != 1 {
		t.Fatalf("ListWorkers through dial-stdio: %v %v", workers, err)
	}
	if _, err := bk.Solve(ctx, &control.SolveRequest{Ref: "job-build", Frontend: "dockerfile.v0", FrontendAttrs: map[string]string{"filename": "Dockerfile"},
		Exporters: []*control.Exporter{{Type: "image", Attrs: map[string]string{"name": "registry.test/app:1", "push": "true"}}}}); err != nil {
		t.Fatal(err)
	}
	h.up.mu.Lock()
	solved := h.up.solve
	h.up.mu.Unlock()
	if solved.GetRef() != "job-build" || solved.GetFrontendAttrs()[buildCacheMountNS] != untrustedBuildCaches {
		t.Errorf("the untrusted job's build reached buildkitd as %+v", solved)
	}
	// A builder's pushed image stays in the builder, as a builder container's
	// own buildkitd keeps it.
	if exporters := solved.GetExporters(); len(exporters) != 1 || exporters[0].Attrs["store"] != "false" || exporters[0].Attrs["push"] != "true" {
		t.Errorf("the push reached buildkitd as %v", exporters)
	}
	if stream, err := bk.Status(ctx, &control.StatusRequest{Ref: "host-build"}); err == nil {
		if _, err = stream.Recv(); status.Code(err) != codes.NotFound {
			t.Errorf("the job's builder read the host's build: %v", err)
		}
	}
	if running, _, _ := testExecInspect(t, h.engine, id); !running {
		t.Error("dial-stdio is not running while buildx is connected")
	}
	cc.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dial-stdio did not end when buildx closed its connection")
	}
	if running, code, _ := testExecInspect(t, h.engine, id); running || code != 0 {
		t.Errorf("dial-stdio after buildx closed: running=%v exit=%d", running, code)
	}
}

// The commands buildx runs while it boots and inspects a builder answer from
// the machine's buildkitd; any other command is the container's own.
func TestABuilderStandInsWorkersAndVersion(t *testing.T) {
	h := newBuilderExecHarness(t, "")
	read := func(frames *bufio.Reader) (stdout, stderr string) {
		for {
			var header [8]byte
			if _, err := io.ReadFull(frames, header[:]); err != nil {
				return
			}
			payload := make([]byte, binary.BigEndian.Uint32(header[4:]))
			if _, err := io.ReadFull(frames, payload); err != nil {
				return
			}
			if header[0] == 1 {
				stdout += string(payload)
			} else {
				stderr += string(payload)
			}
		}
	}
	id, _, frames, done := h.exec(t, "", "buildctl", "debug", "workers")
	out, errOut := read(frames)
	testExecHandlerDone(t, done)
	if fields := strings.Fields(out); !slices.Equal(fields, []string{"ID", "PLATFORMS", "w0", "linux/arm64,linux/amd64"}) || errOut != "" {
		t.Errorf("buildctl debug workers: %q %q", out, errOut)
	}
	if running, code, _ := testExecInspect(t, h.engine, id); running || code != 0 {
		t.Errorf("debug workers: running=%v exit=%d", running, code)
	}
	id, _, frames, done = h.exec(t, "", "buildkitd", "--version")
	out, _ = read(frames)
	testExecHandlerDone(t, done)
	// buildx's Version reads the third of four fields.
	if fields := strings.Fields(out); len(fields) != 4 || fields[2] != "v0.34.1" {
		t.Errorf("buildkitd --version: %q", out)
	}
	if _, code, _ := testExecInspect(t, h.engine, id); code != 0 {
		t.Errorf("buildkitd --version exit %d", code)
	}

	// Without BuildKit the boot probe fails, as buildx's wait expects.
	h.engine.buildkitSocket = filepath.Join(h.dir, "absent.sock")
	id, _, frames, done = h.exec(t, "", "buildctl", "debug", "workers")
	_, errOut = read(frames)
	testExecHandlerDone(t, done)
	if _, code, _ := testExecInspect(t, h.engine, id); code != 1 || !strings.Contains(errOut, "list BuildKit workers") {
		t.Errorf("debug workers without buildkitd: exit %d %q", code, errOut)
	}
	if err := (&dockerEngine{}).standInUnavailable(standInBuildkitd); err == nil {
		t.Error("a builder stand-in was accepted on an engine without BuildKit")
	}
}
