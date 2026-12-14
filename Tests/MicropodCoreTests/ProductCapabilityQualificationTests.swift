import Foundation
import XCTest

@testable import MicropodCore

final class ProductCapabilityQualificationTests: XCTestCase {
    func testCapabilityMatrixDisabledReasonsAndEngineSwitchStateIsolation() {
        for engine in ProductEngineKind.allCases {
            let caps = ProductCapabilityMatrix.capabilities(for: engine, privilegedAllowed: false)
            XCTAssertFalse(caps.isEmpty)
            XCTAssertTrue(ProductCapabilityMatrix.validateNoSilentDisabledReasons(caps))
        }

        // HVF without privileged mode visibly disables kind with an actionable reason.
        let hvfShared = ProductCapabilityMatrix.capabilities(for: .hvf, privilegedAllowed: false)
        let kindRow = hvfShared.first(where: { $0.actionID == "k8s.kind" })
        XCTAssertEqual(kindRow?.availability.isSupported, false)
        XCTAssertTrue(kindRow?.availability.disabledReason?.contains("Privileged") == true)

        // Switching engines purges all engine-scoped state so stale containers/k8s never bleed across.
        var uiState = EngineScopedUIState(
            activeEngine: .hvf,
            containerIDs: ["c-hvf-1", "c-hvf-2"],
            imageTags: ["app:hvf"],
            activeSessionIDs: ["sess-hvf-99"],
            kubernetesHealth: StructuredK8sHealth(
                apiServer: K8sComponentHealth(status: .healthy, detail: "ok"),
                node: K8sComponentHealth(status: .healthy, detail: "Ready"),
                workloads: K8sComponentHealth(status: .healthy, detail: "3/3"),
                clusterDNS: K8sComponentHealth(status: .healthy, detail: "CoreDNS 2/2"))
        )
        uiState.switchEngine(to: .apple)
        XCTAssertEqual(uiState.activeEngine, .apple)
        XCTAssertEqual(uiState.generation, 2)
        XCTAssertTrue(uiState.containerIDs.isEmpty)
        XCTAssertTrue(uiState.imageTags.isEmpty)
        XCTAssertTrue(uiState.activeSessionIDs.isEmpty)
        XCTAssertNil(uiState.kubernetesHealth)
    }

    func testConsistentErrorEnvelopesBoundedHighRateLogStreamAndWakeupBudgets() throws {
        // Machine-readable & user-visible envelopes for nonzero exit, partial failure, cancel, stale session.
        let nonZero = ProductActionEnvelope.nonZeroExit(code: 2, detail: "compile error")
        let partial = ProductActionEnvelope.partialFailure(
            succeeded: ["web"], failed: ["db": "image not found"])
        let cancelled = ProductActionEnvelope.cancelled(reason: "user pressed Cmd+.")
        let stale = ProductActionEnvelope.staleSession(sessionID: "sess-hvf-99")

        XCTAssertEqual(nonZero.exitCode, 2)
        XCTAssertEqual(nonZero.errorCode, "PROCESS_NONZERO_EXIT")
        XCTAssertEqual(partial.exitCode, 1)
        XCTAssertEqual(partial.failedItems["db"], "image not found")
        XCTAssertEqual(cancelled.exitCode, 130)
        XCTAssertTrue(cancelled.retryable)
        XCTAssertEqual(stale.exitCode, 75)
        XCTAssertTrue(stale.userMessage.contains("sess-hvf-99"))

        // Round-trip JSON encoding for machine consumers (CLI --json / MCP).
        let encoded = try JSONEncoder().encode(partial)
        let decoded = try JSONDecoder().decode(ProductActionEnvelope.self, from: encoded)
        XCTAssertEqual(decoded, partial)

        // High-rate 100,000-line log burst stays strictly bounded in lines & bytes.
        var logBuf = BoundedLogStreamBuffer(maxLines: 2000, maxBytes: 128 * 1024)
        for i in 0..<100_000 {
            logBuf.append("2026-12-14T11:00:00Z [worker] log line #\(i) payload=abcdef0123456789")
        }
        XCTAssertEqual(logBuf.totalIngestedLines, 100_000)
        XCTAssertLessThanOrEqual(logBuf.retainedLineCount, 2000)
        XCTAssertLessThanOrEqual(logBuf.retainedBytes, 128 * 1024)
        XCTAssertGreaterThan(logBuf.droppedLines, 97_000)
        XCTAssertTrue(logBuf.snapshotLines().last?.contains("#99999") == true)

        // Hidden/inactive wakeup budgets enforce zero background polling when hidden.
        var okWakeups = ViewWakeupBudgetTracker()
        okWakeups.recordWakeup(visibility: .visible)
        okWakeups.recordWakeup(visibility: .inactive)
        XCTAssertTrue(okWakeups.withinBudget)

        var leakyWakeups = ViewWakeupBudgetTracker()
        leakyWakeups.recordWakeup(visibility: .hidden)
        XCTAssertFalse(leakyWakeups.withinBudget)
    }

    func testStructuredKubernetesReadinessAndCraftJourneyReceipts() {
        // API server & node healthy, but workloads degraded -> overallStatus must be .degraded (not healthy!).
        let degraded = StructuredK8sHealth(
            apiServer: K8sComponentHealth(status: .healthy, detail: "https://127.0.0.1:6443 ok"),
            node: K8sComponentHealth(status: .healthy, detail: "micropod Ready"),
            workloads: K8sComponentHealth(status: .degraded, detail: "1/2 pods CrashLoopBackOff"),
            clusterDNS: K8sComponentHealth(status: .healthy, detail: "CoreDNS 2/2")
        )
        XCTAssertEqual(degraded.overallStatus, .degraded)

        // API server unhealthy -> overallStatus must be .unhealthy.
        let down = StructuredK8sHealth(
            apiServer: K8sComponentHealth(status: .unhealthy, detail: "connection refused"),
            node: K8sComponentHealth(status: .healthy, detail: "micropod Ready"),
            workloads: K8sComponentHealth(status: .healthy, detail: "2/2"),
            clusterDNS: K8sComponentHealth(status: .healthy, detail: "CoreDNS 2/2")
        )
        XCTAssertEqual(down.overallStatus, .unhealthy)

        // Craft journey acceptance refuses static screenshot-only evidence and requires live lifecycle receipts.
        let screenshotOnly = CraftJourneyReceipt(
            journeyID: "main-window-smoke",
            screenshotOnlyEvidence: true,
            steps: [
                CraftJourneyStepReceipt(
                    stepName: "capture-window", passed: true, verifiedAssertion: "png saved")
            ])
        XCTAssertFalse(screenshotOnly.accepted)

        let liveJourney = CraftJourneyReceipt(
            journeyID: "lifecycle-and-engine-switch",
            screenshotOnlyEvidence: false,
            steps: [
                CraftJourneyStepReceipt(
                    stepName: "capability-matrix", passed: true,
                    verifiedAssertion: "disabled actions expose reason"),
                CraftJourneyStepReceipt(
                    stepName: "burst-logs-100k", passed: true,
                    verifiedAssertion: "retained <= 2000 lines and <= 128 KiB"),
                CraftJourneyStepReceipt(
                    stepName: "engine-switch-reset", passed: true,
                    verifiedAssertion: "zero stale inherited containers or k8s state"),
                CraftJourneyStepReceipt(
                    stepName: "k8s-structured-health", passed: true,
                    verifiedAssertion: "API/node/workloads/DNS distinguished independently"),
            ])
        XCTAssertTrue(liveJourney.accepted)
    }
}
