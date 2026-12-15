# Performance

How Micropod is measured against Docker Desktop, current numbers, and how to
reproduce or extend them.

The [desktop UI evaluation from 1 October 2026](design/2026-10-01-micropod/performance.md)
covers the native app's CPU, memory, responsiveness, bounded streaming and
inventory-model benchmarks. Guest VM and runtime measurements below have a
different scope.

Gamma's December 15 async coalescing `VirtioBlk` flush, 8-queue block I/O, and active guest reclaim pass (`v0.24.1` `59ebd5d92f2f` → `v0.24.2` `9a716799d4a7`, PRs `#436`, `#437`, `#443`) lifted controlled ext4 `O_DIRECT` random reads under an 8-way `fsync` storm **+28.5%** (`36,075` → **`46,344 IOPS`**), cut `O_DIRECT` read p99 **−27.2%** (`0.356` → **`0.259 ms`**), lowered guest `vda` `readAvgMs` **−23.8%** (`0.103` → **`0.078 ms`**) and `writeAvgMs` **−39.5%** (`0.344` → **`0.208 ms`**), and cut host `fsync()` syscalls **−39.1%** (`41,880` → **`25,510`**, coalescing `1.51×` → **`2.60×`**). On live `Gamma-128GB`, everyday `alpine:3.20` Docker lifecycle latencies reached **`0.29 ms`** `ping`, **`0.32 ms`** `containers/json`, **`0.43 ms`** `GET /system/df?type=volume` (**206×** vs `v0.24.0`'s `88.68 ms`), **`1.66 ms`** `create`, **`37.77 ms`** (`min 22.25 ms`) `start`, **`1.92 ms`** `rm`, **`0.40 ms`** `exec create`, **`3.08 ms`** `exec start`, **`77.95 ms`** sequential full lifecycle, and **`292.99 ms`** for **10× concurrent** lifecycles (0 leaked), while active + idle guest reclaim returned **`33.92 GiB`** (holding VMM RSS at `8.83 GiB` vs `25.82 GiB` peak). [Async coalescing Virtio-Blk flush, 8-queue I/O, and v0.24.2 live measurements](benchmarks/2026-12-15/async-blk-flush-and-v0242-live.md) ([raw JSON receipt](benchmarks/2026-12-15/async-blk-flush-and-v0242-live.json))

Gamma's December 12 Wave 1 + Wave 2 + lock-free `sync.Map` guest engine pass (`v0.23.0` → `v0.23.2` `8848c4d44` → `v0.23.3` `92071dbcc`) brought everyday `alpine:3.20` Docker lifecycle latencies on the live HVF rig (`load1 = 36.8`, 16 vCPU) to **`1.93–2.18 ms`** `create`, **`28.15–53.73 ms`** (`min 26.11 ms`) `start`, **`0.40–0.49 ms`** `exec create`, **`4.55–4.94 ms`** `exec start`, **`0.53–0.59 ms`** `logs`, **`2.29–2.48 ms`** `rm`, **`131.35 ms`** full clean-SIGTERM roundtrip, and **`635.5 ms`** (`63.6 ms/container`) for 10× concurrent lifecycles — while cutting `GET /system/df?type=volume` **217×** (`174.12` → **`0.80 ms`**), `GET /system/df?type=container` **13.3×** (`1,621.2` → **`122.0 ms`**), full `GET /system/df` **13.4×** (`1,873.8` → **`139.9 ms`**), `POST /networks/create` **8.2×** (`38.1` → **`4.62 ms`**), and live CI `GET /containers/json` **110×** (`13.21` → **`0.12 ms`** avg). [Everyday Docker lifecycle, Wave 1+2 engine, and live CI telemetry measurements](benchmarks/2026-12-12/wave1-wave2-docker-lifecycle-and-engine.md) ([raw JSON receipt](benchmarks/2026-12-12/wave1-wave2-docker-lifecycle-and-engine.json))

Gamma's December 11 conformance, `kind`, and core engine optimization pass (`17dbaf64d` vs `3327716f9` and `v0.22.0`) cut throwaway HVF machine boot 18.6% (1,707.1 to 1,389.0 ms), accelerated 64 MiB `docker save` 5.5x (487.7 to 88.4 ms, ~724 MiB/s), cut 6-way parallel 24-container `run --rm` fanout 4.51x under triple profiling (2,640.9 to 585.3 ms; VMM `fsync` samples -97.9%, `__psynch_mutexwait` -100%, guest I/O PSI `io_full` -83% to -91%), expanded the Docker API conformance sweep to 259 passing checks while cutting sweep wall time 33.5% (99.12 to 65.92 s), accelerated `micropod kind` 1-node 64 MiB image load 2.10x (1.22 to 0.58 s), 3-node create 11.6% (17.16 to 15.17 s), stock `kind v0.32` 1-node create 24.1% (9.57 to 7.26 s) and Ready 10.0% (25.67 to 23.11 s), and cut interleaved persistent `micropod vm` create 36.6% (329.6 to 209.1 ms), `vm exec` 40.8% (23.3 to 13.8 ms on the same release CLI), and `vm snapshot` 46.0% (47.2 to 25.5 ms). [Docker conformance, kind, and core engine measurements](benchmarks/2026-12-11/conformance-kind-and-engine-perf.md) ([raw JSON receipt](benchmarks/2026-12-11/conformance-kind-and-engine-perf.json))

Gamma's HVF VMM, fast Linux VMs (`micropod vm`), and HVF sandbox backend (`77356ad78` vs `v0.20.0` `c6dbe1837`) cut boot MMIO exits 154x (36,460 to 236), drop idle interrupt wakeups 15.4x (423.5/s to 27.5/s), double `eth0` TCP download throughput to 7,200 MiB/s (1-stream) and 6,802 MiB/s (4-stream), lift `VirtioBlk` 16K random reads under an `fsync` storm 4.09x to 87,894 IOPS, bring quiet cold Linux boot under 100 ms (98.36 ms median), and run ephemeral HVF sandboxes 2.03x faster than Apple VZ (171.7 ms vs 348.3 ms quiet; 1.46x under load 24). [HVF VMM, fast Linux VMs, and sandbox measurements](benchmarks/2026-12-10/hvf-vmm-and-linux-vms.md) ([raw JSON receipt](benchmarks/2026-12-10/hvf-vmm-and-linux-vms.json))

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

## Sealed Go build store and reader views (2026-11-29)

A project with no trusted writer compiles every Go step cold. The sealed store (guest/runner `caches_sealed_linux.go`, runbook in [shared-engine-rig.md](shared-engine-rig.md#the-sealed-go-build-store)) is a Go build cache the engine seeds itself and every Go view reads as its top lowers; each view's upper also gets a fresh `trim.txt`.

How it was measured: a throwaway machine (8 vCPU, 16 GiB, 24 GiB cache disk, OS disk flush `fsync` as the rig, the rig's payload `master-1adfee9e` with only the engine replaced; default trust untrusted, `dockerSocket: any`, `defaultLimits: none`, shared L0 on, `proxyUntrusted` on). The pinned toolchain is the rig's `golang:1` (`golang@sha256:5f1b98fa…`, go1.27.4, image `9bbd1b0e…`). The fixture is the gate's (`scripts/gates/phase-a/fixture` without `web/`), its modules already in the shared module store; the job is the burst go step, `go test -x -count=1 -run '^$' ./...` then `go build .`, compiles counted from `-x` by `-std` and `-p`, CPU from the container's `cpu.stat`. Each reader is `docker run` labelled as a Cuttlefish untrusted attempt (`trust=untrusted`, `readonly=true`), in a project scope nobody has written. The depproxy's cache-only mode did not exist yet, so `goProxy` pointed at a stand-in on the Mac that implemented the contract the seeder then asked for (only-if-cached answered from its store or 504, with `X-Micropod-Depproxy: only-if-cached`; filled once by a trusted `go mod download` through it). That contract was never Cuttlefish's: the seeder now speaks the depproxy's cache-only path, and the third-party slice was measured again against the real depproxy (below, "After the review fixes"). The seed's numbers are the engine's own log lines.

### A fresh project's reader, before and after each slice

| sealed store | readers | compiles std / third-party / own | vet std / tp / own | CPU-s | go step s | its upper |
|---|---|---|---|---|---|---|
| off | 2 | 229 / 125 / 3 | 219 / 125 / 2 | 27.8, 29.5 | 4.88, 5.27 | (no Go cache at all: no store to read) |
| std slice | 4 | 0 / 125 / 3 | 0 / 125 / 2 | 9.9–11.7 | 1.72–2.53 | 982–984 entries, 78.5 MB |
| std + third-party | 3 | 0 / 0 / 3 | 0 / 0 / 2 | 0.7–0.9 | 0.35–0.43 | 107 entries, 1.4 MB |

The seeds, at `seedCPUs` 4 on the idle machine:

| batch | entries added | bytes | CPU-s | seconds |
|---|---|---|---|---|
| std `cgo1` | 3,827 | 158.0 MB | not recorded (a monitor bug since fixed: it read the cgroup after the container was gone) | 9.0 |
| std `cgo0` | 232 (it shares the rest with `cgo1`) | 31.3 MB | not recorded | 2.1 |
| std `notrimpath` | 2,663 | 157.0 MB | 25.3 | 12.5 |
| std `race` (opt-in) | 2,016 | 170.4 MB | 34.2 | 11.0 |
| third-party, from one reader's miss | 1,236 | 75.0 MB | 10.2 | 25.0 (downloads through the relay included) |
| std `cgo1` of a second toolchain (go1.27.3) | 3,827 | 158.0 MB | 25.9 | 8.8 |

The third-party batch: the reader's exit found 982 entries in its upper, its go.mod (50 requirements) and, in its compile outputs, the 125 third-party package paths it had compiled; the seed resolved them from the stand-in's store, imported the 97 that are not internal, and compiled their closure. A first try of it selected nothing, because the stand-in answered `/sumdb/sum.golang.org/supported` with sum.golang.org's own 404 and the loopback-only seed then could not verify a module; with the stand-in answering it as a proxy does, the batch published. A warm reader still leaves 107 entries (its own packages, its test link's inputs, vet facts), so the exit looks at an upper's first 8 MiB of archives itself and hands only a real miss to the scan.

### 16 and 32 readers at once, against the same engine with the store off

All readers of one burst are in one fresh scope (as a burst of one project's attempts is); the store off is the same engine with `sealedGo.mode` off, switched between bursts, each burst in a new scope. Three rounds, the order of the two arms alternating.

| readers | sealed store | burst s | go step p50 s | go step max s | CPU-s p50 | CPU-s, all readers | compiles per reader |
|---|---|---|---|---|---|---|---|
| 16 | off | 70.7, 72.9, 76.6 | 70.4, 72.1, 75.9 | 70.4–76.2 | 34.3–35.5 | 549–568 | 357 |
| 16 | on | 2.65, 2.71, 3.85 | 1.77, 1.80, 2.27 | 1.87–2.47 | 0.80 | 12.3–12.8 | 3 |
| 32 | off | 148.4, 149.2, 163.2 | 147.0, 147.5, 162.3 | 147.6–162.9 | 35.1–39.4 | 1,126–1,261 | 357 |
| 32 | on | 3.82, 4.88, 5.29 | 2.94, 2.96, 4.24 | 3.21–4.68 | 0.80 | 25.1–26.6 | 3 |

On an 8-vCPU machine the cold burst is CPU-bound (16 × 35 CPU-s / 8 CPUs ≈ 70 s); with the store the burst's CPU falls by a factor of about 45 and the go step is what the readers' own 3 packages, their links and the machine's start path cost.

A cross-check against the rig's own engine binary (`master-1adfee9e`, which has no sealed store), one round on a fresh boot: 16 at once 66.5 s (go step p50 65.6 s, CPU-s p50 32.0), 32 at once 138.7 s (137.5 s, 33.3), 357 compiles each; right after, this engine with the store on, 2.09 s and 3.64 s. The base engine's round was 6-14 % faster than the store-off arm's three; one round cannot say whether that is drift or a cost of this engine with the store off, which changes nothing in such a reader's start (no store, so no view either way).

### Aged project stores, the trim stamp and metacopy

A trusted writer (store off) filled scope `cf-aged` with the fixture's whole closure (3,056 entries the job uses); its entries were then aged with `touch` and its `trim.txt` set, and one untrusted reader ran the job. The guest kernel (7.3.5) reports `metacopy=Y`, `index=Y`, `redirect_dir=Y`, `xino_auto=Y` (`/sys/module/overlay/parameters`, now in `GET /micropod/caches` `sealed.overlay`), so every view already has metacopy: no option was added.

| entries' age | store's trim.txt | sealed store | trim stamp | upper entries | upper bytes | whiteouts |
|---|---|---|---|---|---|---|
| 2 h | 60 s old | off | off | 3,056 | 12.5 MB | 0 (2 of 2) |
| 2 h | 60 s old | off | on | 3,056 | 12.5 MB | 0 (2 of 2) |
| 6 days | 2 days old | off | off | 3,056 | 12.5 MB | 35 (2 of 2) |
| 6 days | 2 days old | off | on | 3,056 | 12.5 MB | 0 (2 of 2) |
| 6 days | 2 days old | on | off | 106 | 0.43 MB | 0 (2 of 2) |
| 6 days | 2 days old | on | on | 106 | 0.44 MB | 0 (2 of 2) |

32 readers at once on the 6-day store:

| sealed store | trim stamp | upper entries, all | upper bytes, all | whiteouts, all | burst s | CPU-s, all |
|---|---|---|---|---|---|---|
| off | off | 97,837 | 401 MB | 1,098 | 3.98 | 21.6 |
| off | on | 97,817 | 401 MB | 0 | 3.95 | 21.7 |
| on | off | 3,398 | 13.9 MB | 0 | 3.03 | 19.2 |
| on | on | 3,397 | 14.0 MB | 0 | 3.07 | 19.2 |

What that says:

- Every entry a reader uses that is over an hour old is copied up when Go refreshes its mtime; with metacopy that is about 4 KB each (12.5 MB for 3,056), not the entry. The sealed generations are dated 2100, so a reader never copies one up: with the store on, the upper holds only what the reader compiled itself (106).
- The trim stamp takes the whiteouts to 0. Here they were only the 35 entries this job did not use (Go trims after the build, when the used entries were already refreshed); a store that has served many revisions has more unused entries, and each reader whites out every one of them. It did not change time at this size.

### Nothing but the seeder changes the store

`GET /micropod/caches/sealed/hash` (a content hash of every generation: each entry's name, mode, owner, size, mtime and bytes) before and after each attempt, with an L0 entry name every view shows:

| attempt | result | sealed hash |
|---|---|---|
| an untrusted reader writes a marker, overwrites and deletes L0 entries in its view | done, in its own upper | unchanged |
| `docker cp` over an L0 entry into a running reader's view | rc 0; the reader then reads its own copy | unchanged |
| a child created on an untrusted reader's socket, labelled trusted and scope `sealed` | create refused: a child stays in its creator's scope | unchanged |
| the same child labelled trusted in its creator's scope | created untrusted (`trustFrom: claim-refused`); its overwrite stays in its upper | unchanged |
| trusted writers labelled scope `sealed`, `global` and `gobuild` overwrite an L0 entry | done in their view; their stores get only their own new entries | unchanged |
| a volume named `micropod-ci-scoped-sealed-gobuild` | an ordinary alias of `scopes/sealed/gobuild` | unchanged |
| `--privileged`, `--cap-add SYS_ADMIN`, `--device /dev/vdb`, `--security-opt` | refused: unsupported Docker option | unchanged |
| a bind of `/var/lib/micropod/caches` or `…/caches/sealed` | refused: outside the workspace | unchanged |
| `golang:1` retagged to alpine, then a policy re-read | the key stays `9bbd1b0e…` (resolved by digest); a reader of the retagged tag gets no Go view; no seed ran | unchanged |
| a reader that missed, with a go.mod that replaces a module | `harvest=refused-replace` | unchanged |
| a reader that missed, with a go.mod requiring `corp.example/secret` and archives planted naming it | harvested; the seed dropped the module (the stand-in held no copy: 4 only-if-cached misses, 0 upstream fetches naming it) and compiled the public package beside it from the store | std unchanged; the modules series got generation 2 from the seeder (13 entries), and generation 1 went once unheld |

### Seeds and bursts at the same time

A seed starts only out of idle time and is frozen while the machine works. To test the freezer, a 32-wide warm burst (one fresh scope, the fixture, sealed store on) was started 1 s after a seed began, each followed at once by a control burst with no seed running (a new seed waits 30 s of idle, so none starts during the control). The seeds were std batches of other pinned toolchains (each 9-41 s), at `seedCPUs` 4 on the 8 vCPUs.

| monitor check | round | seed running at the start (frozen for) | burst s, seed | burst s, control | go step p50 s, seed / control |
|---|---|---|---|---|---|
| every 1 s | 1 | toolchain A std `race` (20 s) | 4.24 | 3.92 | 3.20 / 3.04 |
| | 2 | toolchain C std `cgo1` (29 s) | 4.12 | 4.00 | 3.20 / 3.09 |
| | 3 | toolchain C std `cgo0` (17 s) | 4.05 | 3.96 | 3.01 / 2.98 |
| | 4 | toolchain C std `notrimpath` (29 s) | 4.15 | 3.56 | 3.14 / 2.79 |
| every 100 ms | 1 | toolchain D std `cgo1` (18 s) | 3.54 | 3.41 | 2.67 / 2.66 |
| | 2 | toolchain D std `cgo0` (17 s) | 3.46 | 3.68 | 2.73 / 2.70 |
| | 3 | toolchain D std `notrimpath` (18 s) | 3.49 | 3.47 | 2.68 / 2.58 |
| | 4 | toolchain D std `race` (18 s) | 4.82 | 3.45 | 3.28 / 2.68 |

Every burst's 32 readers exited 0 with 3 compiles each. With the monitor checking once a second, all four bursts that began beside a seed were slower than all four controls, by 2-17 %: the seed ran unfrozen for up to a second as the burst's starts began. The monitor now checks every 100 ms (the create and start counters are atomic reads; the CPU and pressure figures are the sampler's). With that, three of four such bursts were inside the controls' spread (3.41-3.68 s); the fourth took 4.82 s, 40 % longer, though its seed was frozen for 18 s of it. Why was not established; the seed's own writes to the cache disk in the second before the burst are one candidate (the guest's disk flushes are the Mac's fsyncs). So: not shown to slow a burst in three rounds of four, and one round that did.

### A new generation while readers hold the old one, and a toolchain change

- Four untrusted readers of toolchain A mounted A's `std@gen-000003` and `mod@gen-000001` (and B's `std@gen-000004`), then waited. Meanwhile A's race batch published A's `std@gen-000004`, and a third toolchain's four std batches published its generations 1-4. The four then ran the job: all exited 0, each with 0 / 0 / 3 compiles, 0.45-0.47 s (an undisturbed reader beforehand: 0 / 0 / 3, 0.40 s). The inventory showed A's `gen-000003` held while they ran; the generations they had held were gone 301 s after they exited (the next collection: one runs after every seed and every 5 minutes).
- A reader of toolchain A was started; A was then unpinned (only B pinned). It exited 0 with 0 / 0 / 3 compiles on the generations it had mounted. A's generations and its key were gone 40 s after it exited (the collection after the next seed).

### After the review fixes: the real depproxy, a setup-go job, writers' trims

Measured again on a throwaway machine with the engine of `claude/sealed-go-store` after the review fixes (b31071a22; the go1.27.2 seeds and readers and the switch-off below ran on 3c27f0e29, which adds the fix described at the end), the same way (8 vCPU, 16 GiB, 24 GiB cache disk, the rig's payload `master-1adfee9e` with only the engine replaced, `defaultTrust: untrusted`, `dockerSocket: any`, `defaultLimits: none`, `sharedL0`, `proxyUntrusted`, `sealedGo.mode: modules` pinning the rig's `golang:1`), except: the disks flushed with `barrier` (not the OS disk `fsync`), and `goProxy` was Cuttlefish's own depproxy, built from its `claude/sealed-go-store` branch (bd191239) and run on the Mac at `127.0.0.1:17677` with a store of its own (`-allow-loopback`), reached as `http://10.42.0.1:17677/go`. The image store started empty; `golang:1` was pulled by digest. Readers are `docker run` labelled as Cuttlefish untrusted attempts in scopes nobody had written, running the burst go step (the gate's fixture, `go test -x -count=1 -run '^$' ./...` then `go build .`).

The std seeds, at `seedCPUs` 4 (CPU now recorded for every batch):

| batch | entries added | bytes | CPU-s | seconds |
|---|---|---|---|---|
| std `cgo1` | 3,827 | 158.0 MB | 29.9 | 8.8 |
| std `cgo0` | 232 | 31.3 MB | 6.8 | 2.7 |
| std `notrimpath` | 2,663 | 157.0 MB | 27.9 | 8.1 |

The third-party slice against the real depproxy:

- The first reader (u0) compiled 0 std, 125 third-party and 3 own packages (11.8 CPU-s). It got no `GOPROXY`: on a fresh cache disk the shared module store does not exist yet, so the engine leaves the gomod unit out of a reader's start, and the proxy setting goes with it; it fetched from proxy.golang.org. Its exit harvested 125 packages and queued a batch.
- The seed probed `/cache-only/healthz` (200, `X-Cuttle-Depproxy-Cache-Only: go`), then asked the proxy for the go.mod of the 50 requirements under `/cache-only/go/`: 50 misses (404 naming `go`), no upstream request, and the batch failed as transient (`proxy: the dependency proxy holds none of the 50 required modules`), as designed.
- A trusted container in another scope ran `go mod download` through the proxy's ordinary `/go/` path, as jobs on the rig fill it: 149 upstream fetches, 63 MB stored. After `POST /micropod/caches/sealed/retry`, the batch published 48 s later (30 s of that the idle window): 97 packages selected, 0 failed, 1,236 entries, 75.0 MB, 11.5 CPU-s, 17.0 s including its downloads through the relay. The proxy counted 192 cache-only hits, 64 cache-only misses (modules of the graph no job had fetched, which drop out) and 180 checksum database requests, and its `upstream_requests` stayed at 149: no seed request reached an upstream.
- Three untrusted readers of three more fresh scopes: 0 / 0 / 3 compiles, vet 0 / 0 / 2, 0.8 CPU-s, 0.42-0.43 s, 107 upper entries each, `harvest=known`. The design's targets for `sealed_modules_reader` (compiles at most 4, vet at most 2, upper entries at most 120, go step at most 1.0 s and 1.5 CPU-s) all hold. Cuttlefish's gate summary (`scripts/gates/phase-a/sealed_summary.py`) sets `MODULES_UPPER_ENTRIES_MAX = 50` ("measured 20"); this fixture's warm reader leaves 107, so that line of the gate would fail as written. The gate script itself was not run here: it drives the rig's agent against the rig's machine.
- 32 readers at once in one fresh scope: burst 5.06 s, go step p50 3.34 s (max 3.82), CPU-s p50 0.80, 26.0 in all, 0 / 0 / 3 compiles each (earlier: 3.82-5.29 s, 2.94-4.24 s, 0.80, 25.1-26.6).

A GitHub Actions style job: `buildpack-deps:noble` (Ubuntu 24.04, gcc 13.3, no `go`), which installs the official go1.27.4 release into `/opt/hostedtoolcache/go/1.27.4/arm64` as `actions/setup-go` does (its `compile` is byte-identical to `golang:1`'s), then runs the same go step, untrusted, each run in a fresh scope:

| sealed store | runs | compiles std / third-party / own | vet std / tp / own | cgo runs | CPU-s | go step s |
|---|---|---|---|---|---|---|
| off (what such a job got before: no Go view at all) | 2 | 229 / 125 / 3 | 219 / 125 / 2 | 6 | 28.8, 29.2 | 5.14, 5.09 |
| on | 4 | 14 / 11 / 3 | 14 / 11 / 2 | 6 | 8.6-9.4 | 2.38-2.61 |

The 14 standard packages and 11 third-party ones it still compiles are those whose action names the C compiler (gcc 13.3 against the toolchain image's), and what depends on them. Its upper held 739 entries, 60 MB; its harvest is `not-pinned` (nothing is seeded for an image no key pins).

What the extra view costs a container that runs no Go: 12 sequential untrusted `docker run --rm alpine:3.20 true`, each in a fresh scope, alternating the store on and off in two rounds: medians 94 and 84 ms with the store on, 89.5 and 81 ms off (each round's spread 78-108 ms).

A reader with the trim stamp off and no project store (no `trim.txt` in any lower now, so Go runs its trim over the generations on every run): 0.39-0.45 s and 0.8-0.9 CPU-s, against 0.36-0.43 s and 0.7-0.9 CPU-s with the stamp on, 0 whiteouts either way, three runs each.

A trusted writer and its store's `trim.txt`, five writers in one scope, each printing the `trim.txt` its view shows before and after `go build`: the first saw none (no generation has one now) and its trim's stamp went into the store; the second saw that stamp and left it; a third set it two days back; the fourth saw the aged stamp, trimmed and wrote a fresh one; the fifth saw that and left it. So a writer trims when its own store is a day overdue, and not otherwise.

Seeds beside bursts, with the seed running beside the seeder's loop: a second toolchain (go1.27.3) was pinned, and a 32-wide warm burst started 1 s after one of its std seeds began, followed at once by a control burst. Burst s seeded / control: 4.50 / 4.42 (`cgo1`), 4.42 / 4.42 (`cgo0`), 4.32 / 4.38 (`notrimpath`); go step p50 3.08 / 2.91, 2.98 / 2.96, 2.82 / 2.89; 0 / 0 / 3 compiles throughout. Two further pairs ran beside the same `cgo1` seed, frozen through both: 4.47 / 4.44 and 4.32 / 4.43. The seeds were frozen 53, 30 and 29 s and completed. A modules seed running when the store was switched off (`mode: off`) was stopped (`reason=off`, 4.2 s after it began, 2 s of it before the switch: the policy is read every 2 s) and published nothing; the store and its generations stayed.

This run found a regression in the first round of fixes, fixed in 3c27f0e29: with every std above every mod, validation also checked a batch against other toolchains' generations, and dropped an output another toolchain held with the same bytes, and with it every action that named it. go1.27.3's `cgo1` batch beside go1.27.4 published 668 entries (773 identical outputs dropped, 2,386 actions with them), and its readers then ran 219 std vet steps and 6 cgo steps (13.6 CPU-s against 9.6). With the fix, go1.27.2's batches published whole: 3,827, 232 and 2,663 entries, and its reader vetted 0 std packages.

Not measured: eviction under the cap (the new stamping and the cascade are unit-tested only), the budget check before a pod at a real cap, the output meter on a real large seed, state.json over a long life, and a real GitHub Actions job through the control plane.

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

## Async coalescing Virtio-Blk flush, 8-queue I/O & live lifecycle (2026-12-15, HVF engine `v0.24.2`)

Measured on `Gamma-128GB` (Apple M5 Max, 18 cores, 128 GiB RAM, macOS 26.5.1, Linux `7.3.5-micropod-cc`, 16 vCPU / 47 GiB guest, `osDiskFlush=fsync`, `vda_mq=8` vs `4`) comparing `v0.24.1` (`59ebd5d92f2f`) and `v0.24.2` (`9a716799d4a7`). Full receipt: [2026-12-15 write-up](benchmarks/2026-12-15/async-blk-flush-and-v0242-live.md) ([raw JSON](benchmarks/2026-12-15/async-blk-flush-and-v0242-live.json)).

### Controlled ext4 `O_DIRECT` random reads under 8-way `fsync` storm (5 s, `disk.ext4`)

| metric (`disk.ext4` / `vda`) | `v0.24.1` (4q sync flush) | `v0.24.2` Run 1 (8q async flush) | `v0.24.2` Run 2 (8q async flush) | delta (`v0.24.1` → Run 2) |
|---|---:|---:|---:|---|
| `O_DIRECT` random read IOPS | 36,075 | 44,582 | **46,344** | **+28.5%** |
| `O_DIRECT` read p50 / p95 / p99 | 0.088 / 0.226 / 0.356 ms | 0.067 / 0.164 / 0.263 ms | **0.069 / 0.165 / 0.259 ms** | **−21.6% / −27.0% / −27.2%** |
| Guest `vda` `readAvgMs` / `writeAvgMs` (eBPF) | 0.103 / 0.344 ms | 0.082 / 0.296 ms | **0.078 / 0.208 ms** | **−23.8% / −39.5%** |
| Guest `vda` `weightedWaitMs` (eBPF) | 76,814 ms | 74,348 ms | **59,240 ms** | **−22.9%** |
| Host `fsync()` syscalls (`flush_syncs`) | 41,880 *(63,366 flushes)* | 25,234 *(66,046 flushes)* | **25,510** *(66,425 flushes)* | **−39.1% fewer syscalls (`2.60×` coalescing)** |

### Everyday Docker lifecycle & API latency (`v0.24.2`, `alpine:3.20`, `n=10`, 0 leaked)

| op | `v0.24.0` (p50) | **`v0.24.2` p50 (p95 / min)** | Docker Desktop (Sep 2026 ref) | note |
|---|---:|---:|---:|---|
| `GET /_ping` / `containers/json` / `images/json` | 0.62 / 0.56 / 2.44 ms | **0.29 / 0.32 / 1.65 ms** | 1.9 / 35.2 / 153.7 ms | **6.6× / 110× / 93× vs Desktop** |
| `GET /system/df?type=volume` | 88.68 ms | **0.43 ms** (0.55 / 0.39) | — | **206× vs `v0.24.0`** (active-vol TTL cache) |
| `create` / `start` / `rm` | 2.63 / 51.27 / 2.69 ms | **1.66 / 37.77 / 1.92 ms** | 45.2 / 69.6 / 26.8 ms | `start` min `22.25 ms`; **27× / 1.8× / 14× vs Desktop** |
| `exec create` / `exec start` | 0.48 / 4.29 ms | **0.40 / 3.08 ms** | 2.5 / 19.6 ms | **6.3× / 6.4× vs Desktop** |
| `sequential full lifecycle` (`create→start→wait→rm`) | — | **77.95 ms** (min `61.76 ms`) | — | `10×` concurrent: **292.99 ms** (**8.9× vs Desktop**) |

## Everyday Docker lifecycle & API latency (2026-12-12, HVF engine `v0.23.3`)

Measured over `~/.micropod/hvf/run/docker.sock` on live Gamma (Apple M5 Max, 18 cores, 128 GiB RAM, macOS 26.5.1, Linux `7.3.5-micropod-cc`, 16 vCPU guest, `load1 = 36.79`, 5–6 live containers, 39 images, 60+ volumes), `alpine:3.20` pre-pulled, API `n=30`, lifecycle `n=10`, mutations `n=10`. Full receipt: [2026-12-12 write-up](benchmarks/2026-12-12/wave1-wave2-docker-lifecycle-and-engine.md) ([raw JSON](benchmarks/2026-12-12/wave1-wave2-docker-lifecycle-and-engine.json)).

### API latency & `/system/df` p50, ms — lower is better

| op | HVF `v0.23.2` (load 80.9) | HVF `v0.23.3` p50 (p95, load 36.8) | Docker Desktop (Sep 2026 ref) | verdict |
|---|---:|---:|---:|---|
| `GET /_ping` | 0.45 | **0.34** (0.42) | 1.9 | **5.6× faster** |
| `GET /version` | 0.43 | **0.27** (0.38) | 5.4 | **20× faster** |
| `GET /info` | 2.13 | **0.28** (0.46) | 4.6 | **16.4× faster** (lock-free `atomic.Pointer`) |
| `GET /containers/json?all=1` | 0.91 | **0.40** (0.58) | 35.2 | **88× faster** |
| `GET /images/json` (39 images) | 6.12 | **3.43** (4.48) | 153.7 | **45× faster** |
| `GET /containers/{id}/json` | 1.27 | **0.45** (0.65) | 1.8 | **4.0× faster** |
| `GET /volumes` / filtered | 1.14 / 1.34 | **0.48** / **0.42** | — | **2.4×–3.2× faster** (`sync.Map` `volCache`) |
| `GET /images/{missing}/json` (404) | 0.67 | **0.35** (cold 0.87) | — | **1.9× faster** (lock-free negative cache) |
| `GET /system/df` (warm, full) | 1,873.8 | **139.9** (cold 695.9) | 9,003.1 | **64× vs Desktop · 13.4× vs v0.23.2** |
| `GET /system/df?type=volume` | 174.1 | **0.80** (1.33) | — | **217× faster** (idle volume usage cache) |
| `GET /system/df?type=container` | 1,621.2 | **122.0** (125.1) | — | **13.3× faster** (parallel upperdir walk) |
| `POST /volumes/create` / `DELETE` | 12.9 / 20.4 | **4.57** / **3.25** | — | **2.8× / 6.3× faster** (journal group commit) |
| `POST /networks/create` / `DELETE` | 38.1 / 49.7 | **4.62** / **28.93** | — | **8.2× / 1.7× faster** (`iptables-restore`) |

### Everyday lifecycle p50, ms (`alpine:3.20`)

| phase | HVF `v0.23.3` (clean SIGTERM / `t=0`) | Docker Desktop (Sep 2026 ref) | Legacy Apple-VM shim (Sep 2026) | note |
|---|---:|---:|---:|---|
| `create` | **2.02–2.18** (`min 1.39`) | 45.2 | 39.2 | **~22× faster than Desktop** |
| `start` | **28.15–53.73** (`min 26.11`) | 69.6 | 529.0 | **1.3×–2.5× faster than Desktop · 10×–19× vs legacy shim** |
| `exec create` | **0.40–0.49** | 2.5 | 0.9 | **5×–6× faster than Desktop** |
| `exec start` | **4.55–4.94** (`min 4.07`) | 19.6 | 73.1 | **~4.1× faster than Desktop** |
| `logs` | **0.53–0.59** | 4.6 | 28.3 | **~8× faster than Desktop** |
| `stop` | **64.5** (`sleep t=2`: 2,229) | 2,083 (`sleep t=2`) | 72.2 (atomic) | Honors full POSIX SIGTERM grace on `sleep t=2` |
| `rm` | **2.29–2.48** (`min 1.84`) | 26.8 | 69.5 | **~11.5× faster than Desktop** |
| **FULL roundtrip** | **131.4–134.4** (`min 77.1`) | 2,252 (`sleep t=2`) | 838 | **6.3× vs legacy shim** (`sleep t=2`: 2,267 ms parity) |
| `10× concurrent` full lifecycle | **635.5 ms** (`63.6 ms/op`) | 2,620 ms | 6,500–9,000 ms | **4.1× faster than Desktop · 10×–14× vs legacy shim** |
| `10× concurrent` `run --rm true` | **572.2 ms** (`57.2 ms/op`) | — | — | `10×` `vol/ctr create+rm`: **19.2 ms / 30.2 ms** |

## Legacy Apple-runtime shim baseline (2026-09-22, M-series, historical)

> **Historical note:** The tables below measured Micropod's original September 2026 Docker shim wrapping Apple's per-container micro-VM CLI (`container`), before Micropod's shared Rust HVF engine (`micropod-vmm` + Linux `7.3.5-micropod-cc` + containerd) replaced it as the default engine. See the December 12 `v0.23.3` HVF results above for current numbers.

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
