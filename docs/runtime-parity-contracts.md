# Runtime Parity Contracts: Mounts, Namespaces, Privilege & Rootless (#206)

Micropod enforces strict OCI/runc runtime contracts in [guest/runner/runtime_contracts.go](../guest/runner/runtime_contracts.go) so no required mount, namespace, privilege, or rootless security control is ever silently downgraded.

---

## 1. Mount & Device Policy

- **Supported mount types**: `bind`, `rbind`, and `tmpfs` (with `size`, `mode`, `noexec`, `nosuid`, `nodev`). Unknown mount types or propagation modes fail closed (`ErrUnsupportedRuntimeControl`).
- **Mount propagation**: `rprivate`, `private`, `rslave`, and `slave` are supported across all engines. `rshared`/`shared` are refused on shared-engine and rootless domains rather than silently downgraded.
- **ID-mapped mounts**: enabled only when the guest kernel advertises `IDMappedMounts: true`; otherwise refused explicitly (`ErrUnsupportedRuntimeControl`).
- **Rootfs protections**: unprivileged workloads receive OCI `DefaultMaskedPaths()` and `DefaultReadonlyPaths()`; writable bind mounts over reserved host roots (`/`, `/etc`, `/proc`, `/sys`, `/dev`, `/boot`, `/usr`, `/var/lib/micropod`) or outside authorized workspace roots are refused.
- **Device boundary**: `--privileged` never implies arbitrary host device passthrough. Non-default devices require single-tenant execution AND explicit `AllowHostDevices: true`, and are always refused on shared or rootless engines.

---

## 2. Linux-Domain Namespaces & Cross-Job Isolation

- `private` isolates `pid`, `ipc`, `uts`, `mount`, `network`, `user`, `cgroup`, and `time` inside the container's Linux namespace set.
- `host` refers strictly to the **guest Linux VM domain** (never macOS host kernel namespaces) and is refused on shared or rootless engines unless single-tenant `AllowHostNamespace` is enabled.
- `none` network provides a loopback-only netns with zero external reachability.
- `container:<id>` is fenced to matching `(owner, domainID)`; `ValidateCrossJobIsolation` rejects any cross-job overlap across namespaces, writable host mount roots, or privileged host devices.

---

## 3. Privilege, Seccomp, LSM, Sysctls & OCI Hooks

- `no_new_privileges` is preserved and observed without silent downgrade.
- `seccomp` (`default` / `custom`) and optional LSM profiles (`AppArmor`, `SELinux`) check `HostKernelCapabilities` and fail closed (`ErrUnsupportedRuntimeControl`) if requested without kernel support.
- Safe namespaced sysctls (`net.*` in private netns; `kernel.shm*`, `kernel.msg*`, `kernel.sem`, `fs.mqueue.*` in private IPC ns) are allowed; host-wide sysctls (`vm.*`, `kernel.sysrq`, `kernel.core_pattern`) and `net.*` under `network=host` are refused (`ErrSysctlPolicyRefused`).
- OCI hooks (`prestart`, `createRuntime`, `createContainer`, `startContainer`, `poststart`, `poststop`) are strictly confined to normalized absolute paths under trusted `AllowedHookDirs` (`ErrHookAuthorityRefused`).

---

## 4. Rootless Qualification & CRIU Capability Matrix

- Rootless workloads require non-zero Linux `HostUID`/`HostGID`, subordinate `/etc/subuid` and `/etc/subgid` ranges of at least 65,536 IDs starting above UID/GID 0 (`ParseSubIDFile`), delegated cgroup v2 (`cpu`, `memory`, `pids`), a supported rootless network mode (`rootlesskit-builtin`, `pasta`, `slirp4netns`, `none`), and zero host device grants.
- `BuildRuntimeCapabilityMatrix` explicitly separates required OCI controls (surfacing missing ones as `ReleaseBlockers`) from optional kernel/LSM features and **CRIU process checkpoint/restore**, which remains strictly distinct from APFS/VM disk checkpoints (`#172`).
