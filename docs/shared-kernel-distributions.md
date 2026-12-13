# ADR: Optional Shared-Kernel Linux Distribution Engine & Resource Controls (#154, #158)

## Status

Accepted — `isolated-vm` ([HVFLinuxVMManager.swift](../Sources/MicropodRuntime/HVF/HVFLinuxVMManager.swift)) remains preserved as a first-class execution mode; `shared-kernel` ([guest/runner/distro_supervisor.go](../guest/runner/distro_supervisor.go)) is an explicitly opted-in high-density execution profile.

---

## 1. Context & Failure Radius

Running many concurrent Linux distributions (Ubuntu, Debian, Arch, Alpine) as individual HVF microVMs provides strong hardware-virtualized isolation, at the cost of one guest kernel and memory footprint per VM. An optional shared-kernel distribution engine trades kernel-level isolation for higher density and faster startup (~35 ms vs ~110 ms cold microVM boot), while **explicitly documenting the narrower isolation boundary**:

| Dimension | `isolated-vm` (preserved default) | `shared-kernel` (explicit opt-in) |
| --- | --- | --- |
| Trust boundary | Dedicated Hypervisor.framework VM per distro | Linux namespaces (`pid`, `mnt`, `ipc`, `uts`, `net`, `cgroup`) + delegated cgroup v2 inside shared guest kernel |
| Kernel failure radius | Isolated to one VM | Shared across peer distros in the same shared-kernel VM |
| Typical 6-distro physical memory | ~960 MiB (6 × ~160 MiB) | ~240 MiB (96 MiB base + 6 × ~24 MiB) |
| Typical startup latency | ~110 ms HVF cold boot | ~35 ms namespace + cgroup + init spawn |

---

## 2. Supervisor Separation & Privilege Boundary

- **Dedicated cgroup hierarchy**: The trusted supervisor runs in `/sys/fs/cgroup/micropod-supervisor.slice` with protected memory and CPU weight; distribution workloads are confined under `/sys/fs/cgroup/micropod-distros.slice/distro-<name>`. Distro names colliding with `supervisor` are refused (`ErrSupervisorProtection`).
- **Stripped host-control capabilities**: Every shared-kernel distro drops `CAP_SYS_BOOT`, `CAP_SYS_MODULE`, `CAP_SYS_RAWIO`, and `CAP_SYS_TIME` so no distro can reboot the global VM, load kernel modules, mutate host time, or access raw host devices.
- **Leak-free lifecycle & supervisor restart recovery**: State is persisted atomically (`distro-supervisor-state.json`). `RecoverAfterSupervisorRestart` reattaches surviving running distros, reapplies configured cgroup v2 limits, and marks exited distros stopped cleanly. `Delete` verifies zero remaining PIDs, mounts, network namespaces, and cgroups before releasing ownership.

---

## 3. Per-Engine Resource Controls & Accounting Scope (#158)

| Control | Cgroup v2 File | `shared-kernel` | `isolated-vm` | Behavior when unsupported |
| --- | --- | --- | --- | --- |
| `CPUMillicores` | `cpu.max` (`<quota_us> 100000`) | Supported | Supported (vCPU count) | Explicit `ErrUnsupportedResourceControl` |
| `MemoryHighBytes` | `memory.high` | Supported (`>= 8 MiB`, `<= memory.max`) | Unsupported | Explicit `ErrUnsupportedResourceControl` |
| `MemoryMaxBytes` | `memory.max` | Supported (`>= 16 MiB`) | Supported (VM RAM) | Explicit `ErrUnsupportedResourceControl` |
| `PIDsMax` | `pids.max` | Supported (`>= 16`) | Guest-managed | Explicit `ErrUnsupportedResourceControl` |
| `IOMaxReadBPS` / `WriteBPS` | `io.max` | Optional (kernel capability gated) | Unsupported | Explicit `ErrUnsupportedResourceControl` |

- Measurements distinguish **guest accounting scope** (`cgroup-v2-leaf`: CPU throttles, `memory.current`, `memory.high` events, OOM kills, `pids.current`/rejections) from **host accounting scope** (`shared-vm-rss` / `isolated-vm-rss`).
- Configured limits persist across `UpdateLimits` and supervisor restarts, and a noisy distro exhausting CPU, memory, or PIDs is contained within its own cgroup leaf without stalling the supervisor or unrelated distributions.

---

## 4. Curated Distribution Profiles & Compatibility Matrix (#155, #156)

`CuratedDistroCatalog()` ([guest/runner/distro_profiles.go](../guest/runner/distro_profiles.go)) pins rootfs provenance URLs, SHA-256 digests per architecture (`arm64`, `amd64`), license metadata, package managers, and init targets before import (`DistroImporter.VerifyAndImport` with atomic recovery from interrupted import or first boot):

| Profile | Init System / Target | Package Manager | Shared-Kernel | Isolated-VM | Notes / Update Contract |
| --- | --- | --- | --- | --- | --- |
| `ubuntu-24.04` | `systemd` / `multi-user.target` | `apt` | Supported | Supported | Full systemd PID 1 + logind user manager (`linger=false` default) |
| `debian-12` | `systemd` / `multi-user.target` | `apt` | Supported | Supported | DFSG-compliant Bookworm rootfs + systemd PID 1 |
| `arch-rolling` | `systemd` / `multi-user.target` | `pacman` | Supported | Supported | Rolling release: full `pacman -Syu` + pre-upgrade snapshot required; partial upgrades refused |
| `alpine-3.21` | `openrc` / `default` | `apk` | Supported | Supported | OpenRC `openrc-init`, musl/BusyBox lightweight profile |
| `fedora-41` | `systemd` / `multi-user.target` | `dnf5` | Isolated-VM only | Supported | Enforcing SELinux policies require `isolated-vm`; shared-kernel enforcing SELinux is deferred |
| `void-runit` | `runit` / `runit-stage-2` | `xbps` | Deferred | Deferred | Explicitly deferred (no standard cgroup v2 `logind` user-manager contract) |

`ValidateCompleteSystemDistro` requires `InitPID == 1`, matching `InitSystem` and `InitTarget`, verified package manager, non-root user + home directory, and working DNS — rejecting bare `/bin/sh` OCI shells (`ErrIncompleteSystemDistro`).

---

## 5. System & User Services, Linger Policy & Guest Reboot Containment (#159)

- **System & user services (`DistroServiceController`)**: supports multi-user startup, service logs, `SIGHUP`/`SIGTERM` signaling, and clean shutdown on `systemd` and `OpenRC`.
- **User-manager & linger defaults**: matches `systemd-logind` (`DefaultLinger: false`). User services stop cleanly on logout unless linger is explicitly enabled (`linger=true`), in which case persistent user services survive logout.
- **Contained guest reboots & recovery**: `HandleGuestRebootRequest` restarts only the requesting distribution inside `SharedKernelDistroSupervisor` (`BootCount++`), never rebooting or controlling the global supervisor or sibling distributions. Failed units record structured `ServiceFailureDiagnosis` logs and recovery hints for CLI/API remediation.
