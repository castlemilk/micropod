import Foundation
import MicropodCore
import Testing

@testable import MicropodRuntime

@Suite("HVF Kind Service")
struct HVFKindServiceTests {
    @Test("Control-plane and worker create bodies apply labels, ephemeral hostPort, disableDefaultCNI, and registries")
    func createBodyBuilderConformance() throws {
        let service = try HVFKindService(environment: [:])
        var opts = HVFKindService.CreateOptions(name: "demo")
        opts.disableDefaultCNI = true
        opts.controlPlaneLabels = ["ingress-ready": "true"]
        opts.extraPortMappings = [
            KindClusterConfig.PortMapping(containerPort: 80, hostPort: 0, listenAddress: "127.0.0.1", protocol: "tcp")
        ]
        opts.registriesYAML = "mirrors:\n  localhost:5000:\n    endpoint:\n      - http://reg:5000\n"

        let cpBody = service.buildControlPlaneCreateBody(
            options: opts,
            containerName: "mp-kind-demo-control-plane",
            apiPort: 16443,
            listenAddress: "127.0.0.1",
            cni: .static,
            networkName: "mp-kind-demo",
            token: "tok"
        )
        let cpHost = try #require(cpBody["HostConfig"] as? [String: Any])
        let cpPorts = try #require(cpHost["PortBindings"] as? [String: [[String: String]]])
        #expect(cpPorts["80/tcp"]?.first?["HostPort"] == "")
        let cpTmpfs = try #require(cpHost["Tmpfs"] as? [String: String])
        #expect(cpTmpfs["/var/log"] != nil)
        #expect(cpTmpfs["/var/lib/cni"] != nil)
        let cpCmd = try #require((cpBody["Cmd"] as? [String])?.first)
        #expect(cpCmd.contains("/etc/rancher/k3s/registries.yaml"))
        #expect(!cpCmd.contains("10-micropod.conflist"))
        #expect(cpCmd.contains("--node-label=ingress-ready=true"))
        #expect(cpCmd.contains("--pause-image="))
        #expect(cpCmd.contains("--kube-apiserver-arg=profiling=false"))

        let workerCfg = KindClusterConfig.Node(
            role: "worker",
            extraPortMappings: [
                KindClusterConfig.PortMapping(containerPort: 9090, hostPort: 19090, listenAddress: "127.0.0.1")
            ],
            extraMounts: [KindClusterConfig.ExtraMount(hostPath: "/tmp/w", containerPath: "/w", readOnly: true)],
            labels: ["pool": "fast"]
        )
        let wBody = service.buildWorkerCreateBody(
            options: opts,
            containerName: "mp-kind-demo-worker",
            serverURL: "https://172.18.0.2:6443",
            token: "tok",
            networkName: "mp-kind-demo",
            nodeConfig: workerCfg
        )
        let wHost = try #require(wBody["HostConfig"] as? [String: Any])
        let wPorts = try #require(wHost["PortBindings"] as? [String: [[String: String]]])
        #expect(wPorts["9090/tcp"]?.first?["HostPort"] == "19090")
        let wBinds = try #require(wHost["Binds"] as? [String])
        #expect(wBinds == ["/tmp/w:/w:ro"])
        let wCmd = try #require((wBody["Cmd"] as? [String])?.first)
        #expect(wCmd.contains("--node-label=pool=fast"))
        #expect(wCmd.contains("--pause-image="))
        #expect(wCmd.contains("/etc/rancher/k3s/registries.yaml"))
    }
}
