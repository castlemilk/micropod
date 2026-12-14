import Foundation
import MicropodCore
import XCTest

final class WorkloadPreservingUpdateHandoffTests: XCTestCase {
    private func makeTempDir() throws -> URL {
        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("micropod-handoff-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        return dir
    }

    private let oldBuild = UpdateBuildIdentity(
        version: "0.23.2",
        sourceRevision: "rev-old-0232",
        executableSHA256: "aaaa1111"
    )
    private let newBuild = UpdateBuildIdentity(
        version: "0.23.3",
        sourceRevision: "rev-new-0233",
        executableSHA256: "bbbb2222"
    )

    func testLongRunningWorkloadsSpanSignedReplacementWithContinuousLogsAndExitCodes() throws {
        let dir = try makeTempDir()
        defer { try? FileManager.default.removeItem(at: dir) }

        let coord = try WorkloadPreservingUpdateHandoff(storeDirectory: dir)

        let jobZero = PreservedWorkloadState(
            workloadID: "ci-job-exit-0",
            containerID: "ctr-000",
            volumes: ["vol-cache-a"],
            networks: ["micropod-net"],
            lease: CuttlefishLeaseRecord(leaseID: "lease-0", heartbeatSequence: 4, ttlSeconds: 60),
            logSequence: 1,
            logByteOffset: 12,
            logChunks: ["step-1-old\n"]
        )
        let jobSeven = PreservedWorkloadState(
            workloadID: "ci-job-exit-7",
            containerID: "ctr-007",
            volumes: ["vol-cache-b"],
            networks: ["micropod-net"],
            lease: CuttlefishLeaseRecord(leaseID: "lease-7", heartbeatSequence: 2, ttlSeconds: 60),
            logSequence: 1,
            logByteOffset: 12,
            logChunks: ["step-1-old\n"]
        )
        let pending = PendingOperationIntent(
            idempotencyKey: "op-pending-create-1",
            workloadID: "ctr-queued",
            kind: .create
        )

        // 1. Prepare live-replaceable handoff while two jobs remain in flight.
        let staged = try coord.prepareHandoff(
            currentOwnerID: "owner-old-pid-100",
            sourceBuild: oldBuild,
            targetBuild: newBuild,
            components: [.micropodApp, .micropodCLI, .micropodMCP, .connectAPI],
            signatureVerified: true,
            workloads: [jobZero, jobSeven],
            pendingIntents: [pending]
        )
        XCTAssertEqual(staged.phase, .handoffInProgress)
        XCTAssertFalse(staged.admissionOpen)
        XCTAssertEqual(staged.fencingGeneration, 1)

        // New workload admission is briefly gated during handoff.
        XCTAssertThrowsError(try coord.checkNewWorkloadAdmission())

        // Duplicate apply request is fenced while handoff is in flight.
        XCTAssertThrowsError(
            try coord.prepareHandoff(
                currentOwnerID: "owner-dup",
                sourceBuild: oldBuild,
                targetBuild: newBuild,
                components: [.micropodApp],
                signatureVerified: true,
                workloads: [jobZero]
            )
        ) { error in
            guard case WorkloadHandoffError.duplicateUpdateOperation = error else {
                return XCTFail("Expected duplicateUpdateOperation, got \(error)")
            }
        }

        // Simulate app restart: reload durable handoff journal from disk in new process.
        let restarted = try WorkloadPreservingUpdateHandoff(storeDirectory: dir)
        let verified = try restarted.completeHandoff(
            newOwnerID: "owner-new-pid-200",
            installedBuild: newBuild,
            expectedGeneration: 1,
            signedBuildVerified: true,
            backendReady: true
        )
        XCTAssertEqual(verified.phase, .verified)
        XCTAssertTrue(verified.admissionOpen)
        XCTAssertEqual(verified.fencingGeneration, 2)
        XCTAssertEqual(verified.activeOwnerID, "owner-new-pid-200")
        XCTAssertEqual(verified.pendingIntents, [pending])

        // 2. Old process is permanently fenced from mutating workloads post-handoff!
        XCTAssertThrowsError(
            try restarted.mutateWorkload(
                ownerID: "owner-old-pid-100",
                generation: 1,
                workloadID: "ci-job-exit-0",
                appendLogLine: "stale-write\n"
            )
        ) { error in
            XCTAssertEqual(error as? WorkloadHandoffError, .staleGeneration(expected: 2, provided: 1))
        }
        XCTAssertThrowsError(
            try restarted.mutateWorkload(
                ownerID: "owner-old-pid-100",
                generation: 2,
                workloadID: "ci-job-exit-0",
                appendLogLine: "stale-owner\n"
            )
        ) { error in
            XCTAssertEqual(
                error as? WorkloadHandoffError,
                .staleOwnerFenced(activeOwner: "owner-new-pid-200", callerOwner: "owner-old-pid-100")
            )
        }

        // 3. New authoritative build streams logs, renews Cuttlefish leases, and captures 0 and 7 exits.
        let done0 = try restarted.mutateWorkload(
            ownerID: "owner-new-pid-200",
            generation: 2,
            workloadID: "ci-job-exit-0",
            appendLogLine: "step-2-new\n",
            renewLease: true,
            finalExitCode: 0
        )
        XCTAssertEqual(done0.logSequence, 2)
        XCTAssertEqual(done0.logChunks, ["step-1-old\n", "step-2-new\n"])
        XCTAssertEqual(done0.lease.heartbeatSequence, 5)
        XCTAssertEqual(done0.exitCode, 0)
        XCTAssertFalse(done0.isRunning)

        let done7 = try restarted.mutateWorkload(
            ownerID: "owner-new-pid-200",
            generation: 2,
            workloadID: "ci-job-exit-7",
            appendLogLine: "step-2-nonzero\n",
            renewLease: true,
            finalExitCode: 7
        )
        XCTAssertEqual(done7.exitCode, 7)
        XCTAssertEqual(done7.volumes, ["vol-cache-b"])
        XCTAssertEqual(done7.networks, ["micropod-net"])
    }

    func testDrainRequiredComponentsAndBadSignatureAreExplicitlyBlocked() throws {
        let dir = try makeTempDir()
        defer { try? FileManager.default.removeItem(at: dir) }

        let coord = try WorkloadPreservingUpdateHandoff(storeDirectory: dir)

        // Actionable status reports Apple runtime / kernel upgrades as explicitly blocked.
        let status = coord.status(
            installedBuild: oldBuild,
            availableTarget: newBuild,
            components: [.micropodApp, .appleRuntime]
        )
        guard case .blocked(let reason, _, let recovery) = status else {
            return XCTFail("Expected .blocked status for apple-runtime, got \(status)")
        }
        XCTAssertTrue(reason.contains("apple-runtime"))
        XCTAssertTrue(recovery.contains("Drain"))

        // Prepare refuses drain-required component rather than silently forcing.
        XCTAssertThrowsError(
            try coord.prepareHandoff(
                currentOwnerID: "owner-old",
                sourceBuild: oldBuild,
                targetBuild: newBuild,
                components: [.guestKernel],
                signatureVerified: true,
                workloads: []
            )
        ) { error in
            guard case WorkloadHandoffError.incompatibleComponentBlocked(let comp, _, _) = error else {
                return XCTFail("Expected incompatibleComponentBlocked, got \(error)")
            }
            XCTAssertEqual(comp, .guestKernel)
        }

        // Bad EdDSA signature is rejected cleanly before writing any fence.
        XCTAssertThrowsError(
            try coord.prepareHandoff(
                currentOwnerID: "owner-old",
                sourceBuild: oldBuild,
                targetBuild: newBuild,
                components: [.micropodApp],
                signatureVerified: false,
                workloads: []
            )
        ) { error in
            guard case WorkloadHandoffError.invalidArtifactSignature = error else {
                return XCTFail("Expected invalidArtifactSignature, got \(error)")
            }
        }
        XCTAssertNil(coord.currentJournal())
    }

    func testFaultRecoveryTimeoutRetainsFenceLostAckSettlesAndRollbackVerifies() throws {
        let dir = try makeTempDir()
        defer { try? FileManager.default.removeItem(at: dir) }

        let coord = try WorkloadPreservingUpdateHandoff(storeDirectory: dir)
        let runningJob = PreservedWorkloadState(
            workloadID: "job-fault-recovery",
            containerID: "ctr-fault",
            volumes: ["vol-x"],
            networks: ["net-x"],
            lease: CuttlefishLeaseRecord(leaseID: "lease-fault")
        )

        _ = try coord.prepareHandoff(
            currentOwnerID: "owner-old",
            sourceBuild: oldBuild,
            targetBuild: newBuild,
            components: [.micropodApp, .dockerShim],
            signatureVerified: true,
            workloads: [runningJob],
            nowMonotonicNanos: 1_000,
            beginWindowNanos: 500
        )

        // 1. Timeout expiry MUST NOT reopen admission! Fence stays closed in recoveryRequired.
        let timedOut = try coord.reconcileInterruptedHandoff(
            observedOwnerID: "owner-old",
            observedBuild: oldBuild,
            signedBuildVerified: true,
            backendReady: false,
            nowMonotonicNanos: 2_000
        )
        XCTAssertEqual(timedOut.phase, .recoveryRequired)
        XCTAssertFalse(timedOut.admissionOpen)
        XCTAssertThrowsError(try coord.checkNewWorkloadAdmission())

        // 2. Wrong-build readiness attempt retains recoveryRequired fence.
        let wrongBuild = UpdateBuildIdentity(
            version: "0.23.9-wrong",
            sourceRevision: "rev-wrong",
            executableSHA256: "cccc3333"
        )
        let wrongRes = try coord.completeHandoff(
            newOwnerID: "owner-wrong",
            installedBuild: wrongBuild,
            expectedGeneration: 1,
            signedBuildVerified: true,
            backendReady: true
        )
        XCTAssertEqual(wrongRes.phase, .recoveryRequired)
        XCTAssertFalse(wrongRes.admissionOpen)

        // 3. Failed rollback verification keeps fence closed; verified rollback restores safely.
        let failedRollback = try coord.verifyRollback(
            restoredOwnerID: "owner-old-2",
            restoredBuild: oldBuild,
            signedBuildVerified: true,
            backendReady: false
        )
        XCTAssertEqual(failedRollback.phase, .recoveryRequired)
        XCTAssertFalse(failedRollback.admissionOpen)

        let okRollback = try coord.verifyRollback(
            restoredOwnerID: "owner-old-2",
            restoredBuild: oldBuild,
            signedBuildVerified: true,
            backendReady: true
        )
        XCTAssertEqual(okRollback.phase, .rolledBack)
        XCTAssertTrue(okRollback.admissionOpen)
        XCTAssertEqual(okRollback.workloads.first?.workloadID, "job-fault-recovery")

        // 4. Lost acknowledgement settlement: fresh handoff settled cleanly when target is live.
        _ = try coord.prepareHandoff(
            currentOwnerID: "owner-old-2",
            sourceBuild: oldBuild,
            targetBuild: newBuild,
            components: [.micropodApp],
            signatureVerified: true,
            workloads: [runningJob],
            nowMonotonicNanos: 10_000,
            beginWindowNanos: 500
        )
        let settled = try coord.reconcileInterruptedHandoff(
            observedOwnerID: "owner-new-recovered",
            observedBuild: newBuild,
            signedBuildVerified: true,
            backendReady: true,
            nowMonotonicNanos: 11_000
        )
        XCTAssertEqual(settled.phase, .verified)
        XCTAssertTrue(settled.admissionOpen)
        XCTAssertEqual(settled.activeOwnerID, "owner-new-recovered")
    }
}
