# AI-Friendly Documentation, MCP Server & Agent Skills

Micropod is designed to be operated directly by AI coding agents (Claude Code, Cursor, OpenAI Codex, Antigravity, Windsurf, and custom MCP clients) as cleanly as by human engineers.

---

## 1. Machine-Readable Documentation Endpoints (`llms.txt`)

Point any LLM, coding agent, or documentation indexer at these plain-Markdown URLs:

| Endpoint | Purpose |
| --- | --- |
| `https://castlemilk.github.io/micropod/llms.txt` | Structured `llmstxt.org` index of Micropod capabilities, CLI quickstart, safety rules, and doc links |
| `https://castlemilk.github.io/micropod/llms-full.txt` | Complete single-file Markdown manual (install, Docker replacement, BuildKit, caches, VMs, MCP, troubleshooting) |
| `https://castlemilk.github.io/micropod/docs/getting-started.md` | Install, sizing, first 5 minutes, storage relocation, and troubleshooting |
| `https://castlemilk.github.io/micropod/docs/docker-replacement.md` | Zero-Docker-Inc. CLI, Compose v2, Testcontainers, `kind`, networking, parity matrix |
| `https://castlemilk.github.io/micropod/docs/buildkit.md` | BuildKit v0.34.1, `docker buildx`, cache mounts, secrets, SSH, multi-arch, exporters |
| `https://castlemilk.github.io/micropod/docs/ai-agents.md` | MCP server configs, agent skills, safety boundaries, Connect/REST APIs |
| `https://castlemilk.github.io/micropod/api/openapi.json` | Machine-readable OpenAPI 3.1 REST specification |
| `https://castlemilk.github.io/micropod/api/mcp-tools.json` | Full JSON Schema catalog of Micropod's MCP tools |

---

## 2. Installing the Agent Skill Library (`npx skills`)

Micropod ships four purpose-built agent skills under `plugins/micropod/skills/`:

```bash
# Install all four skills across Claude Code, Cursor, Codex, Antigravity, Windsurf
npx skills add castlemilk/micropod

# Install globally without interactive prompts
npx skills add castlemilk/micropod -g -y

# Install a single targeted skill
npx skills add castlemilk/micropod --skill micropod-setup
npx skills add castlemilk/micropod --skill micropod-container-optimizer
npx skills add castlemilk/micropod --skill micropod-cache-optimizer
```

| Skill | When an agent should load it |
| --- | --- |
| `micropod` | Operating containers, Compose, sandboxes, persistent VMs, MCP tools, Connect/gRPC & REST APIs |
| `micropod-setup` | Installing/onboarding a developer Mac or headless CI rig, sizing HVF, wiring Docker/BuildKit/Testcontainers, registering MCP, moving APFS storage, signed self-updates |
| `micropod-container-optimizer` | Speeding up Dockerfiles, BuildKit cache mounts, Compose stacks, Testcontainers, Virtio-FS bind mounts, and `linux/amd64` emulation |
| `micropod-cache-optimizer` | Read-only audits of `caches.ext4`, L0 dedupe, `depproxy` hit rates, HVF `df`, BuildKit cache, and dry-run eviction reports |

---

## 3. Configuring the `micropod-mcp` Server

`micropod-mcp` is a native Swift STDIO JSON-RPC 2.0 MCP server installed at `~/.local/bin/micropod-mcp` (covering **80+ tools** across containers, HVF engine, extra volumes, caches, BuildKit, images, Compose, sandboxes, updates, telemetry, synchronized shares, and Kubernetes).

### Claude Code

```bash
claude mcp add micropod -- "$HOME/.local/bin/micropod-mcp"
```

*(Claude Code users can also load the repo plugin `plugins/micropod` to install all four skills plus `.mcp.json` together.)*

### Cursor (`.cursor/mcp.json`), Windsurf, Antigravity & Generic MCP Clients

```json
{
  "mcpServers": {
    "micropod": {
      "command": "/Users/<your-username>/.local/bin/micropod-mcp"
    }
  }
}
```

### OpenAI Codex (`~/.codex/config.toml`)

```toml
[mcp_servers.micropod]
command = "/Users/<your-username>/.local/bin/micropod-mcp"
```

### Verify `micropod-mcp` starts cleanly

```bash
printf '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"verify","version":"1.0"}}}\n' \
  | ~/.local/bin/micropod-mcp | head -c 300
```

### MCP Tool Families

| Category | Key Tools |
| --- | --- |
| Containers | `list_containers`, `run`, `start`, `stop`, `restart`, `kill`, `delete`, `inspect`, `exec`, `logs`, `stats` |
| HVF Engine & Rig | `machine_status`, `machine_control`, `rig_health`, `rig_drain`, `engine_stats`, `runtime_mode`, `runtimes` |
| Volumes & Grants | `machine_volumes`, `machine_volume_share`, `machine_volume_grant`, `machine_volume_revoke`, `machine_volume_explain` |
| Caches & Build Cache | `cache_status`, `cache_ls`, `cache_explain`, `cache_pressure`, `cache_trim`, `cache_reclaim`, `cache_dedupe`, `cache_policy`, `cache_prune`, `build_cache_stats` |
| Images, Networks & Compose | `list_images`, `pull`, `push`, `list_volumes`, `list_networks`, `df`, `compose_up`, `compose_down`, `compose_ps` |
| Isolated Sandboxes | `sandbox_run`, `sandbox_exec`, `sandbox_files`, `sandbox_status`, `sandbox_checkpoint`, `sandbox_checkpoint_create`, `sandbox_checkpoint_delete` |
| Telemetry & Diagnostics | `telemetry_health`, `telemetry_issues`, `telemetry_traces`, `metrics_history` |
| Signed Updates | `update_status`, `update_check`, `update_apply`, `update_hvf_status`, `update_hvf_apply`, `update_hvf_rollback` |

---

## 4. Safety Guardrails for Autonomous Agents

When an AI agent operates a developer Mac or shared CI rig running Micropod, follow these exact boundaries:

### Always safe (read-only, zero disruption)
- `micropod status`, `micropod doctor`, `micropod df --json`
- `micropod machine status|resources|capacity|disk|top|logs`
- `micropod docker status --json`, `micropod docker cli status --json`
- `micropod cache status|ls|explain|policy`, `micropod build-cache stats`
- `micropod telemetry health|issues|metrics|ebpf status|proxy`
- `micropod update status|check`, `micropod update hvf status`
- Any command with `--dry-run` (and MCP `cache_prune` defaults to dry-run unless `apply: true`).

### Disruptive (interrupts running containers — ask the user first!)
- `micropod machine stop` / `micropod machine restart` (CLI does not block on active containers; MCP `machine_control` refuses unless `force: true`)
- `micropod machine resize --restart --force`
- `micropod update apply --disruptive` / `micropod update hvf apply` / `micropod update hvf rollback --force`

### Hard prohibitions
- **Never** delete `~/.micropod` or files inside it manually.
- **Never** uninstall or overwrite Docker Desktop / OrbStack unless the user explicitly asks.
- **Never** assume `/tmp` or `/Volumes/*` bind mounts work without checking `$HOME` workspace rules or `micropod machine volume ls`.

---

## 5. Running Untrusted Agent Code in Isolated Micro-VMs

AI agents executing generated code, untrusted repositories, or shell commands should prefer `micropod sandbox run` (separate Linux kernel on HVF, 171.7 ms median cold start, discarded rootfs on exit):

```bash
# 1. Offline code execution with read-only repo mount
micropod sandbox run -v "$PWD:/repo:ro" -w /repo python:3.12 -- pytest

# 2. Network-allowlisted agent with host-side TLS secret injection
#    Real API keys stay on macOS; the guest only sees placeholder tokens.
micropod sandbox run \
  --allow-net \
  --allow-host api.anthropic.com \
  --allow-host api.github.com \
  --secret ANTHROPIC_API_KEY=ANTHROPIC_API_KEY@api.anthropic.com \
  --secret GITHUB_TOKEN=GH_TOKEN@api.github.com \
  ghcr.io/org/agent-runner:latest -- ./run-task.sh

# 3. Pre-warm a dependency snapshot and fork it in ~10.7 ms via APFS CoW
micropod sandbox checkpoint create warm-node --allow-net node:22 -- npm ci
micropod sandbox run --from warm-node -- npm test
```

---

## 6. Direct Programmatic APIs (Connect/gRPC & REST)

All control-plane capabilities are also exposed over `~/.micropod/api.sock` (and `http://127.0.0.1:45454`):

```bash
# Health & capacity
curl -s --unix-socket ~/.micropod/api.sock http://localhost/health
curl -s --unix-socket ~/.micropod/api.sock http://localhost/v1/rig/health
curl -s --unix-socket ~/.micropod/api.sock http://localhost/v1/rig/capacity

# Caches & observability
curl -s --unix-socket ~/.micropod/api.sock http://localhost/v1/caches
curl -s --unix-socket ~/.micropod/api.sock http://localhost/v1/ci/metrics

# Connect RPC (always pass Content-Type: application/json on POST)
curl -s --unix-socket ~/.micropod/api.sock \
  -X POST -H 'Content-Type: application/json' -d '{}' \
  http://localhost/api/micropod.v1.SystemService/Ping
```

12 Connect/gRPC services live under `/api/micropod.v1.<Service>/<Method>`: `ContainerService`, `ImageService`, `VolumeService`, `NetworkService`, `ComposeService`, `SystemService`, `MachineService`, `SandboxService`, `CacheService`, `RigService`, `TelemetryService`, and `K8sService`. Interactive schemas live at `https://castlemilk.github.io/micropod/api/`.
