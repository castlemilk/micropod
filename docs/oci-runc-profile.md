# Linux `runc` / `containerd` Execution Profile

This document specifies Micropod's pinned Linux guest `runc` / `containerd` Runtime v2 execution profile
(`guest/runner/oci_runc_profile.go`).

## 1. Pinned Provenance & Isolation Domains

`LinuxExecutionProfileManifest` pins exact versions, SHA-256 digests, licenses, and SBOM references for the four core
guest runtime components (`linux-kernel`, `micropod-init`, `containerd`, `runc`) alongside the containerd Runtime v2
shim protocol (`io.containerd.runc.v2`).

- **Linux host boundary**: `HostNamespaceBoundary` is strictly `linux-guest-vm-only` (`InterpretsHostAsMacOS = false`).
  Linux host namespaces never refer to macOS.
- **Explicit trust domains**: `per-job`, `per-project`, `trusted-dev`, and `shared-engine`. In `per-job` mode,
  `OCITaskService` binds the VM to the first `tenantJobID` and refuses cross-job pooling.
- **No Kubernetes dependency**: Docker, containerd, and BuildKit executor workloads run directly against
  `OCITaskService` (`RequiresKubernetes = false`).

## 2. OCI Bundle Lifecycle & Rootful / Rootless Enforcement

- **`Create` never executes**: `OCITaskService.Create` parses `config.json`, validates `ociVersion`, `process.args`,
  absolute `process.cwd`, existing `rootfs`, and profile constraints, and records `OCITaskCreated` without launching
  the process. Any validation failure atomically deletes partial task directories.
- **Rootful & declared rootless profiles**:
  - `rootful`: full Linux containerd/runc namespace and cgroup profile.
  - `rootless`: requires a `user` namespace with non-empty UID/GID mappings and refuses `privileged: true` or raw host
    device passthrough.
- **Full task verbs**: `Start`, `Exec` (preserving UID/GID/cwd/args), `Kill` (exact `128+sig` exit status), `Wait`,
  `State`, and `Delete` (refusing live deletion without `force`).

## 3. Shim & Control-Plane Reconnection

Task descriptors (`oci-tasks.json`) persist `(namespace, id, configDigest, shimProtocolVersion, shimAddress, pid,
status, exitCode)`. When the control plane or guest runner restarts, `NewOCITaskService` verifies shim protocol
compatibility and re-attaches live tasks via `ReattachTask` with zero orphaned or duplicated processes.
