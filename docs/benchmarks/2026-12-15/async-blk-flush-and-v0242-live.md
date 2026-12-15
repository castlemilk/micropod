# Async coalescing Virtio-Blk flushes, 8-queue I/O, active guest reclaim, and everyday Docker lifecycle (`v0.24.0` → `v0.24.2`)

Across `v0.24.1` ([PR #436](https://github.com/castlemilk/micropod/pull/436), [PR #437](https://github.com/castlemilk/micropod/pull/437)) and `v0.24.2` ([PR #443](https://github.com/castlemilk/micropod/pull/443), [PR #444](https://github.com/castlemilk/micropod/pull/444)), live production eBPF/PSI and per-disk VMM telemetry on Gamma (`Gamma-128GB` and `Gamma-64GB`, Apple Silicon, macOS 26.5.1, Linux `7.3.5-micropod-cc` 16 KiB pages) identified and resolved four remaining bottlenecks on multi-tenant shared HVF rigs:

1. **Synchronous Virtio-Blk flush stalls & 4-queue ceiling (`v0.24.2`, PR #443):** Per-disk VMM flush metrics introduced in `v0.24.1` proved **99.6–99.9%** of host flush latency lives on `disk.ext4` (`vda`), while `caches.ext4` (`vdb`) is **99.84% reads**. Under an 11-container live CI load on `v0.24.1`, `disk.ext4` accumulated `904,140` flushes / `559,670` host `fsync()` calls in 1 hour (`2,985,166` flushes / `1,875,617` syncs over 12 h, max `7.87 s`), driving `vda` read latency to `3.29 ms` vs `0.39 ms` on `vdb` (`8.4×` slower on the same SSD) because `vmm-blk-io-{q}` threads blocked synchronously on `flush_lock` and withheld IRQs for already-completed reads/writes. Offloading dirty `VIRTIO_BLK_T_FLUSH` requests to a dedicated async coalescing **`vmm-blk-flush`** worker thread and scaling `BLK_DEFAULT_QUEUES` from **`4` → `8`** improved controlled `O_DIRECT` random read IOPS under an 8-way `fsync` storm by **`+28.5%`** (`36,075` → **`46,344 IOPS`**), lowered `O_DIRECT` read p99 by **`-27.2%`** (`0.356` → **`0.259 ms`**), lowered guest `vda` `readAvgMs` **`-23.8%`** (`0.103` → **`0.078 ms`**) and `writeAvgMs` **`-39.5%`** (`0.344` → **`0.208 ms`**), and cut host `fsync()` syscalls **`-39.1%`** (`41,880` → **`25,510`** for `+4.8%` more flushes; coalescing `1.51×` → **`2.60×`**).
2. **Active-volume `/system/df` TTL caching & singleflight (`v0.24.1`, PR #436):** Cut `GET /system/df?type=volume` from `88.68 ms` (`v0.24.0`) to **`1.35 ms`** (`v0.24.1`, under 96% host CPU) and **`0.43 ms`** (`v0.24.2`, **`206×` faster** than `v0.24.0`).
3. **Active guest page-cache reclaim (`6 GiB` cap) + `GOGC=400` (`v0.24.1`, PR #436):** Lowered guest daemon GC cycles from `3,259` (`840 ms` pause in 34 m) to **`46`** (`8.36 ms` pause); active + idle guest reclaim returned **`33.92 GiB`** on `Gamma-128GB` (holding VMM host RSS at **`8.83 GiB`** vs `25.82 GiB` peak — `17.0 GiB` returned to macOS) and **`16.78 GiB`** on `Gamma-64GB` (holding VMM RSS at **`3.20 GiB`** vs `14.57 GiB` peak) with **`0` OOM kills**.
4. **Everyday Docker lifecycle (`v0.24.2`, `alpine:3.20`, `n=10`, 0 leaked):** Reached **`0.29 ms`** `ping`, **`0.32 ms`** `containers/json`, **`1.65 ms`** `images/json`, **`0.43 ms`** `system/df?type=volume`, **`1.66 ms`** `create`, **`37.77 ms`** (`min 22.25 ms`) `start`, **`1.92 ms`** `rm`, **`0.40 ms`** `exec create`, **`3.08 ms`** `exec start`, **`77.95 ms`** sequential full lifecycle, and **`292.99 ms`** wall time for **10× concurrent** lifecycles. [Raw JSON receipt](async-blk-flush-and-v0242-live.json)

## Test setup and load disclosure

- **Primary rig (`Gamma-128GB`):** Apple M5 Max (18 CPU cores, 128 GiB unified memory, macOS 26.5.1), 16 vCPU / 47 GiB shared HVF machine, Linux `7.3.5-micropod-cc` arm64 (16 KiB pages), `osDiskFlush=fsync`, cache disk `barrier`, Docker Engine API `1.47`.
- **Secondary rig (`Gamma-64GB`):** Apple Silicon (12 CPU cores, 64 GiB unified memory, macOS 26.5.1), 12 vCPU / 10 GiB shared HVF machine, `diskFlush=barrier` (both disks).
- **Commits compared:** `v0.24.0` (`6f683a8ed5c8`), `v0.24.1` (`59ebd5d92f2f`), `v0.24.2` (`9a716799d4a7`).

## Suite 1: Controlled A/B `disk.ext4` `O_DIRECT` random reads under 8-way `fsync` storm (`v0.24.1` vs `v0.24.2`)

5-second ext4 volume benchmark inside an ephemeral `--rm` `golang:1.27.4` container (`-v /data`, real ext4 on `disk.ext4` bypassing overlayfs `volatile`): **4 concurrent 4 KiB `O_DIRECT` random readers** on a 64 MiB file + **8 concurrent 4 KiB `Pwrite` + `Fsync` storm writers**, 0 other Cuttlefish CI jobs running on `Gamma-128GB` (`vda_mq=8 vdb_mq=8` on `v0.24.2` vs `4` on `v0.24.1`):

| Metric (`disk.ext4` / `vda`) | `v0.24.1` (4q sync flush) | `v0.24.2` Run 1 (8q async flush) | `v0.24.2` Run 2 (8q async flush) | Delta (`v0.24.1` → Run 2) |
| --- | ---: | ---: | ---: | ---: |
| **`O_DIRECT` random read IOPS** | 36,075 IOPS | 44,582 IOPS | **46,344 IOPS** | **+28.5%** |
| **`O_DIRECT` read avg** | 0.110 ms | 0.089 ms | **0.085 ms** | **−22.4%** |
| **`O_DIRECT` read p50** | 0.088 ms | 0.067 ms | **0.069 ms** | **−21.6%** |
| **`O_DIRECT` read p95** | 0.226 ms | 0.164 ms | **0.165 ms** | **−27.0%** |
| **`O_DIRECT` read p99** | 0.356 ms | 0.263 ms | **0.259 ms** | **−27.2%** |
| **Write+`fsync` p99** | 1.779 ms | 2.352 ms | **1.632 ms** | **−8.3%** |
| **Guest `vda` `readAvgMs` (eBPF)** | 0.103 ms | 0.082 ms | **0.078 ms** | **−23.8%** |
| **Guest `vda` `writeAvgMs` (eBPF)** | 0.344 ms | 0.296 ms | **0.208 ms** | **−39.5%** |
| **Guest `vda` `weightedWaitMs` (eBPF)** | 76,814 ms | 74,348 ms | **59,240 ms** | **−22.9%** |
| **Guest `VIRTIO_BLK_T_FLUSH` ops** | 63,366 | 66,046 | **66,425** | +4.8% |
| **Host `fsync()` syscalls (`flush_syncs`)** | 41,880 | 25,234 | **25,510** | **−39.1% fewer syscalls** |
| **Flush coalescing (`flush / sync`)** | 1.51× | 2.62× | **2.60×** | **+72.2% coalescing** |

## Suite 2: Everyday Docker API & lifecycle (`Gamma-128GB`, `alpine:3.20`, `n=10`, 0 leaked)

| Operation | `v0.24.0` (p50) | `v0.24.1` (p50, 96% host CPU) | **`v0.24.2` p50 (p95 / min)** | Delta vs `v0.24.0` |
| --- | ---: | ---: | ---: | ---: |
| `GET /_ping` | 0.62 ms | 0.94 ms | **0.29 ms** (0.35 / 0.22 ms) | **2.1× faster** |
| `GET /containers/json` | 0.56 ms | 1.04 ms | **0.32 ms** (0.47 / 0.25 ms) | **1.8× faster** |
| `GET /images/json` | 2.44 ms | 3.05 ms | **1.65 ms** (1.86 / 1.42 ms) | **1.5× faster** |
| **`GET /system/df?type=volume`** | 88.68 ms | 1.35 ms (p95 2.37) | **0.43 ms** (0.55 / 0.39 ms) | **206× faster** |
| `POST /containers/create` | 2.63 ms | 3.68 ms | **1.66 ms** (3.81 / 1.41 ms) | **1.6× faster** |
| `POST /containers/{id}/start` | 51.27 ms | 90.21 ms (min 51.69) | **37.77 ms** (43.45 / 22.25 ms) | **−26.3%** |
| `DELETE /containers/{id}` | 2.69 ms | 4.33 ms | **1.92 ms** (2.51 / 1.83 ms) | **−28.6%** |
| `POST /containers/{id}/exec` | 0.48 ms | 1.45 ms | **0.40 ms** (0.65 / 0.32 ms) | **−16.7%** |
| `POST /exec/{id}/start` | 4.29 ms | 7.13 ms | **3.08 ms** (4.25 / 2.79 ms) | **−28.2%** |
| Sequential full lifecycle (`create→start→wait→rm`) | — | — | **77.95 ms** (103.72 / 61.76 ms) | — |
| **10× concurrent lifecycles (wall)** | 393.27 ms | 434.22 ms | **292.99 ms** (29.3 ms/container) | **−25.5%** |

## Suite 3: Live production soak telemetry (`Gamma-128GB` & `Gamma-64GB`)

| Signal | `v0.24.1` (`Gamma-128GB`, 12 h prod) | `v0.24.2` (`Gamma-128GB`, live soak) | `v0.24.2` (`Gamma-64GB`, `barrier` flush) |
| --- | ---: | ---: | ---: |
| **OS disk flush coalescing (`flush / sync`)** | 1.59× (`2.99M / 1.88M`) | **2.09×** (`240,115 / 114,684`) | 1.30× (`25,347 / 19,534`) |
| **OS disk avg / max host sync duration** | 1,196 µs / 7.87 s | **388 µs / 1.09 s** | 2,103 µs / 2.23 s |
| **Cache disk read share (`caches.ext4`)** | 97.9% reads (`11.77M R / 250k W`) | **99.84% reads** (`385k R / 632 W`) | **99.68% reads** (`191k R / 605 W`) |
| **VMM host RSS / peak** | — | **8.83 / 25.82 GiB** (**17.0 GiB** returned) | **3.20 / 14.57 GiB** (**11.37 GiB** returned) |
| **Guest page-cache reclaim (active + idle)** | — | **33.92 GiB** (`13` active, `2` idle) | **16.78 GiB** (`3` active, `5` idle) |
| **Guest OOM kills / Docker API 5xx / Virtio-FS errors** | 0 / 0 / 0 | **0 / 0 / 0** (`22,230` reqs, `HEALTHY`) | **0 / 0 / 0** |
| **Payload rollback & return (`Gamma-64GB`)** | 4,672 ms / 1,950 ms (`0.24.1 ↔ 0.24.0`) | — | **793 ms / 585 ms** (`0.24.2 ↔ 0.24.1`) |

## Honest caveats

1. **APFS host dirty-checkpoint tail spikes:** In Suite 1 on `v0.24.2`, single-request max latencies hit `110.8–138.2 ms` on reads and `111.5–139.6 ms` on writes simultaneously (vs `21.8–23.1 ms` on the shorter `v0.24.1` window) during a host APFS dirty-data checkpoint on the shared SSD, while p50/p95/p99 and sustained IOPS improved 21–29% across both runs.
2. **Host load differences across Suite 2 captures:** `v0.24.1`'s everyday Docker lifecycle run executed under `96%` concurrent host CPU utilization on `Gamma-128GB`, while `v0.24.0` and `v0.24.2` ran under lighter concurrent load (`2` persistent containers on `v0.24.2`). Suite 1 (`v0.24.1` vs `v0.24.2` `O_DIRECT` + `fsync` storm) was captured back-to-back on the exact same idle `Gamma-128GB` host minutes apart.
3. **Production soak duration difference:** Suite 3 compares a 12-hour `v0.24.1` production window (`2.99M` OS flushes) against a ~37-minute `v0.24.2` soak (`240k` OS flushes); longer multi-day `v0.24.2` soak telemetry may see higher max single-sync outliers under concurrent host SSD saturation.
