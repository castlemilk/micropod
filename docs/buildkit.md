# BuildKit & `docker buildx` on Micropod

Micropod embeds **BuildKit v0.34.1** directly inside the shared HVF Linux VM on top of containerd's snapshotter and exposes it over the Docker Engine socket's `/grpc` and `/session` upgrade endpoints.

Both Micropod's standalone `micropod-docker` CLI (linking BuildKit v0.26.3 client) and Docker's upstream `docker buildx` work seamlessly against the same builder — with zero separate `moby/buildkit` builder container to create, start, or manage.

---

## 1. Everyday BuildKit Commands

```bash
# Standard Dockerfile build (uses BuildKit automatically)
docker build -t myapp:dev .

# Target a specific multi-stage build stage with build args
docker build --target test --build-arg GO_VERSION=1.24 -t myapp:test .

# Stream plain BuildKit logs (great for CI and AI agents)
docker build --progress=plain -t myapp:dev .

# Write built image digest to a file or quiet output
docker build -q --iidfile /tmp/image.iid -t myapp:dev .

# Pipe a Dockerfile on stdin
docker build -f - -t myapp:stdin . <<'EOF'
FROM alpine:3.20
RUN apk add --no-cache curl
EOF
```

---

## 2. BuildKit Cache Mounts, External Caches & Local Build-Context Cache

### `RUN --mount=type=cache` inside Dockerfiles

BuildKit's persistent cache mounts live on the VM's sparse ext4 disk and persist across builds:

```dockerfile
# syntax=docker/dockerfile:1.7
FROM golang:1.24 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o /out/app ./cmd/app
```

### Registry, inline, and local cache import/export

```bash
# Export inline cache metadata to a registry
docker buildx build \
  --cache-to type=inline \
  --cache-from type=registry,ref=ghcr.io/org/myapp:buildcache \
  --push -t ghcr.io/org/myapp:latest .

# Export/import local directory cache
docker buildx build \
  --cache-to type=local,dest=/tmp/bk-cache,mode=max \
  --cache-from type=local,src=/tmp/bk-cache \
  -t myapp:dev .
```

### Inspecting Micropod's content-addressed build-context cache

Micropod also maintains an mtime-insensitive, content-addressed build-context extraction cache under `~/.micropod/builds/cache` (LRU-capped via `MICROPOD_BUILD_CACHE_MAX_BYTES`, default 5 GiB):

```bash
micropod build-cache stats
micropod build-cache inspect <tree-hash-prefix>
```

---

## 3. Secrets, SSH Forwarding & Strict `.dockerignore` Isolation

### Build secrets (`--secret`)

Pass credentials at build time without baking them into any image layer:

```bash
docker build --secret id=npmrc,src="$HOME/.npmrc" -t web:dev .
```

```dockerfile
RUN --mount=type=secret,id=npmrc,target=/root/.npmrc npm ci
```

### SSH agent forwarding (`--ssh`)

```bash
docker build --ssh default -t private-repo-app:dev .
```

```dockerfile
RUN --mount=type=ssh git clone git@github.com:org/private-lib.git
```

### Strict `.dockerignore` security boundary

Stock `docker buildx` offers entire local directories to the BuildKit frontend — meaning an untrusted `# syntax=` frontend can request files excluded by `.dockerignore` or sibling files near `-f ~/Dockerfile`.

`micropod-docker` enforces a stricter session filter:
- The `dockerfile` local exposes only the Dockerfile itself and `<Dockerfile>.dockerignore`.
- Context and `--build-context` directories filter out every `.dockerignore`-excluded file **before bytes ever leave macOS**.

---

## 4. Multi-Platform Builds (`linux/arm64` + `linux/amd64`), Exporters & Attestations

Because the HVF Linux VM ships QEMU 10.0.13 `binfmt_misc` pre-registered, multi-architecture builds work out of the box:

```bash
# Build and push a multi-arch OCI image index directly to a registry
docker buildx build \
  --platform linux/arm64,linux/amd64 \
  --push \
  -t ghcr.io/org/myapp:1.2.0 .

# Inspect the pushed manifest list / OCI index
docker buildx imagetools inspect ghcr.io/org/myapp:1.2.0
docker buildx imagetools inspect --raw ghcr.io/org/myapp:1.2.0
```

### Custom exporters (`-o` / `--output`)

All standard BuildKit output drivers are supported: `local`, `tar`, `oci`, `docker`, `image`, and `registry`:

```bash
# Extract compiled binaries straight to ./dist on macOS without creating an image
docker build --target artifacts -o type=local,dest=./dist .

# Export an OCI image layout tarball
docker build -o type=oci,dest=./myapp-oci.tar .
```

### Provenance & SBOM attestations

Minimal provenance attestations match `buildx` defaults. Control them per-build or via environment variable:

```bash
# Attach full SBOM and provenance
docker buildx build --sbom=true --provenance=mode=max --push -t ghcr.io/org/myapp:1.2.0 .

# Disable default attestations (matches buildx behavior)
BUILDX_NO_DEFAULT_ATTESTATIONS=1 docker build -t myapp:dev .
```

---

## 5. Managing Builder Disk Usage & Resilience

```bash
# Inspect builder capabilities & supported platforms
docker buildx ls
docker buildx inspect

# Check BuildKit and image disk usage
docker system df -v
micropod machine disk --json

# Reclaim BuildKit build cache (automatic FITRIM returns freed extents to APFS)
docker builder prune
docker builder prune --all --filter until=168h
```

### Automatic torn-DB recovery

If a Mac loses power mid-build, Micropod automatically detects and prunes torn BuildKit BoltDB state on startup so the next `docker build` recovers cleanly instead of deadlocking the engine.

---

## 6. Supported vs Refused `buildx` Subcommands

- **Served:** `docker build`, `docker image build`, `docker builder build|prune`, `docker buildx build|ls|inspect|version|use|prune`, `docker buildx imagetools inspect`, and `docker compose build`.
- **Supported flags:** `-t`, `-f` (`-f -`), `--build-arg`, `--label`, `--target`, `--platform`, `--no-cache`, `--no-cache-filter`, `--pull`, `-q`, `--iidfile`, `--metadata-file`, `--progress`, `--load`, `--push`, `-o` (`local|tar|oci|docker|image|registry`), `--cache-from`, `--cache-to`, `--secret`, `--ssh`, `--network`, `--add-host`, `--shm-size`, `--ulimit`, `--build-context`, `--allow`, `--attest`, `--sbom`, `--provenance`, `--annotation`.
- **Refused cleanly:** `buildx create`, `buildx rm`, and `buildx stop` (Micropod uses its single embedded BuildKit engine — no separate builder containers to manage).
- **Not yet served:** `buildx bake`, `buildx du`, `buildx history`, `buildx imagetools create` (use `buildx build --platform ... --push` instead), `--call`, and `--check`.
- **Using upstream Docker CLI with Micropod:** `micropod docker install --use --builder auto` (default) wires the context's native builder automatically; `--builder remote` wires `micropod-buildkit` explicitly when needed.
