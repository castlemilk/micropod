// Package conformance compares Micropod's docker command with the upstream
// docker CLI, step by step: the same arguments, against the same recorded
// engine (a cassette) or none, compared on stdout, stderr and exit code.
//
// Every case keeps both outputs in testdata/<case>.json: what Micropod's
// command must print (checked on every `go test`) and what the upstream
// docker CLI printed when the case was recorded. A step's mode says how
// much of the two must agree, and a step that may differ says why.
//
// The upstream CLI is a test oracle only, in development and CI; it is
// never shipped or installed. To record:
//
//	bash conformance/fetch-oracle.sh "$scratch"            # pinned, checksummed
//	MICROPOD_DOCKER_ORACLE="$scratch/docker" go test ./conformance -update
package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/castlemilk/micropod/dockercli/conformance/fakeengine"
	"github.com/castlemilk/micropod/dockercli/internal/build/fakebuildkit"
	"github.com/castlemilk/micropod/dockercli/internal/cassette"
	"github.com/castlemilk/micropod/dockercli/internal/cli"
	"github.com/castlemilk/micropod/dockercli/internal/credentials"
)

// recordedAt is the clock Micropod's command reads in the suite ("7 years
// ago"); the fake engine's world was made at fakeengine.Epoch.
var pointer = regexp.MustCompile(`\b0x[0-9a-f]{8,}\b`)

var goroutine = regexp.MustCompile(`goroutine [0-9]+`)

// logTime is the time docker compose's warnings (logrus) carry.
var logTime = regexp.MustCompile(`time="[0-9T:.Z+-]+"`)

var oneoffHash = regexp.MustCompile(`"com\.docker\.compose\.config-hash":"[0-9a-f]{64}"`)

// composeSlug is a compose one-off container's random slug, in its name
// and its label.
var composeSlug = regexp.MustCompile(`(run-[0-9a-f]{12}\b|"com\.docker\.compose\.slug":"[0-9a-f]{64}")`)

// stepTimeout bounds one command (nothing here should take a second).
const stepTimeout = 20 * time.Second

var recordedAt = time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)

func TestMain(m *testing.M) {
	cli.Now = func() time.Time { return recordedAt }
	// Both commands print times in UTC here (the oracle runs with TZ=UTC).
	time.Local = time.UTC
	os.Exit(m.Run())
}

var update = flag.Bool("update", false, "rewrite the expected outputs (Micropod's always; the oracle's with MICROPOD_DOCKER_ORACLE)")

// Mode is how much of Micropod's output must equal the oracle's.
type Mode string

const (
	// Exact: stdout, stderr and the exit code.
	Exact Mode = "exact"
	// Server: stdout from its first line beginning "Server", stderr and
	// the exit code. The Client section names Micropod.
	Server Mode = "server"
	// Stdout: stdout and the exit code (Micropod adds a stderr line).
	Stdout Mode = "stdout"
	// Stderr: stderr and the exit code.
	Stderr Mode = "stderr"
	// Code: the exit code.
	Code Mode = "code"
	// Divergent: nothing; Why says what differs on purpose.
	Divergent Mode = "divergent"
)

// Step is one command of a case.
type Step struct {
	Args []string `json:"args"`
	// Env adds to the case's environment; {ENGINE}, {CONFIG} and
	// {MACHINE_SOCKET} expand.
	Env map[string]string `json:"env,omitempty"`
	// OracleEnv adds to the oracle's only: where docker would fall back to
	// /var/run/docker.sock (which on a Mac may be another runtime's), it
	// is pointed at the same absent socket Micropod's command falls back to.
	OracleEnv map[string]string `json:"oracleEnv,omitempty"`
	Mode      Mode              `json:"mode"`
	// Why explains a mode other than exact.
	Why string `json:"why,omitempty"`
	// Loose compares tables by their cells, not their padding (for
	// outputs whose paths differ in length between the two).
	Loose bool `json:"loose,omitempty"`
	// SortLines compares stdout's lines sorted: docker prints them in a
	// map's order, which changes from run to run.
	SortLines bool `json:"sortLines,omitempty"`
	// SortStderr compares stderr's lines sorted: docker compose shows the
	// progress of what it does concurrently in the order it happens.
	SortStderr bool `json:"sortStderr,omitempty"`
	// Stdin is fed to both commands.
	Stdin string `json:"stdin,omitempty"`
	// AnyRequests says why the two may ask the engine different things.
	AnyRequests string `json:"anyRequests,omitempty"`
	// Polls says why how often a request repeats depends on timing (a
	// wait that inspects a container until a timeout ends it): the
	// requests are compared without their repeats, the run's with its
	// recording's as Micropod's with docker's.
	Polls    string  `json:"polls,omitempty"`
	Micropod *Output `json:"micropod,omitempty"`
	Oracle   *Output `json:"oracle,omitempty"`
}

// Output is what a command printed.
type Output struct {
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
	Code   int    `json:"code"`
	// Requests are what the command asked the fake engine (pings,
	// /version and /info left out), normalized and sorted.
	Requests []string `json:"requests,omitempty"`
	// asked is every request the command made of the case's engine, fake
	// or cassette, as "METHOD /path" without the version prefix: what the
	// guards below check (not recorded).
	asked []string
}

type printedOutput struct {
	Stdout, Stderr string
	Code           int
}

func (o Output) printed() printedOutput { return printedOutput{o.Stdout, o.Stderr, o.Code} }

func sameOutput(a, b Output) bool {
	return a.printed() == b.printed() && strings.Join(a.Requests, "\n") == strings.Join(b.Requests, "\n")
}

// homeHash is a compose config hash in a request or an output.
var homeHash = regexp.MustCompile(`(config-hash"?[=:]"?|^[a-z0-9_-]+ )[0-9a-f]{64}`)

// sameOutputElsewhere is sameOutput for a SharedHome case, whose config
// hashes cover paths under a home that is new each run: a hash is compared
// when the case is recorded (Micropod's and the oracle's, in the same home),
// not between runs.
func sameOutputElsewhere(a, b Output) bool {
	mask := func(o Output) Output {
		m := func(s string) string { return homeHash.ReplaceAllString(s, "${1}<HASH>") }
		o.Stdout, o.Stderr = m(o.Stdout), m(o.Stderr)
		o.Requests = slices.Clone(o.Requests)
		for i := range o.Requests {
			o.Requests[i] = m(o.Requests[i])
		}
		return o
	}
	return sameOutput(mask(a), mask(b))
}

// Case is a sequence of steps sharing a configuration directory.
type Case struct {
	Name string `json:"name"`
	// Engine is a cassette under testdata/cassettes ("" for none).
	Engine string `json:"engine,omitempty"`
	// Fake runs the case against a fresh fake engine (fakeengine) per
	// command line: the same world for both.
	Fake bool `json:"fake,omitempty"`
	// Moby makes the fake answer image lists as dockerd does (another
	// engine a user points the command at), not as the Micropod engine.
	Moby bool `json:"moby,omitempty"`
	// BuildKit gives the fake engine a fake BuildKit (fakebuildkit) on its
	// build upgrades.
	BuildKit bool `json:"buildkit,omitempty"`
	// Images are images the fake engine has before the case starts: a
	// name, then the paths it declares VOLUMEs for ("name /data").
	Images []string `json:"images,omitempty"`
	// Volumes are volumes the fake engine has before the case starts, with
	// their labels (made by hand, another tool, another project).
	Volumes map[string]map[string]string `json:"volumes,omitempty"`
	// SharedHome runs the oracle in Micropod's home directory (its own
	// configuration and engine still): what hashes a path under the home
	// (docker compose's config hash of a bind or a secret) is the same for
	// both. Only for cases whose commands write nothing there.
	SharedHome bool `json:"sharedHome,omitempty"`
	// Recorded: the engine is a cassette recorded from a real Micropod
	// engine (TestRecordCassette).
	Recorded bool `json:"recorded,omitempty"`
	// Files are made in the case's home directory first.
	Files map[string]string `json:"files,omitempty"`
	Steps []Step            `json:"steps"`
}

func step(mode Mode, why string, args ...string) Step { return Step{Args: args, Mode: mode, Why: why} }

func exact(args ...string) Step { return step(Exact, "", args...) }

// onEngine points every step at the case's cassette engine.
func onEngine(steps ...Step) []Step {
	for i := range steps {
		if steps[i].Env == nil {
			steps[i].Env = map[string]string{}
		}
		steps[i].Env["DOCKER_HOST"] = "{ENGINE}"
	}
	return steps
}

const (
	whyClient      = "the Client section names Micropod and its own version"
	whyDefaultHost = "the default context's endpoint is the Micropod machine's socket, not /var/run/docker.sock"
	whyNotYet      = "Micropod's docker does not serve this yet; it says so, with docker's exit code"
)

// cases is the Stage 0 matrix.
var cases = []Case{
	{Name: "grammar", Steps: []Step{
		exact("foo"),
		exact("--bogus"),
		exact("version", "--format", "{{"),
		exact("-H", "unix:///a", "--context", "b", "version"),
		step(Divergent, "the version string names Micropod", "--version"),
	}},
	{Name: "not-served", Engine: "micropod-engine", Steps: onEngine(
		step(Code, whyNotYet, "update", "--memory", "1g", "x"),
		step(Code, whyNotYet, "container", "update", "x"),
		step(Code, whyNotYet, "manifest", "rm", "nothing"),
		step(Code, "docker without plugins knows no compose; Micropod's does not serve compose watch yet", "compose", "watch"),
		step(Code, "docker without plugins knows no buildx; Micropod's does not serve bake yet", "buildx", "bake"),
	)},
	{Name: "context-store", Steps: []Step{
		{Args: []string{"context", "ls"}, Mode: Exact, Loose: true, Why: whyDefaultHost},
		{Args: []string{"context", "ls", "--format", "json"}, Mode: Divergent, Why: whyDefaultHost},
		exact("context", "ls", "-q"),
		exact("context", "show"),
		{Args: []string{"context", "inspect"}, Mode: Divergent, Why: whyDefaultHost},
		exact("context", "use", "nope"),
		exact("context", "create", "t1", "--description", "d 1", "--docker", "host=unix:///tmp/x.sock"),
		exact("context", "create", "default"),
		exact("context", "create", "bad name", "--docker", "host=unix:///x"),
		{Args: []string{"context", "ls"}, Mode: Exact, Loose: true, Why: whyDefaultHost},
		exact("context", "inspect", "t1"),
		exact("context", "inspect", "t1", "--format", "{{.Name}} {{.Endpoints.docker.Host}}"),
		exact("context", "inspect", "nope"),
		exact("context", "ls", "--format", "{{.Name}}|{{.Current}}"),
		exact("context", "ls", "--format", `table {{.Name}}\t{{.Description}}`),
		exact("context", "use", "t1"),
		exact("context", "show"),
		{Args: []string{"context", "show"}, Env: map[string]string{"DOCKER_CONTEXT": "default"}, Mode: Exact},
		exact("context", "rm", "t1"),
		exact("context", "use", "default"),
		exact("context", "rm", "t1", "t2"),
		exact("context", "rm", "t1"),
		{Args: []string{"context", "ls"}, Env: map[string]string{"DOCKER_HOST": "unix:///tmp/y.sock"}, Mode: Exact},
	}},
	{Name: "engine-micropod", Engine: "micropod-engine", Steps: []Step{
		{Args: []string{"version"}, Env: map[string]string{"DOCKER_HOST": "{ENGINE}"}, Mode: Server, Why: whyClient},
		{Args: []string{"info"}, Env: map[string]string{"DOCKER_HOST": "{ENGINE}"}, Mode: Server, Why: whyClient},
		{Args: []string{"version", "--format", "{{json .Server}}"}, Env: map[string]string{"DOCKER_HOST": "{ENGINE}"}, Mode: Exact},
		{Args: []string{"version", "--format", "{{.Server.Version}} {{.Server.APIVersion}} {{.Server.Os}}/{{.Server.Arch}} {{.Client.APIVersion}} {{.Server.Platform.Name}}"},
			Env: map[string]string{"DOCKER_HOST": "{ENGINE}"}, Mode: Exact},
		{Args: []string{"info", "--format", "{{.ServerVersion}}|{{.Swarm.LocalNodeState}}|{{.Images}}|{{json .SecurityOptions}}|{{.DockerRootDir}}|{{.CgroupVersion}}|{{.OSType}}/{{.Architecture}}|{{json .Plugins}}|{{.Driver}}|{{.NCPU}}|{{.MemTotal}}|{{json .Labels}}"},
			Env: map[string]string{"DOCKER_HOST": "{ENGINE}"}, Mode: Exact},
		{Args: []string{"info", "--format", "{{.ServerVersion}}"}, Env: map[string]string{"DOCKER_HOST": "{ENGINE}"}, Mode: Exact},
	}},
	{Name: "engine-other", Engine: "other-engine", Steps: []Step{
		{Args: []string{"-H", "{ENGINE}", "version"}, Mode: Server, Why: whyClient},
		{Args: []string{"-H", "{ENGINE}", "version", "--format", "{{json .Server}}"}, Mode: Exact},
		{Args: []string{"-H", "{ENGINE}", "info"}, Mode: Server, Why: whyClient},
		{Args: []string{"version", "--format", "{{json .Server}}"}, Env: map[string]string{"DOCKER_HOST": "{ENGINE}"},
			Mode: Exact},
		{Args: []string{"info", "--format", "{{.ServerVersion}}"}, Env: map[string]string{"DOCKER_HOST": "{ENGINE}"},
			Mode: Exact},
		{Args: []string{"info", "--format", "{{.ServerVersion}}"}, Env: map[string]string{"DOCKER_HOST": "{ENGINE}", "MICROPOD_DOCKER_PASSTHROUGH": "1"},
			Mode: Exact},
	}},
	{Name: "no-engine", Steps: []Step{
		{Args: []string{"version", "--format", "{{.Client.Os}}"}, Mode: Stderr, Loose: true,
			Why: "nothing answers: docker names /var/run/docker.sock, Micropod its machine's socket"},
		{Args: []string{"info", "--format", "{{.ServerVersion}}"}, Mode: Stderr, Loose: true,
			Why: "nothing answers: docker names /var/run/docker.sock, Micropod its machine's socket"},
		{Args: []string{"--context", "nope", "version"}, Mode: Exact},
		{Args: []string{"version"}, Env: map[string]string{"DOCKER_CONTEXT": "nope"}, Mode: Exact},
		{Args: []string{"version", "--format", "{{.Server.Version}}"}, Env: map[string]string{"DOCKER_HOST": "unix://{CONFIG}/gone.sock"},
			Mode: Divergent, Why: "an ambient socket that is gone is replaced by the Micropod machine (not running here), with one stderr line"},
	}},
}

type runEnv struct {
	home, config, machine string
	engine                *cassette.Server
	fake                  *fakeengine.Engine
	recordHost            string
	// creds is Micropod's API's registry logins (micropod-docker's, through
	// credentials.TestSockets; the oracle keeps its own in config.json).
	creds *fakeengine.Credentials
}

func (e runEnv) host() string {
	switch {
	case e.recordHost != "":
		return e.recordHost
	case e.engine != nil:
		return e.engine.Host
	case e.fake != nil:
		return e.fake.Host
	}
	return ""
}

func (e runEnv) expand(s string) string {
	if h := e.host(); h != "" {
		s = strings.ReplaceAll(s, "{ENGINE}", h)
	}
	s = strings.ReplaceAll(s, "{HOME}", e.home)
	s = strings.ReplaceAll(s, "{MACHINE_SOCKET}", "unix://"+filepath.Join(e.machine, "run", "docker.sock"))
	return strings.ReplaceAll(s, "{CONFIG}", e.config)
}

func (e runEnv) environ(st Step) map[string]string {
	env := map[string]string{
		"HOME": e.home, "DOCKER_CONFIG": e.config, "PATH": "/usr/bin:/bin",
		"MICROPOD_HVF_ROOT": e.machine, "TZ": "UTC", "CONF_FROM_ENV": "from-env",
	}

	for k, v := range st.Env {
		env[k] = e.expand(v)
	}
	return env
}

// normalize replaces what changes from run to run.
func (e runEnv) normalize(s string, loose bool) string {
	if h := e.host(); h != "" {
		s = strings.ReplaceAll(s, h, "unix://<ENGINE>")
	}
	s = strings.ReplaceAll(s, "unix://"+filepath.Join(e.machine, "run", "docker.sock"), "<DEFAULT-ENDPOINT>")
	s = strings.ReplaceAll(s, "unix:///var/run/docker.sock", "<DEFAULT-ENDPOINT>")
	s = strings.ReplaceAll(s, e.machine, "<MACHINE>")
	s = strings.ReplaceAll(s, e.config, "<CONFIG>")
	if e.creds != nil {
		s = strings.ReplaceAll(s, e.creds.Registry, "<REGISTRY-SOCKET>")
	}
	s = strings.ReplaceAll(s, "/private"+e.home, "<HOME>")
	s = strings.ReplaceAll(s, e.home, "<HOME>")
	// Go pointer values (a whole struct printed by a template) change
	// from run to run, docker's as much as Micropod's.
	s = pointer.ReplaceAllString(s, "0xPTR")
	// So do the goroutine numbers in docker's own crash (the divergent step).
	s = goroutine.ReplaceAllString(s, "goroutine N")
	s = logTime.ReplaceAllString(s, `time="<TIME>"`)
	// A one-off's config hash covers its name, which holds the slug.
	if strings.Contains(s, `"com.docker.compose.oneoff":"True"`) {
		s = oneoffHash.ReplaceAllString(s, `"com.docker.compose.config-hash":"<ONE-OFF>"`)
	}
	s = composeSlug.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasPrefix(m, "run-") {
			return "run-<SLUG>"
		}
		return `"com.docker.compose.slug":"<SLUG>"`
	})
	if loose {
		lines := strings.Split(s, "\n")
		spaces := regexp.MustCompile(` {2,}`)
		for i, l := range lines {
			lines[i] = strings.TrimRight(spaces.ReplaceAllString(l, "  "), " ")
		}
		s = strings.Join(lines, "\n")
	}
	return s
}

func runMicropod(e runEnv, st Step) Output {
	var out, errOut bytes.Buffer
	env := e.environ(st)
	args := make([]string, len(st.Args))
	for i, a := range st.Args {
		args[i] = e.expand(a)
	}
	e.resetRequests()
	before := 0
	if e.engine != nil {
		before = len(e.engine.Requests())
	}
	restore := setenv(env)
	if e.creds != nil {
		credentials.TestSockets = &credentials.Sockets{Registry: e.creds.Registry, API: e.creds.API}
		defer func() { credentials.TestSockets = nil }()
	}
	// Compose loads a project in the command's whole environment.
	cli.Environ = func() []string {
		list := make([]string, 0, len(env))
		for k, v := range env {
			list = append(list, k+"="+v)
		}
		sort.Strings(list)
		return list
	}
	defer func() { cli.Environ = os.Environ }()
	done := make(chan int, 1)
	go func() {
		done <- cli.Main(context.Background(), append([]string{"docker"}, args...),
			cli.Streams{In: strings.NewReader(st.Stdin), Out: &out, Err: &errOut}, func(k string) string { return env[k] })
	}()
	var code int
	select {
	case code = <-done:
	case <-time.After(stepTimeout):
		panic(fmt.Sprintf("micropod %v did not finish in %s", st.Args, stepTimeout))
	}
	restore()
	// The Go release that built the test binary is not part of the
	// expectation (only Micropod's own output names it).
	stdout := sortLines(strings.ReplaceAll(out.String(), runtime.Version(), "<GO-VERSION>"), st.SortLines)
	return Output{Stdout: e.normalize(stdout, st.Loose), Stderr: e.normalize(sortLines(errOut.String(), st.SortStderr), st.Loose), Code: code,
		Requests: e.requests(), asked: e.asked(before)}
}

// asked is every request made of the case's engine since the cassette had
// served before of them (the fake's are reset per command).
func (e runEnv) asked(before int) []string {
	var out []string
	if e.fake != nil {
		for _, r := range e.fake.Requests() {
			out = append(out, r.Method+" "+r.Path)
		}
	}
	if e.engine != nil {
		for _, r := range e.engine.Requests()[before:] {
			path := r.Path
			if r.Version != "" {
				path = strings.TrimPrefix(path, "/v"+r.Version)
			}
			out = append(out, r.Method+" "+path)
		}
	}
	return out
}

// commandOf is a step's docker command: its first word that is neither a
// global flag nor a global flag's value, and for a management command the
// subcommand too ("volume inspect").
func commandOf(args []string) string {
	var words []string
	for i := 0; i < len(args) && len(words) < 2; i++ {
		switch a := args[i]; {
		case len(words) == 0 && (a == "-H" || a == "--host" || a == "-c" || a == "--context" || a == "--config" ||
			a == "-l" || a == "--log-level"):
			i++
		case strings.HasPrefix(a, "-"):
		case len(words) == 1 && !slices.Contains([]string{"container", "image", "volume", "network", "system"}, words[0]):
			return words[0]
		default:
			words = append(words, a)
		}
	}
	return strings.Join(words, " ")
}

// noVersionRequest are the commands docker 29.10.1 sends no GET /version
// for, whatever the engine: those the plain-docker-engine case records
// (info, inspect, volume inspect) and ps and images, checked by hand
// against the same fixture. The recorded requests leave /version out (for
// both clients, by construction), so this is how a probe of Micropod's
// shows; other commands may ask it (buildx's docker driver asks the
// server's version for build, buildx ls and buildx inspect).
var noVersionRequest = map[string]bool{"info": true, "inspect": true, "volume inspect": true, "ps": true,
	"images": true}

// strayRequests are the GET /version requests of a step whose command
// docker never asks it for.
func strayRequests(st Step, o Output) []string {
	var stray []string
	for _, r := range o.asked {
		if r == "GET /version" && noVersionRequest[commandOf(st.Args)] {
			stray = append(stray, r)
		}
	}
	return stray
}

// setenv sets the process environment the command also reads directly
// (-e NAME takes NAME's value from it, as docker's does); restore puts it
// back.
func setenv(env map[string]string) (restore func()) {
	var undo []func()
	for _, k := range []string{"CONF_FROM_ENV"} {
		v, ok := env[k]
		if !ok {
			continue
		}
		old, had := os.LookupEnv(k)
		_ = os.Setenv(k, v)
		undo = append(undo, func() {
			if had {
				_ = os.Setenv(k, old)
			} else {
				_ = os.Unsetenv(k)
			}
		})
	}
	return func() {
		for _, u := range undo {
			u()
		}
	}
}

func (e runEnv) resetRequests() {
	if e.fake != nil {
		e.fake.Reset()
	}
}

// requests are what the fake engine was asked, normalized: the same
// question spelled the same way whichever client asked it.
func (e runEnv) requests() []string {
	if e.fake == nil {
		return nil
	}
	var out []string
	for _, r := range e.fake.Requests() {
		if r.Method == "GET" && (r.Path == "/version" || r.Path == "/info") {
			continue
		}
		out = append(out, e.normalize(r.Normalized(normalizeBody), false))
	}
	sort.Strings(out)
	return out
}

// normalizeBody is a request body with docker's unordered lists (Env and
// Binds come from maps) sorted and empty members dropped.
func normalizeBody(b []byte) string {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return fmt.Sprintf("<%d bytes>", len(b))
	}
	sortLists(v)
	data, _ := json.Marshal(v)
	return cassette.Normalize(data)
}

func sortLists(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if list, ok := x.([]any); ok && (k == "Env" || k == "Binds") {
				sort.Slice(list, func(a, b int) bool { return fmt.Sprint(list[a]) < fmt.Sprint(list[b]) })
			}
			sortLists(x)
		}
	case []any:
		for _, x := range t {
			sortLists(x)
		}
	}
}

func runOracle(t *testing.T, oracle string, e runEnv, st Step) Output {
	for name, env := range map[string]string{"docker-compose": "MICROPOD_DOCKER_COMPOSE_ORACLE",
		"docker-buildx": "MICROPOD_DOCKER_BUILDX_ORACLE"} {
		// docker compose (and buildx, which it builds with) are the oracle
		// docker's plugins, in the case's own configuration directory only
		// (conformance/fetch-compose-oracle.sh, fetch-buildx-oracle.sh).
		plugin := os.Getenv(env)
		if plugin == "" {
			continue
		}
		dir := filepath.Join(e.config, "cli-plugins")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(plugin, filepath.Join(dir, name)); err != nil && !os.IsExist(err) {
			t.Fatal(err)
		}
	}
	args := make([]string, len(st.Args))
	for i, a := range st.Args {
		args[i] = e.expand(a)
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, oracle, args...)
	env := e.environ(st)
	_, contextSet := env["DOCKER_CONTEXT"]
	if _, set := env["DOCKER_HOST"]; !set && !contextSet && !storeOnly(args) {
		// Never the host's /var/run/docker.sock (which may be another
		// runtime's): the same absent socket Micropod's command falls back
		// to. `docker context` never connects, and DOCKER_HOST would change
		// what it prints; with DOCKER_CONTEXT set the context decides (the
		// cases name only contexts that do not exist).
		env["DOCKER_HOST"] = e.expand("{MACHINE_SOCKET}")
	}
	for k, v := range st.OracleEnv {
		env[k] = e.expand(v)
	}
	cmd.Env = nil
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.Stdin = &out, &errOut, strings.NewReader(st.Stdin)
	e.resetRequests()
	code := 0
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if ctx.Err() != nil {
			t.Fatalf("oracle %v did not finish in %s", st.Args, stepTimeout)
		}
		if !ok {
			t.Fatalf("oracle %v: %v", st.Args, err)
		}
		code = ee.ExitCode()
	}
	return Output{Stdout: e.normalize(sortLines(out.String(), st.SortLines), st.Loose),
		Stderr: e.normalize(sortLines(errOut.String(), st.SortStderr), st.Loose), Code: code, Requests: e.requests()}
}

func sortLines(s string, sorted bool) string {
	if !sorted {
		return s
	}
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	sort.Strings(lines)
	return strings.Join(lines, "\n") + "\n"
}

// storeOnly is a `docker context` command, which reads only the store.
func storeOnly(args []string) bool {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a == "context"
		}
	}
	return false
}

// fromServer is stdout from its first line beginning "Server".
func fromServer(s string) string {
	if i := strings.Index(s, "\nServer"); i >= 0 {
		return s[i+1:]
	}
	if strings.HasPrefix(s, "Server") {
		return s
	}
	return ""
}

// agree checks Micropod's expected output against the oracle's per mode.
func agree(t *testing.T, name string, st Step) {
	t.Helper()
	m, o := st.Micropod, st.Oracle
	if m == nil || o == nil {
		t.Errorf("%s %v: missing recorded output; run with -update (and MICROPOD_DOCKER_ORACLE)", name, st.Args)
		return
	}
	if st.Mode != Exact && st.Mode != Divergent && st.Why == "" && !st.Loose {
		t.Errorf("%s %v: mode %s needs a reason", name, st.Args, st.Mode)
	}
	switch st.Mode {
	case Exact:
		if m.printed() != o.printed() {
			t.Errorf("%s %v: differs from docker\nmicropod: %+v\noracle:   %+v", name, st.Args, m.printed(), o.printed())
		}
	case Server:
		if fromServer(m.Stdout) != fromServer(o.Stdout) || m.Stderr != o.Stderr || m.Code != o.Code ||
			fromServer(o.Stdout) == "" {
			t.Errorf("%s %v: Server section differs from docker\nmicropod: %+v\noracle:   %+v", name, st.Args, *m, *o)
		}
	case Stdout:
		if m.Stdout != o.Stdout || m.Code != o.Code {
			t.Errorf("%s %v: stdout or exit code differs from docker\nmicropod: %+v\noracle:   %+v", name, st.Args, *m, *o)
		}
	case Stderr:
		if m.Stderr != o.Stderr || m.Code != o.Code {
			t.Errorf("%s %v: stderr or exit code differs from docker\nmicropod: %+v\noracle:   %+v", name, st.Args, *m, *o)
		}
	case Code:
		if m.Code != o.Code {
			t.Errorf("%s %v: exit code %d, docker's %d", name, st.Args, m.Code, o.Code)
		}
	case Divergent:
		if st.Why == "" {
			t.Errorf("%s %v: a divergent step needs a reason", name, st.Args)
		}
	default:
		t.Errorf("%s %v: unknown mode %q", name, st.Args, st.Mode)
	}
	if st.Mode != Divergent && st.AnyRequests == "" &&
		strings.Join(once(st, m.Requests), "\n") != strings.Join(once(st, o.Requests), "\n") {
		t.Errorf("%s %v: asks the engine other things than docker\nmicropod: %q\noracle:   %q", name, st.Args,
			m.Requests, o.Requests)
	}
}

func casePath(name string) string { return filepath.Join("testdata", name+".json") }

// once is a Polls step's requests without their repeats (sorted, as every
// step's are).
func once(st Step, requests []string) []string {
	if st.Polls == "" {
		return requests
	}
	return slices.Compact(slices.Sorted(slices.Values(requests)))
}

// TestRecordCassette drives the upstream CLI through a recorder for the
// cases recorded from a real engine:
//
//	MICROPOD_DOCKER_RECORD=<recorder DOCKER_HOST> MICROPOD_DOCKER_ORACLE=… go test ./conformance -run TestRecordCassette
//
// (cassette-record prints the host). Nothing else runs; the cassette is
// then sanitized (cassette-record sanitize) and the case recorded as usual.
func TestRecordCassette(t *testing.T) {
	host, oracle := os.Getenv("MICROPOD_DOCKER_RECORD"), os.Getenv("MICROPOD_DOCKER_ORACLE")
	if host == "" || oracle == "" {
		t.Skip("MICROPOD_DOCKER_RECORD and MICROPOD_DOCKER_ORACLE drive a recording")
	}
	for _, c := range cases {
		if !c.Recorded {
			continue
		}
		e := newEnv(t, Case{Name: c.Name, Files: c.Files})
		e.recordHost = host
		for _, st := range c.Steps {
			o := runOracle(t, oracle, e, st)
			t.Logf("%v -> %d", st.Args, o.Code)
		}
	}
}

func TestConformance(t *testing.T) {
	oracle := os.Getenv("MICROPOD_DOCKER_ORACLE")
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			var recorded Case
			if data, err := os.ReadFile(casePath(c.Name)); err == nil {
				if err := json.Unmarshal(data, &recorded); err != nil {
					t.Fatal(err)
				}
			} else if !*update {
				t.Fatalf("%s: %v (run with -update)", c.Name, err)
			}
			if !*update && len(recorded.Steps) != len(c.Steps) {
				t.Fatalf("%s: %d recorded steps for %d steps (run with -update)", c.Name, len(recorded.Steps), len(c.Steps))
			}
			micropod := newEnv(t, c)
			var oracleEnv runEnv
			if oracle != "" {
				oracleEnv = newEnv(t, c)
				if c.SharedHome {
					oracleEnv.home = micropod.home
				}
			}
			for i, st := range c.Steps {
				got := runMicropod(micropod, st)
				if stray := strayRequests(st, got); len(stray) > 0 {
					t.Errorf("%s %v: asks %v, which docker does not ask for this command", c.Name, st.Args, stray)
				}
				if *update {
					st.Micropod = &got
					if oracle != "" {
						o := runOracle(t, oracle, oracleEnv, st)
						st.Oracle = &o
					} else if i < len(recorded.Steps) {
						st.Oracle = recorded.Steps[i].Oracle
					}
					c.Steps[i] = st
					continue
				}
				want := recorded.Steps[i]
				if strings.Join(want.Args, "\x00") != strings.Join(st.Args, "\x00") {
					t.Fatalf("%s step %d: recorded %v, case has %v (run with -update)", c.Name, i, want.Args, st.Args)
				}
				same := sameOutput
				if c.SharedHome {
					same = sameOutputElsewhere
				}
				if st.Polls != "" {
					base := same
					same = func(a, b Output) bool {
						a.Requests, b.Requests = once(st, a.Requests), once(st, b.Requests)
						return base(a, b)
					}
				}
				if want.Micropod == nil || !same(got, *want.Micropod) {
					t.Errorf("%s %v:\ngot:  %+v\nwant: %+v", c.Name, st.Args, got, want.Micropod)
				}
				if oracle != "" {
					if o := runOracle(t, oracle, oracleEnv, st); want.Oracle == nil || !same(o, *want.Oracle) {
						t.Errorf("%s %v: the oracle now prints\n%+v\nnot the recorded\n%+v", c.Name, st.Args, o, want.Oracle)
					}
				}
				st.Micropod, st.Oracle = want.Micropod, want.Oracle
				agree(t, c.Name, st)
			}
			if *update {
				data, err := json.MarshalIndent(c, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(casePath(c.Name), append(data, '\n'), 0o644); err != nil {
					t.Fatal(err)
				}
				for _, st := range c.Steps {
					agree(t, c.Name, st)
				}
			}
		})
	}
}

// newEnv is a fresh home and configuration directory, a machine root with
// no socket in it (nothing here may reach a real engine), and the case's
// cassette engine.
func newEnv(t *testing.T, c Case) runEnv {
	t.Helper()
	root, err := os.MkdirTemp("", "mpd-conf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	e := runEnv{home: filepath.Join(root, "home"), config: filepath.Join(root, "config"), machine: filepath.Join(root, "machine")}
	for _, dir := range []string{e.home, e.config} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range c.Files {
		p := filepath.Join(e.home, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	creds, err := fakeengine.StartCredentials()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(creds.Close)
	e.creds = creds
	if c.Fake {
		fake, err := fakeengine.StartWith(c.Moby)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(fake.Close)
		e.fake = fake
		for _, image := range c.Images {
			fields := strings.Fields(image)
			fake.AddImage(fields[:1], map[string]string{"com.example.seeded": "true"}, fields[1:]...)
		}
		for _, name := range slices.Sorted(maps.Keys(c.Volumes)) {
			fake.AddVolume(name, c.Volumes[name])
		}
		if c.BuildKit {
			bk, err := fakebuildkit.New()
			if err != nil {
				t.Fatal(err)
			}
			fake.SetBuildKit(bk)
		}
		// The machine's socket is a link to the fake's, as
		// ~/.micropod/docker.sock links to the machine's: a step may reach
		// the fake as this Mac's own engine ({MACHINE_SOCKET}).
		if err := os.MkdirAll(filepath.Join(e.machine, "run"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(fake.Socket, filepath.Join(e.machine, "run", "docker.sock")); err != nil {
			t.Fatal(err)
		}
		e.creds.TrustEngine(fake.Socket)
	}
	if c.Engine != "" {
		cas, err := cassette.Load(filepath.Join("..", "testdata", "cassettes", c.Engine+".json"))
		if err != nil {
			t.Fatal(err)
		}
		srv, err := cassette.Start(cas)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(srv.Close)
		// A request the recording has no answer for (answered 501), or a
		// body other than the recorded one, is a step that no longer asks
		// what docker asked.
		t.Cleanup(func() {
			for _, p := range srv.Problems() {
				t.Errorf("%s: cassette %s: %s", c.Name, c.Engine, p)
			}
		})
		e.engine = srv
	}
	return e
}

func TestEveryNonExactStepSaysWhy(t *testing.T) {
	for _, c := range cases {
		for _, st := range c.Steps {
			if (st.Mode != Exact || st.SortLines || st.SortStderr || st.AnyRequests != "") && st.Why == "" && st.AnyRequests == "" {
				t.Errorf("%s %v: mode %s (or sorted output) without a reason", c.Name, st.Args, st.Mode)
			}
		}
	}
	_ = fmt.Sprint()
}
