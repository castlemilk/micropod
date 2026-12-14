# Host-Guest Filesystem Path Qualification

This document defines the unified host-guest mount fixture, explicit per-mode coherence/ownership/durability contracts,
and correctness-before-speed gating across all Micropod host-guest filesystem paths
(`Sources/MicropodSharedFS/FilesystemPathQualification.swift`).

## 1. Per-Mode Coherence, Ownership & Durability Matrix

Micropod treats each mount path as a distinct semantic contract rather than interchangeable caches:

| Path Mode | Read-Only | Coherence Model | Ownership | Durability | Guest Writes Visible on Host |
| --- | --- | --- | --- | --- | --- |
| `directBind` | No | Direct host VFS coherent | Host owner UID mapped | Direct APFS `fsync` | Yes (immediate) |
| `sandboxRO` | Yes | Direct read-only host view | Host owner read-only | Immutable from guest | No |
| `sandboxRW` | No | Direct host VFS coherent | Granted workspace owner | Direct APFS `fsync` | Yes (immediate) |
| `sharedFS` | No | APFS CoW clone + explicit sync | Per-view isolated clone synced back | Atomic rename on sync flush | Yes (on sync) |
| `apfsOverlay` | No | Ephemeral CoW overlay isolated from host | Guest ephemeral CoW | Discarded cleanly on teardown | No (strictly isolated) |

## 2. Unified Fixture Verification & Separated Profiling

`FilesystemPathQualifier.qualify(...)` runs the identical fixture across all five modes:
- **Granted root & confinement checks**: rejects ungranted `/tmp`, `/private/tmp`, `/Volumes`, missing sources, `..`
  traversal, and out-of-root symlinks while preserving in-root symlinks.
- **Correctness invariants**: verifies read-only enforcement, `chmod 0o751` mode preservation (including across
  `SharedViewSync`), zero stale reads, overlay host isolation, and clean teardown with post-burst space reclamation.
- **Separated latency buckets**: records `metadataStatNanos`, `smallFileWriteNanos`, `sequentialWriteNanos`,
  `sequentialReadNanos`, `durableFsyncNanos`, `noChangeScanNanos`, `oneFileChangeSyncNanos`, and
  `postBurstReclaimedBytes`.
- **Correctness-first policy gate**: `shouldRecommendPolicy` rejects any faster candidate that incurs a stale read or
  ignores `chmod`.
