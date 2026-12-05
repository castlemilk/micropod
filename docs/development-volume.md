# Development volumes on macOS

`micropod storage dev-volume` moves selected trees to a sibling APFS volume: a projects directory, the npm, pnpm and Go stores, and Micropod's runtime data. Select any of them; none is required. The old paths keep working through symlinks. The volume uses the case sensitivity of the filesystem the data comes from. By default it is encrypted, with a passphrase entered in a macOS prompt. A source inside the projects tree, such as a workspace-specific pnpm store, moves with the projects. A separate store can share hard links with the workspace on the new volume.

## Plan and migrate

Get the active store path from the workspace that uses it. Configurations can vary between projects. For a workspace with a custom pnpm store, the following commands keep its current path and configuration.

```sh
projects="$HOME/projects"
store="$(cd "$projects/micropod" && pnpm store path)"
cd "$HOME"
micropod storage dev-volume plan --projects "$projects" --pnpm-store "$store"
micropod storage dev-volume create --projects "$projects" --pnpm-store "$store"
micropod storage dev-volume migrate
micropod storage dev-volume status --json
```

Pass an existing store. Omit the store options to migrate only projects. If you maintain multiple pnpm store versions, select their common store directory to include them all. `plan` reads the source and writes nothing. `create` provisions the volume, records its UUID in a private journal under `~/.micropod/dev-volume`, applies the indexing policy and remounts it. An operator can explicitly choose `--container diskN` or `--unencrypted` at provisioning. After creation, commands verify both the volume UUID and its original APFS container.

Run migration outside the source directories and close editors, shells or rig jobs using them. The CLI reports open process IDs. Migration copies as the login user, verifies bytes, modes, hard links, symlinks, macOS extended attributes, flags and ACLs, then atomically switches each top-level path. A top-level path with its own mount, or an embedded filesystem detected during verification, stops the migration. Each tree has a separate commit point. Its journal and filesystem state allow the same command to continue after interruption.

Budget space for the verified destination copy and the retained source. Transfers stage a verified copy before switching paths. Micropod groups eligible APFS clones by source device, clone family and content hash. It recreates byte-identical files as independent copy-on-write clones on the destination and preserves each file's metadata. Diverged contents remain independent. Files with special flags and destinations without clone support can retain full copies. Allow for the temporary full-copy space during migration. The CLI prints the original backup path for each tree in JSON status. A new migration after restore starts a new generation and retains previous copies.

## Caches or engine data without projects

Projects are optional. A build rig can move only its shared stores, only Micropod's runtime data, or both:

```sh
cd "$HOME"
micropod storage dev-volume plan --go-build-cache "$(go env GOCACHE)" --go-mod-cache "$(go env GOMODCACHE)" --unencrypted
micropod storage dev-volume create --go-build-cache "$(go env GOCACHE)" --go-mod-cache "$(go env GOMODCACHE)" --unencrypted
micropod storage dev-volume migrate --dry-run
micropod storage dev-volume migrate
```

`--engine` adds Micropod's runtime data, including the hvf machine's disk images. Pass it to `plan` or `create`, or enroll it later with `add --engine`. `add-caches` is another name for `add`. `migrate` hands the data to `micropod storage set <payload>/runtime --migrate`, and `restore` hands it to `micropod storage reset --migrate`. Both refuse while the hvf machine runs. Run `micropod machine stop` first; running containers stop. The copy keeps the disk images sparse. The machine writes no file system events for its open disk images, so move them to free internal space, not to reduce event load.

An encrypted volume stays locked after every restart until `micropod storage dev-volume mount` unlocks it at a prompt. Use `--unencrypted` on a machine that has to come back unattended. Its data is then protected by the Mac's hardware keys, not by the login password. With `--engine`, and on a Cuttlefish rig, `plan` and `create` require an explicit `--encrypted` or `--unencrypted`, and `add --engine` on an encrypted volume requires `--encrypted`. `dev-volume status`, `storage show` and `machine status` say when the engine's data is on a locked or unmounted volume.

## Dry runs

`migrate --dry-run` and `restore --dry-run` list each copy, link and retained original, the directories whose users must close, and the engine command, and change nothing. `share --dry-run` prints the share registration. `plan` reports free space in the APFS container. Each tree needs its own size free while it is copied, and its original stays next to the old path until you delete it.

## Containers and the volume

The hvf machine shares one host directory with its containers, the home directory. It accepts a bind source only when the path is inside that directory and resolves there without leaving it. A symlink from `~/projects` to `/Volumes/…` leaves it, so the engine refuses `-v ~/projects/app:/src` after a migration.

`share` registers a migrated tree's copy on the volume as an engine share named `dev-<tree>`, `dev-projects` by default. Containers that use the host socket may bind it read-write, as they can bind the home directory:

```sh
micropod storage dev-volume share --dry-run
micropod storage dev-volume share
micropod machine restart   # once; running containers stop
docker run -v "$(cd ~/projects/app && pwd -P):/src" alpine ls /src
```

The machine attaches a new share when it starts. Bind by the volume path that `pwd -P` prints. A bind through the link is still refused. Extra shares do not get the workspace's change notifications or its 60-second attribute caching, so builds that read many files through such a bind are slower than through the home workspace.

## What the volume changes for file system events

- `fseventsd` keeps a persistent event history in `.fseventsd` on each volume. `no_log` stops that history for this volume only, and only from the next mount. That is why `create` remounts the volume. On two rigs, volumes kept writing history pages after `no_log` appeared, until the next restart.
- Live notifications continue. Every watcher whose path covers a file on the volume still receives its events. `fseventsd` itself cannot be turned off, and the startup volume keeps its history.
- The hvf machine watches the whole home directory through FSEvents, with file-level events and no batching, so it can refresh what containers see. Changes to a tree that moved to `/Volumes/…` no longer reach that watcher.
- Spotlight stops indexing the volume. `mds` still receives its events and discards them.

## Reuse npm and Go caches across checkouts

Use the tool-reported paths from the checkout and toolchain you build with. On an existing development volume, the following enrolls the three active stores in its journal. Each path must already be an existing, user-owned directory. For a top-level symlink to an external store, supply its physical directory. An npm project with a project-specific cache configuration will continue using that setting.

```sh
npm_cache="$(npm config get cache)"
go_modules="$(go env GOMODCACHE)"
go_build="$(go env GOCACHE)"
cd "$HOME"
micropod storage dev-volume add-caches \
  --npm-cache "$npm_cache" --go-mod-cache "$go_modules" --go-build-cache "$go_build"
micropod storage dev-volume migrate
```

The same flags work with `plan` and `create`. Sources selected twice or nested inside a selected tree move once. The package managers keep using their established paths. Each checkout owns its installed `node_modules` and build outputs. Go keeps its normal module archive, extracted module and build artifacts in their respective stores. Micropod retains the original migration backups separately.

For trusted jobs on a persistent Linux worker, mount the same guest-local volume at the tool's cache path in each fresh container. Reuse a volume per tool and trust boundary. On the Micropod Docker shim, bind-mounting a shared host directory at `/root/.npm`, `/go/pkg/mod` or `/root/.cache/go-build` acquires the live shared view for that source. The bind request returns its ID and path directly. Inspect and list continue to report the current size. The guest qualification exercises the named-volume path, and the macOS socket qualification exercises the shim's shared-filesystem bind protocol.

## Remount, repair and restore

```sh
micropod storage dev-volume status --json
micropod storage dev-volume remount
micropod storage dev-volume mount
micropod storage dev-volume repair
micropod storage dev-volume restore
```

`remount` requests an ordinary unmount and mount. Close volume users first. `mount` resolves the recorded device and prompts macOS to unlock an encrypted volume when required. `repair` reapplies the volume's ownership and indexing settings. Remount during an idle window after restoring a missing event-log marker. `restore` brings the **current** contents back to the original paths, including edits and deletions made after the move. It also retains the pre-migration backups and the volume copy. `status --json` gives the payload path, mount state, Spotlight's actual report and the observable state of the FSEvents marker.

Micropod requests Spotlight indexing off with `mdutil -i off` on this volume and creates `.metadata_never_index` and `.fseventsd/no_log` there. The latter opts the volume out of the persistent filesystem event history. Tools that rely on that history can need a rescan. Live file notifications and other volumes are outside the policy. The source ideas are [repos-volume.sh](https://github.com/elithrar/dotfiles/blob/main/repos-volume.sh), [disable-apple-tracking](https://github.com/rayhanadev/disable-apple-tracking) and [Apple's FSEvents guide](https://developer.apple.com/library/archive/documentation/Darwin/Conceptual/FSEvents_ProgGuide/FileSystemEventSecurity/FileSystemEventSecurity.html).

## Micropod runtime data and disk caches

pnpm's automatic import mode can clone package files on APFS when the workspaces and store share a volume. On Gamma, 16 installs of the same package shared 32 APFS clone families. The migration keeps the existing pnpm configuration. Run `python3 scripts/bench_pnpm_storage.py --apfs` on the target filesystem to verify automatic import, hard links and copying with the installed pnpm version.

Projects, pnpm's store and Micropod's VM disk store have separate owners. To move the VM data as well, enroll it with `add --engine` and schedule an idle window: `migrate` refuses while the hvf machine runs. Keep prepared disk images and their writable clones on the same APFS volume. [Runtime storage](storage-location.md).

## Measure a persistent Linux kernel

A Micropod sandbox requested with `rootless_docker` supplies one Linux kernel to its inner Docker containers for the lifetime of that allocation. The default Apple engine uses a VM per container. A Docker adapter pointed at another product measures that product's kernel. The persistent, shared Linux execution domain for ordinary Micropod workloads is tracked in [#202](https://github.com/castlemilk/micropod/issues/202). [Native rootless qualification](../ROOTLESS-SANDBOX-VALIDATION.md).

Use an idle, running Micropod rootless allocation. Its image needs a Docker client, a live rootless socket, delegated CPU and memory controllers, and the same pre-pulled native Alpine fixture as the controls. Use the socket path and allocation ID reported by that rig. The user executing the benchmark inside the allocation needs access to that socket. If the Connect endpoint requires an issued session credential, pass the complete Authorization header value in the local environment variable `MICROPOD_BENCH_AUTHORIZATION`. The benchmark sends it only to the specified local Micropod endpoint. The benchmark creates only its own short-lived containers and leaves the allocation running.

```sh
image='alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc'
python3 scripts/bench_live_kernel.py --engine rig-pair --api http://127.0.0.1:45454 \
  --allocation "$ALLOCATION_ID" --socket /run/user/1000/docker.sock \
  --orbstack-socket "$HOME/.orbstack/run/docker.sock" --image "$image" --json rig-pair.json
python3 scripts/bench_live_kernel.py --engine micropod --api http://127.0.0.1:45454 \
  --allocation "$ALLOCATION_ID" --socket /run/user/1000/docker.sock --image "$image" --json micropod-kernel.json
python3 scripts/bench_live_kernel.py --engine orbstack --socket "$HOME/.orbstack/run/docker.sock" \
  --image "$image" --json orbstack-kernel.json
python3 scripts/bench_live_kernel.py --engine linux-docker --socket /var/run/docker.sock \
  --image "$image" --json linux-kernel.json
```

The benchmark compares two overlapping containers' Linux boot ID, requires distinct PID and mount namespaces, and verifies cgroup CPU and memory values. Each timed container has one CPU, 256 MiB and no network. It must return the expected status, stdout, stderr and boot ID. A Micropod result also requires the independent boot ID of the enclosing allocation and the same Micropod allocation before and after all batches. Linux uses the local engine host. OrbStack uses the Mac Docker client and its local Unix socket. The default Micropod clock runs on the requesting Mac and includes the Connect transport. The optional `--engine micropod --clock guest` uses Python 3.8+ inside the allocation to isolate the guest Docker latency. The paired command uses a single Mac clock, alternates both engines across blocks, verifies the same native image on distinct kernels and records each daemon's CPU and memory allocation.

The default scales are 1, 4, 8 and 16 simultaneous clients, with five blocks per scale. Batch wall times include the Docker client, launch, guest execution, auto-removal and client return. VM provisioning and image pulls happen outside the measured interval. A physical comparison should use the same idle Mac, engine budgets, image architecture and digest, and record each allocation's cold-to-ready time separately. [Measured results](benchmarks/2026-11-19/warm-kernel-and-volumes.md).

## Physical Apple Silicon comparison

Run on the Mac that owns the Micropod allocation. Supply the installed peer sockets. Each block rotates engine order, uses the Mac's clock, checks native ARM64 images and distinct Linux boot/daemon identities, and records allocated CPU and memory. Match the guest CPU budgets for scaling comparisons. The two saved Ubuntu ARM64 references provide per-scale batch times for the warm container target.

```sh
refs=docs/benchmarks/2026-11-19
python3 scripts/bench_live_kernel.py --engine rig-matrix --api "$MICROPOD_URL" \
  --allocation "$ALLOCATION_ID" --socket /run/user/1000/docker.sock \
  --desktop-socket "$HOME/.docker/run/docker.sock" --orbstack-socket "$HOME/.orbstack/run/docker.sock" \
  --image 'alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc' \
  --ubuntu-reference "$refs/live-kernel-arm64.json" --ubuntu-reference "$refs/live-kernel-arm64-repeat.json" \
  --json apple-matrix.json
```

For full package jobs add `--package-image micropod-offline-cache:bench` and load the same ARM64 image archive into each selected daemon, including the inner Micropod Docker daemon. The optional `packages` workflow produces this archive and its Ubuntu receipt. A new job gets an isolated checkout and reuses three guest-local volumes inside the warm kernel. The benchmark removes the sources, checks empty caches fail offline, executes the installed Node module and Go binary, checks warm Go compiler traces, and verifies the original shared payloads remain in place. Each timed package batch includes container creation, work, validation, removal and client return. Package jobs request one CPU and 1 GiB. Add `--ubuntu-reference "$refs/package-containers-ubuntu-arm64.json"` with the matching toolchain to get per-engine package ratios as well as launch ratios. [Measurements and raw receipts](benchmarks/2026-11-19/apple-warm-caches.md).

The manual `apple-rig` suite accepts the label of a physical runner already registered for this repository. It runs the same client-clock matrix and uploads the raw receipt. Set `MICROPOD_BENCH_API`, `MICROPOD_BENCH_ALLOCATION`, `MICROPOD_BENCH_SOCKET` and the applicable peer socket variables (`MICROPOD_BENCH_ORBSTACK_SOCKET`, `MICROPOD_BENCH_DESKTOP_SOCKET`, `MICROPOD_BENCH_COLIMA_SOCKET`) on that worker. Configure at least one peer. The receipt records the Micropod server version and source revision. Set `MICROPOD_BENCH_REVISION` to the commit under review when qualifying a specific build. The ordinary `storage` suite verifies remount, offline builds and restore. Select `storage-scale` for the additional 1/4/8/16 filesystem metadata sweep.
