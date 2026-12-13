import XCTest

@testable import MicropodCore
@testable import MicropodDockerShim
@testable import MicropodRuntime

/// Deterministic tests for the EventsHub reconcile state machine —
/// especially the fast-exit paths that wall-clock tests can only catch
/// flakily: a container that runs+exits between polls, or while an attach
/// veto blinds hasEverStarted, must still produce exactly one die event
/// (legacy API<1.30 clients hang on /events without it).
final class EventsHubReconcileTests: XCTestCase {
    func testCreatedToStartingCannotEmitExitOrDriveAutoRemove() async throws {
        let id = "pending-native"
        let serving = ScriptedContainers([[]])
        let hub = EventsHub(containers: serving)
        let state = ShimState()
        let (subscription, stream) = await hub.subscribe(filters: [:], state: state)
        await hub.reconcile([container(id, state: "created")], observedAt: Date(), state: state)
        await hub.reconcile([container(id, state: "starting")], observedAt: Date(), state: state)
        let pendingExit = await state.exitCode(for: id)
        XCTAssertNil(pendingExit, "starting is not an exit and must not trigger exit bookkeeping")
        await hub.reconcile([container(id, state: "running")], observedAt: Date(), state: state)
        await hub.reconcile([container(id, state: "stopped")], observedAt: Date(), state: state)
        var iterator = stream.makeAsyncIterator()
        var actions: [String] = []
        for _ in 0..<3 {
            if let data = await iterator.next() {
                actions.append(try JSONDecoder().decode(DockerEvent.self, from: data).Action)
            }
        }
        XCTAssertEqual(actions, ["create", "start", "die"])
        await hub.unsubscribe(subscription)
    }

    /// Scripted ContainerServing: each list() returns the next script step
    /// (holding the last), and `calls` counts them. Everything else is
    /// unimplemented.
    final actor ScriptedContainers: ContainerServing {
        private let scripts: [[Micropod_V1_Container]]
        private(set) var calls = 0
        private(set) var deleted: [String] = []

        init(_ scripts: [[Micropod_V1_Container]]) {
            self.scripts = scripts
        }

        func list() async throws -> [Micropod_V1_Container] {
            let step = scripts[min(calls, scripts.count - 1)]
            calls += 1
            return step
        }

        func inspect(_ id: String) async throws -> Data {
            throw MicropodError.message("unused in reconcile tests")
        }

        func create(_ request: ContainerRunRequest) async throws -> String { throw MicropodError.message("unused") }
        func run(_ request: ContainerRunRequest) async throws -> String { throw MicropodError.message("unused") }
        func exec(_ request: ContainerExecRequest) async throws -> String { throw MicropodError.message("unused") }
        func start(_ id: String) async throws {}
        func stop(_ id: String, timeout: Int) async throws {}
        func restart(_ id: String) async throws {}
        func stopAll() async throws {}
        func kill(_ id: String, signal: String) async throws {}
        func delete(_ id: String, force: Bool) async throws { deleted.append(id) }
        func deleteAll(force: Bool) async throws {}
        func prune() async throws -> String { "" }
        func export(_ id: String, to outputPath: String) async throws {}
        func copy(from: String, to: String) async throws {}
    }

    /// ContainerServing whose list() reports the current state — like the
    /// runtime — and can hold one list() call: the snapshot is taken at call
    /// time, the reply delivered on release (a slow poll racing a start).
    final actor LiveContainers: ContainerServing {
        private var current: Micropod_V1_Container
        private var holdNext = false
        private var held: CheckedContinuation<Void, Never>?
        private(set) var deleted: [String] = []

        init(_ container: Micropod_V1_Container) { current = container }

        func set(_ container: Micropod_V1_Container) { current = container }
        func holdNextList() { holdNext = true }
        func releaseHeldList() {
            holdNext = false
            held?.resume()
            held = nil
        }

        func list() async throws -> [Micropod_V1_Container] {
            let snapshot = [current]
            if holdNext {
                holdNext = false
                await withCheckedContinuation { held = $0 }
            }
            return snapshot
        }

        func inspect(_ id: String) async throws -> Data { throw MicropodError.message("unused") }
        func create(_ request: ContainerRunRequest) async throws -> String { throw MicropodError.message("unused") }
        func run(_ request: ContainerRunRequest) async throws -> String { throw MicropodError.message("unused") }
        func exec(_ request: ContainerExecRequest) async throws -> String { throw MicropodError.message("unused") }
        func start(_ id: String) async throws {}
        func stop(_ id: String, timeout: Int) async throws {}
        func restart(_ id: String) async throws {}
        func stopAll() async throws {}
        func kill(_ id: String, signal: String) async throws {}
        func delete(_ id: String, force: Bool) async throws { deleted.append(id) }
        func deleteAll(force: Bool) async throws {}
        func prune() async throws -> String { "" }
        func export(_ id: String, to outputPath: String) async throws {}
        func copy(from: String, to: String) async throws {}
    }

    private func container(_ id: String, state: String) -> Micropod_V1_Container {
        var c = Micropod_V1_Container()
        c.id = id
        c.state = state
        c.image = "alpine:3.20"
        return c
    }

    private func body() -> DockerCreateRequest {
        DockerCreateRequest(Image: "alpine:3.20")
    }

    /// Waits until `serving` has been listed `count` times. The hub lists,
    /// reconciles, then sleeps: once list `n + 1` has begun, list `n` has
    /// been reconciled. A failure bound: returns as soon as the lists have
    /// happened.
    private func awaitLists(_ serving: ScriptedContainers, _ count: Int) async {
        let deadline = ContinuousClock.now.advanced(by: .seconds(30))
        while ContinuousClock.now < deadline {
            if await serving.calls >= count { return }
            try? await Task.sleep(for: .milliseconds(10))
        }
        let calls = await serving.calls
        XCTFail("the hub listed \(calls) times, not \(count)")
    }

    /// Collect decoded events for up to `seconds` (AsyncStream iteration
    /// ends when the collector task is cancelled at the deadline).
    private func collect(
        _ stream: AsyncStream<Data>, seconds: Double
    ) async -> [DockerEvent] {
        let task = Task { () -> [DockerEvent] in
            var events: [DockerEvent] = []
            for await data in stream {
                if let event = try? JSONDecoder().decode(DockerEvent.self, from: data) {
                    events.append(event)
                }
            }
            return events
        }
        try? await Task.sleep(for: .seconds(seconds))
        task.cancel()
        return await task.value
    }

    /// Fast exit during an in-flight attach: first sighting is stopped with
    /// the veto up (deferred, exactly one create), then the attach clears
    /// and the next poll must emit exactly one die — never zero, never two.
    func testFastExitDuringAttachEmitsOneDie() async throws {
        let id = "fast-exit-1"
        let stopped = container(id, state: "stopped")
        // subscribe consumes [0], boot snapshot consumes [1], polls see [2+].
        let serving = ScriptedContainers([[], [], [stopped], [stopped], [stopped], [stopped]])
        let hub = EventsHub(containers: serving, interval: 0.01)
        let state = ShimState()
        await state.remember(id: id, name: id, request: body())
        await state.markStarted(id: id)
        await state.markAttachRunning(id: id)

        let (_, stream) = await hub.subscribe(filters: [:], state: state)
        let loop = Task { await hub.start(state: state) }
        defer { loop.cancel() }

        // Let polls run while vetoed (create emitted, die deferred), at
        // least one of them a sighting of the stopped container (list [2]).
        await awaitLists(serving, 4)
        // Attach clears: the very next polls must produce the die. Two
        // whole polls after it, however slowly load lets them run.
        await state.clearAttachRunning(id: id)
        let cleared = await serving.calls
        await awaitLists(serving, cleared + 3)
        loop.cancel()

        let events = await collect(stream, seconds: 0.03)
        let actions = events.map(\.Action)
        XCTAssertEqual(
            actions.filter { $0 == "create" }.count, 1,
            "exactly one create, got \(actions)")
        XCTAssertEqual(
            actions.filter { $0 == "die" }.count, 1,
            "exactly one die, got \(actions)")
        if let die = events.first(where: { $0.Action == "die" }) {
            XCTAssertEqual(die.Actor.ID, id)
        } else {
            XCTFail("missing die event")
        }
    }

    /// The CI flake behind testAutoRemoveDeletesOnStop /
    /// testRestartPolicyAlwaysRestartsAfterExplicitStop: the runtime reports
    /// a created-never-started container as "stopped", and a detached start
    /// that runs and exits between two polls leaves it "stopped" — identical
    /// sightings, no transition, so the die (and with it the AutoRemove reap
    /// and restart policy) was lost forever. A settled start with no handled
    /// exit must produce exactly one die, however many polls follow.
    /// castlemilk/micropod#62: `docker run -d --rm` failed every time. The
    /// shim marks a container started *before* the runtime start, and the
    /// runtime reports "stopped" until the start lands — so a poll in that
    /// window saw "stopped" + "started", took it for an exit, and the
    /// AutoRemove reap deleted the container out from under its own start.
    /// A start in flight is not an exit: no die, no delete, until it settles.
    func testDetachedStartInFlightIsNotAnExit() async throws {
        let id = "rm62-probe"
        let serving = LiveContainers(container(id, state: "stopped"))
        let hub = EventsHub(containers: serving, interval: 0.01)
        let state = ShimState()
        var request = body()
        request.HostConfig = DockerHostConfig(AutoRemove: true)
        await state.remember(id: id, name: id, request: request)

        let (_, stream) = await hub.subscribe(filters: [:], state: state)
        let loop = Task { await hub.start(state: state) }
        defer { loop.cancel() }

        // /start began: marked started, runtime start not yet returned —
        // every poll in this window sees "stopped".
        await state.markStarted(id: id)
        await state.beginStart(id: id)
        try? await Task.sleep(for: .milliseconds(60))
        // The runtime start returns: the container is running from here on.
        await serving.set(container(id, state: "running"))
        await state.noteStartSettled(id: id)
        await state.endStart(id: id)
        try? await Task.sleep(for: .milliseconds(60))
        loop.cancel()

        let actions = await collect(stream, seconds: 0.03).map(\.Action)
        let deleted = await serving.deleted
        XCTAssertFalse(actions.contains("die"), "a start in flight is not an exit, got \(actions)")
        XCTAssertTrue(deleted.isEmpty, "AutoRemove must not reap a container mid-start, deleted \(deleted)")
    }

    /// The race CI caught: a list fetched while the start was in flight, but
    /// reconciled after it settled, still reads the pre-start "stopped". The
    /// settled start + "stopped" looked like a run that had already exited.
    /// A snapshot older than the latest start never proves an exit.
    func testSnapshotOlderThanTheStartIsNotAnExit() async throws {
        let id = "rm62-race"
        let serving = LiveContainers(container(id, state: "stopped"))
        let hub = EventsHub(containers: serving, interval: 0.01)
        let state = ShimState()
        var request = body()
        request.HostConfig = DockerHostConfig(AutoRemove: true)
        await state.remember(id: id, name: id, request: request)

        let (_, stream) = await hub.subscribe(filters: [:], state: state)
        let loop = Task { await hub.start(state: state) }
        defer { loop.cancel() }
        try? await Task.sleep(for: .milliseconds(40))

        await state.markStarted(id: id)
        await state.beginStart(id: id)
        // The next list() captures "stopped" now but doesn't return yet.
        await serving.holdNextList()
        try? await Task.sleep(for: .milliseconds(40))
        // Start settles while that stale snapshot is still in flight.
        await serving.set(container(id, state: "running"))
        await state.noteStartSettled(id: id)
        await state.endStart(id: id)
        await serving.releaseHeldList()
        try? await Task.sleep(for: .milliseconds(60))
        loop.cancel()

        let actions = await collect(stream, seconds: 0.03).map(\.Action)
        let deleted = await serving.deleted
        XCTAssertFalse(actions.contains("die"), "a stale snapshot is not an exit, got \(actions)")
        XCTAssertTrue(deleted.isEmpty, "AutoRemove must not reap on a stale snapshot, deleted \(deleted)")
    }

    func testRunAndExitBetweenPollsStillEmitsOneDie() async throws {
        let id = "between-polls-1"
        let stopped = container(id, state: "stopped")
        let serving = ScriptedContainers([[], [], [stopped]])
        let hub = EventsHub(containers: serving, interval: 0.01)
        let state = ShimState()
        await state.remember(id: id, name: id, request: body())

        let (_, stream) = await hub.subscribe(filters: [:], state: state)
        let loop = Task { await hub.start(state: state) }
        defer { loop.cancel() }

        // Polls absorb the never-started "stopped" container: no die yet.
        // At least one of them sees it (list [2]).
        await awaitLists(serving, 4)
        // A detached /start the runtime accepted; the container ran and
        // exited before any poll caught it running. Two whole polls after it.
        await state.markStarted(id: id)
        await state.noteStartSettled(id: id)
        let started = await serving.calls
        await awaitLists(serving, started + 3)
        loop.cancel()

        let actions = await collect(stream, seconds: 0.03).map(\.Action)
        XCTAssertEqual(actions.filter { $0 == "die" }.count, 1, "exactly one die, got \(actions)")
    }

    /// Never-started container: absorbed silently, no die, no reap pressure.
    /// (hasEverStarted false, no attach veto → settle, no handleExit.)
    func testNeverStartedContainerEmitsNoDie() async throws {
        let id = "never-started-1"
        let stopped = container(id, state: "stopped")
        // subscribe consumes [0], boot snapshot [1], polls see [2+].
        let serving = ScriptedContainers([[], [], [stopped], [stopped]])
        let hub = EventsHub(containers: serving, interval: 0.01)
        let state = ShimState()
        // Remembered (shim-created) but never started, no attach.
        await state.remember(id: id, name: id, request: body())

        let (_, stream) = await hub.subscribe(filters: [:], state: state)
        let loop = Task { await hub.start(state: state) }
        defer { loop.cancel() }
        // Polls see the stopped container (list [2]) and settle it.
        await awaitLists(serving, 4)
        loop.cancel()

        let events = await collect(stream, seconds: 0.03)
        let actions = events.map(\.Action)
        XCTAssertEqual(actions.filter { $0 == "create" }.count, 1)
        XCTAssertTrue(
            actions.filter { $0 == "die" }.isEmpty,
            "never-started container must not die, got \(actions)")
    }

    /// Legacy subscribe-before-start flow: reseed records fake-created, then
    /// the run is missed entirely between polls (no running step) — the die
    /// must still fire exactly once via hasStarted.
    func testReseedFakeCreatedTransitionsFire() async throws {
        let id = "reseed-1"
        let created = container(id, state: "stopped")  // Apple reports created as stopped
        let stopped = container(id, state: "stopped")
        // subscribe sees [0]=created, boot snapshot [1]=created, polls see
        // stopped from [2] on (running phase missed entirely).
        let serving = ScriptedContainers([[created], [created], [stopped], [stopped], [stopped]])
        let hub = EventsHub(containers: serving, interval: 0.01)
        let state = ShimState()
        await state.remember(id: id, name: id, request: body())

        // Subscribe FIRST (snapshot absorbs created silently), then start,
        // before the hub's first poll: a loaded machine cannot let a poll
        // see "stopped" ahead of the start.
        let (_, stream) = await hub.subscribe(filters: [:], state: state)
        await state.markStarted(id: id)
        let loop = Task { await hub.start(state: state) }
        defer { loop.cancel() }
        // Polls see the stopped container (list [2]) after the start.
        await awaitLists(serving, 4)
        loop.cancel()

        let events = await collect(stream, seconds: 0.03)
        let actions = events.map(\.Action)
        XCTAssertEqual(actions.filter { $0 == "die" }.count, 1, "got \(actions)")
        // And no create: it was pre-existing at subscribe time.
        XCTAssertTrue(actions.filter { $0 == "create" }.isEmpty, "got \(actions)")
    }

    func testHandleExitUsesExitCodeRegistryAndEmitsRealExitCode() async throws {
        let id = "registry-exit-3"
        let exits = ExitCodeRegistry()
        await exits.track(id: id) {
            try? await Task.sleep(for: .milliseconds(25))
            return 3
        }
        let serving = ScriptedContainers([[]])
        let hub = EventsHub(containers: serving, exitCodes: exits)
        let state = ShimState()
        let (subscription, stream) = await hub.subscribe(filters: [:], state: state)
        await hub.reconcile([container(id, state: "running")], observedAt: Date(), state: state)
        await hub.reconcile([container(id, state: "stopped")], observedAt: Date(), state: state)

        let recorded = await state.exitCode(for: id)
        XCTAssertEqual(recorded, 3)

        var iterator = stream.makeAsyncIterator()
        var dieEvent: DockerEvent?
        for _ in 0..<3 {
            if let data = await iterator.next(),
                let decoded = try? JSONDecoder().decode(DockerEvent.self, from: data),
                decoded.Action == "die"
            {
                dieEvent = decoded
                break
            }
        }
        XCTAssertEqual(dieEvent?.Actor.Attributes["exitCode"], "3")
        await hub.unsubscribe(subscription)
    }

    func testHandleExitPreservesRecordedStateExitCodeInsteadOfOverwritingWithZero() async throws {
        let id = "attach-exit-3"
        let serving = ScriptedContainers([[]])
        let hub = EventsHub(containers: serving)
        let state = ShimState()
        await state.noteExit(id: id, code: 3)
        let (subscription, stream) = await hub.subscribe(filters: [:], state: state)
        await hub.reconcile([container(id, state: "running")], observedAt: Date(), state: state)
        await hub.reconcile([container(id, state: "stopped")], observedAt: Date(), state: state)

        let recorded = await state.exitCode(for: id)
        XCTAssertEqual(recorded, 3, "EventsHub must not overwrite an attached exit code with 0")

        var iterator = stream.makeAsyncIterator()
        var dieEvent: DockerEvent?
        for _ in 0..<3 {
            if let data = await iterator.next(),
                let decoded = try? JSONDecoder().decode(DockerEvent.self, from: data),
                decoded.Action == "die"
            {
                dieEvent = decoded
                break
            }
        }
        XCTAssertEqual(dieEvent?.Actor.Attributes["exitCode"], "3")
        await hub.unsubscribe(subscription)
    }

    func testHandleExitWithoutEvidenceRecordsUnknownInsteadOfFabricatingZero() async throws {
        let id = "no-exit-evidence"
        let serving = ScriptedContainers([[]])
        let hub = EventsHub(containers: serving)
        let state = ShimState()
        let (subscription, stream) = await hub.subscribe(filters: [:], state: state)
        await hub.reconcile([container(id, state: "running")], observedAt: Date(), state: state)
        await hub.reconcile([container(id, state: "stopped")], observedAt: Date(), state: state)

        let recordedCode = await state.exitCode(for: id)
        let recordedOutcome = await state.exitRecord(for: id)
        XCTAssertNil(recordedCode, "missing exit evidence must never fabricate exit code 0")
        XCTAssertEqual(recordedOutcome?.kind, .unknown)

        var iterator = stream.makeAsyncIterator()
        var dieEvent: DockerEvent?
        for _ in 0..<3 {
            if let data = await iterator.next(),
                let decoded = try? JSONDecoder().decode(DockerEvent.self, from: data),
                decoded.Action == "die"
            {
                dieEvent = decoded
                break
            }
        }
        XCTAssertEqual(dieEvent?.Actor.Attributes["exitCode"], "unknown")
        await hub.unsubscribe(subscription)
    }
}
