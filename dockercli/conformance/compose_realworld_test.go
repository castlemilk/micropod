package conformance

// Real-world Compose files, each brought up with `up -d --wait`, listed,
// read and taken down with `down -v` on the fake engine by both tools, and
// compared (the requests too). The files use what such projects use: a web
// service with a database and a cache behind healthchecks, a build with
// args, a target and a secret, profiles, interpolation with defaults and a
// required variable, YAML anchors and x- extensions, the long and short
// port and volume syntax, networks with aliases, tmpfs, ulimits, cap_add
// and restart policies, file-based secrets and configs.

func init() {
	cases = append(cases, realWorldCases...)
}

const whyComposeWaitOrder = "docker compose checks every dependency condition and --wait concurrently: how often it " +
	"inspects a container, and which progress lines it shows before the first failure, depend on timing; " +
	"the outcome (exit code, and the steps that follow) is compared"

const whyComposeBuildProgress = "docker compose builds through buildx bake; Micropod's through BuildKit as `docker build` does: " +
	"the progress, and the engine requests around the build, differ; the image, its tags and labels do not"

var webStack = map[string]string{
	"shop/compose.yaml": `name: shop
x-defaults: &defaults
  restart: unless-stopped
  labels:
    com.example.stack: shop
  logging:
    driver: json-file
    options:
      max-size: 10m

services:
  web:
    <<: *defaults
    image: busybox:${WEB_TAG:-1.36.1}
    command: ["sleep", "3600"]
    environment:
      PORT: ${PORT:-8080}
      DATABASE_URL: postgres://app@db:5432/${DB_NAME:-shop}
      REDIS_URL: redis://cache:6379
    env_file:
      - path: web.env
        required: false
    ports:
      - "127.0.0.1:18080:8080"
      - target: 9090
        published: "19090"
        protocol: tcp
        host_ip: 127.0.0.1
    depends_on:
      db:
        condition: service_healthy
        restart: true
      cache:
        condition: service_started
    networks:
      frontend: {}
      backend:
        aliases: [shop-web, api]
    healthcheck:
      test: ["CMD", "true"]
      interval: 2s
      timeout: 1s
      retries: 3
      start_period: 1s
    cap_drop: [MKNOD]
    secrets: [api_key]
    configs:
      - source: nginx
        target: /etc/nginx.conf

  db:
    <<: *defaults
    image: alpine:3.19
    command: ["sleep", "3600"]
    environment:
      POSTGRES_DB: ${DB_NAME:-shop}
    volumes:
      - type: volume
        source: dbdata
        target: /var/lib/postgresql/data
      - ./init:/docker-entrypoint-initdb.d:ro
    tmpfs:
      - /run
      - /tmp:size=64m
    ulimits:
      nofile:
        soft: 1024
        hard: 2048
      nproc: 512
    healthcheck:
      test: ["CMD-SHELL", "test -d /tmp"]
      interval: 1s
      retries: 5
    networks: [backend]
    shm_size: 128m
    stop_grace_period: 20s

  cache:
    image: busybox:1.36.1
    command: ["sleep", "3600"]
    restart: always
    # Not that a cache needs its database: docker compose creates
    # independent services at once, in any order, and the fake engine's
    # container IDs follow the order of creation.
    depends_on: [db]
    healthcheck:
      test: ["CMD", "true"]
    networks:
      backend:
        aliases: [redis]
    sysctls:
      net.core.somaxconn: 1024

  migrate:
    image: busybox:1.36.1
    command: ["echo", "migrated"]
    restart: "no"
    profiles: [ops]
    depends_on:
      db:
        condition: service_healthy

volumes:
  dbdata:
    labels:
      com.example.backup: daily

networks:
  frontend: {}
  backend:
    driver: bridge
    internal: false

secrets:
  api_key:
    file: ./secrets/api_key.txt

configs:
  nginx:
    file: ./nginx.conf
`,
	"shop/web.env":              "FEATURE_FLAG=on\n",
	"shop/secrets/api_key.txt":  "s3cr3t\n",
	"shop/nginx.conf":           "events {}\n",
	"shop/init/01-schema.sql":   "create table t (id int);\n",
	"shop/capadd.compose.yml":   "name: capadd\nservices:\n  net:\n    image: busybox:1.36.1\n    command: [\"sleep\", \"3600\"]\n    cap_add: [NET_ADMIN]\n",
	"shop/required.compose.yml": "services:\n  r:\n    image: busybox:1.36.1\n    environment:\n      TOKEN: ${TOKEN:?TOKEN must be set}\n",
}

var buildStack = map[string]string{
	"builds/compose.yaml": `services:
  api:
    build:
      context: ./api
      dockerfile: Dockerfile.prod
      target: runtime
      args:
        VERSION: ${VERSION:-1.0.0}
      secrets: [npm_token]
      labels:
        com.example.built-by: compose
    image: example.com/builds/api:${VERSION:-1.0.0}
    command: ["sleep", "3600"]
  inline:
    build:
      context: .
      dockerfile_inline: |
        FROM busybox:1.36.1
        RUN echo inline > /built
    command: ["sleep", "3600"]
  docs:
    image: busybox:1.36.1
    command: ["sleep", "3600"]
    profiles: [docs]
secrets:
  npm_token:
    file: ./npm_token.txt
`,
	"builds/api/Dockerfile.prod": "FROM busybox:1.36.1 AS base\nARG VERSION\nRUN echo $VERSION > /version\n" +
		"FROM base AS runtime\nRUN --mount=type=secret,id=npm_token true\n",
	"builds/npm_token.txt": "tok\n",
}

func shop(args ...string) []string {
	return append([]string{"compose", "--project-directory", "{HOME}/shop"}, args...)
}

func builds(args ...string) []string {
	return append([]string{"compose", "--project-directory", "{HOME}/builds"}, args...)
}

var realWorldCases = []Case{
	withFiles(sharedHome(fake("compose-real-web",
		exact(shop("config")...),
		concurrent(shop("up", "-d", "--wait")...),
		exact(shop("ps")...),
		// db and cache: web binds files under the case's home, a path that
		// differs from machine to machine even cut short.
		Step{Args: shop("ps", "--format", "json", "db", "cache"), Mode: Code,
			Why: "docker compose's JSON joins the labels in a map's order, which changes from run to run"},
		Step{Args: shop("logs"), Mode: Exact, SortLines: true, Loose: true, Why: whyComposeLogs},
		exact(shop("port", "web", "8080")...),
		exact(shop("port", "web", "9090")...),
		exact(shop("images")...),
		exact(shop("top", "cache")...),
		exact(shop("exec", "-T", "web", "echo", "from exec")...),
		Step{Args: shop("--profile", "ops", "up", "-d", "--wait"), Mode: Stdout, AnyRequests: whyComposeWaitOrder,
			Why: whyComposeWaitOrder},
		concurrent(shop("restart", "db")...),
		concurrent(shop("up", "-d", "--scale", "cache=2")...),
		exact(shop("ps", "--services")...),
		concurrent(shop("--profile", "ops", "down", "-v")...),
		exact(shop("ps", "-a")...),
		exact("compose", "-f", "{HOME}/shop/required.compose.yml", "up", "-d"),
		concurrent("compose", "-f", "{HOME}/shop/capadd.compose.yml", "up", "-d"),
		concurrent("compose", "-f", "{HOME}/shop/capadd.compose.yml", "down"),
	)), webStack),
	// docker compose builds through buildx bake, which needs BuildKit's
	// gateway (the fake has none): the images are there already, so up
	// runs what the build would make, and `build` itself is compared live
	// (TestLiveCompose) and checked against the fake BuildKit
	// (TestComposeBuildAsksBuildKitForTheServicesImage).
	withFiles(Case{Name: "compose-real-build", Fake: true, SharedHome: true,
		Images: []string{"example.com/builds/api:1.0.0", "builds-inline"}, Steps: onEngine(
			exact(builds("config")...),
			Step{Args: builds("config", "--images"), Mode: Exact, SortLines: true, Why: whyComposeMapOrder},
			concurrent(builds("up", "-d", "--wait")...),
			exact(builds("ps")...),
			exact(builds("images")...),
			concurrent(builds("--profile", "docs", "up", "-d", "--wait", "docs")...),
			Step{Args: builds("--profile", "docs", "ps", "--services"), Mode: Exact, SortLines: true, Why: whyComposeMapOrder},
			concurrent(builds("--profile", "docs", "down", "-v", "--rmi", "local")...),
			exact(builds("images")...),
		)}, buildStack),
}

func sharedHome(c Case) Case { c.SharedHome = true; return c }

var commandsStack = map[string]string{
	"cmds/compose.yaml": `services:
  web:
    image: busybox:1.36.1
    command: ["sleep", "3600"]
    ports: ["127.0.0.1:18080:80", "9090"]
    depends_on:
      cache:
        condition: service_started
        restart: true
  cache:
    image: alpine:3.19
    command: ["sleep", "3600"]
  job:
    image: busybox:1.36.1
    command: ["echo", "done"]
    depends_on: [web]
  sick:
    image: busybox:1.36.1
    command: ["sleep", "3600"]
    profiles: [sick]
    healthcheck:
      test: ["CMD", "false"]
  slow:
    image: busybox:1.36.1
    command: ["sleep", "3600"]
    profiles: [slow]
    healthcheck:
      test: ["CMD", "sleep", "3600"]
  pool:
    image: alpine:3.19
    command: ["sleep", "3600"]
    profiles: [pool]
    deploy:
      replicas: 2
`,
	"cmds/override.yaml": `services:
  web:
    environment:
      FROM_OVERRIDE: "yes"
`,
	"cmds/file.txt": "hello\n",
}

func cmds(args ...string) []string {
	return append([]string{"compose", "--project-directory", "{HOME}/cmds"}, args...)
}

func init() {
	cases = append(cases, withFiles(sharedHome(fake("compose-commands",
		concurrent(cmds("create")...),
		exact(cmds("ps", "-a")...),
		concurrent(cmds("up", "-d", "--scale", "cache=2")...),
		exact(cmds("ps", "-a")...),
		exact(cmds("ps", "--orphans=false")...),
		exact("compose", "ls", "--filter", "name=cm"),
		exact(cmds("port", "--index", "1", "web", "80")...),
		exact(cmds("port", "--index", "2", "web", "80")...),
		exact(cmds("exec", "--index", "2", "-T", "cache", "echo", "two")...),
		Step{Args: cmds("cp", "{HOME}/cmds/file.txt", "cache:/tmp/f.txt"), Mode: Exact, SortStderr: true,
			Why: whyComposeConcurrent},
		exact(cmds("logs", "--since", "2019-06-01T00:00:00Z", "--no-log-prefix", "job")...),
		exact(cmds("run", "--rm", "-T", "--no-deps", "--entrypoint", "echo from entrypoint", "job")...),
		exact(cmds("kill", "--remove-orphans", "-s", "SIGTERM", "job")...),
		exact(cmds("port", "web", "80")...),
		exact(cmds("port", "web", "9090")...),
		exact(cmds("port", "web", "81")...),
		exact(cmds("top", "web")...),
		exact(cmds("images")...),
		Step{Args: cmds("images", "-q"), Mode: Exact, SortLines: true, Why: whyComposeMapOrder},
		concurrent(cmds("restart", "cache")...),
		concurrent(cmds("stop", "job")...),
		in("n\n", exact(cmds("rm")...)),
		in("y\n", concurrent(cmds("rm")...)),
		exact(cmds("cp", "web:/etc/hostname", "{HOME}/cmds/copied")...),
		concurrent(cmds("cp", "{HOME}/cmds/file.txt", "web:/tmp/file.txt")...),
		concurrent(cmds("up", "-d", "--no-deps", "web")...),
		exact(cmds("wait", "job")...),
		concurrent(cmds("push")...),
		Step{Args: cmds("--profile", "sick", "up", "-d", "--wait", "sick"), Mode: Stdout, AnyRequests: whyComposeWaitOrder,
			Why: whyComposeWaitOrder},
		concurrent(cmds("run", "--rm", "-T", "-p", "127.0.0.1:18081:80", "-v", "{HOME}/cmds:/src:ro", "--no-deps", "web", "echo", "ran")...),
		Step{Args: cmds("--profile", "slow", "up", "-d", "--wait", "--wait-timeout", "1", "slow"), Mode: Exact, SortStderr: true,
			Why: whyComposeConcurrent, Polls: "how often a wait inspects the container before its timeout ends it depends on timing"},
		concurrent(cmds("--ansi", "never", "--progress", "plain", "--profile", "pool", "up", "-d", "pool")...),
		exact(cmds("--profile", "pool", "ps", "pool")...),
		concurrent(cmds("run", "-d", "--service-ports", "--name", "cmds-web-ports", "web")...),
		concurrent(cmds("run", "--rm", "-T", "-u", "nobody", "-w", "/tmp", "-l", "com.example.run=1", "--no-deps", "cache", "pwd")...),
		exact(cmds("ps", "-a", "web")...),
		// web, job and cache: pool's two replicas are created at once, in
		// either order (their IDs too).
		Step{Args: cmds("events", "--json", "--since", "2019-06-01T00:00:00Z", "--until", "2019-06-01T04:00:00Z", "web", "job", "cache"),
			Mode: Exact, SortLines: true, Why: whyComposeConcurrent},
		Step{Args: []string{"compose", "config", "--services"}, Env: map[string]string{"COMPOSE_FILE": "{HOME}/cmds/compose.yaml:{HOME}/cmds/override.yaml"},
			Mode: Exact, SortLines: true, Why: whyComposeMapOrder},
		exact("compose", "-f", "{HOME}/cmds/compose.yaml", "-f", "{HOME}/cmds/override.yaml", "config", "web"),
		concurrent(cmds("down", "web")...),
		exact(cmds("ps", "-a")...),
		concurrent(cmds("down")...),
		exact(cmds("ps", "-a")...),
		concurrent(cmds("--profile", "sick", "--profile", "slow", "--profile", "pool", "down", "-v", "--rmi", "all")...),
		exact(cmds("images")...),
		concurrent(cmds("pull", "web")...),
		step(Divergent, "compose watch is not served yet (file sync comes later); it says so", cmds("watch")...),
		// Last: docker compose's own runs of these change the project.
		step(Divergent, "refused: Micropod's compose has no dry run", cmds("--dry-run", "down")...),
		step(Divergent, "refused: Micropod's compose has no interactive menu", cmds("up", "-d", "--menu")...),
	)), commandsStack))
}

// volumesStack has an anonymous volume, an image whose VOLUME no mount
// covers, the project's own volume, an external one, and two declared
// volumes that exist already: one made by hand (no labels), one another
// project made.
var volumesStack = map[string]string{
	"vols/compose.yaml": `services:
  db:
    image: example.com/vols/db:1
    command: ["sleep", "3600"]
    environment:
      GEN: ${GEN:-1}
    volumes:
      - /scratch
      - own:/own
      - shared:/shared
      - handmade:/handmade
      - other:/other
volumes:
  own: {}
  shared:
    external: true
    name: shared-data
  handmade:
    name: handmade-data
  other:
    name: other-data
`,
	"vols/full.yaml": `services:
  db:
    image: example.com/vols/db:1
    command: ["sleep", "3600"]
    environment:
      GEN: ${GEN:-1}
    volumes:
      - /scratch
      - own:/own
      - shared:/shared
      - handmade:/handmade
      - other:/other
  extra:
    image: busybox:1.36.1
    command: ["sleep", "3600"]
    # created after db, so that the containers' IDs do not depend on
    # which of the two docker compose creates first
    depends_on: [db]
volumes:
  own: {}
  shared:
    external: true
    name: shared-data
  handmade:
    name: handmade-data
  other:
    name: other-data
`,
}

func vols(args ...string) []string {
	return append([]string{"compose", "--project-directory", "{HOME}/vols"}, args...)
}

func volsFull(args ...string) []string {
	return append([]string{"compose", "--project-directory", "{HOME}/vols", "-f", "{HOME}/vols/full.yaml"}, args...)
}

func init() {
	c := withFiles(Case{Name: "compose-volumes", Fake: true, SharedHome: true,
		Images: []string{"example.com/vols/db:1 /var/lib/data"},
		Volumes: map[string]map[string]string{
			"shared-data":   {},
			"handmade-data": {},
			"other-data":    {"com.docker.compose.project": "elsewhere", "com.docker.compose.volume": "other"},
		},
		Steps: onEngine(
			concurrent(vols("up", "-d")...),
			// A changed configuration: the new container takes over the
			// anonymous volumes (the service's and the image's).
			Step{Args: vols("up", "-d"), Env: map[string]string{"GEN": "2"}, Mode: Exact, SortStderr: true,
				Why: whyComposeConcurrent},
			// -V: new anonymous volumes; the old ones are left.
			Step{Args: vols("up", "-d", "-V"), Env: map[string]string{"GEN": "2"}, Mode: Exact, SortStderr: true,
				Why: whyComposeConcurrent},
			exact(vols("up", "-d", "--no-recreate", "-V")...),
			Step{Args: []string{"volume", "ls", "--format", "{{.Name}}"}, Mode: Exact, SortLines: true,
				Why: "the engine lists volumes in its own order"},
			// Orphans: with the file that has extra, then without it.
			Step{Args: volsFull("up", "-d"), Env: map[string]string{"GEN": "2"}, Mode: Exact, SortStderr: true,
				Why: whyComposeConcurrent},
			Step{Args: vols("up", "-d"), Env: map[string]string{"GEN": "2"}, Mode: Exact, SortStderr: true,
				Why: whyComposeConcurrent},
			exact(vols("kill", "-s", "SIGTERM")...),
			concurrent(vols("up", "-d", "--remove-orphans")...),
			Step{Args: volsFull("up", "-d"), Env: map[string]string{"GEN": "2"}, Mode: Exact, SortStderr: true,
				Why: whyComposeConcurrent},
			Step{Args: vols("up", "-d", "--remove-orphans"), Env: map[string]string{"GEN": "2"}, Mode: Exact,
				SortStderr: true, Why: whyComposeConcurrent},
			concurrent(vols("run", "-d", "--name", "vols-oneoff", "db")...),
			concurrent(vols("down", "-v")...),
			exact(vols("ps", "-a")...),
			concurrent(vols("down", "-v", "--remove-orphans")...),
			Step{Args: []string{"volume", "ls", "--format", "{{.Name}}"}, Mode: Exact, SortLines: true,
				Why: "the engine lists volumes in its own order"},
			// Without a file: the project's labels say what it holds.
			Step{Args: volsFull("up", "-d"), Env: map[string]string{"GEN": "2"}, Mode: Exact, SortStderr: true,
				Why: whyComposeConcurrent},
			concurrent("compose", "-p", "vols", "down", "-v", "--remove-orphans"),
			Step{Args: []string{"volume", "ls", "--format", "{{.Name}}"}, Mode: Exact, SortLines: true,
				Why: "the engine lists volumes in its own order"},
		)}, volumesStack)
	cases = append(cases, c)
}
