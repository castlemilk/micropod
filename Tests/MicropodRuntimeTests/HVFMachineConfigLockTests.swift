import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// Runs `write` while another writer holds machine.json's writer lock, having
/// loaded the file before `write` began, and saves its own change (host port
/// 9999) once `write` has had time to finish. With the lock `write` waits for
/// that save, loads after it, and both changes are kept; without it `write`
/// saves first and the other writer's save undoes it. Returns machine.json as
/// it ends.
func savedBesideAConcurrentChange(
    _ layout: HVFMachineLayout, file: StaticString = #filePath, line: UInt = #line,
    _ write: @escaping @Sendable () async throws -> Void
) throws -> HVFMachineConfig {
    let lock = try HVFMachineConfig.lockConfig(layout)
    var theirs = try HVFMachineConfig.load(from: layout.config)
    let done = DispatchSemaphore(value: 0)
    let failure = ConcurrentWriteFailure()
    Task.detached {
        do { try await write() } catch { failure.set(error) }
        done.signal()
    }
    Thread.sleep(forTimeInterval: 0.5)
    theirs.allowHostPorts = Array(Set(theirs.allowHostPorts + [9999])).sorted()
    try theirs.save(to: layout.config)
    lock.release()
    XCTAssertEqual(done.wait(timeout: .now() + 20), .success, "the write never ended", file: file, line: line)
    if let error = failure.error { throw error }
    let final = try HVFMachineConfig.load(from: layout.config)
    XCTAssertTrue(
        final.allowHostPorts.contains(9999), "a change saved while it waited was undone", file: file, line: line)
    return final
}

final class ConcurrentWriteFailure: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: (any Error)?
    func set(_ error: any Error) { lock.withLock { stored = error } }
    var error: (any Error)? { lock.withLock { stored } }
}

/// Every writer of machine.json loads, changes and saves it under its writer
/// lock (or, for an install that loads it long before it saves, merges its
/// change over what the file holds then): a change another writer saved
/// meanwhile is never undone.
final class HVFMachineConfigLockTests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout { HVFMachineLayout(root: root) }
    private let host = HVFMachineResources.Host(
        cpus: 18, memoryBytes: 128 << 30, volumeFreeBytes: 1 << 40, volumeTotalBytes: 2 << 40)

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp/mpcfglock-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
        try HVFMachineConfig().save(to: layout.config)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: root)
    }

    func testAResizeKeepsAChangeSavedWhileItWaited() throws {
        let layout = layout
        let host = host
        let config = try savedBesideAConcurrentChange(layout) {
            _ = try HVFMachineResources.apply(
                .init(cpus: 8), layout: layout, capacity: nil, inspector: FakeInspector(), host: host)
        }
        XCTAssertEqual(config.cpus, 8)
    }

    func testARevertKeepsAChangeSavedWhileItWaited() throws {
        let layout = layout
        let host = host
        _ = try HVFMachineResources.apply(
            .init(cpus: 8), layout: layout, capacity: nil, inspector: FakeInspector(), host: host)
        let config = try savedBesideAConcurrentChange(layout) {
            _ = try HVFMachineResources.revertPending(
                layout: layout, capacity: nil, inspector: FakeInspector(), host: host)
        }
        XCTAssertEqual(config.cpus, 4)
    }

    func testASizeRolledBackKeepsAChangeSavedWhileItWaited() throws {
        let layout = layout
        let tried = HVFMachineConfig(cpus: 8, memoryMiB: 8192)
        try tried.save(to: layout.config)
        let config = try savedBesideAConcurrentChange(layout) {
            _ = try HVFMachineResources.noteRolledBack(
                layout: layout, failed: tried, fallback: HVFMachineConfig(cpus: 4, memoryMiB: 4096),
                reason: "it did not answer")
        }
        XCTAssertEqual(config.cpus, 4)
        XCTAssertEqual(config.memoryMiB, 4096)
    }

    func testRecordingTheCacheDiskKeepsAChangeSavedWhileItWaited() throws {
        let layout = layout
        FileManager.default.createFile(atPath: layout.cacheDisk.path, contents: Data(count: 4096))
        let config = try savedBesideAConcurrentChange(layout) {
            XCTAssertEqual(try layout.recordCacheDiskExpectation(), 4096)
        }
        XCTAssertEqual(config.cacheDiskBytes, 4096)
    }

    /// An install's change, made from machine.json as it found it, is saved
    /// over what machine.json holds at the end: the keys it changed are its,
    /// every other key keeps what another writer saved meanwhile, and a key
    /// it removed stays removed.
    func testAChangeOfAnOlderReadIsMergedOverWhatTheFileHoldsNow() throws {
        let base = HVFMachineConfig(cpus: 4, allowHostPorts: [7000], hostReach: "allow")
        try base.save(to: layout.config)
        var theirs = base
        theirs.allowHostPorts = [7000, 9999]
        theirs.cache = HVFMachineCachePolicy(imageNames: .family)
        try theirs.save(to: layout.config)
        var mine = base
        mine.cpus = 6
        mine.hostReach = nil
        try HVFMachineConfig.save(mine, changing: base, layout: layout)
        let saved = try HVFMachineConfig.load(from: layout.config)
        XCTAssertEqual(saved.cpus, 6)
        XCTAssertNil(saved.hostReach)
        XCTAssertEqual(saved.allowHostPorts, [7000, 9999])
        XCTAssertEqual(saved.cache?.effectiveImageNames, .family)
    }
}
