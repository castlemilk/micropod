# Using Micropod as a Full Docker Replacement on macOS

Micropod is a complete, zero-Docker-Inc. replacement for Docker Desktop, OrbStack, Colima, and Rancher Desktop on Apple Silicon.

It ships both halves of the stack inside a single signed macOS bundle:

1. **The engine (`micropod-vmm` + containerd 2.2 + BuildKit v0.34.1):** one rootless Linux 7.3.5 VM on Apple's `Hypervisor.framework` serving the Docker Engine API over Unix sockets (`~/.micropod/hvf/run/docker.sock`).
2. **The CLI (`micropod-docker`):** Micropod's own `docker`, `docker compose`, `docker-compose`, and `docker buildx` binary (`dockercli/`). It contains zero Docker Inc. client code, spawns zero external credential helpers, and requires no Homebrew `docker`, `docker-compose`, or `docker-buildx` plugins.

For measured runtime, I/O, and networking numbers, see [Benchmarks](https://castlemilk.github.io/micropod/benchmarks/).

---

## 1. Switching from Docker Desktop, OrbStack, or Colima

On a fresh Mac with no other engine installed, `micropod setup --docker` (and first app launch) links `docker` and `docker-compose` automatically. When another container runtime is already installed, Micropod never shadows it unasked — quit the old runtime and run:

```bash
# 1. Remove any stale DOCKER_HOST / DOCKER_CONTEXT exports from ~/.zshrc first
env | grep -E '^(DOCKER_HOST|DOCKER_CONTEXT)' || true

# 2. Link Micropod's standalone docker CLI, select the context, and link the socket
micropod docker cli install
micropod docker install --use
micropod machine link-socket

# 3. Verify (opt back out anytime with `micropod docker cli uninstall`)
micropod docker status && docker info
```

For legacy tools or IDEs that hardcode `/var/run/docker.sock`, print the exact `sudo ln -sf` command via:

```bash
micropod docker install --use --system-socket
```

---

## 2. Everyday Docker CLI & Compose v2

`micropod-docker` implements Docker 29 CLI grammar, `--format` Go templates, standard exit codes, macOS Keychain-native `docker login` (zero `docker-credential-*` helpers), and built-in Compose v2 (`compose-go` v2.17.0 with parallel dependency waves, healthcheck waits, profiles, `extends`, and local `include`):

```bash
# Containers & images
docker run --rm -it -p 3000:3000 -v "$PWD:/app" -w /app node:22 sh
docker login ghcr.io
docker system prune -f            # automatic FITRIM reclaims APFS space

# Compose v2 (compiled directly into micropod-docker)
docker compose up -d --build --wait
docker compose logs -f --tail 50
docker compose down -v --remove-orphans
```

Need BuildKit cache mounts, `--secret`, `--ssh`, exporters, or multi-arch builds? See [BuildKit & `docker buildx`](./buildkit.md).

---

## 3. Testcontainers, `kind` & `docker:dind`

- **Testcontainers + Ryuk:** passes all 5 Go qualification suites with `testcontainers/ryuk:0.13.0`. Set `export DOCKER_HOST="unix://$HOME/.micropod/docker.sock"` (or link `/var/run/docker.sock`) and run `go test ./...`.
- **`kind` (Kubernetes in Docker) & `docker:dind`:** supported out of the box via rootless cgroup v2 delegation (`kind create cluster --name dev`).
- **Multi-tenant CI runners:** `micropod cache policy --docker-socket any` isolates containers that bind-mount `docker.sock` behind per-family delegated sockets so jobs never see sibling runners' containers.

---

## 4. Networking, Multi-Arch (`linux/amd64`) & Shared Caches

- **User-space `eth0` networking:** terminates guest TCP/UDP/ICMP cleanly in Rust without `vmnet` or macOS Local Network permission prompts. Host LAN/loopback access is blocked by default; opt in explicitly via `micropod machine host-access`.
- **Built-in Go & npm caching proxy (`depproxy`):** available inside the VM at `http://10.42.0.1:7677`, reading and writing directly into `caches.ext4` with single-flight miss deduplication:
  ```bash
  docker run --rm \
    -e GOPROXY=http://10.42.0.1:7677/go,direct \
    -e npm_config_registry=http://10.42.0.1:7677/npm \
    golang:1.24 go test ./...
  ```
- **Multi-arch (`linux/amd64`):** runs automatically via QEMU 10.0.13 `binfmt_misc` (`docker run --rm --platform linux/amd64 ubuntu:24.04 uname -m`). Micropod intentionally avoids Rosetta for Linux to stay clear of undocumented Virtualization.framework ioctls; prefer native `arm64` images for heavy builds (see [Benchmarks](https://castlemilk.github.io/micropod/benchmarks/) for details).
- **16-ecosystem shared caches:** attaches a persistent `caches.ext4` volume automatically across `gomod`, `gobuild`, `golangcilint`, `npm`, `pnpm`, `yarn`, `yarnberry`, `pip`, `uv`, `cargo`, `corepack`, `maven`, `gradle`, `bun`, `sccache`, and `playwright` (`micropod cache status`).
- **Single-developer Mac limits:** remove default per-container 1 CPU / 1 GiB caps with `micropod cache policy --default-trust trusted --default-limits none`.

---

## 5. Parity & Honest Differences Matrix

| Feature | Status in Micropod | Notes |
| --- | --- | --- |
| `docker run / exec / logs / ps / cp / stats / inspect / wait` | **Full** | Strict symlink-safe `docker cp`; `--format` Go templates supported. |
| `docker build / buildx build / builder prune / imagetools inspect` | **Full** | Embedded BuildKit v0.34.1; strict `.dockerignore` isolation. |
| `docker compose` & `docker-compose` | **Full** | Built-in `compose-go` v2.17.0; `watch` / remote `include` not yet served. |
| `docker login / pull / push / save / load / tag` | **Full** | macOS Keychain storage; native `arm64` zero-spool `docker load`. |
| `docker network / volume / system df / system prune / events` | **Full** | Automatic `FITRIM` returns pruned blocks to APFS. |
| Testcontainers + Ryuk 0.13.0, `kind`, `docker:dind` | **Full** | Rootless HVF engine with cgroup v2 delegation. |
| `linux/amd64` containers & builds | **QEMU 10.0.13** | Transparent `binfmt_misc`; no Rosetta (no undocumented VZ ioctls). |
| `buildx create/rm/stop`, `buildx bake`, `manifest` | **Refused / Planned** | Single built-in BuildKit builder; multi-arch uses `buildx build --platform ... --push`. |
| `docker swarm / stack / service / plugin / scout` | **Not supported** | Refused cleanly by name with exit code 1. |

---

## 6. Importing Selected Images & Volumes from Docker Desktop

Before shutting down Docker Desktop, you can inventory and migrate selected images and local volumes without modifying or pruning your source Docker Desktop environment:

```bash
# 1. Read-only dry-run inventory (bytes, platforms, unsupported live state, active volume writers)
micropod migrate docker --dry-run [--socket ~/.docker/run/docker.sock]

# 2. Import selected images and quiesced volumes with SHA-256 verification and resumable journaling
micropod migrate docker --image myapp:v1 --volume pgdata

# 3. Resume an interrupted job or clean up owned staging files under ~/.micropod/migration/<job-id>
micropod migrate docker --resume <job-id>
micropod migrate docker --clean <job-id>
```

- **Non-destructive**: only issues read-only `GET` requests to the source Docker socket; never runs `docker system prune`, stops source containers, or mutates `~/.docker/config.json`.
- **Consistency policy**: volumes attached read-write to running source containers are refused by default until writers stop (or `--allow-live` is passed explicitly for a crash-consistent snapshot). Running container process/memory state and non-local volume drivers are reported explicitly under unsupported items.
- **Verified recovery**: staging checks disk capacity before transfer, verifies streaming SHA-256 + `F_FULLFSYNC`, promotes atomically only on full verification, and leaves pre-existing target destinations untouched on interruption or out-of-space errors.
