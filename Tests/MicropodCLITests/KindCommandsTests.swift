import Foundation
import XCTest

@testable import MicropodCLI
@testable import MicropodCore
@testable import MicropodRuntime

final class KindCommandsTests: XCTestCase {
    func testRouteStripsGlobalFlags() {
        let r1 = KindCommands.route(["kind", "create", "cluster", "--name", "demo", "--json"])
        XCTAssertEqual(r1?.args, ["create", "cluster", "--name", "demo"])
        XCTAssertEqual(r1?.json, true)

        let r2 = KindCommands.route(["--json", "--no-color", "kind", "get", "clusters"])
        XCTAssertEqual(r2?.args, ["get", "clusters"])
        XCTAssertEqual(r2?.json, true)

        XCTAssertNil(KindCommands.route(["docker", "status"]))
    }

    func testBuildCreateOptionsMergesConfigAndCLIOverrides() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("mp-kind-cli-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let cfgURL = dir.appendingPathComponent("kind.yaml")
        try """
        kind: Cluster
        apiVersion: kind.x-k8s.io/v1alpha4
        name: from-file
        networking:
          apiServerPort: 17443
        nodes:
        - role: control-plane
        - role: worker
        """.write(to: cfgURL, atomically: true, encoding: .utf8)

        let parsed = try parseArgs(
            [
                "--config", cfgURL.path, "--name", "override", "--wait", "45s", "--no-coredns", "--persistent",
                "--retain",
            ],
            boolFlags: ["--no-coredns", "--coredns", "--persistent", "--ephemeral", "--retain", "--quiet"],
            valueFlags: [
                "--name", "--config", "--image", "--kubeconfig", "--wait", "--nodes", "--port", "--cni",
                "--pause-image", "--verbosity",
            ],
            commandName: "kind create cluster"
        )
        let opts = try KindCommands.buildCreateOptions(from: parsed)
        XCTAssertEqual(opts.name, "override")
        XCTAssertEqual(opts.apiServerPort, 17443)
        XCTAssertEqual(opts.workerNodes, 1)
        XCTAssertEqual(opts.waitSeconds, 45.0, accuracy: 0.001)
        XCTAssertFalse(opts.coreDNS)
        XCTAssertTrue(opts.persistent)
        XCTAssertTrue(opts.retain)
    }
}
