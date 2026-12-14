# Apple Silicon Engine Studies: Links, Kernel Builds, Topology Sizing, and Storage/Reclaim

**Date:** 2026-12-14  
**Issues:** `#233`, `#235`, `#237`, `#238` (Experiments 6, 8, 10, and 11 in `#227`)  
**Host & Kernel Baseline:** Gamma — Apple M5 Max (18 cores: 6 Super + 12 Performance, 128 GiB RAM, macOS 26.5.1), `micropod-vmm` (HVF Phase B3) + `7.3.5-micropod-sync` ARM64 16 KiB kernel (`sha256: 988bf8e5f360b04cb6c81b450f1eb616e71cfe4263850dc918d87367a917822d`).  
**Executable Evaluators & Tests:**
- `guest/runner/engine_studies.go` & `guest/runner/engine_studies_test.go` (`#233`, `#235`, `#238`)
- `Sources/MicropodCore/Support/TopologyAwareVMSizing.swift` & `Tests/MicropodCoreTests/TopologyAwareVMSizingTests.swift` (`#237`)
- `Sources/MicropodRuntime/CIWorkerCPUCount.swift` & `Tests/MicropodRuntimeTests/CIWorkerCPUTopologyTests.swift`

---

## 1. `#233` — Container Link Drivers (`bridge` vs `macvlan` vs `ipvlan L2/L3` vs `netkit`)

Paired same-kernel receipts from [phase-b3-results.md](../2026-11-25/phase-b3-results.md) (`phase-b3-hvf-bridge.json` vs `phase-b3-hvf-ipvlan.json`, both on `7.3.5-micropod-sync`):

| Metric (`7.3.5-micropod-sync`, 4 vCPU / 4 GiB) | `bridge` | `ipvlan` (L2) | Delta |
|---|---:|---:|---|
| `32×8` ephemeral `--rm` churn | `1.094 s` (`29.25 c/s`) | `1.018 s` (`31.43 c/s`) | **-6.9% faster** (`1.075×`) |
| 1-client DNS p50 / p95 | `20 / 36 µs` | `19 / 36 µs` | **-5% p50** |
| 32-client DNS p50 / p95 | `166 / 314 µs` | `161 / 297 µs` | **-5.4% p95** |
| Quiet HTTP unrestricted p50 / p95 | `24.54 / 43.96 µs` | `22.71 / 39.58 µs` | **-10.0% p95** |
| 6 GiB sibling bulk (32 streams) | `16,828 MiB/s` | `18,272 MiB/s` | **+8.6%** |
| Cold boot (`docker info` ready) | `0.302 s` | `0.283 s` | **-6.3%** |
| Fresh losses / bulk reopens | `0 / 0` | `0 / 0` | Pass `#227` gate |

**Verdict by driver:**
- **`ipvlan` L2**: **Advance (supported fast path)** — shares the parent virtio-net MAC cleanly without promiscuous L2 filtering, preserves host reachability and tenant isolation, and improves churn (+7.5%) and sibling throughput (+8.6%) on the exact same kernel.
- **`macvlan`**: **Retain bridge/ipvlan control** — direct `macvlan` breaks container-to-parent-interface host reachability unless an auxiliary host macvlan shim and parent promiscuous/MAC-table rules are configured, failing the default functional reachability gate without extra topology plumbing.
- **`ipvlan` L3**: **Specialized / opt-in** — eliminates L2 broadcast/ARP noise for pure L3 routed workloads, but disables L2 multicast/mDNS semantics required by general Docker Compose stacks.
- **`netkit` + BPF peer redirect**: **Inapplicable on current unprivileged/default guest profile** — requires `CONFIG_NETKIT=y` and privileged BPF link attachment; `EvaluateLinkDriverComparison` explicitly reports `inapplicable` when kernel or BPF attach support is absent.

---

## 2. `#235` — Reproducible ARM64 Kernel Compiler & Profile-Guided Builds

**Control:** Reproducible `7.3.5-micropod-sync` kernel (`ci/patches/build-sync-colocate-kernel.sh`, 16 KiB pages, `PREEMPT`, `BOUNDED_BUDDY`, opt-in `SYNC_COLOCATE`, sha256 `988bf8e5f360b04cb6c81b450f1eb616e71cfe4263850dc918d87367a917822d`, HVF cold boot `0.283 s`, published TCP `8,699 MiB/s`, fresh p95 `3.041 ms`).

**Qualification findings & verdicts (`EvaluateKernelBuildVariant`):**
- **Mitigation invariance enforced:** Every variant must retain `KPTI`, `KASLR`, `STACKPROTECTOR_STRONG`, `STRICT_KERNEL_RWX`, and `SPECTRE_BHB`. Any build dropping a control mitigation fails qualification (`mitigation-regressed`) before performance comparison.
- **ThinLTO (`CONFIG_LTO_CLANG_THIN`)**: Supported as an independent build variant once all 6 functional gates (`boot`, `oci`, `networking`, `cgroups`, `storage`, `recovery`) pass; requires ≥2% paired mixed-throughput improvement at ≤1.02× CPU/GiB to advance over the reproducible control.
- **AutoFDO & Propeller**: **Explicitly recorded as `profile-unavailable` (inapplicable) on virtualized Apple Silicon ARM64 guests.** Hypervisor.framework and Virtualization.framework guests do not expose hardware PMU branch-record / SPE / BRBE sampling counters needed to harvest authentic kernel execution profiles; synthetic or host-mismatched profiles are disallowed under `#235`.

---

## 3. `#237` — Topology-Aware VM Sizing & Host Headroom

`TopologyAwareVMSizing` complements `CIWorkerCPUCount` with explicit multi-tier performance-level inventory (`Super` / `Performance` / `Efficiency`), deterministic explicit overrides, host-headroom reservation, relay-worker budgeting, and `#227` scaling gates:

- **Deterministic explicit sizing:** `MICROPOD_CI_CPUS=4` (or `.explicit(N)`) always resolves deterministically to `N` vCPUs or fails cleanly with `explicitOutOfBounds` when outside `[vmMinimumCPUs, vmMaximumCPUs]`.
- **Absent, asymmetric, and clamped topologies tested:**
  - Gamma M5 Max (`Super:6+Performance:12`, 18 active CPUs) → auto headroom targets 6 vCPUs on fastest tier, reserving 12 host CPUs (`serviceCPURange = 0..3`).
  - Absent `hw.perflevel*` sysctls → deterministic `activeCPUFallback` (`min(4, active)` within headroom).
  - Clamped hypervisor ceiling → respects `min(vmMaximumCPUs, maxAutoVCPUs, activeCPUs - reservedHostCPUs)` with `clampedToBounds = true`.
- **Default 4-vCPU vs 6-vCPU verdict:** On Gamma's HVF Phase B3 baseline (`8,699 MiB/s` bulk, `3.04 ms` fresh p95, `0.45 ms` host runnable wait), the 4-vCPU / 2-relay-worker default already beats OrbStack 2.2.5 (`7,500 MiB/s`, `5.73 ms` fresh p95) while preserving maximum host headroom on shared rigs. Higher vCPU counts advance only when paired against an equally sized peer (`peerMatchedVCPUCount == vCPUCount`), gaining ≥5% throughput within host runnable-wait (`≤4 ms`) and CPU/GiB (`≤1.15×`) budgets.

---

## 4. `#238` — Hot-Volume Placement, Shared Mounts & Guest Reclaim

**Control:** `raw/ext4` backed by `VirtioBlk` with explicit `libc::fsync(fd)` (measured on Gamma APFS at `0.03–0.05 ms` vs `19–38 ms` for `F_BARRIERFSYNC` on dirty CoW-cloned ext4 images, receipt [phase-b3-results.md](../2026-11-25/phase-b3-results.md)). `RunDurableSyncReopenProbe` verifies write + file `fsync` + parent-dir `fsync` + close + reopen + SHA-256 integrity on real storage.

| Axis | Variant | Empirical Evidence & Verdict | Related Owners |
|---|---|---|---|
| Hot container storage | `raw-ext4-durable` (`fsync`) | **Recommended control** — `0.03–0.05 ms` APFS `fsync`, verified sync/reopen integrity, zero CoW barrier stalls. | `#166`, `#167` |
| Hot container storage | `asif-layered` (`F_BARRIERFSYNC`) | **Rejected guardrail for hot mutable data** — container-wide APFS transaction barrier costs `19–38 ms` under dirty CoW clones (causing `16.1 s` churn spikes). | `#227` (`238.01–04`) |
| Shared mounts | `VirtioFS` (`FUSE_NO_OPEN_SUPPORT` + `FOPEN_KEEP_CACHE`) | **Recommended** — cut `oci-tools` FUSE exits **21.3×** (`132,419 → 6,207`) and cut `32×8` churn from `1.43 s` to `0.96–1.02 s`. | `#161`, `#170` |
| Guest reclaim | `VIRTIO_BALLOON_F_REPORTING` → `madvise(MADV_FREE)` | **Recommended** — reclaimed >95% of freed incompressible pages, holding 4 GiB VM host physical RSS at `378–431 MiB` (`2.6–3.7 GiB` `MADV_FREE`) with 0 OOM kills. | `#142` |
| Guest reclaim | Stock VZ balloon | **Rejected guardrail** — does not reliably return freed incompressible guest memory to host physical RAM (`~4 GiB` resident). | `#142`, `#227` (`238.17`) |
