# Micropod's docker command

Micropod ships its own `docker` command, `micropod-docker`. It speaks the docker command line (its grammar, output
formats and exit codes) and drives the Micropod engine through the engine's Docker Engine API. It is Micropod's program,
built from `dockercli/` in this repository and signed inside Micropod.app. It is not Docker's CLI, contains none of it,
and needs nothing from Docker Inc. at run time: a Mac with Micropod and no Docker Desktop, no docker CLI, no buildx or
compose plugin and no `docker-credential-desktop` is fully served.

`micropod docker cli install` links it as `docker` and `docker-compose`. Every update of the app updates it, because the
links point into the bundle. Nothing installs it by itself while it serves only `version`, `info` and `context`: a
`docker` on PATH would let tools that check `command -v docker`, `docker version` or `docker info` (test suites that skip
without Docker, kind, devcontainers, Testcontainers' compose module, anything calling `docker-compose`) go on and then
fail at `run`, `build` or `compose`. When a later stage serves those, `micropod setup --docker` may link it again.

## What it serves

It is being built in stages. Anything it does not serve yet fails loudly, with docker's exit code for a refused command
(125 for `run`, 1 otherwise) and a message that names the command. It never quietly does something else.

| Stage | Commands | State |
| --- | --- | --- |
| 0 | `version`, `info`, `context ls\|show\|inspect\|use\|create\|rm`, `--version`, `--help`, the global flags | served |
| 1 | containers (`run`, `create`, `start`, `stop`, `rm`, `exec`, `logs`, `ps`, `inspect`, `cp`, `attach`, `wait`, `port`, …), images (`pull`, `push`, `tag`, `images`, `rmi`, `save`, `load`, `history`), networks, volumes, `events`, `system df\|prune`, `login`/`logout` with Micropod's Keychain store, `build` | not yet |
| 2 | `buildx` (build with every option, builders, `imagetools`), `compose` (the core of the spec), `docker-compose` | not yet |
| 3 | `buildx bake`, `compose watch`, `manifest`, `export`/`import`/`diff`, `context export\|import\|update` | not yet |
| never | `swarm`, `stack`, `service`, `node`, `secret`, `config`, `plugin`, `trust`, `checkpoint` | refused by name: Micropod engines run no swarm or plugins |

`docker --help` marks what is not served yet with `*` and what is refused with `-`.

## Which engine a command reaches

First the endpoint is resolved exactly as docker resolves it: `--context`, else `-H`, else `DOCKER_HOST`, else
`DOCKER_CONTEXT`, else the configuration's current context (`docker context use`), else the default. Then Micropod's
rule, which never replaces an engine someone configured:

| The endpoint | What the command does |
| --- | --- |
| nothing chose one (the default) | the machine's socket, `~/.micropod/hvf/run/docker.sock` (`MICROPOD_HVF_ROOT` moves it), silently |
| it answers as a Micropod engine | used, silently |
| `DOCKER_HOST`, `DOCKER_CONTEXT` or the current context names a local unix socket that is missing or refuses connections (a removed runtime, a stale context) | replaced by the machine's socket, with one stderr line: `micropod docker: DOCKER_HOST=… is not answering (no such socket); using the Micropod engine at … instead` |
| any other endpoint, from the command line or the environment: every `tcp://`, any unix socket that answers (another runtime) | used as configured, with one stderr line saying it is not the Micropod engine and how to reach it |
| an endpoint this command cannot reach: `ssh://`, `npipe://`, a context with TLS material, a `tcp://` host under `DOCKER_TLS_VERIFY` | an error that names it; nothing falls back to the local engine |
| a context that does not exist | docker's error (`Failed to initialize: unable to resolve docker endpoint: …`) |
| `MICROPOD_DOCKER_PASSTHROUGH=1` | used as docker resolved it, silently |

An endpoint answers as a Micropod engine when its `/_ping` carries the `Micropod-Engine` header, or, for an engine
older than the header, when `GET /version` names the platform `Micropod`. That holds for the machine's socket, its
canonical link `~/.micropod/docker.sock`, a container's family socket, and any proxy that forwards `/_ping`, such as a
Cuttlefish runner's socket. So a runner whose Docker configuration selects its own socket keeps it, a shell that still
points at a removed runtime's socket reaches the engine, and an engine someone chose on purpose (a build box over
`tcp://`, another runtime) is used, with a line that says it is not Micropod's. The identity check is the ping that API
version negotiation needs anyway, bounded by 3 s.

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
| `docker info` Client | `Client: Micropod`, no plugins | compose and buildx will be built in, not plugins |
| `micropod-docker --micropod-serves` (hidden) | `["context","info","version"]` | what this build serves, for `micropod docker cli status` |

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
micropod docker cli install            # ~/.micropod/bin only; idempotent; downloads nothing
micropod docker cli install --on-path  # also ~/.local/bin (MICROPOD_DOCKER_LINK_DIR), where the name is free
micropod docker cli status [--json]    # always exits 0
micropod docker cli uninstall          # removes only Micropod's links
```

| Link | When | Why |
| --- | --- | --- |
| `~/.micropod/bin/docker`, `~/.micropod/bin/docker-compose` | `install`; something there that is not Micropod's is refused | the directory holds only Micropod's links |
| `~/.local/bin/docker`, `~/.local/bin/docker-compose` (`MICROPOD_DOCKER_LINK_DIR`) | `install --on-path`, only where the name is free or already Micropod's | interactive shells; another program's `docker` is never replaced |

`install` refuses, changing nothing, while another working docker is installed: anywhere on PATH, the login PATH
(`/etc/paths`, `/etc/paths.d`, which launchd jobs do not get), `/usr/local/bin`, `/opt/homebrew/bin`, `~/.docker/bin`,
`~/.orbstack/bin` or `~/.rd/bin`. A Micropod link earlier on some caller's PATH would hide it. The refusal names it;
`--force` links anyway, and `status` then names it as `shadowedDocker`. A dangling link (a removed Docker Desktop) is no
working docker. Its output says which commands Micropod's docker serves today.

The links point at `Contents/MacOS/micropod-docker` in `/Applications/Micropod.app` or `~/.micropod/current/Micropod.app`
(a headless install), paths that survive every update. When the app moves, the app at launch and `micropod update
replace` repoint the links that are Micropod's. Links are made with `symlink(2)`, so a file that appeared since the check
is never overwritten.

Nothing else links it. `micropod setup --docker` (and `--headless`), `micropod docker install` (the `micropod` context)
and `micropod machine builder` use the binary by its path in the bundle, unlinked, when no other docker command is found:
the context commands are served, and the builder step finds no buildx and is skipped with a note.
`MICROPOD_DOCKER_CLI` still names the docker command they use.

`status --json` prints one object with at least these fields:

| Field | Meaning |
| --- | --- |
| `installed` | `~/.micropod/bin/docker` is Micropod's and its binary runs |
| `path` | the `docker` this PATH reaches when it is Micropod's, else `~/.micropod/bin/docker` |
| `version` | `docker --version`'s version |
| `serves` | the docker commands this build serves, e.g. `["context","info","version"]`; every other docker command fails with "not supported yet" |
| `winsOnPath` | the first `docker` on PATH is Micropod's |
| `otherDocker` | the `docker` that comes before Micropod's on PATH, or the only one when Micropod's is not on PATH (null when none) |
| `shadowedDocker` | a working docker that Micropod's links hide from a caller whose PATH lists their directory first (null when none) |
| `engine`, `endpoint` | the machine's socket, as a path and as `unix://…` |
| `modified` | a link Micropod made now points anywhere but a Micropod.app bundle's command with a valid signature, or is gone, or the binary's code signature no longer validates (or is not by the app's team) |

`path`, `version`, `otherDocker` and `shadowedDocker` are null, not absent, when there is none. `signature` is the
binary's code signature: `valid`, `invalid`, `wrong team` (Developer ID, not the app's team) or `missing`.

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
whose PATH lists `$HOME/.micropod/bin` reaches it once `micropod docker cli install` ran; `status --json`'s `serves` says
what it can do. A runner's own Docker configuration (a context on its socket) keeps working, since its socket answers as
Micropod.

### Trust

A CI job on a rig runs as the rig's user and can replace these links, the user's files, or a headless bundle under
`~/.micropod`. Nothing runs a `micropod-docker` whose code signature does not validate (above). `micropod docker cli
status` reports a changed link or binary as `modified`, and `install` puts the links back.

## No Docker dependency

The owner's condition, checked by `dockercli/nodocker_test.go` on every change and by
`scripts/test_no_docker_dependency.py` in the lint job:

- the shipped binary links no package of Docker's client, engine, Compose or Buildx (`github.com/docker/cli`,
  `github.com/docker/docker`, `github.com/docker/compose`, `github.com/docker/buildx`,
  `github.com/docker/docker-credential-helpers`, `github.com/moby/moby`);
- it starts no program. When `login` lands, a credential helper the user's own `config.json` names will be honoured if it
  is installed, never required: Micropod's Keychain store is the default, and `docker-credential-desktop` is never run;
- neither the binary nor `micropod docker cli` names a download location of Docker's, and neither downloads anything.

The program links these modules, listed with their licences in `dockercli/NOTICE`, which ships as
`Contents/Resources/micropod-docker-NOTICE.txt`:

| Module | Licence | Why |
| --- | --- | --- |
| `github.com/spf13/cobra`, `github.com/spf13/pflag` | Apache-2.0, BSD-3-Clause | docker's flag grammar |
| `github.com/docker/go-units` | Apache-2.0 | sizes and durations as docker prints them |

Later stages add only protocol and format libraries: `moby/buildkit` (client, session, progress), `tonistiigi/fsutil`,
`moby/patternmatcher`, `compose-spec/compose-go/v2`, `distribution/reference`, `moby/term` or `golang.org/x/term`,
`docker/go-connections`. Each goes into `nodocker_test.go`'s reviewed licences and the NOTICE.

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
(recorded read-only, IDs zeroed), the same engine from before the identity header, and a synthetic engine that is not
Micropod. Tests replay them from a fake engine on a unix socket; none reaches a running engine. Runs against a live
engine wait for a quiet rig and the owner's clearance.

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
