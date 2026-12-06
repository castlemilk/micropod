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
	"time"

	"github.com/castlemilk/micropod/dockercli/internal/cli"
)

// TestLive runs the container lifecycle against a real engine: opt in
// with MICROPOD_DOCKER_LIVE=1 (DOCKER_HOST, else the Micropod machine's
// socket). It uses only busybox:1.36.1 already on the engine (it pulls
// nothing), one container at a time, every object labelled
// io.micropod.conformance=1 and removed at the end. With
// MICROPOD_DOCKER_ORACLE set, every step also runs the upstream CLI
// against the same engine (its objects named with an "-o" suffix), and
// the steps marked same must print the same and exit alike.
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
	base := fmt.Sprintf("mpd-conf-live-%d", os.Getpid())
	const image = "busybox:1.36.1"
	env := map[string]string{"DOCKER_HOST": host, "DOCKER_CONFIG": config, "HOME": os.Getenv("HOME"),
		"PATH": "/usr/bin:/bin", "TZ": "UTC"}
	ours := func(stdin string, args ...string) Output {
		var out, errOut bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- cli.Main(context.Background(), append([]string{"docker"}, args...),
				cli.Streams{In: strings.NewReader(stdin), Out: &out, Err: &errOut}, func(k string) string { return env[k] })
		}()
		select {
		case code := <-done:
			return Output{Stdout: out.String(), Stderr: errOut.String(), Code: code}
		case <-time.After(time.Minute):
			t.Fatalf("micropod %v did not finish in a minute", args)
		}
		return Output{}
	}
	theirs := func(stdin string, args ...string) Output {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, oracle, args...)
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
	start := time.Now().Add(-time.Second).Unix()
	clean := func() {
		for _, n := range []string{base, base + "-o"} {
			ours("", "rm", "-f", n, n+"-c", n+"-a", n+"-r")
			ours("", "network", "rm", n+"-net")
			ours("", "volume", "rm", n+"-vol")
		}
	}
	t.Cleanup(clean)
	type step struct {
		stdin string
		args  []string
		// want is the stdout expected; "*" checks only the exit code.
		want string
		code int
		// same: the oracle prints exactly the same (names aside).
		same bool
		// anyCode: the engine's policy decides (privileges on the
		// machine's own socket).
		anyCode bool
		group   int
	}
	lbl := []string{"--label", "io.micropod.conformance=1"}
	run := func(extra ...string) []string {
		return append(append([]string{"run", "--pull", "never"}, lbl...), extra...)
	}
	steps := []step{
		{args: run("--rm", image, "echo", "hello"), want: "hello\n", same: true},
		{args: run("--rm", image, "sh", "-c", "echo out; echo err >&2; exit 3"), want: "out\n", code: 3, same: true},
		{stdin: "piped\nlines\n", args: run("--rm", "-i", image, "cat"), want: "piped\nlines\n", same: true},
		{args: run("--rm", image, "nosuchcmd"), want: "", code: 127, same: true},
		{args: run("--rm", "-e", "A=1", "-w", "/tmp", image, "sh", "-c", "echo $A $(pwd)"), want: "1 /tmp\n", same: true},
		{args: run("--rm", "-t", image, "echo", "tty"), want: "tty\r\n", same: true},
		{args: append(append([]string{"volume", "create"}, lbl...), "{NAME}-vol"), want: "{NAME}-vol\n", same: true},
		{args: run("--rm", "-v", "{NAME}-vol:/data", image, "sh", "-c", "echo kept > /data/f"), want: "", same: true},
		{args: run("--rm", "-v", "{NAME}-vol:/data", image, "cat", "/data/f"), want: "kept\n", same: true},
		{args: []string{"volume", "inspect", "-f", "{{.Name}} {{.Driver}} {{index .Labels \"io.micropod.conformance\"}}", "{NAME}-vol"}, want: "{NAME}-vol local 1\n", same: true},
		{args: []string{"volume", "rm", "{NAME}-vol"}, want: "{NAME}-vol\n", same: true},
		{args: append(append([]string{"network", "create"}, lbl...), "{NAME}-net"), want: "*"},
		{args: run("--rm", "--network", "{NAME}-net", "--network-alias", "a1", image, "true"), want: "", same: true},
		{args: []string{"network", "inspect", "-f", "{{.Name}} {{.Driver}} {{index .Labels \"io.micropod.conformance\"}}", "{NAME}-net"}, want: "{NAME}-net bridge 1\n", same: true},
		{args: []string{"network", "rm", "{NAME}-net"}, want: "{NAME}-net\n", same: true},
		{args: run("-d", "--name", "{NAME}", image, "sleep", "300"), want: "*"},
		{args: []string{"exec", "{NAME}", "echo", "in"}, want: "in\n", same: true},
		{stdin: "to exec\n", args: []string{"exec", "-i", "{NAME}", "cat"}, want: "to exec\n", same: true},
		{args: []string{"exec", "{NAME}", "sh", "-c", "exit 4"}, code: 4, same: true},
		{args: []string{"exec", "-e", "X=1", "-w", "/tmp", "{NAME}", "sh", "-c", "echo $X $(pwd)"}, want: "1 /tmp\n", same: true},
		{args: []string{"exec", "{NAME}", "nosuchcmd"}, code: 127, want: "*", same: true},
		{args: []string{"inspect", "-f", "{{.State.Status}} {{.State.Running}} {{index .Config.Labels \"io.micropod.conformance\"}} {{.State.Health}} {{.HostConfig.RestartPolicy.Name}} {{.Config.Image}} {{.Name}}", "{NAME}"},
			want: "running true 1 <nil> no busybox:1.36.1 /{NAME}\n", same: true},
		{args: []string{"inspect", "-f", "{{.ID}} {{.State.Pid}} {{.Path}} {{.Config.Cmd}} {{.HostConfig.DNS}}", "{NAME}"}, want: "*"},
		{args: []string{"ps", "-a", "--filter", "name=^{NAME}$", "--format", "{{.Names}} {{.State}} {{.Label \"io.micropod.conformance\"}} {{.Command}}"},
			want: "{NAME} running 1 \"sleep 300\"\n", same: true},
		{args: []string{"top", "{NAME}"}, want: "*"},
		{args: []string{"port", "{NAME}"}, want: "", same: true},
		{args: []string{"cp", "{NAME}:/etc/hostname", config + "/{NAME}-hostname"}, want: "", same: true},
		{args: []string{"cp", config + "/{NAME}-hostname", "{NAME}:/tmp/copied"}, want: "", same: true},
		{args: []string{"exec", "{NAME}", "ls", "/tmp/copied"}, want: "/tmp/copied\n", same: true},
		{args: []string{"cp", "{NAME}:/etc/hostname", "-"}, want: "*"},
		{args: []string{"pause", "{NAME}"}, want: "{NAME}\n", same: true},
		{args: []string{"ps", "--filter", "name=^{NAME}$", "--format", "{{.State}}"}, want: "paused\n", same: true},
		{args: []string{"unpause", "{NAME}"}, want: "{NAME}\n", same: true},
		{args: []string{"rename", "{NAME}", "{NAME}-r"}, want: "", same: true},
		{args: []string{"rename", "{NAME}-r", "{NAME}"}, want: "", same: true},
		{args: []string{"restart", "-t", "1", "{NAME}"}, want: "{NAME}\n", same: true},
		{args: []string{"stats", "--no-stream", "--format", "{{.Name}}", "{NAME}"}, want: "{NAME}\n", same: true},
		{args: []string{"logs", "{NAME}"}, want: "", same: true},
		{args: []string{"diff", "{NAME}"}, want: "*"},
		{args: []string{"kill", "{NAME}"}, want: "{NAME}\n", same: true},
		{args: []string{"wait", "{NAME}"}, want: "137\n", same: true},
		{args: []string{"rm", "{NAME}"}, want: "{NAME}\n", same: true},
		{args: []string{"rm", "{NAME}"}, code: 1, want: "", same: true},
		{args: append(append([]string{"create", "--pull", "never", "--name", "{NAME}-c"}, lbl...), image, "sh", "-c", "echo started; exit 2"), want: "*"},
		{args: []string{"start", "-a", "{NAME}-c"}, want: "started\n", code: 2, same: true},
		{args: []string{"rm", "{NAME}-c"}, want: "{NAME}-c\n", same: true},
		{args: run("-d", "--name", "{NAME}-a", image, "sh", "-c", "sleep 3; echo late; exit 5"), want: "*", group: 1},
		{args: []string{"attach", "{NAME}-a"}, want: "late\n", code: 5, same: true, group: 1},
		{args: []string{"rm", "{NAME}-a"}, want: "{NAME}-a\n", same: true},
		{args: run("--rm", "--cap-add", "NET_ADMIN", image, "true"), want: "*", same: true, anyCode: true},
		{args: run("--rm", "--device", "/dev/fuse", image, "true"), want: "*", same: true, anyCode: true},
		{args: run("--rm", "--gpus", "all", image, "true"), want: "*", code: 125, same: true},
		{args: run("--rm", "--runtime", "runsc", image, "true"), want: "*", code: 125, same: true},
		{args: run("--rm", "--memory", "64m", "--cpus", "0.5", "--pids-limit", "50", image, "true"), want: "", same: true},
		{args: []string{"images", "busybox", "--format", "{{.Repository}}:{{.Tag}}"}, want: "busybox:1.36.1\n", same: true},
		{args: []string{"image", "inspect", "-f", "{{.Os}}/{{.Architecture}} {{index .RepoTags 0}}", image}, want: "*", same: true},
		{args: []string{"system", "df", "--format", "{{.Type}}"}, want: "Images\nContainers\nLocal Volumes\nBuild Cache\n", same: true},
		{args: []string{"events", "--since", fmt.Sprint(start), "--until", "{NOW}", "--filter", "label=io.micropod.conformance=1",
			"--filter", "type=volume", "--format", "{{.Type}} {{.Action}}"}, want: "*"},
	}
	// A run of steps sharing a group (a container that must be attached
	// to while it runs) goes through for Micropod first, then for docker.
	exec1 := func(i int, s step, who string) Output {
		n := base
		if who == "oracle" {
			n = base + "-o"
		}
		args := make([]string, len(s.args))
		for k, a := range s.args {
			a = strings.ReplaceAll(a, "{NAME}", n)
			args[k] = strings.ReplaceAll(a, "{NOW}", fmt.Sprint(time.Now().Unix()))
		}
		do := ours
		if who == "oracle" {
			do = theirs
		}
		got := do(s.stdin, args...)
		t.Logf("%s step %d: docker %s -> exit %d", who, i, strings.Join(args, " "), got.Code)
		want := strings.ReplaceAll(s.want, "{NAME}", n)
		if !s.anyCode && got.Code != s.code || want != "*" && got.Stdout != want {
			t.Errorf("%s %v: %+v, want stdout %q and exit %d", who, args, got, want, s.code)
		}
		return got
	}
	for i := 0; i < len(steps); {
		j := i + 1
		for steps[i].group != 0 && j < len(steps) && steps[j].group == steps[i].group {
			j++
		}
		outs := make([][2]Output, j-i)
		for w, who := range []string{"micropod", "oracle"} {
			if who == "oracle" && oracle == "" {
				continue
			}
			for k := i; k < j; k++ {
				outs[k-i][w] = exec1(k, steps[k], who)
			}
		}
		for k := i; k < j; k++ {
			if oracle == "" || !steps[k].same {
				continue
			}
			m, o := outs[k-i][0], outs[k-i][1]
			o.Stdout = strings.ReplaceAll(o.Stdout, base+"-o", base)
			o.Stderr = strings.ReplaceAll(o.Stderr, base+"-o", base)
			if m.Stdout != o.Stdout || m.Stderr != o.Stderr || m.Code != o.Code {
				t.Errorf("step %d %v differs from docker:\nmicropod: %+v\noracle:   %+v", k, steps[k].args, m, o)
			}
		}
		i = j
	}
}
