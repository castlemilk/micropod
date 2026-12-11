# AI-Friendly Documentation, MCP Server & Agent Skills

Micropod is designed to be operated cleanly by AI coding agents (Claude Code, Cursor, OpenAI Codex, Antigravity, Windsurf, and custom MCP clients).

---

## 1. Plain-Markdown Endpoints (`llms.txt`)

| Endpoint | Purpose |
| --- | --- |
| `https://castlemilk.github.io/micropod/llms.txt` | Structured `llmstxt.org` index of capabilities, quickstart, safety rules, and doc links |
| `https://castlemilk.github.io/micropod/llms-full.txt` | Complete single-file Markdown handbook for LLM context windows |
| `https://castlemilk.github.io/micropod/docs/getting-started.md` | Install options (`curl`, `brew`, DMG, headless), quickstart, UI & troubleshooting |
| `https://castlemilk.github.io/micropod/docs/docker-replacement.md` | Zero-Docker-Inc. CLI, Compose v2, Testcontainers, `kind`, networking, parity matrix |
| `https://castlemilk.github.io/micropod/docs/buildkit.md` | Embedded BuildKit v0.34.1, `docker buildx`, cache mounts, secrets, SSH, multi-arch |
| `https://castlemilk.github.io/micropod/api/openapi.json` | Machine-readable OpenAPI 3.1 REST specification |
| `https://castlemilk.github.io/micropod/api/mcp-tools.json` | Full JSON Schema catalog of Micropod's 80+ MCP tools |

---

## 2. Quick Setup: Skills & `micropod-mcp`

### Install the 4-Skill Library

```bash
npx skills add castlemilk/micropod
```

| Skill | Focus |
| --- | --- |
| `micropod` | Containers, Compose, sandboxes, persistent VMs, MCP tools, Connect/gRPC & REST APIs |
| `micropod-setup` | Installing, sizing HVF, wiring Docker/BuildKit/Testcontainers, MCP registration, storage migration, updates |
| `micropod-container-optimizer` | Auditing Dockerfiles, BuildKit cache mounts, Compose DAGs, Testcontainers, Virtio-FS mounts, `linux/amd64` |
| `micropod-cache-optimizer` | Read-only audits of `caches.ext4`, L0 dedupe, `depproxy`, BuildKit cache, and dry-run eviction reports |

### Register the Native STDIO MCP Server (`micropod-mcp`)

Installed at `~/.local/bin/micropod-mcp` with **80+ tools** across containers, HVF engine, extra volumes, caches, BuildKit, images, Compose, sandboxes, telemetry, and updates:

- **Claude Code** (or load repo plugin `plugins/micropod` for skills + `.mcp.json` together):
  ```bash
  claude mcp add micropod -- "$HOME/.local/bin/micropod-mcp"
  ```
- **Cursor (`.cursor/mcp.json`), Antigravity, Windsurf & generic MCP JSON:**
  ```json
  {
    "mcpServers": {
      "micropod": {
        "command": "/Users/<your-username>/.local/bin/micropod-mcp"
      }
    }
  }
  ```
- **OpenAI Codex (`~/.codex/config.toml`):**
  ```toml
  [mcp_servers.micropod]
  command = "/Users/<your-username>/.local/bin/micropod-mcp"
  ```

---

## 3. Safety Guardrails for Autonomous Agents

- **Always safe (read-only):** `micropod status`, `doctor`, `df --json`, `machine status|resources|capacity|disk|top|logs`, `docker status`, `cache status|ls|explain|policy`, `build-cache stats`, `telemetry health|issues|metrics|ebpf status|proxy`, `update status|check`, and any `--dry-run`.
- **Disruptive (interrupts running containers — confirm first):** `machine stop|restart`, `machine resize --restart --force`, `update apply --disruptive`, `update hvf apply|rollback --force`.
- **Never:** delete `~/.micropod`, uninstall/shadow another container runtime unasked, or assume bind mounts outside `$HOME` work without an extra volume grant.

---

## 4. Isolated Micro-VM Sandboxes for Agent Code Execution

Prefer `micropod sandbox run` when executing generated code or untrusted repositories (dedicated Linux kernel on HVF, rootfs discarded on exit; see [Benchmarks](https://castlemilk.github.io/micropod/benchmarks/) for measured launch and checkpoint timings):

```bash
# Offline execution with a read-only repo mount
micropod sandbox run -v "$PWD:/repo:ro" -w /repo python:3.12 -- pytest

# Network-allowlisted sandbox with host-side TLS secret substitution (keys stay on macOS)
micropod sandbox run --allow-net --allow-host api.anthropic.com \
  --secret ANTHROPIC_API_KEY=ANTHROPIC_API_KEY@api.anthropic.com \
  ghcr.io/org/agent-runner:latest -- ./run-task.sh

# Pre-warm a dependency checkpoint and fork it over APFS CoW
micropod sandbox checkpoint create warm-node --allow-net node:22 -- npm ci
micropod sandbox run --from warm-node -- npm test
```

---

## 5. Direct Programmatic APIs (Connect/gRPC & REST)

All 12 Connect/gRPC services (`ContainerService`, `ImageService`, `VolumeService`, `NetworkService`, `ComposeService`, `SystemService`, `MachineService`, `SandboxService`, `CacheService`, `RigService`, `TelemetryService`, `K8sService`) and REST `/v1/*` routes listen on `~/.micropod/api.sock` (and `http://127.0.0.1:45454`):

```bash
curl -s --unix-socket ~/.micropod/api.sock http://localhost/v1/rig/health
curl -s --unix-socket ~/.micropod/api.sock -X POST -H 'Content-Type: application/json' -d '{}' \
  http://localhost/api/micropod.v1.SystemService/Ping
```

Explore full schemas at `https://castlemilk.github.io/micropod/api/`.
