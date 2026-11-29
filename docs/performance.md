# Performance

How Micropod is measured against Docker Desktop, current numbers, and how to
reproduce or extend them.

The [desktop UI evaluation from 1 October 2026](design/2026-10-01-micropod/performance.md)
covers the native app's CPU, memory, responsiveness, bounded streaming and
inventory-model benchmarks. Guest VM and runtime measurements below have a
different scope.

Gamma's native worker attaches 32 service endpoints in 36.0 ms, compared with 84.6 ms for Netavark on the same Linux bridge. The report also compares local DNS under concurrency, TCP throughput, fresh service jobs and offline Go builds with OrbStack and raw Ubuntu. [Native networking and cache measurements](benchmarks/2026-11-21/native-network.md)

Gamma’s full CI comparison measures source edits and repeated runs through Go, npm, image builds and PostgreSQL. A second workload compares 16 and 32 fresh Go lint, test and build jobs with OrbStack and raw Ubuntu, including the first submission of a new revision. [Full CI measurements and traces](benchmarks/2026-11-20/full-ci.md)

Gamma's Rust guest service accepts CI jobs over vsock. The same-Mac evaluation measures fresh 16- and 32-job Go batches, session startup, cache reuse and per-job CPU wait alongside OrbStack and native Ubuntu. [Native OCI service and Linux scheduling results](benchmarks/2026-11-20/native-vsock.md)

The preceding OCI startup study traces the snapshotter, containerd and runc, then compares fresh source-only Docker jobs with a Docker-launched OCI executor. [Docker startup, OCI sessions and raw Ubuntu](benchmarks/2026-11-20/oci-startup.md)

Gamma also has a direct Go comparison at 16 and 32 concurrent jobs against OrbStack and a stock Ubuntu VM on the same Apple Silicon. Both source-only builds and builds with a current executable include byte-identical Go output checks. [Fresh Go jobs, native Ubuntu and Docker startup](benchmarks/2026-11-20/fresh-go.md)

The persistent CI worker has a separate same-Mac comparison against OrbStack, an archived ARM Ubuntu control and a Linux kernel profile at 1–32 concurrent Go jobs. [Worker timings, cache measurements and traces](benchmarks/2026-11-20/worker-profile.md)

## Methodology

Same machine, both runtimes warm, `alpine:3.20` pre-pulled on both engines.
API numbers are p50 over n=30; lifecycle over n=10; concurrency is a single
10-way wall-clock sample (noisy — treat ±30% as noise).

```sh
# Shim (the dev build must be running; the app spawns it from .build/debug)
python3 scripts/bench_shim_vs_docker.py unix:///~/.micropod/docker.sock shim \
    --json bench/shim.json

# Docker Desktop
python3 scripts/bench_shim_vs_docker.py unix:///var/run/docker.sock docker \
    --json bench/docker.json

# Regression check vs a previous run (exit 1 if any p50 regresses >20%)
python3 scripts/bench_shim_vs_docker.py unix:///~/.micropod/docker.sock shim \
    --baseline bench/shim.json

# Runtime footprint + cold start (cold stops both runtimes — intrusive)
bash scripts/bench_runtime.sh idle    # RSS sums + process list
bash scripts/bench_runtime.sh cold    # system-start -> first list, vs Docker.app -> docker info
```

## Live metrics

The shim serves Prometheus text at `GET /metrics` over `docker.sock`:

```sh
curl -s --unix-socket ~/.micropod/docker.sock http://localhost/metrics
```

Three families:

- `micropod_api_*` — per-route request count/errors/latency (route labels are
  normalized, `containers/{id}/json` not per-name).
- `micropod_cli_*` — per-`container`-verb spawn count/latency. This is the
  budget: every spawn costs ~15–80 ms. Status 504 = timeout kill, 499 = cancel.
- `micropod_shim_cache_{hits,misses}` — `ReadThroughCache` effectiveness.

The hvf machine's engine answers `GET /micropod/metrics` and
`GET /micropod/capacity` on the machine's socket (`~/.micropod/hvf/run/docker.sock`),
with what the start-path profile of 2026-11-28 needed a debugging session to see:

- `start_ms_histogram` and `teardown_ms_histogram` (`le_ms` cumulative counts,
  `count`, `total_ms`, `max_ms`): a container's start (request to process
  running) and its teardown (exit to pod removed, which includes the
  shim's unmount and so, for a non-volatile writable layer, a sync of the
  whole disk).
- `start_boosts`, `start_boost_restores`, `start_boost_restore_failures`,
  `start_boost_window_ms`: young containers created at CPU weight 10000 and
  given the default back. The boost is off unless the machine's
  `kernelArguments` name `micropod.start_boost_ms=<milliseconds>`: with the
  sandbox weight below fixed it bought no start time (p50 0.34–0.36 s with
  it, 0.35–0.37 s without, under 32 busy loops) and an established container
  got 15 % of its CPU against 46 % while CPU-bound containers kept starting
  (`guest/runner/docker_start_boost_linux.go`).
- `disks.os.io` and `disks.cache.io` in the capacity report (`writes`,
  `write_bytes`, `flushes`, `flush_ms` since boot) with `engine.starts_total`:
  flushes per start is containerd's commits per container (two flushes each),
  `flush_ms / flushes` what a flush costs beside the machine's other writers.

A start that waits behind CPU-bound containers waits in RunPodSandbox. CRI
gives every pod's sandbox cgroup the minimum CPU shares (2, cgroup v2 weight
1), and crun's init sets the pod up inside it. Measured on throwaway machines
(16 vCPU, 32 busy-loop containers started at once, then 60 timed sequential
`docker run --rm alpine true`): with the sandbox at weight 1 the first of them
took 4.7–22.9 s in 9 of 9 runs while the busy loops were in their start boost
(the engine's goroutine sat in CRI's RunPodSandbox and every pause cgroup read
weight 1), and p95 was 0.8–1.6 s without the boost; with the sandbox at the
boost's weight (`io.micropod.sandbox.cpu-shares`, containerd patch 0003,
guest/runner `sandbox_shares_linux.go`) max 0.46–0.58 s and p95 0.43–0.46 s,
and with the boost off and the sandbox at the default weight 100, as shipped,
max 0.49–0.50 s and p95 0.45 s.
`cat /sys/fs/cgroup/k8s.io/*/cpu.weight` in the guest shows each pod's weight.

`ContainerCLIClient.run` also emits `os_signpost` intervals
(`com.micropod.cli`, category `pointsOfInterest`) so
`xctrace record --template "os_signpost"` splits CLI spawn+XPC+run time from
caller overhead. The MicropodAPI serves its own `/metrics` on :45454.

## Starts under churn with cache reader views (2026-11-29)

The 2026-11-28 profile found 87 % of the engine lock's wait in churn behind a
start's cache-view mounts. A start now opens its cache mounts without the
engine lock (`prepareStart`, guest/runner `docker_engine_linux.go`), and its
copy-on-write views leave the guest's mount table once the container has
started (`cacheAttachment.detach`, `docker_config_linux.go`).

How it was measured: a throwaway machine (8 vCPU, 16 GiB, OS disk flush
`fsync` as the rig, the rig's payload with only the engine replaced; default
trust untrusted, `dockerSocket: any`, `defaultLimits: none`, shared L0 on).
Trusted writers first made the stores of four project scopes (gobuild, pip,
uv, corepack) and the shared ones (gomod, npm, pnpm). Each run is 2000
`docker run --rm`-shaped containers (`alpine:3.20 true`; create, wait for
removal, start) through the engine API, labelled as a Cuttlefish untrusted
attempt is (`io.micropod.cache=auto`, `trust=untrusted`, `readonly=true`, one
of the four scopes), so each start gets seven copy-on-write views; the
control labels `io.micropod.cache=off`. `a16` runs the churn beside 16
long-lived readers (a CI step that keeps running). Every run is on a fresh
boot; for each workload the three engines ran back to back, in an order that
rotated each round, three rounds. Start is the `POST /start` call, run is
create to removal. Engines: master 2fdda7d27; the cache mounts without the
lock (488831c83); and with the views detached (2837009c9). Lock times come
from a timing wrapper on the engine lock, mount times from timers around the
views' mount(2) and umount(2), both added for the measurement only.

Median [min–max] of three runs (starts/s; ms):

| workload | engine | starts/s | start p50 | start p95 | start p99 | run p50 | run p95 | lock wait per start |
|---|---|---|---|---|---|---|---|---|
| 16 at a time, cache | master | 50.8 [50.7–81.0] | 104 | 695 [134–884] | 1378 | 204 | 1194 | 12.0 |
| | unlocked | 51.6 [51.5–80.2] | 105 | 746 [137–904] | 1249 | 203 | 1164 | 4.4 |
| | + detach | 62.3 [52.9–85.2] | 104 | 299 [135–815] | 1203 | 188 | 832 | 4.1 |
| 32 at a time, cache | master | 51.7 [41.9–62.2] | 232 | 924 [319–1872] | 2253 | 514 | 1429 | 68.0 |
| | unlocked | 40.2 [33.8–42.6] | 238 | 1799 [325–2011] | 2282 | 534 | 2317 | 10.2 |
| | + detach | 49.9 [48.3–74.3] | 236 | 1466 [306–1744] | 2357 | 458 | 2299 | 13.2 |
| 16 at a time, cache, beside 16 readers | master | 41.9 [37.5–60.6] | 126 | 731 [163–1003] | 1634 | 268 | 1168 | 19.0 |
| | unlocked | 44.1 [43.5–49.4] | 124 | 532 [253–632] | 1432 | 267 | 1087 | 3.8 |
| | + detach | 61.4 [58.0–78.7] | 110 | 260 [145–333] | 1032 | 204 | 550 | 3.5 |
| 16 at a time, no cache | master | 69.3 [61.8–95.9] | 93 | 319 | 944 | 168 | 761 | 2.8 |
| | unlocked | 62.2 [57.2–98.6] | 92 | 709 | 1036 | 168 | 1049 | 3.5 |
| | + detach | 69.6 [66.1–84.3] | 92 | 400 | 921 | 166 | 770 | 2.8 |
| 32 at a time, no cache | master | 73.1 [63.5–100.1] | 195 | 611 | 2186 | 328 | 1445 | 5.4 |
| | unlocked | 70.8 [65.5–99.2] | 196 | 917 | 1727 | 329 | 1287 | 9.1 |
| | + detach | 61.4 [24.9–77.3] | 190 | 409 | 1934 | 319 | 1302 | 8.0 |

Each round's runs were minutes apart, so the ratio within a round is the
figure drift affects least. Starts per second, detach against master, per
round: 1.05 1.23 1.04 at 16 at a time, 1.19 0.93 1.19 at 32, 1.47 1.55 1.30
beside 16 readers; against the unlocked build 1.06 1.21 1.03, 2.20 1.13 1.24
and 1.39 1.33 1.59. The unlocked build alone against master: 0.99 1.01 1.02,
0.54 0.82 0.96 and 1.05 1.16 0.81. Without cache views (the control, where
detach does nothing) the three are within the noise, apart from one run with
a 60 s stall (below).

What that says:

- The gain is shown for one workload only: beside 16 long-lived readers,
  where the detach build started more containers per second than master in
  every round (1.47, 1.55, 1.30), with start p95 260 ms against 731 and run
  p95 550 ms against 1168. Without long-lived readers no gain is shown. At
  16 at a time the per-round ratios (1.05, 1.23, 1.04) are inside the spread
  master alone shows in the no-cache control (61.8–95.9 starts/s). At 32 at
  a time throughput is not shown to differ from master (49.9 against 51.7
  starts/s on the medians, ratios 1.19, 0.93, 1.19, ranges 48.3–74.3
  against 41.9–62.2), and start p95 (1466 ms against 924) and run p95 (2299
  ms against 1429) were higher on the medians: three runs each, inside the
  spread (start p95 306–1744 ms against 319–1872).
- Taking the cache mounts out of the engine lock removed the lock as a
  factor: at 32 at a time the lock wait per start fell from 68 to 10 ms and
  start's section stopped being the lock's main holder (11.8 of 13.0 ms held
  per start on master, 1.3 of 3.1 ms after). It did not make starts faster:
  the wait moved into the kernel. With the mounts no longer one at a time,
  more of them ran at once against the guest's single mount-namespace lock,
  and at 32 at a time the unlocked build was slower than master in all
  three rounds.
- Guest threads in uninterruptible sleep, sampled at 50 Hz for 5 s at 32 at
  a time: 50, 65 and 61 thread-seconds (master, unlocked, detach), of which
  readers of `/proc/*/mountinfo` (containerd, its shims, crun and the CNI
  plugins, waiting for the namespace lock) 16, 27 and 15, crun's statmount 11,
  13 and 12, and mount and umount calls 15, 18.5 and 20 (a run each, with
  the Mac's disk quiet: 61, 60 and 72 starts/s). With no cache views at
  all the mountinfo readers wait under 1 thread-second. Per container started
  that is 0.17, 0.22 and 0.17 thread-seconds asleep. Beside 16 readers, the
  mountinfo wait is 2.4, 3.9 and 0.7 thread-seconds.
- Every reader's seven views sat in the machine's mount table until the
  container exited, and every container set up or torn down read the whole
  table: 16 readers alive held 206 mounts and 77 KiB of mountinfo, against 94
  and 22 KiB with their views detached (the same as no cache). Detached, a
  view lives on in the container's binds and the start's descriptors;
  `docker cp` and `docker exec` of a running reader still read and write it,
  and its store is unchanged (checked on the machine).
- The views' own kernel work per container, as the engine timed it: mount(2)
  2.5–3.3 ms at 16 at a time and 9.8–11.3 ms at 32, umount(2) 3.8–5.5 and
  8.0–8.6 ms; detached, the exit's teardown of the views takes 3.3–3.6 ms
  where it took 6.6–10.2 ms.
- The spread between runs is mostly the Mac's disk: the guest's ~38 flushes
  per container are host fsyncs, and runs whose flushes cost 0.10–0.13 ms
  were 20–60 % faster than runs at 0.25–0.35 ms (other work on the Mac).
  The medians above are 0.21–0.32 ms per flush.

The lock-wait and mount timers were added for the measurement only and are
not in the tree, so those columns cannot be read again on the rig. What the
shipped engine reports on `GET /micropod/metrics` (totals and histograms
since boot: take the difference between two reads), and what to watch after
a rollout:

- `start_ms_histogram` (request to process running): its upper buckets and
  `max_ms` against the p95 and p99 above, at the rig's concurrency, with and
  without long-lived readers running.
- `teardown_ms_histogram` (exit to pod removed): containerd and the shim
  read the whole mount table here, so it should not grow with the number of
  readers alive.
- `setup_wait_usec_total` over `containers_created`, with
  `setup_slots_in_use` and `start_parallelism_limit`: the time starts wait
  for a setup slot, which grows when the starts holding the slots are
  slower.
- In the guest, `grep -c /shim/cow- /proc/self/mountinfo`: the views in the
  mount table. With the views detached it counts only starts still in their
  setup, not the readers running. A view left there is the engine log's
  `cache view …: detach:` line; its container's exit unmounts it.

Tried and not kept: a gate letting one view mount or umount run at a time
(slower in 4 of 4 paired runs); mounting the views on their mount points
inside the reader's scope directory so the scope's recursive bind carries
them (crun's mount work did not drop: 10.5–10.9 thread-seconds either way);
detached views made with fsmount(2) (crun binds what a detached mount's
descriptor path names, which was the guest's root: never use one as a bind
source). One view per scope instead of per store was not built: it would
resolve a store by name inside the view instead of by the descriptor the
start pinned.

Seen on master and the branch alike and not explained: about one start in
30,000 takes 30 s (1 of 57,400 on master, 6 of 147,600 on the branch builds,
spent in the pod's setup going by the engine's RunPodSandbox total), and two
of the 205,000 (one on each) failed with exit status 125 from the
container's console launcher. Once, in a run without cache views, 21
starts took 60 s together while containerd's periodic log lines stopped for
49 s: the whole guest stalled.

## Execution options (2026-09-30)

`task bench-runtimes` (`scripts/bench_runtimes.py`) runs the same CI-shaped
work through each way micropod can execute it:

| option | what runs |
|---|---|
| `sandbox` | `micropod sandbox run` — in-process VZ micro-VM booted from a clonefile of a cached rootfs |
| `api:sandbox` | Connect `RunContainer(runtime: sandbox)` → `WaitContainer` → `DeleteContainer` |
| `apple` | `container run --rm` — Apple's runtime, one VM per container |
| `api:apple` | the API path with `runtime: apple` |
| `machine` | `container machine run` — a command in a warm, persistent VM |
| `docker` | `docker run --rm` on Docker Desktop (8-vCPU VM) |

Rows: boot → `true` → teardown (n=10); `go vet && go test` on
`ci/samples/go-app` with a cold `GOCACHE` and a warm module cache (n=3);
four such jobs at once (3 rounds). Every option gets a 2-CPU / 2 GiB quota
(`-c 2` gives the sandbox VM a third vCPU for the guest agent, as `container
run` does; the workload's cgroup is held to 2 CPUs, and Go sizes
`GOMAXPROCS` from it). Rounds are interleaved, so load drift lands on every
option alike. Host: Mac17,6 (18 cores, 128 GiB), macOS 26.5.1, container
1.3.1, Docker Desktop 29.8, with a CI rig holding the load average near 20.
Differences under ~3% are noise at that load.

| p50 | boot | go job | 4 jobs at once |
|---|---|---|---|
| `machine` | **0.14 s** | **9.40 s** | — (one shared VM) |
| `docker` | 0.23 s | 12.18 s | 19.07 s |
| `sandbox` | 0.36 s | 10.29 s | 15.12 s |
| `sandbox` v0.9.1 | 0.39 s | 10.02 s | **14.76 s** |
| `api:sandbox` | 0.48 s | 10.12 s | 15.64 s |
| `apple` | 0.77 s | 10.62 s | 19.18 s |
| `api:apple` | 0.80 s | 10.66 s | 19.33 s |

- `machine` never boots — the VM is already up — so it wins both
  single-run rows. Every run shares that VM's state, though: it is the
  keep-alive CI-runner pattern, not a sandbox.
- Of the options that start clean, `sandbox` boots in about half the time
  of `apple` and holds up best under concurrency: four jobs finish ~25%
  sooner than on `apple` or `docker`.
- `docker` boots fast (its VM is always on) but is the slowest on the Go
  job.
- The API adds ~0.1 s per run over the CLI: the request round trips, plus
  NAT — API containers get a network unless labelled
  `micropod.network=none`. In a controlled A/B (n=3, one 10 s job) the
  CLI took 10.24 s offline and 10.34 s with NAT; the API took 10.65 s and
  10.88 s. An earlier run against the previous API build measured 0.57 s
  for the `api:sandbox` boot.

### Sandbox boot, phase by phase

Measured with `MICROPOD_SANDBOX_TRACE=1`, temporary probes in
Containerization, and the guest's own logs (`MICROPOD_SANDBOX_BOOTLOG=path`,
`MICROPOD_SANDBOX_KERNEL_ARGS="initcall_debug ignore_loglevel"`):

| phase | ms | notes |
|---|---|---|
| resolve + clone | ~5 | image config; APFS clonefile of the base disk |
| VM object | ~10 | VZ configuration + `VZVirtualMachine` |
| VZ start | ~70 | Virtualization.framework brings the VM up |
| wait for the guest agent | ~200 | kernel ~90 ms from its first timestamp; vminitd 4 ms; Containerization's vsock poll |
| agent setup + rootfs mount | ~15 | |
| container start | ~40 | spawn → pid is 13 ms inside the guest |
| stop | ~15 | |

### Changes this round

- **Expedited RCU in the guest** (`rcupdate.rcu_expedited=1`). vminitd's
  cgroup setup and each container spawn used to wait out jiffy-scale RCU
  grace periods. Guest medians (n=6): cgroup manager 16 → 0 ms,
  init → agent serving 20 → 4 ms, spawn → pid 27.5 → 13 ms. That is ~30 ms
  off every boot, CLI and API. The Go job's IPI counts are unchanged (about
  14k function-call IPIs either way), so the workload pays nothing for it.
- **`WaitContainer` on a sandbox wakes on the engine's exit signal** instead
  of a 150 ms state poll.
- **vmnet networks are released.** Containerization's `VmnetNetwork` never
  frees its `vmnet_network_ref` (it imports as an opaque pointer, so ARC
  can't), and each networked sandbox kept its /24 reservation until the
  process exited. A long-lived API daemon then failed every networked
  sandbox after about 20 (`VMNET_FAILURE`). `SandboxNetwork` owns and
  releases them; `task e2e-runtimes` now runs 25 in one daemon.

### Where the remaining time goes

- **virtio-pci probes: 55 of the kernel's ~90 ms.** Six devices are probed
  one after another, and each waits out a `msleep(1)` for its reset (two
  jiffies at HZ=250, ~8 ms). `driver_async_probe=virtio-pci` brings root
  mount from 89 ms to 37 ms, but it reorders `vda`/`vdb`, and
  Containerization boots `root=/dev/vda`. Taking this win needs a HZ=1000
  kernel or stable root naming.
- **Agent polling.** Containerization sleeps 20 ms between vsock connect
  attempts, and during early boot a refused attempt itself takes ~20 ms.
  Worth an upstream change.
- **An unused virtio-fs device.** VZ always attaches one, even with no
  shares, which costs another ~8 ms probe. The jitterentropy self-test
  takes 7.8 ms.
- **A vmnet crash in Virtualization's VM process** (not micropod code). The
  process sometimes dies within ~0.5 s of launch with an MTE tag-check
  failure in `__vmnet_interface_start_with_network_block_invoke_3`, a
  use-after-free inside vmnet. It happened 7 times on the benchmark host on
  2026-09-30, to networked VMs only, and before this round's changes too.
  It needs an Apple Feedback report; until it's fixed, the affected run
  fails with "virtual machine stopped unexpectedly".
- **Networked sandboxes reach host services on all interfaces.** Any
  networked mode — NAT, host-only for ports or `--expose-host`, the
  `--allow-host` proxy mode — reaches services on this Mac that listen on
  `*:port`, and NAT also reaches the Mac's LAN address. That's the same as
  Docker and shuru (shuru also reached micropod's Docker shim, which ours
  blocks). vmnet has no switch for it and a host firewall needs root.

### Against shuru (2026-09-30)

shuru 0.7.0 (Homebrew), same interleaved harness, and the same Go
toolchain (1.27.1) from a `go127` checkpoint. shuru gives `--cpus 2` two
vCPUs; `sandbox -c 2` gets three with the workload held to two. The CI rig
kept the load average at 44–74 on 18 cores, so the job and fan-out rows
are dominated by contention. The earlier run at ~20 had the sandbox
fastest in fan-out.

| p50 | boot | go job | 4 jobs at once |
|---|---|---|---|
| `shuru` | 0.34 s | 14.20 s | 30.84 s |
| `sandbox` | 0.35 s | 13.57 s | 30.89 s |
| `apple` | 0.76 s | 13.69 s | 22.06 s |
| `docker` | 0.23 s | 15.49 s | 31.18 s |
| `machine` | 0.17 s | 12.42 s | — |

Boot is a tie, and the Go job is within noise.

## Results (2026-09-22, M-series, both engines warm)

### API latency p50, ms — lower is better

| op | micropod before | micropod now | docker | verdict |
|---|---|---|---|---|
| ping | 0.3 | 0.3 | 1.9 | **6× faster** |
| version | 0.4 | 0.4 | 5.4 | **13× faster** |
| containers/json?all=1 | 0.3 | 0.3 | 35.2 | **117× faster** (cached body) |
| images/json | 0.4 | 0.3 | 153.7 | **512× faster** (cached body) |
| inspect container | 15.9 | **0.5** | 1.8 | **3.6× faster** (was 8.8× slower) |
| system df | 287.3 | **3.0** | 9003.1 | **3000× faster** |
| info | 280.2 | **0.4** | 4.6 | **11× faster** (was 61× slower) |

### Lifecycle p50, ms (create→start→exec→logs→stop→rm, alpine)

| phase | micropod | docker | note |
|---|---|---|---|
| create | 39.2 | 45.2 | parity |
| start | 529.0 | 69.6 | **gap**: Apple runtime boots a per-container VM |
| exec create | 0.9 | 2.5 | faster |
| exec start | 73.1 | 19.6 | gap: CLI spawn + VM exec |
| logs | 28.3 | 4.6 | gap: CLI spawn |
| stop | 72.2 | 2083 | faster (Docker waits the full 2 s grace; shim's stop is atomic) |
| rm | 69.5 | 26.8 | gap: CLI spawn |
| FULL roundtrip | 838 | 2252 | **2.7× faster** (dominated by Docker's stop wait) |
| 10× concurrent wall | 6.5–9.0 s | 2.62 s | **gap**: per-VM start serializes under load |

### Idle footprint

| | RSS |
|---|---|
| micropod (shim + API + sharedfs + Apple daemons + 1 running container VM) | **169 MB** |
| Docker Desktop (backend + VM + UI) | **1244 MB** |

**Docker uses 7.4× the memory at idle.** The micropod figure is conservative —
it includes the shared Apple `containermanagerd`/apiserver processes and a
running alpine VM, not just Micropod-owned processes (~30 MB for the three
helpers alone).

## What the instrumentation found (and fixed)

The first `/metrics` dump after a bench run showed the cache serving HTTP
reads but **internal service calls bypassing it**: `image list --verbose`
spawned 111×, `list --all` 118×, one `container inspect` per inspect request.
`info`, `df`, inspect resolution, and `resolveID` all spawned fresh CLIs.

Fixes:

- `containerInspect` consults `cachedInspect` (populated by every list) before
  spawning; `resolveID` resolves against the cached list (read paths only —
  mutations still resolve fresh).
- `info` and `system/df` read through `cachedContainersList`/`cachedImagesList`/
  `cachedVolumesList`; `UsageService.report` accepts prefetched snapshots.
- Volumes joined the read-through cache with invalidation on create/delete/
  prune.

After the bench: **237 hits / 38 misses (86%)**, `image list` spawns 111→6,
`list --all` 118→8.

## Where the remaining gaps are

- **`start` (529 ms vs 70 ms)** — real per-container VM boot; not shim
  overhead. Options: keep-alive micro-VM pool, or measuring whether parts of
  `container run` setup can overlap.
- **`exec start`/`logs`/`rm` (~30–75 ms)** — each is ~1 CLI spawn. Structural
  floor unless a persistent apiserver session replaces per-call `Process`.
- **Concurrent lifecycle** — 10 parallel VM starts contend. Wall time varies
  6.5–9 s run to run.

## Guardrails

- `--baseline` fails the bench on >20% p50 regressions.
- Mutation paths always resolve against a *fresh* list — the cache only
  serves reads. Every shim mutation invalidates synchronously; out-of-band
  changes are caught by the EventsHub poll + 1 s TTL bound.
- `MICROPOD_SHIM_CACHE_DISABLE=1` and `MICROPOD_SHIM_CACHE_TTL_MS` control the
  cache; run the bench with it disabled to measure the cacheless floor.
