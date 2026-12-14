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

### Mutable Package-Cache Sharing, Promotion & Transfer Semantics

BuildKit solver-cache export (`--cache-to` / `--cache-from`) does not export mutable `RUN --mount=type=cache` directories. Micropod models mutable package/compiler caches through `PackageCacheCoordinator` (`Sources/MicropodCore/Services/PackageCacheMount.swift`) with explicit compatibility, sharing, trust, and durability contracts:

- **Compatibility key**: Every cache mount is scoped by `(trustNamespace, cacheID, platform, toolchain)` plus an optional `lockfileDigest`, along with persisted `creatorUID`, `creatorGID`, and POSIX `mode` metadata.
- **Sharing modes (`shared`, `private`, `locked`)**:
  - `locked`: serializes concurrent writers per `(trustNamespace, cacheID, platform, toolchain)` using an ordered async lock queue.
  - `private`: gives each concurrent writer an isolated APFS copy-on-write clone (`COPYFILE_CLONE`) that is discarded on release so concurrent jobs never collide.
  - `shared`: allows concurrent package managers (such as Go/Cargo module caches with internal lockfiles) to share the same `(trustNamespace, cacheID, platform, toolchain)` directory. World-writable modes (`0o002`) are refused, and `shared` never silently becomes a cross-namespace global writable directory.
- **Failed/cancelled builds vs verified generation publication**:
  - Writes made inside a `shared` or `locked` cache mount before a build fails or is cancelled are preserved in the working directory (matching upstream BuildKit — no blanket rollback).
  - Promoting or exporting a reusable package-cache generation writes immutable SHA-256 content-addressed blobs and a versioned `manifest.json` using staged `F_FULLFSYNC` writes before atomically swapping `current.json`. An interrupted or failed export is never published, and the last verified generation remains intact and addressable across owner restarts.
- **Trust-boundary enforcement**:
  - Untrusted jobs (for example pull requests) are always refused from publishing or promoting into a trusted namespace even when immutable file blobs deduplicate in the shared blob store.
  - Read-only fallback from a trusted baseline namespace into an untrusted builder must be explicitly authorized via `allowedReadNamespaces` and never grants write authority to the baseline.
- **Restore verification & separation from `--cache-from`**:
  - Fresh builders validate namespace authorization, platform/toolchain/lockfile compatibility, UID/GID/mode, quota, and every blob's SHA-256 checksum before atomically activating a restored working directory. Corrupt blobs or tampered manifests are rejected without touching existing local state.
  - Restore receipts (`PackageCacheRestoreReceipt`) record `packageCacheRestored` independently of `solverCacheFromHit`, so a BuildKit `--cache-from` solver hit is never reported as package-cache restoration.
  - Separate phase telemetry (`PackageCachePhaseMeasurement`) measures `cold`, `local-warm`, `fresh-builder-remote-restore`, `lockfile-invalidation`, and `toolchain-invalidation` distinctly.
- **Secret, SSH & transient session mount exclusion**:
  - Automatic cache snapshots and exports explicitly exclude `secret`, `ssh`, and `session` mount kinds (and refuse direct snapshot requests against them).
  - **Workload-controlled content boundary**: if a Dockerfile explicitly copies secret material into an ordinary cache mount or build output path, the engine cannot distinguish it from normal build artifacts; workloads remain responsible for keeping secrets out of cache paths.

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

---

## 6. Native Build Job Ownership, Builder Inventory & Lifecycle

Micropod owns a **single embedded BuildKit builder** (`micropod-hvf-buildkitd`, `MaxBuilderInstances = 1`) inside the
HVF engine so native API, CLI, UI, MCP, and Buildx clients share one content store, one solver cache, and one
admission controller without launching duplicate utility VMs.

- **Builder inventory artifact (`BuilderInventory`)**: pins `buildkitd`, `containerd`, and `runc` versions, socket
  paths (`/run/containerd/buildkitd.sock`, `/var/lib/micropod/buildkit.sock`), supported protocols (`grpc-h2c`,
  `session-hijack`, `buildkit-control-v1`), cache store ownership, and refuses startup if duplicate builder instances
  are detected.
- **Versioned job contract (`NativeBuildRequest`, `micropod.build/v1`)**: native API and Buildx submissions share one
  schema and produce equivalent immutable OCI output descriptors (`BuildOutputDescriptor`). Secret IDs are authorized
  via `SessionGrants`; transient secret values are never persisted to `build-jobs.json`.
- **Fair admission & bounded progress streams**: `BuildAdmissionPolicy` bounds concurrent builds, total memory, total
  CPUs, and per-subscriber event buffers (`MaxSubscriberBuffer`). A stalled subscriber sheds events with a counter
  rather than growing host/guest memory or blocking active builds.
- **Cancellation, detach & restart reconciliation**:
  - `disconnectPolicy: "cancel"` cancels source transfer, `RUN`, and export immediately and releases all held cache
    refs and sessions.
  - `disconnectPolicy: "detach"` allows the job to finish durably for later inspection by `jobID`.
  - After a builder restart, terminal records (`completed`, `failed`, `cancelled`) remain preserved, while in-flight
    `running`/`exporting` jobs transition to `outcome_unknown` with stale refs/sessions purged — never silently
    re-publishing or marking a nonzero exit as success.
