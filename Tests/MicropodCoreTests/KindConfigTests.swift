import Foundation
import XCTest
import Yams

@testable import MicropodCore

final class KindConfigTests: XCTestCase {
    func testParseV1Alpha4KindClusterConfig() throws {
        let yaml = """
            kind: Cluster
            apiVersion: kind.x-k8s.io/v1alpha4
            name: ci-cluster
            networking:
              apiServerAddress: "127.0.0.1"
              apiServerPort: 16443
              podSubnet: "10.244.0.0/16"
              serviceSubnet: "10.96.0.0/12"
            nodes:
            - role: control-plane
              extraPortMappings:
              - containerPort: 80
                hostPort: 8080
                listenAddress: "127.0.0.1"
                protocol: TCP
              extraMounts:
              - hostPath: /tmp/data
                containerPath: /data
                readOnly: true
            - role: worker
            - role: worker
            """
        let cfg = try KindClusterConfig.parse(yaml: yaml)
        XCTAssertEqual(cfg.name, "ci-cluster")
        XCTAssertEqual(cfg.networking.apiServerAddress, "127.0.0.1")
        XCTAssertEqual(cfg.networking.apiServerPort, 16443)
        XCTAssertEqual(cfg.networking.podSubnet, "10.244.0.0/16")
        XCTAssertEqual(cfg.networking.serviceSubnet, "10.96.0.0/12")
        XCTAssertEqual(cfg.workerCount, 2)
        XCTAssertEqual(cfg.controlPlanePortMappings.count, 1)
        XCTAssertEqual(cfg.controlPlanePortMappings[0].containerPort, 80)
        XCTAssertEqual(cfg.controlPlanePortMappings[0].hostPort, 8080)
        XCTAssertEqual(cfg.controlPlanePortMappings[0].protocol, "tcp")
        XCTAssertEqual(cfg.controlPlaneMounts.count, 1)
        XCTAssertEqual(cfg.controlPlaneMounts[0].hostPath, "/tmp/data")
        XCTAssertEqual(cfg.controlPlaneMounts[0].containerPath, "/data")
        XCTAssertTrue(cfg.controlPlaneMounts[0].readOnly)
    }

    func testParseRejectsInvalidKindOrRole() {
        XCTAssertThrowsError(try KindClusterConfig.parse(yaml: "kind: Pod\n"))
        XCTAssertThrowsError(try KindClusterConfig.parse(yaml: "kind: Cluster\nnodes:\n- role: bogus\n"))
    }

    func testNamingAndStaticCNIConflistHasNoDuplicateDefaultRoute() throws {
        try KindNaming.validateClusterName("kind")
        try KindNaming.validateClusterName("ci-123")
        XCTAssertThrowsError(try KindNaming.validateClusterName(""))
        XCTAssertThrowsError(try KindNaming.validateClusterName("Bad_Name"))
        XCTAssertThrowsError(try KindNaming.validateClusterName("-leading"))

        XCTAssertEqual(KindNaming.contextName(for: "dev"), "kind-dev")
        XCTAssertEqual(KindNaming.controlPlaneContainerName(for: "dev"), "mp-kind-dev-control-plane")
        XCTAssertEqual(KindNaming.workerContainerName(for: "dev", index: 1), "mp-kind-dev-worker")
        XCTAssertEqual(KindNaming.workerContainerName(for: "dev", index: 2), "mp-kind-dev-worker2")

        let cni = KindNaming.staticCNIConflistJSON(podSubnet: "10.244.0.0/16")
        let obj = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(cni.utf8)) as? [String: Any])
        let plugins = try XCTUnwrap(obj["plugins"] as? [[String: Any]])
        let bridge = try XCTUnwrap(plugins.first)
        XCTAssertEqual(bridge["type"] as? String, "bridge")
        XCTAssertEqual(bridge["isDefaultGateway"] as? Bool, true)
        let ipam = try XCTUnwrap(bridge["ipam"] as? [String: Any])
        // Must NOT set routes: [0.0.0.0/0] alongside isDefaultGateway: true (causes EEXIST on pod creation).
        XCTAssertNil(ipam["routes"])
        let ranges = try XCTUnwrap(ipam["ranges"] as? [[[String: Any]]])
        XCTAssertEqual(ranges[0][0]["subnet"] as? String, "10.244.0.0/24")
    }

    func testDurationParser() throws {
        XCTAssertEqual(try KindDurationParser.parseSeconds("60s"), 60.0, accuracy: 0.001)
        XCTAssertEqual(try KindDurationParser.parseSeconds("2m"), 120.0, accuracy: 0.001)
        XCTAssertEqual(try KindDurationParser.parseSeconds("1m30s"), 90.0, accuracy: 0.001)
        XCTAssertEqual(try KindDurationParser.parseSeconds("500ms"), 0.5, accuracy: 0.001)
        XCTAssertThrowsError(try KindDurationParser.parseSeconds("10x"))
        XCTAssertThrowsError(try KindDurationParser.parseSeconds(""))
    }

    func testKubeconfigRewriteMergeAndRemovePreservesOtherContexts() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("mp-kind-test-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let kubeURL = dir.appendingPathComponent("config")

        let existingYAML = """
            apiVersion: v1
            kind: Config
            current-context: prod-cluster
            clusters:
            - name: prod-cluster
              cluster:
                server: https://prod.example.com:6443
            contexts:
            - name: prod-cluster
              context:
                cluster: prod-cluster
                user: prod-user
            users:
            - name: prod-user
              user:
                token: secret-prod
            """
        try existingYAML.write(to: kubeURL, atomically: true, encoding: .utf8)

        let rawK3s = """
            apiVersion: v1
            kind: Config
            clusters:
            - name: default
              cluster:
                certificate-authority-data: Q0E=
                server: https://127.0.0.1:6443
            contexts:
            - name: default
              context:
                cluster: default
                user: default
            current-context: default
            users:
            - name: default
              user:
                client-certificate-data: Q0VSVA==
                client-key-data: S0VZ
            """
        let rewritten = try KindKubeconfig.rewriteK3sKubeconfig(
            rawYAML: rawK3s, clusterName: "fast", serverURL: "https://127.0.0.1:19443")
        try KindKubeconfig.merge(entryYAML: rewritten, into: kubeURL, setCurrentContext: true)

        let mergedRaw = try String(contentsOf: kubeURL, encoding: .utf8)
        let merged = try XCTUnwrap(Yams.load(yaml: mergedRaw) as? [String: Any])
        XCTAssertEqual(merged["current-context"] as? String, "kind-fast")
        let clusters = try XCTUnwrap(merged["clusters"] as? [[String: Any]])
        XCTAssertEqual(clusters.count, 2)
        let fastCluster = try XCTUnwrap(clusters.first { ($0["name"] as? String) == "kind-fast" })
        let inner = try XCTUnwrap(fastCluster["cluster"] as? [String: Any])
        XCTAssertEqual(inner["server"] as? String, "https://127.0.0.1:19443")

        // Idempotent re-merge replaces kind-fast without duplicating.
        let rewritten2 = try KindKubeconfig.rewriteK3sKubeconfig(
            rawYAML: rawK3s, clusterName: "fast", serverURL: "https://127.0.0.1:20443")
        try KindKubeconfig.merge(entryYAML: rewritten2, into: kubeURL, setCurrentContext: true)
        let merged2 = try XCTUnwrap(Yams.load(yaml: try String(contentsOf: kubeURL, encoding: .utf8)) as? [String: Any])
        XCTAssertEqual((merged2["clusters"] as? [[String: Any]])?.count, 2)

        // Remove kind-fast: prod-cluster survives and becomes current-context.
        try KindKubeconfig.remove(clusterName: "fast", from: kubeURL)
        let afterRemove = try XCTUnwrap(
            Yams.load(yaml: try String(contentsOf: kubeURL, encoding: .utf8)) as? [String: Any])
        XCTAssertEqual((afterRemove["clusters"] as? [[String: Any]])?.count, 1)
        XCTAssertEqual(afterRemove["current-context"] as? String, "prod-cluster")
    }

    func testParseLabelsKubeadmPatchesContainerdMirrorsAndEphemeralHostPort() throws {
        let yaml = """
            kind: Cluster
            apiVersion: kind.x-k8s.io/v1alpha4
            name: ingress-test
            networking:
              disableDefaultCNI: true
            containerdConfigPatches:
            - |-
              [plugins."io.containerd.grpc.v1.cri".registry.mirrors."localhost:5000"]
                endpoint = ["http://reg:5000"]
              [plugins."io.containerd.grpc.v1.cri".registry.configs."localhost:5000".tls]
                insecure_skip_verify = true
            nodes:
            - role: control-plane
              labels:
                env: ci
              kubeadmConfigPatches:
              - |
                kind: InitConfiguration
                nodeRegistration:
                  kubeletExtraArgs:
                    node-labels: "ingress-ready=true,tier=edge"
              extraPortMappings:
              - containerPort: 443
                hostPort: 0
                listenAddress: "0.0.0.0"
            - role: worker
              labels:
                pool: gpu
              extraPortMappings:
              - containerPort: 8080
                hostPort: 18080
              extraMounts:
              - hostPath: /tmp/w
                containerPath: /w
            """
        let cfg = try KindClusterConfig.parse(yaml: yaml)
        XCTAssertTrue(cfg.networking.disableDefaultCNI)
        XCTAssertEqual(cfg.controlPlaneLabels["env"], "ci")
        XCTAssertEqual(cfg.controlPlaneLabels["ingress-ready"], "true")
        XCTAssertEqual(cfg.controlPlaneLabels["tier"], "edge")
        XCTAssertEqual(cfg.controlPlanePortMappings.first?.hostPort, 0)
        XCTAssertEqual(cfg.controlPlanePortMappings.first?.listenAddress, "0.0.0.0")
        XCTAssertEqual(cfg.workerNodesConfig.count, 1)
        XCTAssertEqual(cfg.workerNodesConfig[0].labels["pool"], "gpu")
        XCTAssertEqual(cfg.workerNodesConfig[0].extraPortMappings.first?.hostPort, 18080)
        XCTAssertEqual(cfg.workerNodesConfig[0].extraMounts.first?.containerPath, "/w")
        let regYAML = try XCTUnwrap(cfg.k3sRegistriesYAML())
        XCTAssertTrue(regYAML.contains("localhost:5000"))
        XCTAssertTrue(regYAML.contains("http://reg:5000"))
        XCTAssertTrue(regYAML.contains("insecure_skip_verify: true"))
    }
}
