# A shared-engine rig

One hvf machine can run every job of a CI rig: Cuttlefish attempts, the containers of GitHub Actions jobs, and what those jobs build and start themselves. This page is the runbook for a rig that opts into that. Nothing here is on by default; a machine that sets none of it behaves as before.

## What the opt-in is

Two settings in the machine's policy (`machine.json` `cache`, where `defaultTrust` lives). Only the machine's owner changes them: the `micropod` CLI, or `SetCachePolicy` / `PUT /v1/caches/policy` on the owner's private API socket (`~/.micropod/api.sock`). The same call over loopback TCP is refused with `permission_denied`, and nothing is written.

```
micropod machine cache policy --docker-socket any --default-limits none
micropod machine cache policy            # shows both, and what each relaxes
micropod machine status                  # the `caches:` line names both
```

The supervisor logs the same line at every start (`logs/supervisor.log`), and a running machine applies a change at once, without a restart.

### `dockerSocket: any` (default `trusted`)

As shipped, only a trusted container may bind `/var/run/docker.sock`. With `any`, a container of any tier that binds it gets the same socket a trusted one gets: a socket of its own, on which it sees and acts on only itself and what it created there (its family: containers, networks, volumes), binds only paths inside its own binds, and reaches none of the engine's own routes (`/micropod/*` is refused). What this relaxes, plainly:

- Jobs share one kernel. There is no VM between two jobs, only namespaces and cgroups.
- Jobs share one image store. A job can pull, build, tag and remove images, and another job that runs an image by tag gets whatever the tag points at then. Refer to images by digest where that matters.
- Jobs share one BuildKit and its layer cache. A build step whose inputs are identical to another job's reuses that job's layer.

What it does not relax:

- An untrusted container, and everything it creates on its socket, still only reads the shared dependency caches, through the same copy-on-write views. A child that labels itself trusted is untrusted. A poisoned cache would break every project's builds, so no setting here lets untrusted code write one. The views are volatile overlays (their writes are never synced, as they go with the container); the store is their lower layer and is never written through them, so that changes nothing about who can write a store ([containerd-group-commit.md](containerd-group-commit.md) §4).
- Builds on an untrusted container's socket keep their `RUN --mount=type=cache` directories in a namespace apart from the trusted builds', for the same reason. This covers Dockerfile builds; a client that sends BuildKit its own LLB names its cache mounts itself.
- The machine's own directory stays masked in every bind, and the cache crash fence is unchanged.

A container made on such a socket that binds `docker.sock` in turn (a GitHub Actions runner does this for every `container:` job) is given its creator's socket, shared: the same family, never a family of its own. What it creates there is held to its own tier and cache scope and, like every member of the family, to the family owner's binds and limits. Under `dockerSocket: trusted` it is refused, as before.

### `defaultLimits: none` (default `job`)

As shipped, a container that names no limit gets one CPU, 1 GiB and 512 processes. With `none` it gets no CPU quota, the machine's memory and 65536 processes, which is what a Docker daemon gives and what a GitHub Actions runner, a compose file or Testcontainers assume (none of them names a limit). A limit a create names is always kept, and a container made on a delegated socket still gets at most its family owner's limits. The values are written into the container at create, so `docker inspect` shows them and a later policy change leaves running containers alone.

With no per-container ceiling, what protects the machine is admission: send it work by its capacity report, below.

## Admission: the capacity report

`RigService/GetMachineCapacity` (Connect, gRPC, `GET /v1/rig/capacity`, `micropod machine capacity [--json]`) answers in one request to the guest engine, from the engine's own counters and a once-a-second sample of the kernel's. No subprocess runs and nothing is listed; on a 16-CPU machine the guest route answers in about 0.2 ms (p95 0.3 ms), a new connection each time. It never boots a machine: `unavailable` while the machine does not serve.

It reports:

- capacity: CPUs, memory, `pid_max`, the container ceiling (1024), the per-family container cap (256), the relay connection cap;
- usage: busy CPUs over the last second, load, tasks, memory used and available, swap, open files, conntrack entries;
- containers: running, starting, created, exited; the CPU and memory limits of the running ones, summed; how many have no CPU limit; and the same by family;
- engine: creates and starts in flight, start latency p50 and p95 over the last 256 starts;
- pressure: the guest kernel's PSI (`some` and `full`, avg10/60/300) for CPU, memory and IO (the machine boots with `psi=1`);
- disks: free space on the OS disk and the cache disk;
- host: the Mac's memory pressure level (normal, warning, critical), available memory and load;
- headroom: how many more typical containers the machine can take now.

### The headroom formula

The unit is one typical container: what the running ones use on average now (busy CPUs / running, used memory / running), held to 0.25–2 CPUs and 256 MiB–4 GiB; 0.5 CPU and 512 MiB when nothing runs.

```
by_cpu        = (cpus × 0.90 − busy CPUs) / unit CPU
by_memory     = (memory available − max(5 % of memory, 1 GiB)) / unit memory
by_tasks      = (pid_max × 0.80 − tasks) / 64
by_containers = 1024 − containers running or starting
containers    = max(0, the smallest of the four)        → limited_by names it
```

and `containers` is 0, with `under_pressure` and the reasons, when any of these holds:

| signal | threshold |
| --- | --- |
| memory PSI | `some` avg10 ≥ 10, or `full` avg10 ≥ 2 |
| CPU PSI | `some` avg10 ≥ 80 |
| IO PSI | `full` avg10 ≥ 25 |
| memory available | below the reserve (5 % of memory, at least 1 GiB) |
| OS disk or cache disk | less than max(5 %, 2 GiB) free |
| start latency | p95 ≥ 10 s |
| the Mac | memory pressure warning or critical |

CPU and memory are counted on what is used, not on the limits containers were given. A limit is a ceiling and CI containers idle most of their time, so counting limits would leave most of the machine empty; the pressure terms are what catches a machine whose promised memory is being used after all. A scheduler should therefore ramp: admit up to the headroom, look again a second later, and stop while `under_pressure` is true.

### When the engine does not answer

The machine's host socket (`~/.micropod/hvf/run/docker.sock`) is the VMM's own listener, a byte relay to the guest engine. Measured on a throwaway machine by polling `GET /_ping` every 0.2 s through a boot and a stop:

| state | what a client sees |
| --- | --- |
| no VMM (before start, after a stop) | no socket file (`ENOENT`) |
| a VMM that crashed | the socket file with nothing accepting (`ECONNREFUSED`) |
| VMM up, engine not listening (boot, engine stopping) | the connection is accepted and closed without a byte, 16–20 ms later (curl: "Empty reply from server") |
| VMM up, guest kernel not answering | the connection is closed after 5 s (the relay's handshake timeout) |

The relay carries BuildKit's gRPC as well, so it never writes an HTTP status of its own. A scheduler should treat a refused, missing, reset or closed-without-an-answer connection as a machine that is down, and a timeout as one that is slow.

### Which projects' caches are empty

`GET /micropod/caches` reports `metrics.cache_skip` (skips by reason since boot) and, beside it, `metrics.cache_skip_by_scope`: `{scope: {reason: count}}`, the same skips by the scope of the store left out (a tool's own store scope, such as `global` for an L0 store, or the plan's). A skip with no scope, such as a legacy alias volume's, is only in the total. A scope whose untrusted readers keep counting `no-store-to-read` has no store at all: only a trusted run writes one. At most 1024 scopes are named; later ones count under `(other)`.

## The sealed Go build store

A project with no trusted writer has no Go build store, so every one of its Go steps compiles cold: the standard library and every third-party package, about 35 CPU-seconds a reader on the gate's fixture. The sealed store is a Go build cache the engine fills itself and every Go build-cache view of every container reads, of any project and tier, under the project's own store. Nothing a job does writes it: not a label, not a Docker API call, not a trusted writer.

What it holds, per pinned toolchain image (by digest):

- `std`: the standard library, one batch per build configuration (`cgo1`, `cgo0`, `notrimpath`, opt-in `race`), compiled from nothing but the toolchain. About 31 CPU-s and 158 MB for the first configuration, much less for each after (the second shares most entries).
- `mod`: the public third-party packages readers compiled themselves, from module source the rig's dependency proxy holds and the checksum database verifies. A batch is made from a reader that missed: at its exit the engine reads its `go.mod` (through the descriptors its start bound its mounts from, never by resolving a path again; data, 64 KiB at most, `replace` and `exclude` refused) and recovers the import paths of the third-party packages it compiled from its own private upper; the seed then compiles exactly those packages' closure. On the gate's fixture that is 125 packages, 10 CPU-s and 75 MB, after which a new project's reader compiles only its own 3 packages.

Measured on a throwaway 8-vCPU machine ([performance.md](performance.md#sealed-go-build-store-and-reader-views-2026-11-29)): a fresh project's untrusted reader went from 357 compiles, 28-30 CPU-s and 4.9-5.3 s to 3 compiles, 0.7-0.9 CPU-s and 0.35-0.43 s; 32 such readers at once from 148-163 s to 3.8-5.3 s.

### Turning it on

In `machine.json` `cache` (the host renders it into the guest's policy; a running machine applies it within 2 s):

```json
"sealedGo": {
  "mode": "std",
  "toolchains": ["docker.io/library/golang@sha256:5f1b98fa02fe396ebce2a0227a0e08309e11792915b9dd2e1f71053d7e7e6666"]
}
```

then `micropod machine cache policy` with any flag (or none) to re-render. Every other key is optional: `configs` (default `cgo1`, `cgo0`, `notrimpath`), `maxBytes` (8 GiB, counted apart from the scopes' `maxBytes`), `scopeQuotaBytes` (2 GiB a requesting scope), `seedCPUs` (4, or half the machine's CPUs if fewer), `seedIdleBusyCPUs` (4), `seedFreezeBusyCPUs` (8), `seedsPerHour` (6), `seedsPerScopeHour` (2). A value the guest does not know fails the whole policy closed, as for the other host-owned keys. A toolchain must be named by its digest: `docker image inspect golang:1 --format '{{index .RepoDigests 0}}'` on the machine's socket gives it. The host checks each reference by the guest's own grammar (lowercase repository path; `golang@sha256:…` and `docker.io/library/golang@sha256:…` are one toolchain, named twice if both are listed), so a policy the host accepts never fails closed in the guest; `guest/runner/testdata/sealed_toolchain_refs.json` is the table both are tested against.

Switching it off: `mode: off` with the toolchains still listed stops seeding and takes the store out of every new view, and keeps the store. A policy the guest did not read from the host's file (a missing or invalid `cache-policy.json`, a share that did not mount, a value this engine does not know, all of which fail closed) never removes anything. A policy read from the file that pins no toolchain (the `sealedGo` section removed) removes the store only after a key has gone unpinned for 24 hours; one that pins other toolchains, every one of them resolved, removes the keys it no longer names at the next collection.

Rollout order: ship with `sealedGo` absent; run the gate; set `mode: std`; once the depproxy has the cache-only mode below and `proxyUntrusted` is on, set `mode: modules`. `mode: modules` without either runs as `std`, and `GET /micropod/caches` says why (`sealed.modulesWhyNot`: `no-go-proxy`, `proxy-untrusted-off`; a harvest says `depproxy-no-cache-only`).

`"goViewTrimStamp": false` turns off the other change to Go views: each one's private upper gets a fresh `trim.txt`, so Go does not scan an aged store and white out its old entries in every view (on by default, with or without the sealed store).

### What the dependency proxy must do for `mode: modules`

The seed pod has loopback only; the engine relays its GOPROXY requests to the dependency proxy, nothing else, and only `GET`s of the GOPROXY protocol and the checksum database, and only to the proxy's cache-only path. The policy's `goProxy` must end in `/go` (`http://10.42.0.1:7677/go`, or `…/t/<token>/go`): the seed's `/go/<request>` goes to `<root>/cache-only/go/<request>`, where `<root>` is `goProxy` without its final `/go`. This is Cuttlefish depproxy's cache-only mode (`internal/runner/depproxy/cacheonly.go`):

- `GET <root>/cache-only/healthz` answers 200 with `X-Cuttle-Depproxy-Cache-Only: go`. The engine asks it before each modules batch (the answer is kept 5 minutes); an older proxy answers 401 or 404, and the batch waits (`harvest=depproxy-no-cache-only`).
- `GET <root>/cache-only/go/<module request>` answers from the proxy's store (200) or 404 with that header, and never asks an upstream: a separate path cannot reach one even if a header were dropped on the way. Any other answer to a module request (a 404 without the header, a 401, a 5xx) is a miss and marks the proxy as not serving the mode.
- `GET <root>/cache-only/go/sumdb/sum.golang.org/…` is the checksum database as under `/go/sumdb/` (`supported`, `latest`, tiles), counted apart from the jobs' traffic. A `lookup` is relayed only for a module version the relay served from the store in that seed.

So a seed never sends a module path anywhere that a job of the rig had not already fetched publicly through the proxy, and a module a job fetched privately (GOPRIVATE set in its script) is not in the store: its packages drop out of the batch and the rest is seeded. The depproxy's `/stats` counts the seeder's requests as `go_cache_only_hits`, `go_cache_only_misses`, `go_cache_only_sumdb_requests` and `go_cache_only_sumdb_upstream`, none of them in the jobs' `upstream_requests`.

### What runs, and when

The engine is the seeder. A seed is a pod it creates itself (in the scheduler's job namespace, never in the Docker API's table): the pinned image by image ID, uid 64000, a read-only root filesystem, no capability, no new privileges, the runtime's default seccomp, `cpu.weight` 1 and a CPU quota, 4 GiB, 4096 processes, loopback only. It runs `go list`, `go test -c -o /dev/null` and `go vet` (never a test, `go generate`, `-toolexec` or a shell), with every package path after `--`. Third-party packages with cgo, SWIG or assembly that includes a file by an absolute path or through `..` are left out, with everything that imports them.

It starts only after 30 s in which the machine's other work keeps fewer than `seedIdleBusyCPUs` busy, CPU pressure (PSI `some` avg10) is under 20 and no container is being created or started; while it runs it is frozen (`cgroup.freeze`) as soon as the others reach `seedFreezeBusyCPUs`, pressure rises or a start begins, and thawed after 10 s of quiet. A seed runs beside the seeder's loop, so the keys, collection and retirement keep up with the policy while it runs; a seed whose toolchain the policy stops pinning, or whose mode is switched off, is stopped within 100 ms, frozen or not (`killed=unpinned|off`), and the policy is read again under the publish lock, so nothing of it is published. Limits per batch: 600 CPU-s, 60 min of unfrozen time, 6 h in all, 1 GiB downloaded, 2 GiB written (what the seed's own staging directory holds, not what the cache disk lost meanwhile), the cache disk's `minFreeBytes` plus 2 GiB free. Before its pod starts, a batch is checked against the budget with an estimate (its own last size, else the key's bytes per package times its packages, within `scopeQuotaBytes`); one that could not be published after every eviction the budget allows, or while the modules generation an eviction would leave is still held by a running view, waits 10 minutes (`sealed seed deferred …`), with no pod and no failure counted. A batch stopped at a limit publishes what it built and is tried again later; one refused by validation, or whose input is refused, is not tried again for 24 h; a transient failure (frozen out, the proxy, the disk, the pod) is retried with backoff from 5 min to 6 h. Std batches go first; modules batches round-robin by the scope that asked, at most `seedsPerScopeHour` a scope and `seedsPerHour` in all.

Which modules batches go when the store is full: least recently used first. A reader's exit stamps every published batch that holds a package of a module version its `go.mod` requires, whichever `go.mod` the batch was made for, so a project's first batch goes on counting as used after a dependency bump made a second, smaller one. A batch records the batches it was seeded over that hold its modules' versions; evicting one evicts those built over it too, so no published batch is left relying on entries that are gone. Of two used as recently, the later one goes first. The batch records live in memory (`.meta/<key>/state.json` is read once and written on change, never at a reader's exit); records of batches that are no longer published go 7 days after they last mattered, at most 512 a key.

Before anything is published the engine checks the seed's upper: nothing but `<64 hex>-a|-d` files in their shards (no whiteout, device, symlink, directory, second link or overlay state), each `-a` well formed and naming its own action, each new `-d` hashing to its name, and no name with other content that a generation the batch was built on holds, or that any toolchain's std generation holds (for a modules batch, any toolchain's current generation). A batch only adds; every view has every toolchain's std above every toolchain's mod, so a modules batch cannot replace or shadow a standard-library entry of its own toolchain or another's. Then a new generation is built from the old by hardlink, the entries are moved in root-owned, 0666 and dated 2100-01-01 (Go then never refreshes or trims them in a view), synced, and `current` is renamed onto it. A generation holds those entries and nothing else: no `trim.txt`, so a trusted writer's view (whose upper has no stamp) follows its own store's `trim.txt` below the generations, and Go trims a writer's store once a day as before. A view holds the generations it mounted until its container exits; old ones go when nothing holds them.

### What to watch

- `docker inspect` of a container: `MicropodCache.tools.gobuild.view`: `lowers` (`sealed:<key>/<series>@<gen>`, then `scope:<scope>`), or `sealedReason` (`off`, `no-generation`, `no-overlay`, `no-view`); after its exit `upperEntries` (what it compiled or copied up itself), `upperBytes`, `whiteouts` and `harvest`.
- The engine log, one line a view at exit: `gobuild view exit container=… scope=… lowers=… trim_stamp=… upper_entries=… upper_bytes=… whiteouts=… harvest=…`; and `sealed harvest …`, `sealed seed published|failed|deferred …`, `sealed gobuild …: published gen-…`, `sealed gobuild: removed …`.
- `GET /micropod/caches`: `sealed` (mode, keys, each series' current generation, files, bytes and held generations, the batches with their reason, the queue, bytes used and held, and the guest kernel's overlay defaults). `micropod cache status` prints it as `SEALED GO:` lines.
- `GET /micropod/metrics`: `cache_sealed_views_total` (by lowers: `sealed+scope`, `sealed`, `scope`, `none`), `cache_sealed_view_upper_entries_total`, `cache_sealed_view_upper_bytes_total`, `cache_sealed_view_whiteouts_total`, `cache_sealed_seed_total` (`kind/outcome/reason`), `cache_sealed_seed_cpu_seconds_total`, `cache_sealed_seed_frozen_seconds_total`, `cache_sealed_harvest_total`, `cache_sealed_readers_unpinned_toolchain` (readers of a Go image no key pins: `golang:1` moved), `cache_sealed_queue_depth`, `cache_sealed_evictions_total`.
- `GET /micropod/caches/sealed/hash`: a content hash of every generation, to compare before and after anything.
- `POST /micropod/caches/sealed/retry`: every failed batch is due again (after the cause is fixed). Like every engine route, refused on a container's socket.

### Changing the toolchain

Pin the new digest beside the old one; its std batches seed at the next idle window, and readers of it get its generations from then on. Running views keep the generations they mounted. Then drop the old one: its `current` links go at the next collection (after a seed, or every 5 minutes), so no new view takes it, and its generations follow once no view holds them. A reader of an image no key pins still mounts every current generation: a different Go version simply misses (Go's action IDs name the compiler), and nothing is seeded for it. Every container whose plan has the Go build cache gets the generations, whether or not its image has a `go` command on its PATH: a GitHub Actions job that installs Go with `setup-go` into a runner image reads them too, and builds from them what its Go shares with a pinned toolchain (measured in [performance.md](performance.md#sealed-go-build-store-and-reader-views-2026-11-29)). Such a reader is never harvested: v1 seeds only for readers of pinned images. A container that runs no Go pays one overlay mount for its view.

## Families: whose containers are whose

A family is the unit the report counts by and cleanup works on.

- A container the host gives a Docker socket owns a family: itself and everything created on that socket. It is counted under the owner's `io.micropod.family` label, or its name. When the owner is removed, the engine stops and removes the rest: containers, then the networks and volumes they made. A runner that dies mid-job leaves nothing once its container is removed, and an engine start reaps any family whose owner is gone. A Linux GitHub Actions runner that runs in a container, and a Cuttlefish attempt with a Docker socket, are both this kind.
- A job that runs as a process on the Mac has no owner container. Give what it creates the label `io.micropod.family=<name>`, or send the `X-Micropod-Family: <name>` request header and the engine stamps the label on every container, network and volume the request creates. The docker CLI, compose and buildx send the `HttpHeaders` of the client's `config.json` on every request, so a per-job `DOCKER_CONFIG` attributes everything a job's docker commands make:

  ```
  mkdir -p "$RUNNER_TEMP/docker" && printf '{"HttpHeaders":{"X-Micropod-Family":"%s"}}' "gha-$GITHUB_RUN_ID-$GITHUB_JOB" > "$RUNNER_TEMP/docker/config.json"
  export DOCKER_CONFIG="$RUNNER_TEMP/docker"
  ```

  A client that builds its own HTTP requests (the Testcontainers libraries) does not read that file; Testcontainers reaps its own session through its reaper, which the engine supports. At the end of the job, or when the runner is found dead:

  ```
  curl --unix-socket ~/.micropod/hvf/run/docker.sock -X POST 'http://d/micropod/families/prune?family=<name>'
  ```

  It stops and removes the host-made containers carrying exactly that label (32 at a time), then the label's networks and volumes that nothing uses, and answers with what it removed, any errors, and whether anything remains. `&dry-run=1` only lists. It never takes an unlabelled object, another family's, or a container made on a delegated socket.

The label attributes and cleans up; it grants nothing. The header is read only on the machine's own socket.

Docker's own prunes (`docker system prune`, `docker container|image|volume|builder prune`) are scoped the same way. On a delegated socket they take only what that family created; on the machine's socket with `X-Micropod-Family`, only that family's host-made containers, networks and volumes. Images and the build cache belong to no family, so those two requests remove nothing from them and report 0. A plain request on the machine's socket, with no header, prunes only host-made objects, never a delegated socket's, but its image and build-cache prunes are machine-wide, as on any Docker daemon: `docker system prune -af` from a host job that sends no header removes every image no container uses, and every job then pulls again. A host-side Docker proxy for CI jobs should send the header on every request.

## A GitHub Actions runner on the machine

A runner that runs as a container on the machine, with `-v /var/run/docker.sock:/var/run/docker.sock`, drives `container:` jobs and `services:` through its family socket with the stock docker CLI. `scripts/gates/scale/runner-job.sh` runs the runner's command sequence for one job, command for command, and a step that uses the socket (run, build with the default builder and `cache-to`/`cache-from` `type=local` and inline, compose with health checks, `docker wait`, the Testcontainers reaper). Two things the runner's container must be given, as with any Docker daemon a runner container shares:

- its work directory (`_work`) and its `externals` directory as binds from the machine's workspace share, at the same path inside the runner container. The runner hands the job container binds of those paths, and a bind source is a path on the machine. A child may bind only paths inside its family owner's binds, so a work directory that lives in the runner container's own filesystem is refused (HTTP 403).
- `dockerSocket: any` when the runner container is untrusted, and for any `container:` job, because the runner binds the socket into the job container.

A runner that runs as a macOS process uses the machine's own socket (`DOCKER_HOST`); the runner itself supports `container:` jobs only on Linux, so on such a runner only the docker commands of its steps reach the machine. Attribute them with a per-job `DOCKER_CONFIG` as above.

`cache-to`/`cache-from` `type=gha` and `type=registry` are BuildKit's own and reach their service from the machine, not from the job's network. They are not exercised by the gate.

### linux/amd64 jobs

A job pinned to `linux/amd64`, which is how the control plane sends GitHub-compatibility Linux jobs, runs through x86-64 emulation when the payload's tool bundle ships `runner/emulators/qemu-x86_64` ([amd64-emulation.md](amd64-emulation.md)). `docker pull --platform linux/amd64` and `docker create --platform linux/amd64` then work for the job image, and its steps' own `docker` commands with no platform still get linux/arm64 images. The engine's `/version` lists `platform-linux-amd64` among `MicropodCapabilities` while emulation is on. A scheduler can gate a job kind that asks for linux/amd64 (Cuttlefish's `docker-in-vm`) on that capability. Expect such a job's CPU-bound steps to take 5 to 15 times as long as on the job's linux/arm64 form. `micropod machine install --amd64 off` turns emulation off at the next boot, and the capability goes with it.

## Limits that scale with the machine

The guest raises these at boot, since each one stops containers well before CPU or memory does:

| limit | before | now |
| --- | --- | --- |
| open files, the engine | 4096 (starts failed with "too many open files" at about 155 live containers) | 1048576 |
| open files, containerd and every container | 1024 soft, 4096 hard | 1048576, as a Docker daemon gives |
| `kernel.pid_max` | 32768 tasks in all | 4194304 |
| inotify instances per user | 512 (one per shim, plus every watcher in every container) | 8192 |
| inotify watches | kernel default | at least 1048576 |
| `vm.max_map_count` | 65530 (Elasticsearch and OpenSearch need 262144) | 262144 |
| neighbour table (`gc_thresh3`) | 1024 | 8192 |
| containers per delegated socket | 64 | 256 |
| gateway relay connections | 128 a port, 128 a family, 512 in all | 512 a port, 512 a family, 4096 in all |

## When the guest hangs: the watchdog

On 28 Nov the rig's guest hung for 10 min 13 s: every vCPU spun in `Hv::Vcpu::run` (about 1575 % CPU on the Mac), the VMM counted 0 MMIO exits and 0 disk, network and virtio-fs requests over 3 s, the console was silent and `_ping` went unanswered. The machine stayed `running` until a person stopped it. The supervisor now watches for that signature.

### The rule

Once the machine is ready, the supervisor runs a round every 10 s on a fixed cadence (a slow round skips to the next slot; rounds never pile up). A round reads the VMM's `/healthz` on `run/vmm-telemetry.sock`, asks the guest engine for `_ping` with a 5 s timeout, and, only when that fails, reads `/healthz` again.

| round | what it saw | what follows |
| --- | --- | --- |
| `ok` | `_ping` answered | nothing |
| `dead` | no answer for at least 2.5 s (half the ping's timeout), and none of `mmio_exits`, `blk_read_ops`, `blk_write_ops`, `net_tx_packets`, `net_rx_packets`, `fs_requests` moved between the two readings, both from the VMM this supervisor launched and in state `running` | counts toward a restart |
| `silent` | no answer, and the counters moved: a busy or starved engine | reported only |
| `blind` | no answer, and a reading is missing, unreadable or from another pid (a telemetry socket left by a killed VMM, another `--telemetry-socket` in `extraArguments`), or the ping failed before 2.5 s (no `run/docker.sock`, a refused connect), so it may never have reached the guest | reported only |
| `paused` | the VMM process is stopped (SIGSTOP, a debugger) | reported only |

Six `dead` rounds in a row, covering 60 s, are a hang. Any other round, or more than 30 s between two rounds (the Mac slept), starts the count again. Every guest device request reaches the VMM as an MMIO access, and a live guest takes the ping's own vsock connection with one, so a guest that is alive but slow shows activity around a ping it does not answer. `silent`, `blind` and `paused` never restart the machine, however long they last.

In mode `restart`, at a hang the supervisor saves `/metrics` and the last 20 kB of `logs/console.log` in `logs/hang-<UTC>/` (owner-only, the newest 5 kept; at most 3 s), asks `_ping` once more, and if the guest is still silent sends the VMM one SIGTERM, records `guest watchdog: no _ping and no guest activity for N s` as the last exit, and relaunches it as after any unexpected exit. An answer on that last ping cancels the restart. At most 4 watchdog restarts in any hour; past that a hang is only reported and the VMM is left running. The count lives in the supervisor's memory: `machine restart` or an update switchover starts it at 0.

### Modes

machine.json, every key optional:

```json
"watchdog": {"mode": "report", "intervalSeconds": 10, "hungAfterSeconds": 60, "maxRestartsPerHour": 4}
```

| mode | does |
| --- | --- |
| `off` | no rounds |
| `report` (the default) | rounds, records and evidence; a hang is recorded as `would-restart`. Never signals the VMM and never runs a profiler |
| `restart` | as `report`, and a hang is restarted |

What it records: in `logs/supervisor.log`, the first failed round, one line a minute while rounds fail, each decision with the failed rounds by class and the counters' change, and what followed; in `logs/incidents.log`, one JSON line per decision (`restart`, `would-restart`, `recovered-before-restart`, `suppressed` at the cap); in `run/state.json`, `health` (`ok`, `unresponsive`, `hung`, `frozen`) and since when, the mode and the watchdog's restarts. `micropod machine status` prints them as one line:

```
watchdog:   report; guest ok since 2026-11-29T03:20:11Z; 0 watchdog restarts
```

### Switching it off on a running machine

The supervisor reads machine.json again whenever the file changes, so a new mode takes effect within one round, with no restart:

```
f=~/.micropod/hvf/machine.json
jq '.watchdog.mode = "off"' "$f" > "$f.new" && mv "$f.new" "$f"
```

A machine.json that does not load keeps the last good mode (logged once), and, as for any key, keeps the next `machine start` from starting. `MICROPOD_HVF_WATCHDOG=off|report|restart` in the supervisor's environment pins the mode for that supervisor's life, whatever the file says (throwaway machines, tests); it needs a new supervisor to change. Set the mode to `off` or `report` before attaching lldb, `sample` or xctrace to the VMM: the 28 Nov hang began 0-2 s after xctrace attached.

### Expected recovery

On the 28 Nov timeline, in mode `restart`:

| step | time |
| --- | --- |
| the first `dead` round ends | 5-15 s after the hang (it starts within 10 s; its `_ping` takes 5 s) |
| the sixth | 55-65 s |
| evidence | at most 3 s (milliseconds when `/metrics` answers) |
| the last `_ping` | 5 s |
| the VMM asks the hung guest to power off, then exits | 10.27 s (its `--shutdown-timeout` of 10 s, measured on 28 Nov) |
| relaunch backoff, then boot to ready | 1 s, then about 0.8 s |

Plan on 85-100 s from the hang to `ready`, the figure that also leaves 10 s for a profiler sample in the evidence step; without one the sum is 72-85 s. The Cuttlefish agent's docker gate re-probes every 30 s, so leasing resumes 1.5-2 minutes after the hang, against 10 min 13 s on 28 Nov. Work in flight is lost either way: on 28 Nov all 7 running attempts were reported failed about 33 s into the hang, before any threshold.

### Before `restart` is set on a rig

Three gates, in order:

1. On a throwaway idle machine, with the guest engine stopped (SIGSTOP from a privileged `--pid=host` container), at least 30 rounds in a row classify `silent`, with activity above 0, and none `dead`. The rule's claim that a live guest always shows activity around a ping was read from the VMM's vsock code, not measured. The VMM does not trap WFI (0 WFI exits in every sample), so an idle guest can sit in `hv_vcpu_run` with no exits: the counters alone cannot tell it from a dead one, and the ping, which an idle guest answers, has to.
2. Several days of `report` on the rig, through CI bursts, with no `would-restart` line in `logs/incidents.log`.
3. One watchdog restart on a throwaway machine while a local Cuttlefish agent runs a build against it, to see how the attempts it kills count toward the agent's infrastructure breaker (5 failures in 10 minutes, 15 minutes of cooldown) before that happens on the rig.

Then `"watchdog": {"mode": "restart"}` in `~/.micropod/hvf/machine.json` turns it on; a supervisor that has the watchdog needs no restart for it. Activating the payload or CLI build that brings the watchdog is one machine restart.

## Measured

`scripts/gates/scale.sh --engine-from-tree` on a throwaway machine of 16 vCPUs and 48 GiB (OS disk flush `fsync`, as the rig), on an M-series Mac with 128 GB:

| workload | result |
| --- | --- |
| 32 `docker run --rm` at once | 0.9 s wall, p95 0.86 s |
| 64 at once | 1.4 s wall, p95 1.4 s |
| 128 / 256 at once | 2.7 s / 5.9 s wall, none failed |
| 200 alive at once | all 200 run; starts p50 0.28 s, p95 0.35 s over 16 streams |
| 500 / 1000 alive at once | all run; one more `docker run` beside 1000 takes 0.7 s; about 7 MiB of the machine's memory per idle container |
| 16 `docker build` at once | 1.9 s wall |
| compose, 20 services with health checks | up `--wait` 3.8 s |
| 500 short runs over 16 streams | 53 a second, p95 0.40 s |

Start throughput tops out near 50 a second with the guest about 20 % busy: the remaining cost is serial work inside containerd and the kernel for each pod (its metadata commits to disk, network namespace, cgroup and mounts), not the engine (0.5 s of engine CPU for 500 runs, no time waiting on its start slots). Cache views and the bridge network together are about 10 % of it.

### Sizing a rig

On a 128 GB Mac that also runs macOS jobs and GitHub runner processes: 16 vCPUs and 48 GiB for the machine. Let the scheduler's concurrency follow `headroom.containers` rather than a fixed slot count. An idle machine of that size reports a headroom of 28 (by CPU, at the 0.5-CPU unit), and the figure moves with what the running containers really use. If the scheduler needs a fixed ceiling to advertise, 32 is a sound one for this size; the engine itself has run 1000 idle containers, so the ceiling is the scheduler's choice.
