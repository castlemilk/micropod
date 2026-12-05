# Micropod's docker command

Micropod ships its own `docker` command, `micropod-docker`. It speaks the docker command line (its grammar, output
formats and exit codes) and drives the Micropod engine through the engine's Docker Engine API. It is Micropod's program,
built from `dockercli/` in this repository and signed inside Micropod.app. It is not Docker's CLI, contains none of it,
and needs nothing from Docker Inc. at run time: a Mac with Micropod and no Docker Desktop, no docker CLI, no buildx or
compose plugin and no `docker-credential-desktop` is fully served.

`micropod docker cli install` links it as `docker` and `docker-compose`. Every update of the app updates it, because the
links point into the bundle.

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
rule:

| What chose the endpoint | It answers as a Micropod engine | It does not, or cannot be read |
| --- | --- | --- |
| nothing (the default) | the machine's socket, `~/.micropod/hvf/run/docker.sock` (`MICROPOD_HVF_ROOT` moves it), silently | |
| `-H` or `--context` on the command line | used, silently | used, with one stderr line: `micropod docker: -H … does not answer as a Micropod engine; using it because it was given explicitly` |
| `DOCKER_HOST`, `DOCKER_CONTEXT` or the current context | used, silently | replaced by the machine's socket, with one stderr line that names what was replaced |
| `MICROPOD_DOCKER_PASSTHROUGH=1` | used as docker resolved it, silently | used as docker resolved it, silently |

An endpoint answers as a Micropod engine when its `/_ping` carries the `Micropod-Engine` header, or, for an engine
older than the header, when `GET /version` names the platform `Micropod`. That holds for the machine's socket, its
canonical link `~/.micropod/docker.sock`, a container's family socket, and any proxy that forwards `/_ping`, such as a
Cuttlefish runner's socket. So a runner whose Docker configuration selects its own socket keeps it, and a shell that
still exports another runtime's `DOCKER_HOST` reaches the engine anyway. The identity check is the ping that API
version negotiation needs anyway, bounded by 3 s.

`docker context ls` and `inspect` show the default context's endpoint as the machine's socket, where docker shows
`unix:///var/run/docker.sock`, because that is where this command goes.

## What it says it is

| Where | What | Why |
| --- | --- | --- |
| `docker --version` | `Docker version 29.0.0+micropod.<release>, build <commit>` | A `Docker version (\d+\.\d+\.\d+)` match gets 29.0.0; the build metadata names Micropod |
| `docker version` Client | `Client: Micropod`, `Version: 29.0.0+micropod.<release>` | The same |
| `{{.Client.Version}}` | `29.0.0+micropod.<release>` | semver build metadata, which version comparisons ignore |
| `{{.Client.APIVersion}}` | the negotiated Engine API version, at most 1.47 | The engine speaks 1.44 to 1.47 |
| `docker info` Client | `Client: Micropod`, no plugins | compose and buildx will be built in, not plugins |

29.0.0 is the docker CLI release whose command grammar, output formats and exit codes this command reproduces, and
against which the conformance suite compares it. It claims compatibility for the commands it serves, nothing more.

When `buildx` is served (stage 2), `docker buildx version` will print `github.com/docker/buildx v<level>+micropod.<release>
micropod`, where `<level>` is the buildx release whose features the served flags match. The docker/* GitHub Actions read
that version to decide which flags to pass. That stage's change will name the exact level here.

## Installing it

```bash
micropod docker cli install          # idempotent; links only, downloads nothing
micropod docker cli status [--json]  # always exits 0
micropod docker cli uninstall        # removes only links that point at micropod-docker
```

| Link | When | Why |
| --- | --- | --- |
| `~/.micropod/bin/docker`, `~/.micropod/bin/docker-compose` | always; something there that is not Micropod's is refused | the directory holds only Micropod's links, so a CI runner can put it on its PATH without a job shadowing anything |
| `~/.local/bin/docker`, `~/.local/bin/docker-compose` (`MICROPOD_DOCKER_LINK_DIR`) | only where the name is free or already Micropod's | interactive shells; another program's `docker` is never replaced |

The links point at `Contents/MacOS/micropod-docker` in `/Applications/Micropod.app` or `~/.micropod/current/Micropod.app`
(a headless install), paths that survive every update. When the app moves, the app at launch and `micropod update
replace` repoint the links that are Micropod's. `micropod setup --docker` (and `--headless`) links it first when no
`docker` is on PATH. `micropod docker install` (the `micropod` context) and `micropod machine builder` use it when no
other docker command is found. `MICROPOD_DOCKER_CLI` still names the one they use.

`status --json` prints one object with at least these fields:

| Field | Meaning |
| --- | --- |
| `installed` | `~/.micropod/bin/docker` is Micropod's and its binary runs |
| `path` | the `docker` this PATH reaches when it is Micropod's, else `~/.micropod/bin/docker` |
| `version` | `docker --version`'s version |
| `winsOnPath` | the first `docker` on PATH is Micropod's |
| `otherDocker` | the `docker` that comes before Micropod's on PATH (null when none) |
| `engine`, `endpoint` | the machine's socket, as a path and as `unix://…` |
| `modified` | a link Micropod made now points elsewhere or is gone, or the binary's code signature no longer validates (or is not by the app's team) |

A Micropod older than this answers `micropod docker cli …` with `usage: docker install|uninstall|status …` and exit 2.

`micropod update status` and `micropod machine status` show the command's version and state on one line
(`dockerCommand` in `--json`).

### CI runners started by launchd

A launchd job does not read your shell's PATH. Cuttlefish puts `$HOME/.local/bin` and then `$HOME/.micropod/bin` on its
runners' PATH; a runner that should only ever see Micropod's links can use `$HOME/.micropod/bin` alone. A runner's own
Docker configuration (a context on its socket) keeps working, since its socket answers as Micropod.

### Trust

A CI job on a rig runs as the rig's user and can replace these links or anything else that user owns.
`micropod docker cli status` reports a changed link or binary as `modified`, and `install` puts the links back.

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
