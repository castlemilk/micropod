# Linux Published TCP Egress Controls: `TCP_NOTSENT_LOWAT` (#245) & `MSG_ZEROCOPY` (#246)

**Date**: 2026-12-14  
**Scope**: Guest Linux TCP bulk egress socket controls on Micropod's Apple Silicon published TCP path (`guest/runner/tcp_egress_controls.go`, `guest/runner/tcp_egress_controls_linux.go`).

---

## 1. `#245` — `TCP_NOTSENT_LOWAT` (128 KiB Per-Socket Control)

### Predeclared Tolerances & Verification
- **Candidate threshold**: `128 KiB` (`131,072` bytes) set per accepted bulk response socket via `ApplyBulkNotSentLowat` with both per-socket `getsockopt(IPPROTO_TCP, TCP_NOTSENT_LOWAT)` readback and `/proc/sys/net/ipv4/tcp_notsent_lowat` namespace default recorded.
- **Predeclared limits (`DefaultNotSentLowatTolerance`)**:
  - Healthy throughput loss `<= 3.0%`
  - Fresh-request p95 latency `<= 75.0 ms`
  - Verified builds/s goodput loss `<= 3.0%`
  - Required unsent-queue p95 reduction `>= 25.0%` with zero receiver SHA-256 mismatches or losses/reopens.
- **Decision & Integration**:
  - Prior 32-sender Linux measurements cut paused-sender p95 unsent bytes from `~2.8 MB` to `66 kB` with throughput CI overlapping zero.
  - On Micropod's HVF `vmm-net` Phase B3 zero-copy `O(1)` path (`8,699 MiB/s` bulk, `3.04 ms` fresh p95, `0` losses/reopens), per-socket `TCP_NOTSENT_LOWAT` (`ApplyBulkNotSentLowat`) is verified live on ARM64 Linux (`TestLinuxTCPNotSentLowatRealSocketReadbackAndIntegrity`) and retained as an opt-in per-socket bulk-response control when mixed slow-reader memory bounding is required, without altering fresh-request sockets or namespace defaults.

---

## 2. `#246` — Generated Response Copies & `MSG_ZEROCOPY` Prerequisite / Decision

### Prerequisite Bound & Completion Accounting
- Warmed-file `sendfile` remains the positive control (+17.17% median throughput, -52% guest CPU/GiB).
- For generated immutable response bodies, `TestLinuxMSGZeroCopyRealSocketCompletionsAndHashIntegrity` verifies `SO_ZEROCOPY` activation, `sendmsg(MSG_ZEROCOPY)`, non-blocking `MSG_ERRQUEUE` (`SO_EE_ORIGIN_ZEROCOPY`) completion range draining, `SO_EE_CODE_ZEROCOPY_COPIED` fallback accounting, zero premature buffer reuse (`ZeroCopyCompletionTracker`), and exact receiver SHA-256 integrity on real ARM64 Linux.
- **Decision (`EvaluateZeroCopyDecision` -> `keep-ordinary-send`)**: On virtualized loopback / virtio-net egress paths where kernel completion notifications frequently fall back to `SO_EE_CODE_ZEROCOPY_COPIED` (as observed in the prior 90,329-send control) and HVF `vmm-net` already performs zero-copy `writev()` from `GuestMemory` to Darwin sockets at `8.7–9.7 GiB/s`, the added completion-queue retention complexity and syscall overhead of `MSG_ZEROCOPY` is not justified for generated bodies. **Retain ordinary `sendmsg` for generated bodies and `sendfile` for warmed files**, archiving the verified completion-accounting harness.
