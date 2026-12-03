import Foundation
import MicropodCore
import SwiftProtobuf
import XCTest

@testable import MicropodAPI
@testable import MicropodRuntime

final class RigDrainAPITests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout!

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp/mp-drain-\(UUID().uuidString.prefix(8))")
        layout = HVFMachineLayout(root: root.appendingPathComponent("hvf"))
        try FileManager.default.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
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

    func testConnectAndRESTRigDrainLifecycle() async throws {
        let handlers = await makeHandlers()

        // Connect: GetRigDrain -> DrainRig -> RigHealth(draining=true) -> ReleaseRigDrain
        let rawInitial = try await handlers.rigRPC("GetRigDrain", Data("{}".utf8), binary: false)
        let stResp = unpack(try XCTUnwrap(rawInitial))
        XCTAssertEqual(stResp.status, 200)
        let initial = try Micropod_V1_RigDrainStatus(jsonUTF8Data: stResp.body)
        XCTAssertFalse(initial.draining)
        XCTAssertTrue(initial.drained)

        let drainReq = try Micropod_V1_DrainRigRequest.with {
            $0.reason = "node upgrade"
            $0.operationID = "op-drain-1"
            $0.ttlSeconds = 300
        }.jsonUTF8Data()
        let rawDrained = try await handlers.rigRPC("DrainRig", drainReq, binary: false)
        let drResp = unpack(try XCTUnwrap(rawDrained))
        XCTAssertEqual(drResp.status, 200)
        let drained = try Micropod_V1_RigDrainStatus(jsonUTF8Data: drResp.body)
        XCTAssertTrue(drained.draining)
        XCTAssertEqual(drained.reason, "node upgrade")
        XCTAssertEqual(drained.operationID, "op-drain-1")

        let health = await handlers.rigHealthSnapshot()
        XCTAssertTrue(health.draining)

        // REST: GET /v1/rig/drain -> DELETE /v1/rig/drain
        let restGet = unpack(
            await handlers.handle(
                HTTPRequest(method: .get, path: "/v1/rig/drain", query: [:], body: Data(), headers: [:])))
        XCTAssertEqual(restGet.status, 200)
        let restStatus = try Micropod_V1_RigDrainStatus(jsonUTF8Data: restGet.body)
        XCTAssertTrue(restStatus.draining)

        let restDel = unpack(
            await handlers.handle(
                HTTPRequest(method: .delete, path: "/v1/rig/drain", query: [:], body: Data(), headers: [:])))
        XCTAssertEqual(restDel.status, 200)
        let released = try Micropod_V1_RigDrainStatus(jsonUTF8Data: restDel.body)
        XCTAssertFalse(released.draining)

        let healthAfter = await handlers.rigHealthSnapshot()
        XCTAssertFalse(healthAfter.draining)
    }

    func testIsolatedRuntimePolicyBlocksRigDrainEndpoints() {
        XCTAssertFalse(IsolatedRuntimeRequestPolicy.allows("/api/micropod.v1.RigService/GetRigDrain"))
        XCTAssertFalse(IsolatedRuntimeRequestPolicy.allows("/api/micropod.v1.RigService/DrainRig"))
        XCTAssertFalse(IsolatedRuntimeRequestPolicy.allows("/api/micropod.v1.RigService/ReleaseRigDrain"))
        XCTAssertFalse(IsolatedRuntimeRequestPolicy.allows("/v1/rig/drain"))
    }
}
