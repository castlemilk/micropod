# Security, Protocol, Credential & Shared-Mount Specification

This document records Micropod's guest protocol compatibility boundaries, isolated VM security profile, Keychain and registry credential ownership model, and shared-mount path/ownership semantics across execution engines.

---

## 1. Guest Protocol Compatibility & Lifecycle Matrix

| Protocol Surface | Transport | Wire Contract & Version Pin | Guardrails & Lifecycle Semantics |
| --- | --- | --- | --- |
| HVF exec/PTY daemon (`micropod vm`, HVF `micropod sandbox`) | `AF_VSOCK` port `2380` bridged by `micropod-vmm --vsock-expose` | 5-byte binary frame `[type:1][len:4 BE][payload]` (`HVFVsockExecClient`, `vmm/guest-init`) | Hard 4 MiB per-frame payload ceiling (`maxFramePayloadBytes`) fails closed with `protocolError`; `framePing` (`0x06`) → `framePong` (`0x16`) readiness probe retains backward compatibility with older initrds answering `expected EXEC_REQ`; pre-cancelled Swift tasks fail before dialing (`Task.checkCancellation()`); command timeouts send `frameSignal(SIGKILL)` and exit `124`. |
| HVF shared Docker/BuildKit engine (`guest/runner`) | Host Unix sockets (`run/docker.sock`, `run/buildkit.sock`) over vsock | Docker Engine API `1.41`–`1.47` + BuildKit gRPC `/session` / `Control.Solve` | Per-viewer delegated BuildKit session ownership (rejects dual session headers, cross-caller hijack, and closed sessions); versioned `runner/manifest.json` pinned to release commit and verified by `scripts/verify_release_payload.sh`. |
| Apple Containers XPC + `vminitd` (`apple`, VZ `sandbox`) | Mach XPC (`container-apiserver`) + vsock port `1024` HTTP/2 gRPC | `ContainerXPC` `1.3.1`–`1.5.0` (`APIServerProtocol.swift`); `apple/containerization` `0.42.0`; `vminit` pinned by index SHA-256 (`SandboxVM.pinnedVMInit`) | `GuestAgent` duplicates the dialed vsock fd so NIO and `FileHandle` each close their own descriptor once; `VsockBridge` propagates client FIN half-close (`SHUT_WR`) cleanly; `SandboxVMInitTests` enforces Package.swift ↔ `pinnedVMInit` lockstep; `CI/generated-sdk` catches Connect/Protobuf schema drift before merge. |

---

## 2. Isolated VM Security Profile

Micropod separates three distinct isolation tiers across its CLI, API, and UI:

| Tier | Command / Engine | Kernel Boundary | Default Network | Default Host Filesystem | Intended Use |
| --- | --- | --- | --- | --- | --- |
| **Independent-kernel ephemeral sandbox** | `micropod sandbox run` (`HVFSandboxVM` / VZ `SandboxVM`) | Dedicated Linux kernel + per-run APFS CoW rootfs discarded on exit | **Offline (`--no-net`, no NIC)** | **None** (zero implicit host shares) | Untrusted code, AI agent tool runs, isolated builds |
| **Independent-kernel persistent VM** | `micropod vm` (`HVFLinuxVMManager`) | Dedicated Linux kernel + per-VM APFS ext4 disk | User-mode `vmm-net` egress (disable with `--no-net`) | `$HOME` shared unless `--no-home`; explicit `-v` validated | Persistent Linux dev environments |
| **Shared-kernel container engine** | `micropod run` / `docker` (`hvf`) | Shared per-user Linux VM (`micropod-vmm`) + containerd/crun namespaces & cgroup v2 | Bridge / macvlan (`hostReach: refuse` by default) | Primary workspace (`$HOME`); extra shares default-deny | Daily Docker, Compose, BuildKit, multi-job CI rigs |

### Isolated Sandbox Guarantees (`micropod sandbox run`)

- **Default offline:** `SandboxVM.Options.network` defaults to `false` (`networkMode == nil`, `--no-net` on HVF).
- **Explicit host-only egress proxy:** Passing `--allow-host` or `--secret` switches VZ sandboxes to `.VMNET_HOST_MODE` (no direct NAT) and routes all outbound HTTPS through the host `SandboxEgress` proxy. `HVFSandboxVM.canRun` falls back to VZ whenever MITM egress, published ports, `guestTool`, or `rootlessDocker` are enabled so no security policy is silently bypassed.
- **Placeholder secret isolation:** Real secret values (`SandboxSecret` / `SecretSource`) never enter the guest VM environment, rootfs, or logs. The guest only receives an opaque `micropod_secret_<24-hex>` placeholder that the host egress proxy swaps exclusively on HTTPS requests to the secret's allowlisted hosts. Expired secrets fail closed without echoing the secret value.
- **Loopback-only TCP port forwarding:** `PortForward.parse` defaults to `127.0.0.1`, rejects UDP (`/udp`), and rejects IPv6 bind literals.
- **Safe mount modes:** `:overlay` mounts an ephemeral APFS CoW clone under the run directory so guest writes never modify the host directory; mounting `/` as an overlay or over guest `/` is refused.
- **Cleanup ownership:** Failed, timed-out, or cancelled runs terminate the VMM (`SIGTERM` → `SIGKILL` escalation), close forwarding channels, and delete the ephemeral `runDir` before returning.

---

## 3. Keychain & Registry Credential Ownership Matrix

| Consumer / Operation | Credential Owner & Storage | How Credentials Reach the Registry | Plaintext Persistence & Leakage Guardrails |
| --- | --- | --- | --- |
| `micropod-docker` (`docker login/pull/push/build`) | Current macOS user's login Keychain (`service = com.skunkworq.micropod.registry-login`) served by `MicropodAPI` (`RegistryCredentials.swift`) | `micropod-docker` fetches per-request credentials over `~/.micropod/registry.sock` (code-identity verified via `MicropodSignedPeer`), forwards `X-Registry-Auth` over vsock to the HVF guest, which sends credentials only to the target image's registry. | **Never** stored in `~/.docker/config.json` or inside the Linux VM disk; loopback TCP is rejected (`403 permission_denied`); `GET /v1/registry/credentials` returns server + username only (zero secrets); locked/unavailable Keychain returns HTTP `503` with non-interactive `LAContext` (never hangs headless rigs) and actionable unlock guidance. |
| Standard Docker CLI (`docker` + `buildx`) with `micropod` context | Host `~/.docker/config.json` (`credsStore` / `credHelpers`, e.g., `osxkeychain`, `gcloud`, `ecr-login`) | Host Docker CLI resolves credentials locally via host helpers and sends `X-Registry-Auth` per request to `~/.micropod/hvf/run/docker.sock`. | `HVFDockerWiring.credentialHelpers()` inspects helper names and PATH availability without reading or logging `auths` tokens; guest engine never persists `X-Registry-Auth` to disk. |
| Apple Containers CLI (`micropod registry login/logout/ls`) | Apple `container` CLI / macOS Keychain | `ContainerCommandFactory.registryLogin` invokes `container registry login --username <user> --password-stdin <server>` passing the password strictly on `stdinData`. | Passwords **never** appear in process `argv`, `ps`, or CLI error logs. |

---

## 4. Shared-Mount Path & Ownership Mapping Across Engines

| Engine | Primary Share & Path Preservation | Extra / Explicit Mounts | UID/GID & `chmod`/`chown` Semantics | Confinement & Mode-Migration Guardrails |
| --- | --- | --- | --- | --- |
| **HVF shared machine (`hvf`)** | Single workspace share (`--workspace`, default `$HOME`) mounted at the identical path inside the VM so `-v "$PWD:/work"` works without path translation. | Extra host directories attached via `micropod machine volume share add` (`defaultAccess: deny`) and granted per runner/project/scope (`docs/project-runner-volumes.md`). | Guest Virtio-FS translates operations against the macOS owner UID/GID running `micropod-vmm`. Files created by either host or guest remain owned by the macOS owner on APFS; `chmod` updates POSIX mode bits; cross-user `chown` to arbitrary Linux UIDs is unsupported on host Virtio-FS shares (persisted container data needing Linux `chown` belongs in guest ext4 named volumes). | Paths outside `$HOME` (`/tmp`, `/var/folders`, `/Volumes`) are refused unless granted via an extra share; `~/.micropod/hvf` is refused and masked inside the guest; extra shares mount `MS_NOSUID \| MS_NODEV`, enforce `openat2(RESOLVE_BENEATH \| RESOLVE_NO_MAGICLINKS)` to block `../` symlink escapes, and automatically downgrade untrusted containers to read-only (`untrustedReadOnly: true`). |
| **Persistent Linux VMs (`micropod vm`)** | Optional `$HOME` Virtio-FS share (`--no-home` disables), mounted at the same host path. | `-v host:/guest[:ro\|rw]` parsed by `HVFLinuxVMManager.parseMountSpec`. | Same macOS-owner Virtio-FS semantics as HVF; rootfs ext4 supports full Linux UID/GID and `chown`. | Rejects unknown mount modes (typos never fall back to `rw`), reserved Linux guest paths (`/`, `/proc`, `/sys`, `/dev`, `/etc`, `/var/lib/containerd`), and any path inside `~/.micropod/hvf`. |
| **Isolated Sandboxes (`micropod sandbox`)** | None by default. | `-v host:/guest[:ro\|rw\|overlay]` parsed by `HVFSandboxVM.parseMountSpec` / `SandboxVM.shareMount`. | `:ro` enforced read-only; `:overlay` writes into a disposable APFS CoW clone leaving host ownership and files untouched. | Refuses `/` as overlay source, refuses mounting over guest `/`, refuses missing sources and unknown modes. Switching between `:ro`, `:overlay`, and `:rw` requires an explicit flag change and never remaps host files to another macOS user. |
| **Apple Containers (`apple`)** | Explicit binds only (`NativeConfigBuilder.parseMounts`). | Virtio-FS binds and ext4 named volumes (`-v host:/guest[:ro]`). | Managed by Apple's `container` / Containerization framework; explicit `:ro` options preserved. | Normalizes relative/dot paths, rejects missing host bind sources and duplicate `tmpfs` destinations. |

---

## 5. Port-Forwarding Parity, Default Bind Scope & Lifecycle Matrix

| Surface / Engine | Default Host Bind | Explicit Bind Support | Protocol & Capability Gating | Lifecycle & Reconciliation |
| --- | --- | --- | --- | --- |
| **Isolated Sandboxes (`PortForward` / `SandboxForwarding`)** | `127.0.0.1` (loopback-only unless an explicit IPv4 host address is supplied) | Explicit IPv4 literals (`127.0.0.1`, `0.0.0.0`, interface IPv4) | **TCP-only IPv4**; `/udp` and IPv6 bind literals are explicitly rejected (`invalidArgument`) rather than silently ignored | Listeners open only for explicitly requested `-p` specs (no automatic exposure of unadvertised guest listeners); `SandboxForwarding.stop()` and `NativePortClients.close()` drain active relays, propagate TCP half-close (`SHUT_WR`), and release host sockets cleanly for immediate rebind on restart |
| **Apple / Docker Published Ports (`NativeConfigBuilder.publishedPorts`)** | `0.0.0.0` when `hostIP` is nil/empty (matching Docker `-p host:guest`) | Explicit `127.0.0.1` or specific host IPv4 retained verbatim | Explicit port specs reconciled on create/stop/delete; bind conflicts fail before container start | Stale port leases are revoked when the owning container stops or is deleted |
| **HVF Guest → Host Ports (`micropod machine host-ports`)** | **Default-deny** (`hostReach: refuse`, empty allowlist) | Explicit allowlisted host TCP ports only | Enforced by `micropod-vmm` host-access policy; never exposes arbitrary loopback services by default | Applied cleanly on machine restart; never widened implicitly |

---

## 6. Diagnostics, Counter Semantics & Redacted Support Bundles

- **Strictly read-only collection (`micropod doctor --bundle <dir>`)**: generates a local, user-reviewable bundle (`0700` dir, `0600` files) without starting/stopping/restarting any runtime, without touching Keychain, `~/.micropod/registry.sock`, `.env`, or `~/.docker/config.json`, and without auto-uploading.
- **Explicit unknown states**: installed, current, and desired component versions are reported separately (`ComponentProbe` / `DiagnosticComponentIdentity`); absent or stopped components stay `"unknown"` rather than reporting fabricated zeros.
- **Truthful resource counters**: CPU normalization, hypervisor `phys_footprint` vs RSS, non-additive APFS clone-shared extents (`StorageAccountingReport`), and network counter ownership are documented inside every bundle's `manifest.json`.
- **Reproducible redaction (`DiagnosticRedactor`)**: scrubs URL userinfo, `Authorization`/`X-Registry-Auth`/`Cookie` headers, sensitive CLI flags and env assignments, GitHub/API/AWS/JWT tokens, PEM private keys, and `/Users/<username>` paths while preserving container IDs, request/operation correlation IDs, timestamps, and exit codes. Only allowlisted regular log files (never symlinks) are tailed with bounded byte caps.

---

## 7. Versioned Machine SSH & Opt-In Agent Forwarding

- **Host-local transport**: `micropod vm ssh-config install` configures OpenSSH to reach `<machine>.micropod.local` via `ProxyCommand "<micropod>" vm ssh-proxy %n` over host Unix/vsock sockets — no unauthenticated LAN SSH listener is exposed.
- **Owned OpenSSH config & host-key pinning**: Micropod writes `~/.micropod/ssh/config` and `~/.micropod/ssh/known_hosts` (`0600`) with `StrictHostKeyChecking yes` and inserts a single idempotent `# BEGIN MICROPOD MANAGED SSH` ... `# END MICROPOD MANAGED SSH` `Include` block in `~/.ssh/config`. `micropod vm ssh-config uninstall` removes only Micropod's block and files while preserving user SSH config verbatim. Stale or mismatched host keys fail closed until explicitly rotated on recreate, and `micropod vm rm` purges deleted machine identities.
- **Opt-in agent forwarding (absent by default)**: `ForwardAgent no` is enforced by default. `micropod vm ssh-agent grant <name> [--ttl <sec>]` enables a scoped per-session `0600` Unix socket proxy (`ScopedSSHAgentProxy`) without ever copying host private keys into the guest; `micropod vm ssh-agent revoke <name>`, session disconnect, or VM stop closes live agent connections and unlinks the scoped socket immediately.
- **Profile risk boundary**: isolated Linux VMs (`isolated-vm`) scope agent forwarding to a single dedicated guest kernel; shared-kernel engines (`shared-kernel`) share one Linux kernel across workloads and keep agent forwarding restricted to explicit trusted sessions. Interactive shell (`micropod vm shell`), exec (`micropod vm exec` with cwd/env/TTY/exit status), and OpenSSH ProxyCommand sessions (SFTP / remote editors) are tracked separately.
