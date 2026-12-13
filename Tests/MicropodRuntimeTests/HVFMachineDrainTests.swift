import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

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

    /// An engine that does not answer (a lock-stalled one answers late) is
    /// not idle: the drain never reads it as drained, waits its whole
    /// timeout, and stops containers when told to though it could not count
    /// them; once the engine answers with nothing running, it is drained.
    func testAnEngineThatCannotSayWhatRunsIsNeverDrained() async throws {
        final class Engine: @unchecked Sendable {
            let lock = NSLock()
            var answers = false
            var probes = 0
            var stopped = false
            var clock = Date(timeIntervalSince1970: 1_700_000_000)
        }
        let engine = Engine()
        struct Stalled: LocalizedError { var errorDescription: String? { "the engine did not answer in 2s" } }
        let hook = HVFMachineDrain.WorkloadsHook(
            isRunning: { true },
            activeWorkloads: {
                try engine.lock.withLock {
                    engine.probes += 1
                    guard engine.answers else { throw Stalled() }
                    return HVFWorkloads(containers: 0, sessions: 0)
                }
            },
            stopAllContainers: {
                engine.lock.withLock {
                    engine.stopped = true
                    engine.answers = true
                }
            },
            now: { engine.lock.withLock { engine.clock } },
            sleep: { _ in engine.lock.withLock { engine.clock = engine.clock.addingTimeInterval(1) } })

        let status = await HVFMachineDrain.status(layout: layout, hook: hook)
        XCTAssertFalse(status.drained)
        XCTAssertEqual(status.probeError, "the engine did not answer in 2s")
        XCTAssertTrue(status.summary.contains("could not tell what runs"), status.summary)

        let waited = try await HVFMachineDrain.drain(
            layout: layout, reason: "upgrade", timeout: .seconds(5), hook: hook)
        XCTAssertTrue(waited.draining)
        XCTAssertFalse(waited.drained, "a drain whose engine never answered is not drained")
        XCTAssertNotNil(waited.probeError)
        XCTAssertGreaterThanOrEqual(engine.lock.withLock { engine.probes }, 6, "it kept asking for its whole timeout")
        XCTAssertTrue(waited.summary.hasPrefix("draining (could not tell what runs"), waited.summary)

        let stopped = try await HVFMachineDrain.drain(
            layout: layout, reason: "upgrade", stopContainers: true, hook: hook)
        XCTAssertTrue(engine.lock.withLock { engine.stopped }, "containers it could not count are stopped as told")
        XCTAssertTrue(stopped.drained)
        XCTAssertNil(stopped.probeError)
    }

    /// An image pull or a build runs with no container to show: not drained.
    func testImageWorkAndBuildsAreNotDrained() async throws {
        for workloads in [
            HVFWorkloads(containers: 0, imageOperations: 1), HVFWorkloads(containers: 0, builds: 2),
        ] {
            let hook = HVFMachineDrain.WorkloadsHook(isRunning: { true }, activeWorkloads: { workloads })
            let status = await HVFMachineDrain.status(layout: layout, hook: hook)
            XCTAssertFalse(status.drained, "\(workloads)")
            XCTAssertEqual(status.activeImageOperations, workloads.imageOperations)
            XCTAssertEqual(status.activeBuilds, workloads.builds)
            XCTAssertEqual(status.activeContainers, 0)
        }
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

    private func installMinimalAssets() throws {
        let fm = FileManager.default
        try fm.createDirectory(at: layout.tools.appendingPathComponent("runner/bin"), withIntermediateDirectories: true)
        try fm.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
        for url in [
            layout.vmm, layout.kernel, layout.initrd, layout.disk,
            layout.tools.appendingPathComponent("runner/start.sh"),
        ] {
            XCTAssertTrue(fm.createFile(atPath: url.path, contents: Data("x".utf8)))
        }
        XCTAssertEqual(chmod(layout.vmm.path, 0o755), 0)
    }

    func testEnsureRunningRefusesToBootWhileDrainingOrUpdating() async throws {
        try installMinimalAssets()
        let client = HVFMachineClient(layout: layout, environment: [:])

        // Active drain refuses on-demand activation and names the reason.
        try HVFMachineDrainState(
            draining: true, reason: "rig upgrade", startedAt: Date(), expiresAt: Date().addingTimeInterval(300)
        ).save(to: layout.drainState)
        do {
            try await client.ensureRunning(timeout: .seconds(1))
            XCTFail("expected ensureRunning to refuse while draining")
        } catch {
            let msg = error.localizedDescription
            XCTAssertTrue(msg.contains("draining"), msg)
            XCTAssertTrue(msg.contains("rig upgrade"), msg)
            XCTAssertTrue(msg.contains("micropod machine drain release"), msg)
        }
        try FileManager.default.removeItem(at: layout.drainState)

        // Held updateLock refuses on-demand activation.
        let updateLock = try XCTUnwrap(try HVFFileLock.acquire(layout.updateLock, wait: .zero))
        defer { updateLock.release() }
        do {
            try await client.ensureRunning(timeout: .seconds(1))
            XCTFail("expected ensureRunning to refuse while updateLock is held")
        } catch {
            let msg = error.localizedDescription
            XCTAssertTrue(msg.contains("update") || msg.contains("maintenance"), msg)
        }
    }
}
