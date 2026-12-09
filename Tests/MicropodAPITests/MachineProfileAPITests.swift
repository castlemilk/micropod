import Foundation
import MicropodCore
import SwiftProtobuf
import XCTest

@testable import MicropodAPI
@testable import MicropodRuntime

/// The rig profile over RigService and `/v1/rig/profile`: read and applied
/// only on the owner's socket.
final class MachineProfileAPITests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout!

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp/mp-profile-\(UUID().uuidString.prefix(8))")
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

    private let rigProfile = Micropod_V1_ApplyMachineProfileRequest.with {
        $0.profile = .with {
            $0.imageNames = "family"
            $0.requiredHostPorts = [8080]
            $0.hostReach = "refuse"
            $0.dockerSocket = "any"
            $0.allowLoosen = ["requiredHostPorts", "dockerSocket"]
        }
    }

    func testAProfileIsReadAndAppliedOnlyOnTheOwnersSocket() async throws {
        try HVFMachineConfig(allowHostPorts: [7000]).save(to: layout.config)
        let handlers = await makeHandlers()

        // Loopback TCP (no owner socket): the profile says what this Mac
        // exposes to its containers, and is not read there.
        do {
            _ = try await handlers.rigRPC("GetMachineProfile", Data("{}".utf8), binary: false)
            XCTFail("the profile was read off the owner's socket")
        } catch let error as ConnectDecodeError {
            XCTAssertEqual(error.code, .permissionDenied)
        }
        let restRefused = unpack(
            await handlers.handle(
                HTTPRequest(method: .get, path: "/v1/rig/profile", query: [:], body: Data(), headers: [:])))
        XCTAssertEqual(restRefused.status, 403)

        let readResponse = try await RequestOrigin.$ownerSocket.withValue(true) {
            try await handlers.rigRPC("GetMachineProfile", Data("{}".utf8), binary: false)
        }
        let read = unpack(try XCTUnwrap(readResponse))
        XCTAssertEqual(read.status, 200)
        let initial = try Micropod_V1_MachineProfile(jsonUTF8Data: read.body)
        XCTAssertEqual(initial.schemaVersion, 1)
        XCTAssertEqual(initial.requiredHostPorts.configured, [7000])
        XCTAssertEqual(initial.imageNames.configured, "shared")

        // Loopback TCP (no owner socket): refused, nothing written.
        let before = try Data(contentsOf: layout.config)
        do {
            _ = try await handlers.rigRPC("ApplyMachineProfile", try rigProfile.jsonUTF8Data(), binary: false)
            XCTFail("a profile was applied off the owner's socket")
        } catch let error as ConnectDecodeError {
            XCTAssertEqual(error.code, .permissionDenied)
            XCTAssertTrue(error.message.contains("owner's private API socket"), error.message)
        }
        let rest = unpack(
            await handlers.handle(
                HTTPRequest(
                    method: .post, path: "/v1/rig/profile", query: [:], body: try rigProfile.jsonUTF8Data(),
                    headers: [:])))
        XCTAssertEqual(rest.status, 403)
        XCTAssertEqual(try Data(contentsOf: layout.config), before)

        // The owner's socket: applied, and again changes nothing.
        let appliedResponse = try await RequestOrigin.$ownerSocket.withValue(true) {
            try await handlers.rigRPC("ApplyMachineProfile", try rigProfile.jsonUTF8Data(), binary: false)
        }
        let applied = unpack(try XCTUnwrap(appliedResponse))
        XCTAssertEqual(applied.status, 200)
        let profile = try Micropod_V1_MachineProfile(jsonUTF8Data: applied.body)
        XCTAssertTrue(profile.changed)
        XCTAssertEqual(profile.requiredHostPorts.configured, [7000, 8080])
        XCTAssertEqual(profile.requiredHostPorts.added, [8080])
        XCTAssertEqual(profile.imageNames.configured, "family")
        XCTAssertEqual(profile.dockerSocket.configured, "any")
        XCTAssertFalse(profile.dockerSocket.appliedKnown, "no engine runs: what it applies is unknown")
        XCTAssertEqual(profile.loosened, ["requiredHostPorts", "dockerSocket"])
        let again = await RequestOrigin.$ownerSocket.withValue(true) {
            unpack(
                await handlers.handle(
                    HTTPRequest(
                        method: .post, path: "/v1/rig/profile", query: [:],
                        body: (try? rigProfile.jsonUTF8Data()) ?? Data(),
                        headers: [:])))
        }
        XCTAssertEqual(again.status, 200)
        XCTAssertFalse(try Micropod_V1_MachineProfile(jsonUTF8Data: again.body).changed)

        let restRead = await RequestOrigin.$ownerSocket.withValue(true) {
            unpack(
                await handlers.handle(
                    HTTPRequest(method: .get, path: "/v1/rig/profile", query: [:], body: Data(), headers: [:])))
        }
        XCTAssertEqual(restRead.status, 200)
        XCTAssertEqual(try Micropod_V1_MachineProfile(jsonUTF8Data: restRead.body).hostReach.configured, "refuse")
    }

    func testAnUnknownValueIsRefusedAndWritesNothing() async throws {
        try HVFMachineConfig(allowHostPorts: [7000]).save(to: layout.config)
        let handlers = await makeHandlers()
        let before = try Data(contentsOf: layout.config)
        let bad = Micropod_V1_ApplyMachineProfileRequest.with { $0.profile = .with { $0.imageNames = "mine" } }
        do {
            _ = try await RequestOrigin.$ownerSocket.withValue(true) {
                try await handlers.rigRPC("ApplyMachineProfile", try bad.jsonUTF8Data(), binary: false)
            }
            XCTFail("an unknown image names value was applied")
        } catch let error as ConnectDecodeError {
            XCTAssertEqual(error.code, .invalidArgument, error.message)
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), before)
    }

    /// A loosening the request does not name is refused, naming it; a port
    /// out of range is refused, never clamped.
    func testALooseningMustBeNamedAndAPortMustBeAPort() async throws {
        try HVFMachineConfig(allowHostPorts: [7000]).save(to: layout.config)
        let handlers = await makeHandlers()
        let before = try Data(contentsOf: layout.config)
        let unnamed = Micropod_V1_ApplyMachineProfileRequest.with {
            $0.profile = .with {
                $0.requiredHostPorts = [8080]
                $0.dockerSocket = "any"
                $0.allowLoosen = ["requiredHostPorts"]
            }
        }
        do {
            _ = try await RequestOrigin.$ownerSocket.withValue(true) {
                try await handlers.rigRPC("ApplyMachineProfile", try unnamed.jsonUTF8Data(), binary: false)
            }
            XCTFail("dockerSocket any was applied unnamed")
        } catch let error as ConnectDecodeError {
            XCTAssertEqual(error.code, .failedPrecondition, error.message)
            XCTAssertTrue(error.message.contains("Docker socket trusted → any"), error.message)
            XCTAssertTrue(error.message.contains("dockerSocket in allowLoosen"), error.message)
        }
        let outOfRange = Micropod_V1_ApplyMachineProfileRequest.with {
            $0.profile = .with {
                $0.requiredHostPorts = [70000]
                $0.allowLoosen = ["requiredHostPorts"]
            }
        }
        do {
            _ = try await RequestOrigin.$ownerSocket.withValue(true) {
                try await handlers.rigRPC("ApplyMachineProfile", try outOfRange.jsonUTF8Data(), binary: false)
            }
            XCTFail("port 70000 was applied")
        } catch let error as ConnectDecodeError {
            XCTAssertEqual(error.code, .invalidArgument, error.message)
            XCTAssertTrue(error.message.contains("70000 is not a TCP port"), error.message)
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), before)
    }

    func testIsolatedRuntimePolicyBlocksTheProfile() {
        XCTAssertFalse(IsolatedRuntimeRequestPolicy.allows("/api/micropod.v1.RigService/GetMachineProfile"))
        XCTAssertFalse(IsolatedRuntimeRequestPolicy.allows("/api/micropod.v1.RigService/ApplyMachineProfile"))
        XCTAssertFalse(IsolatedRuntimeRequestPolicy.allows("/v1/rig/profile"))
    }
}
