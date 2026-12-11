package conformance

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh/agent"

	"github.com/castlemilk/micropod/dockercli/conformance/fakeengine"
	"github.com/castlemilk/micropod/dockercli/internal/build/fakebuildkit"
)

// traps are the programs docker's CLI, buildx, and the libraries
// micropod-docker links start or would start: git (a build's VCS details, a
// git context), pigz and unpigz (containerd's compression), ioreg
// (OpenTelemetry's host ID on macOS), ssh, docker itself and its buildx
// plugin, and docker's credential helpers.
var traps = []string{"git", "unpigz", "pigz", "ioreg", "ssh", "docker", "docker-buildx", "docker-compose",
	"docker-credential-osxkeychain", "docker-credential-desktop", "sh", "bash", "zsh", "shell"}

// The claim that micropod-docker starts no other program and reaches
// nothing but the engine, checked on the shipped program at run time: a
// trap of each name first on PATH (and buildx's in docker's plugin
// directories) leaves a marker when started, a login configuration asks for
// docker's credential helpers, OpenTelemetry's exporter and every proxy
// variable point at a local listener, and every command that builds,
// moves images, logs in, runs or copies runs against the fake engine (and
// its BuildKit), through this Mac's machine socket and through DOCKER_HOST.
func TestNothingStartsAndNothingIsReachedButTheEngine(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("micropod-docker is a Mac program")
	}
	root, err := os.MkdirTemp("", "mpx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	bin := filepath.Join(root, "micropod-docker")
	// The go that runs the test (runtime.GOROOT is "" under -trimpath).
	goTool := "go"
	if p := filepath.Join(runtime.GOROOT(), "bin", "go"); runtime.GOROOT() != "" {
		goTool = p
	}
	build := exec.Command(goTool, "build", "-trimpath", "-o", bin, "..")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	home, machine := filepath.Join(root, "h"), filepath.Join(root, "m")
	trapDir, markers := filepath.Join(root, "t"), filepath.Join(root, "k")
	for _, dir := range []string{home, filepath.Join(machine, "run"), trapDir, markers,
		filepath.Join(home, ".micropod"), filepath.Join(home, ".docker", "cli-plugins")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	trap := func(path, name string) {
		script := "#!/bin/sh\necho \"$0 $*\" >> '" + filepath.Join(markers, name) + "'\nexit 1\n"
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range traps {
		trap(filepath.Join(trapDir, name), name)
	}
	trap(filepath.Join(home, ".docker", "cli-plugins", "docker-buildx"), "home-plugin-docker-buildx")
	// A trap that is started leaves its marker.
	if exec.Command(filepath.Join(trapDir, "git"), "status").Run() == nil {
		t.Fatal("a trap succeeded")
	}
	if err := os.Remove(filepath.Join(markers, "git")); err != nil {
		t.Fatalf("a trap left no marker: %v", err)
	}

	// Whatever connects here is outbound: OpenTelemetry's exporter, or a
	// client that takes a proxy from the environment.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var reached atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			reached.Add(1)
			conn.Close()
		}
	}()
	outbound := "http://" + listener.Addr().String()

	agentSock := filepath.Join(root, "a")
	agents, err := net.Listen("unix", agentSock)
	if err != nil {
		t.Fatal(err)
	}
	defer agents.Close()
	go func() {
		keyring := agent.NewKeyring()
		for {
			conn, err := agents.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keyring, conn); conn.Close() }()
		}
	}()

	ctxDir := filepath.Join(home, "app")
	writeFile(t, filepath.Join(ctxDir, "Dockerfile"), "FROM busybox:1.36.1\nRUN --mount=type=secret,id=s true\n")
	writeFile(t, filepath.Join(ctxDir, ".git", "HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(ctxDir, ".git", "config"), "[core]\n\trepositoryformatversion = 0\n")
	writeFile(t, filepath.Join(home, "secret"), "s3cr3t\n")
	writeFile(t, filepath.Join(home, "file.txt"), "hello\n")
	var layer bytes.Buffer
	gz := gzip.NewWriter(&layer)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "hello", Mode: 0o644, Size: 6, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("hello\n"))
	_ = tw.Close()
	_ = gz.Close()
	writeFile(t, filepath.Join(home, "rootfs.tar.gz"), layer.String())
	// A Compose project whose command string holds a backtick and $( ):
	// go-shellwords would run it with $SHELL -c were backticks on.
	tick := string(rune(96))
	writeFile(t, filepath.Join(home, "proj", "compose.yaml"), "services:\n"+
		"  web:\n    image: busybox:1.36.1\n    command: echo "+tick+"id"+tick+" $$(id)\n"+
		"    depends_on: [cache]\n    volumes: [data:/data]\n"+
		"  cache:\n    image: alpine:3.19\n    command: [\"sleep\", \"3600\"]\n"+
		"  app:\n    build: {context: app}\n    command: [\"true\"]\n"+
		"volumes:\n  data: {}\n")
	writeFile(t, filepath.Join(home, "proj", "app", "Dockerfile"), "FROM busybox:1.36.1\n")
	writeFile(t, filepath.Join(home, "proj", "app", ".git", "HEAD"), "ref: refs/heads/main\n")

	// fails is what a step answers instead of succeeding, by endpoint, and
	// why that is expected.
	type trapStep struct {
		args  []string
		stdin string
		fails map[string]string
	}
	steps := []trapStep{
		// Before logging in, the only login named for registry.example is the
		// credential helper in config.json: never run, on either engine.
		{args: []string{"pull", "registry.example/trap:pulled"},
			fails: map[string]string{
				"machine":   "which Micropod's docker command does not run",
				"elsewhere": "which Micropod's docker command does not run",
			}},
		// Login works on both Micropod's engine (keychain via registry.sock)
		// and another engine such as Docker Desktop (config.json), without
		// starting any credential helper.
		{args: []string{"login", "-u", "ok-user", "--password-stdin", "registry.example"}, stdin: "ok-pass\n"},
		{args: []string{"build", "-t", "trap:local", ctxDir}},
		{args: []string{"build", "--secret", "id=s,src=" + filepath.Join(home, "secret"), "--ssh", "default",
			"-t", "trap:session", ctxDir}},
		{args: []string{"build", "-o", "type=local,dest=" + filepath.Join(home, "out"), ctxDir}},
		{args: []string{"build", "-o", "type=tar,dest=" + filepath.Join(home, "out.tar"), ctxDir}},
		{args: []string{"build", "--push", "-t", "registry.example/trap:push", ctxDir}},
		{args: []string{"build", "-t", "trap:git", "https://github.com/example/app.git#main"}},
		{args: []string{"save", "-o", filepath.Join(home, "saved.tar"), "busybox:1.36.1"}},
		{args: []string{"load", "-i", filepath.Join(home, "saved.tar")}},
		{args: []string{"import", filepath.Join(home, "rootfs.tar.gz"), "trap:imported"},
			// The Micropod engine imports no filesystem tarballs.
			fails: map[string]string{"machine": "does not import a filesystem tarball"}},
		{args: []string{"export", "-o", filepath.Join(home, "exported.tar"), "web"}},
		{args: []string{"commit", "web", "trap:committed"}},
		{args: []string{"history", "busybox:1.36.1"}},
		{args: []string{"pull", "registry.example/trap:pulled"}},
		{args: []string{"pull", "busybox:1.36.1"}},
		{args: []string{"tag", "busybox:1.36.1", "registry.example/trap:push"}},
		{args: []string{"push", "registry.example/trap:push"}},
		{args: []string{"logout", "registry.example"}},
		{args: []string{"run", "-d", "--name", "trapped", "busybox:1.36.1", "sleep", "1"}},
		{args: []string{"cp", "web:/etc/hostname", filepath.Join(home, "hostname")}},
		{args: []string{"cp", filepath.Join(home, "file.txt"), "web:/tmp/"}},
		{args: []string{"system", "prune", "-f"}},
		{args: []string{"buildx", "ls"}},
		{args: []string{"buildx", "inspect"}},
		{args: []string{"compose", "--project-directory", filepath.Join(home, "proj"), "config"}},
		{args: []string{"compose", "--project-directory", filepath.Join(home, "proj"), "pull", "--ignore-buildable"}},
		{args: []string{"compose", "--project-directory", filepath.Join(home, "proj"), "build"}},
		{args: []string{"compose", "--project-directory", filepath.Join(home, "proj"), "up", "-d"}},
		{args: []string{"compose", "--project-directory", filepath.Join(home, "proj"), "ps", "-a"}},
		{args: []string{"compose", "--project-directory", filepath.Join(home, "proj"), "logs"}},
		{args: []string{"compose", "--project-directory", filepath.Join(home, "proj"), "exec", "-T", "cache", "echo", "hi"}},
		{args: []string{"compose", "--project-directory", filepath.Join(home, "proj"), "run", "--rm", "-T", "cache", "echo", "hi"}},
		{args: []string{"compose", "--project-directory", filepath.Join(home, "proj"), "down", "-v"}},
		{args: []string{"compose", "ls", "-a"}},
	}
	for _, endpoint := range []string{"machine", "elsewhere"} {
		t.Run(endpoint, func(t *testing.T) {
			// Elsewhere is another engine: dockerd's answers.
			fake, err := fakeengine.StartWith(endpoint == "elsewhere")
			if err != nil {
				t.Fatal(err)
			}
			defer fake.Close()
			bk, err := fakebuildkit.New()
			if err != nil {
				t.Fatal(err)
			}
			bk.SecretIDs, bk.SSHIDs = []string{"s"}, []string{"default"}
			bk.Hosts = []string{"registry.example", "docker.io"}
			fake.SetBuildKit(bk)
			// This Mac's machine socket is the fake's; elsewhere, the
			// machine has none and DOCKER_HOST names the fake.
			link := filepath.Join(machine, "run", "docker.sock")
			_ = os.Remove(link)
			if endpoint == "machine" {
				if err := os.Symlink(fake.Socket, link); err != nil {
					t.Fatal(err)
				}
			}
			creds, err := fakeengine.StartCredentialsIn(filepath.Join(home, ".micropod"))
			if err != nil {
				t.Fatal(err)
			}
			defer creds.Close()
			creds.TrustEngine(fake.Socket)
			// Each subtest gets its own config.json (with helper traps) so
			// external login in one does not affect the other.
			epConfig := filepath.Join(root, "c-"+endpoint)
			if err := os.MkdirAll(filepath.Join(epConfig, "cli-plugins"), 0o700); err != nil {
				t.Fatal(err)
			}
			trap(filepath.Join(epConfig, "cli-plugins", "docker-buildx"), "plugin-"+endpoint+"-docker-buildx")
			trap(filepath.Join(epConfig, "cli-plugins", "docker-compose"), "plugin-"+endpoint+"-docker-compose")
			writeFile(t, filepath.Join(epConfig, "config.json"),
				`{"credsStore":"osxkeychain","credHelpers":{"registry.example":"desktop"}}`)
			env := []string{
				"HOME=" + home, "DOCKER_CONFIG=" + epConfig, "MICROPOD_HVF_ROOT=" + machine, "TZ=UTC",
				"SHELL=" + filepath.Join(trapDir, "shell"),
				"PATH=" + trapDir + ":/usr/bin:/bin:/usr/sbin:/sbin", "SSH_AUTH_SOCK=" + agentSock, "TMPDIR=" + root,
				"OTEL_EXPORTER_OTLP_ENDPOINT=" + outbound, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=" + outbound,
				"OTEL_TRACES_EXPORTER=otlp", "OTEL_METRICS_EXPORTER=otlp", "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf",
				"HTTP_PROXY=" + outbound, "HTTPS_PROXY=" + outbound, "ALL_PROXY=" + outbound,
				"http_proxy=" + outbound, "https_proxy=" + outbound, "all_proxy=" + outbound, "NO_PROXY=", "no_proxy=",
			}
			if endpoint == "elsewhere" {
				env = append(env, "DOCKER_HOST="+fake.Host)
			}
			for _, st := range steps {
				ctx, cancel := context.WithTimeout(context.Background(), stepTimeout)
				cmd := exec.CommandContext(ctx, bin, st.args...)
				cmd.Env, cmd.Dir, cmd.Stdin = env, home, strings.NewReader(st.stdin)
				began := time.Now()
				out, err := cmd.CombinedOutput()
				cancel()
				t.Logf("%s: %s", strings.Join(st.args, " "), time.Since(began).Round(time.Millisecond))
				switch want := st.fails[endpoint]; {
				case want == "" && err != nil:
					t.Errorf("%s: %v\n%s", strings.Join(st.args, " "), err, out)
				case want != "" && (err == nil || !strings.Contains(string(out), want)):
					t.Errorf("%s: %v, want a failure saying %q\n%s", strings.Join(st.args, " "), err, want, out)
				}
			}
			// Each build reached BuildKit, and its session served what
			// BuildKit asked of it.
			solves := bk.Solves()
			if len(solves) != 7 {
				t.Fatalf("%d builds reached BuildKit, want 7 (6 docker builds and compose's)", len(solves))
			}
			for _, s := range solves {
				if len(s.Errors) != 0 {
					t.Errorf("a build's session answered: %v", s.Errors)
				}
			}
			if s := solves[0]; !slices.Contains(s.Files["context"], ".git/config") ||
				!slices.Equal(s.Files["dockerfile"], []string{"Dockerfile"}) {
				t.Errorf("the local build sent %v", s.Files)
			}
			if s := solves[1]; s.Secrets["s"] != "s3cr3t\n" {
				t.Errorf("the session's secrets: %v", s.Secrets)
			}
			// The login reaches builds on both engines (from Micropod's
			// keychain on machine, and from config.json on elsewhere), never
			// by running a credential helper.
			if s := solves[4]; s.Logins["registry.example"] != "ok-user" {
				t.Errorf("the push build's login: %v, want %q", s.Logins, "ok-user")
			}
			if s := solves[5]; s.FrontendAttrs["context"] != "https://github.com/example/app.git#main" || len(s.Files) != 0 {
				t.Errorf("the git context's build sent %v %v", s.FrontendAttrs, s.Files)
			}
		})
	}
	time.Sleep(100 * time.Millisecond) // a late connection still counts
	entries, _ := os.ReadDir(markers)
	for _, e := range entries {
		data, _ := os.ReadFile(filepath.Join(markers, e.Name()))
		t.Errorf("started %s: %s", e.Name(), strings.TrimSpace(string(data)))
	}
	if n := reached.Load(); n != 0 {
		t.Errorf("%d connections reached the outbound listener (OpenTelemetry's endpoint and every proxy)", n)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
