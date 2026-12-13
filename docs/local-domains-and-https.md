# Local Domains, Scoped macOS Resolver, Proxy Sync & Opt-In Local HTTPS

Micropod separates three distinct local-networking responsibilities so none of them silently expand trust or overwrite host configuration:

1. **Lifecycle local domains & scoped macOS resolver (`micropod domain`)** — automatic DNS names strictly inside an owned suffix (`micropod.test` by default).
2. **Host proxy synchronization (`ProxyEnvironmentSync`)** — explicit HTTP/HTTPS proxy propagation with loop avoidance, credential redaction, and per-workload overrides.
3. **Opt-in local development HTTPS (`micropod https`)** — a dedicated P-256 development CA and SNI/HTTP/WebSocket reverse proxy, disabled by default until trust is explicitly established.

---

## 1. Owned Local Domains & Scoped macOS Resolver

### Namespace ownership and mDNS safety

- Default owned suffix: **`micropod.test`** (RFC 2606 reserved `.test` TLD).
- `.local` is **refused** because macOS reserves `.local` for Bonjour/mDNS. Public and reserved TLDs (`com`, `org`, `net`, `io`, `dev`, `app`, `localhost`) are also refused.
- Queries outside the owned suffix receive DNS `REFUSED` (`RCODE 5`), so Micropod never takes over user, public, or corporate VPN domains.

### Lifecycle tracking, bounded TTL & crash recovery

- `LocalDomainRegistry` (`Sources/MicropodRuntime/LocalDomainNetworking.swift`) tracks container, Compose service, Linux machine (`*.vm.micropod.test`), and Kubernetes ingress (`*.k8s.micropod.test`) records across create, rename, start, stop, delete, and daemon restart reconciliation.
- Stopped or removed workloads immediately return `NXDOMAIN` (`RCODE 3`); live records serve IPv4 `A` and optional IPv6 `AAAA` answers with a bounded TTL (`5s` default, capped at `30s`) so VPN connect/disconnect, search-domain changes, offline transitions, and macOS sleep/wake never retain stale records beyond the TTL window.
- **Host access stays separate**: having a DNS record grants zero access to Mac loopback ports or `host.micropod.internal` (which remains governed by `micropod machine host-ports` and `micropod machine host-reach`).
- **Evidence boundary**: a guest `/etc/hosts` entry (`LocalDomainResolutionProof.guestHostsOnly`) is never reported as proof of macOS wildcard host resolution (`scoped-macos-resolver`).

### Scoped `/etc/resolver/<suffix>` ownership

```bash
micropod domain status
micropod domain ls
micropod domain install-resolver      # writes ONLY /etc/resolver/micropod.test
micropod domain uninstall-resolver    # removes ONLY /etc/resolver/micropod.test
```

`ScopedMacOSResolverManager` writes only `/etc/resolver/<ownedSuffix>` with a Micropod ownership header and `search_order 200000`. It refuses to overwrite or delete any resolver file lacking Micropod's ownership header and never touches unrelated `/etc/resolver/*` files.

---

## 2. Host Proxy Synchronization & Limitations

`ProxyEnvironmentSync` computes `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY` for workloads from macOS proxy settings:

- **Automatic loop avoidance**: `NO_PROXY` always includes `localhost`, `127.0.0.1`, `::1`, `.<ownedSuffix>`, `<ownedSuffix>`, and `host.micropod.internal`. A proxy URL pointing inside Micropod's owned domain suffix is rejected (`invalidArgument: proxy loop detected`).
- **Per-workload overrides**: workloads may inherit host proxies (`.inheritHost`), disable proxying (`.disabled`), or supply an explicit `.custom(...)` proxy config.
- **Credential redaction**: diagnostic output (`redactedEnvironment` and warnings) runs through `DiagnosticRedactor.redactText`, stripping proxy userinfo credentials (`user:pass@`) before logging.
- **Unsupported PAC & SOCKS auto-translation**:
  - **PAC (`autoConfigURL`)** JavaScript files are **not** automatically evaluated for Linux workloads; `ProxyEnvironmentSync` emits an explicit warning instructing operators to set explicit `HTTP_PROXY`/`HTTPS_PROXY` or a per-workload override.
  - **SOCKS** proxies are **not** automatically translated into `HTTP_PROXY`/`HTTPS_PROXY`; workloads requiring SOCKS must configure `ALL_PROXY` explicitly.

---

## 3. Opt-In Local Development HTTPS

Local development HTTPS (`Sources/MicropodRuntime/LocalHTTPSService.swift`) is **disabled by default** until trust is explicitly established.

### Separation of authorities & private key protection

- **Strictly separate from `SandboxCA`**: the local development CA lives under `~/.micropod/local-https/ca` (`0700` dir, `0600` `ca-key.pem`) and is explicitly barred from sharing `~/.micropod/sandbox/ca` (the outbound sandbox secret-injection MITM CA) or registry/application credential stores.
- **No key leakage**: `ca-key.pem` is created atomically with `0600` permissions and is never written into guest images, diagnostic bundles, logs, `state.json`, or ordinary configuration.
- **Actionable Keychain/helper errors**: `LocalCAKeychainError` translates macOS `errSecInteractionNotAllowed` (locked Keychain), `errSecAuthFailed`, `errSecUserCanceled`, `errSecItemNotFound`, and helper identity failures into direct remediation guidance.

### Certificate scoping, routing, rotation & uninstall

```bash
micropod https status
micropod https init                          # creates CA; stays disabled until trusted
micropod https init --trust-established      # activates after trusting ca.pem in macOS Keychain
micropod https rotate                        # rotates CA generation while keeping routes intact
micropod https uninstall                     # removes ONLY Micropod-owned CA files
```

- **Strict owned-namespace scoping**: `LocalDevelopmentCA` refuses to mint certificates and `LocalHTTPSRouter` refuses to register routes for any hostname outside the owned suffix (`permissionDenied`).
- **Deterministic errors**: route collisions across distinct services fail with `alreadyExists`; multi-port services without an explicit target port fail with `invalidArgument` listing the ambiguous ports.
- **End-to-end TLS, HTTP/1.1, WebSocket & Kubernetes ingress**: `LocalHTTPSServer` selects per-hostname SAN certificates dynamically via TLS ClientHello SNI, rejects `Host:`/SNI mismatches (`421 Misdirected Request`), enforces SwiftNIO backpressure watermarks, and proxies HTTP/1.1, streaming responses, upgraded WebSocket tunnels (`101 Switching Protocols`), and `*.k8s.<ownedSuffix>` ingress routes.
- **Rotation, restart & uninstall**: rotating the CA or restarting the server preserves registered service routes and ownership; deleting a workload removes its route immediately; `uninstall` removes only Micropod's local HTTPS CA artifacts without touching unrelated trust or `SandboxCA`.
