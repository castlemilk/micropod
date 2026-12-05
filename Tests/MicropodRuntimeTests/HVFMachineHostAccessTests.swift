import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// What containers reach on this Mac, as `micropod machine host-ports` and
/// `host-reach` change it: machine.json `allowHostPorts` and `hostReach`,
/// validated as a save validates them, and reports that say whether the
/// running machine already does what the file says or waits for a restart.
final class HVFMachineHostAccessTests: XCTestCase {
    private var root: URL!

    override func setUp() {
        root = URL(fileURLWithPath: "/tmp/mphvf-ha-\(UUID().uuidString.prefix(8))")
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: root)
    }

    private func running(ports: [UInt16]?, hostReach: String? = nil) -> HVFMachineState {
        var state = HVFMachineState(phase: .running, supervisorPID: 1, vmmPID: 2, allowHostPorts: ports)
        state.hostReach = hostReach
        return state
    }

    // MARK: allowHostPorts

    func testAllowAddsPortsSortedOnceAndKeepsTheConfigWhenAllAreListed() throws {
        let config = HVFMachineConfig(allowHostPorts: [8080])
        let (allowed, added) = try HVFMachineHostAccess.allowing([7678, 8080, 7678], in: config)
        XCTAssertEqual(added, [7678], "a port already listed is not added again")
        XCTAssertEqual(allowed.allowHostPorts, [7678, 8080])
        XCTAssertNoThrow(try allowed.validate())

        let (again, none) = try HVFMachineHostAccess.allowing([8080, 7678], in: allowed)
        XCTAssertEqual(none, [])
        XCTAssertEqual(again, allowed, "nothing to add: the config comes back as it was")
    }

    func testAllowRefusesControlAndPrivilegedPortsWithTheReason() {
        let config = HVFMachineConfig(allowHostPorts: [8080])
        for (port, reason) in [
            (UInt16(45454), "Micropod control port"), (45455, "Micropod control port"), (22, "privileged"),
            (1023, "privileged"), (0, "1024...65535"),
        ] {
            XCTAssertThrowsError(try HVFMachineHostAccess.allowing([7678, port], in: config), "\(port)") { error in
                XCTAssertTrue(error.localizedDescription.contains(reason), "\(port): \(error.localizedDescription)")
            }
        }
    }

    func testDenyRemovesOnlyListedPortsAndSaysWhatStaysOpen() {
        let policy = HVFMachineCachePolicy(goProxy: "http://10.42.0.1:7677/go|direct")
        let config = HVFMachineConfig(allowHostPorts: [7677, 7678, 8080], cache: policy)

        let (denied, removed) = HVFMachineHostAccess.denying([8080, 7677, 9000], in: config)
        XCTAssertEqual(removed, [7677, 8080])
        XCTAssertEqual(denied.allowHostPorts, [7678])
        let notes = HVFMachineHostAccess.denyNotes([8080, 7677, 9000], after: denied, removed: removed)
        XCTAssertEqual(notes.count, 2, "\(notes)")
        XCTAssertTrue(notes[0].hasPrefix("host port 7677 stays open: the cache policy"), notes[0])
        XCTAssertEqual(notes[1], "host port 9000 was not in allowHostPorts: nothing to remove")
        XCTAssertEqual(HVFHostPortAllowlist(config: denied).ports, [7677, 7678], "the policy still opens 7677")

        let (unchanged, nothing) = HVFMachineHostAccess.denying([9000], in: config)
        XCTAssertEqual(nothing, [])
        XCTAssertEqual(unchanged, config)
    }

    func testHostPortsReportSaysWhenTheNextStartDiffers() throws {
        let file = root.appendingPathComponent("machine.json")
        let config = HVFMachineConfig(allowHostPorts: [7678])

        let stopped = HVFHostPortsReport(
            config: config, state: running(ports: []), supervisorAlive: false, file: file)
        XCTAssertFalse(stopped.running)
        XCTAssertFalse(stopped.restartPending)
        XCTAssertEqual(stopped.applies, "the machine is not running: its next start opens 7678")

        let pending = HVFHostPortsReport(
            config: config, state: running(ports: []), supervisorAlive: true, file: file, added: [7678],
            changed: true)
        XCTAssertTrue(pending.running)
        XCTAssertTrue(pending.restartPending)
        XCTAssertEqual(pending.hostPorts.open, [])
        XCTAssertEqual(pending.hostPorts.nextStart, [7678])
        XCTAssertTrue(
            pending.applies.hasPrefix("restart pending: the running machine has none open, its next start opens 7678"),
            pending.applies)
        XCTAssertTrue(pending.applies.contains("run it only while nothing runs"), pending.applies)
        XCTAssertEqual(pending.warnings, [HVFMachineHostAccess.portExposure(7678)])
        XCTAssertTrue(pending.warnings[0].contains("of any trust tier"), pending.warnings[0])

        let current = HVFHostPortsReport(
            config: config, state: running(ports: [7678]), supervisorAlive: true, file: file)
        XCTAssertFalse(current.restartPending)
        XCTAssertTrue(current.applies.hasPrefix("no restart needed"), current.applies)
        XCTAssertEqual(current.warnings, [], "show opens nothing")

        // A port denied while it is open stays open until the restart.
        let closing = HVFHostPortsReport(
            config: HVFMachineConfig(), state: running(ports: [7678]), supervisorAlive: true, file: file,
            removed: [7678], changed: true)
        XCTAssertTrue(closing.restartPending)
        XCTAssertTrue(closing.applies.contains("has 7678 open, its next start opens none"), closing.applies)
        XCTAssertEqual(closing.warnings, [], "closing a port exposes nothing")

        let unrecorded = HVFHostPortsReport(
            config: config, state: running(ports: nil), supervisorAlive: true, file: file)
        XCTAssertTrue(unrecorded.restartPending)
        XCTAssertTrue(unrecorded.applies.contains("a set its supervisor did not record"), unrecorded.applies)

        let object = try XCTUnwrap(
            JSONSerialization.jsonObject(with: JSONEncoder().encode(pending)) as? [String: Any])
        XCTAssertEqual(object["restartPending"] as? Bool, true)
        XCTAssertEqual(object["allowHostPorts"] as? [Int], [7678])
        XCTAssertEqual(object["file"] as? String, file.path)
        XCTAssertNotNil(object["hostPorts"] as? [String: Any])
    }

    // MARK: hostReach

    func testSettingHostReachValidatesAndRecordsRefuse() throws {
        let config = HVFMachineConfig()
        XCTAssertNil(config.hostReach)
        let refused = try HVFMachineHostAccess.settingHostReach("refuse", in: config)
        XCTAssertEqual(refused.hostReach, "refuse", "the owner's choice is written out")
        XCTAssertNotEqual(refused, config)
        XCTAssertEqual(try HVFMachineHostAccess.settingHostReach("allow", in: config).hostReach, "allow")
        XCTAssertThrowsError(try HVFMachineHostAccess.settingHostReach("open", in: config)) { error in
            XCTAssertTrue(error.localizedDescription.contains("refuse or allow"), error.localizedDescription)
        }
    }

    func testHostReachReportComparesTheRunningVMMWithTheNextStart() {
        let layout = HVFMachineLayout(root: root)
        let refuse = HVFMachineConfig(hostReach: "refuse")
        let allow = HVFMachineConfig(hostReach: "allow")
        let refusing = HVFHostReachPlan(config: refuse, support: .supported, payload: "p").summary
        let allowing = HVFHostReachPlan(config: allow, support: .supported, payload: "p").summary

        let stopped = HVFHostReachReport(
            layout: layout, config: HVFMachineConfig(), state: nil, supervisorAlive: false, support: { _ in .supported }
        )
        XCTAssertNil(stopped.configured)
        XCTAssertEqual(stopped.setting, "refuse", "absent refuses")
        XCTAssertNil(stopped.now)
        XCTAssertEqual(stopped.nextStart, refusing)
        XCTAssertFalse(stopped.restartPending)
        XCTAssertEqual(stopped.applies, "the machine is not running: its next start applies it")

        let pending = HVFHostReachReport(
            layout: layout, config: allow, state: running(ports: [], hostReach: refusing), supervisorAlive: true,
            changed: true, loosened: true, support: { _ in .supported })
        XCTAssertEqual(pending.setting, "allow")
        XCTAssertEqual(pending.now, refusing)
        XCTAssertEqual(pending.nextStart, allowing)
        XCTAssertTrue(pending.restartPending)
        XCTAssertTrue(pending.applies.hasPrefix("restart pending"), pending.applies)
        XCTAssertEqual(pending.warnings, [HVFMachineHostAccess.hostReachAllowExposure])

        let current = HVFHostReachReport(
            layout: layout, config: refuse, state: running(ports: [], hostReach: refusing), supervisorAlive: true,
            support: { _ in .supported })
        XCTAssertFalse(current.restartPending)
        XCTAssertTrue(current.applies.hasPrefix("no restart needed"), current.applies)
        XCTAssertEqual(current.warnings, [])

        // A VMM that predates the refusal reaches the Mac whatever the file
        // says: refusing at the next start is still a change to apply.
        let oldVMM = HVFHostReachPlan(config: refuse, support: .unsupported, payload: "old").summary
        let upgrade = HVFHostReachReport(
            layout: layout, config: refuse, state: running(ports: [], hostReach: oldVMM), supervisorAlive: true,
            support: { _ in .supported })
        XCTAssertTrue(upgrade.restartPending)

        let unrecorded = HVFHostReachReport(
            layout: layout, config: refuse, state: running(ports: []), supervisorAlive: true,
            support: { _ in .supported })
        XCTAssertTrue(unrecorded.restartPending, "an older supervisor did not say what its VMM does")
        XCTAssertEqual(unrecorded.now, "unknown (an older supervisor launched the VMM)")
    }
}
