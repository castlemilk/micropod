import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// The native log follow loop without a live runtime: log sources are temp
/// files (the apiserver hands out regular-file fds too) and the running
/// state comes from a scripted probe.
///
/// Nothing here holds the loop to a wall-clock budget: a loaded CI rig
/// stretches every tick. Cadence is checked by counting ticks (`onTick`) and
/// by lower bounds between them, which a slow machine only makes longer.
final class NativeLogStreamerTests: XCTestCase {
    /// A failure bound, not a budget: `collect` returns as soon as its
    /// stream ends and `until` as soon as its condition holds.
    private static let bound: Duration = .seconds(120)

    func testPendingNewStartDoesNotEndLogsOnPreviousRunsExit() async throws {
        try append("backlog\n")
        let url = logURL!
        let id = "pending-log-\(UUID().uuidString)"
        let claims = ContainerLifecycleClaims.shared
        let acquired = await claims.claimIfIdle(id, kind: .starting)
        let claim = try XCTUnwrap(acquired)
        let exits = ExitCodeRegistry()
        await exits.track(id: id) { 0 }
        _ = await exits.await(id: id, timeout: Self.bound)
        let logs = NativeLogStreamer(
            sourceProvider: { _, _ in [try FileHandle(forReadingFrom: url)] },
            liveness: { _ in
                // If the old registry code incorrectly ends the follow,
                // this observation and the actual attempt's output are lost.
                await claims.finish(claim)
                try? Self.append("cf-steps: actual attempt output\n", to: url)
                return .stopped
            }, exitCodes: exits)
        do {
            let result = try await Self.collect(logs.stream(id: id))
            XCTAssertTrue(result.finished)
            XCTAssertEqual(result.lines, ["backlog", "cf-steps: actual attempt output"])
            await claims.finish(claim)
        } catch {
            await claims.finish(claim)
            throw error
        }
    }

    private var logURL: URL!

    override func setUpWithError() throws {
        logURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("native-log-\(UUID().uuidString).log")
        XCTAssertTrue(FileManager.default.createFile(atPath: logURL.path, contents: nil))
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: logURL)
    }

    /// Bytes the runtime writes between the last drain and the moment the
    /// follow loop observes the container stopped must still be delivered.
    func testFinalDrainCapturesLateBytes() async throws {
        try append("one\ntwo\n")
        let url = logURL!
        let probe = StateProbe(runningCalls: 2) {
            try? Self.append("tail\nno-newline", to: url)
        }

        let result = try await Self.collect(streamer(probe: probe).stream(id: "job"))

        XCTAssertTrue(result.finished, "the stream ends once the container is observed stopped")
        XCTAssertEqual(
            result.lines, ["one", "two", "tail", "no-newline"],
            "late bytes, including an unterminated final line, survive the stop")
        let calls = await probe.calls
        XCTAssertEqual(calls, 3)
    }

    /// Review focus: a container that stopped before the stream opened
    /// returns its full backlog and a clean end, not a hang or an error.
    func testStoppedBeforeStreamReturnsBacklogAndEnds() async throws {
        try append("first\nsecond\nthird\n")
        let probe = StateProbe(runningCalls: 0)
        let ticks = TickCounter()

        let result = try await Self.collect(
            streamer(probe: probe, onTick: { ticks.increment() }).stream(id: "job"))

        XCTAssertTrue(result.finished)
        XCTAssertEqual(result.lines, ["first", "second", "third"])
        let calls = await probe.calls
        XCTAssertEqual(calls, 1)
        XCTAssertEqual(
            ticks.value, 1,
            "the first state check is due immediately after the backlog: the first tick asks, and it ends there")
    }

    /// A recorded exit code is the stop signal: the stream ends even though
    /// the runtime still reports the container running.
    func testRegistryEntryEndsStream() async throws {
        try append("backlog\n")
        let url = logURL!
        let registry = ExitCodeRegistry()
        await registry.track(id: "job") {
            try await Task.sleep(for: .milliseconds(100))
            try Self.append("live\n", to: url)
            try await Task.sleep(for: .milliseconds(100))
            return 0
        }
        // The runtime reports the container running for good, so only the
        // registry entry can end the stream.
        let probe = StateProbe(runningCalls: .max)

        let result = try await Self.collect(streamer(probe: probe, exitCodes: registry).stream(id: "job"))

        XCTAssertTrue(result.finished, "the registry entry must end the stream")
        XCTAssertEqual(result.lines, ["backlog", "live"])
    }

    /// The recorded exit wakes the follow loop at once rather than at its
    /// next drain tick, and the lines written just before the exit are
    /// still delivered by the final drain.
    ///
    /// The tick is an hour, so a stream that ends at all was woken by the
    /// exit; and the container exits only once the follower is parked on
    /// the registry for that tick, so the exit has a tick to cut short.
    func testRecordedExitEndsStreamPromptlyWithLateLines() async throws {
        try append("backlog\n")
        let url = logURL!
        let registry = ExitCodeRegistry()
        let (exitNow, letItExit) = AsyncStream<Void>.makeStream()
        await registry.track(id: "job") {
            for await _ in exitNow { break }
            try Self.append("late-1\nlate-2\n", to: url)
            return 0
        }
        let probe = StateProbe(runningCalls: .max)
        let ticks = TickCounter()
        let logs = streamer(
            probe: probe, exitCodes: registry, drainTick: .seconds(3600), onTick: { ticks.increment() })
        let stream = logs.stream(id: "job")
        let following = Task { try await NativeLogStreamerTests.collect(stream) }

        try await until("the follower to park on the registry") { await registry.parkedCount(for: "job") == 1 }
        letItExit.yield()
        letItExit.finish()
        let result = try await following.value

        XCTAssertTrue(result.finished, "the exit signal, not the hour-long tick, ends the stream")
        XCTAssertEqual(result.lines, ["backlog", "late-1", "late-2"])
        XCTAssertEqual(ticks.value, 1, "one tick, cut short by the exit")
    }

    /// A registry entry without a code never wakes a parked tick, so the
    /// follow loop must fall back to the plain 80 ms tick for it rather than
    /// return from the registry at once and spin until the next state check.
    /// Each tick is held to a lower bound, which a loaded machine only
    /// lengthens; a spin puts its ticks microseconds apart.
    func testUnknownExitCodeEntryKeepsTheTickCadence() async throws {
        let registry = ExitCodeRegistry(ceiling: .milliseconds(20))
        await registry.track(id: "job") {
            try await Task.sleep(for: .seconds(60))
            return 0
        }
        let entry = await registry.await(id: "job", timeout: Self.bound)
        XCTAssertNotNil(entry)
        XCTAssertNil(entry?.exitCode, "the waiter aged out: an entry without a code")
        let probe = StateProbe(runningCalls: .max)
        let ticks = TickTimes()
        let ended = UpdateFlag(false)
        let logs = streamer(probe: probe, exitCodes: registry, onTick: { ticks.record() })
        let following = Task {
            for try await _ in logs.stream(id: "job") {}
            ended.value = true
        }
        defer { following.cancel() }

        try await until("four ticks") { ticks.instants.count >= 4 }
        XCTAssertFalse(ended.value, "the runtime still reports the container running")
        let instants = ticks.instants
        let gaps = zip(instants.dropFirst(), instants).map { $0 - $1 }
        XCTAssertTrue(
            gaps.allSatisfy { $0 >= .milliseconds(60) }, "each tick waits out the 80 ms tick, not a spin (\(gaps))")
    }

    /// An exit recorded before the stream opened ends it right after the
    /// backlog, without waiting a tick.
    func testExitRecordedBeforeStreamEndsWithoutATick() async throws {
        try append("only\n")
        let registry = ExitCodeRegistry()
        await registry.track(id: "job") { 0 }
        _ = await registry.await(id: "job", timeout: Self.bound)
        let probe = StateProbe(runningCalls: .max)
        let ticks = TickCounter()

        let result = try await Self.collect(
            streamer(probe: probe, exitCodes: registry, onTick: { ticks.increment() }).stream(id: "job"))

        XCTAssertTrue(result.finished)
        XCTAssertEqual(result.lines, ["only"])
        XCTAssertEqual(ticks.value, 0, "it ends right after the backlog, before the first tick")
        let calls = await probe.calls
        XCTAssertEqual(calls, 0, "the registry answers; the runtime is not asked")
    }

    /// An entry without an exit code (the waiter aged out or failed) says
    /// nothing about the container — the runtime state stays authoritative.
    func testUnknownExitCodeEntryDefersToRuntimeState() async throws {
        try append("line\n")
        let registry = ExitCodeRegistry(ceiling: .milliseconds(20))
        await registry.track(id: "job") {
            try await Task.sleep(for: .seconds(60))
            return 0
        }
        let entry = await registry.await(id: "job", timeout: Self.bound)
        XCTAssertNotNil(entry)
        XCTAssertNil(entry?.exitCode)
        let probe = StateProbe(runningCalls: 1)

        let result = try await Self.collect(streamer(probe: probe, exitCodes: registry).stream(id: "job"))

        XCTAssertTrue(result.finished)
        XCTAssertEqual(result.lines, ["line"])
        let calls = await probe.calls
        XCTAssertEqual(calls, 2, "the stream ends on the runtime's answer, not the unknown entry")
    }

    /// A quiet running container is not polled on every drain tick: state
    /// checks back off 250 ms → 500 ms → 1 s. The gaps between checks are
    /// lower bounds, which a loaded machine only lengthens; checks on every
    /// 80 ms tick would put them 80 ms apart.
    func testQuietStreamBacksOffStateChecks() async throws {
        let probe = StateProbe(runningCalls: .max)
        let ended = UpdateFlag(false)
        let logs = streamer(probe: probe)
        let following = Task {
            for try await _ in logs.stream(id: "job") {}
            ended.value = true
        }
        defer { following.cancel() }

        try await until("four state checks") { await probe.calls >= 4 }
        XCTAssertFalse(ended.value, "a running container keeps the stream open")
        let instants = await probe.instants
        let gaps = zip(instants.dropFirst(), instants).map { $0 - $1 }
        for (gap, interval) in zip(gaps, [250, 500, 1000]) {
            XCTAssertGreaterThanOrEqual(
                gap, .milliseconds(interval), "80 ms drain ticks must not each ask the runtime (gaps \(gaps))")
        }
    }

    /// Empty lines are dropped, and `tail` counts the lines delivered.
    func testTailCountsDeliveredLinesOnly() async throws {
        try append("a\n\nb\n\nc\n\n")
        let probe = StateProbe(runningCalls: 0)

        let result = try await Self.collect(streamer(probe: probe).stream(id: "job", tail: 2))

        XCTAssertTrue(result.finished)
        XCTAssertEqual(result.lines, ["b", "c"])
    }

    func testLargeBacklogIsDeliveredInOrderUnderBoundedBackpressure() async throws {
        let expected = (0..<5000).map { "line \($0): café 👩🏽‍💻" }
        try append(expected.joined(separator: "\n") + "\n")
        let probe = StateProbe(runningCalls: 0)
        let result = try await Self.collect(streamer(probe: probe).stream(id: "job"))
        XCTAssertTrue(result.finished)
        XCTAssertEqual(result.lines, expected, "a bounded queue must preserve the full CLI/MCP backlog")
    }

    func testPerformanceNativeLogBacklog() async throws {
        guard ProcessInfo.processInfo.environment["MICROPOD_PERF_BENCH"] == "1" else {
            throw XCTSkip("Set MICROPOD_PERF_BENCH=1 for opt-in native log throughput measurements")
        }
        let lineCount = 20_000
        let expected = (0..<lineCount).map { "line \($0): synthetic container output café 👩🏽‍💻" }
        try append(expected.joined(separator: "\n") + "\n")
        let probe = StateProbe(runningCalls: 0)
        let start = ContinuousClock.now
        let result = try await Self.collect(streamer(probe: probe).stream(id: "job"), timeout: .seconds(30))
        let elapsed = ContinuousClock.now - start
        let seconds = Double(elapsed.components.seconds) + Double(elapsed.components.attoseconds) / 1e18
        XCTAssertTrue(result.finished)
        XCTAssertEqual(result.lines, expected)
        let measurement: [String: Any] = [
            "kind": "nativeLogBacklog", "lines": lineCount, "durationMs": seconds * 1000,
            "linesPerSecond": Double(lineCount) / seconds, "deliveryQueueLines": 8,
            "readChunkBytes": 64 * 1024,
        ]
        let encoded = try JSONSerialization.data(withJSONObject: measurement, options: [.sortedKeys])
        print("MICROPOD_PERF " + String(decoding: encoded, as: UTF8.self))
    }

    func testTailOfLargeFileIncludesUnicodeAndUnterminatedFinalLine() async throws {
        try append((0..<20_000).map { "line \($0): café 👩🏽‍💻\n\n" }.joined() + "final 👩🏽‍💻")
        let probe = StateProbe(runningCalls: 0)
        let tail = try await streamer(probe: probe).tail(id: "job", lines: 3)
        XCTAssertEqual(tail.map(\.text), ["line 19998: café 👩🏽‍💻", "line 19999: café 👩🏽‍💻", "final 👩🏽‍💻"])
        let result = try await Self.collect(streamer(probe: probe).stream(id: "job", tail: 3))
        XCTAssertEqual(
            result.lines,
            ["line 19997: café 👩🏽‍💻", "line 19998: café 👩🏽‍💻", "line 19999: café 👩🏽‍💻", "final 👩🏽‍💻"])
    }

    func testNewlineFreeSourceFailsAtAnExplicitBoundedLimit() async throws {
        try append(String(repeating: "x", count: 2 * 1024 * 1024))
        let probe = StateProbe(runningCalls: 0)
        do {
            _ = try await Self.collect(streamer(probe: probe).stream(id: "job"))
            XCTFail("Expected an explicit oversized-line error")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("1 MiB delivery limit"), "\(error)")
        }
    }

    /// Review focus: `stopping` is still live. The runtime enters it before
    /// the graceful stop waits for the process, so ending the stream there
    /// would drop the shutdown output of a cancelled container.
    func testIsLiveTreatsRunningAndStoppingAsLive() {
        XCTAssertTrue(NativeLogStreamer.isLive(state: "running"))
        XCTAssertTrue(
            NativeLogStreamer.isLive(state: "stopping"),
            "the process may still be writing while the runtime stops it")
        XCTAssertFalse(NativeLogStreamer.isLive(state: "stopped"))
        XCTAssertTrue(NativeLogStreamer.isLive(state: "created"))
        XCTAssertTrue(NativeLogStreamer.isLive(state: "creating"))
        XCTAssertTrue(NativeLogStreamer.isLive(state: "starting"))
        XCTAssertFalse(NativeLogStreamer.isLive(state: "unknown"))
        XCTAssertFalse(NativeLogStreamer.isLive(state: ""))
    }

    func testStateCheckScheduleBacksOffAndResetsOnBytes() {
        let start = ContinuousClock.now
        var schedule = NativeLogStreamer.StateCheckSchedule(now: start)
        XCTAssertTrue(schedule.isDue(at: start), "a stopped container ends right after its backlog")

        schedule.stillRunning(at: start)
        XCTAssertFalse(schedule.isDue(at: start + .milliseconds(249)))
        XCTAssertTrue(schedule.isDue(at: start + .milliseconds(250)))

        var now = start + .milliseconds(250)
        for expected in [500, 1000, 1000] {
            schedule.stillRunning(at: now)
            XCTAssertFalse(schedule.isDue(at: now + .milliseconds(expected - 1)))
            XCTAssertTrue(schedule.isDue(at: now + .milliseconds(expected)))
            now += .milliseconds(expected)
        }

        schedule.sawBytes(at: now)
        XCTAssertFalse(schedule.isDue(at: now + .milliseconds(249)))
        XCTAssertTrue(schedule.isDue(at: now + .milliseconds(250)), "bytes reset the backoff")
        schedule.stillRunning(at: now + .milliseconds(250))
        XCTAssertTrue(schedule.isDue(at: now + .milliseconds(750)))
    }

    /// A runtime that fails to answer (a busy apiserver) is not a stop
    /// signal: the stream keeps following through unknown answers and
    /// still delivers what the container writes after them.
    func testUnknownLivenessKeepsFollowing() async throws {
        let url = logURL!
        try append("before\n")
        let answers = LivenessScript([.unknown, .unknown, .unknown, .live], then: .stopped) {
            try? Self.append("after\n", to: url)
        }
        let streamer = NativeLogStreamer(
            sourceProvider: { _, _ in [try FileHandle(forReadingFrom: url)] },
            liveness: { _ in await answers.next() })
        let result = try await Self.collect(streamer.stream(id: "job"))
        XCTAssertTrue(result.finished, "the stream must end once the runtime says stopped")
        XCTAssertEqual(result.lines, ["before", "after"])
    }

    /// A runtime that stays silent fails the stream: a clean end would
    /// claim every line was sent while the container may still be writing.
    func testPersistentUnknownLivenessFailsTheStream() async throws {
        try append("only\n")
        let url = logURL!
        let streamer = NativeLogStreamer(
            sourceProvider: { _, _ in [try FileHandle(forReadingFrom: url)] },
            liveness: { _ in .unknown },
            unknownLivenessLimit: .milliseconds(300))
        var lines: [String] = []
        do {
            for try await line in streamer.stream(id: "job") { lines.append(line.text) }
            XCTFail("a stream whose liveness is never known must not end cleanly")
        } catch {
            XCTAssertTrue("\(error)".contains("has not answered"), "error = \(error)")
        }
        XCTAssertEqual(lines, ["only"])
    }

    // MARK: - Helpers

    private func streamer(
        probe: StateProbe, exitCodes: ExitCodeRegistry? = nil, url: URL? = nil,
        drainTick: Duration = NativeLogStreamer.defaultDrainTick, onTick: @escaping @Sendable () -> Void = {}
    ) -> NativeLogStreamer {
        let url = url ?? logURL!
        return NativeLogStreamer(
            sourceProvider: { _, _ in [try FileHandle(forReadingFrom: url)] },
            isLive: { _ in await probe.isLive() },
            exitCodes: exitCodes,
            drainTick: drainTick,
            onTick: onTick)
    }

    /// Polls until `condition` holds, failing after ``bound``.
    private func until(_ what: String, _ condition: () async -> Bool) async throws {
        let deadline = ContinuousClock.now + Self.bound
        while !(await condition()) {
            guard ContinuousClock.now < deadline else { return XCTFail("timed out waiting for \(what)") }
            try await Task.sleep(for: .milliseconds(10))
        }
    }

    private func append(_ text: String) throws {
        try Self.append(text, to: logURL)
    }

    private static func append(_ text: String, to url: URL) throws {
        let handle = try FileHandle(forWritingTo: url)
        defer { try? handle.close() }
        try handle.seekToEnd()
        try handle.write(contentsOf: Data(text.utf8))
    }

    /// Consumes `stream` until it finishes on its own or `timeout` elapses;
    /// `finished` is false when the timeout cut it off.
    private static func collect(
        _ stream: AsyncThrowingStream<LogLine, Error>, timeout: Duration = NativeLogStreamerTests.bound
    ) async throws -> (lines: [String], finished: Bool) {
        let sink = LineSink()
        let finished = try await withThrowingTaskGroup(of: Bool.self) { group in
            group.addTask {
                for try await line in stream { await sink.append(line.text) }
                return true
            }
            group.addTask {
                try? await Task.sleep(for: timeout)
                return false
            }
            let first = try await group.next() ?? false
            group.cancelAll()
            return first
        }
        return (await sink.lines, finished)
    }
}

/// Scripted runtime state: the first `runningCalls` checks answer running;
/// the next runs `beforeStop` (once), then every check answers stopped.
private actor StateProbe {
    private let runningCalls: Int
    private var beforeStop: (@Sendable () -> Void)?
    private(set) var calls = 0
    /// When each check was asked.
    private(set) var instants: [ContinuousClock.Instant] = []

    init(runningCalls: Int, beforeStop: (@Sendable () -> Void)? = nil) {
        self.runningCalls = runningCalls
        self.beforeStop = beforeStop
    }

    func isLive() -> Bool {
        calls += 1
        instants.append(.now)
        if calls <= runningCalls { return true }
        beforeStop?()
        beforeStop = nil
        return false
    }
}

/// Scripted liveness answers; `beforeStop` runs once before the first
/// `then` answer, so bytes it writes land before the final drain.
private actor LivenessScript {
    private var answers: [NativeLogStreamer.Liveness]
    private let then: NativeLogStreamer.Liveness
    private var beforeStop: (@Sendable () -> Void)?

    init(
        _ answers: [NativeLogStreamer.Liveness], then: NativeLogStreamer.Liveness,
        beforeStop: (@Sendable () -> Void)? = nil
    ) {
        self.answers = answers
        self.then = then
        self.beforeStop = beforeStop
    }

    func next() -> NativeLogStreamer.Liveness {
        if !answers.isEmpty { return answers.removeFirst() }
        beforeStop?()
        beforeStop = nil
        return then
    }
}

private actor LineSink {
    private(set) var lines: [String] = []
    func append(_ line: String) { lines.append(line) }
}

/// Counts follow-loop ticks from the streamer's synchronous tick hook.
private final class TickCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0

    var value: Int { lock.withLock { count } }
    func increment() { lock.withLock { count += 1 } }
}

/// When each follow-loop tick ran, from the streamer's tick hook.
private final class TickTimes: @unchecked Sendable {
    private let lock = NSLock()
    private var seen: [ContinuousClock.Instant] = []

    var instants: [ContinuousClock.Instant] { lock.withLock { seen } }
    func record() { lock.withLock { seen.append(.now) } }
}
