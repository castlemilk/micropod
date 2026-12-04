---
name: micropod-container-optimizer
description: Audit and optimize Dockerfiles, Compose stacks, CI runner pipelines, Testcontainers suites, VM sandboxes, and live container workloads running on Micropod's Apple Silicon HVF engine. Use when builds or tests are slow, containers use too much RAM/CPU, Virtio-FS mounts lag, linux/amd64 QEMU emulation bottlenecks compilation, Testcontainers/Postgres startups stall, or workloads need the right choice between shared HVF containers and isolated VM sandboxes.
---

# Micropod Container & Workload Optimizer

Use this workflow to systematically profile, diagnose, and optimize container workloads on Micropod's Apple Silicon Hypervisor.framework (HVF) engine.

## Baseline Reference Targets (Apple M5 Max, Micropod HVF)

Use these verified measurements as sanity baselines when spotting abnormal slowdowns:

| Workload | Healthy Micropod Baseline | Signal of a Bottleneck |
|---|---|---|
| Shared HVF cold boot | `271 ms` | > 1.5 s (check disk/initrd or guest fsck) |
| Idle container guest RAM | `~7 MiB` (1,000 live pods, 0 errors) | > 50 MiB for idle sidecars or per-container VM overhead |
| Container start throughput | `53 starts/s` (`< 0.50 s` under 32 compile jobs) | > 1.5 s starts (check PSI pressure or `default_limits`) |
| Virtio-FS `readdir` (100 entries) | `6.98 µs` (`1.33–1.44 ms` host-edit visibility) | > 100 ms stat/build walks (check `node_modules`/`target` on host bind) |
| BuildKit warm rebuild | `1.02 s` (`7.91x` faster with cache mounts) | Missing `--mount=type=cache` or blown build context |
| Postgres Testcontainer + Ryuk | `863 ms` ready (`957 ms` 8-client burst) | > 3 s (unpulled Ryuk/image, fsync on disk instead of tmpfs, amd64 emulation) |
| Full CI source edit (Go + npm + PG) | `5.65 s` | > 15 s (cache misses, wrong trust tier, or amd64 emulation) |
| APFS CoW sandbox fork | `10.7 ms` median (`184.7 ms` 5-way fan-out) | Booting fresh image instead of `--from <checkpoint>` |
| Published TCP (Mac ↔ guest) | `11.4 GiB/s` | < 1 GiB/s (extra proxy hop or legacy Apple runtime) |

## Step 1: Collect Live Engine & Workload Telemetry

Before suggesting changes, measure the real engine and workload state (via CLI or MCP equivalents):

```bash
micropod machine status --json
micropod machine capacity --json       # CPU, mem_avail, PSI (cpu/mem/io), containers by family, headroom
micropod machine top --families        # Live per-container & family CPU/mem/IO/disk sparklines (MCP: engine_stats)
micropod df --json                     # HVF images, containers, volumes, BuildKit, caches.ext4 & APFS disks
micropod ps -a -s --json               # Running + stopped containers and resource snapshot
micropod telemetry issues --json       # Slow guest API calls, Ryuk issues, Virtio-FS stalls, actionable cache skips
```

For deep per-operation latency breakdowns (zero overhead when disabled — toggles live without restarting the VM):
```bash
micropod telemetry trace enable
# ... reproduce the slow container run / build / test ...
micropod telemetry trace dump --summary
micropod telemetry trace disable
```

Also inspect the repository's `Dockerfile*`, `docker-compose*.yml`, `.dockerignore`, CI workflow YAML, and Testcontainers config.

## Step 2: Check Workload Placement (Shared HVF vs VM Sandbox vs Keep-Alive)

Verify the workload is using the right Micropod execution primitive:

| Need | Optimal Primitive | Why |
|---|---|---|
| Fast dev stacks, Compose, BuildKit, Testcontainers, trusted CI jobs | **Shared HVF Engine (`--runtime hvf`)** | Shared guest kernel & page cache, ~7 MiB idle RAM, instant containerd content store, automatic 15-tool `caches.ext4`. |
| Untrusted code, AI coding agents, fork PR execution with secrets | **Isolated VM Sandbox (`micropod sandbox run`)** | Separate kernel/micro-VM, offline by default, host-side `--allow-host` egress allowlist + `--secret NAME=ENV@host` TLS substitution; use `--from <checkpoint>` for `10.7 ms` CoW forks. |
| Repeated agent loops from same base environment | **Sandbox Checkpoints (`micropod sandbox checkpoint create`)** | Bake slow `apt`/`pip`/`npm` setup once into an APFS checkpoint; fork disposable runs in `10.7 ms`. |
| Heavy legacy Apple `container` micro-VM workloads | **Migrate to `hvf` (default)** | Apple runtime spends ~330 MiB host RSS and ~0.9–1.0 s boot per container vs ~7 MiB and 53 starts/s on HVF. Check `micropod runtime ls`. |

## Step 3: Eliminate `linux/amd64` Emulation Bottlenecks

Micropod runs `linux/amd64` containers via QEMU 10.0.13 `binfmt_misc` (TCG). Startup overhead is tiny (~1.02× native), **but CPU-bound compilation (`go build`, `tsc`, `rustc`, `gcc`, `webpack`) is 11–13× slower under QEMU TCG**.

1. **Audit running images and Dockerfiles for accidental amd64 pinning:**
   ```bash
   docker ps -q | xargs -r docker inspect --format '{{.Name}}  {{.Image}}  {{.Platform}}'
   docker images --format '{{.Repository}}:{{.Tag}}' | head -30 | while read -r img; do
     arch=$(docker image inspect --format '{{.Architecture}}' "$img" 2>/dev/null || true)
     [ "$arch" = "amd64" ] && echo "EMULATED amd64: $img"
   done
   ```
2. **Optimization moves (highest ROI first):**
   - Remove hardcoded `--platform=linux/amd64` in `Dockerfile` `FROM` lines and `docker-compose.yml` whenever multi-arch `linux/arm64` images exist.
   - If you **must produce `linux/amd64` binaries or OCI images**, build natively on `linux/arm64` using cross-compilation instead of running compilers under QEMU:
     ```dockerfile
     FROM --platform=$BUILDPLATFORM golang:1.24 AS builder
     ARG TARGETOS TARGETARCH
     WORKDIR /src
     COPY go.mod go.sum ./
     RUN --mount=type=cache,target=/go/pkg/mod go mod download
     COPY . .
     RUN --mount=type=cache,target=/go/pkg/mod \
         --mount=type=cache,target=/root/.cache/go-build \
         CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /out/app ./cmd/app

     FROM scratch
     COPY --from=builder /out/app /app
     ENTRYPOINT ["/app"]
     ```
   - On pure arm64 CI rigs that should fail fast rather than silently emulating amd64, disable emulation: `micropod machine install --amd64 off` (it refuses while the machine runs: `micropod machine stop` first, which interrupts containers; on a shared rig, the owner's call).

## Step 4: Optimize Virtio-FS & Volume Mounts

Micropod's Virtio-FS driver uses kernel notification invalidation (`6.98 µs` readdir, `1.33–1.44 ms` POSIX host-edit propagation), so source trees on host bind mounts are already fast. Bottlenecks still happen when **high-churn generated trees** cross the host/guest boundary:

- **Keep source code on Virtio-FS bind mounts; move heavy write-churn directories off host binds:**
  - Put `node_modules/`, Rust `target/`, Python `.venv/`, Next.js `.next/`, Gradle `.gradle/`, and database data directories (`PGDATA`) into **named Docker volumes**, **`tmpfs`**, or **Micropod's automatic 15-tool `caches.ext4`** rather than macOS host bind mounts.
- **Avoid mounting `$HOME` or `/` wholesale:** mount only the repo root. It must sit inside the HVF workspace (`$HOME` by default): `/tmp`, `/private/tmp`, `$TMPDIR` (`/var/folders/…`) and `/Volumes/…` are refused (`bind source is outside the configured workspace`). For data on another volume, use `micropod machine volume share` and `grant`.
- **For parallel read-mostly workspaces with isolated per-container writes:** use `micropod share mount <src>` (APFS `clonefile` + 256 KiB chunk dedup) or sandbox CoW `--mount ./src:/workspace` instead of copying gigabytes per container.
- **Check Spotlight overhead on host repos:** for very large monorepos on macOS, consider a Spotlight-excluded APFS volume (`micropod storage dev-volume help`).

## Step 5: Optimize Dockerfiles & BuildKit Caching

Verify BuildKit is wired cleanly:
```bash
micropod docker status --json
micropod machine buildkit-endpoint
micropod build-cache stats
```

Audit every `Dockerfile` against this checklist:
1. **`.dockerignore` present and tight:** exclude `.git`, `node_modules`, `dist`, `build`, `target`, `.venv`, `*.log`, test fixtures, and macOS `.DS_Store`. Bloated contexts slow context hashing and thrash `~/.micropod/builds/cache` (5 GiB LRU cap).
2. **BuildKit `--mount=type=cache` on every package manager & compiler `RUN`:**
   - Go: `--mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build`
   - npm/pnpm: `--mount=type=cache,target=/root/.npm` or `--mount=type=cache,target=/root/.local/share/pnpm/store`
   - pip/uv: `--mount=type=cache,target=/root/.cache/pip` or `--mount=type=cache,target=/root/.cache/uv`
   - Cargo: `--mount=type=cache,target=/usr/local/cargo/registry --mount=type=cache,target=/src/target`
   - APT: `--mount=type=cache,target=/var/cache/apt,sharing=locked --mount=type=cache,target=/var/lib/apt,sharing=locked` (and remove `/etc/apt/apt.conf.d/docker-clean`)
   *(Measured impact on Micropod HVF: `7.91x` faster warm rebuilds, `1.02 s`.)*
3. **Separate dependency manifests from source `COPY`:** copy `go.mod`/`go.sum`, `package.json`/`pnpm-lock.yaml`, `pyproject.toml`/`uv.lock`, or `Cargo.toml`/`Cargo.lock` BEFORE `COPY . .`.
4. **Multi-stage runtime images:** compile in a full SDK stage, ship binaries/assets into `distroless`, `scratch`, or `alpine` (cuts image pull, unpack, and containerd snapshotter overhead dramatically).
5. **Leverage Micropod's runtime 15-tool `caches.ext4` for container runs (`docker run` / CI jobs):** avoid baking huge caches into images or manually mounting host cache dirs when Micropod injects `caches.ext4` automatically — verify attachment via `micropod cache explain <container>` (or invoke `micropod-cache-optimizer`).

## Step 6: Optimize Testcontainers, Compose & Concurrency Sizing

### Testcontainers & Ephemeral Databases
- **Pre-pull images once** (especially `testcontainers/ryuk:0.13.0` and DB images) so test latency measures startup, not registry download.
- **Mount ephemeral DB storage on `tmpfs` and disable fsync for test DBs:**
  - Postgres: `-e POSTGRES_HOST_AUTH_METHOD=trust`, command `postgres -c fsync=off -c synchronous_commit=off -c full_page_writes=off`, and tmpfs `/var/lib/postgresql/data`.
- **Use explicit lightweight healthchecks** (`interval: 500ms`, `retries: 20`) instead of multi-second `sleep` waits in Compose stacks.
- **Check Docker socket routing:** verify `DOCKER_HOST` is `$(micropod machine docker-endpoint)` (`unix://$HOME/.micropod/hvf/run/docker.sock`), or that the `micropod` docker context is active, so Testcontainers doesn't hit another runtime. `~/.micropod/docker.sock` leads there only when `micropod machine link-socket` (or `machine start`) made the link; `micropod docker status` shows it on its `canonical link:` line.

### Concurrency, CPU Limits & Memory Sizing
- **Check `default_limits` in cache/machine policy (`micropod cache policy show`):**
  - `job` gives containers without explicit limits `1 CPU, 1 GiB RAM, 512 PIDs` — safe for dense multi-tenant CI, **but throttles single heavy compiler/linker containers!**
  - Switch to `--default-limits none` on dedicated dev laptops or pass explicit `--cpus` / `--memory` flags on heavy CI build steps.
- **Check guest PSI pressure in `micropod machine capacity --json`:**
  - High `cpu` PSI + slow container starts → reduce parallel compile jobs per container (`GOMAXPROCS`, `CARGO_BUILD_JOBS`, `make -j`) or grow the machine's vCPUs (`micropod machine resize --cpus N`, applied at the next restart).
  - High `memory` PSI or OOM kills → grow the machine's memory (`micropod machine resize --memory 32g`, applied at the next restart) or cap memory-hungry JVM/Node heaps (`NODE_OPTIONS=--max-old-space-size=...`, `GRADLE_OPTS=-Xmx...`).
- **Clean up zombie/stopped containers:** enforce `--rm` / `AutoRemove` on ephemeral CI and test containers, or verify Ryuk is active.

## Step 7: Deliver the Container Optimization Report

Always present findings as a structured, evidence-backed report before making broad edits:

1. **Current Profile Summary:** Machine specs (`cpus`, `memory`, disk usage, PSI), workload type, and measured baseline timings.
2. **Identified Bottlenecks (Ranked by Impact):** Each with exact evidence (e.g., emulated `amd64` layer, missing BuildKit cache mount, host-mounted `node_modules`, `default_limits=job` throttling a Go link step, unpulled Ryuk).
3. **Recommended Changes:** Concrete diffs (Dockerfile / Compose / CI YAML / `micropod` policy flags) + expected speedup/RAM reduction.
4. **Verification Plan:** Exact command(s) to re-benchmark before vs after (e.g. `time docker build ...`, `micropod telemetry trace dump --summary`, `micropod machine top`).
