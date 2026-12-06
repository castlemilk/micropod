package conformance

// Stage 1 PR 4: `docker compose`, compared with docker compose v5.8.1 (the
// oracle docker's plugin, MICROPOD_DOCKER_COMPOSE_ORACLE, fetched by
// fetch-compose-oracle.sh with its SHA-256 pinned):
//
//	MICROPOD_DOCKER_ORACLE=<docker> MICROPOD_DOCKER_COMPOSE_ORACLE=<docker-compose> go test ./conformance -update

func init() {
	cases = append(cases, composeCases...)
}

const (
	whyComposeConcurrent = "docker compose works on a project's resources concurrently: its progress lines come in the order things happen"
	whyComposeMapOrder   = "docker compose prints these from a map, in an order that changes from run to run"
	whyComposeLogs       = "docker compose reads each container's logs concurrently: lines come in the order they arrive, " +
		"and a prefix is padded to the widest container name registered so far"
	whyComposeVersion = "Micropod's compose names Micropod, never Docker's Compose, with the Compose release it matches"
)

// composeProject is a project in a directory whose name is normalised
// into the project name ("My_App.v2" → my_appv2), with what every loading
// feature reads: .env, env_file, interpolation with defaults, a required
// variable, profiles, depends_on conditions, a healthcheck, extends,
// include, and an override file the default lookup merges.
var composeProject = map[string]string{
	"My_App.v2/compose.yaml": `services:
  web:
    image: busybox:${TAG:-1.36.1}
    command: ["sh", "-c", "echo $${GREETING} && sleep 3600"]
    environment:
      GREETING: ${GREETING:-hello}
      FROM_DOTENV: ${DOTENV_VALUE}
    env_file: web.env
    ports:
      - "127.0.0.1:18080:80"
      - "9090"
    labels:
      com.example.role: web
    healthcheck:
      test: ["CMD", "true"]
      interval: 2s
      retries: 3
    depends_on:
      db:
        condition: service_healthy
      init:
        condition: service_completed_successfully
    volumes:
      - data:/data
      - /srv/site:/site:ro
    networks: [front, back]
  db:
    extends:
      file: base.yaml
      service: base
    healthcheck:
      test: ["CMD-SHELL", "test -e /tmp"]
      interval: 1s
    networks: [back]
  init:
    image: busybox:1.36.1
    command: ["true"]
  debug:
    image: busybox:1.36.1
    profiles: [debug]
    command: ["sleep", "3600"]
    volumes:
      - ./site:/site:ro
include:
  - inc/compose.yaml
volumes:
  data: {}
networks:
  front: {}
  back:
    internal: true
`,
	"My_App.v2/compose.override.yaml": `services:
  web:
    environment:
      OVERRIDDEN: "yes"
`,
	"My_App.v2/.env":      "DOTENV_VALUE=from-dotenv\nTAG=1.36.1\n",
	"My_App.v2/web.env":   "FROM_ENV_FILE=1\n# a comment\nQUOTED=\"a b\"\n",
	"My_App.v2/base.yaml": "services:\n  base:\n    image: busybox:1.36.1\n    command: [\"sleep\", \"3600\"]\n    labels:\n      com.example.base: \"true\"\n",
	"My_App.v2/inc/compose.yaml": `services:
  sidecar:
    image: busybox:1.36.1
    command: ["sleep", "3600"]
`,
	"My_App.v2/other.yaml": `name: renamed
services:
  web:
    environment:
      FROM_OTHER: "1"
  extra:
    image: busybox:1.36.1
`,
	"My_App.v2/alt.env":         "DOTENV_VALUE=from-alt\n",
	"My_App.v2/required.yaml":   "services:\n  r:\n    image: busybox:${MUST:?MUST is required}\n",
	"My_App.v2/broken.yaml":     "services:\n  web:\n    image: [\n",
	"My_App.v2/invalid.yaml":    "services:\n  web:\n    image: busybox\n    bogus_key: 1\n",
	"My_App.v2/site/index.html": "hi\n",
}

func compose(args ...string) []string {
	return append([]string{"compose", "--project-directory", "{HOME}/My_App.v2"}, args...)
}

var composeCases = []Case{
	withFiles(Case{Name: "compose-config", Steps: []Step{
		exact(compose("config")...),
		exact(compose("config", "--format", "json")...),
		exact(compose("config", "web")...),
		exact(compose("--profile", "debug", "config")...),
		exact(compose("--env-file", "{HOME}/My_App.v2/alt.env", "config")...),
		exact(compose("-p", "Chosen", "config")...),
		exact("compose", "-f", "{HOME}/My_App.v2/compose.yaml", "-f", "{HOME}/My_App.v2/other.yaml", "config"),
		exact(compose("config", "--no-interpolate")...),
		exact(compose("config", "--no-normalize")...),
		exact(compose("config", "--no-path-resolution")...),
		exact(compose("config", "-q")...),
		{Args: compose("config", "--services"), Mode: Exact, SortLines: true, Why: whyComposeMapOrder},
		{Args: compose("config", "--volumes"), Mode: Exact, SortLines: true, Why: whyComposeMapOrder},
		{Args: compose("config", "--networks"), Mode: Exact, SortLines: true, Why: whyComposeMapOrder},
		{Args: compose("config", "--images"), Mode: Exact, SortLines: true, Why: whyComposeMapOrder},
		exact(compose("config", "--profiles")...),
		exact(compose("config", "--hash", "*")...),
		exact(compose("config", "--hash", "web,db")...),
		{Args: compose("config", "--variables"), Mode: Exact, SortLines: true, Why: whyComposeMapOrder},
		exact(compose("config", "nosuch")...),
		exact("compose", "-f", "{HOME}/My_App.v2/required.yaml", "config"),
		{Args: []string{"compose", "-f", "{HOME}/My_App.v2/required.yaml", "config"}, Env: map[string]string{"MUST": "1.36.1"}, Mode: Exact},
		exact("compose", "-f", "{HOME}/My_App.v2/broken.yaml", "config"),
		exact("compose", "-f", "{HOME}/My_App.v2/invalid.yaml", "config"),
		exact("compose", "-f", "{HOME}/My_App.v2/missing.yaml", "config"),
		{Args: compose("config"), Env: map[string]string{"COMPOSE_PROJECT_NAME": "from_env", "TAG": "latest"}, Mode: Exact},
		{Args: compose("config", "--services"), Env: map[string]string{"COMPOSE_PROFILES": "debug"}, Mode: Exact,
			SortLines: true, Why: whyComposeMapOrder},
		exact("compose", "version", "--short"),
		step(Divergent, whyComposeVersion, "compose", "version"),
	}}, composeProject),
	withFiles(fake("compose-lifecycle",
		concurrent(composeDemo("up", "-d")...),
		exact(composeDemo("ps")...),
		exact(composeDemo("ps", "-a", "-q")...),
		exact(composeDemo("ps", "--services")...),
		exact("compose", "ls"),
		exact("compose", "ls", "-a", "--format", "json"),
		concurrent(composeDemo("up", "-d")...),
		exact(composeDemo("stop")...),
		exact(composeDemo("ps", "-a")...),
		exact(composeDemo("start")...),
		exact(composeDemo("restart", "web")...),
		concurrent(composeDemo("pause")...),
		concurrent(composeDemo("unpause")...),
		exact(composeDemo("kill", "web")...),
		exact(composeDemo("rm", "-f")...),
		concurrent(composeDemo("up", "-d", "--force-recreate")...),
		exact(composeDemo("down")...),
		exact(composeDemo("ps", "-a")...),
		exact("compose", "-p", "demo", "down"),
	), composeDemoFiles),
	withFiles(fake("compose-logs-exec-pull",
		concurrent(composeLogs("up", "-d")...),
		Step{Args: composeLogs("logs"), Mode: Exact, SortLines: true, Loose: true, Why: whyComposeLogs},
		exact(composeLogs("logs", "web")...),
		exact(composeLogs("logs", "-t", "--tail", "1", "web")...),
		Step{Args: composeLogs("logs", "--no-log-prefix"), Mode: Exact, SortLines: true, Why: whyComposeConcurrent},
		exact(composeLogs("exec", "-T", "idle", "echo", "hi")...),
		exact(composeLogs("exec", "-T", "-e", "A=1", "-u", "nobody", "-w", "/tmp", "idle", "sh", "-c", "exit 3")...),
		exact(composeLogs("exec", "-T", "nosuch", "true")...),
		concurrent(composeLogs("pull")...),
		concurrent(composeLogs("pull", "web")...),
		concurrent(composeLogs("down")...),
	), composeLogsFiles),
	withFiles(fake("compose-attached",
		attachedStep(composeAttach("up")...),
		attachedStep(composeAttach("up", "--no-log-prefix")...),
		concurrent(composeAttach("down")...),
	), composeAttachFiles),
	withFiles(fake("compose-run",
		concurrent(composeDemo("run", "--rm", "-T", "web", "echo", "hi")...),
		concurrent(composeDemo("run", "-T", "-e", "X=1", "--entrypoint", "sh", "web", "-c", "exit 2")...),
		concurrent(composeDemo("run", "--no-deps", "-T", "--name", "named", "cache", "echo", "named")...),
		exact(composeDemo("ps", "-a")...),
		concurrent(composeDemo("down")...),
	), composeDemoFiles),
}

var composeLogsFiles = map[string]string{
	"logs/compose.yaml": `services:
  web:
    image: busybox:1.36.1
    command: ["echo", "hello from web"]
    depends_on: [longer-name]
  longer-name:
    image: busybox:1.36.1
    command: ["echo", "hi"]
    depends_on: [idle]
  idle:
    image: alpine:3.19
    command: ["sleep", "3600"]
`,
}

func composeLogs(args ...string) []string {
	return append([]string{"compose", "--project-directory", "{HOME}/logs"}, args...)
}

var composeAttachFiles = map[string]string{
	"attach/compose.yaml": `services:
  web:
    image: busybox:1.36.1
    command: ["echo", "hello from web"]
    depends_on: [other]
  other:
    image: busybox:1.36.1
    command: ["echo", "hi"]
`,
}

func composeAttach(args ...string) []string {
	return append([]string{"compose", "--project-directory", "{HOME}/attach"}, args...)
}

// attachedStep is an attached up: its output and progress come in the
// order things happen, and its prefixes are padded as names register.
func attachedStep(args ...string) Step {
	return Step{Args: args, Mode: Exact, SortLines: true, SortStderr: true, Loose: true, Why: whyComposeLogs}
}

var composeDemoFiles = map[string]string{
	"demo/compose.yaml": `services:
  web:
    image: busybox:1.36.1
    command: ["sleep", "3600"]
    labels:
      com.example.role: web
    ports:
      - "127.0.0.1:18080:80"
    depends_on: [cache]
    volumes:
      - data:/data
  cache:
    image: alpine:3.19
    command: ["sleep", "3600"]
volumes:
  data: {}
`,
}

// concurrent is a step whose progress lines are compared in sorted order.
func concurrent(args ...string) Step {
	return Step{Args: args, Mode: Exact, SortStderr: true, Why: whyComposeConcurrent}
}

func composeDemo(args ...string) []string {
	return append([]string{"compose", "--project-directory", "{HOME}/demo"}, args...)
}
