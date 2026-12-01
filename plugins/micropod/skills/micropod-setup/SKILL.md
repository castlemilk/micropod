---
name: micropod-setup
description: Install, onboard, configure, troubleshoot, and upgrade Micropod on macOS Apple Silicon. Use when setting up Micropod on a developer Mac or headless Mac mini CI runner, wiring Docker CLI/Compose/Buildx/Testcontainers, registering the 75-tool micropod MCP server in AI editors, migrating storage to an external APFS drive, integrating Cuttlefish runner fleets, or managing signed Ed25519 self-updates and HVF rollbacks.
---

# Micropod Setup & Onboarding

Follow this structured runbook to take a fresh or existing macOS Apple Silicon machine from zero to a verified, production-ready Micropod environment.

## Step 1: Preflight Environment Check

Run read-only checks first to detect OS compatibility, architecture, free disk space, and conflicting container runtimes:

```bash
uname -m                                  # Must be arm64 (Apple Silicon)
sw_vers                                   # macOS 26+ required for Hypervisor.framework features
df -h / "$HOME"                           # Recommend >= 40 GiB free (64 GiB OS + 32 GiB cache sparse disks)
command -v micropod micropod-mcp docker || true
ls -la ~/.micropod /var/run/docker.sock 2>/dev/null || true
docker context ls 2>/dev/null || true
env | grep -E '^(DOCKER_HOST|DOCKER_CONTEXT|MICROPOD_)' || true
```

Check for common preflight traps:
- **`DOCKER_HOST` or `DOCKER_CONTEXT` exported in shell profile** (`~/.zshrc`): overrides `docker context use micropod` silently. Note it so you can remove or switch it in Step 4.
- **Conflicting `/var/run/docker.sock`** owned by Docker Desktop, OrbStack, or Colima: do not blindly overwrite while another runtime is running; use `micropod docker install --use` (context-based) first, and only relink `/var/run/docker.sock` if tools ignore Docker contexts.
- **Low internal disk space (< 30 GiB free)**: plan to relocate runtime storage to an external APFS SSD in Step 6 (`micropod storage volumes`).

## Step 2: Choose an Installation Profile

Pick the profile that matches the host:

| Profile | Best for | Install Command |
|---|---|---|
| **A. Desktop Developer Mac** | Interactive work, menu-bar monitor, SwiftUI dashboard, Sparkle GUI updates | Download signed `Micropod.dmg` from Releases (`https://github.com/castlemilk/micropod/releases/latest/download/Micropod.dmg`), drag to `/Applications`, launch `Micropod.app`. |
| **B. CLI / Scripted Install** | Terminal-first dev setup, dotfiles, reproducible onboarding | `curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh \| sh` |
| **C. Headless Mac Mini / CI Rig** | Self-hosted GitHub Actions runners, SSH-managed hosts, no GUI session | Run `install.sh` then `micropod setup --headless` (installs LaunchAgents for HVF + API daemon, symlinks CLI/MCP, selects Docker context, primes sandbox kernel). |
| **D. Cuttlefish Managed Runner Fleet** | Fleet-orchestrated GitHub runners with drain-safe upgrades | `cuttle setup` followed by `cuttle micropod install` (Cuttlefish fetches and verifies its pinned Micropod version). |

Both `Micropod.dmg` and `install.sh` bundle the full runtime (`micropod`, `micropod-mcp`, `micropod-api`, `micropod-vmm`, `vmlinux-hvf`, `mp-hvf-init.cpio`, compressed `hvf-base-disk.ext4.zst`, e2fsprogs, and guest tools) and verify the Ed25519-signed `release-manifest.json` — zero Homebrew or secondary downloads needed.

## Step 3: Bootstrap & Size the Shared HVF Machine

Preview what setup will create without changing anything:
```bash
micropod setup --dry-run
```

Then run setup tailored to the host's hardware:

| Host RAM | Recommended `--cpus` | Recommended `--memory-mib` | `--disk-size` | `--cache-disk-size` |
|---|---|---|---|---|
| 16–24 GB MacBook | `4`–`6` | `8192` | `64g` | `32g` |
| 32–48 GB Workstation | `8`–`10` | `16384` | `96g` | `48g` |
| 64–128 GB Mac Studio / CI Rig | `12`–`16` | `32768`–`49152` | `128g` | `64g` |

*(Both `--disk-size` and `--cache-disk-size` are sparse APFS ext4 images — they only consume host blocks actually written, and can be grown offline later via `micropod machine disk grow --os <size> --cache <size>`, never shrunk.)*

### Desktop / Dev Onboarding
```bash
micropod setup \
  --cpus 8 --memory-mib 16384 \
  --disk-size 96g --cache-disk-size 48g \
  --docker --use --autostart
```

### Headless CI Rig Onboarding
```bash
micropod setup --headless \
  --cpus 16 --memory-mib 49152 \
  --disk-size 128g --cache-disk-size 64g
```
`--headless` automatically implies `--autostart`, `--docker`, `--use`, installs the `com.skunkworq.micropod.api` LaunchAgent, refreshes `~/.local/bin/{micropod,micropod-mcp}` symlinks, and primes the standalone sandbox kernel.

Ensure `~/.local/bin` is on `PATH` in `~/.zshrc` (or `~/.zprofile` for non-interactive SSH):
```bash
export PATH="$HOME/.local/bin:$PATH"
```

## Step 4: Wire Docker CLI, BuildKit, Testcontainers & Runners

Verify Docker context and plugins:
```bash
micropod docker status --json
```
Read every `note:` line returned — it explicitly detects shell `DOCKER_HOST`/`DOCKER_CONTEXT` overrides, missing `docker-compose` or `docker-buildx` plugins, credential helper PATH issues, or a stopped machine.

If you need `/var/run/docker.sock` for legacy tools or Testcontainers clients that ignore Docker contexts:
```bash
# Link canonical ~/.micropod/docker.sock -> HVF docker.sock
micropod machine link-socket

# Print (does not execute) the sudo command to link /var/run/docker.sock
micropod docker install --use --system-socket
```
For Testcontainers suites, pre-pull Ryuk once so the first test run is fast:
```bash
docker pull testcontainers/ryuk:0.13.0
```

For **GitHub Actions CI rigs** running untrusted fork PRs alongside trusted main-branch jobs, apply a safe baseline cache & socket policy:
```bash
# Inspect current policy first
micropod cache policy show

# Recommended CI rig hardening:
# - default-trust untrusted: unlabeled containers only read caches via CoW overlayfs
# - docker-socket any: containers binding docker.sock receive isolated family-scoped sockets
# - share-l0 on: fleet-wide deduplication for content-verified gomod/npm/pnpm stores
# - max-bytes / max-age-days / min-free-bytes: bounded janitor eviction
micropod cache policy \
  --default-trust untrusted \
  --docker-socket any \
  --share-l0 on \
  --max-bytes 40g \
  --max-age-days 21 \
  --min-free-bytes 4g
```
For **single-developer laptops** (all local builds trusted), keep `--default-trust trusted` so local runs warm the shared caches automatically, and optionally set `--default-limits none` so containers without explicit CPU/memory flags can use the full HVF VM instead of the 1 CPU / 1 GiB job default.

## Step 5: Configure AI Agents (MCP Server + Skill Library)

1. **Install the Micropod skill library across agents:**
   ```bash
   npx skills add castlemilk/micropod
   ```
   *(Or install globally non-interactively: `npx skills add castlemilk/micropod -g -y`.)*

2. **Register the 75-tool `micropod-mcp` server** in the user's client:
   - **Claude Code:** `claude mcp add micropod -- "$HOME/.local/bin/micropod-mcp"` (or install the repo plugin `plugins/micropod`)
   - **Cursor / Windsurf / Antigravity / generic MCP JSON:**
     ```json
     {
       "mcpServers": {
         "micropod": {
           "command": "/Users/<user>/.local/bin/micropod-mcp"
         }
       }
     }
     ```
   - **Verify MCP starts cleanly:**
     ```bash
     printf '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"check","version":"1.0"}}}\n' \
       | ~/.local/bin/micropod-mcp | head -c 300
     ```

## Step 6: Optional Storage & Observability Setup

### Move Data to an External APFS SSD (or Create a Low-Indexing Dev Volume)
```bash
micropod storage volumes                              # List candidate APFS drives
micropod storage set /Volumes/FastSSD/micropod --migrate
micropod storage show
# Once verified working:
micropod storage remove-old

# Optional: create a Spotlight-excluded APFS volume for repos & caches
micropod storage dev-volume help
```

### Enable Observability (`~/.micropod/observability.yaml`)
```bash
micropod telemetry init
micropod telemetry enable prometheus
micropod telemetry show
micropod telemetry validate
```

## Step 7: Self-Updating & Rollback Playbook

Every release publishes an Ed25519-signed `release-manifest.json` + `.sig` pinning exact SHA-256 digests for host binaries and HVF payloads.

- **Desktop Macs:** Sparkle handles GUI updates (`micropod update check`, `micropod update apply`, `micropod update auto on --idle-after 300`).
- **Standalone CLI:** `micropod update cli` (rollback: `micropod update cli --rollback`).
- **Headless / Cuttlefish Rigs (zero-surprise two-phase upgrade):**
  ```bash
  # 1. Stage offline while jobs keep running (verifies Ed25519 + SHA-256 + unpacks)
  micropod update stage

  # 2. Apply atomically (Cuttlefish drains jobs first and passes --already-drained)
  micropod update apply --disruptive --already-drained

  # 3. Verify health; roll back HVF payload immediately if needed
  micropod update hvf status
  micropod update hvf rollback --previous --force
  ```
- **Recover an interrupted rig upgrade:** `micropod update recover --rig`

## Step 8: Onboarding Verification Checklist

Run every check and report a clear pass/fail summary to the user:

```bash
micropod status
micropod machine capacity
micropod cache status
micropod docker status
curl -s --unix-socket ~/.micropod/api.sock http://localhost/v1/rig/health
docker run --rm alpine:3.20 uname -a
```

**Done criteria:**
- `micropod status` reports HVF machine `running`, API daemon healthy, autostart enabled (if requested).
- `micropod cache status` shows `caches.ext4` mounted and healthy (no `sharedCachesOffReason`).
- `docker run --rm alpine:3.20 uname -a` exits 0 on `aarch64` Linux.
- `micropod-mcp` responds to JSON-RPC `initialize` (if agent setup requested).
- If any check fails, run `micropod doctor` and `micropod machine logs -n 100` to pinpoint the exact failure before retrying.
