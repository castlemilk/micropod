package conformance

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/castlemilk/micropod/dockercli/internal/cli"
)

// TestLive runs the container lifecycle against a real engine: opt in
// with MICROPOD_DOCKER_LIVE=1 (DOCKER_HOST, else the Micropod machine's
// socket). It uses only busybox:1.36.1 already on the engine (it pulls
// nothing), one container at a time, every one labelled
// io.micropod.conformance=1 and removed at the end. With
// MICROPOD_DOCKER_ORACLE set, every step also runs the upstream CLI
// against the same engine and the two must print the same and exit alike.
//
// No CI lane runs it: the only engines are production CI rigs. Run it by
// hand on a quiet engine.
func TestLive(t *testing.T) {
	if os.Getenv("MICROPOD_DOCKER_LIVE") != "1" {
		t.Skip("MICROPOD_DOCKER_LIVE=1 runs this against a real engine")
	}
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		home, _ := os.UserHomeDir()
		host = "unix://" + filepath.Join(home, ".micropod", "hvf", "run", "docker.sock")
	}
	oracle := os.Getenv("MICROPOD_DOCKER_ORACLE")
	config := t.TempDir()
	name := fmt.Sprintf("mpd-conf-live-%d", os.Getpid())
	const image = "busybox:1.36.1"
	label := []string{"--label", "io.micropod.conformance=1"}
	env := map[string]string{"DOCKER_HOST": host, "DOCKER_CONFIG": config, "HOME": os.Getenv("HOME"), "PATH": "/usr/bin:/bin"}
	ours := func(stdin string, args ...string) Output {
		var out, errOut bytes.Buffer
		code := cli.Main(context.Background(), append([]string{"docker"}, args...),
			cli.Streams{In: strings.NewReader(stdin), Out: &out, Err: &errOut}, func(k string) string { return env[k] })
		return Output{Stdout: out.String(), Stderr: errOut.String(), Code: code}
	}
	theirs := func(stdin string, args ...string) Output {
		cmd := exec.Command(oracle, args...)
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr, cmd.Stdin = &out, &errOut, strings.NewReader(stdin)
		code := 0
		if err := cmd.Run(); err != nil {
			ee, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatal(err)
			}
			code = ee.ExitCode()
		}
		return Output{Stdout: out.String(), Stderr: errOut.String(), Code: code}
	}
	t.Cleanup(func() { ours("", "rm", "-f", name, name+"-o") })
	type step struct {
		stdin string
		args  []string
		// want is the stdout expected ("" to check only the exit code).
		want string
		code int
		// same: the oracle's output must be identical (no IDs or times).
		same bool
	}
	steps := []step{
		{args: append(append([]string{"run", "--rm", "--pull", "never"}, label...), image, "echo", "hello"), want: "hello\n", same: true},
		{args: append(append([]string{"run", "--rm", "--pull", "never"}, label...), image, "sh", "-c", "echo out; echo err >&2; exit 3"), want: "out\n", code: 3, same: true},
		{stdin: "piped\n", args: append(append([]string{"run", "--rm", "-i", "--pull", "never"}, label...), image, "cat"), want: "piped\n", same: true},
		{args: append(append([]string{"run", "--rm", "--pull", "never"}, label...), image, "nosuchcmd"), code: 127},
		{args: append(append([]string{"run", "-d", "--name", "{NAME}", "--pull", "never"}, label...), image, "sleep", "300")},
		{args: []string{"exec", "{NAME}", "echo", "in"}, want: "in\n", same: true},
		{args: []string{"exec", "{NAME}", "sh", "-c", "exit 4"}, code: 4, same: true},
		{args: []string{"inspect", "-f", "{{.State.Status}} {{index .Config.Labels \"io.micropod.conformance\"}}", "{NAME}"}, want: "running 1\n"},
		{args: []string{"ps", "--filter", "name={NAME}", "--format", "{{.Names}} {{.State}}"}, want: "{NAME} running\n"},
		{args: []string{"cp", "{NAME}:/etc/hostname", config + "/hostname"}},
		{args: []string{"logs", "{NAME}"}},
		{args: []string{"stop", "-t", "1", "{NAME}"}, want: "{NAME}\n"},
		{args: []string{"wait", "{NAME}"}},
		{args: []string{"rm", "{NAME}"}, want: "{NAME}\n"},
		{args: []string{"rm", "{NAME}"}, code: 1},
	}
	for _, s := range steps {
		for _, who := range []string{"micropod", "oracle"} {
			if who == "oracle" && (oracle == "" || !s.same) {
				continue
			}
			n := name
			if who == "oracle" {
				n = name + "-o"
			}
			args := make([]string, len(s.args))
			for i, a := range s.args {
				args[i] = strings.ReplaceAll(a, "{NAME}", n)
			}
			run := ours
			if who == "oracle" {
				run = theirs
			}
			got := run(s.stdin, args...)
			want := strings.ReplaceAll(s.want, "{NAME}", n)
			if got.Code != s.code || want != "" && got.Stdout != want {
				t.Errorf("%s %v: %+v, want stdout %q and exit %d", who, args, got, want, s.code)
			}
		}
	}
}
