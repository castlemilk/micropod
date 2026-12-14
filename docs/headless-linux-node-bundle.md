# Headless Linux Node Runner Packaging (`amd64` & `arm64`)

This document specifies Micropod's versioned headless Linux node runner bundle for external Kubernetes control planes
(such as Paprika) across both `linux/arm64` and `linux/amd64` hosts.

## 1. Multi-Arch Packaging Entrypoint

```bash
bash ci/build-headless-node-bundle.sh --arch arm64 --out .build/headless-node-arm64
bash ci/build-headless-node-bundle.sh --arch amd64 --out .build/headless-node-amd64
```

Each bundle emits:
- `bin/micropod-node-runner` (`GOOS=linux GOARCH=<arch> CGO_ENABLED=0`, `-trimpath`, commit-stamped)
- `systemd/micropod-node-runner.service`
- `node-bundle-manifest.json` pinning exact SHA-256 digests and versions for runner, `containerd`,
  `containerd-shim-runc-v2`, `crun`, and CNI plugins plus supported Pod features.

## 2. Machine-Readable Readiness & Fault Discrimination

`HeadlessLinuxNodeService` (`guest/runner/node_bundle_qual.go`) exposes `HeadlessNodeHealthReport` reporting native
architecture, image platform, engine/API versions, boot ID, verified bundle digest, stats availability, and
`bootToReadyMs`:

| Condition | Reported Phase | Admits Pods | Stats Available |
| --- | --- | --- | --- |
| All components verified, containerd & sampler healthy | `ready` | Yes | Yes |
| Containerd startup delayed | `starting` | No | No |
| Required component (`crun`, `containerd`, etc.) missing or arch/digest mismatch | `incompatible` | No | No |
| Optional stats sampler disabled | `degraded-telemetry` | Yes | No (explicit error) |

## 3. Idempotent Re-Install & Restart Reattach

Re-installing the bundle and restarting the service while an owned digest-pinned workload runs reloads persisted task
state (`headless-node-tasks.json`), reattaches by stable `(podUID, containerName)` identity, preserves the existing
PID with `LaunchCount == 1` (zero duplicates/orphans), and records both `bootToReadyMs` and `assignToReadyMs`.
