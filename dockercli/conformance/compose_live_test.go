package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/castlemilk/micropod/dockercli/internal/cli"
)

// TestLiveCompose runs docker compose's commands against a real engine,
// Micropod's and (with MICROPOD_DOCKER_ORACLE and
// MICROPOD_DOCKER_COMPOSE_ORACLE, and MICROPOD_DOCKER_BUILDX_ORACLE for its
// builds) docker compose v5.8.1's, each on a project of its own, and then
// across: each tool lists, stops and removes the project the other
// started. Opt in with MICROPOD_DOCKER_LIVE=1 (DOCKER_HOST, else the
// Micropod machine's socket). A tiny project: busybox:1.36.1 services
// (pulled once if missing), a healthcheck, a service that completes, a
// build FROM busybox, a named volume; every object labelled
// io.micropod.conformance=1 and removed at the end, the built images too.
//
// No CI lane runs it: the only engines are production CI rigs. Run it by
// hand on a quiet engine.
func TestLiveCompose(t *testing.T) {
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
	oracleConfig := t.TempDir()
	if err := os.MkdirAll(filepath.Join(oracleConfig, "cli-plugins"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]string{"docker-compose": "MICROPOD_DOCKER_COMPOSE_ORACLE", "docker-buildx": "MICROPOD_DOCKER_BUILDX_ORACLE"} {
		if p := os.Getenv(env); p != "" {
			if err := os.Symlink(p, filepath.Join(oracleConfig, "cli-plugins", name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	base := fmt.Sprintf("mpdlive%d", os.Getpid())
	dir := t.TempDir()
	project := filepath.Join(dir, "proj")
	writeFile(t, filepath.Join(project, "app", "Dockerfile"), "FROM busybox:1.36.1\nRUN echo built > /built\n")
	writeFile(t, filepath.Join(project, "compose.yaml"), `services:
  init:
    image: busybox:1.36.1
    command: ["sh", "-c", "echo init done"]
    labels: {io.micropod.conformance: "1"}
  web:
    image: busybox:1.36.1
    command: ["sh", "-c", "echo web up && sleep 300"]
    labels: {io.micropod.conformance: "1"}
    healthcheck:
      test: ["CMD", "true"]
      interval: 1s
      retries: 30
    volumes: [data:/data]
    depends_on:
      init:
        condition: service_completed_successfully
  app:
    build:
      context: app
      labels: {io.micropod.conformance: "1"}
    command: ["sh", "-c", "cat /built && sleep 300"]
    labels: {io.micropod.conformance: "1"}
    depends_on:
      web:
        condition: service_healthy
volumes:
  data:
    labels: {io.micropod.conformance: "1"}
networks:
  default:
    labels: {io.micropod.conformance: "1"}
`)
	env := map[string]string{"DOCKER_HOST": host, "DOCKER_CONFIG": config, "HOME": os.Getenv("HOME"),
		"PATH": "/usr/bin:/bin", "TZ": "UTC", "BUILDX_NO_DEFAULT_ATTESTATIONS": "1"}
	compose := func(name string, args ...string) []string {
		return append([]string{"compose", "--project-directory", project, "-p", name}, args...)
	}
	ours := func(args ...string) Output {
		var out, errOut bytes.Buffer
		done := make(chan int, 1)
		cli.Environ = func() []string {
			var list []string
			for k, v := range env {
				list = append(list, k+"="+v)
			}
			return list
		}
		defer func() { cli.Environ = os.Environ }()
		go func() {
			done <- cli.Main(context.Background(), append([]string{"docker"}, args...),
				cli.Streams{In: strings.NewReader(""), Out: &out, Err: &errOut}, func(k string) string { return env[k] })
		}()
		select {
		case code := <-done:
			return Output{Stdout: out.String(), Stderr: errOut.String(), Code: code}
		case <-time.After(3 * time.Minute):
			t.Fatalf("micropod %v did not finish in 3 minutes", args)
		}
		return Output{}
	}
	theirs := func(args ...string) Output {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, oracle, args...)
		for k, v := range env {
			if k == "DOCKER_CONFIG" {
				v = oracleConfig
			}
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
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
	mine, other := base+"m", base+"o"
	t.Cleanup(func() {
		ours(compose(mine, "down", "-v", "-t", "1")...)
		ours(compose(other, "down", "-v", "-t", "1")...)
		// The built images: by name, and by ID too (an engine that only
		// untags on rmi of a last tag keeps the image otherwise).
		for _, p := range []string{mine, other} {
			id := strings.TrimSpace(ours("image", "inspect", "-f", "{{.Id}}", p+"-app").Stdout)
			ours("rmi", p+"-app")
			if id != "" {
				ours("rmi", "-f", id)
			}
		}
	})
	// Times, IDs, the two projects' names and image digests differ.
	norm := regexp.MustCompile(`(` + mine + `|` + other + `)|[0-9a-f]{12,64}|\d+ (seconds?|minutes?) ago|Up \S+ \S+|About a minute|Less than a second`)
	same := func(o Output) string {
		return norm.ReplaceAllStringFunc(o.Stdout, func(m string) string {
			if m == mine || m == other {
				return "<P>"
			}
			return "<X>"
		})
	}
	type step struct {
		args   []string
		code   int
		sorted bool
		// compare: the two tools' stdout must agree (names normalised).
		compare bool
	}
	steps := []step{
		{args: []string{"config", "-q"}, compare: true},
		{args: []string{"pull", "--ignore-buildable"}},
		{args: []string{"build"}},
		{args: []string{"up", "-d"}},
		{args: []string{"ps", "--format", "json"}, compare: true},
		{args: []string{"ps", "--services"}, compare: true, sorted: true},
		{args: []string{"logs", "--no-log-prefix", "init"}, compare: true},
		{args: []string{"logs", "--no-log-prefix", "app"}, compare: true},
		{args: []string{"exec", "-T", "web", "sh", "-c", "echo in web; exit 3"}, code: 3, compare: true},
		{args: []string{"exec", "-T", "app", "cat", "/built"}, compare: true},
		{args: []string{"run", "--rm", "--no-deps", "-T", "init", "echo", "one-off"}, compare: true},
		{args: []string{"stop", "-t", "1", "app"}},
		{args: []string{"ps", "-a", "--format", "json"}, compare: true},
		{args: []string{"start", "app"}},
		{args: []string{"restart", "-t", "1", "web"}},
		{args: []string{"up", "-d"}},
		{args: []string{"ps", "--format", "json"}, compare: true},
	}
	for _, st := range steps {
		got := ours(compose(mine, st.args...)...)
		if got.Code != st.code {
			t.Errorf("micropod %v: exit %d, want %d\n%s\n%s", st.args, got.Code, st.code, got.Stdout, got.Stderr)
		}
		if oracle == "" {
			continue
		}
		want := theirs(compose(other, st.args...)...)
		if want.Code != st.code {
			t.Errorf("docker compose %v: exit %d, want %d\n%s\n%s", st.args, want.Code, st.code, want.Stdout, want.Stderr)
		}
		a, b := same(got), same(want)
		if st.args[0] == "ps" && st.args[len(st.args)-1] == "json" {
			a, b = psSummary(t, got.Stdout, mine), psSummary(t, want.Stdout, other)
		}
		if st.sorted {
			a, b = sortLines(a, true), sortLines(b, true)
		}
		if st.compare && a != b {
			t.Errorf("%v: Micropod's printed\n%s\ndocker compose's\n%s", st.args, a, b)
		}
	}
	if oracle == "" {
		return
	}
	// Across: each tool sees, stops and removes the other's project.
	for _, cross := range []struct {
		name     string
		run      func(...string) Output
		project  string
		otherRun func(...string) Output
	}{
		{"docker compose on Micropod's project", theirs, mine, ours},
		{"Micropod on docker compose's project", ours, other, theirs},
	} {
		ls := cross.run("compose", "ls", "--format", "json")
		if !strings.Contains(ls.Stdout, `"`+cross.project+`"`) {
			t.Errorf("%s: ls does not list it: %s", cross.name, ls.Stdout)
		}
		ps := cross.run(compose(cross.project, "ps", "--format", "json")...)
		if got := psSummary(t, ps.Stdout, cross.project); !strings.Contains(got, "web running") {
			t.Errorf("%s: ps shows %q", cross.name, got)
		}
		// An unchanged project is not recreated by the other tool. (web
		// aside, for docker compose on a Micropod engine: the engine's
		// container list carries no Mounts, and docker compose recreates
		// a container with a named volume on every up, its own too.)
		up := cross.run(compose(cross.project, "up", "-d", "--no-build")...)
		for _, svc := range []string{"init", "app", "web"} {
			recreated := strings.Contains(up.Stderr, cross.project+"-"+svc+"-1 Recreate")
			if recreated && !(svc == "web" && cross.name == "docker compose on Micropod's project" && engineListsNoMounts(t, ours)) {
				t.Errorf("%s: up recreated %s, which the other tool made:\n%s", cross.name, svc, up.Stderr)
			}
		}
		down := cross.run(compose(cross.project, "down", "-v", "-t", "1")...)
		if down.Code != 0 {
			t.Errorf("%s: down: %d %s", cross.name, down.Code, down.Stderr)
		}
		left := cross.otherRun(compose(cross.project, "ps", "-a", "-q")...)
		if strings.TrimSpace(left.Stdout) != "" {
			t.Errorf("%s: containers left: %s", cross.name, left.Stdout)
		}
	}
}

// engineListsNoMounts reports the engine finding docker compose's
// recreation stems from: GET /containers/json without a running
// container's Mounts.
func engineListsNoMounts(t *testing.T, ours func(...string) Output) bool {
	t.Helper()
	out := ours("ps", "--filter", "label=io.micropod.conformance=1", "--filter", "volume=data", "--format", "{{.Mounts}}")
	for _, line := range strings.Split(out.Stdout, "\n") {
		if strings.TrimSpace(line) != "" {
			return false
		}
	}
	return true
}

// psSummary is ps --format json's rows as "service state" lines, sorted
// (docker compose prints one JSON object per line).
func psSummary(t *testing.T, out, project string) string {
	t.Helper()
	var rows []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		var row struct{ Service, State, Project string }
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Errorf("ps json: %v: %s", err, line)
			continue
		}
		rows = append(rows, row.Service+" "+row.State)
	}
	sort.Strings(rows)
	return strings.Join(rows, "\n")
}
