import MicropodCore
import XCTest

final class TopologyAwareVMSizingTests: XCTestCase {
    func testAsymmetricM5MaxTopologyAndDeterministicExplicitSizing() throws {
        // Gamma host: 18 cores (6 Super + 12 Performance)
        let m5Max = TopologyAwareVMSizing.HostTopologyInventory(
            activeCPUs: 18,
            vmMinimumCPUs: 1,
            vmMaximumCPUs: 16,
            levels: [
                .init(index: 0, name: "Super", physicalCPUs: 6, cpusPerL2: 6),
                .init(index: 1, name: "Performance", physicalCPUs: 12, cpusPerL2: 6),
            ]
        )

        XCTAssertTrue(m5Max.isAsymmetric)
        XCTAssertEqual(m5Max.totalInventoryCPUs, 18)

        let autoPlan = try TopologyAwareVMSizing.plan(policy: .autoHeadroom(), topology: m5Max)
        XCTAssertEqual(autoPlan.vCPUCount, 6)
        XCTAssertEqual(autoPlan.source, .fastestTierHeadroom)
        XCTAssertEqual(autoPlan.reservedHostCPUs, 12)
        XCTAssertEqual(autoPlan.serviceCPURange, [0, 1, 2, 3])
        XCTAssertFalse(autoPlan.clampedToBounds)
        XCTAssertEqual(autoPlan.topologySummary, "Super:6+Performance:12")

        // Explicit 4-vCPU request must stay deterministic regardless of host tier count.
        let explicit4 = try TopologyAwareVMSizing.plan(policy: .explicit(4), topology: m5Max)
        XCTAssertEqual(explicit4.vCPUCount, 4)
        XCTAssertEqual(explicit4.source, .explicit)
        XCTAssertEqual(explicit4.relayWorkerCount, 2)
        XCTAssertEqual(explicit4.serviceCPURange, [0, 1, 2, 3])
    }

    func testAbsentAndClampedTopologiesRespectBoundsAndHeadroom() throws {
        // Absent perflevel sysctls fallback safely to min(4, active) within headroom.
        let absent = TopologyAwareVMSizing.HostTopologyInventory(
            activeCPUs: 8,
            vmMinimumCPUs: 1,
            vmMaximumCPUs: 8,
            levels: []
        )
        let absentPlan = try TopologyAwareVMSizing.plan(policy: .autoHeadroom(reservedHostCPUs: 2), topology: absent)
        XCTAssertEqual(absentPlan.vCPUCount, 4)
        XCTAssertEqual(absentPlan.source, .activeCPUFallback)
        XCTAssertEqual(absentPlan.reservedHostCPUs, 4)
        XCTAssertEqual(absentPlan.topologySummary, "absent-perflevels(active=8)")

        // Clamped topology: fastest tier reports 12 cores, but VZ max is 6 and reserve is 2.
        let clampedHost = TopologyAwareVMSizing.HostTopologyInventory(
            activeCPUs: 10,
            vmMinimumCPUs: 2,
            vmMaximumCPUs: 6,
            levels: [
                .init(index: 0, name: "Performance", physicalCPUs: 12)
            ]
        )
        let clampedPlan = try TopologyAwareVMSizing.plan(
            policy: .autoHeadroom(reservedHostCPUs: 2, maxAutoVCPUs: 8),
            topology: clampedHost
        )
        XCTAssertEqual(clampedPlan.vCPUCount, 6)
        XCTAssertTrue(clampedPlan.clampedToBounds)
        XCTAssertEqual(clampedPlan.reservedHostCPUs, 4)

        // Out-of-bounds explicit request throws explicitOutOfBounds.
        XCTAssertThrowsError(try TopologyAwareVMSizing.plan(policy: .explicit(8), topology: clampedHost)) { error in
            XCTAssertEqual(
                error as? TopologyAwareVMSizing.SizingError,
                .explicitOutOfBounds(requested: 8, minimum: 2, maximum: 6)
            )
        }
    }

    func testScalingEvaluationEnforcesPeerParityAndHeadroomGates() {
        let baseline4 = TopologyAwareVMSizing.ScalingBenchmarkSample(
            vCPUCount: 4,
            relayWorkerCount: 2,
            peerMatchedVCPUCount: 4,
            mixedThroughputMiBps: 8699.0,
            freshP95Ms: 3.04,
            freshP99Ms: 3.31,
            hostRunnableWaitMs: 0.45,
            cpuMillisPerGiB: 142.0,
            freshLosses: 0,
            bulkReopens: 0
        )

        // Unmatched peer comparison (6 vCPU Micropod vs 4 vCPU peer) is rejected.
        let unmatched = TopologyAwareVMSizing.ScalingBenchmarkSample(
            vCPUCount: 6,
            relayWorkerCount: 2,
            peerMatchedVCPUCount: 4,
            mixedThroughputMiBps: 9400.0,
            freshP95Ms: 2.90,
            freshP99Ms: 3.20,
            hostRunnableWaitMs: 0.60,
            cpuMillisPerGiB: 145.0,
            freshLosses: 0,
            bulkReopens: 0
        )
        XCTAssertEqual(
            TopologyAwareVMSizing.evaluateScaling(baseline: baseline4, candidate: unmatched).outcome,
            .rejectedUnmatchedPeer
        )

        // Host runnable wait exceeding headroom budget rejects scaling even with higher throughput.
        let overloadedHost = TopologyAwareVMSizing.ScalingBenchmarkSample(
            vCPUCount: 8,
            relayWorkerCount: 4,
            peerMatchedVCPUCount: 8,
            mixedThroughputMiBps: 9600.0,
            freshP95Ms: 4.10,
            freshP99Ms: 6.50,
            hostRunnableWaitMs: 6.20,
            cpuMillisPerGiB: 165.0,
            freshLosses: 0,
            bulkReopens: 0
        )
        XCTAssertEqual(
            TopologyAwareVMSizing.evaluateScaling(baseline: baseline4, candidate: overloadedHost).outcome,
            .rejectedHeadroomOrLatency
        )

        // Matched 6-vCPU run with modest <5% gain retains 4-vCPU default to save host headroom.
        let modest6 = TopologyAwareVMSizing.ScalingBenchmarkSample(
            vCPUCount: 6,
            relayWorkerCount: 2,
            peerMatchedVCPUCount: 6,
            mixedThroughputMiBps: 8950.0,
            freshP95Ms: 2.95,
            freshP99Ms: 3.25,
            hostRunnableWaitMs: 0.55,
            cpuMillisPerGiB: 146.0,
            freshLosses: 0,
            bulkReopens: 0
        )
        XCTAssertEqual(
            TopologyAwareVMSizing.evaluateScaling(baseline: baseline4, candidate: modest6).outcome,
            .retainBaseline
        )

        // Matched 6-vCPU run with >=5% gain within headroom advances.
        let strong6 = TopologyAwareVMSizing.ScalingBenchmarkSample(
            vCPUCount: 6,
            relayWorkerCount: 2,
            peerMatchedVCPUCount: 6,
            mixedThroughputMiBps: 9350.0,
            freshP95Ms: 2.80,
            freshP99Ms: 3.12,
            hostRunnableWaitMs: 0.62,
            cpuMillisPerGiB: 148.0,
            freshLosses: 0,
            bulkReopens: 0
        )
        XCTAssertEqual(
            TopologyAwareVMSizing.evaluateScaling(baseline: baseline4, candidate: strong6).outcome,
            .advance
        )
    }
}
