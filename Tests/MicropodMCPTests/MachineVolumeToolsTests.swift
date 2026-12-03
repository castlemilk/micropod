import Foundation
import MicropodCore
import XCTest

@testable import MicropodMCP

/// Per-project / per-GitHub-runner MCP volume tools driven through the JSON-RPC
/// server against FakeLocalAPI speaking binary Connect.
final class MachineVolumeToolsTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        directory = URL(fileURLWithPath: "/tmp/mpmvt-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: directory)
    }

    private var socketPath: String { directory.appendingPathComponent("api.sock").path }

    func testAllFiveMachineVolumeMCPToolsTranslateToRigServiceRPCs() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        fake.respond { req in
            switch req.rpc {
            case "GetMachineVolumes":
                return FakeLocalAPI.unary(
                    Micropod_V1_MachineVolumes.with {
                        $0.version = 1
                        $0.live = true
                        $0.shares = [
                            .with {
                                $0.name = "gamma-1"
                                $0.status = "mounted"
                                $0.mounted = true
                            }
                        ]
                    })
            case "UpsertMachineVolumeShare":
                return FakeLocalAPI.unary(
                    Micropod_V1_UpsertMachineVolumeShareResult.with {
                        $0.restartRequired = true
                        $0.share = .with { $0.name = "gamma-1" }
                    })
            case "RemoveMachineVolumeShare":
                return FakeLocalAPI.unary(
                    Micropod_V1_RemoveMachineVolumeShareResult.with {
                        $0.removedShare = "gamma-1"
                        $0.removedGrants = ["sfh-datasets"]
                    })
            case "UpsertMachineVolumeGrant":
                return FakeLocalAPI.unary(
                    Micropod_V1_UpsertMachineVolumeGrantResult.with {
                        $0.hotReloaded = true
                        $0.grant = .with { $0.id = "sfh-datasets" }
                    })
            case "RevokeMachineVolumeGrant":
                return FakeLocalAPI.unary(
                    Micropod_V1_RevokeMachineVolumeGrantResult.with {
                        $0.revokedID = "sfh-datasets"
                        $0.hotReloaded = true
                    })
            case "ExplainMachineVolumes":
                return FakeLocalAPI.unary(
                    Micropod_V1_ExplainMachineVolumesResult.with {
                        $0.trusted = false
                        $0.matches = [
                            .with {
                                $0.id = "sfh-datasets"
                                $0.effectiveReadOnly = true
                            }
                        ]
                    })
            default:
                return .unary(Data())
            }
        }

        let server = MCPTestServer.make(socketPath: socketPath)

        let listReply = try await MCPTestServer.call(server, "machine_volumes", [:])
        XCTAssertFalse(listReply.isError, listReply.text)
        XCTAssertTrue(listReply.text.contains("gamma-1"), listReply.text)

        let addShareReply = try await MCPTestServer.call(
            server, "machine_volume_share",
            [
                "action": "add", "name": "gamma-1", "host_path": "/Volumes/gamma-systems-1",
                "default_access": "deny", "read_only": false,
            ])
        XCTAssertFalse(addShareReply.isError, addShareReply.text)
        XCTAssertTrue(addShareReply.text.contains(#""restartRequired":true"#), addShareReply.text)

        let grantReply = try await MCPTestServer.call(
            server, "machine_volume_grant",
            [
                "id": "sfh-datasets",
                "source": "share:gamma-1/sfh-next",
                "target": "/datasets",
                "auto_mount": true,
                "runners": ["dorja-labs/sfh-next"],
                "labels": ["cuttle.kind=attempt"],
                "env": ["SFH_DATASETS_DIR=/datasets"],
            ])
        XCTAssertFalse(grantReply.isError, grantReply.text)
        XCTAssertTrue(grantReply.text.contains(#""hotReloaded":true"#), grantReply.text)

        let explainReply = try await MCPTestServer.call(
            server, "machine_volume_explain",
            ["runner": "dorja-labs/sfh-next", "trust": "untrusted"])
        XCTAssertFalse(explainReply.isError, explainReply.text)
        XCTAssertTrue(explainReply.text.contains(#""effectiveReadOnly":true"#), explainReply.text)

        let revokeReply = try await MCPTestServer.call(
            server, "machine_volume_revoke", ["id": "sfh-datasets"])
        XCTAssertFalse(revokeReply.isError, revokeReply.text)

        let rmShareReply = try await MCPTestServer.call(
            server, "machine_volume_share", ["action": "remove", "name": "gamma-1", "force": true])
        XCTAssertFalse(rmShareReply.isError, rmShareReply.text)

        XCTAssertEqual(
            fake.requests.map(\.rpc),
            [
                "GetMachineVolumes", "UpsertMachineVolumeShare", "UpsertMachineVolumeGrant",
                "ExplainMachineVolumes", "RevokeMachineVolumeGrant", "RemoveMachineVolumeShare",
            ])

        let grantReq = try fake.requests[2].message(Micropod_V1_UpsertMachineVolumeGrantRequest.self)
        XCTAssertEqual(grantReq.id, "sfh-datasets")
        XCTAssertEqual(grantReq.source, "share:gamma-1/sfh-next")
        XCTAssertEqual(grantReq.target, "/datasets")
        XCTAssertTrue(grantReq.autoMount)
        XCTAssertFalse(grantReq.hasUntrustedReadOnly, "omitted untrusted_read_only lets API apply default true")
        XCTAssertEqual(grantReq.match.runners, ["dorja-labs/sfh-next"])
        XCTAssertEqual(grantReq.match.labels, ["cuttle.kind": "attempt"])
        XCTAssertEqual(grantReq.env, ["SFH_DATASETS_DIR": "/datasets"])

        // Validation errors reject malformed calls before reaching the daemon.
        let missingHostPath = try await MCPTestServer.call(
            server, "machine_volume_share", ["action": "add", "name": "gamma-1"])
        XCTAssertTrue(missingHostPath.isError)
        XCTAssertTrue(missingHostPath.text.contains("host_path"), missingHostPath.text)

        let badEnv = try await MCPTestServer.call(
            server, "machine_volume_grant",
            ["id": "g1", "source": "volume:v", "env": ["NO_EQUALS_SIGN"]])
        XCTAssertTrue(badEnv.isError)
        XCTAssertTrue(badEnv.text.contains("KEY=VALUE"), badEnv.text)
    }
}
