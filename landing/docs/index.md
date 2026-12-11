# Micropod Documentation

Plain-Markdown index of Micropod's documentation for macOS Apple Silicon (`arm64`, macOS 26+).

- **Complete single-file handbook (for LLM context):** [llms-full.txt](../llms-full.txt)
- **Structured LLM index:** [llms.txt](../llms.txt)
- **Install, Quickstart, UI & Troubleshooting:** [getting-started.md](./getting-started.md)
- **Full Docker Replacement (CLI, Compose v2, Testcontainers, `kind`):** [docker-replacement.md](./docker-replacement.md)
- **BuildKit & `docker buildx`:** [buildkit.md](./buildkit.md)
- **AI Agents, MCP Server & Skills:** [ai-agents.md](./ai-agents.md)
- **API Explorer & Schemas:** [OpenAPI JSON](../api/openapi.json) · [MCP Tools JSON](../api/mcp-tools.json) · [API Explorer](../api/)
- **Measured Performance:** [Benchmarks](../benchmarks/) · [Engineering Blog](../blog/)

## Essential Commands

```bash
# Install (Shell / Homebrew / Headless CI)
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash
brew tap castlemilk/micropod https://github.com/castlemilk/micropod && brew install --cask castlemilk/micropod/micropod
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash -s -- --headless

# Bootstrap & run your first container
micropod setup --docker --use --autostart
docker run --rm alpine:3.20 uname -a
docker build -t myapp:dev .
docker compose up -d --wait

# Isolated micro-VM sandbox & persistent Linux VM
micropod sandbox run -v "$PWD:/src:ro" -w /src golang:1.24 -- go test ./...
micropod vm create devbox ubuntu:24.04 --disk 16 && micropod vm shell devbox

# Troubleshooting & AI agents
micropod doctor && micropod telemetry issues
npx skills add castlemilk/micropod
claude mcp add micropod -- "$HOME/.local/bin/micropod-mcp"
```
