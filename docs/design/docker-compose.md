# `docker compose` in Micropod's docker command: design note

Status: the owner gave the go-ahead (compose-go v2 with the two guard additions, and this PR 4 scope). PR 4 implements
it; `docs/docker-cli.md`, "Compose", says what is served, what is checked and what differs. `compose` stays out of
`--micropod-serves` (so the PATH link stays off) until the review of the full command set and the real-world
conformance projects. The oracle turned out to be
docker compose v5.8.1: Docker's Compose v2 line is released as v5 now, and v5.8.1 links compose-go v2.17.0.

## Goal

`micropod-docker compose …` and `docker-compose …` (the same binary under that name) run Compose projects on the
Micropod engine with no Docker code. A project that `docker compose` v2 runs works the same way, and the two tools
interoperate: either can stop, list or remove what the other started. This is the last of Stage 1. With `run`, `build` and
`compose` served, `micropod docker cli install` links `docker` onto PATH by default
(`DockerCommandInstall.defaultLinkCapabilities`).

## The one dependency: compose-go

The Compose file format is large. It covers YAML anchors and merge keys, `${VAR:-default}` and `${VAR:?err}`
interpolation, `.env` and `env_file`, `extends`, `include`, multiple `-f` files merged by the spec's rules, profiles,
the long and short syntax of every field, and validation against the JSON schema. `github.com/compose-spec/compose-go/v2`
is the specification's reference implementation (Apache-2.0). Docker Compose itself uses it, and so do Podman's and
nerdctl's compose. It is a library for loading and validating Compose files and nothing more: it has no engine client.

The dependency check (v2.17.0, the loader, `cli` project options and `types`, darwin/arm64, `CGO_ENABLED=0`):

| Module | Licence | Why |
| --- | --- | --- |
| `github.com/compose-spec/compose-go/v2` | Apache-2.0 | the loader |
| `github.com/docker/go-connections` | Apache-2.0 | port and host parsing (`nat`); a `docker/*` module, so it needs the guard's allowlist, with that reason |
| `github.com/go-viper/mapstructure/v2` | MIT | decoding into the types |
| `github.com/mattn/go-shellwords` | MIT | splitting `command:` strings; it imports `os/exec` for backtick evaluation, which is off by default and which compose-go does not turn on (`shellwords.Parse`); it goes into the guard's `execInDependencies` with that reason |
| `github.com/santhosh-tekuri/jsonschema/v6` | Apache-2.0 | schema validation |
| `github.com/xhit/go-str2duration/v2` | BSD-3-Clause | durations |
| `go.yaml.in/yaml/v4` | Apache-2.0 (and MIT for the parts from libyaml) | YAML |
| `github.com/sirupsen/logrus`, `golang.org/x/{sync,sys,text}`, `distribution/reference`, `go-digest` | MIT, BSD-3-Clause, Apache-2.0 | already linked through BuildKit |

- No `docker/cli`, `docker/docker`, `docker/compose`, `docker/buildx` or `moby/moby`.
- A standalone program with only the loader is 8.2 MB. Linked beside BuildKit, it adds less, because it shares `x/*`,
  logrus and `distribution/reference` with what is already linked. I will measure the real increase in the PR.
- The guard keeps everything else forbidden: `docker/compose`'s own code is never linked.

The alternative is a Compose loader written for Micropod. That means re-implementing interpolation, merging, `extends`,
`include`, profiles and schema validation, and keeping pace with the specification. I recommend against it: it is the part
where subtle differences from docker compose would surface, and compose-go is the specification's own code.

## What Micropod writes (and why it is not docker compose's)

Micropod writes its own orchestration. It does not port `docker/compose`. It is a sequence of Engine API calls the engine
already serves (Stage 1 PRs 1–3):

- networks (`<project>_default` and the declared ones), volumes, and containers, created with docker compose's labels
  (`com.docker.compose.project`, `.service`, `.container-number`, `.oneoff`, `.config-hash`, `.project.config_files`,
  `.project.working_dir`, `.depends_on`, `.image`, `.version`). This lets `docker compose ps` and `ls` see Micropod's
  projects and the reverse, and lets the same "recreate when the config hash changes" rule hold;
- dependency order from `depends_on`, with `condition: service_started`, `service_healthy` (the engine's health) and
  `service_completed_successfully`, and `restart: true`;
- `build:` through `internal/build` (PR 3's BuildKit path), with the same registry-login rule;
- the container names (`<project>-<service>-<n>`) and network aliases docker compose uses;
- the progress display (`[+] Running 3/3`, `✔ Container web-1  Started`), and `--progress plain|tty|quiet|json`,
  compared with docker compose on a terminal through the pty harness (TestTerminal), as `pull` and `images` are.

## Commands, in this PR and later

| In PR 4 | Later |
| --- | --- |
| `config` (and `convert`), `up` (`-d`, `--build`, `--no-build`, `--pull`, `--force-recreate`, `--no-recreate`, `--remove-orphans`, `--scale`, `--wait`, `--wait-timeout`, `--abort-on-container-exit`, `--exit-code-from`, `--no-deps`, `--no-start`, `-V`, `--timestamps`, `--no-log-prefix`), `down` (`-v`, `--rmi`, `--remove-orphans`, `-t`), `ps`, `ls`, `logs` (`-f`, `--tail`, `--since`, `-t`), `start`, `stop`, `restart`, `rm`, `kill`, `pause`, `unpause`, `pull`, `push`, `build`, `create`, `run` (`--rm`, `-e`, `--entrypoint`, `-T`, `--no-deps`, `-v`, `-p`, `--service-ports`), `exec`, `images`, `top`, `port`, `events`, `cp`, `version`, `wait` | `watch` (file sync: a design of its own), `alpha`/`bridge`/`publish`/`viz`, `attach`, `stats`, `scale` as a command, `up --watch`, `include` from OCI or git sources, `models`, `provider` services |

Anything not served fails with docker's exit code and names itself, as in every stage. `docker-compose` (v1's name)
runs `compose`.

## Conformance

- **Oracle.** docker compose v2's CLI plugin is the oracle, development and CI only. It is fetched into scratch with its
  SHA-256 pinned, as the docker and buildx oracles are: never shipped, never on a rig's PATH.
- **Fake-engine cases.** These record both commands' output and engine requests, as Stage 1's do: container create bodies
  with labels, network and volume creates, start order, and down order.
- **Live suite.** It extends TestLive. It runs on a quiet Micropod-only rig with tiny projects (busybox
  services, a healthcheck, a one-off `run`, a `build:`), one at a time, labelled and cleaned up.
- **Interoperation.** Projects started by one tool are listed, stopped and removed by the other.

## Risks I will report as I go

- docker compose computes `com.docker.compose.config-hash` from its own normalised service config. To interoperate on
  recreate decisions, Micropod has to hash the same canonical form. I will check that against the oracle. Where it
  cannot match exactly, the consequence is a recreate when switching tools, and I will say so.
- `depends_on` with `service_healthy` needs health reporting from the engine, which it has. I will verify it live.
- `build:` inherits PR 3's attestation default. A Compose build tags images as `<project>-<service>`, which docker
  compose v2 also does on the containerd store.

Go-ahead needed:
- the compose-go dependency, with `docker/go-connections` and the `go-shellwords` exec entry added to the guard;
- the command scope above for PR 4.
