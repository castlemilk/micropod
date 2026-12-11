import Foundation
import MicropodCore
import MicropodRuntime

/// `micropod kind …`: fast, lightweight, `kind`-compatible Kubernetes clusters
/// running natively on Micropod's HVF Linux engine (`rancher/k3s` + static CNI
/// + zero-vsock guest-native image loading). Dispatched before `Services`
/// resolution: requires no Apple container runtime.
enum KindCommands {
    static let helpText = """
        micropod kind — fast, lightweight, kind-compatible Kubernetes on the HVF engine

        Usage:
          micropod kind create cluster [flags]
              --name <name>              cluster name (default: kind)
              --config <file>            kind Cluster YAML config (v1alpha4: name, networking,
                                         nodes, extraPortMappings, extraMounts)
              --image <ref>              k3s node image (default: \(HVFKindService.defaultImage))
              --kubeconfig <path>        kubeconfig to merge into (default: $KUBECONFIG or ~/.kube/config)
              --wait <duration>          timeout waiting for Ready (default: 120s)
              --nodes <N>                total node count including control-plane (default: 1)
              --port <port>              loopback API server port (default: auto)
              --cni <static|flannel>     CNI mode (default: static on 1-node, flannel on multi-node)
              --no-coredns               disable CoreDNS for minimal offline CI clusters
              --persistent               persist datastore in a named volume instead of tmpfs
              --json                     machine-readable JSON summary

          micropod kind delete cluster [--name <name>] [--kubeconfig <path>] [--json]
          micropod kind delete clusters [--all | <name>...] [--kubeconfig <path>] [--json]

          micropod kind get clusters [--json]
          micropod kind get nodes [--name <name> | -A|--all-clusters] [--json]
          micropod kind get kubeconfig [--name <name>] [--internal]
          micropod kind export kubeconfig [--name <name>] [--kubeconfig <path>] [--internal] [--json]
          micropod kind export logs [<dir>] [--name <name>] [--json]

          micropod kind load docker-image <image>... [--name <name>] [--nodes <n1,n2>] [--json]
                                         injects local images directly inside the guest VM (zero vsock;
                                         works for both `micropod kind` and stock `kind` clusters!)
          micropod kind load image-archive <file.tar> [--name <name>] [--nodes <n1,n2>] [--json]

          micropod kind status [--name <name>] [--json]
          micropod kind version [--json]

        Requires privileged containers on the HVF machine (`micropod machine cache policy --privileged host`).
        Respects DOCKER_HOST when set (otherwise connects to the managed HVF machine).
        """

    /// Routes `micropod kind ...` before `Services` resolution, stripping global
    /// flags (`--json`, `--no-color`, `--cli <path>`) wherever they appear.
    static func route(_ argv: [String]) -> (args: [String], json: Bool)? {
        var args = argv
        let json = args.contains("--json")
        args.removeAll { $0 == "--json" || $0 == "--no-color" }
        if let index = args.firstIndex(of: "--cli"), index + 1 < args.count {
            args.removeSubrange(index...index + 1)
        }
        guard args.first == "kind" else { return nil }
        return (Array(args.dropFirst()), json)
    }

    static func main(_ args: [String], json: Bool) async -> Int32 {
        let sub = args.first ?? "help"
        let rest = Array(args.dropFirst())
        do {
            switch sub {
            case "help", "--help", "-h":
                print(helpText)
            case "create":
                try await handleCreate(rest, json: json)
            case "delete":
                try await handleDelete(rest, json: json)
            case "get":
                try await handleGet(rest, json: json)
            case "export":
                try await handleExport(rest, json: json)
            case "load":
                try await handleLoad(rest, json: json)
            case "status":
                try await handleStatus(rest, json: json)
            case "version":
                try handleVersion(rest, json: json)
            default:
                throw UsageError(message: "kind: unknown subcommand '\(sub)' (`micropod kind help`)")
            }
            return ExitCode.ok
        } catch let error as UsageError {
            FileHandle.standardError.write(Data("usage: \(error.message)\n".utf8))
            return ExitCode.usage
        } catch {
            FileHandle.standardError.write(Data("error: \(errorMessage(error))\n".utf8))
            return ExitCode.failure
        }
    }

    // MARK: - Subcommands

    private static func handleCreate(_ args: [String], json: Bool) async throws {
        guard args.first == "cluster" else {
            throw UsageError(message: "kind create expects `cluster` — e.g. `micropod kind create cluster`")
        }
        let parsed = try parseArgs(
            Array(args.dropFirst()),
            boolFlags: ["--no-coredns", "--coredns", "--persistent", "--ephemeral", "--retain", "--quiet"],
            valueFlags: [
                "--name", "--config", "--image", "--kubeconfig", "--wait", "--nodes", "--port", "--cni",
                "--pause-image", "--verbosity",
            ],
            aliases: ["-n": "--name", "-q": "--quiet", "-v": "--verbosity"],
            commandName: "kind create cluster"
        )
        let quiet = parsed.has("--quiet")
        let options = try buildCreateOptions(from: parsed)
        let service = try HVFKindService()
        let result = try await service.createCluster(options) { line in
            if !json && !quiet {
                FileHandle.standardError.write(Data(" • \(line)\n".utf8))
            }
        }
        if json {
            try emitJSON(result)
            return
        }
        if quiet { return }
        let readySec = String(format: "%.2fs", Double(result.readyMS) / 1000.0)
        print(
            "✓ Cluster \"\(result.name)\" ready in \(readySec) (\(result.nodes.count) node\(result.nodes.count == 1 ? "" : "s"), cni=\(result.cni))"
        )
        print("  context:    \(result.context)")
        print("  api:        \(result.server)")
        print("  kubeconfig: \(result.kubeconfigPath)")
        print()
        print("  kubectl cluster-info --context \(result.context)")
    }

    static func buildCreateOptions(from parsed: ParsedArgs) throws -> HVFKindService.CreateOptions {
        var opts = HVFKindService.CreateOptions()
        if let cfgPath = parsed.value("--config") {
            let cfg = try KindClusterConfig.load(fromPath: cfgPath)
            if let name = cfg.name { opts.name = name }
            if let addr = cfg.networking.apiServerAddress, !addr.isEmpty { opts.apiServerAddress = addr }
            if let port = cfg.networking.apiServerPort { opts.apiServerPort = port }
            if let pod = cfg.networking.podSubnet, !pod.isEmpty { opts.podSubnet = pod }
            if let svc = cfg.networking.serviceSubnet, !svc.isEmpty { opts.serviceSubnet = svc }
            if cfg.networking.disableDefaultCNI { opts.disableDefaultCNI = true }
            opts.workerNodes = cfg.workerCount
            opts.extraPortMappings = cfg.controlPlanePortMappings
            opts.extraMounts = cfg.controlPlaneMounts
            opts.controlPlaneLabels = cfg.controlPlaneLabels
            opts.workerNodeConfigs = cfg.workerNodesConfig
            opts.registriesYAML = cfg.k3sRegistriesYAML()
            if let img = cfg.nodes.first?.image, !img.isEmpty, !img.contains("kindest/node") {
                opts.image = img
            }
        }
        if let name = parsed.value("--name") { opts.name = name }
        if let image = parsed.value("--image") { opts.image = image }
        if let pause = parsed.value("--pause-image") { opts.pauseImage = pause }
        if let kube = parsed.value("--kubeconfig") { opts.kubeconfigPath = kube }
        if let waitRaw = parsed.value("--wait") {
            opts.waitSeconds = try KindDurationParser.parseSeconds(waitRaw)
        }
        if let nodesRaw = parsed.value("--nodes") {
            guard let n = Int(nodesRaw), n >= 1, n <= 16 else {
                throw UsageError(message: "--nodes must be an integer between 1 and 16")
            }
            opts.workerNodes = n - 1
        }
        if let portRaw = parsed.value("--port") {
            guard let p = Int(portRaw), p > 0, p <= 65535 else {
                throw UsageError(message: "--port must be a valid TCP port (1..65535)")
            }
            opts.apiServerPort = p
        }
        if let cniRaw = parsed.value("--cni") {
            guard let mode = HVFKindService.CNIMode(rawValue: cniRaw.lowercased()) else {
                throw UsageError(message: "--cni expects 'static' or 'flannel', got '\(cniRaw)'")
            }
            opts.cni = mode
        }
        if parsed.has("--no-coredns") { opts.coreDNS = false }
        if parsed.has("--coredns") { opts.coreDNS = true }
        if parsed.has("--persistent") { opts.persistent = true }
        if parsed.has("--ephemeral") { opts.persistent = false }
        if parsed.has("--retain") { opts.retain = true }
        return opts
    }

    private static func handleDelete(_ args: [String], json: Bool) async throws {
        guard let target = args.first else {
            throw UsageError(message: "kind delete expects `cluster` or `clusters`")
        }
        let service = try HVFKindService()
        switch target {
        case "cluster":
            let parsed = try parseArgs(
                Array(args.dropFirst()),
                boolFlags: [],
                valueFlags: ["--name", "--kubeconfig"],
                aliases: ["-n": "--name"],
                commandName: "kind delete cluster"
            )
            let name = parsed.value("--name") ?? KindNaming.defaultClusterName
            let kube = parsed.value("--kubeconfig")
            let startedAt = ContinuousClock.now
            let existed = try await service.deleteCluster(name: name, kubeconfigPath: kube)
            let ms = elapsedMillis(since: startedAt)
            if json {
                try emitJSON(DeleteClusterResult(deleted: [name], existed: existed, durationMS: ms))
            } else if existed {
                print("Deleted cluster \"\(name)\" in \(ms)ms")
            } else {
                print("Cluster \"\(name)\" not found (cleaned kubeconfig)")
            }
        case "clusters":
            let parsed = try parseArgs(
                Array(args.dropFirst()),
                boolFlags: ["--all", "-A"],
                valueFlags: ["--kubeconfig"],
                aliases: ["-A": "--all"],
                commandName: "kind delete clusters"
            )
            let kube = parsed.value("--kubeconfig")
            let targets: [String]
            if parsed.has("--all") {
                targets = try await service.listClusters()
            } else {
                guard !parsed.positionals.isEmpty else {
                    throw UsageError(message: "kind delete clusters requires cluster names or --all")
                }
                targets = parsed.positionals
            }
            var deleted: [String] = []
            for name in targets {
                if try await service.deleteCluster(name: name, kubeconfigPath: kube) {
                    deleted.append(name)
                    if !json { print("Deleted cluster \"\(name)\"") }
                }
            }
            if json {
                try emitJSON(["deleted": deleted])
            }
        default:
            throw UsageError(message: "kind delete expects `cluster` or `clusters`, got '\(target)'")
        }
    }

    private static func handleGet(_ args: [String], json: Bool) async throws {
        guard let resource = args.first else {
            throw UsageError(message: "kind get expects `clusters`, `nodes`, or `kubeconfig`")
        }
        let service = try HVFKindService()
        switch resource {
        case "clusters":
            let clusters = try await service.listClusters()
            if json {
                try emitJSON(clusters)
            } else {
                for name in clusters { print(name) }
            }
        case "nodes":
            let parsed = try parseArgs(
                Array(args.dropFirst()),
                boolFlags: ["--all-clusters", "--quiet"],
                valueFlags: ["--name", "--verbosity"],
                aliases: ["-n": "--name", "-A": "--all-clusters", "-q": "--quiet", "-v": "--verbosity"],
                commandName: "kind get nodes"
            )
            let name: String? =
                parsed.has("--all-clusters") ? nil : (parsed.value("--name") ?? KindNaming.defaultClusterName)
            let nodes = try await service.listNodes(cluster: name)
            if json {
                try emitJSON(nodes)
            } else {
                for n in nodes { print(n.name) }
            }
        case "kubeconfig":
            let parsed = try parseArgs(
                Array(args.dropFirst()),
                boolFlags: ["--internal"],
                valueFlags: ["--name"],
                aliases: ["-n": "--name"],
                commandName: "kind get kubeconfig"
            )
            let name = parsed.value("--name") ?? KindNaming.defaultClusterName
            let yaml = try await service.getKubeconfig(cluster: name, internalAddress: parsed.has("--internal"))
            print(yaml, terminator: yaml.hasSuffix("\n") ? "" : "\n")
        default:
            throw UsageError(message: "kind get expects `clusters`, `nodes`, or `kubeconfig`, got '\(resource)'")
        }
    }

    private static func handleExport(_ args: [String], json: Bool) async throws {
        guard let target = args.first else {
            throw UsageError(message: "kind export expects `kubeconfig` or `logs`")
        }
        let service = try HVFKindService()
        switch target {
        case "kubeconfig":
            let parsed = try parseArgs(
                Array(args.dropFirst()),
                boolFlags: ["--internal", "--quiet"],
                valueFlags: ["--name", "--kubeconfig", "--verbosity"],
                aliases: ["-n": "--name", "-q": "--quiet", "-v": "--verbosity"],
                commandName: "kind export kubeconfig"
            )
            let name = parsed.value("--name") ?? KindNaming.defaultClusterName
            let dest = try await service.exportKubeconfig(
                cluster: name, kubeconfigPath: parsed.value("--kubeconfig"), internalAddress: parsed.has("--internal"))
            if json {
                try emitJSON(["cluster": name, "context": KindNaming.contextName(for: name), "kubeconfig": dest.path])
            } else if !parsed.has("--quiet") {
                print("Set kubectl context to \"\(KindNaming.contextName(for: name))\" (\(dest.path))")
            }
        case "logs":
            let parsed = try parseArgs(
                Array(args.dropFirst()),
                boolFlags: ["--quiet"],
                valueFlags: ["--name", "--verbosity"],
                aliases: ["-n": "--name", "-q": "--quiet", "-v": "--verbosity"],
                commandName: "kind export logs"
            )
            let name = parsed.value("--name") ?? KindNaming.defaultClusterName
            let dirURL: URL
            if let dirArg = parsed.positionals.first, !dirArg.isEmpty {
                dirURL = URL(fileURLWithPath: (dirArg as NSString).expandingTildeInPath, isDirectory: true)
            } else {
                dirURL = FileManager.default.temporaryDirectory
                    .appendingPathComponent("kind-logs-\(name)-\(Int(Date().timeIntervalSince1970))", isDirectory: true)
            }
            let files = try await service.exportLogs(cluster: name, to: dirURL)
            if json {
                try emitJSON(ExportLogsResult(cluster: name, directory: dirURL.path, files: files.map(\.path)))
            } else if !parsed.has("--quiet") {
                print("Exported logs for cluster \"\(name)\" to: \(dirURL.path)")
            }
        default:
            throw UsageError(message: "kind export expects `kubeconfig` or `logs`, got '\(target)'")
        }
    }

    private static func handleVersion(_ args: [String], json: Bool) throws {
        _ = try parseArgs(
            args,
            boolFlags: ["--quiet"],
            valueFlags: ["--verbosity"],
            aliases: ["-q": "--quiet", "-v": "--verbosity"],
            commandName: "kind version"
        )
        if json {
            try emitJSON(["engine": "micropod-kind", "k3sImage": HVFKindService.defaultImage])
        } else {
            print("micropod kind (k3s \(HVFKindService.defaultImage))")
        }
    }

    private static func handleLoad(_ args: [String], json: Bool) async throws {
        guard let mode = args.first else {
            throw UsageError(message: "kind load expects `docker-image` or `image-archive`")
        }
        let parsed = try parseArgs(
            Array(args.dropFirst()),
            boolFlags: [],
            valueFlags: ["--name", "--nodes"],
            aliases: ["-n": "--name"],
            commandName: "kind load \(mode)"
        )
        let name = parsed.value("--name") ?? KindNaming.defaultClusterName
        let nodeFilter = parsed.value("--nodes")?
            .split(separator: ",")
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty }
        let service = try HVFKindService()

        switch mode {
        case "docker-image":
            guard !parsed.positionals.isEmpty else {
                throw UsageError(message: "kind load docker-image requires one or more image references")
            }
            let result = try await service.loadImages(
                cluster: name, images: parsed.positionals, targetNodes: nodeFilter)
            if json {
                try emitJSON(result)
            } else {
                let mb = String(format: "%.1f MiB", Double(result.bytes) / 1_048_576.0)
                print(
                    "✓ Loaded \(result.images.joined(separator: ", ")) into \(result.nodes.count) node(s) in \(result.durationMS)ms (\(mb), \(result.transport))"
                )
            }
        case "image-archive":
            let path = try parsed.requirePositional(0, "archive.tar")
            let url = URL(fileURLWithPath: (path as NSString).expandingTildeInPath)
            let result = try await service.loadImageArchive(cluster: name, archiveURL: url, targetNodes: nodeFilter)
            if json {
                try emitJSON(result)
            } else {
                let mb = String(format: "%.1f MiB", Double(result.bytes) / 1_048_576.0)
                print(
                    "✓ Loaded archive \(url.lastPathComponent) into \(result.nodes.count) node(s) in \(result.durationMS)ms (\(mb))"
                )
            }
        default:
            throw UsageError(message: "kind load expects `docker-image` or `image-archive`, got '\(mode)'")
        }
    }

    private static func handleStatus(_ args: [String], json: Bool) async throws {
        let parsed = try parseArgs(
            args,
            boolFlags: [],
            valueFlags: ["--name"],
            aliases: ["-n": "--name"],
            commandName: "kind status"
        )
        let name = parsed.value("--name") ?? KindNaming.defaultClusterName
        let service = try HVFKindService()
        let st = try await service.status(cluster: name)
        if json {
            try emitJSON(st)
            return
        }
        if !st.exists {
            print("cluster '\(st.name)' does not exist — run `micropod kind create cluster --name \(st.name)`")
            return
        }
        print("cluster:  \(st.name)")
        print("engine:   \(st.engine)")
        print("state:    \(st.running ? "running" : "stopped")")
        print("context:  \(st.context)")
        if let api = st.apiServer { print("api:      \(api)") }
        print("nodes:    \(st.readyNodes)/\(st.totalNodes) ready (\(st.nodes.map(\.name).joined(separator: ", ")))")
    }

    // MARK: - Helpers

    private static func emitJSON<T: Encodable>(_ value: T) throws {
        let enc = JSONEncoder()
        enc.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        print(String(decoding: try enc.encode(value), as: UTF8.self))
    }

    private static func elapsedMillis(since start: ContinuousClock.Instant) -> Int {
        let d = start.duration(to: .now)
        return Int(d.components.seconds * 1000) + Int(d.components.attoseconds / 1_000_000_000_000_000)
    }
}

private struct ExportLogsResult: Encodable {
    let cluster: String
    let directory: String
    let files: [String]
}

private struct DeleteClusterResult: Encodable {
    let deleted: [String]
    let existed: Bool
    let durationMS: Int

    enum CodingKeys: String, CodingKey {
        case deleted
        case existed
        case durationMS = "duration_ms"
    }
}
