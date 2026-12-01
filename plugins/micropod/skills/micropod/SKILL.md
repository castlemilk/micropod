---
name: micropod
description: Drive the Micropod Apple Silicon container engine via its 75-tool MCP server, 12 Connect/gRPC services, REST /v1 API, Docker Engine socket, and CLI. Covers the shared HVF Linux engine, isolated VM sandboxes, GitHub Actions runners (Testcontainers/Ryuk + Cuttlefish), 15-tool persistent caches, unified HVF Prometheus/OTLP telemetry, and signed self-updates. Routes to specialized companion skills for setup/onboarding (`micropod-setup`), container optimization (`micropod-container-optimizer`), and cache auditing/options reporting (`micropod-cache-optimizer`).
---

# Micropod

Micropod is a rootless, Apple Silicon container engine built on a Rust Hypervisor.framework VMM (`micropod-vmm`), containerd 2.2, Virtio-FS, and persistent `caches.ext4` dependency caches.

## Skill Library Routing

Install the complete library with `npx skills add castlemilk/micropod` (or pick a single skill with `--skill <name>`):

| Skill | Use when the user asks to… |
|---|---|
| **`micropod`** (this skill) | Run containers/sandboxes/compose stacks, call MCP/Connect/REST/SDK APIs, inspect status, or manage lifecycles. |
| **`micropod-setup`** | Install or onboard Micropod on a desktop Mac or headless CI rig, wire Docker CLI/Buildx/Testcontainers, register `micropod-mcp`, move storage to external APFS, configure Cuttlefish, or manage signed self-updates and rollback. |
| **`micropod-container-optimizer`** | Audit or speed up Dockerfiles, Compose stacks, Testcontainers suites, GitHub runner jobs, Virtio-FS mounts, `linux/amd64` vs `linux/arm64` emulation, BuildKit cache mounts, or sandbox vs shared-engine placement. |
| **`micropod-cache-optimizer`** | Audit live cache utilization across `caches.ext4`, BuildKit, build-context cache, SharedFS, images/volumes; diagnose cache skips (`cache explain`) and Go build duplication (`cache dedupe`); generate a ranked Options Report and observability recommendations. |

## Four Core Pillars

1. **Shared HVF Engine (`hvf`, default on fresh installs)** — One shared Linux VM (`micropod-vmm` + containerd 2.2) backing Docker CLI, Compose, BuildKit, and `micropod` CLI. Measured on Apple M5 Max: 271 ms cold boot, ~7 MiB guest RAM per idle container, 1,000 live containers with 0 errors, 6.98 µs Virtio-FS readdir, 11.4 GiB/s published TCP, 0.2 ms capacity RPC.
2. **Isolated VM Sandboxes (`sandbox`)** — Dedicated micro-VM per run for untrusted code or autonomous agents. Offline by default; `--allow-net` + `--allow-host` enforces host-side egress allowlists; `--secret NAME=ENV@host` performs host-side TLS secret substitution so raw credentials never enter the guest; checkpoints fork over APFS CoW in 10.7 ms median.
3. **GitHub Actions Runners & Testcontainers** — Full Docker Engine API over Unix socket (`~/.micropod/docker.sock` / `<hvf-root>/run/docker.sock`), delegated family sockets (`docker_socket: any`), real Testcontainers + Ryuk 0.13.0 support (863 ms Postgres ready), CRI CPU weights for stable starts under 32-way compile load, and Cuttlefish drain-aware upgrades.
4. **15-Tool Persistent Caches (`caches.ext4`)** — Automatic mounts & env injection for `gomod`, `gobuild`, `npm`, `pnpm`, `yarn`, `yarnberry`, `pip`, `uv`, `cargo`, `corepack`, `maven`, `gradle`, `bun`, `sccache`, and `playwright`. Features L0 content-hash-verified sharing (`gomod`, `npm`, `pnpm`), POSIX default ACLs, volatile overlayfs CoW views for untrusted PRs, and a crash fence (`.dirty`, `.meta/clean-stop`, `.trash`).

## Programmatic Surfaces (Best First)

| Surface | Endpoint / Binary | Best for |
|---|---|---|
| **MCP server (75 tools)** | `micropod-mcp` (STDIO JSON-RPC 2.0, `~/.local/bin/micropod-mcp`) | AI coding agents (Claude Code, Cursor, Codex, Antigravity) |
| **Connect / gRPC API (12 services)** | `unix://~/.micropod/api.sock` or `http://127.0.0.1:45454/api/micropod.v1.<Service>/<Method>` | Typed SDKs (Go, TypeScript, Swift), streaming logs/pulls |
| **REST facade (70 routes)** | `unix://~/.micropod/api.sock` or `http://127.0.0.1:45454/v1/*` | Scripts, curl health/metrics/cache checks, SSE logs |
| **Docker Engine API** | `unix://~/.micropod/docker.sock` (linked to HVF `run/docker.sock`) | Stock `docker`, Compose, Buildx, Testcontainers, GitHub runners |
| **CLI** | `micropod` (`~/.local/bin/micropod`) | Interactive ops, setup, cache auditing, updates |

Quick liveness probe:
```bash
curl -s --unix-socket ~/.micropod/api.sock http://localhost/health   # {"status":"ok"}
micropod status --json
```

## MCP Server (75 Tools)

Client config (`~/.claude.json`, `.mcp.json`, Cursor, Antigravity):
```json
{
  "mcpServers": {
    "micropod": { "command": "micropod-mcp" }
  }
}
```
Use `"$HOME/.local/bin/micropod-mcp"` if `~/.local/bin` is not in the client's `PATH`.

Tool inventory by domain:
- **Containers (11):** `list_containers`, `run`, `start`, `stop`, `restart`, `kill`, `delete`, `inspect`, `exec`, `logs`, `stats`
- **HVF Machine & Rig (12):** `rig_health`, `machine_status`, `machine_control`, `list_machines`, `machine_stats`, `machine_logs`, `engine_stats`, `runtime_mode`, `runtimes`, `runtime_set_default`, `runtime_update`, `runtime_status` (`runtime_manage`)
- **Caches (9):** `cache_status` (includes live `metrics`, `sealed` Go store & `evictions.shortfall`), `cache_ls`, `cache_explain`, `cache_dedupe`, `cache_policy`, `cache_policy_set`, `cache_prune`, `build_cache_stats`, `df`
- **Sandboxes (8):** `sandbox_run`, `sandbox_status`, `sandbox_exec`, `sandbox_files`, `sandbox_checkpoint`, `sandbox_checkpoints`, `sandbox_checkpoint_create`, `sandbox_checkpoint_delete`
- **Images, Volumes, Networks, Compose (11):** `list_images`, `pull`, `push`, `list_volumes`, `volume_policy`, `volume_policy_set`, `list_networks`, `compose_up`, `compose_down`, `compose_ps`, `status`
- **SharedFS (5):** `share_mount`, `share_unmount`, `share_list`, `share_sync`, `share_gc`
- **Telemetry & Metrics (4):** `telemetry_health`, `telemetry_issues`, `telemetry_traces`, `metrics_history`
- **Updates (6):** `update_status`, `update_check`, `update_apply`, `update_hvf_status`, `update_hvf_apply`, `update_hvf_rollback`
- **Kubernetes opt-in (8):** `k8s_enable`, `k8s_disable`, `k8s_up`, `k8s_down`, `k8s_status`, `k8s_kubeconfig`, `k8s_load_image`, `k8s_images`

## Essential CLI Workflows

### Shared HVF Engine
```bash
micropod machine start
micropod machine status --json
micropod machine capacity --json       # CPU, mem, PSI pressure, container families, headroom
micropod machine top --families        # live per-container/family CPU, mem, IO, sparklines
micropod machine disk --json           # OS disk + caches.ext4 virtual vs sparse host bytes
micropod machine logs -n 100
```

### Containers & Dependency Caches
```bash
# Default: all enabled tools attach under default scope
micropod run --runtime hvf golang:1.24 -- go test ./...

# Narrow tools or isolate scope per container
micropod run --runtime hvf --cache go,npm --cache-scope ci-backend node:22 -- npm test
micropod run --runtime hvf --cache off alpine:3.20 -- echo clean

# Cache diagnostics & safe dry-run prune
micropod cache status
micropod cache ls
micropod cache explain <container>
micropod cache dedupe --buckets 32
micropod cache prune --max-bytes 16g --dry-run
```

### Isolated VM Sandboxes
```bash
# Offline disposable sandbox (rootfs discarded on exit)
micropod sandbox run node:22 -- node -e 'console.log(1)'

# Read-only copy-on-write host mount (host untouched unless :rw + --allow-host-writes)
micropod sandbox run --mount ./src:/workspace python:3.12 -- python /workspace/test.py

# Scoped egress + host-side TLS secret substitution (raw secret never enters VM)
micropod sandbox run --allow-net --allow-host api.github.com \
  --secret GITHUB_TOKEN=GH_TOKEN@api.github.com \
  ghcr.io/org/agent:latest -- sh -c 'curl -H "Authorization: Bearer $GITHUB_TOKEN" https://api.github.com/user'

# Warm APFS CoW checkpoints (~10.7 ms fork)
micropod sandbox checkpoint create warm-py --allow-net python:3.12 -- pip install pytest
micropod sandbox run --from warm-py -- pytest
```

### Telemetry, Disk Usage & On-Demand Tracing (HVF-Native)
```bash
micropod df [--json]                           # HVF images, containers, volumes, BuildKit, caches.ext4 & host APFS disks
micropod telemetry health                      # Auto-resolves running shared HVF engine (no CI worker required)
micropod telemetry issues                      # Surfaces Docker API errors, Virtio-FS, Ryuk & actionable cache skips
micropod telemetry metrics --format prometheus # Unified VMM + HVF caches + APFS disks + sealed Go + depproxy
micropod telemetry trace enable                # Zero overhead when off; toggles live on vmm-telemetry.sock
micropod telemetry trace dump --summary
micropod telemetry trace disable
```

## Connect / gRPC Services (12) & REST Endpoints (69)

Services mounted under `/api/micropod.v1.<Service>/<Method>`:
`ContainerService`, `ImageService`, `VolumeService`, `NetworkService`, `ComposeService`, `SystemService`, `MachineService`, `SandboxService`, `CacheService`, `RigService`, `TelemetryService`, `K8sService`.

Key REST endpoints (send `-H 'Content-Type: application/json'` on every `POST`/`PUT`, even with empty body, or the server returns `415`):
- `GET /health`, `GET /metrics`
- `GET /v1/rig/health`, `GET /v1/rig/capacity`, `GET|PUT /v1/rig/mode`
- `GET /v1/caches`, `GET /v1/caches/dedupe`, `GET|PUT /v1/caches/policy`, `GET /v1/caches/explain/{id}`, `POST /v1/caches/prune`
- `GET /v1/ci/health`, `GET /v1/ci/metrics`, `GET /v1/ci/traces`, `POST /v1/ci/tracing/{enable,disable}`
- `GET /v1/containers`, `POST /v1/containers`, `GET /v1/containers/{id}/logs`, `GET /v1/usage`, `GET /v1/stats`
- `GET /v1/rig/hvf/update`, `POST /v1/rig/hvf/update/rollback`, `POST /v1/rig/hvf/link-socket`

Full interactive explorer & schemas: `https://castlemilk.github.io/micropod/api/`

### SDKs
- **TypeScript:** `npm i @micropod/sdk` (`createMicropodClient("http://127.0.0.1:45454")`, plus `Sandbox.start({...})` for long-lived sandboxes)
- **Go:** `github.com/castlemilk/micropod/sdk/go` (`micropod.NewClient("http://127.0.0.1:45454/api", micropod.WithConnectOptions(connect.WithProtoJSON()))`)
- **Swift:** `MicropodSDK` SwiftPM package (`MicropodClient(baseURL:)`)

## Operational Gotchas
- **API security:** `:45454` binds loopback only, refuses non-loopback `Host` / foreign `Origin`, and rejects `POST`/`PUT` without a JSON/Connect/gRPC `Content-Type`. Prefer `unix://~/.micropod/api.sock` for local scripts and owner-only policy changes (`docker_socket`, `default_limits` require the owner's Unix socket).
- **Bind mount root:** HVF bind mounts resolve under the machine's configured workspace (`$HOME` by default; change with `micropod machine install --workspace <dir>`).
- **Sandbox `micropod.json` trust:** A repo's `micropod.json` that grants host access (mounts, ports, `allow_net`, secrets) is refused until reviewed and trusted via `micropod sandbox trust`; any edit revokes trust automatically.
- **Destructive prune safety:** `cache_prune` over MCP/REST defaults to dry-run (`apply: true` required to evict), whereas CLI `micropod cache prune` evicts unless `--dry-run` is passed — always pass `--dry-run` first when auditing!
