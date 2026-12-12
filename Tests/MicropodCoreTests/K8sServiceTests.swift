import Foundation
import XCTest

@testable import MicropodCore

final class K8sServiceTests: XCTestCase {
    private var tmpDir: URL!

    override func setUp() {
        tmpDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("k8s-\(UUID().uuidString)")
        setenv("MICROPOD_K8S_CONFIG", tmpDir.appendingPathComponent("k8s.json").path, 1)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: tmpDir)
        unsetenv("MICROPOD_K8S_CONFIG")
    }

    private func service() -> K8sService {
        K8sService(client: ContainerCLIClient())
    }

    // MARK: - enablement

    func testDisabledByDefault() throws {
        XCTAssertNil(service().loadConfig())
        unsetenv("MICROPOD_K8S")
        XCTAssertFalse(service().isEnabled)
    }

    func testEnableWritesConfig() throws {
        try service().saveConfig(.defaults)
        XCTAssertTrue(service().isEnabled)
        let loaded = try XCTUnwrap(service().loadConfig())
        XCTAssertEqual(loaded, .defaults)
    }

    func testEnvVarForceEnables() throws {
        setenv("MICROPOD_K8S", "1", 1)
        defer { unsetenv("MICROPOD_K8S") }
        XCTAssertTrue(service().isEnabled)
    }

    // MARK: - run argv

    func testRunArgsCarryThePrivilegesK3sNeeds() {
        let args = K8sService.runArgs(.defaults)
        XCTAssertTrue(args.contains("--cap-add"))
        XCTAssertTrue(args.contains("ALL"))
        XCTAssertTrue(args.contains("--read-only-path"))
        XCTAssertTrue(args.contains("--masked-path"))
        XCTAssertTrue(args.contains("NONE"))
        XCTAssertTrue(args.contains("server"))
        XCTAssertTrue(args.contains("--disable=servicelb"))
        XCTAssertFalse(args.contains("--disable=traefik"))
    }

    func testRunArgsDisableIngressWhenUnset() {
        var config = K8sConfig.defaults
        config.ingress = false
        XCTAssertTrue(K8sService.runArgs(config).contains("--disable=traefik"))
    }

    func testRunArgsShape() {
        var config = K8sConfig.defaults
        config.clusterName = "test-k3s"
        config.memory = "2G"
        config.cpus = 4
        let args = K8sService.runArgs(config)
        XCTAssertEqual(args.first, "run")
        XCTAssertTrue(args.contains("--detach") || args.contains("-d"))
        let nameIdx = args.firstIndex(of: "--name")
        XCTAssertNotNil(nameIdx)
        XCTAssertEqual(args[nameIdx! + 1], "test-k3s")
        // image is the last positional before `server`
        let imgIdx = args.firstIndex(of: "server")! - 1
        XCTAssertEqual(args[imgIdx], "docker.io/rancher/k3s:v1.34.1-k3s1")
    }

    // MARK: - kubeconfig rewrite

    func testKubeconfigRewritePointsAtVMAddress() {
        let raw = "clusters:\n- cluster:\n    server: https://127.0.0.1:6443\n"
        XCTAssertEqual(
            K8sService.rewriteKubeconfig(raw, address: "192.168.64.8"),
            "clusters:\n- cluster:\n    server: https://192.168.64.8:6443\n")
    }

    // MARK: - MetalLB pool derivation

    func testDefaultPoolIsSubnetTail() {
        XCTAssertEqual(
            K8sService.defaultLBPool(ipv4CIDR: "192.168.64.8/24"),
            "192.168.64.240-192.168.64.250")
        XCTAssertEqual(
            K8sService.defaultLBPool(ipv4CIDR: "10.211.55.3/24"),
            "10.211.55.240-10.211.55.250")
        XCTAssertNil(K8sService.defaultLBPool(ipv4CIDR: "not-an-ip"))
    }

    func testPoolManifestEmbedsRange() {
        let yaml = K8sService.poolManifest("192.168.64.240-192.168.64.250")
        XCTAssertTrue(yaml.contains("kind: IPAddressPool"))
        XCTAssertTrue(yaml.contains("kind: L2Advertisement"))
        XCTAssertTrue(yaml.contains("192.168.64.240-192.168.64.250"))
        XCTAssertTrue(yaml.contains("metallb-system"))
    }

    // MARK: - Image ref normalization (kubelet resolves to docker.io/…)

    func testQualifiedRefNormalizesLikeDocker() {
        XCTAssertEqual(K8sService.qualifiedRef("redis"), "docker.io/library/redis:latest")
        XCTAssertEqual(K8sService.qualifiedRef("redis:alpine"), "docker.io/library/redis:alpine")
        XCTAssertEqual(K8sService.qualifiedRef("org/img:1"), "docker.io/org/img:1")
        XCTAssertEqual(
            K8sService.qualifiedRef("quay.io/metallb/controller:v0.14.9"),
            "quay.io/metallb/controller:v0.14.9")
        XCTAssertEqual(K8sService.qualifiedRef("localhost:5000/img"), "localhost:5000/img:latest")
        XCTAssertEqual(K8sService.qualifiedRef("ghcr.io/x/y"), "ghcr.io/x/y:latest")
    }

    // MARK: - Node readiness parsing (structured JSON conditions)

    func testNodesAreReadyAcceptsSingleNodeWithReadyTrue() {
        let json = """
            {
              "apiVersion": "v1",
              "kind": "List",
              "items": [
                {
                  "metadata": { "name": "micropod-k3s" },
                  "status": {
                    "conditions": [
                      { "type": "MemoryPressure", "status": "False" },
                      { "type": "DiskPressure", "status": "False" },
                      { "type": "Ready", "status": "True" }
                    ]
                  }
                }
              ]
            }
            """
        XCTAssertTrue(K8sService.nodesAreReady(fromJSON: json))
    }

    func testNodesAreReadyRejectsFalseUnknownNotReadyEmptyMissingAndMalformed() {
        let readyFalse = """
            {"items":[{"status":{"conditions":[{"type":"Ready","status":"False"}]}}]}
            """
        let readyUnknown = """
            {"items":[{"status":{"conditions":[{"type":"Ready","status":"Unknown"}]}}]}
            """
        let readyLowercase = """
            {"items":[{"status":{"conditions":[{"type":"Ready","status":"true"}]}}]}
            """
        let zeroNodes = """
            {"items":[]}
            """
        let missingItems = "{}"
        let missingStatus = """
            {"items":[{"metadata":{"name":"node-1"}}]}
            """
        let missingConditions = """
            {"items":[{"status":{}}]}
            """
        let missingReadyCondition = """
            {"items":[{"status":{"conditions":[{"type":"DiskPressure","status":"False"}]}}]}
            """
        let plainTextNotReady = "micropod-k3s   NotReady   control-plane,master   10s   v1.34.1+k3s1\n"
        let plainTextReady = "micropod-k3s   Ready   control-plane,master   10s   v1.34.1+k3s1\n"
        let malformedJSON = "{\"items\":[{\"status\":"

        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: readyFalse))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: readyUnknown))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: readyLowercase))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: zeroNodes))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: missingItems))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: missingStatus))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: missingConditions))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: missingReadyCondition))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: plainTextNotReady))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: plainTextReady))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: malformedJSON))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: ""))
    }

    func testNodesAreReadyRequiresAllNodesReadyInMultiNodeCluster() {
        let allReady = """
            {
              "items": [
                {"metadata":{"name":"node-1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
                {"metadata":{"name":"node-2"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}
              ]
            }
            """
        let secondNotReady = """
            {
              "items": [
                {"metadata":{"name":"node-1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
                {"metadata":{"name":"node-2"},"status":{"conditions":[{"type":"Ready","status":"False"}]}}
              ]
            }
            """
        let secondMissingConditions = """
            {
              "items": [
                {"metadata":{"name":"node-1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
                {"metadata":{"name":"node-2"},"status":{}}
              ]
            }
            """
        XCTAssertTrue(K8sService.nodesAreReady(fromJSON: allReady))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: secondNotReady))
        XCTAssertFalse(K8sService.nodesAreReady(fromJSON: secondMissingConditions))
    }

    func testStatusRequestsJSONAndSeparatesRunningFromNodeReady() async throws {
        try FileManager.default.createDirectory(at: tmpDir, withIntermediateDirectories: true)
        let argsLog = tmpDir.appendingPathComponent("args.log")
        let responseFile = tmpDir.appendingPathComponent("nodes.out")
        let exitFile = tmpDir.appendingPathComponent("kubectl.exit")
        let script = tmpDir.appendingPathComponent("fake-container")
        let body = """
            #!/bin/sh
            printf '%s\\n' "$*" >> "\(argsLog.path)"
            case "$1" in
              inspect)
                printf '[{"status":{"networks":[{"ipv4Address":"192.168.64.8/24"}]}}]\\n'
                exit 0
                ;;
              exec)
                code=$(cat "\(exitFile.path)" 2>/dev/null || echo 0)
                cat "\(responseFile.path)" 2>/dev/null || true
                exit "$code"
                ;;
              *)
                exit 1
                ;;
            esac
            """
        try body.write(to: script, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: script.path)

        let svc = K8sService(client: ContainerCLIClient(executableURL: script))

        // Running container with Ready=False reports running=true, nodeReady=false.
        try "{\"items\":[{\"status\":{\"conditions\":[{\"type\":\"Ready\",\"status\":\"False\"}]}}]}\n"
            .write(to: responseFile, atomically: true, encoding: .utf8)
        try "0\n".write(to: exitFile, atomically: true, encoding: .utf8)
        let notReady = try await svc.status(name: "micropod-k3s")
        XCTAssertTrue(notReady.exists)
        XCTAssertTrue(notReady.running)
        XCTAssertEqual(notReady.address, "192.168.64.8")
        XCTAssertFalse(notReady.nodeReady)

        // Plain-text "NotReady" (which contains the substring "Ready") stays false.
        try "micropod-k3s   NotReady   control-plane   5s   v1.34.1+k3s1\n"
            .write(to: responseFile, atomically: true, encoding: .utf8)
        let plainNotReady = try await svc.status(name: "micropod-k3s")
        XCTAssertTrue(plainNotReady.running)
        XCTAssertFalse(plainNotReady.nodeReady)

        // Command failure reports running=true, nodeReady=false.
        try "{\"items\":[{\"status\":{\"conditions\":[{\"type\":\"Ready\",\"status\":\"True\"}]}}]}\n"
            .write(to: responseFile, atomically: true, encoding: .utf8)
        try "1\n".write(to: exitFile, atomically: true, encoding: .utf8)
        let failedKubectl = try await svc.status(name: "micropod-k3s")
        XCTAssertTrue(failedKubectl.running)
        XCTAssertFalse(failedKubectl.nodeReady)

        // Ready=True with exit 0 reports running=true, nodeReady=true.
        try "0\n".write(to: exitFile, atomically: true, encoding: .utf8)
        let ready = try await svc.status(name: "micropod-k3s")
        XCTAssertTrue(ready.exists)
        XCTAssertTrue(ready.running)
        XCTAssertTrue(ready.nodeReady)

        // Verify kubectl was invoked with structured JSON output, not --no-headers.
        let logged = try String(contentsOf: argsLog, encoding: .utf8)
        XCTAssertTrue(logged.contains("exec micropod-k3s kubectl get nodes -o json"), logged)
        XCTAssertFalse(logged.contains("--no-headers"), logged)
    }
}
