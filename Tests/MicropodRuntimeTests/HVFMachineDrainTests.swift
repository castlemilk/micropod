import Foundation
import MicropodCore
import MicropodRuntime
import XCTest

final class HVFMachineDrainTests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout!

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp").appendingPathComponent("mpdr-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        layout = HVFMachineLayout(root: root)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: root)
    }

    func testDrainLifecycleStatusWaitStopAndRelease() async throws {
        final class Counter: @unchecked Sendable {
            let lock = NSLock()
            var containers = 2
            var stoppedCalled = false
            var clock = Date(timeIntervalSince1970: 1_700_000_000)
        }
        let state = Counter()
        let hook = HVFMachineDrain.WorkloadsHook(
            isRunning: { true },
            activeWorkloads: {
                state.lock.withLock { HVFWorkloads(containers: state.containers, sessions: 0) }
            },
            stopAllContainers: {
                state.lock.withLock {
                    state.stoppedCalled = true
                    state.containers = 0
                }
            },
            now: { state.lock.withLock { state.clock } },
            sleep: { _ in
                state.lock.withLock { state.clock = state.clock.addingTimeInterval(1) }
            })

        let initial = await HVFMachineDrain.status(layout: layout, hook: hook)
        XCTAssertFalse(initial.draining)
        XCTAssertFalse(initial.drained)
        XCTAssertEqual(initial.activeContainers, 2)

        // Start drain without waiting: marks draining immediately, keeps containers running.
        let started = try await HVFMachineDrain.drain(
            layout: layout, reason: "planned maintenance", operationID: "op-1", ttl: .seconds(60), hook: hook)
        XCTAssertTrue(started.draining)
        XCTAssertFalse(started.drained)
        XCTAssertEqual(started.reason, "planned maintenance")
        XCTAssertEqual(started.operationID, "op-1")
        XCTAssertNotNil(started.expiresAt)
        XCTAssertTrue(HVFMachineDrain.isDraining(layout: layout, now: state.lock.withLock { state.clock }))

        // Drain with stopContainers: waits timeout then stops remaining containers.
        let forced = try await HVFMachineDrain.drain(
            layout: layout, reason: "hard maintenance", timeout: .seconds(2), stopContainers: true, hook: hook)
        XCTAssertTrue(forced.draining)
        XCTAssertTrue(forced.drained)
        XCTAssertEqual(forced.activeContainers, 0)
        XCTAssertTrue(state.lock.withLock { state.stoppedCalled })

        // Release clears drain.json cleanly.
        let released = try await HVFMachineDrain.release(layout: layout, hook: hook)
        XCTAssertFalse(released.draining)
        XCTAssertTrue(released.drained)
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.drainState.path))
    }

    func testExpiredDrainAutoClearsOnStatus() async throws {
        let t0 = Date(timeIntervalSince1970: 1_700_000_000)
        let expired = HVFMachineDrainState(
            draining: true, reason: "stale", startedAt: t0, expiresAt: t0.addingTimeInterval(30))
        try expired.save(to: layout.drainState)

        let hook = HVFMachineDrain.WorkloadsHook(
            isRunning: { false },
            activeWorkloads: { HVFWorkloads(containers: 0, sessions: 0) },
            now: { t0.addingTimeInterval(31) })

        let st = await HVFMachineDrain.status(layout: layout, hook: hook)
        XCTAssertFalse(st.draining)
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.drainState.path))
    }
}
