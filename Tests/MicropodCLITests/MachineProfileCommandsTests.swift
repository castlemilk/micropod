import Foundation
import MicropodCore
import XCTest

@testable import MicropodCLI
@testable import MicropodRuntime

/// `micropod machine profile`: one command for what a CI coordinator ran
/// three for, on a machine root of its own.
final class MachineProfileCommandsTests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout!
    private var client: HVFMachineClient!

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp/mphvf-pc-\(UUID().uuidString.prefix(8))")
        layout = HVFMachineLayout(root: root)
        client = HVFMachineClient(layout: layout, environment: ["MICROPOD_HVF_ROOT": root.path])
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        try HVFMachineConfig(allowHostPorts: [7000]).save(to: layout.config)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: root)
    }

    func testRoutesToTheHVFMachine() {
        XCTAssertEqual(
            MachineCommands.route(["machine", "profile", "apply", "--image-names", "family", "--json"])?.args,
            ["profile", "apply", "--image-names", "family"])
        XCTAssertTrue(MachineCommands.handles(["profile"]))
        XCTAssertTrue(MachineCommands.helpText.contains("micropod machine profile [show] | apply"))
    }

    private func parse(_ args: [String]) throws -> ParsedArgs {
        try parseArgs(
            args, boolFlags: ["--restart-if-needed", "--if-idle"],
            valueFlags: ["--profile", "--image-names", "--require-host-ports", "--host-reach", "--docker-socket"],
            commandName: "machine profile apply")
    }

    func testAProfileComesFromAFileOrStdinWithTheFlagsOverIt() throws {
        let file = root.appendingPathComponent("profile.json")
        try Data(#"{"imageNames": "family", "requiredHostPorts": [8080], "hostReach": "refuse"}"#.utf8).write(to: file)
        let spec = try MachineProfileCommands.spec(
            try parse(["--profile", file.path, "--require-host-ports", "9090", "--docker-socket", "ANY"]))
        XCTAssertEqual(
            spec,
            HVFMachineProfile.Spec(
                imageNames: "family", requiredHostPorts: [8080, 9090], hostReach: "refuse", dockerSocket: "any"))
        let piped = try MachineProfileCommands.spec(
            try parse(["--profile", "-"]), stdin: { Data(#"{"dockerSocket": "trusted"}"#.utf8) })
        XCTAssertEqual(piped, HVFMachineProfile.Spec(dockerSocket: "trusted"))
        XCTAssertThrowsError(try MachineProfileCommands.spec(try parse(["--host-reach", "sometimes"])))
        XCTAssertThrowsError(
            try MachineProfileCommands.spec(try parse(["--profile", "-"]), stdin: { Data(#"{"ports": [1]}"#.utf8) }))
    }

    func testApplyWritesOnceAndAgainChangesNothing() async throws {
        // A new host port loosens what containers reach: refused unless named.
        do {
            try await MachineProfileCommands.run(
                ["apply", "--image-names", "family", "--require-host-ports", "8080", "--host-reach", "refuse"],
                client: client, json: true)
            XCTFail("a new host port was opened without --allow-loosen")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("host ports 8080 opened"), "\(error)")
        }
        XCTAssertEqual(try HVFMachineConfig.load(from: layout.config).allowHostPorts, [7000], "nothing was written")
        try await MachineProfileCommands.run(
            [
                "apply", "--image-names", "family", "--require-host-ports", "8080", "--host-reach", "refuse",
                "--allow-loosen", "requiredHostPorts",
            ],
            client: client, json: true)
        let config = try HVFMachineConfig.load(from: layout.config)
        XCTAssertEqual(config.allowHostPorts, [7000, 8080])
        XCTAssertEqual(config.hostReach, "refuse")
        XCTAssertEqual(config.effectiveCachePolicy.effectiveImageNames, .family)
        let written = try Data(contentsOf: layout.config)
        try await MachineProfileCommands.run(
            ["apply", "--image-names", "family", "--require-host-ports", "8080", "--host-reach", "refuse"],
            client: client, json: false)
        XCTAssertEqual(try Data(contentsOf: layout.config), written)
    }

    func testApplyNeedsASetting() async throws {
        do {
            try await MachineProfileCommands.run(["apply"], client: client, json: false)
            XCTFail("an empty apply was accepted")
        } catch {}
        do {
            try await MachineProfileCommands.run(["apply", "--if-idle"], client: client, json: false)
            XCTFail("--if-idle alone was accepted")
        } catch {}
        XCTAssertEqual(try HVFMachineConfig.load(from: layout.config).cache, nil, "nothing was written")
        // --if-idle also governs a Docker socket tightening: it no longer
        // needs --restart-if-needed.
        try await MachineProfileCommands.run(
            ["apply", "--image-names", "family", "--if-idle"], client: client, json: true)
        XCTAssertEqual(try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy.effectiveImageNames, .family)
    }

    func testTheTextSaysWhatChangedAndWhatWaits() throws {
        let report = try HVFMachineProfile.apply(
            HVFMachineProfile.Spec(imageNames: "family", requiredHostPorts: [8080], allowLoosen: ["requiredHostPorts"]),
            layout: layout, status: { self.client.status() }, hostReachSupport: { _ in .supported })
        let lines = MachineProfileCommands.lines(report)
        XCTAssertTrue(lines.contains("loosened (named in --allow-loosen, logged): requiredHostPorts"), "\(lines)")
        XCTAssertTrue(lines.contains { $0.hasPrefix("image names:") && $0.contains("family, changed") }, "\(lines)")
        XCTAssertTrue(lines.contains { $0.hasPrefix("host ports:") && $0.contains("7000, 8080") }, "\(lines)")
        XCTAssertTrue(lines.contains("added host ports: 8080"), "\(lines)")
        XCTAssertTrue(lines.contains("the machine is not running: its next start applies machine.json"), "\(lines)")
    }
}
