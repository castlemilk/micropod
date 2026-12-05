---
name: micropod-setup
description: Install, onboard, size, configure, troubleshoot, and upgrade Micropod on macOS Apple Silicon. Use when setting up Micropod on a developer Mac or headless Mac mini CI runner, sizing the hvf engine for CI, wiring Docker CLI/Compose/Buildx/Testcontainers, registering the 81-tool micropod MCP server in AI editors, migrating storage to an external APFS drive, integrating Cuttlefish runner fleets, or managing signed Ed25519 self-updates and HVF rollbacks.
---

# Micropod Setup & Onboarding

Follow this structured runbook to take a fresh or existing macOS Apple Silicon machine from zero to a verified, production-ready Micropod environment.

## Step 1: Preflight Environment Check

Run read-only checks first to detect OS compatibility, architecture, free disk space, and conflicting container runtimes:

```bash
uname -m                                  # Must be arm64 (Apple Silicon)
sw_vers                                   # macOS 26+ required for Hypervisor.framework features
df -h / "$HOME"                           # Room for the sparse disks as they fill (a CI rig: 128 GiB OS + 64-128 GiB cache)
command -v micropod micropod-mcp docker || true
ls -la ~/.micropod /var/run/docker.sock 2>/dev/null || true
docker context ls 2>/dev/null || true
env | grep -E '^(DOCKER_HOST|DOCKER_CONTEXT|MICROPOD_)' || true
```

Check for common preflight traps:
- **`DOCKER_HOST` or `DOCKER_CONTEXT` exported in shell profile** (`~/.zshrc`): overrides `docker context use micropod` silently. Note it so you can remove or switch it in Step 4.
- **Conflicting `/var/run/docker.sock`** owned by Docker Desktop, OrbStack, or Colima: do not blindly overwrite while another runtime is running; use `micropod docker install --use` (context-based) first, and only relink `/var/run/docker.sock` if tools ignore Docker contexts.
- **Low internal disk space (< 30 GiB free)**: plan to relocate runtime storage to an external APFS SSD in Step 6 (`micropod storage volumes`).
- **A Mac meant to run only Micropod** (the owner's Gamma Macs and Cuttlefish rigs): report, do not fix, anything that still points at another runtime: contexts other than `micropod` and `default` in `docker context ls`, `~/.docker/cli-plugins/*` or `docker-credential-*` links into `/Applications/Docker.app` or `OrbStack.app` (buildx, compose and the `credsStore` break when that app goes), `/var/run/docker.sock` naming another socket, a shell profile that sources `~/.orbstack/shell/init.zsh` or sets `DOCKER_HOST`, and `brew list --cask` entries `orbstack`, `docker-desktop`, `rancher` or formulae `colima`, `lima`. Removing them is the owner's call; the order that keeps buildx, compose and credentials working is in `docs/operating.md`, "A Mac whose only engine is Micropod". Never start or select another runtime to get past a Micropod error.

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

A new machine gets 4 vCPUs, 4 GiB of memory, a 4 GiB OS disk and a 32 GiB cache disk. That is too small for CI:
images, containers, volumes and BuildKit's cache all live on the OS disk. Setup clones the bundled base disk at its own
size (4 GiB); `--disk-size` applies only to a disk made from an OCI image (`--disk-image`). So set vCPUs and memory
at setup, then grow the disks with `micropod machine resize`.

Leave macOS about 2 cores and about 30% of its memory, within the bound `micropod machine resources` shows (the Mac's
memory less a quarter of it, at least 8 GiB):

| This Mac | `--cpus` | memory (`--memory-mib`) | disks for CI |
|---|---|---|---|
| 10 cores, 16 GB | `8` | 8 GiB (`8192`) | OS 64 GiB, cache 32 GiB |
| 12 cores, 32 GB | `10` | 22 GiB (`22528`) | OS 128 GiB, cache 64 GiB |
| 14 cores, 64 GB | `12` | 44 GiB (`45056`) | OS 128 GiB, cache 128 GiB |
| 18 cores, 128 GB | `16` | 88 GiB (`90112`) | OS 128 GiB, cache 128 GiB |

Both disks are sparse: the Mac stores only what the guest writes. A disk grows offline before the next boot and never
shrinks.

### Desktop / Dev Onboarding
```bash
micropod setup --cpus 8 --memory-mib 16384 --docker --use --autostart
micropod machine resize --disk 64g --dry-run
micropod machine resize --disk 64g --restart      # refused while containers run, unless --force
```

### Headless CI Rig Onboarding
```bash
micropod setup --headless --autostart --docker --use --cpus 16 --memory-mib 90112
micropod machine resize --disk 128g --cache-disk 128g --restart
micropod machine resources                        # confirm
```
`--headless` already implies `--autostart`, `--docker` and `--use`. It also installs the `com.skunkworq.micropod.api` LaunchAgent, refreshes the `~/.local/bin/{micropod,micropod-mcp}` links, and refreshes the sandbox kernel when one is available.

Later changes: `micropod machine resize --cpus N --memory 64g` applies at the next restart, `--cache-budget` at once,
`--revert` drops a change that has not applied. A size whose first boot fails is undone.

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

2. **Register the 81-tool `micropod-mcp` server** in the user's client:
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

Channels: `stable` (the default) and `qualification`. On `stable` the CLI takes GitHub's Latest release manifest
first, then the appcast; the app reads only the appcast. `--version X.Y.Z` pins a release.

- **Desktop Macs:** Sparkle, in the app (`micropod update check`, `micropod update apply`,
  `micropod update auto on --idle-after 600`; these need the app running). It installs by itself only when the user
  has been idle that long and the app is in the background; running containers do not block it.
- **After an app-only update:** launchd-owned services keep their old binaries and the engine keeps its old payload, so
  components can report mixed versions. See them with `micropod update status` and `SystemService/Ping` `.components`;
  move the engine with `micropod update hvf stage --from /Applications/Micropod.app` then `micropod update hvf apply`.
- **Standalone CLI:** `micropod update cli` (rollback: `micropod update cli --rollback`). It activates the staged
  engine payload at once, interrupting containers, unless `--wait-idle`.
- **Cuttlefish rigs:** Cuttlefish owns updates. Run `cuttle micropod upgrade`: it stages, pauses intake and hands back
  running work, runs `micropod update apply --disruptive --already-drained`, and restores intake. Set
  `micropod update policy disruptive` so the app never installs by itself, and do not run `micropod update apply` by
  hand.
- **Other headless rigs** (`apply --disruptive` and `rollback --force` interrupt containers; on a shared rig, the
  owner's call):
  ```bash
  micropod update stage                          # download and verify while jobs keep running
  micropod update apply --disruptive             # replace app, services and engine payload; add --drain to ask Cuttlefish to drain first
  micropod update hvf status
  micropod update hvf rollback --previous --force   # only if the new engine payload misbehaves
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
docker run --rm --platform linux/amd64 alpine:3.20 uname -m   # x86_64: amd64 images run (emulated)
docker context ls                                              # on a Micropod-only Mac: micropod (and default) only
```

**Done criteria:**
- `micropod status` reports HVF machine `running`, API daemon healthy, autostart enabled (if requested).
- `micropod cache status` shows `caches.ext4` mounted and healthy (no `sharedCachesOffReason`).
- `docker run --rm alpine:3.20 uname -a` exits 0 on `aarch64` Linux.
- `micropod-mcp` responds to JSON-RPC `initialize` (if agent setup requested).
- If any check fails, run `micropod doctor` and `micropod machine logs -n 100` to pinpoint the exact failure before retrying.
