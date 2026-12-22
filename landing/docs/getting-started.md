# Getting Started with Micropod

Micropod runs Linux containers, Docker Compose stacks, BuildKit builds, isolated micro-VM sandboxes, and persistent Linux VMs on Apple Silicon Macs (`arm64`, macOS 26+) using a single rootless Rust `Hypervisor.framework` VMM (`micropod-vmm`).

No Docker Desktop, Homebrew `docker`, `docker-buildx` plugin, `docker-compose` plugin, or `docker-credential-desktop` helper is required. Looking for measured timings and throughput? See [Benchmarks](https://castlemilk.github.io/micropod/benchmarks/) and the [Engineering Blog](https://castlemilk.github.io/micropod/blog/).

---

## 1. Install Micropod

Every install method ships the complete signed bundle (`micropod`, `micropod-docker`, `micropod-mcp`, `micropod-api`, `micropod-vmm`, Linux 7.3.5 kernel, initrd, sparse ext4 rootfs, and e2fsprogs) and requires **Apple Silicon (`arm64`) on macOS 26+ (APFS)**.

### Platform Support Boundary (Apple Silicon vs Intel)

| Host Platform | HVF Engine (`hvf`) | Sandboxes & Linux VMs (`sandbox`, `vm`) | Apple Containers (`apple`) | `linux/amd64` Container Images | Status |
| --- | --- | --- | --- | --- | --- |
| Apple Silicon (`arm64`), macOS 26+ (APFS) | Supported (default) | Supported | Supported | Supported via bundled QEMU user-mode (`--platform linux/amd64`) | **Supported** |
| Intel Mac (`x86_64`), any macOS | Unsupported (`arm64`-only `micropod-vmm` & guest kernel) | Unsupported (`arm64`-only guest images) | Unsupported (`Package.swift` / Apple Containerization require Apple Silicon macOS 26+) | N/A | **Unsupported** |
| Apple Silicon, macOS < 26 | Unsupported | Unsupported | Unsupported | N/A | **Unsupported** |

`scripts/install.sh` checks `uname -s`, `uname -m`, and `sw_vers -productVersion` before fetching `release-manifest.json` or downloading any artifact, failing closed with an explicit diagnostic on Intel Macs or older macOS versions rather than downloading incompatible `arm64` payloads.

### Shell (`curl`)

```bash
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash
```

### Homebrew (`brew`)

```bash
brew tap castlemilk/micropod https://github.com/castlemilk/micropod
brew install --cask castlemilk/micropod/micropod
```

### macOS DMG (Desktop App)

1. Download the signed qualified stable DMG (`v0.24.18`): `https://github.com/castlemilk/micropod/releases/download/v0.24.18/Micropod.dmg`
2. Drag `Micropod.app` into `/Applications` and launch it to bootstrap the engine automatically.

### Headless Mac mini / CI Rig (SSH)

```bash
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash -s -- --headless
```

> **PATH note:** Ensure `~/.local/bin` is on your `PATH` (in `~/.zshrc` and `~/.zprofile` for SSH):
> `export PATH="$HOME/.local/bin:$PATH"`
>
> **Version pinning or uninstall:** append `--version 0.24.18` or `--uninstall` to `install.sh` (`bash -s -- --uninstall`).
>
> **Release boundary:** `v0.24.18` is the current qualified stable release in `appcast.xml`. Newer pre-release features on `master` or the `qualification` channel (such as updated MCP `ToolAnnotations` or newer engine builds) are tracked by version in [`api/mcp-tools.json`](https://castlemilk.github.io/micropod/api/mcp-tools.json) and [`api/openapi.json`](https://castlemilk.github.io/micropod/api/openapi.json).

---

## 2. Quickstart (3 Commands)

On desktop Macs, launching `Micropod.app` runs first-time setup automatically. From the terminal (or after Homebrew install), run:

```bash
# 1. Bootstrap the shared HVF engine and wire `docker` + `docker compose` + BuildKit
micropod setup --docker --use --autostart

# 2. Verify the engine and run your first Linux container
micropod status && docker run --rm alpine:3.20 uname -a

# 3. Run a project container with a live host bind mount and localhost port
docker run --rm -it -v "$PWD:/work" -w /work -p 8080:8080 golang:1.24 go test ./...
```

Expected output from step 2 on a healthy Apple Silicon Mac:

```text
runtime:     hvf (default); also enabled: apple, sandbox
machine:     running
engine:      micropod (Docker API 1.41–1.47)
docker:      unix:///Users/<you>/.micropod/hvf/run/docker.sock (context micropod, selected)
...
Linux <container-id> 7.3.5-micropod-cc #1 SMP PREEMPT ... aarch64 Linux
```

### Verify a Multi-Container Compose Workload & Cleanup

```bash
mkdir -p "$HOME/micropod-smoke" && cd "$HOME/micropod-smoke"
cat > compose.yaml <<'EOF'
services:
  web:
    image: nginx:alpine
    ports: ["18080:80"]
    healthcheck:
      test: ["CMD-SHELL", "wget -qO- http://127.0.0.1/ >/dev/null"]
      interval: 2s
      retries: 10
EOF
docker compose up -d --wait
curl -sf http://127.0.0.1:18080/ | head -n 4
docker compose down -v && cd "$HOME" && rm -rf "$HOME/micropod-smoke"
```

If step 2 or Compose fails, run `micropod doctor` and `micropod machine logs --tail 50` to inspect engine startup, socket wiring, or port conflicts without deleting `~/.micropod`.

Need to switch off Docker Desktop, OrbStack, or Colima? See [Full Docker Replacement](./docker-replacement.md).
Need BuildKit secrets, cache mounts, or multi-arch builds? See [BuildKit & `docker buildx`](./buildkit.md).

### Sizing the Engine (Optional)

A new machine starts with 4 vCPUs, 4 GiB RAM, a 4 GiB OS disk, and a 32 GiB cache disk. Both disks are APFS sparse files and only occupy blocks actually written. Resize anytime from **Micropod.app → Rig → Engine resources** or via CLI:

| Mac Hardware | `--cpus` | `--memory-mib` | Recommended Sparse Disks |
| --- | ---: | ---: | --- |
| 10 cores, 16 GB | `8` | `8192` | OS `64g`, cache `32g` |
| 12 cores, 32 GB | `10` | `22528` | OS `128g`, cache `64g` |
| 14 cores, 64 GB | `12` | `45056` | OS `128g`, cache `128g` |
| 18 cores, 128 GB | `16` | `90112` | OS `128g`, cache `128g` |

```bash
micropod machine resize --cpus 8 --memory-mib 16384 --disk 64g --restart
```

---

## 3. Sandboxes, Persistent Linux VMs & External SSDs

### Isolated Micro-VM Sandboxes

Use `micropod sandbox` when executing untrusted code or autonomous AI agent runs in a dedicated, discarded micro-VM:

```bash
micropod sandbox run -v "$PWD:/src:ro" -w /src golang:1.24 -- go test ./...
```

### Persistent Linux VMs

Use `micropod vm` for persistent APFS-backed Debian/Ubuntu VMs with instant snapshots and clones:

```bash
micropod vm create devbox ubuntu:24.04 --disk 16 && micropod vm shell devbox
```

### Relocating Storage to an External APFS SSD

All Micropod data directories are automatically excluded from Spotlight (`mds_stores`) and Time Machine indexing.

```bash
micropod storage set /Volumes/FastSSD/micropod --migrate
```

*(Once verified with `micropod storage show`, clean up the previous directory via `micropod storage remove-old`.)*

---

## 4. Desktop UI, Live Metrics & Troubleshooting

`Micropod.app` surfaces the engine's health, capacity, live resource graphs, and container logs directly from the menu bar or main window — with built-in **Troubleshoot** links back to this guide:

- **Overview Dashboard:** Displays HVF engine status, `Engine Capacity & Headroom` (vCPU usage, guest RAM, container headroom, CPU/Memory/I/O PSI gauges, OS & Cache sparse disk meters), one-click **Copy Doctor Command**, and interactive **Live Resources** CPU/Memory area charts with hover scrub readouts.
- **Rig Live Metrics:** Tracks 10-minute machine CPU, memory, PSI pressure stalls, disk write rate, active container groups, and live memory-pressure guard limits (with a **Troubleshoot** menu for `micropod telemetry issues` and `micropod doctor`).
- **Container Logs:** Streams live container stdout/stderr with **All / Errors / Warnings** severity filter pills, left-edge error/warning highlights, search highlighting, **Copy Diagnostic Bundle**, and direct **Troubleshoot** links.

### Troubleshooting Matrix

| Symptom | Where to Check in `Micropod.app` | CLI Diagnostic / Fix |
| --- | --- | --- |
| `docker` still targets Docker Desktop or Homebrew | Overview → Engine card status | Check `echo $DOCKER_HOST`; run `micropod docker cli install && micropod docker install --use`. |
| Tool hardcodes `/var/run/docker.sock` | Overview → Copy Doctor Command | Run `micropod machine link-socket` and `micropod docker install --use --system-socket`. |
| Container killed (Exit 137 / OOM) or sluggish | Rig → Resources (PSI & pressure guard) + Container Logs → **Errors** pill | Raise memory via **Rig → Engine resources** or `micropod machine resize`, or inspect `micropod telemetry issues`. |
| Bind mount under `/tmp` or `/Volumes/...` refused | Container Logs → **Errors** pill | Keep bind mounts under `$HOME`, or add a share via `micropod machine volume share add`. |
| `docker compose up` fails on host ports, build context, or `depends_on` | Container Logs → **Errors** pill + `docker compose ps` | Verify `micropod docker status`; ensure bind paths live under `$HOME`, check host port collisions (`lsof -i :<port>`), and clean up stale stacks with `docker compose down -v`. |
| Disk usage growing | Overview → OS & Cache disk meters | Run `docker builder prune` or `micropod cache prune --dry-run` (automatic `FITRIM` returns freed space to APFS). |
| Deep host/guest CPU hotspots | Rig → **Troubleshoot** menu | Run `micropod doctor`, `micropod telemetry issues`, or `micropod telemetry flamegraph --target vmm --seconds 5 -o vmm.html`. |

---

## 5. Updating & Uninstalling

Desktop installs update automatically via Sparkle (every release is verified against an Ed25519-signed `release-manifest.json`). From the CLI or headless CI rigs:

```bash
micropod update check
micropod update stage && micropod update apply --disruptive
# Roll back to the previous verified HVF generation anytime:
micropod update hvf rollback --previous --force
```

Uninstall cleanly:

```bash
# If installed via Homebrew:
brew uninstall --cask castlemilk/micropod/micropod
# If installed via install.sh / DMG:
curl -fsSL https://raw.githubusercontent.com/castlemilk/micropod/master/scripts/install.sh | bash -s -- --uninstall
```
