import Foundation
import MicropodCore
import MicropodRuntime

/// `micropod k8s` — the opt-in lightweight Kubernetes engine: one micro-VM
/// running k3s, MetalLB on the vmnet subnet for real LoadBalancer IPs, and a
/// host kubeconfig written under ~/.micropod/k8s/.
enum K8sCommands {
    static func run(_ args: [String], _ services: Services) async throws {
        let service = K8sService(client: services.client)
        let sub = args.first ?? "status"

        switch sub {
        case "enable":
            var config = service.loadConfig() ?? .defaults
            config.enabled = true
            try applyFlags(Array(args.dropFirst()), to: &config)
            try service.saveConfig(config)
            print(
                "k8s engine enabled — \(config.image), \(config.cpus.truncatingRemainder(dividingBy: 1) == 0 ? "\(Int(config.cpus))" : "\(config.cpus)") cpu / \(config.memory)"
            )
            print("run `micropod k8s up` to create the cluster")

        case "disable":
            var config = service.loadConfig() ?? .defaults
            config.enabled = false
            try service.saveConfig(config)
            print(
                "k8s engine disabled (cluster state preserved — `micropod k8s stop` to pause or `micropod k8s reset` to delete)"
            )

        case "up":
            try requireEnabled(service)
            var config = service.loadConfig() ?? .defaults
            try applyFlags(Array(args.dropFirst()), to: &config)
            let status = try await service.up(config) { print("  ▸ \($0)") }
            printSummary(config, status)

        case "stop":
            try requireEnabled(service)
            let config = service.loadConfig() ?? .defaults
            try await service.stop(config)
            print("cluster \(config.clusterName) stopped (datastore, PVCs, and kubeconfig preserved)")
            print("run `micropod k8s up` to resume, or `micropod k8s reset` to delete cluster data")

        case "reset":
            try requireEnabled(service)
            let config = service.loadConfig() ?? .defaults
            let receipt = try await service.reset(config)
            print("cluster \(receipt.clusterName) reset (container removed: \(receipt.removedContainer))")
            if let vol = receipt.removedDataVolume { print("  removed volume:     \(vol)") }
            if let cfg = receipt.removedKubeconfig { print("  removed kubeconfig: \(cfg)") }

        case "down":
            try requireEnabled(service)
            let config = service.loadConfig() ?? .defaults
            let receipt = try await service.reset(config)
            print("cluster \(receipt.clusterName) removed (use `micropod k8s stop` to preserve data next time)")
            if let cfg = receipt.removedKubeconfig { print("  removed kubeconfig: \(cfg)") }

        case "status":
            let config = service.loadConfig() ?? .defaults
            if !service.isEnabled {
                print("k8s engine disabled — `micropod k8s enable` to opt in")
            }
            let status = try await service.status(name: config.clusterName)
            if !status.exists {
                print("no cluster — `micropod k8s up` to create one")
            } else {
                print("cluster:  \(config.clusterName)")
                print("state:    \(status.running ? "running" : "stopped") (phase: \(status.phase.rawValue))")
                if let ip = status.address {
                    print("api:      https://\(ip):6443 (\(status.apiReady ? "ready" : "not ready"))")
                }
                print("node:     \(status.nodeReady ? "ready" : "not ready")")
                print("storage:  \(status.storageReady ? "ready" : "not ready")")
                print("config:   \(service.kubeconfigURL.path)")
            }

        case "kubeconfig":
            print(service.kubeconfigURL.path)

        case "load":
            try requireEnabled(service)
            guard let source = args.dropFirst().first(where: { !$0.hasPrefix("-") }) else {
                throw UsageError(message: "k8s load needs an image ref or a .tar path")
            }
            let url = URL(fileURLWithPath: source)
            let isFile = FileManager.default.fileExists(atPath: url.path)
            let loaded = try await service.loadImage(
                ref: isFile ? nil : source,
                archivePath: isFile ? url : nil
            ) { print("  ▸ \($0)") }
            let mb = loaded.bytes > 0 ? " (\(loaded.bytes / 1_048_576) MB)" : ""
            print("✓ loaded \(loaded.ref)\(mb) — reference it from a pod/deployment image: field")

        case "images":
            try requireEnabled(service)
            let refs = try await service.listImages()
            if refs.isEmpty {
                print("no images in the cluster's containerd — `micropod k8s load <ref>`")
            } else {
                refs.forEach { print($0) }
            }

        case "push":
            try requireEnabled(service)
            guard let ref = args.dropFirst().first(where: { !$0.hasPrefix("-") }) else {
                throw UsageError(message: "k8s push needs an image ref — `micropod k8s push app:dev`")
            }
            let pushed = try await service.pushImage(ref: ref) { print("  ▸ \($0)") }
            print("✓ pushed \(pushed) — pods pulling \(ref) now resolve through the mirror")

        case "native":
            try requireEnabled(service)
            var config = service.loadConfig() ?? .defaults
            config.clusterName =
                args.dropFirst().first(where: { !$0.hasPrefix("-") })
                .flatMap { _ in nil } ?? config.clusterName
            config.clusterName = "native-k3s"
            let vm = try await NativeK8sVM.create(config: config) { print("  ▸ \($0)") }
            print("  ▸ booting")
            try await vm.boot()
            print("  ▸ VM up — direct exec bench (10x)")
            let (times, _) = try await vm.benchExec(["sh", "-c", "true"], iterations: 10)
            print("  ▸ exec ms: \(times.map { String(format: "%.1f", $0) }.joined(separator: " "))")
            print("  ▸ persistent-agent exec bench (10x, no stdio)")
            let atimes = try await vm.benchAgentExec(iterations: 10)
            print("  ▸ agent exec ms: \(atimes.map { String(format: "%.1f", $0) }.joined(separator: " "))")

        case "registry":
            try requireEnabled(service)
            let endpoint = try await service.ensureMirrorRegistry { print("  ▸ \($0)") }
            print(
                "✓ registry mirror at \(endpoint) — enable with `micropod k8s enable --registry-mirror \(endpoint)` then recreate the cluster"
            )

        default:
            throw UsageError(
                message:
                    "unknown k8s command '\(sub)' — expected enable|disable|up|stop|reset|down|status|kubeconfig|load|push|registry|images"
            )
        }
    }

    private static func requireEnabled(_ service: K8sService) throws {
        guard service.isEnabled else {
            throw UsageError(message: "k8s engine is not enabled — run `micropod k8s enable` (or MICROPOD_K8S=1)")
        }
    }

    private static func applyFlags(_ args: [String], to config: inout K8sConfig) throws {
        var i = 0
        while i < args.count {
            let arg = args[i]
            func value() throws -> String {
                i += 1
                guard i < args.count else { throw UsageError(message: "\(arg) needs a value") }
                return args[i]
            }
            switch arg {
            case "--image": config.image = try value()
            case "--memory", "-m": config.memory = try value()
            case "--cpus", "-c":
                guard let n = Double(try value()) else {
                    throw UsageError(message: "--cpus expects a number")
                }
                config.cpus = n
            case "--metallb": config.metalLB = true
            case "--no-metallb": config.metalLB = false
            case "--registry-mirror": config.registryMirror = try value()
            case "--no-registry-mirror": config.registryMirror = nil
            case "--ingress": config.ingress = true
            case "--no-ingress": config.ingress = false
            case "--lb-pool": config.lbPool = try value()
            case "--name": config.clusterName = try value()
            case "--data-volume": config.dataVolume = try value()
            default:
                throw UsageError(message: "unknown k8s flag '\(arg)'")
            }
            i += 1
        }
    }

    private static func printSummary(_ config: K8sConfig, _ status: K8sStatus) {
        print()
        print("✓ kubernetes cluster ready")
        if let ip = status.address {
            print("  api:        https://\(ip):6443")
        }
        print("  kubeconfig: \(status.kubeconfigPath)")
        print("  ingress:    \(config.ingress ? "traefik (on the node address)" : "disabled")")
        if config.metalLB {
            let pool = config.lbPool ?? K8sService.defaultLBPool(ipv4CIDR: "\(status.address ?? "")/24") ?? "?"
            print("  metallb:    \(pool) — `kubectl expose --type=LoadBalancer` gets a real IP")
        }
        print()
        print("  export KUBECONFIG=\(status.kubeconfigPath)")
    }
}
