# Micropod Documentation

Plain-Markdown index of Micropod's documentation for macOS Apple Silicon (`arm64`, macOS 26+).

- **Single-file complete handbook (for LLM ingestion):** [llms-full.txt](../llms-full.txt)
- **Structured LLM index:** [llms.txt](../llms.txt)
- **Installing & First 5 Minutes:** [getting-started.md](./getting-started.md)
- **Full Docker Desktop Replacement (CLI, Compose v2, Testcontainers, kind, networking):** [docker-replacement.md](./docker-replacement.md)
- **BuildKit & `docker buildx` (cache mounts, secrets, SSH, multi-arch, exporters):** [buildkit.md](./buildkit.md)
- **AI Agents, MCP Server & `npx skills`:** [ai-agents.md](./ai-agents.md)
- **API Explorer & Schemas:** [OpenAPI JSON](../api/openapi.json) · [MCP Tools JSON](../api/mcp-tools.json) · [API Explorer](../api/)
- **Benchmarks & Blog:** [Benchmarks](../benchmarks/) · [Engineering Blog](../blog/)

## Essential Commands

```bash
# Install
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash
# Headless CI rig install
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash -s -- --headless

# Bootstrap & size
micropod setup --cpus 8 --memory-mib 16384 --docker --use --autostart
micropod machine resize --disk 64g --restart

# Full Docker + BuildKit + Compose v2 replacement
micropod docker cli install
micropod docker install --use
micropod machine link-socket
docker run --rm alpine:3.20 uname -a
docker build -t myapp:dev .
docker buildx build --platform linux/arm64,linux/amd64 --push -t ghcr.io/org/myapp:latest .
docker compose up -d --wait

# Sandboxes & persistent Linux VMs
micropod sandbox run -v "$PWD:/src:ro" -w /src golang:1.24 -- go test ./...
micropod vm create devbox ubuntu:24.04 --disk 16 && micropod vm shell devbox

# Caches, observability & flamecharts
micropod cache status
micropod telemetry proxy
micropod telemetry ebpf capture --seconds 5 --cpu-profile
micropod telemetry flamegraph --target vmm --seconds 5 -o vmm-cpu.html

# AI agents
npx skills add castlemilk/micropod
claude mcp add micropod -- "$HOME/.local/bin/micropod-mcp"
```
