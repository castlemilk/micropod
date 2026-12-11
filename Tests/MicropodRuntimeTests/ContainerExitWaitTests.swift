import MicropodCore
import XCTest

@testable import MicropodRuntime

/// The `WaitContainer` loop against a scripted runtime state: tracked
/// containers wake on the registry's exit signal, untracked ones fall back
/// to a state poll. No live runtime needed.
final class ContainerExitWaitTests: XCTestCase {

    func testRegistryGenerationChangedDuringStateReadCannotReportOldExit() async throws {
        let registry = ExitCodeRegistry()
        await registry.track(id: "reused") { 3 }
        _ = await registry.await(id: "reused", timeout: .seconds(60))
        let states = ScriptedStates(["starting", "stopped"])
        let outcome = try await ContainerExitWait.wait(id: "reused", timeout: .seconds(60), exitCodes: registry) {
            _, _ in
            let state = await states.next()
            if state == "starting" {
                await registry.forget(id: "reused")
                await registry.track(id: "reused") { 7 }
                _ = await registry.await(id: "reused", timeout: .seconds(60))
            }
            return state
        }
        XCTAssertEqual(outcome, .init(exited: true, known: true, exitCode: 7, state: "stopped"))
        let calls = await states.calls
        XCTAssertEqual(calls, 2)
    }

    func testExitArrivingDuringStateReadIsNotLost() async throws {
        let registry = ExitCodeRegistry()
        let states = ScriptedStates(["first", "stopped"])
        let outcome = try await ContainerExitWait.wait(id: "late", timeout: .seconds(60), exitCodes: registry) { _, _ in
            if await states.next() == "first" {
                await registry.track(id: "late") { 9 }
                _ = await registry.await(id: "late", timeout: .seconds(60))
            }
            return "stopped"
        }
        XCTAssertEqual(outcome, .init(exited: true, known: true, exitCode: 9, state: "stopped"))
        let calls = await states.calls
        XCTAssertEqual(calls, 2)
    }

    func testCreateBeginsDuringAbsentFallbackReadIsNotAnExit() async throws {
        let claims = ContainerLifecycleClaims()
        let outcome = try await ContainerExitWait.wait(
            id: "creating", timeout: .zero, exitCodes: nil,
            observationRevision: { await claims.revision() },
            state: { _, _ in
                // Reproduce pending check returning nil, a create being
                // admitted, then the fallback list answering empty.
                let before = await claims.kind(of: "creating")
                XCTAssertNil(before)
                _ = await claims.claimIfIdle("creating", kind: .creating)
                return "unknown"
            })
        XCTAssertFalse(outcome.exited)
        XCTAssertFalse(outcome.known)
        XCTAssertNil(outcome.exitCode)
    }

    /// A tracked container's exit returns the wait as soon as it is recorded,
    /// long before the next state poll, and the runtime is barely asked. The
    /// exit lands only once the wait is parked on the registry; the state
    /// poll is 60 s, so returning well before it is the exit's doing.
    func testTrackedExitWakesTheWait() async throws {
        let registry = ExitCodeRegistry()
        let release = ExitGate()
        await registry.track(id: "job") {
            await release.wait()
            return 5
        }
        let states = ScriptedStates(["running"])

        let started = ContinuousClock.now
        let waiting = Task {
            try await ContainerExitWait.wait(
                id: "job", timeout: .seconds(120), exitCodes: registry, trackedPoll: .seconds(60)
            ) { _, _ in await states.next() }
        }
        try await waitUntilParked(registry, id: "job")
        await release.open()
        let outcome = try await waiting.value

        XCTAssertEqual(outcome, .init(exited: true, known: true, exitCode: 5, state: "running"))
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(30), "the recorded exit must wake the wait")
        let calls = await states.calls
        XCTAssertLessThanOrEqual(calls, 2, "no state polling while parked on the registry")
    }

    /// An exit recorded before the request returns on the first pass.
    func testExitRecordedBeforeWaitReturnsAtOnce() async throws {
        let registry = ExitCodeRegistry()
        await registry.track(id: "job") { 3 }
        _ = await registry.await(id: "job", timeout: .seconds(60))
        let states = ScriptedStates(["stopped"])

        let outcome = try await ContainerExitWait.wait(
            id: "job", timeout: .seconds(60), exitCodes: registry
        ) { _, exitKnown in
            XCTAssertTrue(exitKnown)
            return await states.next()
        }
        XCTAssertEqual(outcome, .init(exited: true, known: true, exitCode: 3, state: "stopped"))
        let calls = await states.calls
        XCTAssertEqual(calls, 1, "the first state read returns the recorded exit")
    }

    /// State can become stopped before the XPC exit waiter resumes. Its
    /// nonzero status must survive that ordering (zero is not inferred).
    func testStoppedStateWaitsForPendingExitCode() async throws {
        let registry = ExitCodeRegistry()
        let release = ExitGate()
        await registry.track(id: "job") {
            await release.wait()
            return 17
        }
        let outcome = try await ContainerExitWait.wait(
            id: "job", timeout: .seconds(60), exitCodes: registry
        ) { _, _ in
            await release.open()
            return "stopped"
        }
        XCTAssertEqual(outcome, .init(exited: true, known: true, exitCode: 17, state: "stopped"))
    }

    /// An unresolved waiter is not a terminal unknown exit merely because
    /// its snapshot says stopped. A zero timeout avoids a sleep-based race.
    func testStoppedPendingWaiterHonoursTimeoutWithoutFalseExit() async throws {
        let registry = ExitCodeRegistry()
        await registry.track(id: "job") {
            try await Task.sleep(for: .seconds(60))
            return 0
        }
        let outcome = try await ContainerExitWait.wait(
            id: "job", timeout: .zero, exitCodes: registry
        ) { _, _ in "stopped" }
        XCTAssertEqual(outcome, .init(exited: false, known: false, exitCode: nil, state: "stopped"))
        await registry.forget(id: "job")
    }

    func testFailedTrackedWaiterStillReportsUnknownExit() async throws {
        struct Lost: Error {}
        let registry = ExitCodeRegistry()
        await registry.track(id: "job") { throw Lost() }
        _ = await registry.await(id: "job", timeout: .seconds(60))
        let outcome = try await ContainerExitWait.wait(
            id: "job", timeout: .seconds(60), exitCodes: registry
        ) { _, _ in "stopped" }
        XCTAssertEqual(outcome, .init(exited: true, known: false, exitCode: nil, state: "stopped"))
    }

    func testTimeoutIsHonoured() async throws {
        let registry = ExitCodeRegistry()
        await registry.track(id: "job") {
            try await Task.sleep(for: .seconds(60))
            return 0
        }
        let states = ScriptedStates(["running"])

        // 60 s polls: a wait that slept a whole poll past its timeout would
        // take that long.
        let started = ContinuousClock.now
        let outcome = try await ContainerExitWait.wait(
            id: "job", timeout: .milliseconds(300), exitCodes: registry,
            trackedPoll: .seconds(60), untrackedPoll: .seconds(60)
        ) { _, _ in await states.next() }
        let elapsed = ContinuousClock.now - started

        XCTAssertEqual(outcome, .init(exited: false, known: false, exitCode: nil, state: "running"))
        XCTAssertGreaterThanOrEqual(elapsed, .milliseconds(290))
        XCTAssertLessThan(elapsed, .seconds(10))
        await registry.forget(id: "job")
    }

    /// A container the registry never tracked (CLI-created, or started
    /// before this process) is polled at the untracked cadence until it stops.
    func testUntrackedContainerFallsBackToStatePoll() async throws {
        let registry = ExitCodeRegistry()
        let states = ScriptedStates(["running", "running", "stopped"])

        // The tracked poll is 60 s: two of those would take 120 s.
        let started = ContinuousClock.now
        let outcome = try await ContainerExitWait.wait(
            id: "cli-made", timeout: .seconds(300), exitCodes: registry,
            trackedPoll: .seconds(60), untrackedPoll: .milliseconds(200)
        ) { _, _ in await states.next() }
        let elapsed = ContinuousClock.now - started

        XCTAssertEqual(outcome, .init(exited: true, known: false, exitCode: nil, state: "stopped"))
        let calls = await states.calls
        XCTAssertEqual(calls, 3)
        XCTAssertGreaterThanOrEqual(elapsed, .milliseconds(390), "two polls at the untracked cadence")
        XCTAssertLessThan(elapsed, .seconds(30))
    }

    /// Without a registry signal the default poll keeps the pre-registry
    /// 150 ms cadence: the CLI backend, CLI-created containers and ones
    /// started before a restart must not see their exit a second late.
    func testUntrackedDefaultPollKeepsExitLatencyLow() async throws {
        XCTAssertLessThanOrEqual(ContainerExitWait.defaultUntrackedPoll, .milliseconds(150))
        let registry = ExitCodeRegistry()
        for exitCodes in [nil, registry] {
            let states = ScriptedStates(["running", "stopped"])
            let started = ContinuousClock.now
            // The safety-net poll is 60 s here, so waiting on it instead of
            // the default untracked poll would take that long.
            let outcome = try await ContainerExitWait.wait(
                id: "cli-made", timeout: .seconds(120), exitCodes: exitCodes, trackedPoll: .seconds(60)
            ) { _, _ in await states.next() }
            let elapsed = ContinuousClock.now - started

            XCTAssertEqual(outcome, .init(exited: true, known: false, exitCode: nil, state: "stopped"))
            XCTAssertLessThan(elapsed, .seconds(30), "one untracked poll, not the safety-net poll")
        }
    }

    /// An entry without a code (waiter aged out) never gets a real one, so
    /// the wait polls state at the untracked cadence instead of spinning on it.
    func testUnknownCodeEntryDoesNotSpin() async throws {
        let registry = ExitCodeRegistry(ceiling: .milliseconds(10))
        await registry.track(id: "aged") {
            try await Task.sleep(for: .seconds(60))
            return 0
        }
        _ = await registry.await(id: "aged", timeout: .seconds(60))
        let states = ScriptedStates(["running"])

        let outcome = try await ContainerExitWait.wait(
            id: "aged", timeout: .milliseconds(350), exitCodes: registry, untrackedPoll: .milliseconds(100)
        ) { _, _ in await states.next() }

        XCTAssertFalse(outcome.exited)
        let calls = await states.calls
        XCTAssertLessThanOrEqual(calls, 6, "state read at the poll cadence, not in a loop (\(calls))")
    }

    /// A sandbox-engine container parks on the engine's exit signal: the
    /// wait returns when the engine sees the exit, not on the next poll.
    func testEngineSignalWakesTheWait() async throws {
        let states = ScriptedStates(["running", "stopped"])
        let started = ContinuousClock.now
        let outcome = try await ContainerExitWait.wait(
            id: "sbx", timeout: .seconds(120), exitCodes: ExitCodeRegistry(), untrackedPoll: .seconds(60),
            park: { _, _ in
                try? await Task.sleep(for: .milliseconds(50))
                return true
            },
            state: { _, _ in await states.next() })
        XCTAssertEqual(outcome, .init(exited: true, known: false, exitCode: nil, state: "stopped"))
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(30), "woken by the engine, not a 60 s poll")
    }

    /// An engine that does not own the container declines to park: the wait
    /// falls back to the untracked poll.
    func testDeclinedParkFallsBackToPoll() async throws {
        let states = ScriptedStates(["running", "stopped"])
        let outcome = try await ContainerExitWait.wait(
            id: "apple", timeout: .seconds(60), exitCodes: nil, untrackedPoll: .milliseconds(50),
            park: { _, _ in false }, state: { _, _ in await states.next() })
        XCTAssertEqual(outcome, .init(exited: true, known: false, exitCode: nil, state: "stopped"))
    }

    /// A runtime that stops answering mid-wait fails the wait.
    func testStateErrorPropagates() async throws {
        struct Down: Error {}
        do {
            _ = try await ContainerExitWait.wait(
                id: "x", timeout: .seconds(1), exitCodes: nil
            ) { _, _ in throw Down() }
            XCTFail("expected the state error")
        } catch is Down {}
    }
}

/// Answers the scripted states in order, repeating the last one.
private actor ScriptedStates {
    private let script: [String]
    private(set) var calls = 0

    init(_ script: [String]) { self.script = script }

    func next() -> String {
        defer { calls += 1 }
        return script[min(calls, script.count - 1)]
    }
}

/// Polls until a caller is parked in `await` on `id`. A failure bound:
/// returns as soon as one is.
private func waitUntilParked(
    _ registry: ExitCodeRegistry, id: String, file: StaticString = #filePath, line: UInt = #line
) async throws {
    let deadline = ContinuousClock.now + .seconds(60)
    while await registry.parkedCount(for: id) == 0 {
        guard ContinuousClock.now < deadline else {
            XCTFail("nothing parked on \(id)", file: file, line: line)
            return
        }
        try await Task.sleep(for: .milliseconds(5))
    }
}

private actor ExitGate {
    private var opened = false
    private var waiting: CheckedContinuation<Void, Never>?
    func wait() async {
        if opened { return }
        await withCheckedContinuation { waiting = $0 }
    }
    func open() {
        opened = true
        waiting?.resume()
        waiting = nil
    }
}
