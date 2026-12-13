# Operating the Micropod engine

The engine is the **hvf machine**: one Linux VM per user under `~/.micropod/hvf` (`MICROPOD_HVF_ROOT`), booted by
`micropod-vmm`, with containerd inside and a Docker Engine API socket at `~/.micropod/hvf/run/docker.sock`. This page
covers setting it up, sizing it, what it can mount, the app and the services around it, and the messages that need no
action. Updates are in [update-system.md](update-system.md); extra host directories in
[project-runner-volumes.md](project-runner-volumes.md). [AGENTS.md](../AGENTS.md) has the quick reference: which
commands are safe and which interrupt work.

## Set it up

```bash
micropod setup --dry-run                              # the plan; changes nothing
micropod setup --headless --autostart --docker --use  # a rig or a Mac without the app
```

`--headless` already implies `--autostart`, `--docker` and `--use`. It runs ten steps, each reported as done, kept,
skipped or failed:

| Step | What it does |
| --- | --- |
| runtime files | copies `micropod-vmm`, the kernel, the initrd and the guest tools from the app bundle or the CLI package |
| disk | clones the package's base disk (`hvf-base-disk.ext4`, or decompresses `.ext4.zst`) |
| cache disk | creates a sparse ext4 disk for dependency caches |
| start | launchd starts the machine when `--autostart` loads its LaunchAgent; otherwise setup starts it |
| default runtime | leaves the default runtime alone unless `--make-default` (a fresh install defaults to `hvf`) |
| autostart | the LaunchAgent `com.skunkworq.micropod.machine` (`micropod machine autostart on`) |
| api | the LaunchAgent `com.skunkworq.micropod.api` |
| links | `~/.local/bin/micropod` and `micropod-mcp` |
| sandbox-kernel | refreshes the sandbox kernel when one is available |
| docker | the docker context `micropod`, selected (`micropod docker install --use`) |

Without `--headless`, setup runs the first five steps and adds only what `--autostart`, `--docker` and `--use` ask for.
Running it again keeps what is there.

## What a new machine gets

| Resource | Default | Where it comes from |
| --- | --- | --- |
| vCPUs | 4 | `HVFMachineConfig` `cpus` ([HVFMachineLayout.swift](../Sources/MicropodRuntime/HVF/HVFMachineLayout.swift)) |
| memory | 4 GiB | `HVFMachineConfig` `memoryMiB` (4096) |
| OS disk | 4 GiB | the size of the base disk setup clones (`SIZE_MB=4096` in [ci/build-base-disk.sh](../ci/build-base-disk.sh)) |
| cache disk | 32 GiB | `HVFMachineBootstrap.defaultCacheDiskBytes` |

`--cpus` and `--memory-mib` size a new machine. `--disk-size` (default 64g) applies only to a disk made from an OCI
image (`--disk-image`); the cloned base disk keeps its 4 GiB. Grow it afterwards (next section).

## Size it for CI

The defaults are too small for CI. Images, containers, volumes and BuildKit's cache live on the OS disk, and 4 GiB
fills after a few images. Four vCPUs and 4 GiB of memory suit a laptop, not parallel CI jobs.

Leave the Mac about 2 cores and about 30% of its memory:

| This Mac | vCPUs | memory | `machine resources` allows up to |
| --- | --- | --- | --- |
| 10 cores, 16 GB | 8 | 8 GiB | 8 GiB |
| 12 cores, 32 GB | 10 | 22 GiB | 24 GiB |
| 14 cores, 64 GB | 12 | 44 GiB | 48 GiB |
| 18 cores, 128 GB | 16 | 88 GiB | 96 GiB |

The upper bound is the Mac's memory less a quarter of it (at least 8 GiB) kept for macOS. For a CI rig, give the OS disk
at least 128 GiB and the cache disk 64 to 128 GiB. Both disks are sparse: the Mac stores only what the guest writes.

```bash
micropod machine resources                                    # now, next start, in use, bounds
micropod machine resize --cpus 16 --memory 88g --disk 128g --cache-disk 128g --dry-run
micropod machine resize --cpus 16 --memory 88g --disk 128g --cache-disk 128g
micropod machine resize --restart                             # apply now; refused while containers run
```

| Change | When it applies |
| --- | --- |
| `--cache-budget`, `--cache-max-age`, `--cache-min-free` | at once |
| `--cpus`, `--memory` | at the next restart |
| `--disk`, `--cache-disk` | grown offline before the next boot; a disk never shrinks |
| `--restart` | restarts now; while containers run it refuses and keeps the change, unless `--force` (stops them) |
| `--revert` | drops a change that has not applied yet |

If the first boot with a new size fails, the supervisor goes back to the previous vCPUs and memory and records why.
Details: [shared-engine-rig.md, Sizing the machine](shared-engine-rig.md#sizing-the-machine).

## docker on a Micropod Mac

Micropod ships its own `docker` command, `micropod-docker`, inside the app ([docker-cli.md](docker-cli.md)). It is
Micropod's program, not Docker's, so a Mac with nothing from Docker Inc. installed is served. It serves the
container, image, volume, network and system commands, registry logins, builds and compose (`run`, `exec`, `ps`,
`logs`, `pull`, `push`, `login`, `build`, `images`, `compose up`, … ; `serves` in `micropod docker cli status`; logins
are kept in the login keychain through Micropod's API, never in `config.json`; builds run on the engine's BuildKit;
`docker compose` is built in, no plugin).

The rule: `micropod setup --docker` (the app's first run, `--headless`), the app at launch and `micropod update
replace` (where docker is wired to the engine) link it as `docker` and `docker-compose` in `~/.micropod/bin` and
`~/.local/bin` only when no other container engine (Docker Desktop, OrbStack, Rancher Desktop, Colima, a podman
machine) is installed (setup and `micropod docker cli status` name the engine that keeps it off); `micropod docker
cli install`, typed, links it regardless, and a bare docker client such as Homebrew's formula is not an engine.
Another program's `docker` in `~/.local/bin` is left alone, with a note naming it, unless `install --force` (a file
is kept as `docker.pre-micropod.bak`). Homebrew's or Docker Desktop's docker elsewhere is never touched; when it still comes first
on PATH, one note names it and the one command that changes that (`brew uninstall docker`, or
`export PATH="$HOME/.local/bin:$PATH"` in the shell profile). `micropod docker cli uninstall` opts out: setup, the app
and updates leave it unlinked until `install` is run again.

| Command | What it does |
| --- | --- |
| `micropod docker cli install [--force]` | links it; idempotent, downloads nothing (`--on-path` is accepted; it is the default) |
| `micropod docker cli status [--json]` | installed, what it serves, the `docker` PATH reaches and any other before it or hidden by it, its version, the engine, `modified`, `optedOut`, `defaultOnPath` and the `otherEngine` that keeps it off; exits 0 |
| `micropod docker cli uninstall` | removes Micropod's links, nothing else, and keeps them off |

Anything it does not serve fails with "not supported yet" and docker's exit code. A command reaches the machine's socket
unless an endpoint was configured: one that answers as a Micropod engine (a Cuttlefish runner's socket, for example) is
used silently; any other is used as configured (named with `-H` or `--context`, silently, as docker uses it; chosen by
the environment or the current context, with one stderr line on a terminal saying it is not the Micropod engine); only a local
socket that is gone or refuses connections is replaced by the machine's, with one stderr line, and only for a command
that changes nothing (`ps`, `images`, `inspect`, `logs`, …); any other command fails as docker fails, with a line naming
`docker context use micropod`.
`MICROPOD_DOCKER_PASSTHROUGH=1` keeps docker's choice, silently, except an endpoint docker reaches over TLS, which is
refused rather than sent plain HTTP.

## Machine commands

| Command | What it does | Interrupts containers |
| --- | --- | --- |
| `micropod machine status [--json]` | phase, pids, restarts, endpoints, capabilities | no |
| `micropod machine start` | boots it and waits for Docker | no |
| `micropod machine stop` | powers the guest off | **yes, at once** |
| `micropod machine restart` | stop, then start | **yes, at once** |
| `micropod machine install …` | installs or changes assets; refuses while the machine runs | `--replace-disk` discards images, containers and volumes |
| `micropod machine autostart on\|off\|status` | the LaunchAgent that starts the machine at login and stops it cleanly at logout | `on` and `off` refuse while containers run, unless `--force` |
| `micropod machine resources`, `resize` | size; see above | only `resize --restart --force` |
| `micropod machine disk [grow]` | disk sizes; grows a stopped machine's disks | no |
| `micropod machine capacity`, `top`, `logs` | headroom, per-container use, console log | no |
| `micropod machine docker-endpoint` | prints `unix://…/run/docker.sock` for `DOCKER_HOST` | no |
| `micropod machine cache policy [--image-names …]` | the policy every container gets; see below | no; applies at once |
| `micropod cache pressure`, `micropod cache explain <scope>/<unit>` | the cache disk's pressure (ok, warn, critical; what a pass could free and what is pinned), and why one unit is or is not evictable | no |
| `micropod cache policy --unit-cap 50% --cap-idle 6h …` | the janitor's caps, watermarks, live trim (experimental and off by default; owner only) and schedule ([shared-engine-rig.md](shared-engine-rig.md#units-in-use-caps-and-the-pressure-signal)) | no; applies at once |
| `micropod cache reclaim [--system] [--budget 2m]` | gives the Mac back the space the caches freed: discards (FITRIM) the free blocks of the cache disk, and with `--system` of the OS disk, so the machine's sparse disk images shrink; only blocks the filesystem reports free, within the janitor's pass budget. Automatic bounded FITRIM is enabled by default (once passes have freed 1 GiB, at most every 10 min, for 30 s, 1 MiB `minlen`); pass kernel argument `mp.cache_reclaim=off` to opt out. Owner only over the API | no |
| `micropod machine host-ports [show\|allow\|deny]` | the Mac's loopback ports containers reach; see below | no; at the next start |
| `micropod machine host-reach [show\|refuse\|allow]` | whether containers reach the Mac's own addresses; see below | no; at the next start |

The MCP tool `machine_control` and the API's `ControlMachine` refuse a stop or restart while containers run unless
`force` is set. The CLI's `machine stop` and `machine restart` do not check.

### Unified Machine & VM CLI Matrix

| Operation | Shared HVF Engine (`micropod machine`) | Persistent Linux VMs (`micropod vm`) | Apple Containers (`micropod machines`) |
| --- | --- | --- | --- |
| List / status | `micropod machine status [--json]` | `micropod vm ls [--json]`, `micropod vm status <name> [--json]` | `micropod machines` |
| Full inspect | `micropod machine status --json` / `resources --json` | `micropod vm inspect <name>` (JSON: config, sockets, mounts, snapshots) | `micropod inspect <id>` |
| Create / install | `micropod machine install …` | `micropod vm create <name> [distro\|image]` | `micropod run --runtime apple …` |
| Start / stop / restart | `micropod machine start\|stop\|restart` | `micropod vm start\|stop\|restart <name> [--force]` | `micropod start\|stop\|restart <id>` |
| Shell / exec | `micropod exec <container> -- <cmd>` | `micropod vm shell <name>`, `micropod vm exec <name> [-it] [-e K=V] [-w dir] -- <cmd>` | `micropod exec <id> -- <cmd>` |
| Snapshots / clone | APFS disk clone during offline grow / payload rollback | `micropod vm snapshot <name> <snap>`, `micropod vm clone <src> <dst> [--snapshot <snap>]` | `micropod sandbox checkpoint` |
| Logs & remove | `micropod machine logs` | `micropod vm logs <name> [-n N]`, `micropod vm rm <name…> [--force]` | `micropod logs <id>`, `micropod rm <id>` |

### Bounded Activation & Maintenance Guards

Reads (`micropod status`, `micropod ps`, `micropod images`, `micropod volume ls`, `micropod machine status`, `micropod runtime ls`) never boot a stopped HVF machine. On-demand activation (`HVFMachineClient.ensureRunning` and `readinessStartingWhenDown`) coalesces concurrent starters under `run/start.lock` and refuses to boot when:

- the machine was explicitly stopped (`stoppedOnRequest` in `run/state.json`), for background readiness probes;
- an active rig drain (`run/drain.json`, not expired) is in effect (`micropod machine drain release` clears it);
- an HVF payload update, rollback, or offline disk grow holds `run/update.lock` or `run/install.lock` (only the update transaction itself passes `allowDuringMaintenance: true` to probe the trial payload);
- a storage relocation is holding the relocation guard.

### Disk Expansion Capabilities by Engine

| Engine / Disk | Online Live Resize | Safe Offline Growth | How It Works & Recovery Guarantee |
| --- | --- | --- | --- |
| HVF OS disk (`disk.ext4`) & cache disk (`caches.ext4`) | No (`sparse_super2`, no resize inode) | **Yes** (`micropod machine disk grow` / `machine resize --disk …`) | Clones the disk via APFS `clonefile` to `.grow-*`, extends the sparse clone, runs an offline maintenance boot (`mp.disk_grow=1`) with `e2fsck` + `resize2fs` + `e2fsck`, verifies the grown ext4 superblock matches the target size, and atomically `rename()`s + `F_FULLFSYNC`s over the disk. Any failure or kill before `rename()` leaves the original disk byte-for-byte untouched and deletes `.grow-*` on the next grow. Disks are never shrunk. |
| Persistent Linux VMs (`micropod vm`) | No | Create-time size (`--disk <GiB>`) & APFS CoW snapshots/clones | Each VM clones a cached sparse ext4 base disk with APFS `clonefile` (zero additive blocks until written). |
| Isolated Sandboxes (`micropod sandbox`) | No | Ephemeral per-run disk (`--disk`) + checkpoints | Sparse ext4 clone per run; discarded on exit unless checkpointed. |
| Apple Containers (`apple`) | Engine-managed | Engine-managed | Managed by Apple's `container` / Containerization framework; no manual block resize path. |

### Guest Kernel Inventory, Profiles & Provenance

The HVF engine, `micropod vm`, and HVF sandboxes boot a reproducible ARM64 **Linux 7.3.5** kernel (`vmlinux-hvf`) built by [ci/build-worker-kernel.sh](../ci/build-worker-kernel.sh) from a SHA-256-pinned upstream tarball (`8f293f83d54f0b7b9be56863ebc5e4ea79d73e530b4ae55c572be97ef39f0990`, `GPL-2.0-only`):

- **Required built-in features verified on every build:** `NET_NS`, `CGROUP_SCHED`, `MEMCG`, `CGROUP_PIDS`, `EXT4_FS`, `OVERLAY_FS`, `VIRTIO_PCI`, `VIRTIO_BLK`, `VIRTIO_NET`, `VIRTIO_CONSOLE`, `VIRTIO_VSOCKETS`, `VIRTIO_FS`, `MACVLAN`, `IPVLAN`, `NETKIT`, `NETFILTER_INGRESS`, `NETFILTER_EGRESS`, `NF_TABLES_INET`, `NF_TABLES_NETDEV`, `NF_CONNTRACK`, `NF_NAT`, `NFT_NAT`, `NFT_CT`, `NET_SCH_FQ`, and `BPF_STREAM_PARSER`.
- **Supported build profiles:** `full` (4 KiB pages, `PREEMPT`), `full-cubic` (`-micropod-cc`, adds `TCP_CONG_CUBIC`), `full-scx` (`-micropod-scx`, adds `BPF_JIT_ALWAYS_ON`, `DEBUG_INFO_BTF`, `SCHED_CLASS_EXT`), `full-16k`, `full-mthp`, `full-no-mlx5`, and `lazy` (`PREEMPT_LAZY`).
- **Provenance, verification & rollback:** `ci/build-worker-kernel.sh` writes `PROVENANCE.json` (source archive SHA-256, profile, compiler/linker/make versions, `Image` and `.config` SHA-256s, `GPL-2.0-only`) alongside `SHA256SUMS`. Every release seals `vmlinux-hvf` inside the Ed25519-signed `release-manifest.json` (`scripts/verify_release_payload.sh` checks ARM64 `ARMd` magic and Developer ID bundle sealing), and failed payload upgrades automatically roll back to the previous verified kernel/VMM generation (`micropod update hvf rollback`).

## What containers reach and write

Three settings decide what jobs on a shared machine can touch beyond their own containers. All three are the owner's:
the CLI sets each, and no API route changes the last two.

| Setting | Command | machine.json | Applies |
| --- | --- | --- | --- |
| whose image names a job's tag, build, load and pull write | `micropod machine cache policy --image-names family\|shared` | `cache.imageNames` (absent: `shared`) | at once |
| the Mac's loopback ports containers reach at `10.42.0.1:<port>` | `micropod machine host-ports allow\|deny <port>…` | `allowHostPorts` | at the next start |
| whether containers reach the Mac's own addresses and the networks only it reaches | `micropod machine host-reach refuse\|allow` | `hostReach` (absent: `refuse`) | at the next start |

```bash
micropod machine cache policy --image-names family   # each job family's names are its own
micropod machine host-ports allow 7678                # says "restart pending" while the running machine differs
micropod machine host-reach refuse
micropod machine restart                              # applies the last two; only while nothing runs
micropod machine status --json | jq '{imageNames: .cachePolicy.imageNames, hostPorts, hostReach}'
```

Each command validates before it writes machine.json (with the same atomic writer as every other change), refuses a
value it does not know without writing anything, takes `--json`, and never restarts the machine: `host-ports` and
`host-reach` print whether a restart is pending (`restartPending` in `--json`). A change that exposes more says what in
a `warning:` line: `--image-names shared` lets any job write the names this Mac's owner runs by tag, `host-ports allow`
lets every container, of any trust tier, reach whatever listens on that port, and `host-reach allow` lets containers
reach every service on the Mac's own addresses and every network only it reaches (VM bridges, VPNs).

Over the API, `imageNames` is changed only on the owner's private socket (`PUT /v1/caches/policy`, `SetCachePolicy`,
the MCP tool `cache_policy_set`), as are the other policy fields that change a container's trust tier or where its
dependencies come from (`dockerSocket`, `defaultLimits`, `defaultTrust`, `proxyUntrusted`, `goProxy`, `npmRegistry`,
`allowedScopes`, `defaultScope`); a request over loopback TCP that names one is refused with `permission_denied`. No
API route changes `allowHostPorts` or `hostReach`. `GET /v1/caches/policy` reports `imageNames` (what machine.json
says) and, while the machine runs, `imageNamesApplied` (what its guest applies). Writers of machine.json from these
commands and the policy API take `run/config.lock` around their load, change and save. Details:
[shared-engine-rig.md](shared-engine-rig.md#imagenames-family-default-shared) and
[The Mac's own services](shared-engine-rig.md#the-macs-own-services).

### Host gateway names across engines

| Engine / Network Mode | Host Gateway Name | Resolves To | Enforcement & Isolation |
| --- | --- | --- | --- |
| HVF container (default bridge or user-defined bridge) | `host.micropod.internal` | `10.42.0.1` (authoritative local DNS via `docker_dns` / `vmm-net`, `AAAA` returns `NODATA`) | Only ports explicitly allowlisted via `micropod machine host-ports allow` (and the configured depproxy port) reach host loopback; all other ports are refused by `vmm-net`. `--add-host <name>:host-gateway` maps to the container bridge gateway (`10.90.x.1`) for published-port relay. |
| HVF container (`--internal` bridge) | `host.micropod.internal` | `NXDOMAIN` (not resolved) | Internal networks have no egress and cannot resolve or reach the host gateway. |
| HVF container (`--network none`) | none | unresolvable / unreachable | Loopback-only namespace; no interface or route to `10.42.0.1`. |
| HVF persistent Linux VM (`micropod vm`) | `host.micropod.internal`, `host.docker.internal` | `10.42.0.1` (`/etc/hosts`) | Same `vmm-net` egress gateway rules as the HVF machine. |
| Isolated sandbox (`micropod sandbox run`) | `host.micropod.internal` | Sandbox gateway IP (when `--expose-host` is set) | Offline by default; host ports require explicit `--expose-host`. |
| Apple Containers / External Docker engine | Engine-native (`host.docker.internal` on Docker Desktop / OrbStack) | Engine-managed | External Docker engines retain their own host-gateway conventions. |

## Bind mounts: one workspace root

The machine shares one host directory, the workspace: your home directory unless `machine.json` says otherwise
(`micropod machine install --workspace <dir>` with the machine stopped; `--workspace ""` turns host bind mounts off). A bind source must be
inside it. Anything else is refused with `bind source is outside the configured workspace`. That includes:

- `/tmp` and `/private/tmp`;
- `$TMPDIR` (`/var/folders/…`), where some tools write files they then bind-mount;
- `/Volumes/…` and any other volume.

Put the files under `$HOME`, or set `TMPDIR` to a directory under `$HOME` for a tool that binds temporary files. For
data that must stay on another volume, attach it as an extra share and grant it
([project-runner-volumes.md](project-runner-volumes.md)).

A bind may not reach the machine's own directory, `~/.micropod/hvf`. A bind source inside it is refused, and a bind
that covers it (`-v $HOME:/h`) shows an empty directory there.

## A Mac whose only engine is Micropod

On the owner's Macs (Gamma-128GB, Gamma-64GB and the other Cuttlefish rigs) every container runs on the machine:
builds, pushes, smoke tests, compose stacks, Testcontainers and, where the owner allows privileged containers, kind.
No other runtime is installed, started or selected there. The commands, and what does not work, are in
[AGENTS.md, "Images and clusters"](../AGENTS.md#images-and-clusters-build-push-test).

Check a Mac:

```bash
docker context show            # micropod
micropod machine status        # machine: running; engine: micropod; docker build: ready
micropod docker status         # buildx, compose, credential helpers; "other runtimes:" should list none
docker context ls              # only micropod (and the built-in default)
```

The docker CLI's pieces can still come from another runtime's app after that runtime is gone, or break when it is
removed. On a Mac that had Docker Desktop, `~/.docker/cli-plugins/docker-buildx` and `docker-compose`,
`/usr/local/bin/docker-credential-osxkeychain` (the `credsStore`) and `/var/run/docker.sock` are links into
`/Applications/Docker.app` or its socket. Before Docker Desktop is removed, give the CLI its own copies, then check
`micropod docker status` again:

```bash
brew install docker-buildx docker-credential-helper    # docker-compose too, if it is not installed
c=$(mktemp) && jq '.cliPluginsExtraDirs = ["/opt/homebrew/lib/docker/cli-plugins"]' ~/.docker/config.json >"$c" && mv "$c" ~/.docker/config.json
rm ~/.docker/cli-plugins/docker-buildx ~/.docker/cli-plugins/docker-compose   # the links into Docker.app
docker context rm desktop-linux
micropod docker install --system-socket                # prints the sudo command that links /var/run/docker.sock here
```

A buildx builder left on a removed runtime's context (`docker buildx ls` shows it with `error`) is harmless; remove
it only if it is yours. When something does not work on the machine, stop and report the command and its exact
error (and `micropod machine status`); do not move the work to another engine.

## The app and the services

The menu bar icon is the Micropod app. It shows only while the app runs. The app adds no login item of its own: add
`Micropod.app` in System Settings → General → Login Items to have it at login. The engine does not need the app.

| Piece | Runs as | At login | After a crash |
| --- | --- | --- | --- |
| Micropod.app (menu bar, windows, Sparkle updates) | the app | only with a login item | not restarted |
| The machine, with autostart on | LaunchAgent `com.skunkworq.micropod.machine` running `micropod machine serve --link-socket` | started | see below |
| The machine, without autostart | a detached supervisor started by `machine start`, `micropod run --runtime hvf` or the API | not started; the next on-demand start boots it | see below |
| The API (`~/.micropod/api.sock`, `:45454`) | LaunchAgent `com.skunkworq.micropod.api` (setup `--headless`), else the app's own agent | started (LaunchAgent) | the LaunchAgent restarts a crashed API |
| Retained services (`docker-shim`, `api-server`, `shared-fs`) | LaunchAgents `com.skunkworq.micropod.service.<id>`, registered by the app on a host with the dedicated Apple runtime | started | restarted (`KeepAlive`) |

The supervisor relaunches a VMM that exits unexpectedly, after 1 s at first and up to 30 s later. It gives up after five
rapid failures in a row (each before the engine answered or within a minute of its launch) and marks the machine
`failed`. launchd restarts a supervisor that
crashed, not one that gave up or one stopped with `micropod machine stop`. At logout or shutdown launchd sends the
supervisor SIGTERM, and the guest powers off cleanly. Without autostart nothing stops it cleanly at logout.

Quitting the app stops only the agents it started itself. The machine, the LaunchAgents and their containers keep
running.

## Messages that need no action

| Message | Where | What it means |
| --- | --- | --- |
| `note: did not link /Users/<you>/.micropod/docker.sock: failedPrecondition: another daemon is actively listening on /Users/<you>/.micropod/docker.sock; stop it or pass --force to replace it with the HVF socket` | `machine start`, `machine restart`, `logs/supervisor.log` | Another process listens on `~/.micropod/docker.sock`, for example Micropod's Docker shim for the Apple runtime, whose default socket that is. The machine runs. Its socket is `~/.micropod/hvf/run/docker.sock`, which the `micropod` docker context and `DOCKER_HOST=$(micropod machine docker-endpoint)` use. Only a client that hard-codes `~/.micropod/docker.sock` is affected; `micropod machine link-socket --force` takes the path over (the owner's call). |
| `note: left /Users/<you>/.micropod/docker.sock alone: … is not the standard machine root; …` | `machine start` with another `MICROPOD_HVF_ROOT` | A throwaway machine never takes the rig's Docker link. |
| `note: this host runs CI (Cuttlefish), which names the cache tier of every container it creates; containers without io.micropod.cache.trust stay trusted here, so your own docker run warms the caches. …` | `micropod machine install` on a Cuttlefish host | Nothing changed. Cuttlefish labels the trust tier of its own containers. Yours stay trusted unless you choose `micropod cache policy --default-trust untrusted`. |
| ``guest tools ship BuildKit: `micropod machine buildkit-endpoint` names its socket`` | `micropod machine install`, `micropod setup` | BuildKit is present. `docker build` already works on the Docker socket (`machine status`: `docker build: ready (docker socket)`; `micropod docker status`: `builder: the context's own builder`). You need no remote builder. `micropod machine builder install` is only for an engine whose status says `fallback builder only`. |

## See also

- [shared-engine-rig.md](shared-engine-rig.md): trust tiers, delegated Docker sockets, capacity and admission.
- [amd64-emulation.md](amd64-emulation.md): `linux/amd64` containers.
- [storage-location.md](storage-location.md): moving runtime data to another APFS volume.
