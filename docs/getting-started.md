# Getting Started with Micropod

Micropod runs Linux containers, Docker Compose stacks, BuildKit builds, ephemeral micro-VM sandboxes, and persistent Linux VMs on Apple Silicon Macs using a single rootless Rust `Hypervisor.framework` VMM (`micropod-vmm`).

No Docker Desktop, Homebrew Docker formula, `docker-buildx` plugin, `docker-compose` plugin, or `docker-credential-desktop` helper is required.

---

## Requirements

- **Hardware**: Apple Silicon Mac (`arm64` — M1, M2, M3, M4, or M5 series).
- **OS**: macOS 26+ (for Hypervisor.framework GICv3 and virtualization features).
- **Disk**: APFS volume with room for sparse disks as they fill (typically 20–40 GiB for local dev; 128 GiB OS + 64–128 GiB cache for busy CI rigs). Both disks are APFS sparse files and only occupy blocks actually written.

### Optional preflight check

```bash
uname -m                                  # Must be arm64
sw_vers                                   # macOS 26+
df -h / "$HOME"                           # Check free APFS space
env | grep -E '^(DOCKER_HOST|DOCKER_CONTEXT|MICROPOD_)' || true
```

> **Tip:** If `DOCKER_HOST` or `DOCKER_CONTEXT` is exported in `~/.zshrc`, it silently overrides `docker context use micropod`. Unset or update it when switching to Micropod.

---

## 1. Install Micropod

Pick the installation method that fits your machine. Both the DMG and `install.sh` bundle the full runtime (`micropod`, `micropod-docker`, `micropod-mcp`, `micropod-api`, `micropod-vmm`, Linux 7.3.5 kernel, initrd, compressed sparse ext4 rootfs, e2fsprogs, and guest tools) and verify the Ed25519-signed `release-manifest.json`.

### Option A: Desktop macOS App (DMG — recommended for developer Macs)

1. Download the signed DMG from Releases:
   `https://github.com/castlemilk/micropod/releases/latest/download/Micropod.dmg`
2. Drag `Micropod.app` into `/Applications` and launch it.
3. The first-run setup bootstraps the shared HVF engine, starts the menu-bar monitor and dashboard, links `micropod`, `micropod-mcp`, and (when no other container engine is installed) `docker` and `docker-compose` into `~/.local/bin`.

### Option B: Single-command shell installer (CLI & scripted onboarding)

```bash
# Interactive desktop or terminal install (verifies Ed25519 signature)
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash

# Pin a specific release version
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash -s -- --version 0.22.0
```

### Option C: Headless Mac mini / CI runner rig (zero GUI required)

```bash
# Installs under ~/.micropod/current, installs LaunchAgents (machine + API daemon),
# links ~/.local/bin/{micropod,micropod-mcp,docker,docker-compose}, and runs setup --headless
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash -s -- --headless
```

Ensure `~/.local/bin` is on your `PATH` (in `~/.zshrc` and `~/.zprofile` for non-interactive SSH):

```bash
export PATH="$HOME/.local/bin:$PATH"
```

### Option D: Cuttlefish-managed CI fleet

```bash
cuttle setup
cuttle micropod install
```

---

## 2. Bootstrap & Size the Shared HVF Engine

Preview setup without modifying anything:

```bash
micropod setup --dry-run
```

A freshly created machine defaults to 4 vCPUs, 4 GiB RAM, a 4 GiB OS disk, and a 32 GiB cache disk. For daily development or CI workloads, size vCPUs and memory at setup and grow the sparse ext4 disks offline with `micropod machine resize` (leave macOS ~2 cores and ~30% RAM):

| Mac Hardware | `--cpus` | `--memory-mib` | Recommended Sparse Disks |
| --- | ---: | ---: | --- |
| 10 cores, 16 GB | `8` | `8192` (8 GiB) | OS `64g`, cache `32g` |
| 12 cores, 32 GB | `10` | `22528` (22 GiB) | OS `128g`, cache `64g` |
| 14 cores, 64 GB | `12` | `45056` (44 GiB) | OS `128g`, cache `128g` |
| 18 cores, 128 GB | `16` | `90112` (88 GiB) | OS `128g`, cache `128g` |

```bash
# Developer laptop bootstrap
micropod setup --cpus 8 --memory-mib 16384 --docker --use --autostart
micropod machine resize --disk 64g --restart

# Headless CI rig bootstrap (18-core / 128 GB Mac Studio or M5 Max)
micropod setup --headless --autostart --docker --use --cpus 16 --memory-mib 90112
micropod machine resize --disk 128g --cache-disk 128g --restart
```

Verify everything is healthy:

```bash
micropod status
micropod machine resources
micropod docker status
```

---

## 3. Your First 5 Minutes

### Run a Linux container with Docker CLI

```bash
docker run --rm alpine:3.20 uname -a
# Linux ... 7.3.5-micropod-cc ... aarch64 Linux
```

### Mount a host project directory (Virtio-FS)

Host paths under `$HOME` bind-mount directly over Virtio-FS with kernel `keep-cache` and 1.33 ms live host-edit invalidation (and zero `.fseventsd` clutter):

```bash
cd ~/projects/my-app
docker run --rm -it -v "$PWD:/work" -w /work golang:1.24 go test ./...
```

> **Note:** Paths outside `$HOME` (such as `/Volumes/FastSSD/...`) require an explicit share grant:
> ```bash
> micropod machine volume share add ssd /Volumes/FastSSD
> micropod machine restart
> micropod machine volume grant my-data --source /Volumes/FastSSD/data --target /data
> ```

### Publish a port to `localhost`

```bash
docker run --rm -d --name web -p 8080:80 nginx:alpine
curl -I http://127.0.0.1:8080
docker stop web
```

### Build an image with BuildKit

```bash
docker build -t my-app:dev .
# Multi-platform ARM64 + AMD64 build
docker buildx build --platform linux/arm64,linux/amd64 -t ghcr.io/org/my-app:latest --push .
```

### Start a Docker Compose stack

```bash
docker compose up -d --wait
docker compose ps
docker compose logs -f --tail 50
docker compose down -v
```

### Run an isolated ephemeral micro-VM sandbox (`micropod sandbox`)

When executing untrusted code or autonomous AI agent tasks, use a dedicated micro-VM instead of sharing the container kernel (~171.7 ms median on Apple M5 Max):

```bash
# Offline isolated micro-VM (rootfs discarded on exit)
micropod sandbox run -v "$PWD:/src" -w /src golang:1.24 -- go test ./...

# Isolated micro-VM with host-side TLS secret substitution (real key never enters guest)
micropod sandbox run --allow-net \
  --allow-host api.openai.com \
  --secret OPENAI_API_KEY=OPENAI_API_KEY@api.openai.com \
  node:22 -- npm test
```

### Create a persistent Linux VM (`micropod vm`)

Boot a persistent APFS copy-on-write Debian/Ubuntu devbox directly on `micropod-vmm` (sub-300 ms boot, 26.6 ms snapshots, 0.25% idle CPU):

```bash
micropod vm create devbox ubuntu:24.04 --disk 16
micropod vm exec devbox -- uname -a
micropod vm shell devbox
micropod vm snapshot devbox clean
micropod vm clone devbox experiment --snapshot clean
micropod vm ls
```

---

## 4. Relocating Storage to an External APFS SSD

Move the machine disks, images, and caches to an external APFS drive without losing data:

```bash
micropod storage volumes
micropod storage set /Volumes/FastSSD/micropod --migrate
micropod storage show
# Once verified working:
micropod storage remove-old
```

All Micropod storage roots are automatically stamped with Time Machine (`isExcludedFromBackup`) and Spotlight (`.metadata_never_index`, `.noindex`) exclusions so `mds_stores` never indexes VM ext4 images.

---

## 5. Updating & Uninstalling

### Check, stage, and apply signed updates

```bash
micropod update check
micropod update stage                        # downloads + verifies Ed25519 signature while containers run
micropod update apply --disruptive           # atomic switchover (or use Sparkle in Micropod.app)
micropod update hvf rollback --previous --force
```

### Clean uninstall

```bash
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash -s -- --uninstall
```

---

## 6. Quick Troubleshooting

| Symptom | Fix |
| --- | --- |
| `docker` still points to Docker Desktop or Homebrew | Run `micropod docker status` and `micropod docker cli status`; check `echo $DOCKER_HOST` and run `micropod docker cli install` or `micropod docker install --use`. |
| Tool ignores Docker contexts and looks for `/var/run/docker.sock` | Run `micropod machine link-socket` and `micropod docker install --use --system-socket` (prints the `sudo ln -sf` command). |
| Bind mount under `/tmp` or `/Volumes/...` refused | Keep bind mounts under `$HOME`, or add an explicit share via `micropod machine volume share add`. |
| General health / diagnostics | Run `micropod doctor`, `micropod status`, `micropod telemetry issues`, or `micropod machine logs -n 100`. |
