# BuildKit & `docker buildx` on Micropod

Micropod embeds **BuildKit v0.34.1** directly inside the shared HVF Linux VM on top of containerd's snapshotter and exposes it over the Docker Engine socket's `/grpc` and `/session` upgrade endpoints.

Both Micropod's standalone `micropod-docker` CLI and upstream `docker buildx` work seamlessly against the same builder — with zero separate `moby/buildkit` builder container to create or manage. See [Full Docker Replacement](./docker-replacement.md) for wiring or [Benchmarks](https://castlemilk.github.io/micropod/benchmarks/) for measured build speeds.

---

## 1. Everyday Builds

```bash
# Standard Dockerfile build (uses embedded BuildKit automatically)
docker build -t myapp:dev .

# Multi-stage target with plain logs (great for CI and AI agents)
docker build --progress=plain --target release -t myapp:release .
```

---

## 2. Cache Mounts, External Caches & Build-Context Cache

### `RUN --mount=type=cache`

BuildKit cache mounts persist on the VM's sparse ext4 disk across builds:

```dockerfile
# syntax=docker/dockerfile:1.7
FROM golang:1.24 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o /out/app ./cmd/app
```

### Registry / Local Cache Import & Export

```bash
docker buildx build \
  --cache-from type=registry,ref=ghcr.io/org/myapp:buildcache \
  --cache-to type=inline \
  --push -t ghcr.io/org/myapp:latest .
```

Inspect Micropod's mtime-insensitive, content-addressed build-context cache (`~/.micropod/builds/cache`, LRU-capped via `MICROPOD_BUILD_CACHE_MAX_BYTES`) with `micropod build-cache stats`.

---

## 3. Secrets, SSH Forwarding & Strict `.dockerignore` Isolation

```bash
docker build \
  --secret id=npmrc,src="$HOME/.npmrc" \
  --ssh default \
  -t myapp:private .
```

Reference them in the Dockerfile with `RUN --mount=type=secret,id=npmrc,target=/root/.npmrc` and `RUN --mount=type=ssh`.

Unlike stock `docker buildx`, `micropod-docker` filters every `.dockerignore`-excluded file **on macOS before upload** and restricts the `dockerfile` local to the Dockerfile itself so untrusted `# syntax=` frontends cannot read sibling files on your Mac.

---

## 4. Multi-Platform Builds, Exporters & Attestations

QEMU 10.0.13 `binfmt_misc` is pre-registered inside the HVF engine, so multi-arch builds and custom exporters work out of the box:

```bash
# Multi-platform ARM64 + AMD64 image index with SBOM & provenance
docker buildx build \
  --platform linux/arm64,linux/amd64 \
  --sbom=true --provenance=mode=max \
  --push -t ghcr.io/org/myapp:1.0.0 .

# Inspect pushed manifest list
docker buildx imagetools inspect ghcr.io/org/myapp:1.0.0

# Export compiled artifacts directly to ./dist (no image created)
docker build --target artifacts -o type=local,dest=./dist .
```

Disable default provenance attestations with `BUILDX_NO_DEFAULT_ATTESTATIONS=1`. Supported output drivers: `local`, `tar`, `oci`, `docker`, `image`, and `registry`.

---

## 5. Pruning & Recovery

```bash
docker buildx ls
docker builder prune        # automatic FITRIM returns freed space to APFS
```

If macOS loses power mid-build, Micropod automatically detects and prunes torn BuildKit BoltDB metadata on boot so rebuilds recover cleanly.

### Supported vs Refused `buildx` Subcommands

- **Served:** `docker build`, `docker image build`, `docker builder build|prune`, `docker buildx build|ls|inspect|version|use|prune`, `docker buildx imagetools inspect`, and `docker compose build`.
- **Refused cleanly:** `buildx create|rm|stop` (single embedded builder — no builder containers to manage).
- **Not yet served:** `buildx bake`, `buildx du`, `buildx history`, `buildx imagetools create`, `--call`, and `--check`.
- **Upstream Docker CLI:** `micropod docker install --use --builder auto` configures the native builder automatically.
