import Darwin
import Foundation
import XCTest

@testable import MicropodCore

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
    }

    private let lock = NSLock()
    private var script: [Behaviour]
    private var launched: [(start: ContinuousClock.Instant, behaviour: Behaviour, pid: Int32)] = []
    let main: String
    let log: URL

    init(main: String, log: URL, script: [Behaviour]) {
        self.main = main
        self.log = log
        self.script = script
    }

    var opens: Int { lock.withLock { launched.count } }

    func open(_ app: URL, _ output: URL?) async -> (status: Int32, output: String) {
        let behaviour: Behaviour = lock.withLock {
            let next = script.isEmpty ? .neverRuns : script.removeFirst()
            launched.append((.now, next, Int32(1000 + launched.count)))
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
        case .exits(let after, _): ContinuousClock.now - launch.start < after
        case .hangs, .answers: true
        case .neverRuns: false
        }
    }

    func table() -> [(pid: Int32, path: String)] {
        lock.withLock { launched.filter(alive).map { ($0.pid, main) } }
    }

    func accepts(_ socket: String) -> Bool {
        lock.withLock {
            launched.contains {
                guard case .answers(let after) = $0.behaviour else { return false }
                return ContinuousClock.now - $0.start >= after
            }
        }
    }
}

final class RigAppLaunchTests: XCTestCase {
    private var home: URL!
    private var app: URL!

    override func setUpWithError() throws {
        home = FileManager.default.temporaryDirectory.appendingPathComponent("mp-launch-" + UUID().uuidString.prefix(8))
        app = home.appendingPathComponent("Applications/Micropod.app")
        let contents = app.appendingPathComponent("Contents/MacOS")
        try FileManager.default.createDirectory(at: contents, withIntermediateDirectories: true)
        try PropertyListSerialization.data(
            fromPropertyList: ["CFBundleExecutable": "Micropod"], format: .xml, options: 0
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
        let scripted = ScriptedApp(main: RigAppProcesses.mainExecutable(app), log: log, script: script)
        var processes = RigAppProcesses(outputLog: log, home: home)
        processes.open = { await scripted.open($0, $1) }
        processes.processTable = { scripted.table() }
        processes.socketAccepts = { scripted.accepts($0) }
        processes.instanceLock = lock
        processes.quarantined = { _ in false }
        processes.readyTimeout = .milliseconds(600)
        processes.appearTimeout = .milliseconds(300)
        processes.lockTimeout = .milliseconds(300)
        processes.poll = .milliseconds(10)
        return (processes, scripted)
    }

    private let secondInstance = "micropod: another Micropod app is running for this user (pid 812); showing it instead"

    /// The app exits at launch, twice: one relaunch, then the launch fails
    /// saying both, with what the app wrote, and the home directory as `~`.
    func testAnAppThatExitsAtLaunchIsLaunchedOnceMoreThenReported() async throws {
        let (processes, scripted) = launcher([
            .exits(after: .milliseconds(50), said: secondInstance),
            .exits(after: .milliseconds(50), said: secondInstance),
        ])
        do {
            let happened = try await processes.launch(app, controlSocket: "/nonexistent/app-control.sock")
            XCTFail("an app that exits at launch was reported as launched: \(happened)")
        } catch {
            let message = error.localizedDescription
            XCTAssertTrue(message.hasPrefix("~/Applications/Micropod.app started and exited after"), message)
            XCTAssertTrue(message.contains("; relaunched: started and exited after"), message)
            XCTAssertTrue(message.contains("it wrote: " + secondInstance), message)
            XCTAssertFalse(message.contains(home.path), message)
        }
        XCTAssertEqual(scripted.opens, 2, "launched once more, and no more")
    }

    /// The app runs and never opens its control socket: reported as such
    /// after readyTimeout, and not launched again (it still runs).
    func testAnAppThatNeverOpensItsSocketIsReportedAfterTheBound() async throws {
        let (processes, scripted) = launcher([.hangs(said: "micropod: waiting for the store")])
        let start = ContinuousClock.now
        do {
            _ = try await processes.launch(app, controlSocket: "/nonexistent/app-control.sock")
            XCTFail("an app with no control socket was reported as launched")
        } catch {
            let message = error.localizedDescription
            XCTAssertTrue(message.contains("runs, no control socket after 0.6 s"), message)
            XCTAssertTrue(message.contains("it wrote: micropod: waiting for the store"), message)
            XCTAssertFalse(message.contains("relaunched"), message)
        }
        XCTAssertGreaterThanOrEqual(ContinuousClock.now - start, .milliseconds(600))
        XCTAssertEqual(scripted.opens, 1)
    }

    /// A quarantined bundle is named in the failure: LaunchServices holds its
    /// first launch for a confirmation nobody gives on a rig.
    func testAQuarantinedBundleIsNamedWhenItsLaunchFails() async throws {
        var (processes, _) = launcher([.hangs(said: nil)])
        processes.quarantined = { _ in true }
        do {
            _ = try await processes.launch(app, controlSocket: "/nonexistent/app-control.sock")
            XCTFail("an app with no control socket was reported as launched")
        } catch {
            XCTAssertTrue(
                error.localizedDescription.contains("carries com.apple.quarantine"), error.localizedDescription)
        }
        let (plain, _) = launcher([.hangs(said: nil)])
        do {
            _ = try await plain.launch(app, controlSocket: "/nonexistent/app-control.sock")
        } catch {
            XCTAssertFalse(error.localizedDescription.contains("quarantine"), error.localizedDescription)
        }
    }

    /// An app that exits once and then comes up on the relaunch is launched.
    func testAnAppThatExitsOnceComesUpOnItsRelaunch() async throws {
        let (processes, scripted) = launcher([
            .exits(after: .milliseconds(30), said: nil), .answers(after: .milliseconds(30)),
        ])
        let happened = try await processes.launch(app, controlSocket: "/nonexistent/app-control.sock")
        XCTAssertTrue(happened.hasPrefix("~/Applications/Micropod.app started and exited after"), happened)
        XCTAssertTrue(happened.contains("; relaunched: opened its control socket"), happened)
        XCTAssertEqual(scripted.opens, 2)
    }

    /// An app never seen in the process table counts as gone: relaunched once.
    func testAnAppNeverSeenRunningIsLaunchedOnceMore() async throws {
        let (processes, scripted) = launcher([.neverRuns, .neverRuns])
        do {
            _ = try await processes.launch(app, controlSocket: "/nonexistent/app-control.sock")
            XCTFail("an app that never ran was reported as launched")
        } catch {
            XCTAssertTrue(
                error.localizedDescription.contains("was not seen running within 0.3 s of its launch"),
                error.localizedDescription)
        }
        XCTAssertEqual(scripted.opens, 2)
    }

    /// The stopped app's single-instance lock: a launch waits for it, and,
    /// held on, names the holder and launches nothing (that launch would
    /// only show the holder and exit).
    func testALaunchWaitsForTheStoppedAppsSingleInstanceLock() async throws {
        let releasedAt = ContinuousClock.now + .milliseconds(100)
        let (waiting, scripted) = launcher(
            [.answers(after: .milliseconds(20))],
            lock: { _ in ContinuousClock.now < releasedAt ? .held(pid: 4242) : .free })
        let happened = try await waiting.launch(app, controlSocket: "/nonexistent/app-control.sock")
        XCTAssertTrue(happened.contains("waited"), happened)
        XCTAssertTrue(happened.contains("for the stopped app's single-instance lock"), happened)
        XCTAssertEqual(scripted.opens, 1)

        let (held, never) = launcher([.answers(after: .zero)], lock: { _ in .held(pid: 4242) })
        do {
            _ = try await held.launch(app, controlSocket: "/nonexistent/app-control.sock")
            XCTFail("an app was launched while another held the single-instance lock")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("single-instance lock"), error.localizedDescription)
            XCTAssertTrue(error.localizedDescription.contains("still held by pid 4242"), error.localizedDescription)
        }
        XCTAssertEqual(never.opens, 0)
    }

    /// A running app that already answers is not launched again.
    func testARunningAppThatAnswersIsNotLaunchedAgain() async throws {
        let (processes, scripted) = launcher([.answers(after: .zero)])
        _ = await scripted.open(app, nil)
        let happened = try await processes.launch(app, controlSocket: "/nonexistent/app-control.sock")
        XCTAssertTrue(happened.contains("was running and accepting on its control socket"), happened)
        XCTAssertEqual(scripted.opens, 1)
    }

    /// `open -g -n`, the app's stdout and stderr to the log.
    func testTheAppIsOpenedInTheBackgroundWithItsOutputKept() {
        let log = URL(fileURLWithPath: "/tmp/rig-upgrade/app.log")
        XCTAssertEqual(
            RigAppProcesses.openArguments(URL(fileURLWithPath: "/Applications/Micropod.app"), log: log),
            ["-g", "-n", "--stdout", log.path, "--stderr", log.path, "/Applications/Micropod.app"])
        XCTAssertEqual(
            RigAppProcesses.openArguments(URL(fileURLWithPath: "/Applications/Micropod.app"), log: nil),
            ["-g", "-n", "/Applications/Micropod.app"])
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
            "~/micropod/share-cache/socket does not accept; no control socket at ~/.micropod/app-control.sock "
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
    /// rolls back with that as its reason, not only a missing socket at the
    /// health gate, and `update status` carries it.
    func testAnAppThatExitsAtLaunchRollsBackWithWhatHappened() async throws {
        let fixture = try RigFixture()
        let said = "micropod: another Micropod app is running for this user (pid 812); showing it instead"
        fixture.app.launchFailure.update {
            $0 = { bytes in
                bytes.contains("0.14.1")
                    ? "Micropod.app started and exited after 1.9 s; relaunched: started and exited after 2.0 s; "
                        + "it wrote: " + said : nil
            }
        }
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        let journal = try await fixture.engine.run()
        fixture.assertRestored(journal)
        XCTAssertTrue(
            journal.failure?.hasPrefix("starting: Micropod.app started and exited") == true, journal.failure ?? "")
        XCTAssertTrue(journal.appLaunch?.contains(" 0.14.1: Micropod.app started and exited after 1.9 s") == true)
        let state = try XCTUnwrap(UpdateStateResolver.rig(journal: journal, staged: nil, installedVersion: "0.14.0"))
        XCTAssertEqual(state.kind, .rolledBack)
        XCTAssertTrue(state.reason.contains("relaunched: started and exited after 2.0 s"), state.reason)
        XCTAssertTrue(state.reason.contains(said), state.reason)
    }

    /// A reason naming files under the home directory is reported with `~`.
    func testARolledBackReasonIsReportedHomeRelative() async throws {
        let fixture = try RigFixture()
        fixture.app.launchFailure.update { $0 = { $0.contains("0.14.1") ? "no answer" : nil } }
        try await fixture.engine.prepare(fixture.staged, options: fixture.options)
        var journal = try await fixture.engine.run()
        let home = NSHomeDirectory()
        journal.reason =
            "Rolled back to 0.14.0: verifying: \(home)/micropod/share-cache/socket does not accept connections; "
            + "no control socket at \(home)/.micropod/app-control.sock\n" + String(repeating: "x", count: 600)
        let state = try XCTUnwrap(UpdateStateResolver.rig(journal: journal, staged: nil, installedVersion: "0.14.0"))
        XCTAssertFalse(state.reason.contains(home), state.reason)
        XCTAssertTrue(state.reason.contains("~/micropod/share-cache/socket does not accept"), state.reason)
        XCTAssertTrue(state.reason.contains("no control socket at ~/.micropod/app-control.sock x"), state.reason)
        XCTAssertLessThanOrEqual(state.reason.utf8.count, RigReportText.limit)
    }
}
