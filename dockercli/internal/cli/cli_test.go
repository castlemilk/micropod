package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/creack/pty"

	"github.com/castlemilk/micropod/dockercli/internal/cassette"
	"github.com/castlemilk/micropod/dockercli/internal/config"
)

type result struct {
	out, err string
	code     int
}

// fixture is a home, a docker configuration and a Micropod machine root
// whose socket is the given cassette engine (or absent).
type fixture struct {
	t       *testing.T
	home    string
	config  string
	machine string
	env     map[string]string
}

func newFixture(t *testing.T, machineCassette string) *fixture {
	t.Helper()
	root, err := os.MkdirTemp("", "mpd-cli")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	f := &fixture{t: t, home: filepath.Join(root, "h"), config: filepath.Join(root, "c"), machine: filepath.Join(root, "m")}
	for _, d := range []string{f.home, f.config, filepath.Join(f.machine, "run")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if machineCassette != "" {
		s := f.engine(machineCassette)
		// The machine's socket is a link to the cassette's, as
		// ~/.micropod/docker.sock links to the machine's.
		if err := os.Symlink(s.Socket, filepath.Join(f.machine, "run", "docker.sock")); err != nil {
			t.Fatal(err)
		}
	}
	f.env = map[string]string{"HOME": f.home, "DOCKER_CONFIG": f.config, "MICROPOD_HVF_ROOT": f.machine}
	return f
}

func (f *fixture) engine(name string) *cassette.Server {
	f.t.Helper()
	c, err := cassette.Load(filepath.Join("..", "..", "testdata", "cassettes", name+".json"))
	if err != nil {
		f.t.Fatal(err)
	}
	s, err := cassette.Start(c)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(s.Close)
	f.t.Cleanup(func() {
		for _, p := range s.Problems() {
			f.t.Errorf("cassette %s: %s", name, p)
		}
	})
	return s
}

func (f *fixture) machineHost() string {
	return "unix://" + filepath.Join(f.machine, "run", "docker.sock")
}

func (f *fixture) run(extra map[string]string, args ...string) result {
	env := map[string]string{}
	for k, v := range f.env {
		env[k] = v
	}
	for k, v := range extra {
		env[k] = v
	}
	var out, errOut bytes.Buffer
	code := Main(context.Background(), append([]string{"docker"}, args...),
		Streams{In: strings.NewReader(""), Out: &out, Err: &errOut}, func(k string) string { return env[k] })
	return result{out.String(), errOut.String(), code}
}

const serverFormat = "{{.Server.Platform.Name}} {{.Server.Version}}"

// terminalErr runs a command whose stderr is a terminal and returns what
// it printed there.
func (f *fixture) terminalErr(t *testing.T, extra map[string]string, args ...string) string {
	t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	env := map[string]string{}
	for k, v := range f.env {
		env[k] = v
	}
	for k, v := range extra {
		env[k] = v
	}
	read := make(chan string)
	go func() {
		b, _ := io.ReadAll(ptmx)
		read <- string(b)
	}()
	Main(context.Background(), append([]string{"docker"}, args...),
		Streams{In: strings.NewReader(""), Out: io.Discard, Err: tty}, func(k string) string { return env[k] })
	tty.Close()
	return strings.ReplaceAll(<-read, "\r\n", "\n")
}

func TestNothingConfiguredUsesTheMachineSilently(t *testing.T) {
	f := newFixture(t, "micropod-engine")
	r := f.run(nil, "version", "--format", serverFormat)
	if r.code != 0 || r.out != "Micropod micropod\n" || r.err != "" {
		t.Fatalf("%+v", r)
	}
}

// An ambient endpoint that answers as Micropod is kept, without a word:
// a Cuttlefish runner's socket (a proxy in front of the engine). An engine
// from before the identity header (0.14, older than this command) is used
// too, as another engine (knowing it would take a request docker does not
// make), and named only on a terminal.
func TestAnAmbientMicropodEndpointIsKeptSilently(t *testing.T) {
	f := newFixture(t, "")
	s := f.engine("micropod-engine")
	r := f.run(map[string]string{"DOCKER_HOST": s.Host}, "version", "--format", serverFormat)
	if r.code != 0 || r.out != "Micropod micropod\n" || r.err != "" {
		t.Fatalf("%+v", r)
	}
	if len(s.Requests()) == 0 {
		t.Fatal("the ambient endpoint was not the one asked")
	}
	s = f.engine("micropod-engine-before-identity-header")
	r = f.run(map[string]string{"DOCKER_HOST": s.Host}, "version", "--format", serverFormat)
	if r.code != 0 || r.out != "Micropod micropod\n" || r.err != "" {
		t.Fatalf("an engine from before the header: %+v", r)
	}
	// The same through a context the runner's configuration selects.
	s = f.engine("micropod-engine")
	store := config.NewStore(f.config)
	if err := store.Create(config.Context{Name: "cuttlefish-rig",
		Endpoints: map[string]config.Endpoint{"docker": {Host: s.Host}}}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load(f.config)
	cfg.SetCurrentContext("cuttlefish-rig")
	_ = cfg.Save()
	r = f.run(nil, "version", "--format", "{{.Client.Context}} "+serverFormat)
	if r.code != 0 || r.out != "cuttlefish-rig Micropod micropod\n" || r.err != "" {
		t.Fatalf("%+v", r)
	}
}

// An engine someone configured is never replaced: another runtime's
// DOCKER_HOST or current context is used as configured, with one line on
// stderr when that is a terminal (on a pipe, stderr is docker's). Only a
// local socket that is gone or refuses connections is replaced by the
// machine, with one line always: the engine is not the one configured.
func TestAConfiguredEngineIsUsedAndOnlyADeadSocketIsReplaced(t *testing.T) {
	f := newFixture(t, "micropod-engine")
	other := f.engine("other-engine")
	r := f.run(map[string]string{"DOCKER_HOST": other.Host}, "version", "--format", serverFormat)
	if r.code != 0 || r.out != "Docker Engine - Community 29.1.0\n" || r.err != "" {
		t.Fatalf("on a pipe: %+v", r)
	}
	want := "micropod docker: DOCKER_HOST=" + other.Host + " does not answer as a Micropod engine; using it as " +
		"configured (unset DOCKER_HOST for the Micropod engine; MICROPOD_DOCKER_PASSTHROUGH=1 silences this)\n"
	if got := f.terminalErr(t, map[string]string{"DOCKER_HOST": other.Host}, "version", "--format", serverFormat); got != want {
		t.Fatalf("on a terminal: %q\nwant %q", got, want)
	}
	// The current context of another runtime too, with the way back.
	store := config.NewStore(f.config)
	_ = store.Create(config.Context{Name: "orbstack", Endpoints: map[string]config.Endpoint{"docker": {Host: other.Host}}})
	cfg, _ := config.Load(f.config)
	cfg.SetCurrentContext("orbstack")
	_ = cfg.Save()
	r = f.run(nil, "info", "--format", "{{.ServerVersion}}")
	if r.code != 0 || r.out != "29.1.0\n" || r.err != "" {
		t.Fatalf("%+v", r)
	}
	if got := f.terminalErr(t, nil, "info", "--format", "{{.ServerVersion}}"); !strings.Contains(got,
		"`docker context use default` switches") || strings.Count(got, "\n") != 1 {
		t.Fatalf("on a terminal: %q", got)
	}
	cfg.SetCurrentContext("default")
	_ = cfg.Save()
	// MICROPOD_DOCKER_PASSTHROUGH=1: silent.
	r = f.run(map[string]string{"DOCKER_HOST": other.Host, "MICROPOD_DOCKER_PASSTHROUGH": "1"}, "version", "--format",
		serverFormat)
	if r.code != 0 || r.out != "Docker Engine - Community 29.1.0\n" || r.err != "" {
		t.Fatalf("%+v", r)
	}
	// A socket that is gone: replaced, with one line.
	gone := "unix://" + filepath.Join(f.home, "gone.sock")
	r = f.run(map[string]string{"DOCKER_HOST": gone}, "version", "--format", serverFormat)
	if r.code != 0 || r.out != "Micropod micropod\n" ||
		r.err != "micropod docker: DOCKER_HOST="+gone+" is not answering (no such socket); using the Micropod engine at "+
			f.machineHost()+" instead (MICROPOD_DOCKER_PASSTHROUGH=1 keeps it)\n" {
		t.Fatalf("%+v", r)
	}
	// ssh:// is refused by name; nothing falls back to the machine.
	r = f.run(map[string]string{"DOCKER_HOST": "ssh://u@box"}, "version", "--format", serverFormat)
	if r.code != 1 || !strings.Contains(r.err,
		"micropod docker: DOCKER_HOST=ssh://u@box: the ssh:// docker host scheme is not supported yet") ||
		strings.Contains(r.out, "Micropod micropod") {
		t.Fatalf("%+v", r)
	}
	// So is an ambient context that does not exist: docker's error.
	r = f.run(map[string]string{"DOCKER_CONTEXT": "nope"}, "version")
	if r.code != 1 || !strings.HasPrefix(r.err, "Failed to initialize: unable to resolve docker endpoint: context \"nope\"") {
		t.Fatalf("%+v", r)
	}
}

// TLS material is reported as docker reports it, never copied into a new
// context, and an endpoint that needs TLS is refused by name.
func TestContextsWithTLSMaterial(t *testing.T) {
	f := newFixture(t, "micropod-engine")
	store := config.NewStore(f.config)
	_ = store.Create(config.Context{Name: "secure", Endpoints: map[string]config.Endpoint{"docker": {Host: "tcp://box:2376"}}})
	dir := filepath.Join(store.TLSDir("secure"), "docker")
	_ = os.MkdirAll(dir, 0o700)
	for _, name := range []string{"key.pem", "ca.pem", "cert.pem"} {
		_ = os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600)
	}
	r := f.run(nil, "context", "inspect", "secure", "--format", "{{json .TLSMaterial}}")
	if r.code != 0 || r.out != `{"docker":["ca.pem","cert.pem","key.pem"]}`+"\n" {
		t.Fatalf("%+v", r)
	}
	r = f.run(nil, "context", "create", "copy", "--from", "secure")
	if r.code != 1 || !strings.Contains(r.err, `context "secure" has TLS material`) || store.Exists("copy") {
		t.Fatalf("%+v", r)
	}
	r = f.run(nil, "--context", "secure", "version")
	if r.code != 1 || !strings.Contains(r.err, "TLS to the engine is not supported yet") {
		t.Fatalf("%+v", r)
	}
}

// The list holds run, build and compose: Micropod links this build as
// `docker` onto PATH by default (DockerCommandInstall.defaultLinkCapabilities).
// A served subcommand of a group listed before it was served is named too.
func TestServesListsTheCommandsThisBuildServes(t *testing.T) {
	f := newFixture(t, "")
	r := f.run(nil, ServesFlag)
	want := `["attach","build","builder","buildx","buildx imagetools inspect","commit","compose","container","context","cp","create","diff","events","exec",` +
		`"export","history","image","images","import","info","inspect","kill","load","login","logout","logs","network",` +
		`"pause","port","ps","pull","push","rename","restart","rm","rmi","run","save","search","start","stats","stop",` +
		`"system","tag","top","unpause","version","volume","wait"]` + "\n"
	if r.code != 0 || r.out != want {
		t.Fatalf("%+v", r)
	}
	if strings.Contains(f.run(nil, "--help").out, "micropod-serves") {
		t.Fatal("the flag is hidden")
	}
}

// An endpoint named on the command line is used as docker uses it, without
// a word, on a terminal too.
func TestAnExplicitOtherRuntimeIsHonouredSilently(t *testing.T) {
	f := newFixture(t, "micropod-engine")
	other := f.engine("other-engine")
	r := f.run(nil, "-H", other.Host, "version", "--format", serverFormat)
	if r.code != 0 || r.out != "Docker Engine - Community 29.1.0\n" || r.err != "" {
		t.Fatalf("%+v", r)
	}
	if got := f.terminalErr(t, nil, "-H", other.Host, "version", "--format", serverFormat); got != "" {
		t.Fatalf("on a terminal: %q", got)
	}
	s := f.engine("micropod-engine")
	if r := f.run(nil, "-H", s.Host, "version", "--format", serverFormat); r.err != "" || r.code != 0 {
		t.Fatalf("an explicit Micropod endpoint is silent: %+v", r)
	}
}

func TestAStoppedMachineIsNamedInDockersWords(t *testing.T) {
	f := newFixture(t, "")
	r := f.run(nil, "info")
	if r.code != 1 || !strings.HasPrefix(r.out, "Client: Micropod\n") || !strings.HasSuffix(r.out, "\nServer:\n") {
		t.Fatalf("%+v", r)
	}
	if !strings.HasPrefix(r.err, "failed to connect to the docker API at "+f.machineHost()+"; ") {
		t.Fatalf("%q", r.err)
	}
}

func TestVersionAndHelpSayMicropod(t *testing.T) {
	f := newFixture(t, "")
	r := f.run(nil, "--version")
	if r.code != 0 || !strings.HasPrefix(r.out, "Docker version 27.5.1+micropod.dev, build ") {
		t.Fatalf("%+v", r)
	}
	r = f.run(nil, "--help")
	for _, want := range []string{"  version      Show the Docker version information", "  run          Create and run", "  build        Build an image",
		"  update     * Update configuration",
		"  swarm      - Manage Swarm", "  context      Manage contexts", DocsURL} {
		if !strings.Contains(r.out, want) {
			t.Errorf("help lacks %q:\n%s", want, r.out)
		}
	}
}

// Every command it does not serve fails loudly, whatever its flags, with
// docker's exit code for a refused command; nothing is attempted.
func TestCommandsNotServedFailLoudly(t *testing.T) {
	f := newFixture(t, "")
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"update", "--memory", "1g", "x"}, 1, "micropod docker: `docker update` is not supported yet"},
		{[]string{"container", "update", "x"}, 1, "micropod docker: `docker container update` is not supported yet"},
		{[]string{"manifest", "inspect", "x"}, 1, "micropod docker: `docker manifest inspect` is not supported yet"},
		{[]string{"compose", "watch"}, 1, "micropod docker: `docker compose watch` is not supported yet"},
		{[]string{"buildx", "bake"}, 1, "micropod docker: `docker buildx bake` is not supported yet"},
		{[]string{"buildx", "create", "--name", "x"}, 1, "micropod docker: `docker buildx create` is not available: Micropod engines build with their own BuildKit"},
		{[]string{"swarm", "init"}, 1, "micropod docker: `docker swarm init` is not available: Micropod engines run no swarm"},
		{[]string{"context", "export", "x"}, 1, "micropod docker: `docker context export` is not supported yet"},
	} {
		r := f.run(nil, tc.args...)
		if r.code != tc.code || !strings.HasPrefix(r.err, tc.want) || r.out != "" {
			t.Errorf("%v: %+v", tc.args, r)
		}
	}
}

func TestInvokedAsDockerComposeItIsDockerCompose(t *testing.T) {
	f := newFixture(t, "")
	var out, errOut bytes.Buffer
	code := Main(context.Background(), []string{"/Users/u/.micropod/bin/docker-compose", "watch"},
		Streams{In: strings.NewReader(""), Out: &out, Err: &errOut}, func(k string) string { return f.env[k] })
	if code != 1 || !strings.HasPrefix(errOut.String(), "micropod docker: `docker compose watch` is not supported yet") {
		t.Fatalf("%d %q", code, errOut.String())
	}
}

func TestTLSIsRefusedByName(t *testing.T) {
	f := newFixture(t, "micropod-engine")
	r := f.run(nil, "--tlsverify", "version")
	if r.code != 1 || !strings.Contains(r.err, "TLS to the engine (--tls, --tlsverify) is not supported yet") {
		t.Fatalf("%+v", r)
	}
}

// An endpoint docker reaches over TLS is refused before anything is sent,
// MICROPOD_DOCKER_PASSTHROUGH=1 or not. Plain HTTP to it would let whoever
// answers on that address (as this listener does) be the engine, and a
// pull hands it X-Registry-Auth: config.json's login, in the clear.
func TestPassthroughNeverSendsATLSEndpointPlainText(t *testing.T) {
	var mu sync.Mutex
	var received []string
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		received = append(received, r.Method+" "+r.URL.Path+" X-Registry-Auth="+r.Header.Get("X-Registry-Auth"))
		mu.Unlock()
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(plain.Close)
	f := newFixture(t, "micropod-engine")
	auth := base64.StdEncoding.EncodeToString([]byte("user:secret"))
	if err := os.WriteFile(filepath.Join(f.config, "config.json"),
		[]byte(`{"auths":{"private.example":{"auth":"`+auth+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	host := "tcp://" + plain.Listener.Addr().String()
	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
		hint string
	}{
		{"DOCKER_HOST", map[string]string{"DOCKER_HOST": host, "DOCKER_TLS_VERIFY": "1"}, nil, "unset DOCKER_HOST"},
		{"--context default", map[string]string{"DOCKER_HOST": host, "DOCKER_TLS_VERIFY": "1"},
			[]string{"--context", "default"}, "unset DOCKER_HOST"},
		{"-H", map[string]string{"DOCKER_TLS": "1"}, []string{"-H", host}, "leave out -H"},
	} {
		for _, passthrough := range []string{"1", ""} {
			env := map[string]string{"MICROPOD_DOCKER_PASSTHROUGH": passthrough}
			maps.Copy(env, tc.env)
			r := f.run(env, append(tc.args, "pull", "private.example/team/app:1")...)
			if r.code != 1 || !strings.Contains(r.err, ": TLS to the engine is not supported yet\n") ||
				!strings.Contains(r.err, "a docker CLI that speaks TLS for it, or "+tc.hint+" for the Micropod engine") {
				t.Errorf("%s, passthrough %q: %+v", tc.name, passthrough, r)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) > 0 {
		t.Fatalf("sent in plain text to a TLS endpoint:\n%s", strings.Join(received, "\n"))
	}
}

// The notice is printed once per invocation, however many times the
// command asks for its client.
func TestTheNoticeIsPrintedOnce(t *testing.T) {
	f := newFixture(t, "micropod-engine")
	env := map[string]string{"DOCKER_HOST": "unix://" + filepath.Join(f.home, "gone.sock")}
	for k, v := range f.env {
		env[k] = v
	}
	var errOut bytes.Buffer
	c := &CLI{streams: Streams{Out: &bytes.Buffer{}, Err: &errOut}, getenv: func(k string) string { return env[k] },
		home: f.home, readOnly: true}
	c.identify = defaultIdentify(c.getenv)
	for i := 0; i < 3; i++ {
		if _, err := c.Client(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Count(errOut.String(), "\n") != 1 {
		t.Fatalf("%q", errOut.String())
	}
}
