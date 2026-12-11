# Using Micropod as a Full Docker Replacement on macOS

Micropod is a complete, zero-Docker-Inc. replacement for Docker Desktop, OrbStack, Colima, and Rancher Desktop on Apple Silicon.

It ships both halves of the stack inside a single signed macOS bundle:

1. **The engine (`micropod-vmm` + containerd 2.2 + BuildKit v0.34.1):** one rootless Linux 7.3.5 VM on Apple's `Hypervisor.framework` serving the Docker Engine API over Unix sockets (`~/.micropod/hvf/run/docker.sock`).
2. **The CLI (`micropod-docker`):** Micropod's own `docker`, `docker compose`, `docker-compose`, and `docker buildx` binary (`dockercli/`). It contains zero Docker Inc. client code, spawns zero external credential helpers, and requires no Homebrew `docker`, `docker-compose`, or `docker-buildx` plugins.

---

## 1. Switching from Docker Desktop, OrbStack, or Colima

### Clean cutover checklist

1. **Quit the old runtime** (Docker Desktop, OrbStack, Rancher Desktop, or `colima stop`) so it releases `/var/run/docker.sock` and ports.
2. **Check for shell overrides** that hijack `docker`:
   ```bash
   env | grep -E '^(DOCKER_HOST|DOCKER_CONTEXT)' || true
   ```
   Remove stale `export DOCKER_HOST=...` lines from `~/.zshrc` or `~/.zprofile`.
3. **Wire the `micropod` Docker context and Micropod's standalone `docker` CLI**:
   ```bash
   # Install Micropod's own `docker` and `docker-compose` into ~/.local/bin
   micropod docker cli install

   # Create and select the `micropod` Docker context + BuildKit builder wiring
   micropod docker install --use

   # Link ~/.micropod/docker.sock -> ~/.micropod/hvf/run/docker.sock
   micropod machine link-socket
   ```
4. **Optional: link `/var/run/docker.sock`** for legacy scripts, IDEs, or Testcontainers clients that hardcode `/var/run/docker.sock` instead of reading Docker contexts:
   ```bash
   # Prints the exact sudo symlink command without running it
   micropod docker install --use --system-socket
   ```
5. **Verify the full wiring**:
   ```bash
   micropod docker status
   micropod docker cli status
   docker version
   docker info
   docker compose version
   docker buildx version
   ```

> **Note:** On a fresh Mac with no other container engine installed, `micropod setup --docker` (and first app launch) links `docker` and `docker-compose` into `~/.local/bin` automatically. When another engine (Docker Desktop, OrbStack, Colima, Rancher Desktop, Podman) is already installed, Micropod never shadows it unasked — type `micropod docker cli install` when you want to switch, and `micropod docker cli uninstall` to opt back out cleanly.

---

## 2. Everyday Docker CLI Workflows

`micropod-docker` implements Docker 29 CLI grammar, output formatting (`--format` Go templates), exit codes (`125` for refused `run`, `1` otherwise), and detach keys (`Ctrl-P Ctrl-Q`):

```bash
# Containers
docker run --rm -it -p 3000:3000 -v "$PWD:/app" -w /app node:22 sh
docker ps -a
docker logs -f --tail 100 my-service
docker exec -it my-service sh
docker cp ./config.json my-service:/etc/app/config.json
docker stats --no-stream

# Images & registries (logins stored natively in macOS Login Keychain)
docker login ghcr.io
docker pull --platform linux/arm64 postgres:16
docker images
docker tag app:dev ghcr.io/org/app:v1
docker push ghcr.io/org/app:v1
docker save app:dev | gzip > app.tar.gz
docker load < app.tar.gz          # native arm64 zero-spool fast path

# Networks, volumes & cleanup
docker network create app-net
docker volume create pg-data
docker system df -v
docker system prune -f
```

### Registry authentication without `docker-credential-desktop`

`micropod-docker` stores registry credentials directly in the macOS login keychain (`docker login` / `docker logout`) and never executes external `docker-credential-*` helper binaries. Credentials are sent only after verifying the socket belongs to Micropod's signed engine.

---

## 3. Docker Compose v2 (`docker compose` & `docker-compose`)

Compose is compiled directly into `micropod-docker` using `compose-go` v2.17.0 (matching Docker Compose v5.8.1's specification loader) — no `docker-compose` CLI plugin is needed.

Supported Compose features:
- **Commands:** `up`, `down`, `ps`, `ls`, `logs`, `exec`, `run`, `build`, `pull`, `push`, `create`, `start`, `stop`, `restart`, `kill`, `pause`, `unpause`, `rm`, `images`, `top`, `port`, `events`, `cp`, `wait`, `config`, `version`.
- **Spec features:** `.env` and `env_file`, variable interpolation with defaults and required checks, multiple `-f` files, `profiles`, `extends`, local `include`, YAML anchors & `x-` extensions, `depends_on` conditions (`service_started`, `service_healthy`, `service_completed_successfully`), `scale` / `deploy.replicas`, `dockerfile_inline`, and read-only file `secrets` / `configs`.
- **Parallel start waves:** independent services in a dependency DAG start concurrently rather than serially.
- **Label compatibility:** containers, networks, and volumes use standard `com.docker.compose.*` labels and config hashes (`compose config --hash`), so projects interoperate cleanly.

```bash
docker compose -f compose.yaml -f compose.dev.yaml up -d --build --wait
docker compose exec api pytest
docker compose down -v --remove-orphans
```

---

## 4. BuildKit & `docker buildx`

Micropod runs BuildKit v0.34.1 natively inside the shared HVF Linux VM on top of containerd's snapshotter — no separate builder container is required. See [docs/buildkit.md](./buildkit.md) for the complete BuildKit guide.

```bash
docker build -t myapp:local .
docker build --secret id=npmrc,src=$HOME/.npmrc --ssh default -t myapp:private .
docker buildx build --platform linux/arm64,linux/amd64 --push -t ghcr.io/org/myapp:1.0 .
docker buildx imagetools inspect ghcr.io/org/myapp:1.0
docker builder prune
```

---

## 5. Testcontainers, `kind` (Kubernetes), and DinD

### Testcontainers & Ryuk

Micropod passes all 5 Testcontainers Go qualification suites with `testcontainers/ryuk:0.13.0`:

```bash
# Pre-pull Ryuk once so the first test suite starts immediately
docker pull testcontainers/ryuk:0.13.0

# Ensure your Testcontainers client sees the socket (or link /var/run/docker.sock)
export DOCKER_HOST="unix://$HOME/.micropod/docker.sock"
go test ./...
```

### `kind` (Kubernetes in Docker) & `docker:dind`

Nested `kind` clusters and `docker:dind` work inside the shared HVF engine with cgroup v2 delegation and per-family isolation:

```bash
kind create cluster --name dev
kubectl get nodes
kind delete cluster --name dev
```

For multi-tenant CI runners, `micropod cache policy --docker-socket any` automatically gives containers that bind-mount `docker.sock` isolated, family-scoped delegated sockets so jobs cannot inspect or kill sibling runners' containers.

---

## 6. Networking, Multi-Arch (`linux/amd64`), and Built-In Package Caching

### Networking & `host.docker.internal`

- **High-throughput user-space `eth0`:** 71.5 Gbps concurrent bidirectional TCP (`8,527 MiB/s`), `5,746 MiB/s` single-stream downloads (peak 49.8 Gbps), zero `vmnet`, zero macOS Local Network TCC prompts.
- **Port publishing:** `-p 5432:5432` binds cleanly on macOS loopback (`127.0.0.1:5432`).
- **Host access policy:** containers are refused access to the Mac's LAN/loopback services by default for security (`--host-reach refuse`); opt in to specific host ports or toggle host reachability with `micropod machine host-access`.
- **Built-in Go & npm caching proxy (`depproxy`):** available inside the VM at `http://10.42.0.1:7677`, reading and writing directly into the shared `caches.ext4` volume with single-flight miss deduplication:
  ```bash
  docker run --rm \
    -e GOPROXY=http://10.42.0.1:7677/go,direct \
    -e npm_config_registry=http://10.42.0.1:7677/npm \
    golang:1.24 go test ./...
  micropod telemetry proxy
  ```

### Multi-arch (`linux/amd64`)

`linux/amd64` containers and builds run automatically through QEMU 10.0.13 `binfmt_misc` inside Linux — no extra configuration required:

```bash
docker run --rm --platform linux/amd64 ubuntu:24.04 uname -m
# x86_64
```

*(Honest tradeoff: Micropod intentionally avoids Rosetta for Linux because it relies on undocumented Apple Virtualization.framework Virtio-FS ioctls. QEMU user-mode emulation works cleanly for light tools and multi-arch verification, and is 11x–13x slower than native `arm64` on heavy CPU-bound compiles — prefer native `arm64` images whenever available.)*

---

## 7. Automatic 16-Ecosystem Shared Caches

Unlike Docker Desktop, Micropod attaches a dedicated persistent `caches.ext4` disk into the HVF engine and injects warm caches automatically across 16 ecosystems: `gomod`, `gobuild`, `golangcilint`, `npm`, `pnpm`, `yarn`, `yarnberry`, `pip`, `uv`, `cargo`, `corepack`, `maven`, `gradle`, `bun`, `sccache`, and `playwright`.

```bash
micropod cache status
micropod cache explain <container-id>
micropod cache prune --max-bytes 16g --dry-run
```

For single-developer laptops, you can remove per-container CPU/memory defaults so containers use full HVF VM resources:

```bash
micropod cache policy --default-trust trusted --default-limits none
```

---

## 8. Parity & Honest Differences Matrix

| Feature | Status in Micropod | Notes |
| --- | --- | --- |
| `docker run / exec / logs / ps / cp / stats / inspect / wait` | **Full** | Strict symlink-safe `docker cp`; `--format` Go templates supported. |
| `docker build / buildx build / builder prune / imagetools inspect` | **Full** | Embedded BuildKit v0.34.1; strict `.dockerignore` isolation. |
| `docker compose` & `docker-compose` | **Full** | Built-in `compose-go` v2.17.0; `watch` / remote `include` not yet served. |
| `docker login / pull / push / save / load / tag` | **Full** | macOS Keychain storage; native `arm64` zero-spool `docker load`. |
| `docker network / volume / system df / system prune / events` | **Full** | Automatic `FITRIM` returns pruned blocks to APFS. |
| Testcontainers + Ryuk 0.13.0 | **Full** | 5/5 qualification suites passing. |
| `kind` (Kubernetes in Docker) & `docker:dind` | **Full** | Rootless HVF engine with cgroup v2 delegation. |
| `linux/amd64` containers & builds | **QEMU 10.0.13** | Transparent `binfmt_misc`; no Rosetta (no undocumented VZ ioctls). |
| `buildx create/rm/stop`, `buildx bake`, `manifest` | **Refused / Planned** | Single built-in BuildKit builder; multi-arch uses `buildx build --platform ... --push`. |
| `docker swarm / stack / service / plugin / scout` | **Not supported** | Refused cleanly by name with exit code 1. |
