package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/distribution/reference"
	control "github.com/moby/buildkit/api/services/control"
	"golang.org/x/sys/unix"
)

// Privileged containers a job asks for, and what the engine gives instead.
//
// Every job's containers share this machine's kernel, so no container gets
// --privileged, an added capability, a device or a weaker security profile:
// each would reach the other jobs and the machine (docker_config_linux.go
// refuses them, naming the option). Two privileged containers are what CI
// tooling asks for to do something the machine already does, and the engine
// serves those itself, as stand-ins:
//
//   - A BuildKit builder of buildx's docker-container driver (docker buildx
//     create --driver docker-container, docker/setup-buildx-action with its
//     defaults): buildx creates buildx_buildkit_<node> from moby/buildkit,
//     privileged, with buildkitd as its command, and talks to it by exec:
//     `buildctl debug workers` until it answers, then `buildctl dial-stdio`,
//     whose stdin and stdout carry BuildKit's gRPC connection. The engine
//     creates that container unprivileged, offline, with nothing of the job's
//     mounted and no capabilities, running the engine's own idle launcher
//     instead of buildkitd, and serves those execs itself: dial-stdio reaches
//     the machine's buildkitd through the same proxy as the Docker socket's
//     /grpc (serveBuildkitConn), so a build there is the caller's under the
//     same rules (its own builds only, its family's cache-mount namespace,
//     its image names). inspect, start, stop, logs, rm and docker cp work as
//     on any container.
//   - tonistiigi/binfmt (docker/setup-qemu-action, or a script that
//     registers QEMU itself) registers emulators in the kernel's binfmt_misc,
//     which is the machine's: the engine already registers linux/amd64 there
//     (emulation_linux.go). The engine answers what binfmt would print for
//     the request (--version, the status of the platforms, --install of a
//     platform the machine runs) from a stand-in that registers nothing.
//     Asking to install a platform the machine cannot run fails, naming it.
//
// What the request asked of buildkitd itself (its flags: insecure
// entitlements, a config file) does not apply: the machine's buildkitd keeps
// its own configuration, which grants no insecure entitlement
// (security.insecure, network.host), so a build that asks for one is refused
// by buildkitd, as a builder started without those flags would refuse it.

const (
	// standInBuildkitd and standInBinfmt are dockerRecord.StandIn values.
	standInBuildkitd = "buildkitd"
	standInBinfmt    = "binfmt"
	// standInLabel marks a stand-in in what docker inspect shows; the engine
	// itself goes by dockerRecord.StandIn, which a request cannot set.
	standInLabel = "io.micropod.stand-in"
	// standInCommand is the launcher's mode inside a stand-in container
	// (main), after the console launcher (docker_pid1_linux.go) has set its
	// I/O up.
	standInCommand = "micropod-stand-in"
	// buildxBuilderPrefix is the name of every container buildx's
	// docker-container driver creates (buildx driver.BuilderName).
	buildxBuilderPrefix = "buildx_buildkit_"
)

// standInHostOptions are the HostConfig fields a stand-in drops: what the
// request asked for the container buildx or binfmt would have run, none of
// which the stand-in needs (it runs no buildkitd and registers nothing). That
// includes every option the engine serves other containers that would mount
// something of the job's in it (VolumesFrom: resolveVolumesFrom runs after
// this rewrite), name another container on its network (Links, which fail a
// start on network none), or set its resolver, groups, shm or OOM score.
var standInHostOptions = []string{
	"Privileged", "Init", "RestartPolicy", "CgroupParent", "UsernsMode", "Mounts", "Binds", "Tmpfs",
	"NetworkMode", "PortBindings", "PublishAllPorts", "SecurityOpt", "CapAdd", "CapDrop", "Devices",
	"DeviceRequests", "DeviceCgroupRules", "IpcMode", "UTSMode", "CgroupnsMode", "PidMode",
	"VolumesFrom", "Links", "ExtraHosts", "Dns", "DnsSearch", "DnsOptions", "GroupAdd", "ShmSize", "OomScoreAdj",
}

// standInCreate recognises a create for a container the engine serves as a
// stand-in and rewrites the request into that container's: the kind it is
// ("" and body unchanged for any other request). A request that does not
// parse is left to parseDockerConfig to refuse.
func standInCreate(name string, body []byte) ([]byte, string) {
	var raw map[string]any
	if json.Unmarshal(body, &raw) != nil {
		return body, ""
	}
	host, _ := raw["HostConfig"].(map[string]any)
	if privileged, _ := host["Privileged"].(bool); !privileged {
		return body, ""
	}
	image, _ := raw["Image"].(string)
	var kind string
	switch {
	case strings.HasPrefix(name, buildxBuilderPrefix) && len(name) > len(buildxBuilderPrefix):
		kind = standInBuildkitd
	case binfmtImage(image):
		kind = standInBinfmt
	default:
		return body, ""
	}
	for _, option := range standInHostOptions {
		delete(host, option)
	}
	host["NetworkMode"] = "none"
	host["CapDrop"] = []any{"ALL"}
	delete(raw, "Volumes")          // anonymous volumes
	delete(raw, "NetworkingConfig") // `docker run`'s endpoint of its network: it joins none
	labels, _ := raw["Labels"].(map[string]any)
	if labels == nil {
		labels = map[string]any{}
	}
	labels[standInLabel] = kind
	// It runs no build tool: no dependency cache is mounted in it.
	delete(labels, "com.micropod.cache")
	labels["io.micropod.cache"] = "off"
	raw["Labels"] = labels
	rewritten, err := json.Marshal(raw)
	if err != nil {
		return body, ""
	}
	return rewritten, kind
}

// builderOfAnotherSocket reports whether existing, a container of the name a
// create asks for, leaves that name free for it: both are buildx builders
// (standIn is the create's), made through different sockets (createdBy is
// the create's dockerRecord.CreatedBy). A builder's name is its socket's, as
// it was with an engine for each job: buildx names it after the builder
// (buildx_buildkit_<name>0), a workflow that names its builder
// (setup-buildx-action's name, with cleanup false) gives it the same name in
// every run, and buildx uses the container its inspect finds by that name, or
// after a create's conflict, as its own. Two sockets' builders of one name
// never meet: each socket finds only its own by that name (lookupFor; the
// host's socket names a job's builder by its ID, lookup), and a builder is on
// no network, so its name is no DNS name.
func builderOfAnotherSocket(standIn, createdBy string, existing *dockerContainer) bool {
	return standIn == standInBuildkitd && existing.StandIn == standInBuildkitd && existing.CreatedBy != createdBy
}

// binfmtImage reports whether image is tonistiigi/binfmt, from any registry
// or mirror (mirror.gcr.io/tonistiigi/binfmt), by tag or digest.
func binfmtImage(image string) bool {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return false
	}
	return reference.Path(named) == "tonistiigi/binfmt"
}

// refusePrivilegeOptions refuses, naming the Docker CLI option, what would
// give a container more of the shared kernel than the others get. The
// security option that only takes privileges away (no-new-privileges, which
// every container here has) is accepted, and so are capabilities every
// container already has: they change nothing, except after --cap-drop ALL,
// which keeps them (dockerHost.CapAdd). Each refusal names the value it
// refuses and says the option is not available on a shared engine, as the
// engine's other refusals do (dockerSharedKernelRefusals, which still refuse
// these fields when an update names them or a create spells them in another
// letter case).
func refusePrivilegeOptions(h map[string]any) error {
	const why = "every job's containers share this machine's kernel, so it would reach the other jobs and the machine itself"
	if privileged, _ := h["Privileged"].(bool); privileged {
		return errors.New("--privileged is not available on a shared engine: " + why +
			". A BuildKit builder (docker buildx create --driver docker-container, docker/setup-buildx-action) and tonistiigi/binfmt (docker/setup-qemu-action) are served without it; build other images with the default builder, or run the job on a machine of its own. " + privilegedAdvice)
	}
	delete(h, "Privileged")
	if caps := capabilityNames(stringList(h["CapAdd"])); len(caps) > 0 {
		var refused []string
		for _, name := range caps {
			if !slices.Contains(defaultContainerCapabilities, name) {
				refused = append(refused, name)
			}
		}
		if len(refused) > 0 {
			return fmt.Errorf("--cap-add %s is not available on a shared engine: %s; --cap-add is not available beyond what every container keeps: %s. %s", strings.Join(refused, ","), why,
				strings.Join(defaultContainerCapabilities, ", "), privilegedAdvice)
		}
	}
	delete(h, "CapAdd")
	if opts := stringList(h["SecurityOpt"]); len(opts) > 0 {
		for _, o := range opts {
			if !noNewPrivilegesOption(o) {
				return fmt.Errorf("--security-opt %s is not available on a shared engine: %s; every container runs with no-new-privileges and the engine's seccomp profile, and --security-opt is not available beyond no-new-privileges. %s", o, why, privilegedAdvice)
			}
		}
	}
	delete(h, "SecurityOpt")
	if devices, ok := h["Devices"].([]any); ok && len(devices) > 0 {
		option := "--device"
		var names []string
		for _, d := range devices {
			if host, _ := obj(d)["PathOnHost"].(string); host != "" {
				names = append(names, host)
			}
		}
		if len(names) > 0 {
			option += " " + strings.Join(names, ",")
		}
		return fmt.Errorf("%s is not available on a shared engine: %s; --device is not available for any of the machine's devices. %s", option, why, privilegedAdvice)
	}
	if requests, ok := h["DeviceRequests"].([]any); ok && len(requests) > 0 {
		return errors.New("--gpus is not available: this machine has no GPU to give a container")
	}
	return nil
}

// defaultContainerCapabilities are the capabilities every container gets
// (dockerConfig.configure).
var defaultContainerCapabilities = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "SETGID", "SETUID"}

// capabilityNames are capabilities by their names without CAP_ (the Docker
// CLI sends CAP_NET_ADMIN for --cap-add NET_ADMIN), each once.
func capabilityNames(caps []string) []string {
	var out []string
	for _, c := range caps {
		if name := strings.TrimPrefix(strings.ToUpper(c), "CAP_"); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func noNewPrivilegesOption(o string) bool {
	name, value, set := strings.Cut(o, "=")
	if !set {
		name, value, set = strings.Cut(o, ":")
	}
	if name != "no-new-privileges" {
		return false
	}
	on, err := strconv.ParseBool(value)
	return !set || err == nil && on
}

func stringList(v any) []string {
	items, _ := v.([]any)
	var out []string
	for _, item := range items {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// standInArgv is what a stand-in container runs, after the launcher's own
// path: the idle launcher of a buildx builder, or the answer to a binfmt
// request (exit code, stdout, stderr).
func standInArgv(c *dockerContainer) []string {
	switch c.StandIn {
	case standInBinfmt:
		args := append(append([]string{}, c.Config.Entrypoint...), c.Config.Cmd...)
		out, errOut, code := binfmtAnswer(args, enginePlatforms(), engineEmulators())
		return []string{standInCommand, "print", strconv.Itoa(code), out, errOut}
	default:
		return []string{standInCommand, "idle", "Micropod serves this BuildKit builder: no buildkitd runs here. " +
			"Its `buildctl dial-stdio` reaches the machine's buildkitd as this job's builds, through the engine, " +
			"in an unprivileged container of its own."}
	}
}

// engineEmulators are the binfmt_misc entries the engine registered.
func engineEmulators() []string {
	if currentEmulation().available() {
		return []string{binfmtEntryName}
	}
	return []string{}
}

// binfmtArchitectures are the platforms tonistiigi/binfmt installs for
// --install all, by its names for them.
var binfmtArchitectures = []string{"amd64", "arm64", "arm", "riscv64", "ppc64le", "s390x", "386", "mips64le", "mips64", "loong64"}

// binfmtAnswer is what tonistiigi/binfmt prints for args on this machine,
// which runs platforms (enginePlatforms) through emulators: --version, and
// otherwise the status JSON setup-qemu-action reads ({"supported": [...],
// "emulators": [...]}) on stdout, after a line on stderr for each platform
// --install or --uninstall names. The machine's binfmt_misc is not the
// job's: nothing is registered or removed. Installing a platform the machine
// already runs succeeds; one it cannot run fails the run, unless it came
// with --install all, which names every platform binfmt knows.
func binfmtAnswer(args []string, platforms, emulators []string) (stdout, stderr string, code int) {
	var install, uninstall string
	version := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			continue // the image's entrypoint, or a stray argument
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		takeValue := func() string {
			if hasValue {
				return value
			}
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch name {
		case "version":
			version = true
		case "install":
			install = takeValue()
		case "uninstall":
			uninstall = takeValue()
		case "mount":
			takeValue()
		}
	}
	if version {
		return "binfmt/micropod (stand-in: this machine registers its own emulators: " + strings.Join(platforms, ", ") + ")\n", "", 0
	}
	var log strings.Builder
	for _, name := range splitList(uninstall) {
		fmt.Fprintf(&log, "uninstalling: %s left in place: the machine's emulators are the machine's, not a job's to remove\n", name)
	}
	failed := false
	for _, name := range splitList(install) {
		all := name == "all"
		names := []string{name}
		if all {
			names = binfmtArchitectures
		}
		for _, arch := range names {
			platform := "linux/" + binfmtArch(arch)
			switch {
			case slices.Contains(platforms, platform) && platform == enginePlatform:
				fmt.Fprintf(&log, "installing: %s OK (the machine's own platform)\n", arch)
			case slices.Contains(platforms, platform):
				fmt.Fprintf(&log, "installing: %s OK (the machine already runs %s through its emulator)\n", arch, platform)
			case all:
				fmt.Fprintf(&log, "installing: %s skipped: the machine does not run %s\n", arch, platform)
			default:
				failed = true
				fmt.Fprintf(&log, "installing: %s cannot register an emulator: every job's containers share this machine's kernel, so its binfmt_misc is the machine's; it runs %s only\n",
					arch, strings.Join(platforms, " and "))
			}
		}
	}
	status, _ := json.MarshalIndent(struct {
		Supported []string `json:"supported"`
		Emulators []string `json:"emulators"`
	}{platforms, emulators}, "", "  ")
	if failed {
		return string(status) + "\n", log.String(), 1
	}
	return string(status) + "\n", log.String(), 0
}

func splitList(v string) []string {
	var out []string
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// binfmtArch is the architecture a binfmt platform name means (linux/amd64,
// x86_64 and amd64 are one).
func binfmtArch(name string) string {
	name = strings.TrimPrefix(strings.ToLower(name), "linux/")
	if arch, _, ok := strings.Cut(name, "/"); ok {
		name = arch // linux/arm/v7
	}
	switch name {
	case "x86_64", "x86-64", "qemu-x86_64":
		return "amd64"
	case "aarch64", "qemu-aarch64":
		return "arm64"
	case "armhf", "armv7", "armel", "qemu-arm":
		return "arm"
	case "i386", "i686", "x86":
		return "386"
	}
	return name
}

// runStandIn is the launcher inside a stand-in container (standInArgv).
func runStandIn(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "stand-in: no mode")
		return 125
	}
	switch args[0] {
	case "print":
		if len(args) != 4 {
			return 125
		}
		code, err := strconv.Atoi(args[1])
		if err != nil {
			return 125
		}
		_, _ = io.WriteString(os.Stdout, args[2])
		_, _ = io.WriteString(os.Stderr, args[3])
		return code
	case "idle":
		for _, line := range args[1:] {
			fmt.Println(line)
		}
		signals := make(chan os.Signal, 8)
		signal.Notify(signals, unix.SIGTERM, unix.SIGINT, unix.SIGHUP, unix.SIGCHLD)
		for sig := range signals {
			if sig != unix.SIGCHLD {
				return 0
			}
			// PID 1 of its container: reap what exits under it.
			for {
				var status syscall.WaitStatus
				if pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil); pid <= 0 || err != nil {
					break
				}
			}
		}
		return 0
	}
	fmt.Fprintln(os.Stderr, "stand-in: unknown mode", args[0])
	return 125
}

// The execs of a builder stand-in the engine serves itself.
const (
	builderDialStdio = "dial-stdio"
	builderWorkers   = "workers"
	builderVersion   = "version"
)

// builderExecKind is the builder command cmd is, among those buildx runs in
// its builder container; "" for any other (it runs in the container, as an
// exec of any container does).
func builderExecKind(cmd []string) string {
	if len(cmd) == 0 {
		return ""
	}
	var words []string
	for i := 1; i < len(cmd); i++ {
		arg := cmd[i]
		if strings.HasPrefix(arg, "-") {
			// buildctl's global flags that take a value.
			if !strings.Contains(arg, "=") && slices.Contains([]string{"--addr", "--timeout", "--tlsservername", "--tlscacert", "--tlscert", "--tlskey", "--tlsdir", "--log-format"}, arg) {
				i++
			}
			if arg == "--version" || arg == "-v" {
				words = append(words, "--version")
			}
			continue
		}
		words = append(words, arg)
	}
	switch path.Base(cmd[0]) {
	case "buildctl":
		switch {
		case len(words) > 0 && words[0] == "dial-stdio":
			return builderDialStdio
		case len(words) > 1 && words[0] == "debug" && words[1] == "workers":
			return builderWorkers
		}
	case "buildkitd":
		if len(words) == 1 && words[0] == "--version" {
			return builderVersion
		}
	}
	return ""
}

// servedExecKind is the builder command e is when the engine serves it
// ("" otherwise). StandIn never changes after create.
func (e *dockerExec) servedExecKind() string {
	if e.container.StandIn != standInBuildkitd {
		return ""
	}
	return builderExecKind(e.cmd)
}

// serveBuilderExec runs a builder exec the engine serves (builderExecKind)
// on stream (nil for a detached start): its output, and its exit code where
// docker exec inspect reads it.
func (s *dockerEngine) serveBuilderExec(ctx context.Context, id string, e *dockerExec, stream *dockerExecStream, kind string) {
	if err := s.noteExecStart(id, e); err != nil {
		s.finishExec(id, e, 0, err, false)
		return
	}
	s.mu.Lock()
	if e.ready != nil {
		close(e.ready)
		e.ready = nil
	}
	s.mu.Unlock()
	write := func(channel byte, text string) {
		if stream != nil && (channel == 1 && e.stdout || channel == 2 && e.stderr) {
			stream.write(channel, []byte(text))
		}
	}
	code := int32(0)
	switch kind {
	case builderDialStdio:
		// Its stdin and stdout are the client's HTTP/2 connection to
		// BuildKit. Detached, it has no client and ends at once, as
		// buildctl does when its stdin ends.
		if stream != nil && e.stdin && e.stdout {
			if err := s.serveBuildkitConn(withBuilderStandIn(ctx), builderExecConn{stream}); err != nil {
				write(2, "buildctl dial-stdio: "+err.Error()+"\n")
				code = 1
			}
		}
	default:
		out, err := s.builderExecOutput(ctx, kind)
		if err != nil {
			write(2, err.Error()+"\n")
			code = 1
		} else {
			write(1, out)
		}
	}
	s.finishExec(id, e, code, nil, true)
}

type builderStandInKey struct{}

// withBuilderStandIn marks a BuildKit connection as a buildx
// docker-container builder's (its `buildctl dial-stdio`).
func withBuilderStandIn(ctx context.Context) context.Context {
	return context.WithValue(ctx, builderStandInKey{}, true)
}

func viaBuilderStandIn(ctx context.Context) bool {
	in, _ := ctx.Value(builderStandInKey{}).(bool)
	return in
}

// keepImagesInBuilder keeps the images a docker-container builder's build
// exports where buildx expects them, in the builder: an image exporter
// (--push, --output type=image) stores none in the machine's image store
// unless the build says store=true itself. A builder container's own
// buildkitd keeps such images in its own store, which no Docker command
// sees; only --load (the docker exporter, then POST /images/load) puts an
// image in Docker's. Without it a job's push would also write the registry's
// name into the store every job's `docker run` resolves names in.
func keepImagesInBuilder(req *control.SolveRequest) {
	keep := func(kind string, attrs map[string]string) map[string]string {
		if kind != "image" {
			return attrs
		}
		if attrs == nil {
			attrs = map[string]string{}
		}
		if _, set := attrs["store"]; !set {
			attrs["store"] = "false"
		}
		return attrs
	}
	if req.ExporterDeprecated != "" {
		req.ExporterAttrsDeprecated = keep(req.ExporterDeprecated, req.ExporterAttrsDeprecated)
	}
	for _, exporter := range req.Exporters {
		if exporter != nil {
			exporter.Attrs = keep(exporter.Type, exporter.Attrs)
		}
	}
}

// builderExecOutput is what buildctl debug workers or buildkitd --version
// prints for the machine's buildkitd.
func (s *dockerEngine) builderExecOutput(ctx context.Context, kind string) (string, error) {
	if s.buildkitSocket == "" {
		return "", errors.New("BuildKit is unavailable on this machine")
	}
	cc, err := s.dialBuildkit()
	if err != nil {
		return "", err
	}
	defer cc.Close()
	bk := control.NewControlClient(cc)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	switch kind {
	case builderWorkers:
		res, err := bk.ListWorkers(ctx, &control.ListWorkersRequest{})
		if err != nil {
			return "", fmt.Errorf("list BuildKit workers: %w", err)
		}
		var b strings.Builder
		tw := tabwriter.NewWriter(&b, 1, 8, 1, '\t', 0)
		fmt.Fprintln(tw, "ID\tPLATFORMS")
		for _, w := range res.GetRecord() {
			var names []string
			for _, p := range w.GetPlatforms() {
				name := p.GetOS() + "/" + p.GetArchitecture()
				if p.GetVariant() != "" {
					name += "/" + p.GetVariant()
				}
				names = append(names, name)
			}
			fmt.Fprintf(tw, "%s\t%s\n", w.GetID(), strings.Join(names, ","))
		}
		_ = tw.Flush()
		return b.String(), nil
	default:
		res, err := bk.Info(ctx, &control.InfoRequest{})
		if err != nil {
			return "", fmt.Errorf("BuildKit version: %w", err)
		}
		v := res.GetBuildkitVersion()
		pkg, version, revision := v.GetPackage(), v.GetVersion(), v.GetRevision()
		if pkg == "" {
			pkg = "github.com/moby/buildkit"
		}
		if revision == "" {
			revision = "unknown"
		}
		// buildx reads the third of exactly four fields.
		return fmt.Sprintf("buildkitd %s %s %s\n", pkg, version, revision), nil
	}
}

// builderExecConn is a builder exec's attached stream as the connection
// `buildctl dial-stdio` would relay: what the client writes to the exec's
// stdin, and stdout frames back.
type builderExecConn struct{ stream *dockerExecStream }

func (c builderExecConn) Read(p []byte) (int, error) { return c.stream.input.Read(p) }

func (c builderExecConn) Write(p []byte) (int, error) {
	c.stream.write(1, p)
	select {
	case <-c.stream.lost:
		if c.stream.writeErr != nil { // published before lost closed
			return 0, c.stream.writeErr
		}
		return 0, io.ErrClosedPipe
	default:
		return len(p), nil
	}
}

func (c builderExecConn) Close() error                      { return c.stream.conn.Close() }
func (c builderExecConn) LocalAddr() net.Addr               { return c.stream.conn.LocalAddr() }
func (c builderExecConn) RemoteAddr() net.Addr              { return c.stream.conn.RemoteAddr() }
func (c builderExecConn) SetDeadline(t time.Time) error     { return c.stream.conn.SetReadDeadline(t) }
func (c builderExecConn) SetReadDeadline(t time.Time) error { return c.stream.conn.SetReadDeadline(t) }

// SetWriteDeadline: each frame write sets its own (dockerExecStream.write).
func (c builderExecConn) SetWriteDeadline(time.Time) error { return nil }

// standInUnavailable refuses a stand-in the machine cannot serve.
func (s *dockerEngine) standInUnavailable(kind string) error {
	if kind == standInBuildkitd && s.buildkitSocket == "" {
		return fail(http.StatusServiceUnavailable, "BuildKit is unavailable on this machine, so it cannot serve a buildx builder container")
	}
	return nil
}
