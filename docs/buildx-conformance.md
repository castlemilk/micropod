# Buildx Transport, Builder Selection, Bake & Compose Conformance

This document records Micropod's Buildx/Compose protocol contract, declared client compatibility window, capability
discovery rules, and conformance verification suite (`guest/runner/buildx_conformance.go`).

## 1. Declared Client & Protocol Version Window

| Component | Supported Window | Notes |
| --- | --- | --- |
| Docker CLI | `24.0.0` – `28.x` | Uses default `micropod` context without `DOCKER_BUILDKIT=0` |
| Buildx | `>= 0.12.0` | Supports both default Docker-context driver (`micropod`) and explicit `remote` driver (`unix://~/.micropod/hvf/run/buildkit.sock`) |
| Docker Compose | `>= 2.24.0` | Multi-service parallel builds share immutable context uploads |
| Embedded BuildKit | `v0.21.1` (pinned) | Served via `/grpc` (`h2c` upgrade) and `/session` hijack |
| Dockerfile Frontend | `docker/dockerfile:1.14` | Structured gateway/Solve protocol — never human progress text parsing |

## 2. Reversible Builder Selection

`BuilderSelectionRegistry` manages both explicit remote-driver registration (`micropod-remote`) and default Docker
context wiring (`micropod`). Every switch pushes the prior active builder onto a selection history stack so removing
or uninstalling Micropod's builder restores the owner's previous builder/context cleanly.

## 3. `/grpc` (`h2c`) and `/session` Transport Invariants

- Both routes require valid `Connection: Upgrade` and `Upgrade: h2c` headers (`400 Bad Request` otherwise); `/session`
  additionally requires a non-empty `X-Docker-Expose-Session-Uuid`.
- Concurrent upgraded streams are strictly capped (`429 Too Many Requests` above cap) with duplicate session IDs
  refused (`409 Conflict`).
- Bidirectional streaming enforces bounded chunk writes and per-write backpressure timeouts so a slow or stalled
  client cannot exhaust memory or wedge sibling builds; every disconnect releases session slots immediately.

## 4. Truthful Capability Discovery

`BuildxCapabilityProfile` advertises exact supported exporters (`docker`, `oci`, `image`, `local`, `tar`), platforms
(`linux/arm64`, `linux/amd64`), cache backends (`inline`, `registry`, `local`, `gha`), and entitlements (none on shared
engines unless explicitly granted). Requests for unsupported exporters, platforms, caches, or entitlements fail
visibly rather than fabricating worker labels or silently dropping options.

## 5. Parallel Bake & Multi-Service Compose Coordination

- Resolves Bake target `inherits` graphs with cycle detection and CLI/env overrides.
- Executes target groups in parallel while reusing shared immutable contexts (`SharedContextReuses`) and tracking
  independent structured per-target output digests.
- Propagates fail-fast cancellation cleanly across sibling targets so zero active builds remain on exit.
- `ValidateConformanceReport` links every promised workflow row to its structured protocol verification test and
  backend identity.
