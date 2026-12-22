# Micropod: notes for agents

## Cuttlefish-only CI

Run CI, builds, tests, scheduled checks, packaging and releases on Cuttlefish. Prefer native Cuttlefish workflows. Where GitHub Actions orchestrates jobs, require an approved Cuttlefish-managed self-hosted runner for every job, including reusable workflows, matrices, templates and generated files. Never fall back to GitHub-hosted runners, even for public repositories or free minutes. Do not raise or remove spending caps.

Verify the project, runner labels, OS, architecture, toolchain, isolation and capacity before dispatch. Keep untrusted contributions off privileged rigs and preserve signing, approval and deployment boundaries. If no eligible rig is available, leave the job blocked and report the missing capability. Verify the actual runner and commit before reporting CI success.

Micropod runs Linux containers on a Mac. Its default engine is the **hvf machine**: one Linux VM per user, booted by
Micropod's own VMM (`micropod-vmm`, Hypervisor.framework) with containerd inside and a Docker Engine API socket in
front. The Swift app, CLI, API and MCP server are in `Sources/`, the Rust VMM in `vmm/`, the Go guest engine in
`guest/runner/`, and the docs in `docs/`.

Read before you change a host:

- [docs/operating.md](docs/operating.md): setup, machine commands, sizing, bind mounts, the app and its services,
  and the messages that need no action.
- [docs/update-system.md](docs/update-system.md): channels and every update path.
- [docs/project-runner-volumes.md](docs/project-runner-volumes.md): extra host directories and per-project grants.
- [docs/releasing.md](docs/releasing.md): the release pipeline and CI.

## Agent quick reference

### Where things are

| What | Where |
| --- | --- |
| Docker endpoint (`DOCKER_HOST`) | `unix://$HOME/.micropod/hvf/run/docker.sock`; `micropod machine docker-endpoint` prints it |
| Canonical Docker link | `~/.micropod/docker.sock`, a link to the endpoint above once `machine start` or `machine link-socket` made it |
| docker context | `micropod` (`micropod docker install --use` selects it) |
| Micropod's own `docker` | `Micropod.app/Contents/MacOS/micropod-docker`, linked as `docker` and `docker-compose` into `~/.micropod/bin` and `~/.local/bin` by `setup --docker`, the app at launch and `update replace` only when no other container engine (Docker Desktop, OrbStack, Rancher Desktop, Colima, podman machine) is installed, and by a typed `micropod docker cli install` regardless; never over another program's docker without `--force`; `micropod docker cli uninstall` keeps it off. Serves run, build, compose and the rest of `serves` ([docs/docker-cli.md](docs/docker-cli.md)) |
| Micropod API | `~/.micropod/api.sock` (the owner's socket) and `http://127.0.0.1:45454` |
| Machine root | `~/.micropod/hvf` (`MICROPOD_HVF_ROOT`): `machine.json`, `disk.ext4`, `caches.ext4`, `logs/` |
| Logs | `micropod machine logs`, `~/.micropod/hvf/logs/supervisor.log`, `~/.micropod/logs/api.log` |

### Read-only: safe at any time

| Command | Shows |
| --- | --- |
| `micropod status [--json]` | the machine, engine, running containers, Docker endpoint, cache disk, update, autostart, API |
| `micropod machine status [--json]` | phase, pids, restarts, capabilities, disk flush, host reach |
| `micropod machine host-ports`, `micropod machine host-reach` (no action, or `show`) | the Mac's ports containers reach and whether they reach its own addresses: now, at the next start, restart pending |
| `micropod machine resources`, `capacity`, `disk`, `top` | size and bounds, headroom, disk use, per-container use |
| `micropod machine volume ls`, `explain` | host shares, grants, and what a container would get |
| `micropod update status`, `micropod update hvf status` | app, CLI and engine payload versions; running vs current |
| `micropod cache status`, `ls`, `explain <id>\|<scope>/<unit>`, `pressure`, `policy` | dependency caches, the cache disk's pressure, why a unit is or is not evictable, and the policy |
| `micropod docker status`, `micropod machine autostart status` | docker CLI wiring; the machine's LaunchAgent |
| `micropod docker cli status [--json]` | Micropod's own docker command: installed, `serves`, which `docker` PATH reaches, `otherDocker`, `shadowedDocker`, its version, `modified`, `optedOut`, `defaultOnPath`, `otherEngine` |
| `micropod ps -a`, `images`, `df`, `runtime ls` | containers, images, disk use, engines |
| `micropod setup --dry-run`, `machine resize … --dry-run`, `cache prune --dry-run` | what a change would do |

### Disruptive: stops or restarts running containers

| Command | What it does |
| --- | --- |
| `micropod machine stop`, `micropod machine restart` | powers the guest off without checking for running containers (the MCP tool and the API do check) |
| `micropod machine resize … --restart --force` | restarts now to apply a new size (without `--force` it refuses while containers run and keeps the change for the next restart) |
| `micropod machine autostart on\|off --force` | loading restarts a machine started outside launchd; unloading stops it |
| `micropod update hvf apply --force`, `update hvf rollback [--previous] --force` | boots another engine payload (without `--force`: exit 75 while containers run) |
| `micropod update apply --disruptive`, `update replace`, `update apply --force\|--from` | replaces the app (with `--disruptive`, its retained services too) and activates the new engine payload even while containers run |
| `micropod update apply` with no flags | the same hard replacement when the app is not running, or a rig upgrade when the policy is `disruptive` |
| `micropod update cli` (a standalone CLI) | activates the staged engine payload at once unless `--wait-idle` |
| `micropod setup --force` | stops a running machine to reinstall it |
| `micropod machine install --replace-disk` | discards every image, container and volume (`machine install` refuses while the machine runs) |

### Needs the owner's approval on a shared rig

- Anything in the disruptive table, and any `--force` that gets past a deferral.
- Deleting containers, images, volumes or caches: `micropod rm`, `prune`, `rmi`, `volume rm|prune`,
  `cache prune` without `--dry-run`, `docker system prune`.
- Changes every container sees: `micropod cache policy …` (`--image-names`, `--docker-socket` included),
  `micropod runtime use|enable|disable`, `micropod machine volume share add|rm` (adding needs a restart; removing
  cuts access at once), `micropod machine host-ports allow|deny <port>…` and `micropod machine host-reach
  refuse|allow` (both at the next restart, which they never do themselves; no API route changes either).
- Update settings: `micropod update policy`, `update channel`, `update auto`.
- The MCP tools that make the same changes: `machine_control` (stop, restart), `rig_drain` (drain, release),
  `update_apply`, `update_hvf_apply`, `update_hvf_rollback`, `delete`, `cache_prune`, `cache_trim`, and
  `volume_prune_stale` with `apply`, `cache_policy_set`, `runtime_mode` with a `mode`, `runtime_set_default`,
  `runtime_update`, `machine_volume_share`, `machine_volume_grant`, `machine_volume_revoke`, `volume_policy_set`,
  `k8s_down`.
- On a Cuttlefish rig, updates belong to Cuttlefish: `cuttle micropod upgrade`, never `micropod update apply`.

### Never

- Never delete `~/.micropod` or anything in it (disks, `hvf/versions/`, `releases/`, `services/`, `rig-upgrade/`,
  `runtimes.json`).
- Never delete the host's Go or package caches (`~/Library/Caches/go-build*`, `~/go/pkg/mod`) or run
  `go clean -cache`.
- Never uninstall, quit or relink another runtime (Docker Desktop, OrbStack) as a side effect of Micropod work: on
  someone else's Mac that is the owner's decision.
- Never install, start or select another container runtime on the owner's Macs (Gamma-128GB, Gamma-64GB and the
  other Cuttlefish rigs): no OrbStack (`orb start`), Colima, Rancher Desktop, Lima or Docker Desktop, no
  `docker --context desktop-linux|orbstack|default`, no `DOCKER_HOST` naming another engine. Every container there
  runs on Micropod. When something does not work on Micropod, stop and report the command and its exact error;
  do not move the work to another engine.
- Never bind-mount a path outside the workspace (`$HOME` by default). `/tmp`, `/private/tmp`, `$TMPDIR`
  (`/var/folders/…`) and `/Volumes/…` are refused: use a directory under `$HOME`, or an extra volume grant.
- Never give the machine's Docker socket to code you do not trust: whoever holds it controls every container.

### Images and clusters: build, push, test

Check the engine first: `docker context show` prints `micropod`, `micropod machine status` says `machine: running`,
`micropod docker status` shows buildx, compose and the credential helpers. On a shared rig other jobs run on the same
engine: run one heavy step at a time (an emulated `linux/amd64` stage or a large `linux/amd64` pull is heavy), and
remove only what you created (`docker rm`, `docker rmi`, `docker buildx rm` of your own builder, `docker compose
down -v`). Never `docker system prune`, `docker image prune -a`, `docker buildx prune`, or remove a builder, container
or image you did not create.

| Task | Command (docker context `micropod`) |
| --- | --- |
| Build a `linux/amd64` image | `docker buildx build --platform linux/amd64 -t app:dev --load .` (or `docker build --platform linux/amd64`). Cross-compile in a `FROM --platform=$BUILDPLATFORM` stage with `TARGETOS`/`TARGETARCH`: `RUN` in an amd64 stage is emulated and slow |
| Build and push | `docker buildx build --platform linux/amd64 --push -t ghcr.io/org/app:tag --metadata-file build.json .`; the digest is `jq -r '."containerimage.digest"' build.json` |
| Log in | `gh auth token \| docker login ghcr.io -u <user> --password-stdin` (the engine checks it over HTTPS); GAR and ECR use the `credHelpers` in `~/.docker/config.json` |
| Verify | `docker buildx imagetools inspect <ref>`; `docker pull --platform linux/amd64 <ref>`; `docker image inspect <ref> --format '{{.Os}}/{{.Architecture}}'`; `docker run --rm --platform linux/amd64 --entrypoint /app <ref> --version` |
| Multi-platform | `docker buildx build --platform linux/amd64,linux/arm64 --push …` to a registry, or `--output type=oci,dest=app.tar`. `--load` of more than one platform is refused (`docker exporter does not currently support exporting manifest lists`) |
| Compose | `docker compose up -d --wait`, `docker compose down -v` (build, ports, health checks, volumes, binds under `$HOME`) |
| kind | Needs privileged containers, which the owner allows per machine (`micropod machine cache policy --privileged host`; off on the shared rigs, where `kind create cluster` fails with `--privileged is not available on a shared engine`). Do not change the policy yourself: ask. With it allowed: `kind create cluster --name <n>`, `kind load docker-image app:dev`, `kind delete cluster --name <n>` |
| Save, load | `docker save -o app.tar app:dev` (one platform: of a multi-platform image, linux/arm64), `docker load -i app.tar`. `docker save --platform` and `docker load --platform` need API 1.48 and the engine serves 1.47 (`"--platform" requires API version 1.48`): use `kind load docker-image`, or a plain `docker save` for an arm64 node |

What does not work on the engine, by design: a registry at `localhost:<port>` (a `registry:2` published on the Mac's
loopback is not reachable from the engine for push, pull, login or `buildx --push`: push to a registry outside the
machine, or `--load` and `kind load`); `--network host` on a shared engine; a buildx docker-container builder's
`--driver-opt network=host` and `buildkitd.toml` (the builder is a stand-in for the machine's BuildKit); IPv6
networks. Details: [docs/docker-api-coverage.md](docs/docker-api-coverage.md) and
[docs/shared-engine-rig.md](docs/shared-engine-rig.md).

### MCP tools by task

The MCP server (`micropod-mcp`, 87 tools) answers through the Micropod API daemon (`~/.micropod/api.sock`). Without
the daemon, the engine, cache, volume, payload and telemetry tools return an error, and the container, image and
sandbox tools fall back to Apple's runtime and the `micropod` CLI.

| Task | Tools | CLI |
| --- | --- | --- |
| Engine state | `machine_status`, `rig_health`, `engine_stats`, `runtime_mode` | `micropod machine status`, `micropod status`, `micropod machine top`, `micropod runtime mode` |
| Start, stop, restart the engine | `machine_control` (stop and restart are refused while containers run, unless `force`) | `micropod machine start\|stop\|restart` (stop and restart do not check) |
| Drain | `rig_drain` | `micropod machine drain status\|start\|release` |
| Engines | `runtimes`, `runtime_set_default`, `runtime_update` | `micropod runtime ls\|use\|enable\|disable\|endpoint` |
| Containers | `list_containers`, `run`, `start`, `stop`, `restart`, `kill`, `delete`, `exec`, `logs`, `inspect`, `stats` | `micropod ps`, `run`, `start`, `stop`, `restart`, `kill`, `rm --force`, `exec`, `logs`, `inspect`, `stats` |
| Images, volumes, networks | `list_images`, `pull`, `push`, `list_volumes`, `volume_stale`, `volume_prune_stale` (dry run unless `apply`), `list_networks`, `df` | `micropod images`, `pull`, `push`, `volumes`, `networks`, `df` |
| Compose | `compose_up`, `compose_down`, `compose_ps` | `micropod compose up\|down\|ps` |
| Extra volumes | `machine_volumes`, `machine_volume_share`, `machine_volume_grant`, `machine_volume_revoke`, `machine_volume_explain` | `micropod machine volume ls\|share\|grant\|revoke\|explain` |
| Dependency caches | `cache_status`, `cache_ls`, `cache_explain`, `cache_recommendations`, `cache_pressure`, `cache_dedupe`, `cache_prune` (a dry run unless `apply`), `cache_trim` (to a target; a dry run unless `apply`), `cache_reclaim` (gives the Mac back the space the caches freed), `cache_policy`, `cache_policy_set` | `micropod cache status\|ls\|explain\|recommendations\|pressure\|dedupe\|prune\|reclaim\|policy` (`cache prune` evicts unless `--dry-run`) |
| Engine payload | `update_hvf_status`, `update_hvf_apply`, `update_hvf_rollback` | `micropod update hvf status\|apply\|rollback` (`--previous` has no tool) |
| App updates (need the app running) | `update_status`, `update_check`, `update_apply` | `micropod update status\|check\|apply` |
| Telemetry | `telemetry_health`, `telemetry_issues`, `telemetry_traces`, `metrics_history` | `micropod telemetry health\|issues\|trace dump`, `micropod metrics` |
| Sandboxes | `sandbox_run`, `sandbox_exec`, `sandbox_files`, `sandbox_status`, `sandbox_checkpoint`, `sandbox_checkpoints`, `sandbox_checkpoint_create`, `sandbox_checkpoint_delete` | `micropod sandbox run\|status\|checkpoint create\|ls\|rm` |
| Apple runtime | `status`, `runtime_status`, `runtime_manage`, `list_machines`, `machine_stats`, `machine_logs`, `volume_policy`, `volume_policy_set` | `micropod runtime status`, `micropod runtime install\|repair\|start\|stop\|…`, `micropod machines` |
| Synchronized shares, build contexts | `share_mount`, `share_unmount`, `share_list`, `share_sync`, `share_gc`, `build_cache_stats` | `micropod share mount\|list\|sync\|gc`, `micropod build-cache stats` |
| Kubernetes (opt-in) | `k8s_status`, `k8s_enable`, `k8s_disable`, `k8s_up`, `k8s_down`, `k8s_kubeconfig`, `k8s_load_image`, `k8s_images` | `micropod k8s status\|enable\|disable\|up\|down\|kubeconfig\|load\|images` |

## Working on this repository

- Build: `swift build`. Tests: `swift test`, or as CI runs them, `swift build --build-tests` then
  `python3 scripts/ci_swift_test.py`. Format: `swift format lint --strict --recursive Sources Tests Package.swift`.
- CI's `lint` job runs on every change: `actionlint`, `bash scripts/check_shell_syntax.sh`, `buf lint`, and the
  script tests (`node --test scripts/*.test.mjs` without the payload verifier's, and
  `python3 -m unittest discover -s scripts -p 'test_*.py'`).
- Those script tests guard the CI inputs. Swift code may read a file under `docs/`, `landing/`, `blog/`, `web/`,
  `vmm/`, `guest/` or `README.md` only if `SWIFT_READS` in `scripts/ci_changes.mjs` covers it. A test that runs a
  shell script the Macs run belongs in `MACOS_TESTS` there. Workflows name no version literal outside comments.
- The pre-push hook (`task hooks`) runs `swift build` and tests; `git push --no-verify` skips it.
- [docs/releasing.md](docs/releasing.md#ci-githubworkflowsciyml) describes every CI job and when it is skipped.
