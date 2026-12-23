import XCTest

@testable import MicropodSharedFS

final class SharedFSDaemonTests: XCTestCase {
    func testReleasingDaemonStopsBackgroundMaintenanceAndWatchers() async throws {
        let source = try writeSourceTree()
        let cache = cacheRoot("release")
        addTeardownBlock {
            try FileManager.default.removeItem(at: source)
            try FileManager.default.removeItem(at: cache)
        }
        var daemon: SharedFSDaemon? = try SharedFSDaemon(cacheRoot: cache)
        weak let released = daemon
        _ = try await daemon?.mount(src: source, readonly: false)
        daemon = nil
        // A failure bound: returns as soon as the daemon is released.
        let deadline = ContinuousClock.now.advanced(by: .seconds(30))
        while released != nil, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(10))
        }
        XCTAssertNil(released, "Background maintenance must not keep a discarded daemon and its watchers alive")
    }

    func testMountBuildsAndExposesView() async throws {
        let src = try writeSourceTree()
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("mount"))
        let info = try await daemon.mount(src: src, readonly: false)
        XCTAssertEqual(info.src, src.standardizedFileURL.path)
        XCTAssertTrue(FileManager.default.fileExists(atPath: "\(info.viewPath)/a.txt"))
        XCTAssertTrue(FileManager.default.fileExists(atPath: "\(info.viewPath)/sub/b.txt"))
    }

    func testMountIsolatesPerContainerWrites() async throws {
        let src = try writeSourceTree()
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("iso"))
        let a = try await daemon.mount(src: src, readonly: false)
        let b = try await daemon.mount(src: src, readonly: false)

        try "from-a".write(toFile: "\(a.viewPath)/marker.txt", atomically: true, encoding: .utf8)
        XCTAssertTrue(FileManager.default.fileExists(atPath: "\(a.viewPath)/marker.txt"))
        XCTAssertFalse(FileManager.default.fileExists(atPath: "\(b.viewPath)/marker.txt"))
    }

    func testRefreshRebuildsFromSource() async throws {
        let src = try writeSourceTree()
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("refresh"))
        let info = try await daemon.mount(src: src, readonly: false)
        try "old".write(toFile: "\(info.viewPath)/a.txt", atomically: true, encoding: .utf8)
        // Establish the source contents explicitly. Background notifications
        // are asynchronous and are not the refresh operation being tested.
        _ = try await daemon.sync(id: info.id)
        XCTAssertEqual(try String(contentsOf: src.appendingPathComponent("a.txt"), encoding: .utf8), "old")

        try "refreshed-payload".write(
            toFile: src.appendingPathComponent("a.txt").path, atomically: true, encoding: .utf8)
        // Refresh must publish this source change without waiting for an event.
        let refreshed = try await daemon.refresh(id: info.id)
        let data = try String(contentsOfFile: "\(refreshed.viewPath)/a.txt", encoding: .utf8)
        XCTAssertEqual(data, "refreshed-payload")
    }

    func testExplicitSyncCopiesWritesBackToSource() async throws {
        let src = try writeSourceTree()
        let cache = cacheRoot("sync")
        addTeardownBlock {
            try? FileManager.default.removeItem(at: src)
            try? FileManager.default.removeItem(at: cache)
        }
        let daemon = try SharedFSDaemon(cacheRoot: cache)
        let info = try await daemon.mount(src: src, readonly: false)
        let newFile = "\(info.viewPath)/from-container.txt"
        try "hello-from-container".write(toFile: newFile, atomically: true, encoding: .utf8)

        let result = try await daemon.sync(id: info.id)
        XCTAssertTrue(result.synced.contains { $0.hasSuffix("from-container.txt") })
        let onDisk = try String(
            contentsOfFile: src.appendingPathComponent("from-container.txt").path,
            encoding: .utf8)
        XCTAssertEqual(onDisk, "hello-from-container")
    }

    func testLiveNotificationsPropagateBidirectionallyWithoutFallback() async throws {
        let src = try writeSourceTree()
        let cache = cacheRoot("live-bidir")
        addTeardownBlock {
            try? FileManager.default.removeItem(at: src)
            try? FileManager.default.removeItem(at: cache)
        }
        let daemon = try SharedFSDaemon(cacheRoot: cache)
        let info = try await daemon.mount(src: src, readonly: false)

        let initialDiag = await daemon.watcherDiagnostics(for: info.id)
        XCTAssertEqual(initialDiag?.sourceWatcherRunning, true)
        XCTAssertEqual(initialDiag?.viewWatcherRunning, true)
        XCTAssertNil(initialDiag?.startupError)

        // Direction 1: view -> source via live FSEvents only (no daemon.sync fallback).
        // On a loaded CI rig, fseventsd may still be registering SinceNow or
        // draining other volume activity when the first write lands; give it a
        // generous failure bound and re-write once if the initial write raced
        // ahead of stream registration.
        let viewFile = URL(fileURLWithPath: info.viewPath).appendingPathComponent("live-from-view.txt")
        let srcMirror = src.appendingPathComponent("live-from-view.txt")
        try "view-live-payload".write(to: viewFile, atomically: true, encoding: .utf8)
        var viewPropagated = try await waitUntil(timeout: .seconds(10)) {
            (try? String(contentsOf: srcMirror, encoding: .utf8)) == "view-live-payload"
        }
        if !viewPropagated {
            try "view-live-payload".write(to: viewFile, atomically: true, encoding: .utf8)
            viewPropagated = try await waitUntil(timeout: .seconds(20)) {
                (try? String(contentsOf: srcMirror, encoding: .utf8)) == "view-live-payload"
            }
        }
        XCTAssertTrue(
            viewPropagated,
            "Live FSEvents view->source notification stalled without explicit sync fallback")

        // Direction 2: source -> view via live FSEvents only (no daemon.refresh fallback).
        let srcFile = src.appendingPathComponent("live-from-source.txt")
        let viewMirror = URL(fileURLWithPath: info.viewPath).appendingPathComponent("live-from-source.txt")
        try "source-live-payload".write(to: srcFile, atomically: true, encoding: .utf8)
        var srcPropagated = try await waitUntil(timeout: .seconds(10)) {
            (try? String(contentsOf: viewMirror, encoding: .utf8)) == "source-live-payload"
        }
        if !srcPropagated {
            try "source-live-payload".write(to: srcFile, atomically: true, encoding: .utf8)
            srcPropagated = try await waitUntil(timeout: .seconds(20)) {
                (try? String(contentsOf: viewMirror, encoding: .utf8)) == "source-live-payload"
            }
        }
        XCTAssertTrue(
            srcPropagated,
            "Live FSEvents source->view notification stalled without explicit refresh fallback")

        let finalDiag = await daemon.watcherDiagnostics(for: info.id)
        XCTAssertGreaterThan(finalDiag?.callbackCount ?? 0, 0)
        XCTAssertGreaterThan(finalDiag?.indexGeneration ?? 0, 0)
        XCTAssertGreaterThan(finalDiag?.lastSourceEventID ?? 0, 0)
        XCTAssertGreaterThan(finalDiag?.lastViewEventID ?? 0, 0)
    }

    func testFSEventsWatcherRejectsMissingPathAndDeliversFlagsAndIDs() async throws {
        let missing = FileManager.default.temporaryDirectory
            .appendingPathComponent("sharedfs-missing-\(UUID().uuidString)")
        XCTAssertThrowsError(try FSEventsWatcher(path: missing, onEvents: { _ in })) { error in
            guard case FSEventsWatcherError.pathDoesNotExist = error else {
                XCTFail("Expected pathDoesNotExist, got \(error)")
                return
            }
        }

        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("sharedfs-watch-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        addTeardownBlock { try? FileManager.default.removeItem(at: dir) }

        let box = EventBox()
        let watcher = try FSEventsWatcher(path: dir, latency: 0.05) { events in
            box.append(events)
        }
        try watcher.start()
        XCTAssertTrue(watcher.isRunning)
        // Synchronize stream registration with fseventsd before probing.
        watcher.flushSync()

        let probe = dir.appendingPathComponent("probe.txt")
        try "ping".write(to: probe, atomically: true, encoding: .utf8)

        let delivered = try await waitUntil(timeout: .seconds(25)) {
            box.snapshot().contains { $0.path.hasSuffix("probe.txt") && $0.eventID > 0 && $0.flags != 0 }
        }
        XCTAssertTrue(delivered, "Expected FSEvents callback with non-zero flags and event ID")
        XCTAssertGreaterThan(watcher.lastEventID, 0)

        // Repeated stop() calls must be idempotent and safe.
        watcher.stop()
        watcher.stop()
        XCTAssertFalse(watcher.isRunning)
    }

    private func waitUntil(timeout: Duration, condition: () -> Bool) async throws -> Bool {
        let deadline = ContinuousClock.now.advanced(by: timeout)
        while ContinuousClock.now < deadline {
            if condition() { return true }
            try await Task.sleep(for: .milliseconds(50))
        }
        return condition()
    }

    func testListReturnsAllMounts() async throws {
        let src = try writeSourceTree()
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("list"))
        let a = try await daemon.mount(src: src, readonly: false)
        let b = try await daemon.mount(src: src, readonly: false)
        let infos = try await daemon.list()
        XCTAssertEqual(infos.count, 2)
        XCTAssertTrue(infos.contains { $0.id == a.id })
        XCTAssertTrue(infos.contains { $0.id == b.id })
    }

    func testUnmountRemovesView() async throws {
        let src = try writeSourceTree()
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("unmount"))
        let info = try await daemon.mount(src: src, readonly: false)
        XCTAssertTrue(FileManager.default.fileExists(atPath: info.viewPath))
        try await daemon.unmount(id: info.id)
        XCTAssertFalse(FileManager.default.fileExists(atPath: info.viewPath))
        let infos = try await daemon.list()
        XCTAssertTrue(infos.isEmpty)
    }

    // MARK: - helpers

    private func writeSourceTree() throws -> URL {
        let src = FileManager.default.temporaryDirectory
            .appendingPathComponent("sharedfs-src-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: src, withIntermediateDirectories: true)
        try "alpha".write(
            toFile: src.appendingPathComponent("a.txt").path,
            atomically: true, encoding: .utf8)
        try FileManager.default.createDirectory(
            at: src.appendingPathComponent("sub"), withIntermediateDirectories: true)
        try "beta\n".write(
            toFile: src.appendingPathComponent("sub/b.txt").path,
            atomically: true, encoding: .utf8)
        return src
    }

    private func cacheRoot(_ tag: String) -> URL {
        let url = FileManager.default.temporaryDirectory
            .appendingPathComponent("sharedfs-cache-\(tag)-\(UUID().uuidString)")
        try? FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        return url
    }
}

private final class EventBox: @unchecked Sendable {
    private let lock = NSLock()
    private var events: [FSEvent] = []

    func append(_ batch: [FSEvent]) {
        lock.lock()
        events.append(contentsOf: batch)
        lock.unlock()
    }

    func snapshot() -> [FSEvent] {
        lock.lock()
        defer { lock.unlock() }
        return events
    }
}
