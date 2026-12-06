package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/config"
)

// Every command is classified (access.go), and nothing is classified that
// is not a command: a new command without a classification fails here.
func TestEveryCommandIsClassified(t *testing.T) {
	c := &CLI{getenv: func(string) string { return "" }}
	root := c.rootCommand()
	seen := map[string]bool{}
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		if cmd != root {
			path := commandPath(cmd)
			seen[path] = true
			if _, ok := readOnly[path]; !ok {
				t.Errorf("%q is not classified in access.go: say whether it can change or remove anything on an engine", path)
			}
		}
		for _, sub := range cmd.Commands() {
			walk(sub)
		}
	}
	walk(root)
	for path := range readOnly {
		if !seen[path] {
			t.Errorf("access.go classifies %q, which is not a command", path)
		}
	}
}

// A stale current context (a stopped runtime's socket): a command that
// reads is served by the Micropod engine with one line saying so; one that
// can change or remove anything fails as docker fails, with one line
// naming the way to the Micropod engine, and never reaches it, nor asks a
// prune's question.
func TestACommandThatChangesThingsNeverLandsOnAnEngineNobodyAddressed(t *testing.T) {
	f := newFixture(t, "")
	machine := f.engine("micropod-engine")
	if err := os.Symlink(machine.Socket, filepath.Join(f.machine, "run", "docker.sock")); err != nil {
		t.Fatal(err)
	}
	gone := "unix://" + filepath.Join(f.home, "desktop.sock")
	store := config.NewStore(f.config)
	if err := store.Create(config.Context{Name: "desktop-linux", Endpoints: map[string]config.Endpoint{"docker": {Host: gone}}}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load(f.config)
	cfg.SetCurrentContext("desktop-linux")
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	refused := "failed to connect to the docker API at " + gone + "; check if the path is correct and if the daemon " +
		"is running: dial unix " + strings.TrimPrefix(gone, "unix://") + ": connect: no such file or directory\n" +
		"micropod docker: the current context \"desktop-linux\" (" + gone + ") is not answering (no such socket); " +
		"this command can change what it acts on, so it is not sent to the Micropod engine instead " +
		"(`docker context use micropod` addresses the Micropod engine)\n"
	for _, args := range [][]string{
		{"rm", "-f", "web"}, {"rmi", "-f", "busybox"}, {"system", "prune", "-af"}, {"system", "prune"},
		{"volume", "prune", "-af"}, {"container", "prune"}, {"image", "prune", "-a"}, {"network", "prune", "-f"},
		{"run", "--rm", "busybox", "true"}, {"create", "busybox"}, {"start", "web"}, {"stop", "web"},
		{"kill", "web"}, {"exec", "web", "true"}, {"tag", "busybox", "x"}, {"pull", "busybox"},
		{"cp", "web:/etc/hostname", "-"}, {"volume", "rm", "v"}, {"network", "rm", "n"}, {"volume", "create"},
		{"container", "rm", "web"}, {"image", "rm", "busybox"}, {"rename", "a", "b"}, {"attach", "web"},
	} {
		var out, errOut bytes.Buffer
		env := map[string]string{}
		for k, v := range f.env {
			env[k] = v
		}
		code := Main(context.Background(), append([]string{"docker"}, args...),
			Streams{In: strings.NewReader("y\n"), Out: &out, Err: &errOut}, func(k string) string { return env[k] })
		if code != 1 || errOut.String() != refused || out.Len() != 0 {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want exit 1 and\n%s", args, code, out.String(), errOut.String(), refused)
		}
	}
	if got := machine.Requests(); len(got) != 0 {
		t.Fatalf("a command that changes things reached the Micropod engine: %+v", got[0])
	}
	r := f.run(nil, "version", "--format", serverFormat)
	if r.code != 0 || r.out != "Micropod micropod\n" || !strings.Contains(r.err, "using the Micropod engine at") {
		t.Fatalf("a read on the stale context: %+v", r)
	}
}

// A prune's question names the engine it acts on when that is not a
// Micropod engine.
func TestAPrunesQuestionNamesAnEngineThatIsNotMicropods(t *testing.T) {
	f := newFixture(t, "micropod-engine")
	other := f.engine("other-engine")
	var out, errOut bytes.Buffer
	env := map[string]string{"DOCKER_HOST": other.Host}
	for k, v := range f.env {
		env[k] = v
	}
	code := Main(context.Background(), []string{"docker", "container", "prune"},
		Streams{In: strings.NewReader("n\n"), Out: &out, Err: &errOut}, func(k string) string { return env[k] })
	want := "WARNING! This will remove all stopped containers.\nThis acts on the engine at " + other.Host +
		", which is not a Micropod engine.\nAre you sure you want to continue? [y/N] "
	if code != 0 || out.String() != want || !strings.Contains(errOut.String(), "does not answer as a Micropod engine") {
		t.Fatalf("exit %d\nstdout %q\nstderr %q\nwant stdout %q", code, out.String(), errOut.String(), want)
	}
	// On the Micropod engine, docker's question as docker asks it.
	r := f.run(nil, "container", "prune")
	if r.code != 0 || r.out != "WARNING! This will remove all stopped containers.\nAre you sure you want to continue? [y/N] " {
		t.Fatalf("%+v", r)
	}
}
