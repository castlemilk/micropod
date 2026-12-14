# CI Go Cache Priming Break-Even & Cache Locality / Immutable Restore Studies

**Date:** 2026-12-14  
**Issues:** `#251`, `#252`  
**Anchor Receipt:** [docs/benchmarks/2026-11-20/go-cache-fanout.md](../2026-11-20/go-cache-fanout.md) (`Gamma`, 4 vCPU / 4 GiB Linux worker, `Go 1.26.11`, 33 measured batches / 713 verified source jobs)  
**Executable Harness & Tests:**
- `guest/runner/ci_cache_scheduling_eval.go`
- `guest/runner/ci_cache_scheduling_eval_test.go`

---

## 1. `#251` — Go Cache Priming Break-Even at Fixed Admission Cap (`cap = 4`) & Private Clones

Holding consumer admission strictly fixed at **`cap = 4`** in both arms (`direct-cold` vs single-producer `micropod ci warm-go` + private per-job clones), anchored to Gamma's measured timings (`5.207 s` prime, `18.99 s` cold 20-job makespan at `cap = 4` vs `9.48 s` primed; `67.74` vs `25.95` CPU-s):

| Batch Size (`N`, `cap = 4`) | Direct Cold (First / Last Verified) | Prime Once + Private Clones (First / Last Verified) | First-Job Delta | Batch Makespan Delta | Winner |
|---:|---:|---:|---:|---:|---|
| **1 (Single PR)** | `3.84 s` / `3.84 s` | `6.14 s` / `6.14 s` | **`+2.30 s` penalty** | `+2.30 s` | **Direct cold** |
| **2** | `3.84 s` / `3.84 s` | `6.14 s` / `6.14 s` | `+2.30 s` | `+2.30 s` | **Direct cold** |
| **4** | `3.84 s` / `3.84 s` | `6.14 s` / `6.14 s` | `+2.30 s` | `+2.30 s` | **Direct cold** |
| **6 (Break-even)** | `3.84 s` / `7.66 s` | `6.14 s` / `7.02 s` | `+2.30 s` | **`-0.64 s` (-8.4%)** | **Prime once** |
| **8** | `3.84 s` / `7.66 s` | `6.14 s` / `7.02 s` | `+2.30 s` | **`-0.64 s` (-8.4%)** | **Prime once** |
| **20 (Burst)** | `3.84 s` / `19.13 s` | `6.14 s` / `9.66 s` | `+2.30 s` | **`-9.47 s` (-49.5%)** | **Prime once (`2.0×`)** |

### Policy & Control Conclusions (`#251`)
- **Single Pull Request (`N = 1–4` at `cap = 4`):** **Run directly without priming.** Priming adds a `+2.30 s` first-job latency penalty (`5.207 s` producer compile+vet before the single job runs).
- **Burst of Related Revisions (`N ≥ 6` at `cap = 4`):** **Elect one producer (`micropod ci warm-go`), then fan out private clones.** Cuts 20-job wall time in half (`18.99 s → 9.48 s`), cuts whole-batch CPU consumption `2.6×` (`67.74 → 25.95 CPU-s`), and reduces contention on unrelated concurrent jobs.
- **Warm Repeat Control:** Zero priming overhead (`0.00 s` penalty); jobs consume the existing warm generation immediately.
- **Private Clone Isolation & Fault Guarantees (verified in `TestIssue251GoPrimeBreakEvenSweepAndControls`):**
  - A sibling job cloned *before* producer publication stays pinned to generation `0` and never observes partial or subsequent parent writes.
  - A failing test still runs `-count=1` and reports truthful test failure (producer never caches test results).
  - An interrupted producer releases its lock without publishing a partial generation; consumers verify via cold fallback with zero failures.

---

## 2. `#252` — Cache Locality vs Immutable Delta Restore vs Cold Rebuild

### 2.1 Offline Dispatch Replay (`first-available` vs `rank-free-compatible`)
`ReplayDispatchPolicies` replays chronological traces across separate train and holdout windows while enforcing:
- Strict compatibility boundaries: `(Project, TrustScope, LinuxArch, Toolchain, LockfileDigest)`.
- Priority, queue age, and FIFO tie-breaks preserved.
- Dispatch-time causality: observations with `ObservedAtSec > EnqueuedAtSec` or missing/uncertain status are marked `CacheStateUnknown` (conservatively treated as cold).
- **Result:** Ranking **only currently free, compatible workers** improves holdout median verified completion (`3.80 s → 0.90 s` when a free warm worker exists) with **zero starvation** of competing projects (`OtherProjectP95Sec` unchanged or improved) and zero extra queue delay.

### 2.2 Two-Worker Warm-Queue Crossover Rule
For any job with expected warm execution $t_{\text{warm}}$, cold execution $t_{\text{cold}}$, and verified immutable delta restore cost $t_{\text{restore}}$:

$$\text{wait}_{\text{crossover}} = \max\!\Big(0,\; \min(t_{\text{cold}},\; t_{\text{restore}} + t_{\text{warm}}) - t_{\text{warm}}\Big)$$

- **If `wait_warm < wait_crossover`:** Wait for the warm worker (`wait-warm`).
- **Else if `t_restore + t_warm < t_cold`:** Dispatch immediately to the free worker with digest-verified immutable delta restore (`restore-and-run`).
- **Else:** Start a cold rebuild immediately (`start-cold`).

With Gamma's measured Go leaf-edit timings ($t_{\text{warm}} = 0.90\text{ s}$, $t_{\text{cold}} = 3.80\text{ s}$, $t_{\text{restore}} = 1.20\text{ s}$), the exact crossover is **`wait_warm = 1.20 s`**: waiting behind a warm worker wins only when its queue drains in under `1.20 s`.

### 2.3 Digest-Verified Immutable Delta Restore Boundary
`MaterializeImmutableDeltaRestore` verifies every transferred object against its expected SHA-256 digest before atomic local publication, transfers only missing objects, accounts per-phase latencies (`lookup`, `queue`, `transfer`, `verify`, `decompress`, `unpack`, `exec`), falls back cleanly to origin rebuild with honest `WastedRestoreBytes` accounting on missing or corrupted objects, and **strictly refuses** to transfer installed mutable directories or live writer scopes (which stay local, aligning with `#209`, `#214`, `#238`).
