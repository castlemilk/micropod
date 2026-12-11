import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// Whether containers reach this Mac's own addresses (machine.json
/// `hostReach`, micropod-vmm `--host-reach`): refused by default, `allow`
/// passed only to a VMM that takes it, and an older VMM, which reaches the
/// Mac whatever machine.json says, named in the supervisor log, the state and
/// `machine status`.
final class HVFHostReachTests: XCTestCase {
    private var root: URL!

    override func setUp() {
        // Short on purpose: run/docker.sock must fit sockaddr_un.
        root = URL(fileURLWithPath: "/tmp/mphvf-r-\(UUID().uuidString.prefix(8))")
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: root)
    }

    private func installAssets() throws {
        let layout = HVFMachineLayout(root: root)
        try FileManager.default.createDirectory(at: layout.tools, withIntermediateDirectories: true)
        for url in [layout.vmm, layout.kernel, layout.initrd, layout.disk] {
            XCTAssertTrue(FileManager.default.createFile(atPath: url.path, contents: Data("x".utf8)))
        }
    }

    /// A micropod-vmm stand-in whose `--help` prints `usage`.
    private func writeVMM(usage: String) throws {
        let url = HVFMachineLayout(root: root).vmm
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        try? FileManager.default.removeItem(at: url)
        try Data("#!/bin/sh\ncat <<'USAGE'\n\(usage)\nUSAGE\nexit 0\n".utf8).write(to: url)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: url.path)
    }

    private static let newUsage = """
        Usage: micropod-vmm (--kernel <Image> | --restore-from <dir>) [--initrd <cpio>]
          [--allow-host-port PORT] [--host-reach refuse|allow]
        """
    private static let oldUsage = """
        Usage: micropod-vmm (--kernel <Image> | --restore-from <dir>) [--initrd <cpio>]
          [--allow-host-port PORT]
        """

    func testRefusingIsTheDefaultAndPassesNoFlag() throws {
        try installAssets()
        let layout = HVFMachineLayout(root: root)
        let config = HVFMachineConfig()
        XCTAssertNil(config.hostReach)
        let argv = try HVFVMMCommand.arguments(layout: layout, config: config, parentPID: 1)
        XCTAssertFalse(argv.contains("--host-reach"), "\(argv)")
        let plan = HVFHostReachPlan(config: config, support: .supported, payload: "master-new")
        XCTAssertTrue(plan.refused)
        XCTAssertFalse(plan.passesAllow)
        XCTAssertFalse(plan.warns)
        XCTAssertTrue(plan.summary.hasPrefix("refused: containers reach no address of this Mac"), plan.summary)
        XCTAssertTrue(plan.summary.contains("no network only it reaches (VM bridges, VPNs)"), plan.summary)
        // "refuse" written out is the same.
        let explicit = HVFMachineConfig(hostReach: "refuse")
        XCTAssertFalse(
            try HVFVMMCommand.arguments(layout: layout, config: explicit, parentPID: 1).contains("--host-reach"))
    }

    func testAllowReachesTheVMMOnlyWhenItTakesTheFlag() throws {
        try installAssets()
        let layout = HVFMachineLayout(root: root)
        let allow = HVFMachineConfig(hostReach: "allow")
        let argv = try HVFVMMCommand.arguments(layout: layout, config: allow, parentPID: 1)
        let at = try XCTUnwrap(argv.firstIndex(of: "--host-reach"), "\(argv)")
        XCTAssertEqual(argv[at + 1], "allow")
        let plan = HVFHostReachPlan(config: allow, support: .supported, payload: "master-new")
        XCTAssertTrue(plan.passesAllow)
        XCTAssertFalse(plan.refused)
        XCTAssertTrue(plan.warns)
        XCTAssertTrue(plan.summary.contains("machine.json hostReach \"allow\""), plan.summary)
        XCTAssertTrue(plan.summary.contains("every network only it reaches"), plan.summary)
        // A VMM without the flag would exit 2 on it; it reaches the Mac anyway.
        for support in [HVFVMMFlagSupport.unsupported, .unknown("it did not run")] {
            let older = HVFHostReachPlan(config: allow, support: support, payload: "master-1adfee9e")
            XCTAssertFalse(older.passesAllow, "\(support)")
            XCTAssertFalse(
                try HVFVMMCommand.arguments(
                    layout: layout, config: allow, parentPID: 1, hostReachFlag: older.passesAllow
                )
                .contains("--host-reach"))
        }
    }

    func testAnOlderVMMIsNamedAsReachingTheMac() {
        let old = HVFHostReachPlan(config: HVFMachineConfig(), support: .unsupported, payload: "master-1adfee9e")
        XCTAssertFalse(old.refused)
        XCTAssertTrue(old.warns)
        XCTAssertTrue(old.summary.contains("payload master-1adfee9e predates the refusal"), old.summary)
        XCTAssertTrue(old.summary.contains("micropod update hvf"), old.summary)
        let unsure = HVFHostReachPlan(config: HVFMachineConfig(), support: .unknown("no usage"), payload: "flat")
        XCTAssertFalse(unsure.refused)
        XCTAssertFalse(unsure.warns, "a binary that did not answer is not known to reach the Mac")
        XCTAssertTrue(unsure.summary.hasPrefix("unknown: "), unsure.summary)
        XCTAssertEqual(HVFVMMFeatures.support(for: HVFHostReachPlan.flag, inUsage: Self.newUsage), .supported)
        XCTAssertEqual(HVFVMMFeatures.support(for: HVFHostReachPlan.flag, inUsage: Self.oldUsage), .unsupported)
    }

    func testTheSettingIsValidatedAndKeptOutOfExtraArguments() throws {
        for setting in HVFHostReachPlan.settings {
            XCTAssertNoThrow(try HVFMachineConfig(hostReach: setting).validate(), setting)
        }
        for bad in ["", "open", "ALLOW", "deny"] {
            XCTAssertThrowsError(try HVFMachineConfig(hostReach: bad).validate(), bad) { error in
                XCTAssertTrue("\(error)".contains("hostReach must be refuse or allow"), "\(error)")
            }
        }
        for extra in [["--host-reach", "allow"], ["--host-reach=allow"]] {
            XCTAssertThrowsError(try HVFMachineConfig(extraArguments: extra).validate(), "\(extra)") { error in
                XCTAssertTrue("\(error)".contains("set hostReach instead"), "\(error)")
            }
        }
        let url = root.appendingPathComponent("machine.json")
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        try HVFMachineConfig().save(to: url)
        XCTAssertFalse(try String(contentsOf: url, encoding: .utf8).contains("hostReach"))
        try HVFMachineConfig(hostReach: "allow").save(to: url)
        XCTAssertTrue(try String(contentsOf: url, encoding: .utf8).contains("\"hostReach\" : \"allow\""))
        XCTAssertEqual(try HVFMachineConfig.load(from: url).hostReach, "allow")
        try Data(#"{"schema":1,"hostReach":"sometimes"}"#.utf8).write(to: url)
        XCTAssertThrowsError(try HVFMachineConfig.load(from: url))
    }

    /// The supervisor asks the payload's own binary, passes `allow` only to a
    /// VMM that takes it, records what the VMM does, and warns when it lets
    /// containers reach the Mac.
    func testTheSupervisorRecordsAndLogsWhatTheVMMDoes() async throws {
        for (usage, setting, flag, warning) in [
            (Self.newUsage, nil, false, false), (Self.newUsage, "allow", true, true), (Self.oldUsage, nil, false, true),
        ] as [(String, String?, Bool, Bool)] {
            try installAssets()
            try writeVMM(usage: usage)
            let config = HVFMachineConfig(hostReach: setting)
            let launcher = FakeLauncher([.healthy])
            let log = LogRecorder()
            let layout = HVFMachineLayout(root: root)
            let supervisor = HVFMachineSupervisor(
                layout: layout, config: config, policy: .fast, launcher: launcher, inspector: FakeInspector(),
                readiness: { _ in launcher.currentIsReady }, osDiskFlushSupport: { _ in .supported },
                log: { log.append($0) }, pid: 4242)
            let run = Task { try await supervisor.run() }
            // A failure bound: the fake VMM is ready at once.
            let deadline = ContinuousClock.now + .seconds(60)
            while (try? HVFMachineState.load(from: layout.state))?.phase != .running {
                guard ContinuousClock.now < deadline else { return XCTFail("the machine never became ready") }
                try await Task.sleep(for: .milliseconds(5))
            }
            let state = try XCTUnwrap(try HVFMachineState.load(from: layout.state))
            let argv = try XCTUnwrap(launcher.arguments.first)
            XCTAssertEqual(argv.contains("--host-reach"), flag, "\(usage) \(String(describing: setting)): \(argv)")
            let recorded = try XCTUnwrap(state.hostReach)
            let line = try XCTUnwrap(log.lines.first { $0.contains("this Mac's own addresses: ") }, "\(log.lines)")
            XCTAssertEqual(line.hasPrefix("WARNING: "), warning, line)
            XCTAssertTrue(line.hasSuffix(recorded), line)
            XCTAssertEqual(
                HVFHostReachPlan.statusLine(layout: layout, config: config, state: state, supervisorAlive: true),
                recorded)
            supervisor.requestStop()
            _ = try await run.value
            try? FileManager.default.removeItem(at: root)
        }
    }

    /// `machine status` of a stopped machine says what the next start does,
    /// asking the payload's VMM; of one an older supervisor launched, that it
    /// does not know.
    func testStatusOfAStoppedOrOlderMachine() throws {
        try installAssets()
        let layout = HVFMachineLayout(root: root)
        let stopped = HVFHostReachPlan.statusLine(
            layout: layout, config: HVFMachineConfig(), state: nil, supervisorAlive: false,
            support: { _ in .unsupported })
        XCTAssertTrue(stopped.hasPrefix("allowed: the micropod-vmm of payload"), stopped)
        XCTAssertTrue(stopped.hasSuffix("(at the next start)"), stopped)
        let legacy = HVFMachineState(phase: .running, supervisorPID: 1, vmmPID: 2)
        XCTAssertTrue(
            HVFHostReachPlan.statusLine(
                layout: layout, config: HVFMachineConfig(), state: legacy, supervisorAlive: true
            )
            .hasPrefix("unknown (an older supervisor"))
    }
}
