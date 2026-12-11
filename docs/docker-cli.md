# Micropod's docker command

Micropod ships its own `docker` command, `micropod-docker`. It speaks the docker command line (its grammar, output
formats and exit codes) and drives the Micropod engine through the engine's Docker Engine API. It is Micropod's program,
built from `dockercli/` in this repository and signed inside Micropod.app. It is not Docker's CLI, contains none of it,
and needs nothing from Docker Inc. at run time: a Mac with Micropod and no Docker Desktop, no docker CLI, no buildx or
compose plugin and no `docker-credential-desktop` is fully served.

The rule: setup, the app and updates link Micropod's docker as `docker` and `docker-compose` in `~/.local/bin` only
when no other container engine (Docker Desktop, OrbStack, Rancher Desktop, Colima, a podman machine) is installed on
the Mac; `micropod docker cli install`, typed, links it regardless, and `micropod docker cli uninstall` keeps it off
(see "Installing it"). A bare docker client such as Homebrew's `docker` formula is not an engine and does not block
it. Every update of the app updates the command, because the links point into the bundle. The default is also keyed on
what the binary serves: only a build whose `serves`
holds `run`, `build` and `compose` (`DockerCommandInstall.defaultLinkCapabilities`) goes on PATH unasked, because a
`docker` on PATH lets tools that check `command -v docker`, `docker version` or `docker info` (test suites that skip
without Docker, kind, devcontainers, Testcontainers' compose module, anything calling `docker-compose`) go on and then
fail at the one that is missing. Since stage 1 PR 4 it serves all three.

## What it serves

It is being built in stages. Anything it does not serve yet fails loudly, with docker's exit code for a refused command
(125 for `run`, 1 otherwise) and a message that names the command. It never quietly does something else.

| Stage | Commands | State |
| --- | --- | --- |
| 0 | `version`, `info`, `context ls\|show\|inspect\|use\|create\|rm`, `--version`, `--help`, the global flags | served |
| 1, PR 1 | containers: `run`, `create`, `start` (`-a`, `-i`), `attach`, `stop`, `restart`, `kill`, `rm`, `ps`, `logs`, `exec`, `inspect`, `wait`, `cp`, `stats` (streaming and `--no-stream`), `port`, `top`, `rename`, `pause`, `unpause`, `diff`, `container ls\|rm\|prune\|inspect\|attach\|…`; images: `pull`, `images` (tree and classic), `rmi`, `tag`, `image inspect\|ls\|rm\|prune\|pull\|tag`; `volume ls\|create\|rm\|inspect\|prune`; `network ls\|create\|rm\|inspect\|connect\|disconnect\|prune`; `system df [-v]\|prune\|events\|info`, `events`, `inspect` | served |
| 1, PR 2 | `login`, `logout` (Micropod's own login store, in the login keychain), `push` (`-a`, `-q`, `--platform`), `image push`, the login a `pull`, `run`, `create`, `push` and `search` send, `search` | served |
| 1, PR 3 | `build` and `image build` through the engine's BuildKit (see "Building"), `builder build\|prune`, `buildx build\|ls\|inspect\|version\|use\|prune` (`create`, `rm` and `stop` refused: there is one builder), `save`, `load`, `import`, `export`, `commit`, `history` | served |
| 1, PR 4 | `compose config\|version\|up\|down\|ps\|ls\|logs\|exec\|run\|build\|pull\|push\|create\|start\|stop\|restart\|kill\|pause\|unpause\|rm\|images\|top\|port\|events\|cp\|wait`, and `docker-compose` for each (see "Compose") | served |
| 2 | `buildx imagetools inspect` (`--raw`, `--format`), read through the engine (see "Registry reads") | served |
| later | `buildx bake\|du\|history`, `buildx imagetools create`, `compose watch\|attach\|stats\|scale\|commit\|export\|volumes\|publish\|bridge`, `manifest` (`manifest inspect` included), `context export\|import\|update`, `update` and `container update` | not yet |
| never | `swarm`, `stack`, `service`, `node`, `secret`, `config`, `plugin`, `trust`, `checkpoint` | refused by name: Micropod engines run no swarm or plugins |

`docker --help` marks what is not served yet with `*` and what is refused with `-`.

What a CI job or a developer commonly runs, as this build serves it:

| Commands | |
| --- | --- |
| `run`, `exec`, `ps`, `logs`, `inspect`, `cp`, `images`, `pull`, `push`, `login`, `logout`, `version`, `info` | served |
| `build`, `buildx build\|ls\|inspect\|version\|use\|prune`, `builder build\|prune` | served |
| `buildx imagetools inspect NAME` (`--raw`, `--format`) | served, read through the Micropod engine with the login a pull sends (see "Registry reads") |
| `compose up\|down\|run\|logs\|ps\|build\|pull\|exec\|config` (and the rest of PR 4's list), `docker-compose …` | served, built in: `docker compose` needs no CLI plugin |
| `network ls\|create\|rm\|inspect\|connect\|disconnect\|prune`, `volume ls\|create\|rm\|inspect\|prune` | served |
| `system df\|prune\|events\|info`, `context ls\|show\|inspect\|use\|create\|rm` | served |
| `buildx create\|rm\|stop` | refused, exit 1: Micropod engines build with their own BuildKit, so there is no other builder |
| `buildx bake`, `compose watch`, `manifest` (`manifest inspect` included), `update`, `context export\|import\|update` | not yet: the command says it is not supported yet and lists what is, exit 1 |
| `buildx imagetools create` | not yet: the command says so and names `docker buildx build --platform linux/amd64,linux/arm64 --push -t NAME .`, which builds and pushes a multi-platform index, exit 1 |
| Docker Desktop's own plugins (`scout`, `init`, `debug`, …) | docker's `unknown command`, exit 1, as docker without the plugin |

`run` and `create` take every docker 29 flag and send it as docker does; the engine decides what a shared machine
allows, and a refusal is the engine's own message with docker's exit code (125), for example
`docker: Error response from daemon: --gpus is not available: this machine has no GPU to give a container`.
`--mount` takes docker 29's keys and refuses what docker refuses (`bind-nonrecursive`, a `bind-*` key on a volume
mount, `bind-recursive=readonly` without `readonly` and `bind-propagation=rprivate`, …). The Micropod engine refuses what
it does not do: `bind-recursive` other than `enabled`, `bind-propagation` other than `private` and
`rprivate`, `volume-subpath`, `volume-driver`, `volume-opt` and `type=image` (`image-subpath`). It accepts
`bind-create-src` and `consistency` and drops them, and accepts `volume-label` but keeps no labels on the volume a mount
creates.
`-p` reads ranges as docker does: ranges of one size map port to port, `8080-8081:80` is sent as a host range for the
engine to pick from (the Micropod engine takes a single host port only, and refuses it), and ranges of other sizes,
`8080:80-81` among them, are refused. `--env-file` and `--label-file` drop a UTF-8 byte order mark from the first line.
`--network` takes docker's long form (`name=…,alias=…,ip=…,ip6=…,mac-address=…,link-local-ip=…,driver-opt=…,gw-priority=…`).
Detach keys (`ctrl-p ctrl-q`, `--detach-keys`, `detachKeys` in `config.json`) detach `run -it`, `start -ai`, `attach`
and `exec -it` as docker's do. A flag that needs a newer Engine API than the engine speaks says so in docker's words:
`"--platform" requires API version 1.49, but the Docker daemon API version is 1.47` (`image inspect --platform`;
`rmi --platform` needs 1.50, `run --umask` 1.56).

`--format` templates run as docker runs them: over the Engine API's objects as typed values first (docker's Go field
names such as `ID` and `DNS`, zero values for what the engine leaves out, `<nil>` for an absent `State.Health`, a whole
object printed as a Go struct), and over the engine's JSON only when that fails, so `{{.Id}}` and `{{.HostConfig.Dns}}`
work too. The types (`dockercli/internal/apitypes`) declare the API's objects with the Go field names, field order,
value types and JSON tags of moby's `api/types` (Apache-2.0), because docker's templates name those Go fields. They were
written for Micropod: no moby source file was copied, the comments and code are Micropod's own, no Docker or moby
package is linked, and the conformance suite checks them against docker 29.10.1. `dockercli/NOTICE` says the same, and
that the progress display re-implements the docker CLI's and the messages reproduce docker's wording.

### What does not match docker yet

Measured against docker 29.10.1 by the conformance suite (below); every step that differs says why there.

- `docker run -a stdout` (or `-a stderr`) without a TTY when the container writes to the other stream: docker 29.10.1
  crashes (a nil writer in its stream copy); Micropod drops that stream.
- An image tagged in several repositories lists them sorted in the classic `images` formats; docker lists them in a
  map's (random) order.
- `docker cp` on a terminal ends with docker's `Successfully copied …` line, but does not draw docker's transient
  progress line while it copies (the final screen is the same).
- `docker stats` without `--no-stream` follows containers that start and stop (the engine's events) and redraws as
  docker does; the suite checks `--no-stream` only, the stream by hand.
- On purpose, `docker cp` from a container is stricter than docker:
  - It never writes through a symbolic link, whether the archive made it or it was already in the destination. A
    stream with `x -> /Users/me` and then `x/.zshrc` is refused instead of writing `/Users/me/.zshrc`.
  - Each entry is created relative to its parent directory's descriptor, reached without following links.
  - A hard link must name an entry inside the destination.
  - Setuid and setgid bits are not kept. docker 29.10.1 keeps them (checked with its CLI); a directory's sticky bit is
    kept.
- A command that can change or remove something is never sent to the Micropod engine in place of a configured
  endpoint that is not answering (see below). docker has no such fallback at all.

## Compose

`docker compose` and `docker-compose` load a project with compose-go v2.17.0, the Compose specification's reference
loader. It is the same version docker compose v5.8.1 links. Interpolation, `.env` and `env_file`, profiles,
`extends`, `include` from files, the merging of several `-f` files, and the schema all come from there. The
orchestration is Micropod's own, over the Engine API; no code of docker compose's is linked or ported. `compose` is
in `--micropod-serves`, which turns on the `docker` link onto PATH (see "Installing it"). It is built in:
`docker compose` reaches it without a CLI plugin, and so does `docker-compose` (the same binary under that name).

**One project, labelled as docker compose labels it.** Containers carry `com.docker.compose.project`, `.service`,
`.container-number`, `.oneoff`, `.config-hash`, `.depends_on`, `.image`, `.project.config_files`,
`.project.working_dir` and `.version`. Networks and volumes carry `.network` or `.volume`, `.project` and their own
config hash. So:
- each tool lists, stops and removes the other's projects;
- an unchanged project is not recreated by the other tool, because the config hash is computed in docker compose's
  form (`compose config --hash` prints the same);
- the project name resolves as docker compose resolves it: `-p`, then `COMPOSE_PROJECT_NAME`, then the top-level
  `name:`, then the directory name, normalised;
- a command acts only on the addressed project's containers, networks and volumes. `down -v`, `rm` and `kill` change
  things, so under "Which engine a command reaches" they never fall back to another engine.

**Served:**
- `config`, with every flag except `--resolve-image-digests` and `--lock-image-digests`, and `version`;
- `up`, attached or `-d`, with `--wait` and `--wait-timeout`, `--build`, `--no-build`, `--pull`, `--quiet-pull`,
  `--quiet-build`, `--force-recreate`, `--always-recreate-deps`, `--no-recreate`, `-V`, `--remove-orphans`,
  `--no-start`, `--no-deps`, `--scale`, `-t`, `--abort-on-container-exit`, `--abort-on-container-failure`,
  `--exit-code-from` and `--no-log-prefix`; `scale:` and `deploy.replicas` are honoured. Attached, a first Ctrl+C
  stops the project, a second kills it, a third leaves at once;
- `create`, `start` (with `--wait`), `stop`, `restart` (what depends on a service with `restart: true` restarts
  after it, once it meets the condition again; `--no-deps`), `kill`, `pause`, `unpause`;
- `down`, with services, `-v`, `--rmi local|all`, `--remove-orphans` and `-t`, and with only `-p` and no compose
  file (the project's labels then say what it holds);
- `rm`, with its confirmation (or `-f`), `-s` and `-v`;
- `ps`, `ls`, `logs`, `exec`, `images`, `top`, `port`, `events`, `wait` (with `--down-project`), `cp` and `push`;
- `run`, with `--rm`, `-d`, `-T`, `-e`, `-l`, `-u`, `-w`, `-p`, `-v`, `--service-ports`, `--entrypoint`, `--name`,
  `--cap-add`, `--cap-drop`, `--pull`, `-q`, `--quiet-pull`, `--quiet-build`, `--no-recreate`, `--remove-orphans`
  and `--no-deps`;
- `build`, through the engine's BuildKit as `docker build` (see "Building"), with docker compose's image labels, the
  image named `<project>-<service>`, `dockerfile_inline`, build args (and `--build-arg`), targets and file secrets;
- `pull`.

Every command takes the project options (`-f`, several and `COMPOSE_FILE`, `-p`, `--project-directory`,
`--env-file` and `COMPOSE_ENV_FILES`, `--profile` and `COMPOSE_PROFILES`), `--ansi` and `COMPOSE_ANSI`, and
`--progress` and `COMPOSE_PROGRESS`. `COMPOSE_REMOVE_ORPHANS`, `COMPOSE_IGNORE_ORPHANS` and
`COMPOSE_STATUS_STDOUT` work as in docker compose. `extends`, `include` from files,
interpolation with defaults and required variables, YAML anchors and `x-` extensions come from compose-go.
`depends_on` conditions (`service_started`, `service_healthy`, `service_completed_successfully`) are waited for,
each once per `up`, as docker compose's plan waits. File secrets and configs are mounted read-only where docker
compose mounts them. Pulls and builds send registry logins under the rule every pull follows (see "Registry
logins").

**Every flag is accounted for.** Each flag of each compose command is wired (the command does what docker compose
does with it), honoured (what it asks for is what Micropod's compose always does: `--no-color`, `--parallel`), or
refused: given, the command says it is not supported yet and does nothing. A declared flag is never silently
ignored; `TestEveryComposeFlagIsWiredHonouredOrRefused` walks the commands and fails on one that is none of these.
Refused today: `--dry-run`, `--ansi always`, `--progress json`; `up --watch`, `--attach`, `--no-attach`,
`--attach-dependencies`, `--timestamps`, `--menu` and `-y`; `create -y`; `push --ignore-missing`;
`run --env-from-file`; `build --builder`, `--check`, `--memory`, `--print`, `--provenance`, `--push`, `--sbom`,
`--ssh` and `--with-dependencies`; `config --resolve-image-digests` and `--lock-image-digests`.

**Data, as docker compose keeps it.**
- `down -v` removes the project's own volumes only: a declared volume that is not labelled as the project's (made
  by hand, by another tool, or another project's under the same name) is skipped (`Skipped Volume was not created
  by Docker Compose`), and an external one is left alone. A network a container still uses stays.
- A recreated container takes over its predecessor's anonymous volumes (the service's, and those of the image's
  `VOLUME`s) at the same paths; `up -V` makes new ones instead, and the old ones are left, as docker compose leaves
  them.

**Not like docker compose:**
- `compose version` names Micropod: `Micropod Compose version v5.8.1`. `--short` prints `5.8.1`, as docker compose
  does.
- docker compose builds through the buildx plugin (bake); Micropod's builds through BuildKit directly. The images,
  their tags and their labels are the same; the build's progress is BuildKit's (`docker build`'s).
- docker compose checks the conditions it waits for concurrently; Micropod's checks them in turn, every half second.
  What comes out is the same; the order of `Waiting` and `Healthy` lines can differ.
- Not served yet: `watch`, `attach`, `stats`, `scale`, `commit`, `export`, `volumes`, `publish`, `bridge`, and an
  `include` or `extends` from a git repository or an OCI registry. Each says it is not supported yet; a remote
  `include` is refused before anything is fetched.

- Where the engine's container list carries no mounts (Micropod engines released before the engine change that
  lists them), docker compose recreates a container without its anonymous volumes, and their data is lost.
  Micropod's compose reads the old container's mounts from its inspection there (only where the service mounts an
  anonymous volume or its image declares a `VOLUME`), so the data is kept.
- Micropod's compose reads the `COMPOSE_*` variables from the environment; docker compose also takes them from the
  project's `.env`.

**Engine findings.**
- Released Micropod engines answer `"Mounts": []` in the container list (`GET /containers/json`). docker compose
  decides from those mounts whether a container is unchanged, so on such an engine it recreates a container with a
  named volume on every `up`, its own included, and (above) loses anonymous volumes' data on a recreate. The engine
  now lists the mounts; the rest holds until that engine is released.
- The Micropod engine backs an image's `VOLUME` with a volume only for a privileged container. Otherwise the path is
  in the container's layer, and a recreate, by either tool, starts it empty. dockerd makes an anonymous volume there.

**Checks:**
- **Conformance.** It compares Micropod's compose with docker compose v5.8.1, fetched by
  `conformance/fetch-compose-oracle.sh` with its SHA-256 pinned and linked only into each case's own `DOCKER_CONFIG`.
  The cases cover `config`, the lifecycle, logs, exec, pull, run, attached `up`, and every other served command
  (`compose-commands`). Two real-world projects run `up -d --wait`, `ps`, `logs`, `down -v` and more:
  `compose-real-web` (a web service, a database and a cache with healthchecks, `x-` anchors, interpolation with
  defaults and a required variable, long and short ports and volumes, networks with aliases, tmpfs, ulimits,
  `cap_add`, restart policies, a profile, file secrets and configs) and `compose-real-build` (build args, a target, a
  file secret, `dockerfile_inline`, a profile). Every request is compared, bodies included. Steps whose output comes
  in concurrent order compare sorted lines, each with its reason; a config hash that covers a path under the
  case's home is compared when the case is recorded, Micropod's and docker compose's in the same home. docker
  compose's build needs BuildKit's gateway, which the fake engine has not got: `TestComposeBuildsTheRealWorldBuildStack`
  checks what that project's build asks BuildKit for, and the live test compares a build. `compose-volumes` covers
  `down -v` with the project's own, an external, a hand-made and another project's volume, the anonymous volumes a
  recreate takes over (and `-V`), and `--remove-orphans` with a file and without one.
- **Ctrl+C.** `TestComposeUpSecondCtrlCKillsAndThirdLeaves` sends attached `up` three interrupts while a stop is slow:
  the second kills, the third leaves.
- **Live parity.** `TestLiveComposeVolumesParity`, `TestLiveComposeRmiAndOrphansParity` and
  `TestLiveComposeRealWorldHashParity` (opt-in, with the oracle) run each scenario with both tools on a real engine
  and compare what they print and leave: `down -v` with labelled, hand-made and external volumes; data in anonymous
  volumes across a recreate and `-V`; `--rmi local` and `all`; `--remove-orphans` with and without a file; and the
  real-world web project (env files, secrets, configs, profiles) left as it is by the other tool's `up`. For an
  engine on another machine, `MICROPOD_DOCKER_LIVE_DIR` names a directory with the same files at the same path
  there (the project binds them).
- **Live.** `TestLiveCompose` (opt-in) runs a project with a healthcheck, a completing service, a build and a named
  volume on a real engine with both tools, then makes each tool list, update and remove the other's project. It passes
  on a Micropod-only rig.
- **No program runs.** compose-go splits command strings with `mattn/go-shellwords`. That package can run a
  backtick's text through `$SHELL -c`, but only when `ParseBacktick` is set, and nothing linked sets it.
  `TestComposeBackticksNeverRunAnything` loads a file full of backticks with traps standing in for `$SHELL`, `sh`,
  `bash` and `zsh`, and the run-time no-exec test runs compose commands on such a file.

## Which engine a command reaches

First the endpoint is resolved exactly as docker resolves it: `--context`, else `-H`, else `DOCKER_HOST`, else
`DOCKER_CONTEXT`, else the configuration's current context (`docker context use`), else the default. Then Micropod's
rule, which never replaces an engine someone configured:

| The endpoint | What the command does |
| --- | --- |
| nothing chose one (the default) | the machine's socket, `~/.micropod/hvf/run/docker.sock` (`MICROPOD_HVF_ROOT` moves it), silently |
| it answers as a Micropod engine | used, silently |
| `DOCKER_HOST`, `DOCKER_CONTEXT` or the current context names a local unix socket that is missing or refuses connections (a removed runtime, a stale context) | a command that changes nothing (`ps`, `images`, `inspect`, `logs`, `events`, `stats`, `version`, `info`, `system df`, the `ls` and `inspect` of each object): replaced by the machine's socket, with one stderr line, `micropod docker: DOCKER_HOST=… is not answering (no such socket); using the Micropod engine at … instead`. Every other command (`run`, `create`, `start`, `stop`, `rm`, `rmi`, `tag`, `pull`, `cp`, `exec`, every prune, every create and rm of a volume or network, …): docker's failure to connect, exit 1, and one line saying how to address the Micropod engine (`docker context use micropod`, or unset `DOCKER_HOST` or `DOCKER_CONTEXT`). A command that can change or remove something never lands on an engine nobody addressed; on a rig that would be the shared CI engine. `dockercli/internal/cli/access.go` classifies every command, and a command it does not classify counts as one that changes things |
| any other endpoint (every `tcp://`, any unix socket that answers, another runtime), named on the command line (`-H`, `--context`) | used as given, silently, as docker uses it |
| any other endpoint chosen by `DOCKER_HOST`, `DOCKER_CONTEXT` or the current context | used as configured; when stderr is a terminal, one stderr line saying it is not the Micropod engine and how to reach it. On a pipe stderr is docker's, so a script that reads it sees what docker prints |
| an endpoint this command cannot reach: `ssh://`, `npipe://`, a context with TLS material, a `tcp://` host (`-H`, `DOCKER_HOST`, the default context) under `DOCKER_TLS_VERIFY` or `DOCKER_TLS` | an error that names it, and for TLS a second line saying to use a docker CLI that speaks TLS or how to address the Micropod engine; nothing falls back to the local engine |
| a context that does not exist | docker's error (`Failed to initialize: unable to resolve docker endpoint: …`) |
| `MICROPOD_DOCKER_PASSTHROUGH=1` | used as docker resolved it, silently; an endpoint docker reaches over TLS is still refused, never sent plain HTTP (a pull's registry login would travel in the clear) |

An endpoint answers as a Micropod engine when its `/_ping` carries the `Micropod-Engine` header, which every Micropod
engine since 0.15 sends. That holds for the machine's socket, its canonical link `~/.micropod/docker.sock`, a
container's family socket, and any proxy that forwards `/_ping`, such as a Cuttlefish runner's socket. So a runner
whose Docker configuration selects its own socket keeps it, a shell that still points at a removed runtime's socket
reaches the engine, and an engine someone chose on purpose (a build box over `tcp://`, another runtime) is used as
docker uses it. The identity check is the ping that API version negotiation needs anyway (HEAD,
then GET when HEAD fails or answers anything but 200, as docker's client pings), bounded by 3 s, and nothing else: an
engine that is not Micropod's is asked only what docker would ask it, so `docker info`, `inspect` and `volume inspect`
against a test's fixture that answers just `/_ping`, `/info` and those inspects work as with docker
(`conformance/plain_engine_test.go`). Through 0.16 an engine without the header was also asked `GET /version` for its
platform name, which such a fixture answers 404. A ping the endpoint answers with an error status (a socket proxy that
denies `/_ping`) fails nothing, as with docker's client: the command negotiates the version that answer names, else this
client's maximum (1.47; also for an `API-Version` that is not a version), and runs. Only an endpoint that cannot be
reached fails, in docker's words. The check decides only what the command says about the endpoint: Micropod's stored
registry logins are released by Micropod's service, which verifies the socket's listener itself (see "Registry
logins"), so an endpoint the check does not know as Micropod's (a refused ping included) gets none of them and still
runs the command.

A command that asks before it removes (each prune without `-f`) resolves the engine first: one that cannot be reached
fails before the question, and the question names an engine that is not a Micropod engine (`This acts on the engine at
unix://…, which is not a Micropod engine.`) before docker's `Are you sure you want to continue? [y/N]`.

`docker context ls` and `inspect` show the default context's endpoint as the machine's socket, where docker shows
`unix:///var/run/docker.sock`, because that is where this command goes. `inspect` reports a context's TLS material as
docker does; `context create` refuses to copy a context that has some (TLS is not served yet).

## What it says it is

| Where | What | Why |
| --- | --- | --- |
| `docker --version` | `Docker version 27.5.1+micropod.<release>, build <commit>` | A `Docker version (\d+\.\d+\.\d+)` match gets 27.5.1; the build metadata names Micropod |
| `docker version` Client | `Client: Micropod`, `Version: 27.5.1+micropod.<release>` | The same |
| `{{.Client.Version}}` | `27.5.1+micropod.<release>` | semver build metadata, which version comparisons ignore |
| `{{.Client.APIVersion}}` | the negotiated Engine API version, at most 1.47 | The engine speaks 1.44 to 1.47 |
| `docker info` Client | `Client: Micropod`, no plugins | compose and buildx are built in, not plugins |
| `micropod-docker --micropod-serves` (hidden) | the served commands, e.g. `["build",…,"buildx imagetools inspect",…,"compose",…,"run",…,"wait"]` | what this build serves, for `micropod docker cli status` and the default-link switch |

27.5.1 is the newest Docker release whose Engine API level this client speaks: its maximum is API 1.47, which Docker
Engine 27.2 to 27.5 speak ([Docker's API version matrix](https://docs.docker.com/reference/api/engine/#api-version-matrix);
27.5.1 is the last 27.x release). A script that checks for a minimum docker release compares against what the client can
actually speak. The claim rises only when a stage makes the client speak a newer API. Output formats, grammar and exit
codes are compared with docker 29.10.1, the conformance suite's oracle.

When `buildx` is served (stage 2), `docker buildx version` will print `github.com/docker/buildx v<level>+micropod.<release>
micropod`, where `<level>` is the buildx release whose features the served flags match. The docker/* GitHub Actions read
that version to decide which flags to pass. That stage's change will name the exact level here.

## Installing it

```bash
micropod docker cli install            # ~/.micropod/bin and ~/.local/bin, where the name is free or Micropod's
micropod docker cli install --force    # also replaces another program's docker in ~/.local/bin (a file is kept)
micropod docker cli status [--json]    # always exits 0
micropod docker cli uninstall          # removes only Micropod's links, and keeps them off
```

`--on-path` is still accepted; it is the default. It matters only for a build whose `serves` lacks `run`, `build` or
`compose`, which is otherwise linked into `~/.micropod/bin` alone.

| Link | When | Why |
| --- | --- | --- |
| `~/.micropod/bin/docker`, `~/.micropod/bin/docker-compose` | always; something there that is not Micropod's is refused | the directory holds only Micropod's links |
| `~/.local/bin/docker`, `~/.local/bin/docker-compose` (`MICROPOD_DOCKER_LINK_DIR`) | by default; where the name is free or already Micropod's | interactive shells and scripts: `docker` and `docker compose` are Micropod's |

What `~/.local/bin/docker` can be, and what `install` does:

| There | `install` | `install --force` |
| --- | --- | --- |
| nothing | links it | links it |
| Micropod's link | leaves it (`unchanged`); a link to another Micropod.app is repointed | the same |
| a link Micropod made that now points elsewhere, or is gone | puts it back, and says so (see "Trust") | the same |
| another program's link | leaves it, and one note says what it points at and that `--force` replaces it | repoints it; what it pointed at stays where it is |
| another program's file | leaves it, with the same note | keeps it as `docker.pre-micropod.bak` (a hard link: nothing is copied or lost), then replaces it; leaves it when that name is taken |
| a directory | leaves it | leaves it |

A docker anywhere else (Homebrew's `/opt/homebrew/bin/docker`, Docker Desktop's `/usr/local/bin/docker`, OrbStack's,
Rancher Desktop's) is never touched, and does not stop a typed `install`. When a shell with the PATH `install` sees
would still not run Micropod's `docker`, one note says which docker it runs and the one command that changes that: for
Homebrew's, `brew uninstall docker` (the formula it came from); otherwise `export PATH="$HOME/.local/bin:$PATH"` in the
shell profile, which Micropod never edits. A docker that Micropod's links hide from callers whose PATH lists their
directory first is named as `shadowedDocker`. A dangling link (a removed Docker Desktop) is no working docker.

Micropod's `docker` honours the engine a person configured: a context or `DOCKER_HOST` naming Docker Desktop's socket
is used, with one stderr line on a terminal saying it is not the Micropod engine (see "Which engine a command
reaches").

The links point at `Contents/MacOS/micropod-docker` in `/Applications/Micropod.app` or `~/.micropod/current/Micropod.app`
(a headless install), paths that survive every update. When the app moves, the app at launch and `micropod update
replace` repoint the links that are Micropod's. Links are made with `symlink(2)`, so a file that appeared since the check
is never overwritten.

**What links it without anyone asking.** `micropod setup --docker` (the app's first run and `--headless` pass it), the
app at launch and `micropod update replace` link it as `install` does by default, never with `--force`, and only when
no other container engine is installed; a link must never hide another engine's working docker. The app and `update
replace` do so only where docker is wired to the engine (the `micropod` context's record,
`<machine root>/docker-wiring.json`, which `setup --docker` and `micropod docker install` write). None of them links a
build whose `serves` lacks `run`, `build` or `compose`.

| On this Mac | setup, the app, updates (`linkByDefault`) | `micropod docker cli install`, typed |
| --- | --- | --- |
| no other engine, no docker | link `~/.micropod/bin` and `~/.local/bin` | the same |
| a bare docker client: Homebrew's `docker` formula (it resolves into a Homebrew Cellar), a binary dropped in `/usr/local/bin` | link both; a note names the docker a shell still runs first and `brew uninstall docker` or the PATH line | the same |
| another engine installed (below) | link nothing; setup and `cli status` say in one line which engine and that `micropod docker cli install` links it anyway; the app and updates log nothing | link both; `status` names the engine's docker as `shadowedDocker` where it is hidden |
| opted out (`uninstall`) | link nothing; setup says so in one line | link both, and clear the opt-out |
| something not Micropod's at `~/.local/bin/docker` | leave it (one note) | leave it (one note); `--force` replaces it, keeping a file |

Another engine is installed when any of these is on disk (`DockerCommandInstall.engines`, one list, a test per entry;
nothing is run to find out):

| Engine | Where |
| --- | --- |
| Docker Desktop | `/Applications/Docker.app`, `~/Applications/Docker.app`, `~/.docker/bin/docker`, or a working `docker` on PATH (or in `/usr/local/bin`, `/opt/homebrew/bin`, the login PATH) that resolves into a `Docker.app` |
| OrbStack | `/Applications/OrbStack.app`, `~/Applications/OrbStack.app`, `~/.orbstack/bin`, or a `docker` that resolves into an `OrbStack.app` |
| Rancher Desktop | `/Applications/Rancher Desktop.app`, `~/Applications/Rancher Desktop.app`, `~/.rd/bin`, or a `docker` that resolves into a `Rancher Desktop.app` |
| Colima | `/opt/homebrew/bin/colima`, `/usr/local/bin/colima`, `~/.colima` |
| Podman | `/Applications/Podman Desktop.app`, a podman machine (`~/.config/containers/podman/machine`, `~/.local/share/containers/podman/machine`) |

An engine installed after Micropod linked `docker` does not remove the link: `status` names the hidden docker, and
`micropod docker cli uninstall` gives `docker` back to it.

**Opting out.** `micropod docker cli uninstall` removes Micropod's links and records `removedAt` in
`~/.micropod/docker-command.json`. From then on setup, the app and updates link nothing (setup says so in one note),
and `status` reports `optedOut: true`, until `micropod docker cli install` is run again. A link removed by hand is not
an opt-out: the next `install` or update treats it as changed and puts it back.

`micropod setup --docker`, `micropod docker install` (the `micropod` context) and `micropod machine builder` use the
binary by its path in the bundle when no other docker command is found. `MICROPOD_DOCKER_CLI` still names the docker
command they use.

`status --json` prints one object with at least these fields:

| Field | Meaning |
| --- | --- |
| `installed` | `~/.micropod/bin/docker` is Micropod's and its binary runs |
| `path` | the `docker` this PATH reaches when it is Micropod's, else `~/.micropod/bin/docker` |
| `version` | `docker --version`'s version |
| `serves` | the docker commands this build serves, e.g. `["build",…,"buildx imagetools inspect",…,"compose",…,"run",…]`: each served top-level command, and a group's subcommand served after the group was listed; every other docker command fails with "not supported yet" |
| `winsOnPath` | the first `docker` on PATH is Micropod's |
| `otherDocker` | the `docker` that comes before Micropod's on PATH, or the only one when Micropod's is not on PATH (null when none) |
| `shadowedDocker` | a working docker that Micropod's links hide from a caller whose PATH lists their directory first (null when none) |
| `engine`, `endpoint` | the machine's socket, as a path and as `unix://…` |
| `modified` | a link Micropod made now points anywhere but a Micropod.app bundle's command with a valid signature, or is gone, or the binary's code signature no longer validates (or is not by the app's team) |
| `optedOut` | `micropod docker cli uninstall` removed the links on purpose and nobody ran `install` since: setup, the app and updates leave them off |
| `defaultOnPath` | the default is in force: setup, the app and updates link `docker` onto PATH here (the binary serves `run`, `build` and `compose`, nobody opted out, no other engine is installed) |
| `otherEngine` | the other engine that keeps the default off, `{"name": "Docker Desktop", "path": "/Applications/Docker.app"}` (null when none) |

`path`, `version`, `otherDocker`, `shadowedDocker` and `otherEngine` are null, not absent, when there is none.
`signature` is the binary's code signature: `valid`, `invalid`, `wrong team` (Developer ID, not the app's team) or
`missing`.

The signature is checked before anything runs the binary. One that is not `valid` is never run: `status` reports
`serves: []`, `version: null` and `modified: true`, says why in `signature`, and `install` refuses to link it. The binary
can come from a user-writable place (`~/.micropod/current/Micropod.app`, beside the CLI) that a job running as the rig's
user could replace. Only `MICROPOD_DOCKER_BINARY` (development and tests) is run unchecked. A caller trusts `serves` only
when `signature` is `valid` and `modified` is `false`. A Micropod older than this
answers `micropod docker cli …` with `usage: docker install|uninstall|status …` and exit 2.

`micropod update status` and `micropod machine status` show the command's version and state on one line
(`dockerCommand` in `--json`).

### CI runners started by launchd

A launchd job does not read your shell's PATH. Cuttlefish never uses Micropod's docker as its own Docker CLI. A runner
whose PATH lists `$HOME/.micropod/bin` or `$HOME/.local/bin` reaches it once it is linked (on a rig set up with
`micropod setup --headless` and no other engine, at setup or the next `micropod update replace`); `status --json`'s
`serves` says what it
can do. A runner's own Docker configuration (a context on its socket) keeps working, since its socket answers as
Micropod.

### Trust

A CI job on a rig runs as the rig's user, and so do agent shells. It can replace these links, the user's files, or a
headless bundle under `~/.micropod`. Nothing runs a `micropod-docker` whose code signature does not validate (above).
`micropod docker cli status` reports a changed link or binary as `modified`, and `install` puts the links back.

Separate macOS user accounts are the only real boundary for registry logins. A process running as the same user can,
with effort, obtain them. The registry socket's checks prevent the trivial read:
- A secret is read out only to code signed by Micropod's team, with the hardened runtime, as its docker command, CLI or
  app.
- It is read out only for an engine connection whose listener is this machine's own signed VMM.
- The signed `micropod-docker` sends it on that verified connection alone.

Short of that, such a process can still use the logins by running `micropod-docker` against the machine's socket, as
with docker. It can take a password typed at `docker login` by standing in for Micropod's sockets, as a fake `docker`
on PATH could. With moderate effort it can obtain a login by running its own guest under the genuine VMM. See
"Registry logins".

## Registry logins

Against this Mac's Micropod engine, `docker login` checks a login with the registry through the engine (`POST /auth`,
as docker does) and keeps it in Micropod's own store. That store is the login keychain, written by Micropod's API (the
signed `MicropodAPI`, which owns the keychain items) and reached on its registry socket `~/.micropod/registry.sock`.
The socket is a fixed path: `micropod-docker` reads no variable that moves it, and only development builds of the API
honour `MICROPOD_REGISTRY_SOCK`. `micropod-docker` itself stays a static Go program with no cgo and links no keychain
code. For Micropod's engine it never writes a login to `~/.docker/config.json`, and it never runs a
`docker-credential-*` helper for any engine.

Against another engine (Docker Desktop, OrbStack, Colima, Rancher Desktop, a Cuttlefish runner socket, or a remote
`tcp://` daemon), Micropod's keychain store is never read or written: `docker login` authenticates via that engine's
`POST /auth` and saves the login in docker's `config.json` (mode `0600`, atomic write, keeping `credsStore`,
`currentContext` and every other key untouched, and printing docker's unencrypted-storage warning for passwords), and
`docker logout` removes it there. This works even when Micropod's API and HVF machine are not running.

**What the checks give, and what they do not.** Separate macOS user accounts are the only real boundary. A process running
as the same user can, with effort, obtain stored logins. What the checks prevent is the trivial read: one `curl` to a
socket, or a fake listener that waits for `micropod-docker` to send it a login. Every check is by code signature:
Micropod's Developer ID team, `WFTX6CN23F`, and the hardened runtime, so that a team-signed build that can be debugged is
no deputy.

- **Who asks.** The registry socket reads its peer's audit token (`LOCAL_PEERTOKEN`) and serves a secret, stores a login
  or removes one only for the docker command (`com.skunkworq.micropod.docker`), the CLI (`.cli`) or the app
  (`com.skunkworq.micropod`). Any other program may list the logins (server and username) and gets 403 for the rest,
  before the keychain is asked. The owner's API socket (`~/.micropod/api.sock`) lists and serves nothing more: it cannot
  tell which program asks.
- **Where it goes.** `micropod-docker` opens its connection to the engine first and passes that connected descriptor to
  the registry socket with the request (`SCM_RIGHTS`). The service reads the listener's audit token from it and reads the
  secret out only when the listener is Micropod's signed engine: the VMM that serves the machine's Docker socket
  (`com.skunkworq.micropod.vmm`). The listener must also be this machine's own VMM, the one Micropod's supervisor
  started and recorded (its pid and start time in `~/.micropod/hvf/run/state.json`); without a record the service
  refuses. The request with the login then goes on that same connection, and on no other. `login` asks the service to
  verify a connection the same way before it sends a password on it (`POST /auth`).

The path in Micropod's layout (the machine's socket, or one under its run directory, owned by the user) is only a cheap
first filter, and decides nothing.

Anything that is not Micropod's signed engine gets none of Micropod's stored logins:
- a `tcp://` engine or another runtime's socket;
- a socket bound under `~/.micropod/hvf/run` by anything else;
- a fake engine that answers `Micropod-Engine: 1`;
- a Cuttlefish runner's per-job socket, which Cuttlefish's agent serves.

On such an engine, `pull`, `push`, `build`, `compose` and `search` send what the user gave docker (`DOCKER_AUTH_CONFIG`,
`config.json`'s `auths`), and when no `config.json` login is present for that registry one stderr line says a stored
Micropod login was held back and why. `login` against an external engine (such as Docker Desktop or a Cuttlefish runner
socket) authenticates through that engine and keeps the login in `config.json` (never in Micropod's keychain); an
impostor socket bound under `~/.micropod/hvf/run` (or behind the machine socket) still fails closed and is refused.

Keychain queries never prompt (`kSecUseAuthenticationUIFail`): a query that would need a prompt, for example on a
headless rig, is the 503 that says to unlock the keychain. Development builds have one bypass of both checks for tests
(`MICROPOD_REGISTRY_TRUST_UNSIGNED_PEERS=1`), compiled into debug builds only and never into a release.

**What remains, stated plainly:**
- **Running the VMM.** The listener check binds the VMM binary and its recorded process, not the guest behind it. A
  process running as the user can start the genuine signed `micropod-vmm` with its own kernel, initrd and disk, write
  its pid into the user's own `state.json` (a file of the user's), serve a socket under `hvf/run`, and so receive a
  login in its own guest. This takes moderate effort, and it is the same class of exposure as
  `docker-credential-osxkeychain` has.
- **Using the logins.** A process that can run code as the user and reach the machine's socket can pull and push private
  images through Micropod's engine with the stored logins, by running the signed `micropod-docker`, as with docker and its
  credential helpers. It cannot read a secret.
- **Phishing a password.** Without cgo, `micropod-docker` cannot check the registry socket's code identity. Before it
  stores a password it checks what it can: a socket of this user's, mode 0600, served by the same process that serves
  `~/.micropod/api.sock`. A process already running as the user could still stand in for both sockets and take a
  password typed at `docker login`, the same as putting a fake `docker` on PATH.
- **Changing logins.** Such a process can also overwrite or remove stored logins by running the genuine CLI.

| What | Where from, in order |
| --- | --- |
| the login `pull`, `run`, `create`, `push`, `search` and `buildx imagetools inspect` send (`X-Registry-Auth`) | `DOCKER_AUTH_CONFIG` (docker's variable, which docker reads first too), Micropod's store, then `config.json`'s plaintext `auths` (read, never written); none (`{}`) otherwise, as docker sends |
| a login `docker login SERVER` tries before asking (no `-u`/`-p`) | Micropod's store, then a plaintext `config.json` entry; one that works is kept in Micropod's store |
| a login docker keeps in a helper (`credsStore`, `credHelpers`) | not read: when the registry refuses a request, one more stderr line names the helper and says `docker login SERVER` gives Micropod a login |
| an engine that is not Micropod's signed engine (see above) | `DOCKER_AUTH_CONFIG` and `config.json`'s plaintext `auths` only; Micropod's store is held back, with one stderr line |

Messages, prompts, exit codes and the requests sent are docker 29.10.1's, checked by the conformance suite. There are
three deliberate differences:

- docker warns that it stored a password unencrypted in `config.json`; Micropod's command has nothing to warn about.
- Docker Hub logs in with a username and a password or personal access token. There is no web (device code) login:
  that flow is Docker's own service.
- `docker logout docker.io` removes Micropod's Docker Hub login. docker 29.10.1 leaves its own entry
  (`https://index.docker.io/v1/`) in place.

A login for Micropod's own engine stays in Micropod's keychain: `login` and `logout` against Micropod's engine never
edit `config.json`, and when `config.json` still holds a plaintext login for the server, `logout` says so. Against
another engine (such as Docker Desktop), `login` writes and `logout` removes that registry's entry in `config.json`
without touching Micropod's keychain.

The routes, on `~/.micropod/registry.sock`, are listed below. On `~/.micropod/api.sock` only the list is served. Loopback
TCP gets 403 and never reaches the keychain.

| Route | What it does |
| --- | --- |
| `GET /v1/registry/credentials` | lists the logins: server and username, no secret |
| `GET /v1/registry/credentials/{host}` | returns one login, with its secret: Micropod's signed code only, with the engine connection it is for |
| `POST /v1/registry/credentials/engine` | checks a passed engine connection: 200 when its listener is Micropod's signed engine |
| `PUT /v1/registry/credentials/{host}` | stores `{username, password}` or `{username?, identityToken}`: Micropod's signed code only |
| `DELETE /v1/registry/credentials/{host}` | removes the login: Micropod's signed code only |

The keys:

- Registry hosts are lowercased, with any port, path or scheme handled.
- Docker Hub's names are all `docker.io`.
- An identity token the registry answers a login with is kept in place of the password.
- A locked login keychain, as in a session nobody logged in to, is a 503 that says to unlock it. The command then
  fails with `error saving credentials: …`, and nothing falls back to plaintext.

Registries that log in with a token on stdin work as with docker:

```sh
echo "$GITHUB_TOKEN" | docker login ghcr.io -u USER --password-stdin
aws ecr get-login-password | docker login -u AWS --password-stdin 123456789012.dkr.ecr.us-east-1.amazonaws.com
gcloud auth print-access-token | docker login -u oauth2accesstoken --password-stdin us-docker.pkg.dev
docker login -u _json_key --password-stdin us-docker.pkg.dev < key.json
```

`push` sends the image through the engine (`-a` every tag, `-q` only the reference). `--platform` is passed to the engine,
and a Micropod engine refuses it in its own words (`platform-specific image push is unavailable`).

`search` asks the engine, as docker does. A Micropod engine does not search registries; it answers 501. The command then
asks the registry's search API itself, as dockerd would (Docker Hub's `https://index.docker.io/v1/search`), with
dockerd's filters (`is-official`, `stars`, the deprecated `is-automated`), limit (1 to 100, 25 by default) and errors.
It sends no stored login there, since those go only to Micropod's engine; only the user's own login (`DOCKER_AUTH_CONFIG`,
`config.json`) is sent. That request is HTTPS only, redirects included, and a login never follows a redirect to another
host, a subdomain included.

## Registry reads

`docker buildx imagetools inspect NAME` prints an image as its registry holds it. `--raw` prints the manifest or index
byte for byte as the registry served it, without a trailing newline, so its digest is the image's. The default output
and `--format` are buildx v0.39.1's. `dockercli/internal/cli/imagetools_test.go` compares them with what that buildx
printed for the same registry content (`dockercli/testdata/imagetools`): an OCI index of two platforms and their
provenance attestations (`Platform: unknown/unknown` with their annotations), a single-platform Docker schema 2
manifest, a Docker manifest list, an index its registry names `application/json`, digest references, and a missing
tag. A name is parsed as every other command parses one (`alpine` is `docker.io/library/alpine:latest`).

**How it reads.** buildx reads the registry itself, with the logins in docker's configuration. Micropod's stored
logins go only to Micropod's engine (see "Registry logins"), so this command asks the engine to read, with the same
`X-Registry-Auth` a pull sends: `DOCKER_AUTH_CONFIG`'s login, else Micropod's stored login on a verified connection to
this Mac's engine, else `config.json`'s plaintext login. The engine reads with the resolver, hosts directory
(`/etc/containerd/certs.d`) and TLS rules its pulls use: HTTPS, except a registry configured there as plain HTTP or
skip-verify, and `localhost` on a port other than 443 as containerd allows. The engine's routes are Micropod's own,
because Docker's `GET /distribution/{name}/json` returns a descriptor and platforms but not the manifest's bytes:

| Route | What it answers |
| --- | --- |
| `GET /micropod/registry/manifest?ref=REF` | the manifest or index `REF` names (tag or digest), its bytes as served; `Content-Type` is the media type the registry named, `Docker-Content-Digest` its digest |
| `GET /micropod/registry/blob?ref=REPO@DIGEST&size=N` | a blob of the repository (an image config, an attestation's statement) by digest |

Both only read. Each answer is checked against its digest and is at most 4 MiB, Docker's limit for a manifest. A
container's family socket serves them as it serves a pull, with the request's own login. They are no stronger than a
pull: the engine follows no redirect from HTTPS to plain HTTP or to a loopback, link-local or unspecified address, reads
no answer beyond 4 MiB, and answers only a manifest or index on the manifest route (502 otherwise). It serves at most 8
reads at once, 2 per socket owner (429 or 503 past that, after 5 s), and cuts off an answer its client does not read
within 30 s. A refusal is the registry's own words, as buildx prints them (`ERROR: registry.example/team/app:1: not
found`), with the login hint when it may be for want of a login. If URL sources in builds (`ADD <url>`) are ever
restricted for job sockets, these routes must be restricted the same way.

A command reads each manifest and blob of an image once, however many index entries name it, and at most 1,000 of
them, through at most 8 levels of nested indexes; past either it says so and prints nothing. An attestation larger
than 4 MiB makes `.Provenance` or `.SBOM` fail with that bound named, never print empty.

**What `--format` reads.** `.Name` is the name as given. `.Manifest` is a single manifest's descriptor, or an index's
descriptor with its `manifests` and `annotations`. `.Image` is the image's config, or a map of configs by platform for
an image of more than one platform. `.Provenance` and `.SBOM` are the SLSA and SPDX predicates of its attestations,
each read only up to 4 MiB. `json` indents by two spaces, as buildx's does. `{{json .}}`, `{{json .Manifest}}`,
`{{json .Image}}`, `{{.Manifest.Digest}}` and `{{.Manifest}}` (the default output) print as buildx prints them. A
template reads the images, configs and attestations only when it asks for `.Image`, `.SBOM` or `.Provenance`, so
`{{.Manifest.Digest}}` costs one read. buildx reads them all first.

**Not like buildx:**
- An index entry's annotations are sorted; buildx prints them in a map's order.
- A template error names the input `imagetools.tplInput` even for an image of more than one platform, where buildx says
  `tplInputs`.
- An OCI layout (`oci-layout://`) is not served yet.
- An engine that does not serve the reads (an engine from before them, or another runtime) is named, with
  what to do: update Micropod, or address the Micropod engine.
- `imagetools create` is not served yet. Pushing a manifest list made of other images would need a new engine route
  that writes to registries. `docker buildx build --platform linux/amd64,linux/arm64 --push -t NAME .` builds and
  pushes a multi-platform index in one step.
- `docker manifest inspect` is not served yet. Its output is not the registry's bytes: for a list, docker rebuilds a
  Docker manifest list from each entry it fetches, and `-v` prints docker's own types. `docker buildx imagetools
  inspect --raw` prints the manifest itself.

## Building

**Building links BuildKit's client library.** `docker build`, `image build`, `builder build` and `buildx build` run
on the engine's BuildKit, as buildx's docker driver runs them:
- BuildKit's control API goes over the Docker socket's `/grpc` upgrade, and the build's session (the context, secrets,
  SSH, registry logins) over `/session`.
- The engine's builder speaks only BuildKit's protocol. So `micropod-docker` links BuildKit's client library,
  `github.com/moby/buildkit` v0.26.3 (Apache-2.0), with the modules it requires: gRPC, OpenTelemetry, containerd's API
  types, `tonistiigi/fsutil`, and the others NOTICE lists.
- Only `dockercli/internal/build` imports it, behind one small interface (`Builder`: `Solve`, `Info`). The commands use
  that interface's types, and replacing BuildKit means replacing that package alone.
- **Cost:** the program grows from 14.6 MB to 31.8 MB (darwin/arm64, `-trimpath`).
- **Alternative:** the engine's classic `POST /build`, which the engine also serves through BuildKit. It takes a tar of
  the context and streams text, but it has no session, so no `--secret`, `--ssh`, cache export, `-o`
  local/tar/oci or attestations, and its progress is not buildx's. The other alternative is a BuildKit client written
  for Micropod, which would be a large protocol re-implementation.
- `dockercli/nodocker_test.go` allows `moby/buildkit` and, by name with the reason, the three moby modules it requires:
  `moby/locker` (containerd's registry resolver), `moby/patternmatcher` (`.dockerignore`) and `moby/sys/signal`
  (BuildKit's gateway client). It fails on any other `github.com/docker/*` or `github.com/moby/*` module, and on any
  package outside `internal/build` that imports BuildKit.

**What is buildx's.** The request is the one buildx sends. Against a Micropod engine (BuildKit v0.34.1, containerd's
snapshotter) the plain progress matches buildx v0.39.1's (checked by hand on a quiet Micropod-only rig, timings and
digests aside), including:
- the `#0 building with "default" instance using docker driver` header and the `[auth] sharing credentials for …` step;
- the moby exporter with `prefer-image-digest`, and a minimal provenance attestation by default
  (`BUILDX_NO_DEFAULT_ATTESTATIONS` turns it off, as for buildx);
- the image ID that `-q` and `--iidfile` print: the image's digest, which `docker images` does not show, as with buildx
  on an engine using containerd's image store.

Served: `-t`, `-f` (`-f -` too), a context directory with `.dockerignore` (or `<Dockerfile>.dockerignore`), a URL or git
context, a context or Dockerfile on stdin, `--build-arg`, `--label`, `--target`, `--platform`, `--no-cache`,
`--no-cache-filter`, `--pull`, `-q`, `--iidfile`, `--metadata-file`, `--progress`, `--load`, `--push`, `-o`
(`local`, `tar`, `oci`, `docker`, `image`, `registry`), `--cache-from`, `--cache-to`, `--secret`, `--ssh`, `--network`,
`--add-host`, `--shm-size`, `--ulimit`, `--build-context`, `--allow`, `--attest`, `--sbom`, `--provenance`,
`--annotation`.

Registry logins reach the build only as other requests do: Micropod's stored login only when the session's own
connection is verified to be Micropod's signed engine (see "Registry logins").

**What a build sends.** BuildKit asks the session for files, and it asks for what the frontend asks for. A Dockerfile
can name its own frontend (`# syntax=`), and that frontend can ask for anything in a directory the client offers.
buildx offers its directories whole, so with `-f ~/Dockerfile` a frontend can read the whole home directory, and it can
read files that `.dockerignore` excludes. `micropod-docker` offers no more than BuildKit's Dockerfile frontend reads:
- the `dockerfile` local holds only the Dockerfile, `<Dockerfile>.dockerignore`, and `dockerfile` when the name is
  `Dockerfile`. A symlink among them is followed inside that directory. The frontend reads `.dockerignore` from the
  context, never from the Dockerfile's directory (BuildKit v0.26.3, `frontend/dockerui`);
- the context, and each `--build-context` directory, are sent without what their ignore file excludes. The frontend
  applies the same patterns, so the build is unchanged and an excluded file never leaves the Mac.

`dockercli/internal/build/mounts_test.go` asks for other files and paths the way a frontend would, and gets nothing.

**Not like buildx:**
- `--call` and `--check` are not served yet.
- `buildx bake`, `du`, `history` and `imagetools create` are not served yet; `imagetools inspect` is (see "Registry reads").
- `buildx create`, `rm` and `stop` are refused: Micropod engines build with their own BuildKit, so there is no other
  builder.
- `buildx version` names Micropod's command and its BuildKit client, never Docker's buildx.
- `buildx ls` lists every platform where buildx groups variants (`linux/amd64 (+2)`).
- `buildx inspect` has no `Last Activity`, because buildx keeps that in its own local state.
- Docker Desktop's "View build details" link is never printed.
- The `[auth]` step can appear in a different place in the order.

**Engine finding.** Rebuilding the same image (with an attestation, so a new index) leaves an older tag targeting the
older index. That tag cannot be removed while any container exists on the engine (`cannot verify this image's identity
and retention while the worker holds containers`) until it is rebuilt or the engine has no containers.

## No Docker dependency

The owner's condition, checked by `dockercli/nodocker_test.go` on every change and by
`scripts/test_no_docker_dependency.py` in the lint job:

- the shipped binary links no package of Docker's client, engine, Compose or Buildx (`github.com/docker/cli`,
  `github.com/docker/docker`, `github.com/docker/compose`, `github.com/docker/buildx`,
  `github.com/docker/docker-credential-helpers`, `github.com/moby/moby`);
- it starts no program: no `docker-credential-*` helper is ever run, whatever `config.json` names (see "Registry
  logins"). Five linked packages import `os/exec`, and `nodocker_test.go` names each with why the program never
  reaches it:
  - containerd's layer decompression (`unpigz`), since BuildKit's client decompresses no layer;
  - in-toto's command runner, since only in-toto's types are used;
  - OpenTelemetry's host-ID detector (`ioreg`), since nothing calls it;
  - BuildKit's git wrapper, since only its URL parser is used;
  - go-shellwords' backtick evaluation (`$SHELL -c`), since compose-go never turns it on (see "Compose").

  A new one fails that test;
- neither the binary nor `micropod docker cli` names a download location of Docker's, and neither downloads anything.

The no-program claim is also checked at run time on the shipped program, by
`TestNothingStartsAndNothingIsReachedButTheEngine` (`dockercli/conformance/noexec_test.go`, in the docker-cli CI job):
- **Traps.** A trap named `git`, `unpigz`, `pigz`, `ioreg`, `ssh`, `docker`, `docker-buildx`,
  `docker-credential-osxkeychain` and `docker-credential-desktop` goes first on `PATH`, and `docker-buildx` also goes in
  docker's two plugin directories. Each trap leaves a marker when started.
- **Temptations.** `config.json` names a credential store and a credential helper. OpenTelemetry's exporter variables
  and every proxy variable point at a local listener.
- **Commands.** It runs `build` in its forms: a context with a `.git` directory, a git URL context, `--secret`,
  `--ssh default`, `-o type=local`, `-o type=tar` and `--push`. It also runs `login`, `pull`, `push`, `save`, `load`,
  `import` (gzip), `export`, `commit`, `history`, `run`, `cp` both ways, `system prune -f`, `buildx ls` and
  `buildx inspect`. Every command runs against the fake engine and a fake BuildKit, once through this Mac's machine socket
  and once through `DOCKER_HOST`. The fake BuildKit asks each build's session for its files, secrets, SSH agent,
  logins and outputs, as BuildKit would.
- **Checks.** No marker may exist, and the listener must receive no connection.

The program links these modules, listed with their licences in `dockercli/NOTICE`, which ships as
`Contents/Resources/micropod-docker-NOTICE.txt`:

| Module | Licence | Why |
| --- | --- | --- |
| `github.com/spf13/cobra`, `github.com/spf13/pflag` | Apache-2.0, BSD-3-Clause | docker's flag grammar |
| `github.com/docker/go-units` | Apache-2.0 | sizes and durations as docker prints them |
| `github.com/distribution/reference`, `github.com/opencontainers/go-digest` | Apache-2.0 | image references as docker parses and prints them |
| `golang.org/x/term`, `golang.org/x/sys` | BSD-3-Clause | terminal size, raw mode for `-it` |
| `github.com/compose-spec/compose-go/v2` and what it requires (`docker/go-connections`, allowed by name for its ports parsing; `go-viper/mapstructure/v2`, `mattn/go-shellwords`, whose backtick evaluation stays off; `santhosh-tekuri/jsonschema/v6`, `xhit/go-str2duration/v2`, `go.yaml.in/yaml/v4`) | Apache-2.0, MIT, BSD-3-Clause | loading Compose files (see "Compose") |
| `github.com/moby/buildkit` and what it requires (gRPC, OpenTelemetry, containerd's API types, `tonistiigi/fsutil`, `moby/locker`, `moby/patternmatcher`, `moby/sys/signal`, …: 63 modules in all, each in NOTICE) | Apache-2.0, BSD, MIT | building: the engine's builder speaks only BuildKit's protocol (see "Building") |

`docker cp`'s tar handling, docker's `--format` functions, the attach stream demultiplexer and the pull progress display
are Micropod's own code.

## Conformance

`dockercli/conformance` runs every served command with the same arguments against the same recorded engine, or none, and
compares Micropod's output with the upstream docker CLI's on stdout, stderr and exit code. Each case keeps both outputs
in `dockercli/conformance/testdata/<case>.json`. Every `go test` checks Micropod's against them, and checks that the two
agree as far as the step's mode says (`exact`, `server`: from the Server section on, `stderr`, `code`, `divergent`).
Every step that may differ says why.

The upstream CLI is a test oracle in development and CI only. It is fetched into a scratch directory, checked against its
pinned SHA-256, and never shipped, installed on a rig or put on a PATH:

```bash
cd dockercli
bash conformance/fetch-oracle.sh "$scratch"
MICROPOD_DOCKER_ORACLE="$scratch/docker" go test ./conformance -update   # record
MICROPOD_DOCKER_ORACLE="$scratch/docker" go test ./conformance           # check the oracle still prints the same
```

The recorded engines are `dockercli/testdata/cassettes/*.json`: the Micropod engine's `/_ping`, `/version` and `/info`
(recorded read-only, IDs zeroed), the same engine from before the identity header, a synthetic engine that is not
Micropod, and a plain Docker Engine API fixture that answers only `/_ping`, `/info` and one container's and one volume's
inspect. Tests replay them from a fake engine on a unix socket; none reaches a running engine. A request a cassette has
no answer for (answered 501), or a JSON body other than the recorded one, fails the test that sent it
(`cassette.Server.Problems`). Whatever the engine, a step running `info`, `inspect`, `volume inspect`, `ps` or `images`
fails if Micropod's command asks `GET /version` (`strayRequests`): docker 29.10.1 does not ask it for those (the
plain-engine case records the first three; `ps` and `images` were checked by hand against the same fixture), and the
recorded requests leave `/version` out for both clients, so a probe would not show otherwise. Other commands may ask
it: buildx's docker driver asks the server's version for `build`, `buildx ls` and `buildx inspect`.

Stage 1's cases (`conformance/stage1_test.go`) run against `conformance/fakeengine`: a small, deterministic Engine API
1.47 in memory, answering in the Micropod engine's shapes (checked against a real one; one case answers as dockerd
does, for an engine a user points the command at) (containers that run a tiny interpreter: `echo`, `exit N`, `cat`, `sleep`; images, volumes, networks,
events, archives, hijacked attach and exec streams), started fresh for each client so both see the same world. Besides
stdout, stderr and the exit code, every step records the requests each client sent (method, path, query and JSON body,
empty members dropped, docker's map-ordered `Env` and `Binds` sorted) and they must be the same: a `docker run` that
prints the same but creates a different container fails. Micropod's command reads a pinned clock (`cli.Now`) and the
fake world was made in 2019, so "7 years ago" holds for both. A step whose docker output comes from a Go map's order
compares sorted lines (`sortLines`). `cassette-record` (`go run ./conformance/cassette-record <engine socket> <out.json>`)
records a real engine's exchanges, hijacked streams included, for a case that needs one.

`TestTerminal` runs commands on a pseudo-terminal (24×100) for both clients: pull progress, the `images` tree (with
docker's legend and colours, compared byte for byte), `run -t`, detach keys typed once the terminal is raw (`run -it`,
`exec -it`), `cp`'s summary, `ps` and `stats`. It compares the final screen (a small terminal emulator replays the
output), the exit code and the requests. `TestNoEscapesOnAPipe` checks that nothing prints a terminal escape on a
pipe. The pseudo-terminal is `github.com/creack/pty` (MIT), used by the tests only.

The registry cases (`conformance/registry_test.go`) add the registry side:
- **The fake.** It serves one private registry (`registry.example`, whose login is `ok-user`/`ok-pass`, or
  `token-user`/`token-pass`, answered with an identity token), `push` with dockerd's progress messages, Docker Hub's
  search in dockerd's answer, and `POST /auth`.
- **What is compared.** Each request's `X-Registry-Auth` is decoded and compared with the rest.
- **Where the logins live.** docker keeps its logins in the case's `config.json`, and Micropod's command keeps them in a
  fake of Micropod's API (`fakeengine.Credentials`, through `credentials.TestSockets`), and both reach the fake as this Mac's own engine (the machine's socket, a link to it), which the fake service trusts as
the real one trusts Micropod's signed VMM.
- **What they cover.**
  - Every login path: flags, a refused login, the stored login tried first, `-p`, identity tokens, Docker Hub,
    `DOCKER_AUTH_CONFIG` and its warning, and no terminal.
  - `push`: tags, `-a`, `-q`, `--platform`, digests, a missing image, and a refused push.
  - The login sent by a later pull and push.
  - `logout`.
  - `search`: formats, filters, limits and errors.

All 734 recorded steps agree with docker as their modes say: 696 exact, 16 stdout, 2 stderr, 4 server, 7 exit code
only, and 9 divergent, each with its reason.

`micropod-engine-reads` replays a cassette recorded from a real Micropod engine
(`testdata/cassettes/micropod-engine-with-ping-header.json`; its `edited` field says what was changed by hand since):
`ps`, `inspect` (raw and templates), `logs`, `images`, `image inspect`, `volume`, `network`, `top`, `port`, `diff` and
`version` over labelled objects, recorded with the upstream CLI through `cassette-record` and sanitized with
`cassette-record sanitize` (times moved to 2019, the home directory renamed); both clients replay it.
`TestRecordCassette` drives such a recording.

`TestLive` is the opt-in live suite: `MICROPOD_DOCKER_LIVE=1 go test ./conformance -run TestLive` runs the container
lifecycle (58 steps: run with exit codes, stdin, `-t`, env, workdir, volumes and networks; exec; inspect; ps; top; port;
cp both ways; pause; rename; restart; stats; logs; diff; kill and wait; create and `start -a`; attach; flags the
engine's policy decides; images; system df; events) against `DOCKER_HOST` or the machine's socket, with `busybox:1.36.1` already on the engine (`--pull never`), one container at a time, labelled
`io.micropod.conformance=1` and removed at the end; with `MICROPOD_DOCKER_ORACLE` set it runs docker's steps too and
compares them. No CI lane runs it, because the only engines are production CI rigs: run it by hand on a quiet engine.

## Working on it

```bash
cd dockercli
go vet ./... && go test ./...
go build -o /tmp/micropod-docker .
go run ./conformance/cassette-serve testdata/cassettes/micropod-engine.json   # a fake engine for manual runs
go test . -run TestNotice -update-notice                                     # after a dependency change
```

CI's `docker-cli` job runs gofmt, vet and the tests on a Mac. `scripts/package_app.sh` builds the binary into the app with
the release's version stamped (`-X …/buildinfo.MicropodVersion`), and `scripts/make_dmg.sh` signs it with the app's
Developer ID (`com.skunkworq.micropod.docker`).
