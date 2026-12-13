# ADR: BuildKit Worker & Executor Qualification (Retain Upstream Execution)

## 1. Context & Profiled Bottlenecks

Micropod runs an embedded BuildKit daemon (`buildkitd v0.21.1`) backed by `containerd v2.0.5` and `runc v1.2.6` inside
the HVF Linux guest VM. Before building a custom Rust or native BuildKit worker/executor replacement, we profiled
where build wall-clock time goes across cold, no-change, incremental, concurrent, and post-burst-idle builds:

- **Dominant costs**: source context upload/filtering across host-to-guest boundary, network dependency fetches
  (solved via Micropod's local `depproxy` & L0/L1 dependency caches), and `RUN` compiler work inside the guest.
- **Executor boundary cost**: `containerd` overlayfs snapshot preparation and `runc` container launch inside the warm
  HVF VM account for a small fraction of build latency, while supplying complete upstream OCI semantics (mounts,
  users, env/cwd, IO/signals/TTY, networking, cgroups, seccomp, exact exit codes, and cache GC leases).

## 2. Decision

**Retain upstream BuildKit (`containerd` worker + `runc` executor)** behind Micropod's thin admission, lease,
dependency-cache proxy, and compatibility-window boundary (`guest/runner/buildkit_worker_eval.go`).

Do **not** invent a custom worker/executor rewrite unless a future candidate passes the full qualification harness and
demonstrates a statistically significant paired speedup above the predeclared `10%` threshold across at least 3 of the
5 required scenarios (`cold`, `no-change`, `incremental`, `concurrent`, `post-burst-idle`) with zero regressions and
preserved isolation (`EvaluateWorkerPairedComparison`).

## 3. Qualification, Fault-Injection & Upgrade Guarantees

- **Single authoritative snapshot/lease store**: `WorkerSnapshotStore` enforces transactional snapshot mutation,
  content-addressed commit/diff, and cache import/export without a second unsynchronized reference database.
- **Fault-injection cleanup invariants**: injected `cancel`, `guest-crash`, `host-service-restart`, and `disk-full`
  faults leave zero dangling mutable refs, leases, processes, or network allocations and never publish incomplete
  snapshots as reusable results.
- **Compatibility window & fallback**: `WorkerCompatibilityWindow` pins `buildkit v0.20..v0.22` (current `v0.21.1`),
  rejects out-of-window versions cleanly, maintains `upstream-containerd-runc-worker` fallback, and refuses
  unadvertised capabilities rather than silently approximating them.
