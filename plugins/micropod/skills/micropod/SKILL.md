---
name: micropod
description: Drive the Micropod container engine on an Apple silicon Mac — the shared hvf Linux machine behind a Docker Engine socket — through its 84-tool MCP server, 12 Connect/gRPC services, REST /v1 API and CLI. Covers containers, compose, building, pushing and smoke-testing linux/amd64 images, kind, sandboxes, dependency caches, extra volumes, telemetry and updates, and which commands interrupt running work. On the owner's Macs it is the only container engine: use it instead of OrbStack, Colima or Docker Desktop. Routes to micropod-setup, micropod-container-optimizer and micropod-cache-optimizer.
---

# Micropod

Micropod runs Linux containers on a Mac. Its default engine, **hvf**, is one Linux VM per user under
`~/.micropod/hvf`, booted by Micropod's own VMM (`micropod-vmm`, Hypervisor.framework), with containerd inside, a
Docker Engine API socket in front, and a separate cache disk (`caches.ext4`) for dependency caches. Other engines
(`apple`, `docker`, `sandbox`, `ci`) are opt-in.

## Skill library

Install all four with `npx skills add castlemilk/micropod` (one: `--skill <name>`):

| Skill | Use when the user asks to… |
|---|---|
| **`micropod`** (this skill) | run containers, sandboxes or compose stacks, call the MCP/Connect/REST/SDK APIs, read status, manage the engine |
| **`micropod-setup`** | install or set up Micropod on a desktop Mac or headless rig, size the engine, wire Docker/Buildx/Testcontainers, register `micropod-mcp`, move storage, configure updates |
| **`micropod-container-optimizer`** | speed up Dockerfiles, compose stacks, Testcontainers suites, runner jobs, mounts, `linux/amd64` emulation |
| **`micropod-cache-optimizer`** | audit cache use (`caches.ext4`, BuildKit, build contexts, images, volumes), diagnose skips, report options |

## Surfaces

| Surface | Endpoint | Best for |
|---|---|---|
| MCP server (84 tools) | `micropod-mcp` (`~/.local/bin/micropod-mcp`, STDIO JSON-RPC 2.0) | agents |
| Connect / gRPC (12 services) | `unix://~/.micropod/api.sock`, `http://127.0.0.1:45454/api/micropod.v1.<Service>/<Method>` | typed SDKs (Go, TypeScript, Swift), streams |
| REST | `unix://~/.micropod/api.sock`, `http://127.0.0.1:45454/v1/*` | scripts, curl |
| Docker Engine API | `unix://$HOME/.micropod/hvf/run/docker.sock` (`micropod machine docker-endpoint`); docker context `micropod` | `docker`, compose, buildx, Testcontainers, GitHub runners |
| CLI | `micropod` (`~/.local/bin/micropod`) | everything, plus setup and updates |

```bash
curl -s --unix-socket ~/.micropod/api.sock http://localhost/health   # {"status":"ok"}
micropod status                                                      # machine, engine, containers, API
```

## Before you act

The repository's [AGENTS.md](https://github.com/castlemilk/micropod/blob/master/AGENTS.md) is the full quick
reference. The rules that matter most:

- **Read-only, safe:** `micropod status`, `machine status|resources|capacity|disk|top|logs`, `update status`,
  `update hvf status`, `machine volume ls|explain`, `cache status|ls|explain|policy`, `docker status`, `ps`, `df`,
  and every `--dry-run`.
- **Interrupts running containers:** `micropod machine stop|restart` (the CLI does not check for running containers),
  `machine resize --restart --force`, `update hvf apply|rollback --force`, `update apply --disruptive`,
  `update replace`, `update apply --force|--from`, and plain `update apply` when the app is not running or the policy
  is `disruptive`.
- **Needs the owner's approval on a shared rig:** anything that interrupts containers, any `--force`, deleting
  containers, images, volumes or caches, cache policy and runtime changes, adding or removing host shares, and update
  settings. On a Cuttlefish rig, `cuttle micropod upgrade` owns updates.
- **Never:** delete `~/.micropod` or anything in it; delete the host's Go or package caches; remove or relink another
  runtime as a side effect of Micropod work; bind-mount paths outside `$HOME` (`/tmp`, `/private/tmp`, `$TMPDIR`,
  `/Volumes/…` are refused — use an extra volume grant).
- **On the owner's Macs (Gamma-128GB, Gamma-64GB, the Cuttlefish rigs) Micropod is the only engine.** Never install,
  start or select OrbStack, Colima, Rancher Desktop, Lima or a Docker Desktop context (`desktop-linux`, `orbstack`,
  `default`), and never point `DOCKER_HOST` elsewhere. When a step fails on Micropod, stop and report the command and
  its exact error; do not move the work to another engine.
- **Shared engine manners:** one heavy step at a time (an emulated `linux/amd64` stage or a large amd64 pull is heavy);
  remove only what you created; never `docker system prune`, `docker image prune -a`, `docker buildx prune`, or remove
  another job's builder, container or image.

## MCP server

```json
{ "mcpServers": { "micropod": { "command": "micropod-mcp" } } }
```

Use `"$HOME/.local/bin/micropod-mcp"` when `~/.local/bin` is not on the client's `PATH`. The tools answer through the
API daemon (`~/.micropod/api.sock`). Without it, the engine, cache, volume, payload and telemetry tools return an
error, and the container, image and sandbox tools fall back to Apple's runtime and the CLI. The `update_*` tools need
the Micropod app running.

| Task | Tools | CLI |
|---|---|---|
| Containers (11) | `list_containers`, `run`, `start`, `stop`, `restart`, `kill`, `delete`, `inspect`, `exec`, `logs`, `stats` | `micropod ps`, `run`, `start`, … `rm --force` |
| Engine and rig (9) | `machine_status`, `machine_control`, `rig_health`, `rig_drain`, `engine_stats`, `runtime_mode`, `runtimes`, `runtime_set_default`, `runtime_update` | `micropod machine status\|start\|stop\|restart\|drain\|top`, `micropod runtime …` |
| Extra volumes (5) | `machine_volumes`, `machine_volume_share`, `machine_volume_grant`, `machine_volume_revoke`, `machine_volume_explain` | `micropod machine volume ls\|share\|grant\|revoke\|explain` |
| Caches (11) | `cache_status`, `cache_ls`, `cache_explain`, `cache_pressure`, `cache_trim`, `cache_reclaim`, `cache_dedupe`, `cache_policy`, `cache_policy_set`, `cache_prune`, `build_cache_stats` | `micropod cache …`, `micropod build-cache stats` |
| Images, volumes, networks, compose (9) | `list_images`, `pull`, `push`, `list_volumes`, `list_networks`, `df`, `compose_up`, `compose_down`, `compose_ps` | `micropod images`, `pull`, `push`, `volumes`, `networks`, `df`, `compose …` |
| Sandboxes (8) | `sandbox_run`, `sandbox_exec`, `sandbox_files`, `sandbox_status`, `sandbox_checkpoint`, `sandbox_checkpoints`, `sandbox_checkpoint_create`, `sandbox_checkpoint_delete` | `micropod sandbox …` |
| Updates (6) | `update_status`, `update_check`, `update_apply`, `update_hvf_status`, `update_hvf_apply`, `update_hvf_rollback` | `micropod update …`, `micropod update hvf …` |
| Telemetry and metrics (4) | `telemetry_health`, `telemetry_issues`, `telemetry_traces`, `metrics_history` | `micropod telemetry …`, `micropod metrics` |
| Synchronized shares (5) | `share_mount`, `share_unmount`, `share_list`, `share_sync`, `share_gc` | `micropod share …` |
| Kubernetes, opt-in (8) | `k8s_status`, `k8s_enable`, `k8s_disable`, `k8s_up`, `k8s_down`, `k8s_kubeconfig`, `k8s_load_image`, `k8s_images` | `micropod k8s …` |
| Apple runtime (8) | `status`, `runtime_status`, `runtime_manage`, `list_machines`, `machine_stats`, `machine_logs`, `volume_policy`, `volume_policy_set` | `micropod runtime status`, `micropod machines` |

Two defaults differ between MCP and CLI: `machine_control` refuses a stop or restart while containers run unless
`force`, and the CLI's `machine stop|restart` do not check; `cache_prune` is a dry run unless `apply: true`, and the
CLI's `cache prune` evicts unless `--dry-run`.

## CLI

### The engine
```bash
micropod machine status --json
micropod machine resources            # vCPUs, memory, disks: now, next start, in use, bounds
micropod machine capacity --json      # CPU, memory, pressure (PSI), container families, headroom
micropod machine top --families       # per-container and per-family CPU, memory, IO
micropod machine disk --json          # OS and cache disk: image size, filesystem, bytes on the Mac
micropod machine logs -n 100
```

### Containers and dependency caches
```bash
micropod run --runtime hvf golang:1.24 -- go test ./...                       # caches attach by default
micropod run --runtime hvf --cache go,npm --cache-scope ci-backend node:22 -- npm test
micropod run --runtime hvf --cache off alpine:3.20 -- echo clean
micropod cache status
micropod cache explain <container>
micropod cache prune --max-bytes 16g --dry-run
```

### Images: build, push, test (`linux/amd64` included)
The docker CLI, buildx and compose work against the docker context `micropod`. Check it first:
`docker context show` (`micropod`), `micropod machine status` (`machine: running`), `micropod docker status`.
```bash
# Build for linux/amd64 (cross-compile in a FROM --platform=$BUILDPLATFORM stage; RUN in an amd64 stage is emulated)
docker buildx build --platform linux/amd64 -t app:dev --load .
# Push to a registry outside the machine, and read the digest
gh auth token | docker login ghcr.io -u "$(gh api user -q .login)" --password-stdin
docker buildx build --platform linux/amd64 --push -t ghcr.io/org/app:tag --metadata-file build.json .
jq -r '."containerimage.digest"' build.json
# Verify
docker buildx imagetools inspect ghcr.io/org/app:tag
docker pull --platform linux/amd64 ghcr.io/org/app:tag
docker run --rm --platform linux/amd64 --entrypoint /app ghcr.io/org/app:tag --version
# Compose
docker compose up -d --wait && docker compose down -v
```
- Multi-platform: `--platform linux/amd64,linux/arm64` with `--push` or `--output type=oci,dest=app.tar`; `--load`
  of several platforms is refused (`docker exporter does not currently support exporting manifest lists`).
- kind needs privileged containers: `micropod machine cache policy --privileged host`, the owner's setting, off on
  the shared rigs (`--privileged is not available on a shared engine`). Ask; do not change it, and do not run kind
  on another engine. With it on: `kind create cluster`, `kind load docker-image app:dev`, `kind delete cluster`.
- `docker save --platform` / `docker load --platform` need API 1.48 (the engine serves 1.47): use plain
  `docker save` (one platform, linux/arm64 of a multi-platform image) or `kind load docker-image`.
- Not reachable from the engine: a registry at `localhost:<port>` (a `registry:2` published on the Mac). Push, pull,
  login and `buildx --push` there are refused; push to a real registry, or `--load` and `kind load`.
- Refused on a shared engine: `--network host`; a docker-container builder's `network=host` and `buildkitd.toml`
  (the builder is a stand-in for the machine's BuildKit).

### Extra host directories
Bind mounts resolve under one workspace (`$HOME` by default). For data on another volume, attach it once and grant it
per project or per runner:
```bash
micropod machine volume share add data /Volumes/Data      # then one `micropod machine restart`
micropod machine volume grant acme-ml-data --source /Volumes/Data/acme-ml --target /data --auto-mount --project acme-ml
micropod machine volume explain --project acme-ml --trust trusted
```
`--runner` matches the labels `io.micropod.runner`, `io.micropod.github.repository`, `github.repository` and
Cuttlefish's `cuttle.owner`; `--project` matches `io.micropod.project` or a cache scope `<project>` / `cf-<project>-*`;
`--scope` matches the cache scope. Untrusted containers get a grant read-only unless `--no-untrusted-ro`.

### Sandboxes
```bash
micropod sandbox run node:22 -- node -e 'console.log(1)'          # offline; the rootfs is discarded on exit
micropod sandbox run --mount ./src:/workspace python:3.12 -- python /workspace/test.py
micropod sandbox run --allow-net --allow-host api.github.com \
  --secret GITHUB_TOKEN=GH_TOKEN@api.github.com ghcr.io/org/agent:latest -- sh -c 'curl -s https://api.github.com/user'
micropod sandbox checkpoint create warm-py --allow-net python:3.12 -- pip install pytest
micropod sandbox run --from warm-py -- pytest
```

### Telemetry and disk use
```bash
micropod df --json
micropod telemetry health                       # the CI worker when one is set up, else the hvf machine
micropod telemetry issues
micropod telemetry metrics --format prometheus
micropod telemetry trace enable && micropod telemetry trace dump --summary && micropod telemetry trace disable
```

## Connect and REST

Services under `/api/micropod.v1.<Service>/<Method>`: `ContainerService`, `ImageService`, `VolumeService`,
`NetworkService`, `ComposeService`, `SystemService`, `MachineService`, `SandboxService`, `CacheService`,
`RigService`, `TelemetryService`, `K8sService`.

Send `Content-Type: application/json` on every `POST` and `PUT`, even with an empty body, or the server answers `415`.

- `GET /health`, `GET /metrics`
- `GET /v1/rig/health`, `GET /v1/rig/capacity`, `GET|PUT /v1/rig/mode`, `GET|PUT /v1/rig/resources`
- `GET|POST|DELETE /v1/rig/drain`, `GET /v1/rig/volumes`, `POST /v1/rig/volumes/explain`
- `GET /v1/caches`, `GET /v1/caches/dedupe`, `GET|PUT /v1/caches/policy`, `GET /v1/caches/explain/{id}`, `POST /v1/caches/prune`
- `GET /v1/ci/health`, `GET /v1/ci/metrics`, `GET /v1/ci/traces`
- `GET|POST /v1/containers`, `GET /v1/containers/{id}/logs`, `GET /v1/usage`, `GET /v1/stats`
- `GET /v1/rig/hvf/update`, `POST /v1/rig/hvf/update/rollback`, `POST /v1/rig/hvf/link-socket`

Component versions (useful after an app-only update, when services can lag the app):
`SystemService/Ping` → `.components[] | {name, version, state}`.

Explorer and schemas: `https://castlemilk.github.io/micropod/api/`.

### SDKs
- **TypeScript:** `npm i @micropod/sdk` (`createMicropodClient("http://127.0.0.1:45454")`, `Sandbox.start({...})`)
- **Go:** `github.com/castlemilk/micropod/sdk/go`
- **Swift:** `MicropodSDK` (SwiftPM)

## Gotchas
- **API security:** `:45454` listens on loopback only. Owner-only changes (`docker_socket`, `default_limits`, host
  shares and grants) are accepted only on the Unix socket `~/.micropod/api.sock`.
- **Sandbox `micropod.json`:** a repository's `micropod.json` that grants host access is refused until
  `micropod sandbox trust`; any edit revokes the trust.
- **Updates:** an app-only (Sparkle) update does not restart launchd-owned services or activate a new engine payload;
  `micropod update status` and `Ping` components show what lags. See `docs/update-system.md` in the repository.
