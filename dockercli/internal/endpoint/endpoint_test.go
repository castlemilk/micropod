package endpoint

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/castlemilk/micropod/dockercli/internal/config"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
)

func store(t *testing.T, contexts map[string]string) (*config.Store, string) {
	t.Helper()
	dir := t.TempDir()
	s := config.NewStore(dir)
	for name, host := range contexts {
		if err := s.Create(config.Context{Name: name, Endpoints: map[string]config.Endpoint{"docker": {Host: host}}}); err != nil {
			t.Fatal(err)
		}
	}
	return s, dir
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// docker's precedence: --context, -H, DOCKER_HOST, DOCKER_CONTEXT, the
// configuration's current context, the default.
func TestResolveFollowsDockersPrecedence(t *testing.T) {
	s, _ := store(t, map[string]string{"orbstack": "unix:///orb.sock", "micropod": "unix:///mp.sock"})
	current := &config.File{CurrentContext: "orbstack"}
	for _, tc := range []struct {
		name    string
		in      Inputs
		host    string
		context string
		source  Source
	}{
		{"nothing", Inputs{}, DockerDefaultHost, "default", SourceDefault},
		{"current context", Inputs{Config: current}, "unix:///orb.sock", "orbstack", SourceConfig},
		{"DOCKER_CONTEXT over the current context",
			Inputs{Config: current, Getenv: env(map[string]string{EnvContext: "micropod"})}, "unix:///mp.sock", "micropod",
			SourceEnvContext},
		{"DOCKER_HOST over DOCKER_CONTEXT",
			Inputs{Config: current, Getenv: env(map[string]string{EnvContext: "micropod", EnvHost: "unix:///h.sock"})},
			"unix:///h.sock", "default", SourceEnvHost},
		{"-H over DOCKER_HOST",
			Inputs{FlagHosts: []string{"/f.sock"}, Getenv: env(map[string]string{EnvHost: "unix:///h.sock"})},
			"unix:///f.sock", "default", SourceFlagHost},
		{"--context over everything",
			Inputs{FlagContext: "micropod", Config: current, Getenv: env(map[string]string{EnvHost: "unix:///h.sock"})},
			"unix:///mp.sock", "micropod", SourceFlagContext},
		{"--context default with DOCKER_HOST",
			Inputs{FlagContext: "default", Getenv: env(map[string]string{EnvHost: "unix:///h.sock"})},
			"unix:///h.sock", "default", SourceFlagContext},
	} {
		in := tc.in
		in.Store = s
		if in.Getenv == nil {
			in.Getenv = env(nil)
		}
		r, err := Resolve(in)
		if err != nil || r.Err != nil {
			t.Fatalf("%s: %v %v", tc.name, err, r.Err)
		}
		if r.Host != tc.host || r.Context != tc.context || r.Source != tc.source {
			t.Errorf("%s: %+v, want %s %s %s", tc.name, r, tc.host, tc.context, tc.source)
		}
	}
}

func TestResolveRefusesWhatDockerRefuses(t *testing.T) {
	s, _ := store(t, nil)
	_, err := Resolve(Inputs{FlagHosts: []string{"unix:///a"}, FlagContext: "b", Getenv: env(nil), Store: s})
	if !errors.Is(err, ConflictError) {
		t.Fatal(err)
	}
	if _, err := Resolve(Inputs{FlagHosts: []string{"/a", "/b"}, Getenv: env(nil), Store: s}); err == nil {
		t.Fatal("two -H")
	}
	r, err := Resolve(Inputs{Getenv: env(map[string]string{EnvContext: "nope"}), Store: s})
	var nf *config.NotFoundError
	if err != nil || !errors.As(r.Err, &nf) {
		t.Fatalf("a missing context is the resolution's error: %v %v", err, r.Err)
	}
}

func TestParseHost(t *testing.T) {
	for in, want := range map[string]string{
		"/x.sock":          "unix:///x.sock",
		"unix:///x.sock":   "unix:///x.sock",
		"tcp://10.0.0.1":   "tcp://10.0.0.1:2375",
		"tcp://h:1234":     "tcp://h:1234",
		"10.0.0.1:2376":    "tcp://10.0.0.1:2376",
		"ssh://u@h":        "ssh://u@h",
		"":                 DockerDefaultHost,
		"  /trimmed.sock ": "unix:///trimmed.sock",
	} {
		got, err := ParseHost(in)
		if err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	if _, err := ParseHost("http2://x"); err == nil {
		t.Error("an unknown scheme is refused")
	}
}

func TestMachineHost(t *testing.T) {
	if got := MachineHost(env(nil), "/Users/u"); got != "unix:///Users/u/.micropod/hvf/run/docker.sock" {
		t.Fatal(got)
	}
	if got := MachineHost(env(map[string]string{EnvMachineRoot: "/m"}), "/Users/u"); got != "unix:///m/run/docker.sock" {
		t.Fatal(got)
	}
	if got := MachineHost(env(map[string]string{EnvMachineRoot: "~/r"}), "/Users/u"); got != "unix:///Users/u/r/run/docker.sock" {
		t.Fatal(got)
	}
}

const machine = "unix:///Users/u/.micropod/hvf/run/docker.sock"

// identifier answers for hosts that are Micropod engines, reports others
// as not, and fails with the given error for the rest; it records what it
// was asked.
type identifier struct {
	micropod map[string]bool
	errs     map[string]error
	asked    []string
}

func (f *identifier) identify(_ context.Context, host string) (engine.Identity, error) {
	f.asked = append(f.asked, host)
	if err := f.errs[host]; err != nil {
		return engine.Identity{}, err
	}
	return engine.Identity{Micropod: f.micropod[host], Ping: engine.Ping{APIVersion: "1.47"}}, nil
}

func dialError(host string, errno syscall.Errno) error {
	return &engine.ConnectError{Host: host, Err: &net.OpError{Op: "dial", Net: "unix",
		Err: os.NewSyscallError("connect", errno)}}
}

func TestDecide(t *testing.T) {
	const runner = "unix:///Users/u/.cuttlefish/runners/r1/docker.sock" // a Micropod-identified proxy
	const orb = "unix:///Users/u/.orbstack/run/docker.sock"             // another runtime that answers
	const gone = "unix:///Users/u/.docker/run/docker.sock"              // a removed runtime's socket
	const refusing = "unix:///Users/u/.colima/default/docker.sock"      // a stopped runtime's socket
	const remote = "tcp://build-box:2375"
	const slow = "unix:///Users/u/slow.sock"
	ids := &identifier{micropod: map[string]bool{runner: true, machine: true}, errs: map[string]error{
		gone:          dialError(gone, syscall.ENOENT),
		refusing:      dialError(refusing, syscall.ECONNREFUSED),
		remote:        &engine.ConnectError{Host: remote, Err: errors.New("i/o timeout")},
		slow:          &engine.ConnectError{Host: slow, Err: context.DeadlineExceeded},
		"ssh://u@box": &engine.UnsupportedError{What: "the ssh:// docker host scheme"},
	}}
	missing := &config.NotFoundError{Name: "gone", Err: errors.New("open meta.json: no such file or directory")}
	for _, tc := range []struct {
		name        string
		r           Resolved
		passthrough bool
		readOnly    bool
		host        string
		notice      string // a substring; "" means no notice
		aside       string // the same, for the terminal-only line
		err         string
	}{
		{name: "nothing chosen: the machine, silently", r: Resolved{Source: SourceDefault, Host: DockerDefaultHost, Context: "default"},
			host: machine},
		{name: "nothing chosen, a command that changes things: the machine, silently",
			r: Resolved{Source: SourceDefault, Host: DockerDefaultHost, Context: "default"}, readOnly: false, host: machine},
		{name: "ambient Micropod proxy: kept, silently", r: Resolved{Source: SourceEnvHost, Host: runner, Value: runner},
			host: runner},
		{name: "the current context on a Micropod proxy: kept, silently",
			r: Resolved{Source: SourceConfig, Host: runner, Value: "cuttlefish-rig", Context: "cuttlefish-rig"}, host: runner},
		{name: "ambient other runtime that answers: used as configured, with a line on a terminal",
			r: Resolved{Source: SourceEnvHost, Host: orb, Value: orb}, host: orb,
			aside: "micropod docker: DOCKER_HOST=" + orb + " does not answer as a Micropod engine; using it as configured (unset DOCKER_HOST for the Micropod engine; MICROPOD_DOCKER_PASSTHROUGH=1 silences this)"},
		{name: "the current context of another runtime: used, with the way back",
			r:    Resolved{Source: SourceConfig, Host: orb, Value: "orbstack", Context: "orbstack"},
			host: orb, aside: "`docker context use default` switches to the Micropod engine"},
		{name: "ambient tcp:// that does not answer: used as configured, never replaced",
			r: Resolved{Source: SourceEnvHost, Host: remote, Value: remote}, host: remote, aside: "using it as configured"},
		{name: "ambient socket that answers slowly: used as configured",
			r: Resolved{Source: SourceEnvHost, Host: slow, Value: slow}, host: slow, aside: "using it as configured"},
		{name: "ambient socket that does not exist: replaced for a command that changes nothing",
			r: Resolved{Source: SourceEnvContext, Host: gone, Value: "desktop-linux"}, readOnly: true, host: machine,
			notice: "micropod docker: DOCKER_CONTEXT=desktop-linux (" + gone + ") is not answering (no such socket); using the Micropod engine at " + machine + " instead (MICROPOD_DOCKER_PASSTHROUGH=1 keeps it)"},
		{name: "ambient socket that refuses connections: replaced for a command that changes nothing",
			r: Resolved{Source: SourceConfig, Host: refusing, Value: "colima"}, readOnly: true, host: machine,
			notice: "is not answering (it refuses connections)"},
		{name: "a stale current context, a command that changes things: docker's failure, never the machine",
			r: Resolved{Source: SourceConfig, Host: gone, Value: "desktop-linux"},
			err: "failed to connect to the docker API at " + gone + "; check if the path is correct and if the daemon is running: " +
				"dial unix: connect: no such file or directory\nmicropod docker: the current context \"desktop-linux\" (" + gone +
				") is not answering (no such socket); this command can change what it acts on, so it is not sent to the " +
				"Micropod engine instead (`docker context use micropod` addresses the Micropod engine)"},
		{name: "a stopped runtime under DOCKER_HOST, a command that changes things: docker's failure",
			r:   Resolved{Source: SourceEnvHost, Host: refusing, Value: refusing},
			err: "Cannot connect to the Docker daemon at " + refusing + ". Is the docker daemon running?\nmicropod docker: DOCKER_HOST=" + refusing + " is not answering (it refuses connections); this command can change what it acts on, so it is not sent to the Micropod engine instead (unset DOCKER_HOST addresses the Micropod engine)"},
		{name: "ambient ssh:// is refused by name, nothing else tried",
			r:   Resolved{Source: SourceEnvHost, Host: "ssh://u@box", Value: "ssh://u@box"},
			err: "micropod docker: DOCKER_HOST=ssh://u@box: the ssh:// docker host scheme is not supported yet"},
		{name: "ambient TLS endpoint is refused by name", r: Resolved{Source: SourceEnvHost, Host: remote, Value: remote, TLS: true},
			err: "micropod docker: DOCKER_HOST=" + remote + ": TLS to the engine is not supported yet\nmicropod docker: " +
				"this command speaks no TLS and sends nothing in plain text to an endpoint docker reaches over TLS, " +
				"MICROPOD_DOCKER_PASSTHROUGH=1 or not; use a docker CLI that speaks TLS for it, or unset DOCKER_HOST for the Micropod engine"},
		{name: "passthrough of a TLS endpoint: refused, never plain HTTP",
			r: Resolved{Source: SourceEnvHost, Host: remote, Value: remote, TLS: true}, passthrough: true,
			err: "micropod docker: DOCKER_HOST=" + remote + ": TLS to the engine is not supported yet\n"},
		{name: "explicit TLS context: refused, with the way back",
			r: Resolved{Source: SourceFlagContext, Host: remote, Value: "secure", Context: "secure", TLS: true}, passthrough: true,
			err: "or leave out --context for the Micropod engine"},
		{name: "a TLS current context: refused, with the way back",
			r:   Resolved{Source: SourceConfig, Host: remote, Value: "secure", Context: "secure", TLS: true},
			err: "or `docker context use micropod` for the Micropod engine"},
		{name: "ambient context that does not exist: docker's error",
			r:   Resolved{Source: SourceEnvContext, Value: "gone", Err: missing},
			err: "Failed to initialize: unable to resolve docker endpoint: context \"gone\": context not found"},
		{name: "explicit Micropod: silent", r: Resolved{Source: SourceFlagContext, Host: runner, Value: "cuttlefish-rig"},
			host: runner},
		{name: "explicit other runtime: honoured, silently, as docker", r: Resolved{Source: SourceFlagHost, Host: orb, Value: orb},
			host: orb},
		{name: "explicit dead socket: honoured, never replaced", r: Resolved{Source: SourceFlagContext, Host: gone, Value: "desktop-linux"},
			host: gone},
		{name: "explicit context that does not exist: docker's error",
			r:   Resolved{Source: SourceFlagContext, Value: "gone", Err: missing},
			err: "Failed to initialize: unable to resolve docker endpoint: context \"gone\": context not found"},
		{name: "explicit ssh://: refused by name", r: Resolved{Source: SourceFlagHost, Host: "ssh://u@box", Value: "ssh://u@box"},
			err: "micropod docker: -H ssh://u@box: the ssh:// docker host scheme is not supported yet"},
		{name: "passthrough: as resolved, silently", r: Resolved{Source: SourceEnvHost, Host: orb, Value: orb},
			passthrough: true, host: orb},
		{name: "passthrough of nothing: docker's default", r: Resolved{Source: SourceDefault, Host: DockerDefaultHost},
			passthrough: true, host: DockerDefaultHost},
	} {
		d, err := Decide(context.Background(), tc.r, tc.passthrough, tc.readOnly, machine, ids.identify)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: error %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if d.Host != tc.host {
			t.Errorf("%s: host %s, want %s", tc.name, d.Host, tc.host)
		}
		if (tc.notice == "") != (d.Notice == "") || !strings.Contains(d.Notice, tc.notice) {
			t.Errorf("%s: notice %q, want %q", tc.name, d.Notice, tc.notice)
		}
		if (tc.aside == "") != (d.Aside == "") || !strings.Contains(d.Aside, tc.aside) {
			t.Errorf("%s: terminal line %q, want %q", tc.name, d.Aside, tc.aside)
		}
		if strings.Contains(d.Notice+d.Aside, "\n") {
			t.Errorf("%s: a notice is one line", tc.name)
		}
	}
	ids.asked = nil
	_, _ = Decide(context.Background(), Resolved{Source: SourceDefault}, false, false, machine, ids.identify)
	_, _ = Decide(context.Background(), Resolved{Source: SourceEnvHost, Host: orb}, true, false, machine, ids.identify)
	_, _ = Decide(context.Background(), Resolved{Source: SourceEnvHost, Host: remote, TLS: true}, false, false, machine, ids.identify)
	if len(ids.asked) != 0 {
		t.Fatalf("the default, passthrough and a TLS endpoint identify nothing: asked %v", ids.asked)
	}
	var unsupported *engine.UnsupportedError
	if _, err := Decide(context.Background(), Resolved{Source: SourceEnvHost, Host: remote, TLS: true}, true, false, machine,
		ids.identify); !errors.As(err, &unsupported) {
		t.Fatalf("a TLS endpoint is not served yet: %v", err)
	}
}

// A context with TLS material, or a tcp:// host under DOCKER_TLS_VERIFY,
// needs TLS.
func TestResolveMarksTLS(t *testing.T) {
	s, dir := store(t, map[string]string{"secure": "tcp://box:2376", "plain": "unix:///p.sock"})
	tlsDir := filepath.Join(s.TLSDir("secure"), "docker")
	if err := os.MkdirAll(tlsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(tlsDir, "ca.pem"), []byte("x"), 0o600)
	_ = dir
	for name, want := range map[string]bool{"secure": true, "plain": false} {
		r, err := Resolve(Inputs{FlagContext: name, Getenv: env(nil), Store: s})
		if err != nil || r.TLS != want {
			t.Errorf("%s: TLS %v %v", name, r.TLS, err)
		}
	}
	r, _ := Resolve(Inputs{Getenv: env(map[string]string{EnvHost: "tcp://box:2376", "DOCKER_TLS_VERIFY": "1"}), Store: s})
	if !r.TLS {
		t.Error("DOCKER_TLS_VERIFY with a tcp host")
	}
	r, _ = Resolve(Inputs{Getenv: env(map[string]string{EnvHost: "unix:///x.sock", "DOCKER_TLS_VERIFY": "1"}), Store: s})
	if r.TLS {
		t.Error("TLS means nothing to a unix socket")
	}
	// The default context, named, is DOCKER_HOST with docker's TLS settings.
	tlsHost := map[string]string{EnvHost: "tcp://box:2376", "DOCKER_TLS_VERIFY": "1"}
	if r, _ := Resolve(Inputs{FlagContext: "default", Getenv: env(tlsHost), Store: s}); !r.TLS || r.Host != "tcp://box:2376" {
		t.Errorf("--context default: %+v", r)
	}
	if r, _ := Resolve(Inputs{Getenv: env(map[string]string{EnvContext: "default", "DOCKER_TLS": "1"}), Store: s}); r.TLS {
		t.Errorf("DOCKER_CONTEXT=default without DOCKER_HOST is the default socket: %+v", r)
	}
	if r, _ := Resolve(Inputs{FlagContext: "default", Getenv: env(map[string]string{EnvHost: "tcp://box:2375"}), Store: s}); r.TLS {
		t.Errorf("a tcp host without DOCKER_TLS_VERIFY: %+v", r)
	}
}
