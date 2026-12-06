package conformance

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/castlemilk/micropod/dockercli/internal/cli"
)

// liveTools are the two docker commands on a real engine: Micropod's
// (in-process) and, with MICROPOD_DOCKER_ORACLE, docker's with docker
// compose v5.8.1 as its plugin.
type liveTools struct {
	ours, theirs func(env map[string]string, args ...string) Output
}

func newLiveTools(t *testing.T) liveTools {
	t.Helper()
	if os.Getenv("MICROPOD_DOCKER_LIVE") != "1" {
		t.Skip("MICROPOD_DOCKER_LIVE=1 runs this against a real engine")
	}
	oracle := os.Getenv("MICROPOD_DOCKER_ORACLE")
	if oracle == "" || os.Getenv("MICROPOD_DOCKER_COMPOSE_ORACLE") == "" {
		t.Skip("the parity tests compare with docker compose: MICROPOD_DOCKER_ORACLE and MICROPOD_DOCKER_COMPOSE_ORACLE")
	}
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		home, _ := os.UserHomeDir()
		host = "unix://" + filepath.Join(home, ".micropod", "hvf", "run", "docker.sock")
	}
	config, oracleConfig := t.TempDir(), t.TempDir()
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
	base := map[string]string{"DOCKER_HOST": host, "HOME": os.Getenv("HOME"), "PATH": "/usr/bin:/bin", "TZ": "UTC",
		"BUILDX_NO_DEFAULT_ATTESTATIONS": "1"}
	merged := func(extra map[string]string, configDir string) map[string]string {
		env := map[string]string{"DOCKER_CONFIG": configDir}
		for k, v := range base {
			env[k] = v
		}
		for k, v := range extra {
			env[k] = v
		}
		return env
	}
	return liveTools{
		ours: func(extra map[string]string, args ...string) Output {
			env := merged(extra, config)
			cli.Environ = func() []string {
				var list []string
				for k, v := range env {
					list = append(list, k+"="+v)
				}
				return list
			}
			defer func() { cli.Environ = os.Environ }()
			var out, errOut bytes.Buffer
			done := make(chan int, 1)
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
		},
		theirs: func(extra map[string]string, args ...string) Output {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, oracle, args...)
			for k, v := range merged(extra, oracleConfig) {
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
		},
	}
}

var logrusTime = regexp.MustCompile(`time="[^"]*" `)

// liveLines is a command's progress lines (" Volume x Skipped …") about
// names with the project's prefix normalised, sorted: what the two tools'
// down and up said, compared.
func liveLines(out Output, prefix string, keep func(string) bool) string {
	var lines []string
	for _, line := range strings.Split(out.Stderr, "\n") {
		line = logrusTime.ReplaceAllString(line, "")
		line = strings.TrimSpace(strings.ReplaceAll(line, prefix, "<P>"))
		if line != "" && keep(line) {
			lines = append(lines, line)
		}
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// TestLiveComposeVolumesParity: down -v on a project with its own volume,
// an external one, and declared volumes that exist already (one made by
// hand, one another project made), and the anonymous volumes a recreated
// container keeps (an image's VOLUME and the service's), or with -V does
// not. Each tool runs it on a project of its own; what each says, and what
// is left on the engine, must agree.
func TestLiveComposeVolumesParity(t *testing.T) {
	tools := newLiveTools(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "img", "Dockerfile"), "FROM busybox:1.36.1\nVOLUME /imgvol\n")
	writeFile(t, filepath.Join(dir, "compose.yaml"), `services:
  db:
    build:
      context: img
      labels: {io.micropod.conformance: "1"}
    command: ["sleep", "300"]
    labels: {io.micropod.conformance: "1"}
    environment:
      GEN: ${GEN:-1}
    volumes:
      - /scratch
      - own:/own
      - shared:/shared
      - handmade:/handmade
      - other:/other
volumes:
  own:
    labels: {io.micropod.conformance: "1"}
  shared:
    external: true
    name: ${PFX}-shared
  handmade:
    name: ${PFX}-handmade
  other:
    name: ${PFX}-other
networks:
  default:
    labels: {io.micropod.conformance: "1"}
`)
	type result struct {
		up, recreate, renew, down, left string
		// imageVolume: the engine backs the image's VOLUME with a volume.
		imageVolume bool
	}
	run := func(tool func(map[string]string, ...string) Output, name string) result {
		env := map[string]string{"PFX": name}
		with := func(gen string) map[string]string {
			return map[string]string{"PFX": name, "GEN": gen}
		}
		compose := func(args ...string) []string {
			return append([]string{"compose", "--project-directory", dir, "-p", name}, args...)
		}
		// Made before the project: by hand, and by another project.
		for _, v := range [][]string{
			{"volume", "create", "--label", "io.micropod.conformance=1", name + "-shared"},
			{"volume", "create", "--label", "io.micropod.conformance=1", name + "-handmade"},
			{"volume", "create", "--label", "io.micropod.conformance=1", "--label", "com.docker.compose.project=elsewhere",
				"--label", "com.docker.compose.volume=other", name + "-other"},
		} {
			if out := tool(nil, v...); out.Code != 0 {
				t.Fatalf("%v: %s", v, out.Stderr)
			}
		}
		t.Cleanup(func() {
			tool(env, compose("down", "-v", "-t", "1")...)
			for _, v := range []string{"-shared", "-handmade", "-other"} {
				tool(nil, "volume", "rm", "-f", name+v)
			}
			removeProjectImages(tool, name)
		})
		// The anonymous volumes the project's containers had (-V leaves the
		// old ones, as docker compose does): removed at the end, by name.
		var anonymous []string
		t.Cleanup(func() {
			for _, v := range anonymous {
				tool(nil, "volume", "rm", "-f", v)
			}
		})
		remember := func() {
			out := tool(nil, "inspect", "-f", `{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}} {{end}}{{end}}`, name+"-db-1")
			for _, v := range strings.Fields(out.Stdout) {
				if len(v) == 64 && !slices.Contains(anonymous, v) {
					anonymous = append(anonymous, v)
				}
			}
		}
		var r result
		up := tool(with("1"), compose("up", "-d", "--build", "-t", "1")...)
		if up.Code != 0 {
			t.Fatalf("%s up: %s", name, up.Stderr)
		}
		r.up = liveLines(up, name, func(l string) bool { return strings.Contains(l, "level=warning") })
		remember()
		r.imageVolume = strings.Contains(tool(nil, "inspect", "-f", `{{range .Mounts}}{{.Destination}} {{end}}`, name+"-db-1").Stdout, "/imgvol ")
		write := tool(env, compose("exec", "-T", "db", "sh", "-c", "echo kept > /scratch/f && echo kept > /imgvol/f")...)
		if write.Code != 0 {
			t.Fatalf("%s exec: %s", name, write.Stderr)
		}
		read := func() string {
			out := tool(env, compose("exec", "-T", "db", "sh", "-c", "cat /scratch/f /imgvol/f 2>&1; true")...)
			return strings.TrimSpace(out.Stdout)
		}
		// A changed configuration: the data stays.
		if out := tool(with("2"), compose("up", "-d", "-t", "1")...); out.Code != 0 || !strings.Contains(out.Stderr, "Recreate") {
			t.Fatalf("%s up after a change: %d %s", name, out.Code, out.Stderr)
		}
		r.recreate = read()
		remember()
		// -V: new anonymous volumes, so the data is gone.
		if out := tool(with("3"), compose("up", "-d", "-V", "-t", "1")...); out.Code != 0 {
			t.Fatalf("%s up -V: %s", name, out.Stderr)
		}
		r.renew = read()
		remember()
		down := tool(with("3"), compose("down", "-v", "-t", "1")...)
		if down.Code != 0 {
			t.Fatalf("%s down -v: %s", name, down.Stderr)
		}
		r.down = liveLines(down, name, func(l string) bool { return strings.HasPrefix(l, "Volume") })
		var left []string
		for _, v := range []string{"-shared", "-handmade", "-other", "_own"} {
			if tool(nil, "volume", "inspect", name+v).Code == 0 {
				left = append(left, "<P>"+v)
			}
		}
		r.left = strings.Join(left, " ")
		return r
	}
	base := fmt.Sprintf("mpdvol%d", os.Getpid())
	mine, theirs := run(tools.ours, base+"m"), run(tools.theirs, base+"o")
	// An engine whose container list carries no mounts (Micropod engines
	// before 0.15) makes docker compose recreate without the anonymous
	// volumes, and lose their data; Micropod's compose reads the mounts
	// from the container's inspection there, and keeps it.
	if listsNoMounts(t, tools) {
		t.Logf("the engine's container list carries no mounts: docker compose's recreate kept %q", theirs.recreate)
		theirs.recreate = mine.recreate
	}
	// An engine that does not back an image's VOLUME with a volume (the
	// Micropod engine: only the create's own Volumes) keeps that path in
	// the container's layer, which no recreate keeps, whichever tool.
	want := "kept\nkept"
	if !mine.imageVolume {
		t.Logf("the engine backs no image VOLUME with a volume: /imgvol is in the container's layer")
		want = "kept\ncat: can't open '/imgvol/f': No such file or directory"
	}
	if mine.recreate != want {
		t.Errorf("Micropod: after a recreate the anonymous volumes hold %q, want %q", mine.recreate, want)
	}
	if strings.Contains(mine.renew, "kept") {
		t.Errorf("Micropod: after up -V the anonymous volumes still hold %q", mine.renew)
	}
	if !strings.Contains(mine.left, "<P>-handmade") || !strings.Contains(mine.left, "<P>-other") ||
		!strings.Contains(mine.left, "<P>-shared") || strings.Contains(mine.left, "_own") {
		t.Errorf("Micropod: down -v left %q, want the hand-made, the other project's and the external volume, not its own", mine.left)
	}
	if mine != theirs {
		t.Errorf("the two tools differ:\nMicropod's      %+v\ndocker compose's %+v", mine, theirs)
	}
}

// removeProjectImages removes the images a project built: by the compose
// project label, by ID (an engine that only untags on rmi of the last tag
// would keep them otherwise), dangling ones included.
func removeProjectImages(tool func(map[string]string, ...string) Output, project string) {
	out := tool(nil, "images", "-a", "--filter", "label=com.docker.compose.project="+project,
		"--format", "{{.ID}} {{.Repository}}:{{.Tag}}").Stdout
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		id, ref, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		// Untagged first: the Micropod engine removes no image by ID
		// while a name still refers to it.
		if ref != "<none>:<none>" {
			tool(nil, "rmi", ref)
		}
		ids = append(ids, id)
	}
	for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		tool(nil, "rmi", "-f", id)
	}
}

// listsNoMounts says whether the engine's container list leaves out a
// container's mounts (the finding of Micropod engines before 0.15).
func listsNoMounts(t *testing.T, tools liveTools) bool {
	t.Helper()
	name := fmt.Sprintf("mpdmounts%d", os.Getpid())
	if out := tools.ours(nil, "run", "-d", "--name", name, "--label", "io.micropod.conformance=1",
		"--mount", "type=volume,target=/t", "busybox:1.36.1", "sleep", "60"); out.Code != 0 {
		t.Fatalf("run: %s", out.Stderr)
	}
	defer tools.ours(nil, "rm", "-f", "-v", name)
	out := tools.ours(nil, "ps", "--filter", "name="+name, "--format", "{{.Mounts}}")
	return strings.TrimSpace(out.Stdout) == ""
}

// TestLiveComposeRmiAndOrphansParity: down --rmi local and all, and
// --remove-orphans with the compose file and without one (the project's
// labels), each tool on a project of its own; what each removes must
// agree.
func TestLiveComposeRmiAndOrphansParity(t *testing.T) {
	tools := newLiveTools(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "app", "Dockerfile"), "FROM busybox:1.36.1\nRUN echo built > /built\n")
	labels := `    labels: {io.micropod.conformance: "1"}
`
	service := func(name, image string) string {
		return "  " + name + ":\n    image: " + image + "\n    command: [\"sleep\", \"300\"]\n" + labels
	}
	writeFile(t, filepath.Join(dir, "compose.yaml"), "services:\n"+service("web", "${PFX}-base:1")+
		"  app:\n    build:\n      context: app\n      labels: {io.micropod.conformance: \"1\"}\n    command: [\"sleep\", \"300\"]\n"+labels+
		"networks:\n  default:\n    labels: {io.micropod.conformance: \"1\"}\n")
	writeFile(t, filepath.Join(dir, "full.yaml"), "services:\n"+service("web", "${PFX}-base:1")+
		"  app:\n    build:\n      context: app\n      labels: {io.micropod.conformance: \"1\"}\n    command: [\"sleep\", \"300\"]\n"+labels+
		service("extra", "${PFX}-base:1")+
		"networks:\n  default:\n    labels: {io.micropod.conformance: \"1\"}\n")
	type result struct{ orphansWarned, orphansFile, orphansLabels, rmiLocal, rmiAll string }
	run := func(tool func(map[string]string, ...string) Output, name string) result {
		env := map[string]string{"PFX": name}
		compose := func(file string, args ...string) []string {
			return append([]string{"compose", "--project-directory", dir, "-f", filepath.Join(dir, file), "-p", name}, args...)
		}
		// A tag of busybox of the project's own, so that --rmi all removes
		// nothing anyone else uses.
		if out := tool(nil, "tag", "busybox:1.36.1", name+"-base:1"); out.Code != 0 {
			t.Fatalf("tag: %s", out.Stderr)
		}
		t.Cleanup(func() {
			tool(env, "compose", "-p", name, "down", "-v", "-t", "1", "--remove-orphans")
			tool(nil, "rmi", name+"-base:1")
			removeProjectImages(tool, name)
		})
		exists := func(image string) string {
			if tool(nil, "image", "inspect", image).Code == 0 {
				return image
			}
			return "-"
		}
		containers := func() string {
			names := strings.Fields(tool(nil, "ps", "-a", "--filter", "label=com.docker.compose.project="+name,
				"--format", "{{.Names}}").Stdout)
			slices.Sort(names)
			return strings.ReplaceAll(strings.Join(names, " "), name, "<P>")
		}
		var r result
		if out := tool(env, compose("full.yaml", "up", "-d", "--build", "-t", "1")...); out.Code != 0 {
			t.Fatalf("%s up: %s", name, out.Stderr)
		}
		out := tool(env, compose("compose.yaml", "up", "-d", "-t", "1")...)
		r.orphansWarned = liveLines(out, name, func(l string) bool { return strings.Contains(l, "orphan") })
		tool(env, compose("compose.yaml", "down", "--remove-orphans", "-t", "1")...)
		r.orphansFile = containers()
		tool(env, compose("full.yaml", "up", "-d", "-t", "1")...)
		tool(env, "compose", "-p", name, "down", "--remove-orphans", "-t", "1")
		r.orphansLabels = containers()
		tool(env, compose("compose.yaml", "up", "-d", "-t", "1")...)
		tool(env, compose("compose.yaml", "down", "--rmi", "local", "-t", "1")...)
		r.rmiLocal = strings.ReplaceAll(exists(name+"-app")+" "+exists(name+"-base:1"), name, "<P>")
		tool(env, compose("compose.yaml", "up", "-d", "--build", "-t", "1")...)
		tool(env, compose("compose.yaml", "down", "--rmi", "all", "-t", "1")...)
		r.rmiAll = strings.ReplaceAll(exists(name+"-app")+" "+exists(name+"-base:1"), name, "<P>")
		return r
	}
	base := fmt.Sprintf("mpdrmi%d", os.Getpid())
	mine, theirs := run(tools.ours, base+"m"), run(tools.theirs, base+"o")
	t.Logf("Micropod: %+v", mine)
	if mine != theirs {
		t.Errorf("the two tools differ:\nMicropod's      %+v\ndocker compose's %+v", mine, theirs)
	}
}

// TestLiveComposeRealWorldHashParity: the real-world web project (env_file,
// secrets, configs, profiles, binds), brought up by one tool, is left as it
// is by the other tool's up: their config hashes agree.
func TestLiveComposeRealWorldHashParity(t *testing.T) {
	tools := newLiveTools(t)
	// The project binds files (an init directory, secrets, configs): the
	// engine reads them on its own host, under its user's home (the
	// Micropod engine refuses binds from elsewhere). Locally a directory
	// under $HOME; for an engine on another machine, MICROPOD_DOCKER_LIVE_DIR
	// names a directory holding the same files at the same path there.
	root := os.Getenv("MICROPOD_DOCKER_LIVE_DIR")
	if root == "" {
		var err error
		if root, err = os.MkdirTemp(os.Getenv("HOME"), ".micropod-live-"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
	}
	for name, content := range webStack {
		writeFile(t, filepath.Join(root, name), content)
	}
	dir := filepath.Join(root, "shop")
	// Every object labelled for the conformance runs; what the Micropod
	// engine refuses on a shared machine (json-file's max-size, a sysctl,
	// cap_drop other than ALL)
	// reset.
	writeFile(t, filepath.Join(dir, "live.yaml"), `services:
  web: {labels: {io.micropod.conformance: "1"}, logging: !reset {}, cap_drop: !reset []}
  db: {labels: {io.micropod.conformance: "1"}, logging: !reset {}}
  cache: {labels: {io.micropod.conformance: "1"}, sysctls: !reset {}}
  migrate: {labels: {io.micropod.conformance: "1"}}
networks:
  frontend: {labels: {io.micropod.conformance: "1"}}
  backend: {labels: {io.micropod.conformance: "1"}}
volumes:
  dbdata: {labels: {io.micropod.conformance: "1"}}
`)
	recreated := regexp.MustCompile(`Container \S+ Recreate\b`)
	noMounts := listsNoMounts(t, tools)
	for _, order := range []struct {
		name          string
		first, second func(map[string]string, ...string) Output
	}{
		{"Micropod's project, docker compose's up", tools.ours, tools.theirs},
		{"docker compose's project, Micropod's up", tools.theirs, tools.ours},
	} {
		name := fmt.Sprintf("mpdhash%d%s", os.Getpid(), map[bool]string{true: "m", false: "o"}[order.name[0] == 'M'])
		compose := func(args ...string) []string {
			return append([]string{"compose", "--project-directory", dir, "-f", filepath.Join(dir, "compose.yaml"),
				"-f", filepath.Join(dir, "live.yaml"), "-p", name, "--profile", "ops"}, args...)
		}
		cleanup := func() { order.first(nil, compose("down", "-v", "-t", "1")...) }
		t.Cleanup(cleanup)
		if out := order.first(nil, compose("up", "-d", "-t", "1")...); out.Code != 0 {
			// migrate completes; up -d (no --wait) succeeds.
			t.Fatalf("%s: up: %s", order.name, out.Stderr)
		}
		out := order.second(nil, compose("up", "-d", "-t", "1")...)
		if out.Code != 0 {
			t.Errorf("%s: the other tool's up: %d %s", order.name, out.Code, out.Stderr)
		}
		m := recreated.FindAllString(out.Stderr, -1)
		// On an engine whose container list carries no mounts (Micropod
		// engines before 0.15), docker compose recreates every container
		// with a named volume on each up, its own too: db here.
		if order.name[0] == 'M' && noMounts {
			m = slices.DeleteFunc(m, func(s string) bool { return s == "Container "+name+"-db-1 Recreate" })
		}
		if len(m) > 0 {
			t.Errorf("%s: the other tool recreated %v:\n%s", order.name, m, out.Stderr)
		}
		cleanup()
	}
}
