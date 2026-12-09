import Foundation
import MicropodCore
import XCTest

@testable import MicropodCLI
@testable import MicropodRuntime

/// `micropod machine volume share|grant|revoke` load, change and save
/// machine.json under its writer lock: a change another writer saved while
/// one waited (here a host port, by a writer that loaded the file before it
/// began) is kept.
final class MachineVolumeConfigLockTests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout!

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp/mp-mvlock-\(UUID().uuidString.prefix(8))")
        layout = HVFMachineLayout(root: root.appendingPathComponent("hvf"))
        try FileManager.default.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(
            at: root.appendingPathComponent("share"), withIntermediateDirectories: true)
        try HVFMachineConfig().save(to: layout.config)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: root)
    }

    func testEachVolumeChangeKeepsAChangeSavedWhileItWaited() async throws {
        let client = HVFMachineClient(layout: layout)
        let share = root.appendingPathComponent("share").path
        let steps: [([String], (HVFMachineConfig) -> Bool)] = [
            (["share", "add", "data", share], { $0.shares.map(\.name) == ["data"] }),
            (
                ["grant", "g1", "--source", "volume:shared", "--target", "/data", "--project", "p"],
                { $0.volumes?.grants.count == 1 }
            ),
            (["revoke", "g1"], { ($0.volumes?.grants ?? []).isEmpty }),
            (["share", "rm", "data"], { $0.shares.isEmpty }),
        ]
        for (index, (args, wrote)) in steps.enumerated() {
            let port = UInt16(9000 + index)
            let lock = try HVFMachineConfig.lockConfig(layout)
            var theirs = try HVFMachineConfig.load(from: layout.config)
            let run = Task.detached { try await MachineVolumeCommands.run(args, client: client, json: true) }
            try await Task.sleep(for: .milliseconds(500))
            theirs.allowHostPorts.append(port)
            try theirs.save(to: layout.config)
            lock.release()
            try await run.value
            let config = try HVFMachineConfig.load(from: layout.config)
            XCTAssertTrue(config.allowHostPorts.contains(port), "\(args) undid a change saved while it waited")
            XCTAssertTrue(wrote(config), "\(args)'s own change was lost")
        }
    }
}
