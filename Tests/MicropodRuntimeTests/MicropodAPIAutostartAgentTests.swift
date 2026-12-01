import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

final class MicropodAPIAutostartAgentTests: XCTestCase {
    private var tmp: URL!

    override func setUpWithError() throws {
        tmp = FileManager.default.temporaryDirectory.appendingPathComponent("api-agent-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: tmp, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: tmp)
    }

    final class FakeLaunch: RigLaunchControlling, @unchecked Sendable {
        private let lock = NSLock()
        private var jobs: [String: String] = [:]
        private var recorded: [String] = []

        var calls: [String] { lock.withLock { recorded } }
        func seed(_ label: String, program: String) { lock.withLock { jobs[label] = program } }

        func isLoaded(_ label: String) async -> Bool { lock.withLock { jobs[label] != nil } }
        func loadedProgram(_ label: String) async -> String? { lock.withLock { jobs[label] } }
        func bootout(_ label: String) async throws {
            lock.withLock {
                recorded.append("bootout \(label)")
                jobs[label] = nil
            }
        }
        func bootstrap(_ plist: URL, label: String) async throws {
            let data = try Data(contentsOf: plist)
            let dict = try PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any]
            let prog = (dict?["ProgramArguments"] as? [String])?.first ?? ""
            lock.withLock {
                recorded.append("bootstrap \(label)")
                jobs[label] = prog
            }
        }
        func kickstart(_ label: String) async throws {
            lock.withLock { recorded.append("kickstart \(label)") }
        }
    }

    func testPlistRendersRunAtLoadAndKeepAliveCrashed() throws {
        let program = tmp.appendingPathComponent("MicropodAPI")
        let logURL = tmp.appendingPathComponent(".micropod/logs/api.log")
        let plist = MicropodAPIAutostartAgent.plist(
            program: program, logURL: logURL,
            environment: ["PATH": "/usr/local/bin:/usr/bin", "MICROPOD_API_PORT": "45455"])
        XCTAssertEqual(plist["Label"] as? String, "com.skunkworq.micropod.api")
        XCTAssertEqual(plist["ProgramArguments"] as? [String], [program.path])
        XCTAssertEqual(plist["RunAtLoad"] as? Bool, true)
        XCTAssertEqual(plist["KeepAlive"] as? [String: Bool], ["Crashed": true])
        let env = try XCTUnwrap(plist["EnvironmentVariables"] as? [String: String])
        XCTAssertEqual(env["MICROPOD_API_PORT"], "45455")
    }

    func testEnableRetiresLegacyConnectAgentLoadsNewAgentRestartsAndDisables() async throws {
        let program = tmp.appendingPathComponent("MicropodAPI")
        try Data("#!/bin/sh\n".utf8).write(to: program)
        chmod(program.path, 0o755)
        let launchAgents = tmp.appendingPathComponent("LaunchAgents")
        let launch = FakeLaunch()
        launch.seed(MicropodAPIAutostartAgent.legacyLabel, program: "/old/MicropodAPI")

        let agent = MicropodAPIAutostartAgent(
            environment: ["MICROPOD_API_BIN": program.path],
            home: tmp,
            launch: launch,
            launchAgentsDirectory: launchAgents)

        let enabled = try await agent.enable(load: true)
        XCTAssertTrue(enabled.contains { $0.contains("unloaded legacy dev.micropod.api") }, "\(enabled)")
        XCTAssertTrue(FileManager.default.fileExists(atPath: agent.plistURL.path))
        XCTAssertEqual(launch.calls, ["bootout dev.micropod.api", "bootstrap com.skunkworq.micropod.api"])

        let st = await agent.status()
        XCTAssertTrue(st.plistPresent)
        XCTAssertTrue(st.loaded)
        XCTAssertEqual(st.program, program.path)

        // Restart when loaded reloads the agent cleanly.
        let restarted = try await agent.restartIfLoaded()
        XCTAssertTrue(restarted)
        XCTAssertEqual(
            launch.calls,
            [
                "bootout dev.micropod.api", "bootstrap com.skunkworq.micropod.api",
                "bootout com.skunkworq.micropod.api", "bootstrap com.skunkworq.micropod.api",
            ])

        // Disable unloads and removes the plist.
        _ = try await agent.disable()
        XCTAssertFalse(FileManager.default.fileExists(atPath: agent.plistURL.path))
        let afterDisable = await agent.status()
        XCTAssertFalse(afterDisable.loaded)
        let restartedAfterDisable = try await agent.restartIfLoaded()
        XCTAssertFalse(restartedAfterDisable)
    }
}
