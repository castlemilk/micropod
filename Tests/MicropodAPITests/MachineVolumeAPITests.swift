import Foundation
import MicropodCore
import SwiftProtobuf
import XCTest

@testable import MicropodAPI
@testable import MicropodRuntime

/// RigService per-project / per-GitHub-runner volume RPCs and `/v1/rig/volumes`
/// REST twins: owner-socket enforcement, CRUD, host-path normalization,
/// dependent-grant refusal, explain parity, and isolated-gateway blocking.
final class MachineVolumeAPITests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout!
    private var hostShareDir: URL!

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp/mp-mvapi-\(UUID().uuidString.prefix(8))")
        layout = HVFMachineLayout(root: root.appendingPathComponent("hvf"))
        hostShareDir = root.appendingPathComponent("gamma-1")
        try FileManager.default.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(
            at: hostShareDir.appendingPathComponent("sfh-next"), withIntermediateDirectories: true)
        try HVFMachineConfig().save(to: layout.config)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: root)
    }

    private func makeHandlers() async -> APIHandlers {
        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/usr/bin/false"))
        let services = await RuntimeBackendResolver.resolveApple(
            client: client, environment: ["MICROPOD_RUNTIME": "cli"])
        let holder = RuntimeHolder(initial: services, resolve: { services }, managedSelectionPresent: { false })
        let registry = EngineRegistry(
            environment: [
                "MICROPOD_HVF_ROOT": layout.root.path,
                "MICROPOD_RUNTIMES_CONFIG": root.appendingPathComponent("runtimes.json").path,
            ])
        return APIHandlers(
            client: client, system: SystemService(client: client), images: ImageService(client: client),
            networks: NetworkService(client: client), compose: ComposeService(client: client), runtime: holder,
            engineRegistry: registry)
    }

    private func unpack(_ response: HTTPResponse) -> (status: Int, body: Data) {
        switch response {
        case .json(let status, let obj):
            let data = (try? JSONSerialization.data(withJSONObject: obj)) ?? Data()
            return (status, data)
        case .data(let status, _, let data):
            return (status, data)
        default:
            return (-1, Data())
        }
    }

    private func rpc(
        _ api: APIHandlers, _ method: String, _ message: some Message, ownerSocket: Bool = true, binary: Bool = true
    ) async throws -> (status: Int, body: Data) {
        let body = binary ? try message.serializedData() : try message.jsonUTF8Data()
        let req = HTTPRequest(
            method: .post, path: "/api/micropod.v1.RigService/\(method)", query: [:], body: body,
            headers: ["content-type": binary ? "application/proto" : "application/json"])
        return await RequestOrigin.$ownerSocket.withValue(ownerSocket) {
            unpack(await api.handle(req))
        }
    }

    private func rest(
        _ api: APIHandlers, _ method: HTTPMethod, _ path: String, query: [String: String] = [:],
        body: Data = Data(), ownerSocket: Bool = true
    ) async -> (status: Int, body: Data) {
        let req = HTTPRequest(
            method: method, path: path, query: query, body: body,
            headers: ["content-type": "application/json"])
        return await RequestOrigin.$ownerSocket.withValue(ownerSocket) {
            unpack(await api.handle(req))
        }
    }

    func testMutatingVolumeRPCsAndRESTRefuseLoopbackTCP() async throws {
        let api = await makeHandlers()

        let shareReq = Micropod_V1_UpsertMachineVolumeShareRequest.with {
            $0.name = "gamma-1"
            $0.hostPath = hostShareDir.path
        }
        let shareRPC = try await rpc(api, "UpsertMachineVolumeShare", shareReq, ownerSocket: false)
        XCTAssertEqual(shareRPC.status, 403, String(decoding: shareRPC.body, as: UTF8.self))

        let shareREST = await rest(
            api, .put, "/v1/rig/volumes/shares", body: try shareReq.jsonUTF8Data(), ownerSocket: false)
        XCTAssertEqual(shareREST.status, 403, String(decoding: shareREST.body, as: UTF8.self))

        let grantReq = Micropod_V1_UpsertMachineVolumeGrantRequest.with {
            $0.id = "g1"
            $0.source = "volume:shared"
            $0.target = "/data"
            $0.autoMount = true
            $0.match = .with { $0.projects = ["sfh-next"] }
        }
        let grantRPC = try await rpc(api, "UpsertMachineVolumeGrant", grantReq, ownerSocket: false)
        XCTAssertEqual(grantRPC.status, 403)

        let grantREST = await rest(
            api, .put, "/v1/rig/volumes/grants", body: try grantReq.jsonUTF8Data(), ownerSocket: false)
        XCTAssertEqual(grantREST.status, 403)

        let rmShareREST = await rest(api, .delete, "/v1/rig/volumes/shares/gamma-1", ownerSocket: false)
        XCTAssertEqual(rmShareREST.status, 403)

        let revokeREST = await rest(api, .delete, "/v1/rig/volumes/grants/g1", ownerSocket: false)
        XCTAssertEqual(revokeREST.status, 403)

        // Read-only GetMachineVolumes and ExplainMachineVolumes work on loopback too.
        let getLoopback = try await rpc(api, "GetMachineVolumes", Micropod_V1_Empty(), ownerSocket: false)
        XCTAssertEqual(getLoopback.status, 200)
        let explainLoopback = try await rpc(
            api, "ExplainMachineVolumes", Micropod_V1_ExplainMachineVolumesRequest(), ownerSocket: false)
        XCTAssertEqual(explainLoopback.status, 200)
    }

    func testConnectAndRESTEndToEndShareGrantExplainAndRevoke() async throws {
        let api = await makeHandlers()

        // 1. Add host share via Connect binary proto.
        let shareRes = try await rpc(
            api, "UpsertMachineVolumeShare",
            Micropod_V1_UpsertMachineVolumeShareRequest.with {
                $0.name = "gamma-1"
                $0.hostPath = hostShareDir.path
                $0.defaultAccess = "deny"
            })
        XCTAssertEqual(shareRes.status, 200, String(decoding: shareRes.body, as: UTF8.self))
        let added = try Micropod_V1_UpsertMachineVolumeShareResult(serializedBytes: shareRes.body)
        XCTAssertEqual(added.share.name, "gamma-1")
        XCTAssertEqual(added.share.tag, "mp-vol-gamma-1")
        XCTAssertEqual(added.share.defaultAccess, "deny")
        XCTAssertFalse(added.updated)

        // 2. Grant using raw host path (verifies automatic share:gamma-1/sfh-next normalization
        //    and default untrusted_read_only == true when omitted).
        let grantRes = try await rpc(
            api, "UpsertMachineVolumeGrant",
            Micropod_V1_UpsertMachineVolumeGrantRequest.with {
                $0.id = "sfh-datasets"
                $0.source = hostShareDir.appendingPathComponent("sfh-next").path
                $0.target = "/datasets"
                $0.autoMount = true
                $0.match = .with { $0.runners = ["dorja-labs/sfh-next"] }
                $0.env = ["SFH_DATASETS_DIR": "/datasets"]
            })
        XCTAssertEqual(grantRes.status, 200, String(decoding: grantRes.body, as: UTF8.self))
        let granted = try Micropod_V1_UpsertMachineVolumeGrantResult(serializedBytes: grantRes.body)
        XCTAssertEqual(granted.grant.source, "share:gamma-1/sfh-next")
        XCTAssertTrue(granted.grant.untrustedReadOnly)

        // 3. GetMachineVolumes via REST twin reflects share and grant.
        let listREST = await rest(api, .get, "/v1/rig/volumes")
        XCTAssertEqual(listREST.status, 200)
        let listed = try Micropod_V1_MachineVolumes(jsonUTF8Bytes: listREST.body)
        XCTAssertEqual(listed.shares.count, 1)
        XCTAssertEqual(listed.grants.count, 1)
        XCTAssertEqual(listed.grants[0].id, "sfh-datasets")

        // 4. ExplainMachineVolumes via REST twin: untrusted -> ro, trusted -> rw.
        let explainUntrustedREST = await rest(
            api, .post, "/v1/rig/volumes/explain",
            body: Data(#"{"runner":"dorja-labs/sfh-next","trusted":false}"#.utf8))
        XCTAssertEqual(explainUntrustedREST.status, 200)
        let untrusted = try Micropod_V1_ExplainMachineVolumesResult(jsonUTF8Bytes: explainUntrustedREST.body)
        XCTAssertEqual(untrusted.matches.count, 1)
        XCTAssertTrue(untrusted.matches[0].effectiveReadOnly)
        XCTAssertEqual(untrusted.matches[0].env["SFH_DATASETS_DIR"], "/datasets")

        let explainTrustedRes = try await rpc(
            api, "ExplainMachineVolumes",
            Micropod_V1_ExplainMachineVolumesRequest.with {
                $0.labels = [
                    "cuttle.owner":
                        "Gamma-128GB.local:/Users/benebsworth/.cuttlefish/gha-runner-pool/dorja-labs_sfh-next"
                ]
                $0.trusted = true
            })
        XCTAssertEqual(explainTrustedRes.status, 200)
        let trusted = try Micropod_V1_ExplainMachineVolumesResult(serializedBytes: explainTrustedRes.body)
        XCTAssertEqual(trusted.matches.count, 1)
        XCTAssertFalse(trusted.matches[0].effectiveReadOnly)

        // 5. Removing share while grant references it fails 409 without force; succeeds with force=true.
        let rmBlocked = await rest(api, .delete, "/v1/rig/volumes/shares/gamma-1")
        XCTAssertEqual(rmBlocked.status, 409, String(decoding: rmBlocked.body, as: UTF8.self))

        let rmForced = await rest(api, .delete, "/v1/rig/volumes/shares/gamma-1", query: ["force": "true"])
        XCTAssertEqual(rmForced.status, 200, String(decoding: rmForced.body, as: UTF8.self))
        let removed = try Micropod_V1_RemoveMachineVolumeShareResult(jsonUTF8Bytes: rmForced.body)
        XCTAssertEqual(removed.removedShare, "gamma-1")
        XCTAssertEqual(removed.removedGrants, ["sfh-datasets"])

        // 6. Revoking a missing grant returns 404.
        let revokeMissing = await rest(api, .delete, "/v1/rig/volumes/grants/sfh-datasets")
        XCTAssertEqual(revokeMissing.status, 404)
    }

    func testIsolatedGatewayPolicyBlocksMachineVolumeControls() {
        for proc in [
            "GetMachineVolumes", "UpsertMachineVolumeShare", "RemoveMachineVolumeShare",
            "UpsertMachineVolumeGrant", "RevokeMachineVolumeGrant", "ExplainMachineVolumes",
        ] {
            XCTAssertFalse(IsolatedRuntimeRequestPolicy.allows("/api/micropod.v1.RigService/\(proc)"), proc)
        }
        for path in [
            "/v1/rig/volumes", "/v1/rig/volumes/shares", "/v1/rig/volumes/shares/gamma-1",
            "/v1/rig/volumes/grants", "/v1/rig/volumes/grants/g1", "/v1/rig/volumes/explain",
        ] {
            XCTAssertFalse(IsolatedRuntimeRequestPolicy.allows(path), path)
        }
    }

    /// Each share and grant change loads, changes and saves machine.json
    /// under its writer lock: one saved while it waited (here a host port,
    /// saved by a writer that loaded the file before it began) is kept.
    func testAVolumeChangeKeepsAChangeSavedWhileItWaited() async throws {
        let api = await makeHandlers()
        let layout = layout!
        let calls: [(String, any Message, (HVFMachineConfig) -> Bool)] = [
            (
                "UpsertMachineVolumeShare",
                Micropod_V1_UpsertMachineVolumeShareRequest.with {
                    $0.name = "data"
                    $0.hostPath = hostShareDir.path
                },
                { $0.shares.map(\.name) == ["data"] }
            ),
            (
                "UpsertMachineVolumeGrant",
                Micropod_V1_UpsertMachineVolumeGrantRequest.with {
                    $0.id = "g1"
                    $0.source = "volume:shared"
                    $0.target = "/data"
                    $0.match = .with { $0.projects = ["p"] }
                },
                { $0.volumes?.grants.map(\.id) == ["g1"] }
            ),
            (
                "RevokeMachineVolumeGrant", Micropod_V1_RevokeMachineVolumeGrantRequest.with { $0.id = "g1" },
                { ($0.volumes?.grants ?? []).isEmpty }
            ),
            (
                "RemoveMachineVolumeShare", Micropod_V1_RemoveMachineVolumeShareRequest.with { $0.name = "data" },
                { $0.shares.isEmpty }
            ),
        ]
        for (index, (method, message, wrote)) in calls.enumerated() {
            let port = UInt16(9000 + index)
            let lock = try HVFMachineConfig.lockConfig(layout)
            var theirs = try HVFMachineConfig.load(from: layout.config)
            let body = try message.serializedData()
            let call = Task.detached { () -> (status: Int, body: Data) in
                let response = await RequestOrigin.$ownerSocket.withValue(true) {
                    await api.handle(
                        HTTPRequest(
                            method: .post, path: "/api/micropod.v1.RigService/\(method)", query: [:], body: body,
                            headers: ["content-type": "application/proto"]))
                }
                switch response {
                case .data(let status, _, let data): return (status, data)
                case .json(let status, let object):
                    return (status, (try? JSONSerialization.data(withJSONObject: object)) ?? Data())
                default: return (-1, Data())
                }
            }
            try await Task.sleep(for: .milliseconds(500))
            theirs.allowHostPorts.append(port)
            try theirs.save(to: layout.config)
            lock.release()
            let result = await call.value
            XCTAssertEqual(result.status, 200, "\(method): \(String(decoding: result.body, as: UTF8.self))")
            let config = try HVFMachineConfig.load(from: layout.config)
            XCTAssertTrue(config.allowHostPorts.contains(port), "\(method) undid a change saved while it waited")
            XCTAssertTrue(wrote(config), "\(method)'s own change was lost")
        }
    }
}
