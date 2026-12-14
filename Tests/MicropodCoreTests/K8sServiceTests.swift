import Foundation
import XCTest

@testable import MicropodCore

final class K8sServiceTests: XCTestCase {
    private var tmpDir: URL!

    override func setUp() {
        tmpDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("k8s-\(UUID().uuidString)")
        setenv("MICROPOD_K8S_CONFIG", tmpDir.appendingPathComponent("k8s.json").path, 1)
        setenv("MICROPOD_K8S_STATE", tmpDir.appendingPathComponent("k8s-state.json").path, 1)
        setenv("MICROPOD_K8S_KUBECONFIG", tmpDir.appendingPathComponent("kubeconfig").path, 1)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: tmpDir)
        unsetenv("MICROPOD_K8S_CONFIG")
        unsetenv("MICROPOD_K8S_STATE")
        unsetenv("MICROPOD_K8S_KUBECONFIG")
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

    // MARK: - #187 Stop vs Reset, Datastore Versioning & Storage Health

    func testRunArgsAttachesPersistentDataVolumeWhenConfigured() {
        var config = K8sConfig.defaults
        config.dataVolume = "micropod-k3s-data"
        let args = K8sService.runArgs(config)
        XCTAssertTrue(args.contains("micropod-k3s-data:/var/lib/rancher/k3s"))
        let imgIdx = args.firstIndex(of: "server")! - 1
        XCTAssertEqual(args[imgIdx], config.image)
    }

    func testParseK3sSemverAndStorageClassReadiness() {
        let v34 = K8sService.parseK3sSemver(from: "docker.io/rancher/k3s:v1.34.1-k3s1")
        let v33 = K8sService.parseK3sSemver(from: "docker.io/rancher/k3s:v1.33.9-k3s1")
        let v35 = K8sService.parseK3sSemver(from: "rancher/k3s:v1.35.0+k3s1")
        XCTAssertEqual(v34, K3sSemver(major: 1, minor: 34, patch: 1))
        XCTAssertTrue(v33! < v34!)
        XCTAssertTrue(v34! < v35!)
        XCTAssertNil(K8sService.parseK3sSemver(from: "rancher/k3s:latest"))

        let validSC = """
            {"items":[{"metadata":{"name":"local-path"},"provisioner":"rancher.io/local-path"}]}
            """
        XCTAssertTrue(K8sService.storageIsReady(fromJSON: validSC))
        XCTAssertFalse(K8sService.storageIsReady(fromJSON: "{\"items\":[]}"))
        XCTAssertFalse(K8sService.storageIsReady(fromJSON: "{\"items\":[{\"provisioner\":\"\"}]}"))
        XCTAssertFalse(K8sService.storageIsReady(fromJSON: "local-path rancher.io/local-path"))
        XCTAssertFalse(K8sService.storageIsReady(fromJSON: "{not-json"))
    }

    func testUpdateClusterEndpointPreservesUnrelatedContextsAndCerts() {
        let multi = """
            apiVersion: v1
            kind: Config
            clusters:
            - name: prod-cluster
              cluster:
                certificate-authority-data: PROD_CA_DATA
                server: https://10.0.0.10:6443
            - name: micropod-k3s
              cluster:
                certificate-authority-data: LOCAL_CA_DATA
                server: https://192.168.64.8:6443
            current-context: prod-ctx
            """
        let updated = K8sService.updateClusterEndpoint(
            in: multi, clusterName: "micropod-k3s", address: "192.168.64.42")
        XCTAssertTrue(updated.contains("server: https://10.0.0.10:6443"))
        XCTAssertTrue(updated.contains("certificate-authority-data: PROD_CA_DATA"))
        XCTAssertTrue(updated.contains("server: https://192.168.64.42:6443"))
        XCTAssertFalse(updated.contains("192.168.64.8"))
        XCTAssertTrue(updated.contains("current-context: prod-ctx"))
    }

    func testStopPreservesClusterAndKubeconfigWhileResetRemovesOnlyManagedResources() async throws {
        try FileManager.default.createDirectory(at: tmpDir, withIntermediateDirectories: true)
        let argsLog = tmpDir.appendingPathComponent("lifecycle.log")
        let vmStateFile = tmpDir.appendingPathComponent("vm.state")
        let vmIPFile = tmpDir.appendingPathComponent("vm.ip")
        try "absent".write(to: vmStateFile, atomically: true, encoding: .utf8)
        try "192.168.64.8".write(to: vmIPFile, atomically: true, encoding: .utf8)

        let unrelatedKubeconfig = tmpDir.appendingPathComponent("unrelated-kubeconfig")
        let unrelatedContent = "current-context: prod-ctx\nserver: https://prod.example.com:6443\n"
        try unrelatedContent.write(to: unrelatedKubeconfig, atomically: true, encoding: .utf8)

        let script = tmpDir.appendingPathComponent("fake-container-lifecycle")
        let body = """
            #!/bin/sh
            printf '%s\\n' "$*" >> "\(argsLog.path)"
            state=$(cat "\(vmStateFile.path)" 2>/dev/null || echo absent)
            ip=$(cat "\(vmIPFile.path)" 2>/dev/null || echo 192.168.64.8)
            case "$1" in
              run)
                printf 'running' > "\(vmStateFile.path)"
                exit 0
                ;;
              start)
                printf 'running' > "\(vmStateFile.path)"
                exit 0
                ;;
              stop)
                printf 'stopped' > "\(vmStateFile.path)"
                exit 0
                ;;
              rm)
                printf 'absent' > "\(vmStateFile.path)"
                exit 0
                ;;
              volume)
                exit 0
                ;;
              inspect)
                if [ "$state" = "absent" ]; then exit 1; fi
                if [ "$state" = "running" ]; then
                  printf '[{"status":{"networks":[{"ipv4Address":"%s/24"}]}}]\\n' "$ip"
                else
                  printf '[{"status":{"networks":[]}}]\\n'
                fi
                exit 0
                ;;
              exec)
                case "$*" in
                  *"--raw=/readyz"*) printf 'ok\\n' ;;
                  *"get nodes -o json"*)
                    printf '{"items":[{"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}\\n'
                    ;;
                  *"get storageclass -o json"*)
                    printf '{"items":[{"metadata":{"name":"local-path"},"provisioner":"rancher.io/local-path"}]}\\n'
                    ;;
                  *"config view --raw"*)
                    printf 'clusters:\\n- name: micropod-k3s\\n  cluster:\\n    server: https://127.0.0.1:6443\\n'
                    ;;
                esac
                exit 0
                ;;
            esac
            exit 1
            """
        try body.write(to: script, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: script.path)

        let svc = K8sService(client: ContainerCLIClient(executableURL: script))
        var config = K8sConfig.defaults
        config.metalLB = false
        config.dataVolume = "micropod-k3s-data"

        // 1. Initial create via up()
        let up1 = try await svc.up(config) { _ in }
        XCTAssertTrue(up1.exists)
        XCTAssertTrue(up1.running)
        XCTAssertTrue(up1.apiReady)
        XCTAssertTrue(up1.nodeReady)
        XCTAssertTrue(up1.storageReady)
        XCTAssertEqual(up1.phase, .running)
        XCTAssertEqual(up1.address, "192.168.64.8")
        XCTAssertTrue(try String(contentsOf: svc.kubeconfigURL, encoding: .utf8).contains("192.168.64.8:6443"))

        // 2. Non-destructive stop preserves VM, state file, and kubeconfig.
        try await svc.stop(config)
        let stoppedStatus = try await svc.status(name: config.clusterName)
        XCTAssertTrue(stoppedStatus.exists)
        XCTAssertFalse(stoppedStatus.running)
        XCTAssertEqual(stoppedStatus.phase, .stopped)
        XCTAssertEqual(svc.loadState()?.phase, .stopped)
        XCTAssertTrue(FileManager.default.fileExists(atPath: svc.kubeconfigURL.path))

        // 3. Resume after IP change reuses VM (`start`, not `run`) and updates kubeconfig without touching others.
        try "192.168.64.19".write(to: vmIPFile, atomically: true, encoding: .utf8)
        let up2 = try await svc.up(config) { _ in }
        XCTAssertEqual(up2.address, "192.168.64.19")
        XCTAssertTrue(try String(contentsOf: svc.kubeconfigURL, encoding: .utf8).contains("192.168.64.19:6443"))
        XCTAssertEqual(try String(contentsOf: unrelatedKubeconfig, encoding: .utf8), unrelatedContent)

        // 4. Silent downgrade is refused while state is at v1.34.1.
        var downgraded = config
        downgraded.image = "docker.io/rancher/k3s:v1.33.0-k3s1"
        do {
            _ = try await svc.up(downgraded) { _ in }
            XCTFail("Expected silent downgrade to be refused")
        } catch {
            XCTAssertTrue("\(error)".contains("downgrade"))
        }

        // 5. Forward upgrade succeeds and advances persisted state version.
        var upgraded = config
        upgraded.image = "docker.io/rancher/k3s:v1.35.0-k3s1"
        let up3 = try await svc.up(upgraded) { _ in }
        XCTAssertEqual(up3.phase, .running)
        XCTAssertEqual(svc.loadState()?.k3sVersion, K3sSemver(major: 1, minor: 35, patch: 0))

        // 6. Explicit reset removes ONLY this cluster's VM, volume, kubeconfig, and state.
        let receipt = try await svc.reset(upgraded)
        XCTAssertTrue(receipt.removedContainer)
        XCTAssertEqual(receipt.removedDataVolume, "micropod-k3s-data")
        XCTAssertEqual(receipt.removedKubeconfig, svc.kubeconfigURL.path)
        XCTAssertFalse(FileManager.default.fileExists(atPath: svc.kubeconfigURL.path))
        XCTAssertNil(svc.loadState())
        XCTAssertEqual(try String(contentsOf: unrelatedKubeconfig, encoding: .utf8), unrelatedContent)

        let logged = try String(contentsOf: argsLog, encoding: .utf8)
        XCTAssertTrue(logged.contains("stop micropod-k3s"))
        XCTAssertTrue(logged.contains("start micropod-k3s"))
        XCTAssertTrue(logged.contains("volume rm micropod-k3s-data"))
    }

    func testInterruptedStateReconcilesToRuntimeReality() async throws {
        try FileManager.default.createDirectory(at: tmpDir, withIntermediateDirectories: true)
        let script = tmpDir.appendingPathComponent("fake-absent")
        try "#!/bin/sh\nexit 1\n".write(to: script, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: script.path)

        let svc = K8sService(client: ContainerCLIClient(executableURL: script))
        try svc.saveState(
            K8sClusterState(
                clusterName: "micropod-k3s",
                image: K8sConfig.defaults.image,
                k3sVersion: K3sSemver(major: 1, minor: 34, patch: 1),
                phase: .upgrading,
                kubeconfigPath: svc.kubeconfigURL.path))
        let reconciled = try await svc.status(name: "micropod-k3s")
        XCTAssertFalse(reconciled.exists)
        XCTAssertFalse(reconciled.running)
        XCTAssertEqual(reconciled.phase, .absent)
    }
}
