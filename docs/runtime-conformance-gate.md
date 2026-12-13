# Differential `runc` & Docker Workload Conformance Gate

This document describes Micropod's generated differential conformance matrix and replacement gate
(`guest/runner/runtime_conformance_gate.go`).

## 1. Required Conformance Domains & Named Regressions

`RunDifferentialConformanceMatrix` evaluates every required domain against a pinned reference runner (`runc`/Docker)
and records a linked `ConformanceReceipt` containing `InputConfigDigest`, `EffectiveConfigDigest`, normalized stdout,
exit status, event counts, and teardown cleanup state:

1. `bundle-lifecycle`: OCI `create` does not run the workload; `start`/`wait`/`delete` preserve state.
2. `exec-user-identity`: `exec --user uid:gid` and supplemental groups match reference.
3. `stdin-attach-halfclose`: stdin EOF half-close flushes remaining stdout cleanly without hanging.
4. `signals-kill-exit`: `SIGTERM`/`SIGKILL` propagation produces exact `128+sig` exit status (`143`/`137`).
5. `fractional-cpu-cgroups`: `NanoCPUs` maps to exact cgroup v2 `cpu.max` quota/period (never rounded silently).
6. `tmpfs-ulimits-mounts`: `tmpfs` mount options and `nofile`/`nproc` ulimits enforced verbatim.
7. `entrypoint-env-reset`: empty entrypoint clears image `ENTRYPOINT` and env override precedence matches.
8. `crash-transport-unknown-exits`: control-plane crash, transport loss, cancellation, early exit, ID reuse, and cleanup
   interruption preserve `outcome_unknown` and assert `MutationRetries == 0` (no blind mutation retries).
9. `rootful-rootless-parity`: both rootful and userns-mapped rootless bundles satisfy declared contracts.
10. `workloads-build-compose-devcontainer-testcontainers`: Docker build, Compose, devcontainer, and Testcontainers suites.

## 2. Hard Replacement Gate & Matched Environment Disclosures

- `ConformanceEnvironmentPair.ValidateDisclosures()` fails before scoring if reference and candidate differ in image
  digest, kernel version, CPU count, memory, or stop-grace period without explicit written disclosure.
- Any `fail`, `blocked`, or `unsupported` receipt on a required domain — or any required domain lacking a passing
  receipt — forces `ReplacementGatePassed = false` with explicit `ReplacementGateBlockers`.
