# Mounted Linux Filesystem View for macOS

This document defines Micropod's **mounted reverse Linux filesystem view** for macOS — exposing selected guest Linux
machine roots and container/VM volumes directly to macOS Finder and shell tools with explicit frontend, authorization,
coherence, locking, and bounded-resource contracts.

> **Important distinction:** Existing host-to-guest `SharedView` / VirtioFS mounts, one-shot copy commands
> (`micropod cp`), and file-browser UI listings are **not** a mounted reverse Linux filesystem and must never be
> labelled as one. A reverse mount presents live POSIX VFS operations (`stat`, `read`, `write`, `readdir`, `rename`,
> `xattr`, advisory locks) backed by guest filesystem RPCs with explicit coherence and offline fail-fast semantics.

---

## 1. Supported macOS Frontends & Compatibility

Micropod rejects kernel extensions (`.kext`) and third-party macFUSE dependencies. It selects a two-tier userspace
frontend strategy:

| Tier | Frontend | Min macOS | Entitlements & Signing | Install & Trust | Notes |
| --- | --- | --- | --- | --- | --- |
| **Primary** | **Apple FSKit** (`FSUnaryFileSystem` / `FSFileSystem` extension) | macOS 15.4+ (targets macOS 26+) | `com.apple.developer.fskit.fsmodule` in embedded `.appex` inside `Micropod.app`; Developer ID Application + notarized app bundle | Bundled in `Micropod.app`; user enables once in System Settings -> General -> Login Items & Extensions -> File System Extensions | Native Finder & VFS integration, zero kexts, per-volume mount under `/Volumes/Micropod/<root>` or `~/Micropod/<root>`, first-class `readdirplus`, xattr, and disconnect reporting |
| **Fallback** | **Loopback NFSv3** (`127.0.0.1:<ephemeral>` userspace server + `mount_nfs`) | macOS 14.0+ | Standard hardened runtime (no FSKit entitlement required); works in standalone CLI and local development builds | Built into `micropod` / `micropod-sharedfs`; mounted with `vers=3,tcp,soft,intr,retrans=2,timeo=10` | Loopback-only (`127.0.0.1`), owner-UID authenticated, zero kexts, explicit soft-timeout fail-fast (`EIO`/`ENOTCONN`) on guest disconnect; xattrs stored via guest xattr RPC or AppleDouble (`._*`) sidecar |

### Rollout Gate on the Filesystem Matrix

Rollout of a mounted reverse Linux filesystem is gated by `ReverseFSMatrixGate` (`Sources/MicropodSharedFS/MountedLinuxFSView.swift`). A build is eligible to enable reverse mounts **only** when all five checks pass:

1. `sharedFSSemanticsQualified`: host-to-guest SharedFS semantics suite passes (Unicode, open-FD atomic swap, rename storm, xattr/mode preservation).
2. `reverseMetadataInvalidationVerified`: guest-side mutations invalidate host metadata/content caches with zero stale reads.
3. `traversal50kVerified`: 50,000-file traversal completes with exact entry count and bounded metadata cache memory.
4. `boundedResourcesVerified`: cache LRU eviction, in-flight operation queue cap, and disconnect purge leave zero leaked handles/locks.
5. `frontendTrustVerified`: selected frontend (`fskit` or `loopbackNFSv3`) meets OS version, entitlement, and signing requirements.

---

## 2. Per-Guest-Root Authorization & Path Confinement

Each exposed guest root is registered with an explicit `GuestRootExportPolicy`:

- **Root identity**: `(guestID, rootName, guestBasePath)` — e.g. `("ubuntu-dev", "workspace", "/home/dev")` or `("hvf", "pgdata", "/var/lib/micropod/volumes/pgdata")`.
- **Owner principal binding**: every request carries `ReverseFSPrincipal(uid, gid, pid, clientKind)`. Requests whose `uid` does not match `allowedOwnerUID` are rejected with `EACCES` (`permissionDenied`).
- **Read-only enforcement**: when `readOnly == true`, all mutating operations (`write`, `mkdir`, `unlink`, `rename`, `setXattr`, `removeXattr`, and exclusive advisory locks) fail immediately with `EROFS` (`readOnlyRoot`).
- **Safe path resolution**:
  - Paths are normalized strictly inside `guestBasePath`.
  - NUL bytes, `..` traversal past root, and symlinks whose resolved target escapes `guestBasePath` are refused with `EPERM` (`pathEscape`).
  - Cross-root renames are refused with `EXDEV` (`crossRootOperation`).

---

## 3. Operation Semantics

All operations run over a versioned guest filesystem RPC transport (multiplexed over the existing vsock/gRPC guest bridge) with batched calls to avoid per-file RTT stalls:

| Operation | Semantics |
| --- | --- |
| `stat` / `statBatch` | Returns inode, file kind, POSIX mode, UID/GID, byte size, `mtime`/`ctime` (nanoseconds), link count, and monotonic generation/ETag. Served from bounded LRU metadata cache when fresh and uninvalidated; `statBatch` fetches up to `maxBatchSize` paths in a single RPC. |
| `read` / `readBatch` | Ranged offset/length reads capped by `maxReadBytes` per call; `readBatch` pipelines small file reads for tooling and builds. |
| `write` | Supports `offset`, `createIfMissing`, `truncate`, and initial POSIX `mode`. Updates inode metadata atomically and invalidates parent directory listings. |
| `readdir` | Paginated `readdirplus` (`cursor`, `limit`) returning directory entries with inline attributes so bulk directory walks (such as 50k-file trees) avoid 50,000 separate `stat` round-trips. |
| `rename` | Supports POSIX atomic replacement (default) and `noReplace` (`RENAME_EXCL` / `RENAME_NOREPLACE`) for editor/Finder atomic save (`write .tmp -> rename -> target`). Invalidates both source and destination parent directory caches and updates cached inode paths. |
| `xattr` (`get`/`set`/`list`/`remove`) | Preserves macOS Finder and shell extended attributes (`com.apple.quarantine`, `com.apple.FinderInfo`, user xattrs). When `allowXattrs == false`, Finder metadata probes return `ENOATTR` cleanly without crashing saves. |
| Advisory locking (`flock` / `fcntl`) | Shared (`SH`) and exclusive (`EX`) byte-range/whole-file advisory locks per `(root, path)`. Conflicting non-blocking acquisitions return `EAGAIN` (`lockConflict`). Same-owner upgrade/downgrade succeeds cleanly. All locks for a disconnected session or closed handle are released automatically. |

---

## 4. Finder & Shell Workflows

1. **Finder browsing & metadata**:
   - Handles `.DS_Store`, AppleDouble (`._*`), `com.apple.FinderInfo`, and `com.apple.quarantine` attributes deterministically.
   - Supports Finder/Xcode/VS Code atomic save pattern: create temporary file -> write payload -> `setXattr` -> atomic `rename` over target -> `stat` verification.
2. **Shell & developer tools (`ls`, `find`, `rg`, `git status`)**:
   - Uses paginated `readdirplus` + `statBatch` to traverse large trees quickly while bounding metadata cache memory.
   - Concurrent host and guest edits converge deterministically via reverse metadata invalidation.

---

## 5. Reverse Metadata Invalidation & Bounded Resources

### Reverse Metadata Invalidation

When a process inside Linux modifies, creates, renames, or deletes a file inside an exported root, the guest agent
pushes a `ReverseInvalidationEvent` (`pathModified`, `pathRemoved`, `directoryChanged`, `rootGenerationBumped`) with a
monotonic guest sequence number.

Upon receipt, `MountedLinuxFSView.applyInvalidation(_:)` immediately:
- Evicts affected path and parent directory cache entries.
- Records invalidation latency (`InvalidationMetrics`: event count, min/p95/max latency, cache entries purged).
- Guarantees the next host `stat`, `read`, or `readdir` fetches fresh state from the guest with **zero stale reads**.

### Strict Resource Bounds & Offline Fail-Fast

`ReverseFSResourceBounds` enforces hard upper bounds so large trees or hung VMs cannot exhaust host memory or wedge Finder:

- `maxCachedInodes` (default `4096`): strict O(1)/LRU eviction; `cachedInodeCount <= maxCachedInodes` at all times.
- `maxCachedDirectories` (default `512`): strict LRU eviction for cached `readdir` pages.
- `maxQueuedOperations` (default `256`): concurrent operations above this cap fail fast with `EAGAIN` (`queueExhausted`) instead of growing queues unboundedly.
- `maxActiveLocks` (default `1024`): prevents unbounded lock table growth.
- **Disconnect / Offline behavior**: calling `markDisconnected(reason:)` immediately transitions the view to `.disconnected`, clears cached metadata, purges all active session locks, resets active queue depth, and causes every subsequent operation to fail fast with `ENOTCONN` (`disconnected`) — zero hangs, zero leaked handles. Calling `reconnect(generation:)` bumps the mount generation and resumes serving fresh guest state cleanly.

---

## 6. Manual macOS Validation Procedure

1. Verify automated suite & 50k-file traversal benchmark:
   ```bash
   swift test --filter MountedLinuxFSViewTests
   ```
2. Verify frontend selection & rollout gate diagnostics:
   - Confirm `MountedFSFrontendSpec.recommended(forMacOSMajor:minor:hasFSKitEntitlement:)` selects `.fskit` on macOS 15.4+/26+ with `com.apple.developer.fskit.fsmodule` and falls back to `.loopbackNFSv3` when unentitled.
   - Confirm `isCopyOrBrowserUI == false` and that `ReverseFSMatrixGate.isRolloutAllowed` requires all 5 matrix checks green.
3. For live Finder smoke testing once the FSKit `.appex` target is signed and enabled in System Settings:
   - Mount an exported Linux root read-write, open in Finder, create/edit/rename a file via TextEdit (`atomic save`), inspect `xattr -l`, mutate a file inside Linux, verify immediate visibility in Finder/shell, stop the guest VM, and verify Finder receives an immediate disconnect error (`ENOTCONN`) without hanging.
