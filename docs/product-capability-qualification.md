# Product CLI & Native UI Capability Matrix Qualification

This document defines Micropod's reconciled CLI and native UI capability matrix, engine-switching isolation rules,
consistent error envelopes, bounded log streaming, hidden-view wakeup budgets, structured Kubernetes readiness, and
craft journey receipts (`Sources/MicropodCore/Support/ProductCapabilityQualification.swift`).

## 1. Engine Capability Matrix & Zero Stale Switch State

- `ProductCapabilityMatrix` declares every documented CLI command and UI surface per engine (`hvf`, `apple`,
  `dockerExternal`) as either `.supported` or `.disabled(reason:)` with a non-empty actionable explanation.
- `EngineScopedUIState.switchEngine(to:)` increments `generation` and purges all engine-scoped containers, images,
  active sessions, and Kubernetes readiness snapshots so switching engines can never display inherited stale state.

## 2. Unified Machine-Readable & User-Visible Error Envelopes

`ProductActionEnvelope` encodes consistent CLI JSON, MCP, and UI payloads for `.succeeded`, `.nonZeroExit`,
`.partialFailure`, `.cancelled` (exit 130), and `.staleSession` (exit 75), pairing stable machine error codes and
retryability flags with clear user messages.

## 3. Bounded High-Rate Log Streams & Hidden-View Wakeup Budgets

- `BoundedLogStreamBuffer` caps retained lines and bytes (verified under a 100,000-line high-rate burst at
  `<= 2000` lines and `<= 128 KiB`) while accurately tracking dropped lines/bytes and periodically compacting storage.
- `ViewWakeupBudgetTracker` enforces zero background timer wakeups when a window is `.hidden` (`maxWakeupsWhenHidden = 0`)
  and at most one coalesced wakeup when `.inactive`.

## 4. Structured Kubernetes Readiness & Lifecycle Receipts

- `StructuredK8sHealth` reports `apiServer`, `node`, `workloads`, and `clusterDNS` independently so degraded workloads
  surface `.degraded` instead of an opaque healthy/unhealthy boolean.
- `CraftJourneyReceipt` enforces that interactive lifecycle transitions are verified by state assertions and explicitly
  rejects screenshot-only acceptance (`screenshotOnlyEvidence == true`).
