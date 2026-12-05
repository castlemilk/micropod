import Foundation
import MicropodCore
import XCTest

@testable import MicropodCLI
@testable import MicropodRuntime

/// `micropod machine host-ports` and `host-reach` on a machine root of their
/// own: each change is validated before machine.json is written, a refused
/// one leaves the file as it was, and a stopped machine is told its next
/// start applies it.
final class MachineHostAccessCommandsTests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout!
    private var client: HVFMachineClient!

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp/mphvf-hc-\(UUID().uuidString.prefix(8))")
        layout = HVFMachineLayout(root: root)
        client = HVFMachineClient(layout: layout, environment: ["MICROPOD_HVF_ROOT": root.path])
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        try HVFMachineConfig(allowHostPorts: [8080]).save(to: layout.config)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: root)
    }

    private func saved() throws -> HVFMachineConfig { try HVFMachineConfig.load(from: layout.config) }

    func testRoutesToTheHVFMachine() {
        XCTAssertEqual(
            MachineCommands.route(["machine", "host-ports", "allow", "7678", "--json"])?.args,
            ["host-ports", "allow", "7678"])
        XCTAssertEqual(MachineCommands.route(["--json", "machine", "host-reach"])?.json, true)
        XCTAssertTrue(MachineCommands.handles(["host-reach", "refuse"]))
        XCTAssertTrue(MachineCommands.helpText.contains("micropod machine host-ports [show] | allow <port>…"))
        XCTAssertTrue(MachineCommands.helpText.contains("micropod machine host-reach [show] | refuse | allow"))
        XCTAssertTrue(MachineCommands.helpText.contains("[--image-names shared|family]"))
    }

    func testPortsAreWordsOrCommaListsOfTCPPorts() throws {
        XCTAssertEqual(try MachineHostAccessCommands.parsePorts(["7678"], action: "allow"), [7678])
        XCTAssertEqual(
            try MachineHostAccessCommands.parsePorts(["7678,8080", "9000"], action: "allow"), [7678, 8080, 9000])
        for bad in [[], [","], ["http"], ["70000"], ["0"], ["7678x"]] {
            XCTAssertThrowsError(try MachineHostAccessCommands.parsePorts(bad, action: "deny"), "\(bad)") { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
            }
        }
    }

    func testAllowAndDenyWriteMachineJSONAndRefuseWithoutWriting() throws {
        try MachineHostAccessCommands.hostPorts(["allow", "7678"], client: client, json: true)
        XCTAssertEqual(try saved().allowHostPorts, [7678, 8080])

        let before = try Data(contentsOf: layout.config)
        for (args, expected) in [
            (["allow", "45454"], "Micropod control port"), (["allow", "22"], "privileged"),
            (["allow", "7679", "45455"], "Micropod control port"), (["allow"], "name at least one port"),
            (["allow", "lots"], "is not a TCP port"), (["open", "7678"], "unknown machine host-ports action"),
            (["show", "7678"], "machine host-ports [show]"),
        ] {
            XCTAssertThrowsError(try MachineHostAccessCommands.hostPorts(args, client: client, json: true), "\(args)") {
                error in
                XCTAssertTrue(error is UsageError, "\(args): \(error)")
                XCTAssertTrue("\(error)".contains(expected), "\(args): \(error)")
            }
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), before, "a refused change leaves machine.json alone")

        try MachineHostAccessCommands.hostPorts(["allow", "8080,7678"], client: client, json: false)
        XCTAssertEqual(try Data(contentsOf: layout.config), before, "nothing new to allow: nothing written")

        try MachineHostAccessCommands.hostPorts(["deny", "8080", "9000"], client: client, json: true)
        XCTAssertEqual(try saved().allowHostPorts, [7678])
        try MachineHostAccessCommands.hostPorts(["show"], client: client, json: false)
        try MachineHostAccessCommands.hostPorts([], client: client, json: true)
    }

    func testAMachineJSONThatDoesNotLoadIsRefusedNotReplaced() throws {
        let broken = Data(#"{"allowHostPorts": [45454]}"#.utf8)
        try broken.write(to: layout.config)
        XCTAssertThrowsError(try MachineHostAccessCommands.hostPorts(["allow", "7678"], client: client, json: true)) {
            error in
            XCTAssertTrue("\(error)".contains("control port"), "\(error)")
        }
        XCTAssertThrowsError(try MachineHostAccessCommands.hostReach(["refuse"], client: client, json: true))
        XCTAssertEqual(try Data(contentsOf: layout.config), broken)
    }

    /// A machine.json 0.14.6 ran with an image-names value it passed through
    /// still loads for every setter, and the next cache-policy save writes a
    /// valid value.
    func testAnOddImageNamesValueFrom0146LoadsAndTheNextSaveNormalisesIt() throws {
        try Data(#"{"schema": 1, "allowHostPorts": [8080], "cache": {"imageNames": "Family"}}"#.utf8)
            .write(to: layout.config)
        try MachineHostAccessCommands.hostPorts(["allow", "7678"], client: client, json: true)
        XCTAssertEqual(try saved().allowHostPorts, [7678, 8080])
        try MachineCommands.cache(["policy"], client: client, json: true)
        try MachineCommands.cache(["policy", "--image-names", "family"], client: client, json: true)
        let stored = try XCTUnwrap(
            JSONSerialization.jsonObject(with: Data(contentsOf: layout.config)) as? [String: Any])
        XCTAssertEqual((stored["cache"] as? [String: Any])?["imageNames"] as? String, "family")
        XCTAssertNil(try saved().effectiveCachePolicy.imageNamesAsRead)
        XCTAssertThrowsError(
            try MachineCommands.cache(["policy", "--image-names", "own"], client: client, json: true))
    }

    func testHostReachWritesTheSettingAndRefusesAnUnknownOne() throws {
        XCTAssertNil(try saved().hostReach)
        try MachineHostAccessCommands.hostReach(["refuse"], client: client, json: true)
        XCTAssertEqual(try saved().hostReach, "refuse", "written out, though absent means the same")
        XCTAssertEqual(try saved().allowHostPorts, [8080], "the rest of machine.json is kept")

        let before = try Data(contentsOf: layout.config)
        try MachineHostAccessCommands.hostReach(["refuse"], client: client, json: false)
        XCTAssertEqual(try Data(contentsOf: layout.config), before, "already so: nothing written")
        for args in [["open"], ["Allow"], ["allow", "now"]] {
            XCTAssertThrowsError(try MachineHostAccessCommands.hostReach(args, client: client, json: true), "\(args)") {
                error in
                XCTAssertTrue(error is UsageError, "\(args): \(error)")
            }
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), before)

        try MachineHostAccessCommands.hostReach(["allow"], client: client, json: true)
        XCTAssertEqual(try saved().hostReach, "allow")
        try MachineHostAccessCommands.hostReach([], client: client, json: false)
    }

    func testTheTextSaysWhatIsListedAndWhenItApplies() {
        let report = HVFHostPortsReport(
            config: HVFMachineConfig(allowHostPorts: [7678, 8080]), state: nil, supervisorAlive: false,
            file: layout.config, added: [7678], changed: true)
        let lines = MachineHostAccessCommands.hostPortsLines(
            report, headline: MachineHostAccessCommands.hostPortsHeadline("allow", [7678, 8080], report))
        XCTAssertEqual(
            lines.first,
            "allowed host port 7678; host port 8080 already allowed (machine.json allowHostPorts: 7678, 8080)")
        XCTAssertEqual(lines.last, "the machine is not running: its next start opens 7678, 8080")

        let reach = HVFHostReachReport(
            layout: layout, config: HVFMachineConfig(), state: nil, supervisorAlive: false,
            support: { _ in .supported })
        let reachLines = MachineHostAccessCommands.hostReachLines(reach, headline: nil)
        XCTAssertEqual(reachLines[0], "host reach: refuse (not set in machine.json, which refuses)")
        XCTAssertEqual(reachLines[1], "now:        the machine is not running")
        XCTAssertTrue(reachLines[2].hasPrefix("next start: refused:"), reachLines[2])
    }
}
