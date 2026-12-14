# Workload-Preserving Self-Update Handoff

**Issue:** `#90`  
**Core Implementation:**
- `Sources/MicropodCore/RuntimeManagement/WorkloadPreservingUpdateHandoff.swift`
- `Tests/MicropodCoreTests/WorkloadPreservingUpdateHandoffTests.swift`
- Existing production continuity & verification foundation:
  - `Sources/MicropodCore/RuntimeManagement/UpdateContinuity.swift` (`UpdateContinuityStore`, `UpdateServiceWitness`, `UpdateContinuityReceipt`)
  - `Sources/MicropodApp/Support/UpdateRestartGuard.swift`
  - `docs/updater-admission.md` (`micropod update apply`, `micropod update verify [--automatic]`, `GetUpdateState`, component manifests)
  - `docs/rig-upgrade.md` (`micropod update apply --disruptive` for Cuttlefish rigs)

---

## 1. Component Replaceability Boundary

Not every component can be replaced beneath live workloads. `UpdateComponentKind` encodes the exact contract:

| Component | Replaceability | Behavior during in-flight workloads |
|---|---|---|
| `micropod-app`, `micropod-cli`, `micropod-mcp`, `connect-api`, `docker-shim`, `shared-fs-daemon` | `liveReplaceable` | Replaced via generation-fenced handoff while retained runtime owners keep containers, Cuttlefish leases, mounts, and log streams alive. |
| `apple-runtime`, `guest-kernel`, `hypervisor-vmm` | `drainRequired` | Explicitly blocked with actionable reason and drain/maintenance recovery guidance; never silently forced while jobs are active. |

---

## 2. Durable Handoff Journal & Single-Authoritative-Owner Fencing

`WorkloadPreservingUpdateHandoff` persists `handoff.json` via `RuntimeDurableFile.write` (atomic temporary file + `fsync` + directory `fsync` + rename):

1. **Prepare (`prepareHandoff`)**:
   - Rejects any `.drainRequired` component (`.incompatibleComponentBlocked`), bad EdDSA signature (`.invalidArtifactSignature`), protocol mismatch (`.unsupportedSchemaOrProtocol`), or duplicate concurrent update (`.duplicateUpdateOperation`).
   - Closes brand-new workload admission (`admissionOpen = false`), bumps monotonic `fencingGeneration`, and snapshots all in-flight workloads (container ID, volumes, networks, Cuttlefish lease & heartbeat sequence, log sequence/byte offsets) plus pending create/delete/exec intents.
2. **Transfer (`completeHandoff`)**:
   - Verifies expected generation, signed target build identity, and native backend readiness.
   - Advances `fencingGeneration` and transfers `activeOwnerID` to the new process before reopening admission.
   - Any mutation from the old owner or stale generation is rejected with `.staleGeneration` or `.staleOwnerFenced`, guaranteeing a single authoritative owner post-handoff.
3. **Continuous Workload Observation**:
   - In-flight workloads continue appending logs seamlessly across the replacement boundary, renewing Cuttlefish heartbeat leases, preserving volumes/networks, and reporting exact final exit codes (`0` and nonzero `7`).

---

## 3. Fault & Reconciliation Guarantees

- **Timeout expiry (`reconcileInterruptedHandoff`)**: Never blindly reopens admission when the begin window expires; transitions to `.recoveryRequired` and retains the admission fence.
- **Wrong-build readiness or unready backend**: Retains `.recoveryRequired` fence.
- **Lost acknowledgement**: If the observed live process is the verified signed `targetBuild` and the native backend is healthy, settles cleanly to `.verified` without replaying `apply`.
- **Crash recovery**: Reloading `WorkloadPreservingUpdateHandoff` from `handoff.json` restores the exact fencing generation, preserved workloads, and closed admission state.
- **Verified rollback (`verifyRollback`)**: Reopens admission only after proving the restored process matches `sourceBuild`, carries a valid signature, and passes backend readiness — leaving preserved workloads intact.

---

## 4. Physical Host Verification Path

On a real Mac host (such as Gamma), `micropod update verify [--automatic]` exercises the signed end-to-end hop with two live named-volume workloads spanning old→new Micropod replacement, asserting continuous Connect log streams, unchanged container/mount identities, volume markers, and authoritative exit codes `0` and `7`, alongside `docs/hvf-qualification/v0.23.0.json` for HVF payload activation and rollback.
