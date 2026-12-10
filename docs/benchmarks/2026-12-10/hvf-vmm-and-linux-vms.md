# HVF VMM, fast Linux VMs, and sandbox optimizations on Gamma

Micropod's Rust `Hypervisor.framework` VMM (`micropod-vmm`), guest init (`mp-hvf-init`), ephemeral sandboxes (`micropod sandbox`), persistent Linux VMs (`micropod vm`), and container engine (`guest/runner`) were benchmarked on Gamma (Apple M5 Max, 18 CPU cores, 128 GiB memory, macOS 26.5.1 build 25F80, Linux `7.3.5-micropod-cc` with 16 KiB pages) comparing `v0.20.0` (`c6dbe1837`) against branch `perf/vmm-linux-vms` (`77356ad78`).

Across three paired interleaved VMM rounds (4 vCPU, 1 GiB) and quiet-host progression captures, `micropod-vmm` cut boot MMIO exits **154x** (`36,460` to `236`), cut idle host interrupt wakeups **15.4x** (`423.5/s` to `27.5/s`; quiet `422.2/s` to `29.5/s`), dropped idle host CPU **1.62x to 2.69x** (`0.779%` to `0.482%` under load; `0.805%` to `0.299%` quiet), trimmed idle host physical footprint by **29.6 MiB** (`145.3` to `115.7 MiB`), doubled `eth0` TCP egress download throughput (**1.91x** single-stream `3,764` to `7,200 MiB/s`, **2.15x** 4-stream `3,161` to `6,802 MiB/s`), lifted `VirtioBlk` 16 KiB random reads under an `fsync` storm **4.09x** (`21,506` to `87,894 IOPS`), raised 64 MiB sequential write + `fsync` **1.55x** (`3,854` to `5,988 MiB/s`), and brought cold Linux kernel-to-exec boot under 100 ms on a quiet host (`126.67 ms` to `98.36 ms`, `-22.3%`, best `88.56 ms`). Switching ephemeral `micropod sandbox run` onto the HVF backend beat Apple Virtualization.framework (VZ) by **2.03x** on a quiet host (`348.3 ms` to `171.7 ms`, 3/3 pairs) and **1.46x** under heavy CI background load (`879.7 ms` to `601.0 ms`, 5/5 pairs). New persistent `micropod vm` Linux VMs (4 vCPU, 2 GiB, 8 GiB sparse ext4) cold-boot in `154` to `273 ms` internal (`169.4` to `288.4 ms` CLI wall), answer `vm exec` in `16.7 ms` median (`16.2 ms` min, including ~15 ms debug Swift binary startup), snapshot via APFS CoW in `26.6 ms`, gracefully shut down via PSCI in `80.1 ms`, and idle at **`0.252%` host CPU**, **`20.6` interrupt wakeups/s**, and **`143.9 MiB` physical footprint**. [Every raw sample and commit fact](hvf-vmm-and-linux-vms.json)

## Test setup and load disclosure

- **Machine**: Gamma, Apple M5 Max (18 cores, 128 GiB RAM, macOS 26.5.1 build 25F80).
- **Guest kernel**: `7.3.5-micropod-cc` (`aarch64`, 16 KiB pages).
- **Commits compared**:
  - Baseline: `c6dbe1837` (`v0.20.0`, unmodified `micropod-vmm` release binary).
  - Intermediate quiet milestones: `8caa3c5bb` (idle wakeups / GIC / IRQ / `EVENT_IDX`), `8ec7762b1` (`VirtioConsole` / PL031 RTC / FDT `rng-seed` / `PSCI_CPU_OFF` / zero-copy kernel), `bdd4d4837` (Virtio devices before `VirtioFs` queue-count tuning), `30af7093b` (`VirtioFs` 1-queue default + fast HVF sandbox + `micropod vm`).
  - Final optimized: `77356ad78` (`perf/vmm-linux-vms` HEAD, adding container engine & Compose speedups on top of `30af7093b`).
- **Background CI load**: Gamma runs a live CI rig. The quiet progression (`baseline` through `step5`) and the 3-pair quiet sandbox / `micropod vm` run executed between 12:30 and 13:35 AEST while Gamma was lightly loaded. The final interleaved A/B sweep (`17:19` to `17:23` AEST) saw a CI wave begin midway through Suite A (between `A_base_1` and `B_opt_1`), raising 1-minute load average to **`24.34`**. Because Suite A's 5-boot loop ran consecutively per binary rather than strictly alternating single boots, `B_opt_1` and `B_opt_2` absorbed that load jump while `A_base_0` and `A_base_1` did not. We therefore disclose both the quiet runs and a dedicated strictly-interleaved 5-pair cold-boot A/B (`Suite A2`) run back-to-back under `load1 = 24.34`.

## Suite A: Paired interleaved VMM A/B (`c6dbe1837` vs `77356ad78`)

Each run boots a 4 vCPU, 1 GiB VM running the same static Go guest benchmark (`guest-bench.cpio`), measures 5 cold boots, a 4-second idle window via macOS `proc_pid_rusage(RUSAGE_INFO_V4)`, `VirtioBlk` (`QD1`, `QD8`, 16 KiB random reads during a concurrent `fsync` storm, and 64 MiB sequential write + `fsync`), `eth0` vsock-backed TCP egress (`128 MiB` 1-stream download, 4-stream download, 1-stream upload), `VirtioFs` (`workspace` and `extra` shares, 512 files), `VirtioBalloon` (256 MiB `mmap`/`munmap` host physical footprint reclaim), PL031 RTC wall-clock year, and `PSCI_CPU_OFF` / re-online vCPU hotplug.

| Metric (4 vCPU, 1 GiB) | Baseline (`v0.20.0`) | Optimized (`77356ad78`) | Delta (paired median) | Quiet-host reference |
| --- | ---: | ---: | ---: | ---: |
| Boot MMIO exits (median) | 36,460 | **236** | **154x fewer** (3/3) | 36,460 -> **236** |
| Cold boot, strictly interleaved (n=5 pairs, load 24.34) | 219.15 ms | **183.57 ms** | **-16.2%** (4/5) | 126.67 -> **98.36 ms** (-22.3%) |
| Cold boot, Suite A pair 0 (pre-CI wave, n=5) | 131.02 ms | **98.87 ms** | **-24.5%** | best **88.56 ms** |
| Idle interrupt wakeups/s (4 s window) | 423.5 /s | **27.5 /s** | **15.4x lower** (3/3) | 422.2 -> **29.5 /s** (14.3x) |
| Idle host CPU % (4 s window) | 0.779% | **0.482%** | **1.62x lower** (3/3) | 0.805% -> **0.299%** (2.69x) |
| Idle host physical footprint | 145.3 MiB | **115.7 MiB** | **-29.6 MiB** (-20.4%, 3/3) | 145.9 -> **115.6 MiB** |
| `eth0` TCP download, 1 stream (128 MiB) | 3,764 MiB/s | **7,200 MiB/s** | **1.91x faster** (3/3, peak 7,354) | 3,698 -> 4,811 MiB/s |
| `eth0` TCP download, 4 streams (128 MiB) | 3,161 MiB/s | **6,802 MiB/s** | **2.15x faster** (3/3, peak 6,804) | 3,267 -> 6,072 MiB/s |
| `eth0` TCP upload, 1 stream (128 MiB) | 4,195 MiB/s | 4,110 MiB/s | -2.0% (flat, 2/3 faster) | 3,488 -> 3,436 MiB/s |
| `VirtioBlk` 16K rand under `fsync` storm | 21,506 IOPS | **87,894 IOPS** | **4.09x faster** (3/3, peak 88,498) | 20,612 -> 62,628 IOPS |
| `VirtioBlk` 64 MiB seq write + `fsync` | 3,854 MiB/s | **5,988 MiB/s** | **1.55x faster** (2/3, peak 6,288) | 1,713 -> 3,446 MiB/s |
| `VirtioBlk` 16K rand QD1 | 40,937 IOPS | **41,625 IOPS** | +1.7% (3/3, peak 80,547) | 43,588 -> 36,463 IOPS |
| `VirtioBlk` 16K rand QD8 | 104,110 IOPS | **108,348 IOPS** | +4.1% (2/3) | 126,529 -> 88,999 IOPS |
| `VirtioFs` workspace `par8_read` (512 files, 32 MiB) | 46.98 ms | **41.02 ms** | **-12.7%** (2/3) | 42.14 -> 75.38 ms (4Q bug, fixed) |
| `VirtioFs` workspace seq open/read/close | 75.56 us/file | **71.15 us/file** | **-5.8%** (2/3) | 68.27 -> 84.87 us (4Q bug, fixed) |
| `VirtioFs` workspace `write_128x4k` | 19.83 ms | **17.81 ms** | **-10.2%** (3/3) | 17.98 -> 45.31 ms (4Q bug, fixed) |
| `VirtioFs` extra `par8_read` | 44.04 ms | **43.03 ms** | -2.3% (2/3) | 47.28 -> 52.07 ms |
| `VirtioFs` extra seq open/read/close | 66.66 us/file | 69.84 us/file | +4.8% (noise, 2/3 faster) | 65.74 -> 72.96 us |
| `VirtioFs` extra `write_128x4k` | 17.04 ms | 18.14 ms | +6.5% (0/3; see caveats) | 17.16 -> 19.07 ms |
| `VirtioBalloon` 256 MiB `munmap` / host reclaim | 6.79 ms / 219.7 MiB | 7.29 ms / 200.7 MiB | +7.3% under load (2/3 faster) | 6.56 -> **4.47 ms** / 212.5 MiB |
| Guest wall-clock year at boot (PL031 RTC) | 1970 | **2026** | Fixed | 1970 -> **2026** |
| Guest vCPU hotplug (`PSCI_CPU_OFF` + re-online) | Crashes (`rc=3`) | **PASS** | Fixed | Crashes -> **PASS** |

*Note on the quiet-host reference column:* the quiet column compares `baseline.json` (`c6dbe1837`) with `step5.json` (`bdd4d4837`), which was captured *before* commit `30af7093b` reverted the default `VirtioFs` queue count from 4 back to 1 and tuned `VirtioBlk`/`eth0` final buffering. The paired A/B column measures the final `77356ad78` binary.

### Why each VMM metric moved

- **154x fewer boot MMIO exits and sub-100 ms cold boot**: `VirtioConsole` (`hvc0`, `console=hvc0 earlycon=pl011,0x09000000`) replaced byte-at-a-time PL011 MMIO polling during kernel boot, cutting MMIO traps from `36,460` to `236`. Zero-copy `mmap` kernel loading (plus transparent `Image.gz` support) avoids copying the uncompressed kernel image and skips dirtying untouched RAM pages, saving `29.6 MiB` of idle host physical footprint (`145.3` -> `115.7 MiB`).
- **15.4x fewer idle interrupt wakeups (`423.5/s` -> `27.5/s`)**: Previously, `VmmIo` and device pollers woke host threads every 5 to 20 ms (`~420 wakeups/s`) even when every vCPU sat in `WFI`. Replacing periodic timeouts with event-driven `kqueue` (`EVFILT_USER` wakeups, `EVFILT_VNODE` watchers), coalesced GIC SPI assertion (tracking an asserted-SPI bitmap to suppress duplicate `hv_gic_set_spi` syscalls), lock-free MMIO `INTERRUPT_ACK` (`AtomicU32::fetch_and`), and `VIRTIO_RING_F_EVENT_IDX` + `VIRTIO_RING_F_INDIRECT_DESC` dropped idle host wakeups to ~25–29/s (guest `NO_HZ_IDLE` tick floor).
- **2x `eth0` TCP egress (`3.76` -> `7.20 GiB/s` 1-stream; `3.16` -> `6.80 GiB/s` 4-stream)**: Enabling `VIRTIO_NET_F_MRG_RXBUF`, `VIRTIO_NET_F_CSUM`, `VIRTIO_NET_F_GUEST_CSUM`, and `VIRTIO_NET_F_GUEST_TSO4` lets the host emit up to 64 KiB GSO/TSO4 frames directly into merged guest RX buffers without per-MSS segmentation overhead, paired with an async TX dispatch path so RX delivery never stalls behind host socket writes.
- **4.09x `VirtioBlk` under `fsync` storm (`21.5k` -> `87.9k IOPS`) and 1.55x sequential write + `fsync`**: `VIRTIO_BLK_F_MQ` (4 queues, dedicated per-queue worker threads) plus `VIRTIO_BLK_F_WRITE_ZEROES` and `VIRTIO_BLK_F_DISCARD` (`F_PUNCHHOLE`) prevents an `fsync`/`F_BARRIERFSYNC` on one queue from blocking independent read queues.
- **`VirtioFs` queue-count lesson**: Enabling 4 `VirtioFs` request queues by default in `bdd4d4837` regressed `par8_read` from `42.1 ms` to `75.4 ms` (`+79%`) because `OPEN`/`RELEASE`/`LOOKUP` contended on `Mutex<FsCore>` across host worker threads. Restoring default `1` queue (with `MICROPOD_VIRTIOFS_QUEUES=N` opt-in for pure parallel data reads) while keeping unlocked `pread`/`pwrite`, `kq` watch deduplication, hard-link shared FUSE `nodeid`, `O_APPEND` `writev`, and `FALLOCATE`/`LSEEK`/`STATX` turned the regression into a **-12.7%** win on `workspace par8_read` (`46.98` -> `41.02 ms`).

## Suite B: Ephemeral Linux sandboxes (`micropod sandbox run`, Apple VZ vs Micropod HVF)

Workload: `micropod sandbox run docker.io/library/golang:1.27.4 -- /bin/echo ok` (Debian rootfs on 8 GiB sparse APFS-cloned ext4, signed debug Swift CLI binary, strictly interleaved pairs switching `MICROPOD_SANDBOX_BACKEND=vz` vs `hvf`).

| Capture | Pairs | Apple VZ median (range) | Micropod HVF median (range) | Speedup | HVF faster |
| --- | ---: | ---: | ---: | ---: | ---: |
| Quiet Gamma (`30af7093b`, 13:34 AEST) | 3 | 348.3 ms (345.3–351.9) | **171.7 ms** (157.1–175.3) | **2.03x faster** | 3 of 3 |
| Quiet Gamma earlier check (`30af7093b`, 13:33 AEST) | 3 | 381.4 ms (361.9–393.8) | **171.9 ms** (169.7–205.4) | **2.22x faster** | 3 of 3 |
| Loaded Gamma (`77356ad78`, 17:22 AEST, `load1 = 24.34`) | 5 | 879.7 ms (601.0–1,097.4) | **601.0 ms** (316.3–676.5) | **1.46x faster** | 5 of 5 |

The HVF sandbox backend pairs `micropod-vmm` with `mp-hvf-init` (`--mode sandbox`), passing a single framed `exec` request over vsock (`frameExecAck`), mounting the APFS-cloned rootfs directly in PID 1 without systemd, and automatically falling back to Apple VZ when VZ-only flags are requested (`--rootless-docker`, `--allow-host` MITM egress, `--secret`, `-p`) or `MICROPOD_SANDBOX_BACKEND=vz`.

## Suite C: Persistent HVF Linux VMs (`micropod vm`)

Workload: 4 vCPU, 2 GiB RAM Debian Linux VM (`docker.io/library/golang:1.27.4`, 8 GiB sparse ext4 rootfs) managed via `micropod vm create / exec / snapshot / clone / stop / start / rm` using the signed debug CLI binary.

| Operation | Quiet Gamma (`30af7093b`) | Loaded Gamma (`77356ad78`, `load1 = 24.34`) | Notes |
| --- | ---: | ---: | --- |
| `vm create` (APFS clone + boot + exec-ready) | **169.4 / 288.4 ms** CLI (`154 / 273 ms` internal) | 329.9 ms CLI | Persistent background `micropod-vmm` |
| Warm `vm exec -- /bin/echo` (median / min) | **16.7 ms** / **16.2 ms** (n=5) | 25.0 ms / 23.6 ms (n=10) | Includes ~15 ms debug Swift binary startup; vsock RTT ~1–2 ms |
| `vm snapshot` (APFS CoW disk clone) | **26.6 ms** | 31.4 ms | Instant metadata clone via `clonefile(2)` |
| `vm clone` (APFS CoW + boot) | **278.2 ms** CLI (`263 ms` internal) | 464.8 ms CLI | Independent writable ext4 rootfs |
| `vm stop` (graceful PSCI: SIGTERM + sync + ext4 RO) | **80.1 ms** | 215.8 ms (median of 3) | Clean ext4 unmount before `PSCI_SYSTEM_OFF` |
| `vm start` (cold restart of stopped VM) | **230.1 ms** | 1,362.9 ms (median of 3) | Sensitive to host CI contention |
| Idle running 2 GiB Debian VM (5 s window) | — | **0.252% host CPU**, **20.6 wakeups/s**, **143.9 MiB** footprint | Measured via `proc_pid_rusage` on live PID |

## Container engine and Compose optimizations (`77356ad78`)

In parallel with the VMM and Linux VM work, `77356ad78` removes container engine serialization bottlenecks and fixes Docker compatibility gaps, verified with the full `guest/runner` Go test suite running natively on Linux `7.3.5` inside the HVF sandbox (`45.88 s`, 100% pass) and 134/134 Swift tests (`HVFLinuxVMTests`, `HVFMachineTests`, `HVFWorkerTests`, `ComposeServiceTests`):

- **Lock-free container create I/O**: `dockerEngine.createFor` previously held `e.mu` across rootfs snapshot preparation, volume directory creation, and anonymous volume seeding. Moving all containerd/filesystem I/O outside `e.mu` allows concurrent `docker create` calls to run in parallel while keeping name-reservation atomicity via a pending-name guard.
- **Zero-spool arm64 `docker load`**: Native `linux/arm64` image loads now stream directly into `ctr.Import` without buffering the entire tarball onto disk first (only emulated foreign-arch manifests spool for rewriting).
- **Pre-start `docker cp` and `--rm` support**: `docker cp` into created (not yet started) containers and `--rm` containers now mounts the container's writable snapshot directly without erroring on stopped state.
- **Parallel Compose builds and service starts**: `ComposeService` runs `build` and `pull` phases concurrently and starts independent services within each topological dependency wave in parallel (`TaskGroup`), with `container_name`, `restart`, `depends_on` conditions, and `healthcheck` propagation.

## Honest caveats

1. **Background CI load during the paired sweep**: Gamma's live CI rig ramped to `load1 = 24.34` midway through Suite A (`B_opt_1` onward), which is why Suite A's non-interleaved 5-boot loop showed `131.36 ms` vs `220.32 ms` while strictly interleaved Suite A2 under the same load showed `219.15 ms` -> `183.57 ms` (`-16.2%`, 4/5 pairs) and quiet-host runs showed `126.67 ms` -> `98.36 ms` (`-22.3%`).
2. **`eth0` TCP upload is flat**: Single-stream upload stayed flat (`4,195` vs `4,110 MiB/s`, `-2.0%`; faster in 2 of 3 pairs, with one loaded outlier at `3,132 MiB/s`). The 2x speedup applies to host-to-guest download (`MRG_RXBUF` + `GUEST_TSO4`).
3. **`VirtioFs` extra-mount small writes (`+6.5%`)**: `virtiofs_extra write_128x4k` moved from `17.04 ms` to `18.14 ms` (`+1.1 ms`), while `virtiofs_workspace write_128x4k` improved from `19.83 ms` to `17.81 ms` (`-10.2%`). Both mounts now carry full `kqueue` host-edit invalidation and `FALLOCATE`/`LSEEK`/`STATX` parity.
4. **`VirtioBalloon` under load**: On a quiet host, 256 MiB `munmap` dropped from `6.56 ms` to `4.47 ms` (`-31.9%`); under `load1 = 24.34`, the 3-pair median was `7.29 ms` vs `6.79 ms` (optimized was faster in 2 of 3 pairs, with `200.7 MiB` vs `219.7 MiB` reclaimed within the fixed post-`munmap` settle window due to async coalescing).
5. **Debug CLI startup overhead in `micropod sandbox` and `micropod vm`**: Suites B and C invoked the unoptimized 129 MB debug Swift binary (adding ~15 ms of dyld/Swift runtime launch overhead to every `vm exec` and `sandbox run`). Release builds trim CLI startup latency further, though the `2.03x` VZ-vs-HVF ratio uses the exact same debug binary on both sides.
6. **Sandbox fallback to Apple VZ**: `micropod sandbox run` defaults to HVF for fast isolated execution and automatically routes to Apple VZ when `--rootless-docker`, `--allow-host` (host MITM egress), `--secret`, or `-p` port publishing is requested, or when `MICROPOD_SANDBOX_BACKEND=vz` is set.

## Reproducing

```sh
# 1. Build the Rust VMM and guest initramfs
cargo build --release --manifest-path vmm/Cargo.toml
(cd vmm/guest-init && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o ../target/mp-hvf-init .)

# 2. Run Rust VMM, Go guest-init, and Swift HVF / Compose tests
cargo test --manifest-path vmm/Cargo.toml
(cd vmm/guest-init && go test ./...)
swift test --filter "HVFLinuxVMTests|HVFMachineTests|HVFWorkerTests|ComposeServiceTests"

# 3. Compare ephemeral sandbox backends directly (interleaved)
MICROPOD_SANDBOX_BACKEND=vz  micropod sandbox run golang:1.27.4 -- /bin/echo ok
MICROPOD_SANDBOX_BACKEND=hvf micropod sandbox run golang:1.27.4 -- /bin/echo ok

# 4. Exercise persistent Linux VMs
micropod vm create devbox golang:1.27.4 --disk 8
micropod vm exec devbox -- uname -a
micropod vm snapshot devbox clean
micropod vm clone devbox devbox2 --snapshot clean
micropod vm stop devbox && micropod vm rm --force devbox devbox2
```
