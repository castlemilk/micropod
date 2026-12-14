# Build-to-Run OCI Content & Image-Store Interoperability

This document specifies Micropod's authoritative image-store ownership, multi-platform OCI index and attestation
preservation, atomic publication, lease-pinned GC, and resumable cross-store migration (`guest/runner/oci_image_store_interop.go`).

## 1. Authoritative Image-Store & Namespace Ownership

| Engine Profile | Namespace | Refcount / GC Owner | Cross-Namespace Sharing |
| --- | --- | --- | --- |
| Apple OCI (`apple-oci`) | `apple` | `apple-container-apiserver` | `deny-implicit-sharing` |
| HVF Shared Docker (`hvf-docker`) | `moby` | `micropod-hvf-containerd` | `deny-implicit-sharing` |
| Kubernetes (`k8s-containerd`) | `k8s.io` | `micropod-k8s-cri` | `deny-implicit-sharing` |
| `nerdctl` (`nerdctl`) | `default` | `micropod-nerdctl-profile` | `deny-implicit-sharing` |

Physical deduplication is strictly subordinate to namespace provenance and access control.

## 2. Multi-Platform Resolution, Attestations & OCI Archives

- `ResolveByDigestAndPlatform` resolves multi-platform OCI indexes (`linux/arm64`, `linux/amd64`) strictly by
  immutable digest (stale tags never substitute for a validated descriptor) and returns attached SBOM (`spdx+json`)
  and SLSA provenance (`in-toto+json`) attestations.
- `ExportOCIArchive` / `ImportOCIArchive` round-trip compliant OCI layout tarballs (`oci-layout`, `index.json`,
  `blobs/sha256/*`) with SHA-256 verification on every blob.

## 3. Atomic Publication, Lease-Pinned Concurrency & Resumable Migration

- **Atomic publication barrier**: `PublishManifestAtomically` verifies every config, layer, and attestation blob
  before committing; disk-full (`ENOSPC`), corruption, or interruption leaves zero partial tags or objects.
- **Lease-pinned GC**: `PinLease` protects live parents, snapshots, and in-flight outputs during concurrent imports,
  tag updates, deletions, and `PruneUnreferenced`.
- **Resumable migration & separated metrics**: `MigrateImageResumable` checkpoints transferred blob digests, verifies
  the full destination graph before tagging, never deletes the original store implicitly, and accounts for
  `LogicalBytes`, `PhysicalBytes`, `DuplicateBytes`, `UnpackCostNs`, `CloneCostNs`, and `ReclaimedBytes` separately.
