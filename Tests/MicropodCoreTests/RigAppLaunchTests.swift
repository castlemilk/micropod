import Darwin
import Foundation
import XCTest

@testable import MicropodCore

/// The clock a scripted launch runs on: it stands still except when the
/// launcher sleeps between polls, which moves it on by exactly that sleep.
/// Every time a scripted app keys off (when it exits, appears, answers or
/// lets go of a lock) is then a point on the launcher's own timeline, so a
/// busy machine cannot make the launcher miss a state it is scripted to see.
private final class ManualClock: @unchecked Sendable {
    private let lock = NSLock()
    private var current = ContinuousClock.now

    var now: ContinuousClock.Instant { lock.withLock { current } }

    func sleep(_ duration: Duration) async throws {
        try Task.checkCancellation()
        lock.withLock { current = current.advanced(by: duration) }
        await Task.yield()
    }
}

/// An app whose launches are scripted: each `open` starts a process that
/// behaves as the next entry, seen through a fake process table, control
/// socket and output log.
private final class ScriptedApp: @unchecked Sendable {
    enum Behaviour {
        /// Runs, then exits this long after its launch, having written `said`.
        case exits(after: Duration, said: String?)
        /// Runs and never opens its control socket.
        case hangs(said: String?)
        /// Opens its control socket this long after its launch.
        case answers(after: Duration)
        /// Never appears in the process table.
        case neverRuns
        /// Appears in the process table only this long after its launch,
        /// takes the single-instance lock then, and answers on its control
        /// socket this long after its launch.
        case late(appears: Duration, answers: Duration)
    }

    private let lock = NSLock()
    private var script: [Behaviour]
    private var launched: [(start: ContinuousClock.Instant, behaviour: Behaviour, pid: Int32)] = []
    let main: String
    let log: URL
    let clock: ManualClock

    init(main: String, log: URL, script: [Behaviour], clock: ManualClock) {
        self.main = main
        self.log = log
        self.script = script
        self.clock = clock
    }

    var opens: Int { lock.withLock { launched.count } }
    /// The log each `open` was given.
    private(set) var logs: [URL?] = []

    func open(_ app: URL, _ output: URL?) async -> (status: Int32, output: String) {
        let behaviour: Behaviour = lock.withLock {
            let next = script.isEmpty ? .neverRuns : script.removeFirst()
            launched.append((clock.now, next, Int32(1000 + launched.count)))
            logs.append(output)
            return next
        }
        let said: String? =
            switch behaviour {
            case .exits(_, let said), .hangs(let said): said
            default: nil
            }
        if let said, let output {
            if !FileManager.default.fileExists(atPath: output.path) {
                FileManager.default.createFile(atPath: output.path, contents: nil)
            }
            let handle = try? FileHandle(forWritingTo: output)
            _ = try? handle?.seekToEnd()
            try? handle?.write(contentsOf: Data((said + "\n").utf8))
            try? handle?.close()
        }
        return (0, "")
    }

    private func alive(_ launch: (start: ContinuousClock.Instant, behaviour: Behaviour, pid: Int32)) -> Bool {
        switch launch.behaviour {
        case .exits(let after, _): clock.now - launch.start < after
        case .hangs, .answers: true
        case .neverRuns: false
        case .late(let appears, _): clock.now - launch.start >= appears
        }
    }

    /// The single-instance lock: held by the first process that answers.
    func lockState(_: URL) -> AppInstanceLock.State {
        lock.withLock {
            for launch in launched where alive(launch) {
                switch launch.behaviour {
                case .answers, .late: return .held(pid: launch.pid)
                default: continue
                }
            }
            return .free
        }
    }

    func table() -> [(pid: Int32, path: String)] {
        lock.withLock { launched.filter(alive).map { ($0.pid, main) } }
    }

    func accepts(_ socket: String) -> Bool {
        lock.withLock {
            launched.contains {
                switch $0.behaviour {
                case .answers(let after): clock.now - $0.start >= after
                case .late(_, let answers): alive($0) && clock.now - $0.start >= answers
                default: false
                }
            }
        }
    }
}

final class RigAppLaunchTests: XCTestCase {
    private var home: URL!
    private var app: URL!
    /// Every launcher of a test, and its scripted app, run on this clock.
    private let clock = ManualClock()

    override func setUpWithError() throws {
        home = FileManager.default.temporaryDirectory.appendingPathComponent("mp-launch-" + UUID().uuidString.prefix(8))
        app = home.appendingPathComponent("Applications/Micropod.app")
        let contents = app.appendingPathComponent("Contents/MacOS")
        try FileManager.default.createDirectory(at: contents, withIntermediateDirectories: true)
        try PropertyListSerialization.data(
            fromPropertyList: ["CFBundleExecutable": "Micropod", LaunchOutput.infoKey: true], format: .xml, options: 0
        ).write(to: app.appendingPathComponent("Contents/Info.plist"))
        FileManager.default.createFile(atPath: contents.appendingPathComponent("Micropod").path, contents: Data())
    }

    override func tearDownWithError() throws { try? FileManager.default.removeItem(at: home) }

    private func launcher(
        _ script: [ScriptedApp.Behaviour],
        lock: @escaping @Sendable (URL) -> AppInstanceLock.State = {
            _ in .free
        }
    ) -> (RigAppProcesses, ScriptedApp) {
        let log = home.appendingPathComponent("app.log")
        let scripted = ScriptedApp(
            main: RigAppProcesses.mainExecutable(app), log: log, script: script, clock: clock)
        var processes = RigAppProcesses(outputLog: log, home: home)
        processes.open = { await scripted.open($0, $1) }
        processes.processTable = { scripted.table() }
        processes.socketAccepts = { scripted.accepts($0) }
        processes.instanceLock = lock
        processes.quarantined = { _ in false }
        processes.now = { [clock] in clock.now }
        processes.sleep = { [clock] in try await clock.sleep($0) }
        processes.readyTimeout = .milliseconds(600)
        processes.appearTimeout = .milliseconds(300)
        processes.lockTimeout = .milliseconds(300)
        processes.poll = .milliseconds(10)
        return (processes, scripted)
    }

    private let secondInstance = "micropod: another Micropod app is running for this user (pid 812); showing it instead"
    private let socket = "/nonexistent/app-control.sock"

    private func failure(_ body: () async throws -> String) async -> RigAppLaunchFailure? {
        do {
            let happened = try await body()
            XCTFail("reported as launched: \(happened)")
            return nil
        } catch let failure as RigAppLaunchFailure {
            return failure
        } catch {
            XCTFail("not a launch failure: \(error)")
            return nil
        }
    }

    /// The seconds `pattern`'s one group reads in `text`.
    private func seconds(in text: String, _ pattern: String, file: StaticString = #filePath, line: UInt = #line)
        throws -> Double
    {
        let expression = try NSRegularExpression(pattern: pattern)
        let match = try XCTUnwrap(
            expression.firstMatch(in: text, range: NSRange(text.startIndex..., in: text)), text, file: file,
            line: line)
        let group = try XCTUnwrap(Range(match.range(at: 1), in: text), file: file, line: line)
        return try XCTUnwrap(Double(text[group]), file: file, line: line)
    }

    /// What is reported beyond the Mac is in closed words: no output of the
    /// app, no path, no "; ".
    private func assertReportable(_ text: String, file: StaticString = #filePath, line: UInt = #line) {
        XCTAssertFalse(text.contains("; "), text, file: file, line: line)
        XCTAssertFalse(
            text.contains("~/") || text.contains("/Users/") || text.contains(home.path), text, file: file, line: line)
        XCTAssertFalse(text.contains("micropod:"), "the app's output: \(text)", file: file, line: line)
    }

    /// The app exits at launch, twice: one relaunch, then the launch fails.
    /// The reported text says what happened in closed words; what the app
    /// wrote stays in the detail, on this Mac.
    func testAnAppThatExitsAtLaunchIsLaunchedOnceMoreThenReported() async throws {
        let (processes, scripted) = launcher([
            .exits(after: .milliseconds(50), said: secondInstance),
            .exits(after: .milliseconds(50), said: secondInstance),
        ])
        let failureFound = await failure { try await processes.launch(app, controlSocket: socket, budget: .seconds(5)) }
        let failure = try XCTUnwrap(failureFound)
        XCTAssertTrue(failure.reported.hasPrefix("The app exited"), failure.reported)
        XCTAssertTrue(failure.reported.contains(". Launched again, it exited"), failure.reported)
        XCTAssertTrue(failure.reported.hasSuffix("What it wrote is kept on the rig: micropod update status shows it."))
        XCTAssertEqual(failure.errorDescription, failure.reported)
        assertReportable(failure.reported)
        XCTAssertTrue(
            failure.detail.hasPrefix("~/Applications/Micropod.app started")
                || failure.detail.hasPrefix("~/Applications/Micropod.app exited"), failure.detail)
        XCTAssertTrue(failure.detail.contains("it wrote: " + secondInstance), failure.detail)
        XCTAssertTrue(failure.detail.contains("; relaunched: exited"), failure.detail)
        XCTAssertFalse(failure.detail.contains(home.path), failure.detail)
        XCTAssertEqual(scripted.opens, 2, "launched once more, and no more")
    }

    /// The app runs and never opens its control socket: reported as such
    /// after readyTimeout, and not launched again (it still runs).
    func testAnAppThatNeverOpensItsSocketIsReportedAfterTheBound() async throws {
        let (processes, scripted) = launcher([.hangs(said: "micropod: waiting for the store")])
        let start = clock.now
        let failureFound = await failure { try await processes.launch(app, controlSocket: socket, budget: .seconds(5)) }
        let failure = try XCTUnwrap(failureFound)
        // At least readyTimeout (0.6 s) on the launcher's clock.
        XCTAssertGreaterThanOrEqual(
            try seconds(in: failure.reported, #"ran (\d+\.\d) s without opening its control socket"#), 0.6)
        assertReportable(failure.reported)
        XCTAssertTrue(failure.detail.contains("it wrote: micropod: waiting for the store"), failure.detail)
        XCTAssertFalse(failure.reported.contains("Launched again"), failure.reported)
        XCTAssertGreaterThanOrEqual(clock.now - start, .milliseconds(600))
        XCTAssertEqual(scripted.opens, 1)
    }

    /// A launch as a whole keeps to its budget: the usual failure, no
    /// control socket, waits no longer than it.
    func testALaunchKeepsToItsBudget() async throws {
        var (processes, scripted) = launcher([.hangs(said: nil)])
        processes.readyTimeout = .seconds(30)
        let start = clock.now
        let failureFound = await failure {
            try await processes.launch(app, controlSocket: socket, budget: .milliseconds(400))
        }
        let failure = try XCTUnwrap(failureFound)
        // On the launcher's clock: a launch that waited out readyTimeout
        // instead of its budget would have taken 30 s.
        XCTAssertLessThan(clock.now - start, .seconds(2))
        XCTAssertTrue(failure.reported.contains("without opening its control socket"), failure.reported)
        XCTAssertEqual(scripted.opens, 1)
    }

    private func slowLauncher(_ script: [ScriptedApp.Behaviour]) -> (RigAppProcesses, ScriptedApp) {
        let log = home.appendingPathComponent("app.log")
        let scripted = ScriptedApp(
            main: RigAppProcesses.mainExecutable(app), log: log, script: script, clock: clock)
        var processes = RigAppProcesses(outputLog: log, home: home)
        processes.open = { await scripted.open($0, $1) }
        processes.processTable = { scripted.table() }
        processes.socketAccepts = { scripted.accepts($0) }
        processes.instanceLock = { scripted.lockState($0) }
        processes.quarantined = { _ in false }
        processes.now = { [clock] in clock.now }
        processes.sleep = { [clock] in try await clock.sleep($0) }
        processes.readyTimeout = .milliseconds(2000)
        processes.appearTimeout = .milliseconds(300)
        processes.lockTimeout = .milliseconds(2000)
        processes.poll = .milliseconds(10)
        return (processes, scripted)
    }

    /// The first launch is slow to appear (unseen within appearTimeout), the
    /// second is opened and exits (the first took the lock meanwhile) before
    /// the first answers: the launcher waits on the first, and the app is
    /// up, not a failure.
    func testASlowFirstInstanceThatComesUpIsNotAFailure() async throws {
        let (processes, scripted) = slowLauncher([
            .late(appears: .milliseconds(600), answers: .milliseconds(1100)),
            .exits(after: .milliseconds(400), said: secondInstance),
        ])
        let happened = try await processes.launch(app, controlSocket: socket, budget: .seconds(5))
        XCTAssertTrue(happened.contains("was not seen running within"), happened)
        XCTAssertTrue(happened.contains("relaunched: opened its control socket"), happened)
        XCTAssertEqual(scripted.opens, 2)
    }

    /// The slow first instance holds the single-instance lock by the time the
    /// second launch would wait for it: it is waited on, not launched again,
    /// and not taken for a stuck lock.
    func testAnInstanceOfTheAppThatHoldsTheLockIsWaitedOn() async throws {
        let (slow, scripted) = slowLauncher([.late(appears: .milliseconds(400), answers: .milliseconds(700))])
        var processes = slow
        // The lock is taken a moment before the process shows in the table.
        processes.instanceLock = { url in
            let state = scripted.lockState(url)
            return state == .free && scripted.opens > 0 ? .held(pid: 4242) : state
        }
        let happened = try await processes.launch(app, controlSocket: socket, budget: .seconds(5))
        XCTAssertTrue(happened.contains("holds its single-instance lock: waiting for it"), happened)
        XCTAssertEqual(scripted.opens, 1, "no second instance")
    }

    /// Before a launch is called failed, an instance of the bundle that holds
    /// the lock (or none does) and answers counts as the app being up: here
    /// one is up from the moment the second launch's exit is seen.
    func testAnInstanceThatAnswersWhenTheLaunchEndsIsNotAFailure() async throws {
        final class Other: @unchecked Sendable {
            private let lock = NSLock()
            private var up = false
            func raise() { lock.withLock { up = true } }
            var isUp: Bool { lock.withLock { up } }
        }
        let other = Other()
        let (base, scripted) = launcher([
            .exits(after: .milliseconds(50), said: nil), .exits(after: .milliseconds(50), said: nil),
        ])
        var processes = base
        let main = RigAppProcesses.mainExecutable(app)
        processes.processTable = {
            let table = scripted.table()
            if scripted.opens == 2, !table.contains(where: { $0.pid == 1001 }) { other.raise() }
            return table + (other.isUp ? [(pid: Int32(2000), path: main)] : [])
        }
        processes.socketAccepts = { _ in other.isUp }
        let happened = try await processes.launch(app, controlSocket: socket, budget: .seconds(5))
        XCTAssertTrue(happened.contains("answers on its control socket after all"), happened)
        XCTAssertEqual(scripted.opens, 2)
    }

    /// A quarantined bundle is named when its launch fails: LaunchServices
    /// holds its first launch for a confirmation nobody gives on a rig.
    func testAQuarantinedBundleIsNamedWhenItsLaunchFails() async throws {
        var (processes, _) = launcher([.hangs(said: nil)])
        processes.quarantined = { _ in true }
        let failureFound = await failure { try await processes.launch(app, controlSocket: socket, budget: .seconds(5)) }
        let failure = try XCTUnwrap(failureFound)
        XCTAssertTrue(failure.reported.contains("Its bundle carries com.apple.quarantine."), failure.reported)
        let (plain, _) = launcher([.hangs(said: nil)])
        let otherFound = await self.failure { try await plain.launch(app, controlSocket: socket, budget: .seconds(5)) }
        let other = try XCTUnwrap(otherFound)
        XCTAssertFalse(other.reported.contains("quarantine"), other.reported)
    }

    /// An app that exits once and then comes up on the relaunch is launched.
    func testAnAppThatExitsOnceComesUpOnItsRelaunch() async throws {
        let (processes, scripted) = launcher([
            .exits(after: .milliseconds(30), said: nil), .answers(after: .milliseconds(30)),
        ])
        let happened = try await processes.launch(app, controlSocket: socket, budget: .seconds(5))
        XCTAssertTrue(happened.hasPrefix("~/Applications/Micropod.app exited"), happened)
        XCTAssertTrue(happened.contains("; relaunched: opened its control socket"), happened)
        XCTAssertEqual(scripted.opens, 2)
    }

    /// An app never seen in the process table counts as gone: relaunched once.
    func testAnAppNeverSeenRunningIsLaunchedOnceMore() async throws {
        let (processes, scripted) = launcher([.neverRuns, .neverRuns])
        let failureFound = await failure { try await processes.launch(app, controlSocket: socket, budget: .seconds(5)) }
        let failure = try XCTUnwrap(failureFound)
        XCTAssertGreaterThanOrEqual(
            try seconds(in: failure.reported, #"was not seen running within (\d+\.\d) s of its launch"#), 0.3)
        XCTAssertEqual(scripted.opens, 2)
    }

    /// The stopped app's single-instance lock: a launch waits for it, and,
    /// held on, names the holder on this Mac and launches nothing (that
    /// launch would only show the holder and exit).
    func testALaunchWaitsForTheStoppedAppsSingleInstanceLock() async throws {
        // Released 0.1 s into the launch on the launcher's own clock. (On the
        // wall clock a launch that started late on a loaded machine found
        // the lock already free, and so had nothing to wait for.)
        let releasedAt = clock.now + .milliseconds(100)
        let (waiting, scripted) = launcher(
            [.answers(after: .milliseconds(20))],
            lock: { [clock] _ in clock.now < releasedAt ? .held(pid: 4242) : .free })
        let happened = try await waiting.launch(app, controlSocket: socket, budget: .seconds(5))
        XCTAssertTrue(happened.contains("for the stopped app's single-instance lock"), happened)
        XCTAssertEqual(scripted.opens, 1)

        let (held, never) = launcher([.answers(after: .zero)], lock: { _ in .held(pid: 4242) })
        let failureFound = await failure { try await held.launch(app, controlSocket: socket, budget: .seconds(5)) }
        let failure = try XCTUnwrap(failureFound)
        XCTAssertTrue(failure.reported.contains("single-instance lock held by another process"), failure.reported)
        assertReportable(failure.reported)
        XCTAssertTrue(failure.detail.contains("held by pid 4242"), failure.detail)
        XCTAssertEqual(never.opens, 0)
    }

    /// A running app that already answers is not launched again.
    func testARunningAppThatAnswersIsNotLaunchedAgain() async throws {
        let (processes, scripted) = launcher([.answers(after: .zero)])
        _ = await scripted.open(app, nil)
        let happened = try await processes.launch(app, controlSocket: socket, budget: .seconds(5))
        XCTAssertTrue(happened.contains("was running and accepting on its control socket"), happened)
        XCTAssertEqual(scripted.opens, 1)
    }

    /// `open -g -n`, the app's stdout and stderr to the log with the
    /// variable that makes the app let go of it once up; and only for a
    /// bundle that declares it does.
    func testTheAppsOutputIsKeptOnlyUntilItIsUpAndOnlyForABundleThatSaysSo() async throws {
        let log = URL(fileURLWithPath: "/tmp/rig-upgrade/app.log")
        XCTAssertEqual(
            RigAppProcesses.openArguments(URL(fileURLWithPath: "/Applications/Micropod.app"), log: log),
            [
                "-g", "-n", "--stdout", log.path, "--stderr", log.path, "--env",
                "MICROPOD_APP_OUTPUT=until-control-socket", "/Applications/Micropod.app",
            ])
        XCTAssertEqual(
            RigAppProcesses.openArguments(URL(fileURLWithPath: "/Applications/Micropod.app"), log: nil),
            ["-g", "-n", "/Applications/Micropod.app"])
        XCTAssertTrue(RigAppProcesses.boundsItsOutput(app))

        let (bounded, keeps) = launcher([.answers(after: .zero)])
        _ = try await bounded.launch(app, controlSocket: socket, budget: .seconds(5))
        XCTAssertEqual(keeps.logs, [home.appendingPathComponent("app.log")])

        try PropertyListSerialization.data(
            fromPropertyList: ["CFBundleExecutable": "Micropod"], format: .xml, options: 0
        ).write(to: app.appendingPathComponent("Contents/Info.plist"))
        XCTAssertFalse(RigAppProcesses.boundsItsOutput(app))
        let (older, discards) = launcher([.answers(after: .zero)])
        _ = try await older.launch(app, controlSocket: socket, budget: .seconds(5))
        XCTAssertEqual(discards.logs, [nil], "an older release would write to the log for as long as it runs")
    }

    /// The app lets go of the launch log once up, when the launcher asked.
    func testTheAppReleasesItsLaunchOutputOnlyWhenAsked() throws {
        var fds: [Int32] = [0, 0]
        XCTAssertEqual(pipe(&fds), 0)
        defer { close(fds[0]) }
        let writer = dup(fds[1])
        close(fds[1])
        XCTAssertFalse(LaunchOutput.release(environment: [:], descriptors: [writer]))
        XCTAssertEqual(write(writer, "kept\n", 5), 5)
        XCTAssertTrue(
            LaunchOutput.release(
                environment: [LaunchOutput.environmentKey: LaunchOutput.untilControlSocket], descriptors: [writer]))
        XCTAssertEqual(write(writer, "dropped\n", 8), 8)
        close(writer)
        var buffer = [UInt8](repeating: 0, count: 64)
        let n = read(fds[0], &buffer, buffer.count)
        XCTAssertEqual(String(decoding: buffer[..<max(n, 0)], as: UTF8.self), "kept\n")
    }

    // MARK: The single-instance lock

    func testTheInstanceLockIsReadWithoutTakingIt() throws {
        let url = AppInstanceLock.url(home: home)
        XCTAssertEqual(AppInstanceLock.state(at: url), .free, "no lock file")
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let fd = open(url.path, O_RDWR | O_CREAT | O_CLOEXEC, 0o600)
        XCTAssertGreaterThanOrEqual(fd, 0)
        defer { close(fd) }
        XCTAssertEqual(AppInstanceLock.state(at: url), .free, "a file nobody holds")
        XCTAssertEqual(flock(fd, LOCK_EX | LOCK_NB), 0)
        _ = "4242\n".withCString { pwrite(fd, $0, strlen($0), 0) }
        XCTAssertEqual(AppInstanceLock.state(at: url), .held(pid: 4242))
        XCTAssertEqual(AppInstanceLock.state(at: url), .held(pid: 4242), "reading it never takes it")
        flock(fd, LOCK_UN)
        XCTAssertEqual(AppInstanceLock.state(at: url), .free)
    }

    // MARK: What a rig reports

    func testReportedTextIsOneLineHomeRelativeAndBounded() {
        let home = "/Users/rig"
        XCTAssertEqual(
            RigReportText.report(
                "/Users/rig/micropod/share-cache/socket does not accept;\n no control socket at "
                    + "/Users/rig/.micropod/app-control.sock (/Users/rigby/x, /System/Volumes/Data/Users/rig/y)",
                home: home),
            "At ~/micropod/share-cache/socket does not accept. no control socket at ~/.micropod/app-control.sock "
                + "(/Users/rigby/x, ~/y)")
        let long = RigReportText.report(String(repeating: "é", count: 400), home: home)
        XCTAssertLessThanOrEqual(long.utf8.count, RigReportText.limit)
        XCTAssertTrue(long.hasSuffix("…"))
    }
}

/// What the launch of the app came to reaches the journal and `update
/// status`: on success, and as the reason of the rollback it caused.
final class RigUpgradeAppLaunchJournalTests: XCTestCase {
    func testTheAppsLaunchIsRecordedWithTheUpgrade() async throws {
        let fixture = try RigFixture()
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let journal = try await fixture.engine.run()
        XCTAssertEqual(journal.phase, .completed, journal.reason ?? "")
        let launch = try XCTUnwrap(journal.appLaunch)
        XCTAssertTrue(launch.contains(" 0.14.1: Micropod.app opened its control socket"), launch)
        XCTAssertEqual(fixture.app.controlSockets.get(), [fixture.options.appControlSocket])
    }

    /// The incident: the target app started and exited, twice. The upgrade
    /// rolls back with that as its reason, in closed words; what the app
    /// wrote stays in the journal's appLaunch, on this Mac.
    func testAnAppThatExitsAtLaunchRollsBackWithWhatHappened() async throws {
        let fixture = try RigFixture()
        let said = "micropod: another Micropod app is running for this user (pid 812); showing it instead"
        let reported =
            "The app exited 1.9 s after its launch. Launched again, it exited 2.0 s after its launch. What it "
            + "wrote is kept on the rig: micropod update status shows it."
        fixture.app.launchFailure.update {
            $0 = { bytes in
                bytes.contains("0.14.1")
                    ? RigAppLaunchFailure(
                        reported: reported,
                        detail: "~/Applications/Micropod.app exited 1.9 s after its launch; it wrote: " + said)
                    : nil
            }
        }
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let journal = try await fixture.engine.run()
        fixture.assertRestored(journal)
        XCTAssertEqual(journal.failure, "starting: " + reported)
        XCTAssertTrue(journal.appLaunch?.contains(" 0.14.1: ~/Applications/Micropod.app exited") == true)
        XCTAssertTrue(journal.appLaunch?.contains("it wrote: " + said) == true, journal.appLaunch ?? "")
        let state = try XCTUnwrap(UpdateStateResolver.rig(journal: journal, staged: nil, installedVersion: "0.14.0"))
        XCTAssertEqual(state.kind, .rolledBack)
        XCTAssertTrue(state.reason.contains("Launched again, it exited 2.0 s after its launch."), state.reason)
        XCTAssertFalse(state.reason.contains(said), "the app's output left the Mac: \(state.reason)")
        XCTAssertFalse(state.reason.contains("; "), state.reason)
        let gate = fixture.options.healthTimeout
        XCTAssertEqual(
            fixture.app.budgets.get(), [.milliseconds(Int64(gate * 1000)), .milliseconds(Int64(min(gate, 60) * 1000))],
            "the launch within the gate's timeout, then the restore within 60 s at most")
    }

    /// A reason naming files under the home directory is reported with `~`.
    func testARolledBackReasonIsReportedHomeRelative() async throws {
        let fixture = try RigFixture()
        fixture.app.launchFailure.update {
            $0 = { $0.contains("0.14.1") ? RigAppLaunchFailure(reported: "The app did not answer.", detail: "") : nil }
        }
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        var journal = try await fixture.engine.run()
        let home = NSHomeDirectory()
        journal.reason =
            "Rolled back to 0.14.0: verifying: \(home)/micropod/share-cache/socket does not accept connections; "
            + "no control socket at \(home)/.micropod/app-control.sock\n" + String(repeating: "x", count: 600)
        let state = try XCTUnwrap(UpdateStateResolver.rig(journal: journal, staged: nil, installedVersion: "0.14.0"))
        XCTAssertFalse(state.reason.contains(home), state.reason)
        XCTAssertTrue(state.reason.contains("~/micropod/share-cache/socket does not accept"), state.reason)
        XCTAssertTrue(
            state.reason.contains("connections. no control socket at ~/.micropod/app-control.sock x"), state.reason)
        XCTAssertFalse(state.reason.contains("; "), state.reason)
        XCTAssertLessThanOrEqual(state.reason.utf8.count, RigReportText.limit)
    }
}
