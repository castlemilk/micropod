import XCTest

@testable import MicropodRuntime

/// The exit-code registry records what `containerWait` returns for every
/// container the native backend starts, so `WaitContainer`/`GetContainer`
/// can answer with a real exit code without a blocking XPC wait in the
/// request path. No live runtime needed — waiters are plain closures.
final class ExitCodeRegistryTests: XCTestCase {

    func testTrackStoresFastWaiterResult() async throws {
        let registry = ExitCodeRegistry()
        await registry.track(id: "fast") { 3 }

        let entry = await registry.await(id: "fast", timeout: .seconds(60))
        XCTAssertEqual(entry?.exitCode, 3)
        let stored = await registry.entry(for: "fast")
        XCTAssertEqual(stored, entry, "entry(for:) must return the same recorded entry")
        XCTAssertLessThan(
            abs((stored?.exitedAt ?? .distantPast).timeIntervalSinceNow), 60,
            "exitedAt is the observation time")
    }

    func testAwaitReturnsNilBeforeCompletionThenTheEntry() async throws {
        let registry = ExitCodeRegistry()
        // The waiter completes only once the test opens the gate, after the
        // "still nil" checks.
        let gate = ReleaseGate()
        await registry.track(id: "slow") {
            await gate.wait()
            return 7
        }

        let early = await registry.await(id: "slow", timeout: .milliseconds(50))
        XCTAssertNil(early, "no entry before the waiter completes")
        let peek = await registry.entry(for: "slow")
        XCTAssertNil(peek)

        await gate.open()
        let late = await registry.await(id: "slow", timeout: .seconds(60))
        XCTAssertEqual(late?.exitCode, 7)
    }

    func testForgetCancelsHangingWaiter() async throws {
        let registry = ExitCodeRegistry()
        let observed = CancellationProbe()
        await registry.track(id: "hang") {
            do {
                try await Task.sleep(for: .seconds(60))
            } catch {
                await observed.markCancelled()
                throw error
            }
            return 0
        }

        await registry.forget(id: "hang")
        // A failure bound: returns as soon as the waiter sees its
        // cancellation.
        let deadline = ContinuousClock.now + .seconds(30)
        var cancelled = await observed.wasCancelled
        while !cancelled, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
            cancelled = await observed.wasCancelled
        }
        XCTAssertTrue(cancelled, "forget must cancel the waiter task")
        // Give the cancelled task a moment to unwind — it must not record.
        try await Task.sleep(for: .milliseconds(150))
        let entry = await registry.entry(for: "hang")
        XCTAssertNil(entry, "a forgotten id has no entry, even after its waiter unwinds")
        let awaited = await registry.await(id: "hang", timeout: .milliseconds(100))
        XCTAssertNil(awaited)
    }

    func testCeilingRecordsUnknownExitCode() async throws {
        let registry = ExitCodeRegistry(ceiling: .milliseconds(100))
        await registry.track(id: "ceiling") {
            try await Task.sleep(for: .seconds(60))
            return 0
        }

        let entry = await registry.await(id: "ceiling", timeout: .seconds(60))
        XCTAssertNotNil(entry, "the ceiling must record an entry so awaiters stop waiting")
        XCTAssertNil(entry?.exitCode, "an aged-out waiter records an unknown exit code")
    }

    func testThrowingWaiterRecordsUnknownExitCode() async throws {
        struct WaitFailed: Error {}
        let registry = ExitCodeRegistry()
        await registry.track(id: "boom") { throw WaitFailed() }

        let entry = await registry.await(id: "boom", timeout: .seconds(60))
        XCTAssertNotNil(entry)
        XCTAssertNil(entry?.exitCode)
    }

    func testRetrackReplacesStaleEntryAndWaiter() async throws {
        let registry = ExitCodeRegistry()
        await registry.track(id: "again") { 1 }
        let first = await registry.await(id: "again", timeout: .seconds(60))
        XCTAssertEqual(first?.exitCode, 1)

        // A restart tracks the same id anew: the old exit code must not be
        // reported for the new run. The new run exits only once the gate
        // opens, after the check.
        let gate = ReleaseGate()
        await registry.track(id: "again") {
            await gate.wait()
            return 2
        }
        let stale = await registry.entry(for: "again")
        XCTAssertNil(stale, "re-tracking clears the previous run's entry")
        await gate.open()
        let second = await registry.await(id: "again", timeout: .seconds(60))
        XCTAssertEqual(second?.exitCode, 2)
    }

    // MARK: - Event-driven await (O4)

    /// A parked `await` is resumed by `record` itself, not by a poll: across
    /// several exits the caller is parked on the id (a polling await never
    /// parks) and comes back with the entry, which only `record` hands it;
    /// its 60 s timeout would return nil.
    func testParkedAwaitIsResumedByRecord() async throws {
        for rep in 0..<7 {
            let registry = ExitCodeRegistry()
            let gate = ReleaseGate()
            await registry.track(id: "job") {
                await gate.wait()
                return Int32(rep)
            }
            let awaiting = Task { await registry.await(id: "job", timeout: .seconds(60)) }
            try await waitUntilParked(registry, id: "job", count: 1)
            await gate.open()
            let entry = await awaiting.value
            XCTAssertEqual(entry?.exitCode, Int32(rep), "rep \(rep): the exit must wake the awaiter")
            let left = await registry.parkedCount(for: "job")
            XCTAssertEqual(left, 0, "rep \(rep): record resumes the parked caller")
        }
    }

    /// A caller that arrives after the exit was recorded returns at once.
    func testAwaitAfterRecordReturnsAtOnce() async throws {
        let registry = ExitCodeRegistry()
        await registry.track(id: "done") { 9 }
        _ = await registry.await(id: "done", timeout: .seconds(60))

        // Far below the 60 s timeout a parked caller would wait out.
        let started = ContinuousClock.now
        let entry = await registry.await(id: "done", timeout: .seconds(60))
        XCTAssertEqual(entry?.exitCode, 9)
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(30))
    }

    /// A request can park before the start registers its waiter; the later
    /// `track` + `record` still wakes it.
    func testAwaitParkedBeforeTrackIsWokenByRecord() async throws {
        let registry = ExitCodeRegistry()
        let parked = Task { await registry.await(id: "late", timeout: .seconds(60)) }
        try await waitUntilParked(registry, id: "late", count: 1)
        let tracked = await registry.isTracked(id: "late")
        XCTAssertFalse(tracked)
        await registry.track(id: "late") { 6 }

        // Far below the 60 s timeout, which would return nil.
        let started = ContinuousClock.now
        let entry = await parked.value
        XCTAssertEqual(entry?.exitCode, 6)
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(30))
    }

    func testAwaitHonoursTimeout() async throws {
        let registry = ExitCodeRegistry()
        await registry.track(id: "hang") {
            try await Task.sleep(for: .seconds(60))
            return 0
        }
        let started = ContinuousClock.now
        let entry = await registry.await(id: "hang", timeout: .milliseconds(150))
        let elapsed = ContinuousClock.now - started
        XCTAssertNil(entry)
        XCTAssertGreaterThanOrEqual(elapsed, .milliseconds(140))
        // The waiter runs for 60 s: returning well before it is the timeout.
        XCTAssertLessThan(elapsed, .seconds(10))
        await registry.forget(id: "hang")
    }

    /// `forget` (delete) and cancellation release parked callers with nil
    /// instead of leaving them to their timeout.
    func testForgetAndCancellationResumeParkedAwaiters() async throws {
        let registry = ExitCodeRegistry()
        await registry.track(id: "gone") {
            try await Task.sleep(for: .seconds(60))
            return 0
        }
        let forgotten = Task { await registry.await(id: "gone", timeout: .seconds(60)) }
        let cancelled = Task { await registry.await(id: "gone", timeout: .seconds(60)) }
        try await waitUntilParked(registry, id: "gone", count: 2)

        let started = ContinuousClock.now
        cancelled.cancel()
        let afterCancel = await cancelled.value
        XCTAssertNil(afterCancel)
        await registry.forget(id: "gone")
        let afterForget = await forgotten.value
        XCTAssertNil(afterForget)
        // Far below the 60 s timeouts, which would also return nil.
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(30))
    }

    func testIsTrackedFollowsTrackRecordAndForget() async throws {
        let registry = ExitCodeRegistry()
        var tracked = await registry.isTracked(id: "t")
        XCTAssertFalse(tracked)
        await registry.track(id: "t") { 0 }
        tracked = await registry.isTracked(id: "t")
        XCTAssertTrue(tracked, "a running waiter is tracked")
        _ = await registry.await(id: "t", timeout: .seconds(60))
        tracked = await registry.isTracked(id: "t")
        XCTAssertTrue(tracked, "a recorded entry stays tracked")
        await registry.forget(id: "t")
        tracked = await registry.isTracked(id: "t")
        XCTAssertFalse(tracked)
    }

    func testForgetOfUnknownIdIsANoOp() async throws {
        let registry = ExitCodeRegistry()
        await registry.forget(id: "never-tracked")
        let entry = await registry.entry(for: "never-tracked")
        XCTAssertNil(entry)
    }
}

private actor CancellationProbe {
    private(set) var wasCancelled = false
    func markCancelled() { wasCancelled = true }
}

/// A waiter that returns only once the test opens the gate.
private actor ReleaseGate {
    private var isOpen = false
    private var waiting: [CheckedContinuation<Void, Never>] = []

    func open() {
        isOpen = true
        for continuation in waiting { continuation.resume() }
        waiting.removeAll()
    }

    func wait() async {
        if isOpen { return }
        await withCheckedContinuation { waiting.append($0) }
    }
}

/// Polls until `count` callers are parked in `await` on `id`. A failure
/// bound: returns as soon as they are.
private func waitUntilParked(
    _ registry: ExitCodeRegistry, id: String, count: Int, file: StaticString = #filePath, line: UInt = #line
) async throws {
    let deadline = ContinuousClock.now + .seconds(60)
    while await registry.parkedCount(for: id) < count {
        guard ContinuousClock.now < deadline else {
            XCTFail("\(count) callers never parked on \(id)", file: file, line: line)
            return
        }
        try await Task.sleep(for: .milliseconds(5))
    }
}
