package endpoint

import (
	"context"
	"errors"
	"strings"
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
// as not, and fails for hosts nothing answers on; it records what it was
// asked.
type identifier struct {
	micropod map[string]bool
	down     map[string]bool
	asked    []string
}

func (f *identifier) identify(_ context.Context, host string) (engine.Identity, error) {
	f.asked = append(f.asked, host)
	if f.down[host] {
		return engine.Identity{}, errors.New("nothing listens")
	}
	return engine.Identity{Micropod: f.micropod[host], Ping: engine.Ping{APIVersion: "1.47"}}, nil
}

func TestDecide(t *testing.T) {
	const runner = "unix:///Users/u/.cuttlefish/runners/r1/docker.sock" // a Micropod-identified proxy
	const orb = "unix:///Users/u/.orbstack/run/docker.sock"
	const dead = "unix:///Users/u/.docker/run/docker.sock"
	ids := &identifier{micropod: map[string]bool{runner: true, machine: true}, down: map[string]bool{dead: true}}
	missing := &config.NotFoundError{Name: "gone", Err: errors.New("open meta.json: no such file or directory")}
	for _, tc := range []struct {
		name        string
		r           Resolved
		passthrough bool
		host        string
		notice      string // a substring; "" means no notice
		err         string
	}{
		{name: "nothing chosen: the machine, silently", r: Resolved{Source: SourceDefault, Host: DockerDefaultHost, Context: "default"},
			host: machine},
		{name: "ambient Micropod proxy: kept, silently", r: Resolved{Source: SourceEnvHost, Host: runner, Value: runner},
			host: runner},
		{name: "the current context on a Micropod proxy: kept, silently",
			r: Resolved{Source: SourceConfig, Host: runner, Value: "cuttlefish-rig", Context: "cuttlefish-rig"}, host: runner},
		{name: "ambient other runtime: replaced", r: Resolved{Source: SourceEnvHost, Host: orb, Value: orb},
			host: machine, notice: "micropod docker: DOCKER_HOST=" + orb + " does not answer as a Micropod engine; using the Micropod engine at " + machine + " instead (MICROPOD_DOCKER_PASSTHROUGH=1 keeps it)"},
		{name: "ambient dead socket: replaced", r: Resolved{Source: SourceEnvContext, Host: dead, Value: "desktop-linux"},
			host: machine, notice: "DOCKER_CONTEXT=desktop-linux (" + dead + ") does not answer as a Micropod engine"},
		{name: "current context of another runtime: replaced, with the fix",
			r:    Resolved{Source: SourceConfig, Host: orb, Value: "orbstack", Context: "orbstack"},
			host: machine, notice: "`docker context use default` stops this"},
		{name: "ambient context that does not exist: replaced",
			r: Resolved{Source: SourceEnvContext, Value: "gone", Err: missing}, host: machine,
			notice: "DOCKER_CONTEXT=gone cannot be used (context \"gone\": context not found"},
		{name: "explicit Micropod: silent", r: Resolved{Source: SourceFlagContext, Host: runner, Value: "cuttlefish-rig"},
			host: runner},
		{name: "explicit other runtime: honoured, with a line", r: Resolved{Source: SourceFlagHost, Host: orb, Value: orb},
			host: orb, notice: "micropod docker: -H " + orb + " does not answer as a Micropod engine; using it because it was given explicitly"},
		{name: "explicit dead: honoured, with a line", r: Resolved{Source: SourceFlagContext, Host: dead, Value: "desktop-linux"},
			host: dead, notice: "--context desktop-linux (" + dead + ") does not answer"},
		{name: "explicit context that does not exist: docker's error",
			r:   Resolved{Source: SourceFlagContext, Value: "gone", Err: missing},
			err: "Failed to initialize: unable to resolve docker endpoint: context \"gone\": context not found"},
		{name: "passthrough: as resolved, silently", r: Resolved{Source: SourceEnvHost, Host: orb, Value: orb},
			passthrough: true, host: orb},
		{name: "passthrough of nothing: docker's default", r: Resolved{Source: SourceDefault, Host: DockerDefaultHost},
			passthrough: true, host: DockerDefaultHost},
	} {
		d, err := Decide(context.Background(), tc.r, tc.passthrough, machine, ids.identify)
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
		if strings.Contains(d.Notice, "\n") {
			t.Errorf("%s: a notice is one line", tc.name)
		}
	}
	ids.asked = nil
	_, _ = Decide(context.Background(), Resolved{Source: SourceDefault}, false, machine, ids.identify)
	_, _ = Decide(context.Background(), Resolved{Source: SourceEnvHost, Host: orb}, true, machine, ids.identify)
	if len(ids.asked) != 0 {
		t.Fatalf("the default and passthrough identify nothing: asked %v", ids.asked)
	}
}
