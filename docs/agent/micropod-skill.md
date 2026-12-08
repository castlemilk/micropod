# Micropod agent skills

The skills live in [`plugins/micropod/skills/`](../../plugins/micropod/skills/) and ship inside the Claude Code plugin:

| Skill | For |
| --- | --- |
| [`micropod`](../../plugins/micropod/skills/micropod/SKILL.md) | the engine, the MCP server (84 tools), the Connect and REST API, and the CLI |
| [`micropod-setup`](../../plugins/micropod/skills/micropod-setup/SKILL.md) | installing, sizing, Docker wiring, MCP registration, updates |
| [`micropod-container-optimizer`](../../plugins/micropod/skills/micropod-container-optimizer/SKILL.md) | Dockerfiles, compose, Testcontainers, mounts, `linux/amd64` |
| [`micropod-cache-optimizer`](../../plugins/micropod/skills/micropod-cache-optimizer/SKILL.md) | dependency and build cache audits |

[AGENTS.md](../../AGENTS.md) at the repository root is the agent quick reference: which commands are safe, which
interrupt work, what needs the owner's approval, and the MCP tools by task with their CLI equivalents.

## Install routes

- **Claude Code plugin** — this repository is a plugin marketplace:
  ```
  /plugin marketplace add castlemilk/micropod
  /plugin install micropod@micropod
  ```
  The plugin registers the `micropod` MCP server (`micropod-mcp`) and adds the skills.
- **`npx skills add castlemilk/micropod`** — installs the four skills for Claude Code, Cursor, Codex and
  Antigravity.
- **`scripts/install.sh`** — installs Micropod.app and the `micropod` and `micropod-mcp` links. Run from a checkout,
  it also copies the `micropod` skill to `~/.claude/skills/micropod`. The copy does not update with the app: copy
  `plugins/micropod/skills/micropod/` again after an update.
- **Any agent** — copy a skill directory into the agent's skills directory and register the MCP server with
  `command: micropod-mcp` (`~/.local/bin/micropod-mcp`).
