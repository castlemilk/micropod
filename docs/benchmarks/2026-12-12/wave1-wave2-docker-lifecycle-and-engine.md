# Everyday Docker lifecycle, Wave 1 + Wave 2 HVF engine optimizations, and live CI telemetry (`v0.23.0` → `v0.23.3`)

Micropod's guest container engine (`guest/runner`, running inside `micropod-vmm` on Linux `7.3.5-micropod-cc` with 16 KiB pages) was profiled under live multi-tenant CI load on Gamma (Apple M5 Max, 18 CPU cores, 128 GiB unified memory, macOS 26.5.1 build 25F80) and optimized across two waves shipped in `v0.23.2` (`8848c4d44`) and `v0.23.3` (`92071dbcc`, including [PR #374](https://github.com/castlemilk/micropod/pull/374), [PR #376](https://github.com/castlemilk/micropod/pull/376), [PR #378](https://github.com/castlemilk/micropod/pull/378), and [PR #379](https://github.com/castlemilk/micropod/pull/379)).

On the live production HVF engine (`v0.23.3`, 16 vCPUs, 47 GiB guest RAM, host `load1 = 36.79`, 5–6 live containers, 39 images, 60+ volumes), everyday `alpine:3.20` Docker lifecycle medians reached **`1.93–2.18 ms`** for `create`, **`28.15–53.73 ms`** (`min 26.11 ms`) for `start`, **`0.40–0.49 ms`** for `exec create`, **`4.55–4.94 ms`** for `exec start`, **`0.53–0.59 ms`** for `logs`, **`2.29–2.48 ms`** for `rm`, **`131.35 ms`** (`min 77.06 ms`) for a full `create→start→exec→logs→stop→rm` roundtrip with clean SIGTERM handling, and **`635.5 ms`** wall clock (`63.6 ms/container`, 0 errors) for **10× concurrent** full lifecycles. Against `v0.23.2` on the same host and script, `v0.23.3` cut `GET /system/df?type=volume` **217×** (`174.12 ms` → **`0.80 ms`**), `GET /system/df?type=container` **13.3×** (`1,621.19 ms` → **`122.03 ms`**), full `GET /system/df` **13.4×** (`1,873.76 ms` → **`139.94 ms`**), `POST /networks/create` **8.2×** (`38.12 ms` → **`4.62 ms`**), `DELETE /volumes/{id}` **6.3×** (`20.42 ms` → **`3.25 ms`**), and `10×` concurrent `volume create+rm` / `container create+rm` **2.8×** (`53.0 ms` → **`19.2 ms`** and `83.7 ms` → **`30.2 ms`**), coalescing **58** ext4 journal commits during a single 23-second run. [Every raw sample, environment header, and telemetry delta](wave1-wave2-docker-lifecycle-and-engine.json)

## Test setup and load disclosure

- **Host**: Gamma, Apple M5 Max (18 CPU cores, 128 GiB unified memory, macOS 26.5.1 build 25F80).
- **Guest engine**: Live shared HVF machine (`16 vCPU`, `47 GiB` RAM, Linux `7.3.5-micropod-cc` arm64 16 KiB pages, `osDiskFlush=fsync`, Docker Engine API `1.47` over `~/.micropod/hvf/run/docker.sock`).
- **Commits compared**:
  - `v0.23.0` live CI telemetry baseline: 14.1 h production CI run (`917` containers created, `900` finished).
  - `v0.23.2` (`8848c4d44`): Wave 1 optimizations — 0.30 h live CI telemetry (`122` containers created, `114` finished) + direct API/lifecycle benchmark under live CI load (`load1 = 80.94`, 13 active CI containers, 39 images).
  - `v0.23.3` (`92071dbcc`): Wave 2 optimizations + `c.saveMu` off-lock record serialization + 7 lock-free `sync.Map`/`atomic.Pointer` hot paths + Go `1.27.5` — direct API/lifecycle benchmark on live rig (`load1 = 36.79`, 5 running / 6 total live containers, 39 images).
- **Historical comparison disclosure**: The September 2026 Docker Desktop and legacy Apple-runtime shim tables in [performance.md](../../performance.md) were captured on an earlier M-series Mac when Micropod wrapped Apple's per-container micro-VM CLI (`start = 529 ms`, `10× concurrent = 6.5–9.0 s`). Those reference rows are cited explicitly alongside the live December 12 HVF `v0.23.2` and `v0.23.3` measurements, not mixed as same-day A/B runs.

## Suite 1: Everyday Docker API latency (`n=30`, keep-alive Unix HTTP)

| Endpoint | Docker Desktop (Sep 2026 ref) | Micropod `v0.23.2` (load 80.9) | Micropod `v0.23.3` p50 (p95, load 36.8) | Delta (`v0.23.3` vs `v0.23.2` / Desktop) |
| --- | ---: | ---: | ---: | ---: |
| `GET /_ping` | 1.9 ms | 0.45 ms | **0.34 ms** (0.42 ms) | **−24%** · **5.6× vs Desktop** |
| `GET /version` | 5.4 ms | 0.43 ms | **0.27 ms** (0.38 ms) | **−37%** · **20× vs Desktop** |
| `GET /info` | 4.6 ms | 2.13 ms | **0.28 ms** (0.46 ms) | **7.6×** · **16.4× vs Desktop** |
| `GET /containers/json?all=1` | 35.2 ms | 0.91 ms | **0.40 ms** (0.58 ms) | **2.3×** · **88× vs Desktop** |
| `GET /images/json` (39 images) | 153.7 ms | 6.12 ms | **3.43 ms** (4.48 ms) | **1.8×** · **45× vs Desktop** |
| `GET /containers/{id}/json` | 1.8 ms | 1.27 ms | **0.45 ms** (0.65 ms) | **2.8×** · **4.0× vs Desktop** |
| `GET /volumes` (60+ volumes) | — | 1.14 ms | **0.48 ms** (0.85 ms) | **2.4× faster** |
| `GET /volumes?filters=name` | — | 1.34 ms | **0.42 ms** (0.61 ms) | **3.2× faster** |
| `GET /images/{missing}/json` (404) | — | 0.67 ms | **0.35 ms** (0.54 ms; cold 0.87 ms) | **1.9× faster** (negative cache) |

## Suite 2: `/system/df` breakdown & volume/network mutations

| Operation | Docker Desktop (Sep 2026 ref) | Micropod `v0.23.2` (load 80.9) | Micropod `v0.23.3` p50 (p95, load 36.8) | Speedup (`v0.23.3` vs `v0.23.2`) |
| --- | ---: | ---: | ---: | ---: |
| `GET /system/df` (warm, full, n=5) | 9,003.1 ms | 1,873.76 ms | **139.94 ms** (143.21 ms; cold 695.85 ms) | **13.4× faster** (**64× vs Desktop**) |
| `GET /system/df?type=image` | — | 18.88 ms | **15.72 ms** (18.42 ms) | **1.20× faster** |
| `GET /system/df?type=container` | — | 1,621.19 ms | **122.03 ms** (125.09 ms) | **13.3× faster** (parallel upperdir walk) |
| `GET /system/df?type=volume` | — | 174.12 ms | **0.80 ms** (1.33 ms; cold 0.97 ms) | **217× faster** (idle volume usage cache) |
| `GET /system/df?type=build-cache` | — | 170.01 ms | **125.72 ms** (134.40 ms) | **1.35× faster** |
| `POST /volumes/create` (n=10) | — | 12.89 ms | **4.57 ms** (7.71 ms) | **2.82× faster** |
| `DELETE /volumes/{name}` (n=10) | — | 20.42 ms | **3.25 ms** (5.36 ms) | **6.28× faster** |
| `POST /networks/create` (n=10) | — | 38.12 ms | **4.62 ms** (123.60 ms) | **8.25× faster** (`iptables-restore`) |
| `DELETE /networks/{id}` (n=10) | — | 49.67 ms | **28.93 ms** (35.00 ms) | **1.72× faster** (`iptables-restore`) |

## Suite 3: Everyday Docker container lifecycle (`alpine:3.20`)

| Phase (`n=10`, `alpine:3.20`) | Legacy Apple-VM Shim (Sep 2026) | Docker Desktop (Sep 2026) | Micropod HVF `v0.23.3` clean SIGTERM (`t=2`) | Micropod HVF `v0.23.3` (`sleep 60`, `t=0`) | Micropod HVF `v0.23.3` (`sleep 60`, `t=2`, n=3) |
| --- | ---: | ---: | ---: | ---: | ---: |
| `create` | 39.2 ms | 45.2 ms | **2.18 ms** (p95 4.47) | **2.02 ms** (p95 3.69) | **1.93 ms** |
| `start` | 529.0 ms | 69.6 ms | **53.59 ms** (min 26.11) | **53.73 ms** (min 26.71) | **28.15 ms** |
| `exec create` | 0.9 ms | 2.5 ms | **0.49 ms** | **0.49 ms** | **0.40 ms** |
| `exec start` | 73.1 ms | 19.6 ms | **4.57 ms** | **4.94 ms** | **4.55 ms** |
| `logs` | 28.3 ms | 4.6 ms | **0.59 ms** | **0.58 ms** | **0.53 ms** |
| `stop` | 72.2 ms (atomic) | 2,083 ms (`sleep t=2`) | **64.56 ms** (SIGTERM trap) | **64.47 ms** (`t=0`) | 2,228.8 ms (honors 2 s grace) |
| `rm` | 69.5 ms | 26.8 ms | **2.29 ms** (p95 2.84) | **2.29 ms** (p95 5.14) | **2.48 ms** |
| **FULL roundtrip** | 838 ms | 2,252 ms | **131.35 ms** (min 77.06) | **134.37 ms** (min 99.35) | 2,266.6 ms (2 s grace) |
| `run --rm alpine true` | — | — | — | **149.24 ms** (min 73.63) | — |

### 10× Concurrent benchmarks (`v0.23.2` vs `v0.23.3`)

| Workload (10 concurrent workers, 0 errors) | Legacy Shim (Sep 2026) | Docker Desktop (Sep 2026) | Micropod `v0.23.2` (load 80.9) | Micropod `v0.23.3` (load 36.8) |
| --- | ---: | ---: | ---: | ---: |
| 10× full lifecycle (`sleep 60`, `t=0`) | 6,500–9,000 ms | 2,620 ms | 1,653.6 ms (165.4 ms/op) | **635.5 ms** (**63.6 ms/op**, **4.1× vs Desktop**) |
| 10× `run --rm alpine true` | — | — | 1,306.0 ms (130.6 ms/op) | **572.2 ms** (**57.2 ms/op**) |
| 10× `volume create + rm` | — | — | 53.0 ms (5.3 ms/op) | **19.2 ms** (**1.9 ms/op**, **2.76× vs v0.23.2**) |
| 10× `container create + rm` | — | — | 83.7 ms (8.4 ms/op) | **30.2 ms** (**3.0 ms/op**, **2.77× vs v0.23.2**) |

During the 23-second `v0.23.3` run (`+66` containers created, `+54` runs finished, `+166` record writes, `+232` record commits), `deviceJournalSyncer` coalesced **`58`** concurrent ext4 journal commits (`journal_commits_coalesced: 0 → 58`) and the prepared pod pool served **`16`** starts directly (`prepared_pods_used: 4 → 20`).

## Suite 4: Live multi-tenant CI telemetry (`v0.23.0` → `v0.23.2` Wave 1)

Captured from `GET /micropod/metrics` on live production Cuttlefish CI runs on Gamma (`v0.23.0` over 14.1 h / 917 containers vs `v0.23.2` over 0.30 h / 122 containers):

| Live CI engine metric | `v0.23.0` (14.1 h, 917 ctrs) | `v0.23.2` (0.30 h, 122 ctrs) | Delta |
| --- | ---: | ---: | ---: |
| `GET /containers/json` avg / max | 13.21 ms / 998.91 ms (n=20,844) | **0.12 ms / 3.03 ms** (n=342) | **110× faster avg · 330× lower max** |
| `GET /info` avg / max | 1.13 ms / 23.56 ms (n=47,356) | **0.24 ms / 4.33 ms** (n=1,050) | **4.7× faster avg** |
| `POST /containers/create` avg / max | 25.88 ms / 1,133.64 ms (n=963) | **11.17 ms / 68.49 ms** (n=122) | **2.3× faster avg · 16.5× lower max** |
| `POST /volumes/create` avg / max | 36.86 ms / 1,554.37 ms (n=324) | **11.77 ms / 38.37 ms** (n=10) | **3.1× faster avg · 40× lower max** |
| `DELETE /volumes/{id}` avg / max | 162.73 ms / 7,261.38 ms (n=288) | **5.67 ms / 32.94 ms** (n=13) | **28.7× faster avg · 220× lower max** |
| Prepared pod reuse (`prepared_pods_used`) | 0 / 917 (0%) | **89 / 122 (73%)** | **Pre-warmed CRI sandboxes active** |
| Built-in `depproxy` cache savings | 0 reqs / 0 MB | **1,272 reqs · 325 npm hits · 335.3 MB saved** | **In first 18 min of CI traffic** |

## What changed in Wave 2 + lock-free `sync.Map` (`v0.23.3`)

1. **Per-device ext4 journal group commit & multi-directory sync dedupe** (`records_sync_linux.go`, `docker_engine_linux.go`, `docker_volumes_linux.go`, `docker_networks_linux.go`, `caches_dirty_linux.go`): coalesces concurrent directory fsyncs per ext4 `st.Dev` via generation barriers and skips redundant parent/sibling directory syncs already committed by the same journal transaction.
2. **Off-lock container record saves & `c.saveMu` retirement serialization** (`docker_engine_linux.go`, `docker_rootfs_linux.go`, `docker_rename_linux.go`, `docker_container_ops_linux.go`, `docker_archive_linux.go`, `docker_restart_linux.go`): deep-clones `dockerRecord` under `s.mu` and performs JSON marshaling + atomic rename + fsync off global `s.mu` under strict `lifecycle → c.saveMu → s.mu` lock order.
3. **Parallel `/system/df` container upperdir walk + idle volume usage cache** (`docker_system_df_linux.go`, `docker_volumes_linux.go`): replaces containerd's single-threaded sorted `overlayfs.Usage()` walk on active container writable layers with 8-worker unsorted parallel `upperdir` walks running concurrently with image sizing, caches immutable volume metadata and idle (`RefCount == 0`) volume disk usage with `modGen` + `(dev, ino, mtim)` validation, and pre-filters `GET /volumes` by name.
4. **Batched `iptables-restore -w 5 --noflush`** (`docker_links_linux.go`): programs per-network `*filter` + `*nat` rules in one `iptables-restore` invocation instead of ~8 sequential `iptables` spawns.
5. **Local-store reuse in `pullFamilyImage` + `durableBefore` `syncfs` skip** (`docker_image_scope_linux.go`, `image_durability_linux.go`) and **generation-versioned `GET /images/{id}/json` 404 negative cache** (`docker_http_linux.go`).
6. **Empty env-mode reader overlay skip + `seedRelay` built-in depproxy fallback** (`docker_config_linux.go`, `caches_seed_relay_linux.go`).
7. **7 hot-path mutexes replaced with lock-free `sync.Map` + `atomic.Pointer`** ([PR #379](https://github.com/castlemilk/micropod/pull/379)): `apiMetrics.routes` (zero mutex locks on healthy Docker API requests), `volCache` (`volCacheGeneration`), `imageMissCache`, `immutableLayerSizeCache`, `dockerImageConfigCache`, `dockerImageHealthCache` (`fastByID`), and `infoImages`.

## Honest caveats

1. **Host load difference between `v0.23.2` and `v0.23.3` captures**: Both runs executed on the live Cuttlefish CI rig Gamma (`load1 = 80.94` with 13 active containers on `v0.23.2` vs `load1 = 36.79` with 5–6 active containers on `v0.23.3`). Architectural wins (`df_volume` 217×, `df_container` 13.3×, `network_create` 8.2×, `journal_commits_coalesced: +58`) are driven directly by algorithmic changes, while raw container `start` latency (`28–54 ms` on `v0.23.3` vs `143 ms` on `v0.23.2`) benefits from both Wave 2/lock-free fixes and lower concurrent host load.
2. **POSIX SIGTERM grace parity on `sleep 60` (`stop?t=2`)**: Unlike the legacy September 2026 Apple-runtime shim (which stopped containers atomically in 72 ms without honoring SIGTERM), Micropod's HVF engine honors Docker's exact SIGTERM grace period. Stopping a `sleep 60` PID 1 that ignores SIGTERM with `?t=2` therefore takes **`2,228.8 ms`** (matching Docker Desktop's `2,083 ms`); stopping a container that traps SIGTERM (`sh -c "trap 'exit 0' TERM; sleep 60 & wait"`) or passing `?t=0` completes in **`64.5 ms`** (`131.35 ms` full roundtrip).
3. **Cold vs warm `/system/df`**: The very first `GET /system/df` after boot took `695.85 ms` cold while populating the idle volume usage cache across 60+ volumes; every subsequent warm `GET /system/df` completed in **`139.94 ms`** (`df?type=volume` **`0.80 ms`**).
4. **Occasional `POST /networks/create` p95 spike**: One of 10 network creates hit `123.60 ms` (`p50 = 4.62 ms`, `min = 3.53 ms`) under concurrent CI disk/xtables contention on the live rig.
