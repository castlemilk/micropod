import Darwin
import Foundation
import MicropodCore

/// Lightweight, fast, `kind`-compatible Kubernetes clusters running natively
/// on Micropod's Hypervisor.framework Linux engine via `rancher/k3s`.
///
/// Compared to stock `kind` (systemd + kubeadm + etcd + 1.1 GB node image):
/// - No systemd, no kubeadm, no etcd WAL fsync storm (SQLite/kine, tmpfs-backed
///   by default for ephemeral clusters)
/// - Single-node static bridge CNI (`--flannel-backend=none`) for 0 ms CNI init
/// - Non-overlapping CIDRs (`10.244.0.0/16`, `10.96.0.0/12`) so pods never
///   collide with Micropod's VM uplink (`10.42.0.0/24`, `10.43.0.0/24`)
/// - Zero-vsock guest-native image loading via `POST /micropod/containers/{id}/import-image`
///   (also accelerates image loads into stock `kind` clusters!)
public struct HVFKindService: Sendable {
    public static let defaultImage = "docker.io/rancher/k3s:v1.34.1-k3s1"
    public static let defaultPauseImage = "registry.k8s.io/pause:3.10"
    public static let defaultPodSubnet = "10.244.0.0/16"
    public static let defaultServiceSubnet = "10.96.0.0/12"

    public static let labelCluster = "io.micropod.k8s.cluster"
    public static let labelKindCluster = "io.x-k8s.kind.cluster"
    public static let labelRole = "io.micropod.k8s.role"
    public static let labelEngine = "io.micropod.k8s.engine"
    public static let labelAPIPort = "io.micropod.k8s.api-port"
    public static let labelCNI = "io.micropod.k8s.cni"
    public static let labelContainerdSock = "io.micropod.k8s.containerd-sock"

    public enum CNIMode: String, Sendable, Codable, Equatable {
        case `static`
        case flannel
    }

    public struct CreateOptions: Sendable, Equatable {
        public var name: String
        public var image: String
        public var pauseImage: String
        public var kubeconfigPath: String?
        public var waitSeconds: TimeInterval
        public var workerNodes: Int
        public var apiServerPort: Int?
        public var apiServerAddress: String
        public var podSubnet: String
        public var serviceSubnet: String
        public var cni: CNIMode
        public var disableDefaultCNI: Bool
        public var coreDNS: Bool
        public var persistent: Bool
        public var retain: Bool
        public var extraPortMappings: [KindClusterConfig.PortMapping]
        public var extraMounts: [KindClusterConfig.ExtraMount]
        public var controlPlaneLabels: [String: String]
        public var workerNodeConfigs: [KindClusterConfig.Node]
        public var registriesYAML: String?

        public init(
            name: String = KindNaming.defaultClusterName,
            image: String = HVFKindService.defaultImage,
            pauseImage: String = HVFKindService.defaultPauseImage,
            kubeconfigPath: String? = nil,
            waitSeconds: TimeInterval = 120,
            workerNodes: Int = 0,
            apiServerPort: Int? = nil,
            apiServerAddress: String = "127.0.0.1",
            podSubnet: String = HVFKindService.defaultPodSubnet,
            serviceSubnet: String = HVFKindService.defaultServiceSubnet,
            cni: CNIMode = .static,
            disableDefaultCNI: Bool = false,
            coreDNS: Bool = true,
            persistent: Bool = false,
            retain: Bool = false,
            extraPortMappings: [KindClusterConfig.PortMapping] = [],
            extraMounts: [KindClusterConfig.ExtraMount] = [],
            controlPlaneLabels: [String: String] = [:],
            workerNodeConfigs: [KindClusterConfig.Node] = [],
            registriesYAML: String? = nil
        ) {
            self.name = name
            self.image = image
            self.pauseImage = pauseImage
            self.kubeconfigPath = kubeconfigPath
            self.waitSeconds = waitSeconds
            self.workerNodes = workerNodes
            self.apiServerPort = apiServerPort
            self.apiServerAddress = apiServerAddress
            self.podSubnet = podSubnet
            self.serviceSubnet = serviceSubnet
            self.cni = cni
            self.disableDefaultCNI = disableDefaultCNI
            self.coreDNS = coreDNS
            self.persistent = persistent
            self.retain = retain
            self.extraPortMappings = extraPortMappings
            self.extraMounts = extraMounts
            self.controlPlaneLabels = controlPlaneLabels
            self.workerNodeConfigs = workerNodeConfigs
            self.registriesYAML = registriesYAML
        }
    }

    public struct ClusterNode: Sendable, Equatable, Codable {
        public var id: String
        public var name: String
        public var cluster: String
        public var role: String
        public var engine: String
        public var state: String
        public var apiPort: Int?
        public var containerdSocket: String
    }

    public struct CreateResult: Sendable, Equatable, Codable {
        public var name: String
        public var context: String
        public var server: String
        public var kubeconfigPath: String
        public var nodes: [String]
        public var cni: String
        public var persistent: Bool
        public var createMS: Int
        public var readyMS: Int
    }

    public struct ClusterStatus: Sendable, Equatable, Codable {
        public var name: String
        public var exists: Bool
        public var running: Bool
        public var engine: String
        public var context: String
        public var apiServer: String?
        public var readyNodes: Int
        public var totalNodes: Int
        public var nodes: [ClusterNode]
    }

    public struct ImageLoadResult: Sendable, Equatable, Codable {
        public var cluster: String
        public var images: [String]
        public var nodes: [String]
        public var bytes: Int64
        public var durationMS: Int
        public var transport: String
    }

    public let environment: [String: String]
    private let explicitDocker: DockerClient?
    private let machine: HVFMachineClient?

    public init(
        docker: DockerClient? = nil,
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) throws {
        self.environment = environment
        if let docker {
            self.explicitDocker = docker
            self.machine = nil
        } else if let rawHost = environment["DOCKER_HOST"], !rawHost.isEmpty {
            let endpoint = try DockerClient.Endpoint.parse(rawHost)
            self.explicitDocker = DockerClient(endpoint: endpoint, apiVersion: HVFMachineClient.apiVersion)
            self.machine = nil
        } else {
            self.explicitDocker = nil
            self.machine = HVFMachineClient(environment: environment)
        }
    }

    private func resolveDocker(ensureRunning: Bool) async throws -> DockerClient {
        if let explicitDocker {
            return explicitDocker
        }
        guard let machine else {
            throw MicropodError.message("unavailable: HVF machine client not configured")
        }
        if ensureRunning {
            try await machine.ensureRunning()
        }
        return machine.docker
    }

    private func isReachable() -> Bool {
        if let explicitDocker { return explicitDocker.reachable }
        return machine?.isServing ?? false
    }

    // MARK: - Cluster Lifecycle

    public func createCluster(
        _ options: CreateOptions,
        progress: @Sendable (String) -> Void = { _ in }
    ) async throws -> CreateResult {
        try KindNaming.validateClusterName(options.name)
        let startedAt = ContinuousClock.now
        let docker = try await resolveDocker(ensureRunning: true)
        let engine = DockerEngine(client: docker)

        try await requirePrivilegedCapability(docker: docker)

        // Check for existing cluster with the same name.
        let existing = try await discoverNodes(cluster: options.name, docker: docker)
        if !existing.isEmpty {
            throw MicropodError.message(
                "alreadyExists: cluster '\(options.name)' already exists — run `micropod kind delete cluster --name \(options.name)` first"
            )
        }

        // Multi-node uses flannel host-gw across the cluster bridge network unless
        // disableDefaultCNI is explicitly requested.
        let effectiveCNI: CNIMode =
            options.disableDefaultCNI ? .static : (options.workerNodes > 0 ? .flannel : options.cni)
        let apiPort = try options.apiServerPort ?? allocateLoopbackPort()
        let listenAddr = options.apiServerAddress.isEmpty ? "127.0.0.1" : options.apiServerAddress

        // Ensure node image and pause image concurrently so offline pods work on
        // both 1-node and multi-node clusters with zero extra RTT.
        progress("Ensuring node image (\(options.image)) ...")
        async let ensureNode: Void = ensureImage(options.image, docker: docker)
        async let ensurePause: Void = ensureImage(options.pauseImage, docker: docker)
        _ = try await (ensureNode, ensurePause)

        // Create dedicated bridge network for multi-node clusters.
        var networkName: String? = nil
        var clusterToken: String? = nil
        if options.workerNodes > 0 {
            let net = KindNaming.networkName(for: options.name)
            try await ensureNetwork(net, docker: docker)
            networkName = net
            clusterToken = "mpk3s-\(UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased())"
        }

        // Prepare control-plane container.
        let cpName = KindNaming.controlPlaneContainerName(for: options.name)
        progress("Starting control-plane (\(cpName)) ...")
        let cpBody = buildControlPlaneCreateBody(
            options: options,
            containerName: cpName,
            apiPort: apiPort,
            listenAddress: listenAddr,
            cni: effectiveCNI,
            networkName: networkName,
            token: clusterToken
        )

        var createdContainers: [String] = []
        let rollback: @Sendable ([String], String?) async -> Void = { containers, net in
            await withTaskGroup(of: Void.self) { group in
                for c in containers {
                    group.addTask {
                        _ = try? await docker.request(
                            "DELETE", "/containers/\(Self.escape(c))", query: ["force": "1", "v": "1"])
                    }
                }
            }
            if let net {
                _ = try? await docker.request("DELETE", "/networks/\(Self.escape(net))")
            }
        }

        do {
            let created = try docker.check(
                try await docker.request("POST", "/containers/create", query: ["name": cpName], json: cpBody))
            guard let cpID = (try created.json() as? [String: Any])?["Id"] as? String, !cpID.isEmpty else {
                throw MicropodError.message("internal: docker create returned no container id")
            }
            createdContainers.append(cpID)
            try docker.check(try await docker.request("POST", "/containers/\(escape(cpID))/start"))

            let deadline = startedAt.advanced(by: .seconds(max(options.waitSeconds, 15)))
            var nodeNames = [cpName]
            var workerIDs: [String] = []

            // Launch all worker nodes IN PARALLEL immediately after control-plane starts!
            // cpIP is already assigned on networkName at start time, so workers boot
            // containerd + kubelet concurrently while apiserver initializes (overlapping ~4-6s).
            if options.workerNodes > 0, let net = networkName, let token = clusterToken {
                let cpIP = try await containerNetworkIP(containerID: cpID, network: net, docker: docker)
                progress("Starting \(options.workerNodes) worker node(s) in parallel ...")
                let serverURL = "https://\(cpIP):6443"
                let launched = try await withThrowingTaskGroup(of: (Int, String, String).self) { group in
                    for idx in 1...options.workerNodes {
                        let wName = KindNaming.workerContainerName(for: options.name, index: idx)
                        let workerCfg =
                            idx <= options.workerNodeConfigs.count ? options.workerNodeConfigs[idx - 1] : nil
                        let wBody = buildWorkerCreateBody(
                            options: options,
                            containerName: wName,
                            serverURL: serverURL,
                            token: token,
                            networkName: net,
                            nodeConfig: workerCfg
                        )
                        group.addTask {
                            let created = try docker.check(
                                try await docker.request(
                                    "POST", "/containers/create", query: ["name": wName], json: wBody))
                            guard let wid = (try created.json() as? [String: Any])?["Id"] as? String, !wid.isEmpty
                            else {
                                throw MicropodError.message("internal: docker create worker returned no id")
                            }
                            try docker.check(try await docker.request("POST", "/containers/\(Self.escape(wid))/start"))
                            return (idx, wid, wName)
                        }
                    }
                    var items: [(Int, String, String)] = []
                    for try await item in group { items.append(item) }
                    return items.sorted { $0.0 < $1.0 }
                }
                for (_, wid, wName) in launched {
                    createdContainers.append(wid)
                    workerIDs.append(wid)
                    nodeNames.append(wName)
                }
            }

            let allNodeIDs = [cpID] + workerIDs
            let createElapsedMS = elapsedMillis(since: startedAt)

            // Inject pause image directly inside the guest in parallel across all nodes
            // as soon as their k3s containerd sockets appear (zero critical-path latency!).
            let pauseTask = Task {
                await self.preloadPauseImages(
                    containerIDs: allNodeIDs, pauseImage: options.pauseImage, docker: docker, engine: engine,
                    until: deadline)
            }

            // Wait for k3s.yaml kubeconfig to be written, then wait for API /readyz +
            // all nodes Ready + default ServiceAccount in one low-CPU pass (no 70 MiB
            // k3s kubectl forks before TCP :6443 is even listening!).
            progress("Waiting for Kubernetes API & \(allNodeIDs.count) node(s) Ready ...")
            let rawKubeconfig = try await waitForKubeconfig(containerID: cpID, engine: engine, until: deadline)
            try await waitForClusterReady(
                containerID: cpID, expectedNodes: allNodeIDs.count, engine: engine, until: deadline)
            await pauseTask.value

            // Rewrite & merge kubeconfig with standard `kind-<name>` context.
            let serverURL = "https://\(listenAddr):\(apiPort)"
            let clusterYAML = try KindKubeconfig.rewriteK3sKubeconfig(
                rawYAML: rawKubeconfig,
                clusterName: options.name,
                serverURL: serverURL
            )
            let kubeconfigDest = KindKubeconfig.resolvePath(explicit: options.kubeconfigPath, environment: environment)
            try KindKubeconfig.merge(entryYAML: clusterYAML, into: kubeconfigDest, setCurrentContext: true)
            try? writeClusterCacheKubeconfig(clusterYAML, clusterName: options.name)

            let readyElapsedMS = elapsedMillis(since: startedAt)
            return CreateResult(
                name: options.name,
                context: KindNaming.contextName(for: options.name),
                server: serverURL,
                kubeconfigPath: kubeconfigDest.path,
                nodes: nodeNames,
                cni: options.disableDefaultCNI ? "none" : effectiveCNI.rawValue,
                persistent: options.persistent,
                createMS: createElapsedMS,
                readyMS: readyElapsedMS
            )
        } catch {
            if !options.retain {
                await rollback(createdContainers, networkName)
            }
            throw error
        }
    }

    public func deleteCluster(
        name: String,
        kubeconfigPath: String? = nil
    ) async throws -> Bool {
        try KindNaming.validateClusterName(name)
        let kubeURL = KindKubeconfig.resolvePath(explicit: kubeconfigPath, environment: environment)
        guard isReachable() else {
            try? KindKubeconfig.remove(clusterName: name, from: kubeURL)
            return false
        }
        let docker = try await resolveDocker(ensureRunning: false)
        let nodes = try await discoverNodes(cluster: name, docker: docker)
        if nodes.isEmpty {
            try? KindKubeconfig.remove(clusterName: name, from: kubeURL)
            return false
        }
        // Remove all node containers concurrently with force + anonymous volume cleanup.
        await withTaskGroup(of: Void.self) { group in
            for node in nodes {
                group.addTask {
                    _ = try? await docker.request(
                        "DELETE", "/containers/\(Self.escape(node.id))", query: ["force": "1", "v": "1"])
                }
            }
        }
        // Clean up dedicated bridge network and persistent data volume concurrently.
        let net = KindNaming.networkName(for: name)
        let vol = KindNaming.dataVolumeName(for: name)
        await withTaskGroup(of: Void.self) { group in
            group.addTask {
                _ = try? await docker.request("DELETE", "/networks/\(Self.escape(net))")
            }
            group.addTask {
                _ = try? await docker.request("DELETE", "/volumes/\(Self.escape(vol))", query: ["force": "1"])
            }
        }

        try? KindKubeconfig.remove(clusterName: name, from: kubeURL)
        removeClusterCacheKubeconfig(clusterName: name)
        return true
    }

    public func listClusters() async throws -> [String] {
        guard isReachable() else { return [] }
        let docker = try await resolveDocker(ensureRunning: false)
        let nodes = try await discoverNodes(cluster: nil, docker: docker)
        return Array(Set(nodes.map(\.cluster))).sorted()
    }

    public func listNodes(cluster: String?) async throws -> [ClusterNode] {
        if let cluster { try KindNaming.validateClusterName(cluster) }
        guard isReachable() else { return [] }
        let docker = try await resolveDocker(ensureRunning: false)
        return try await discoverNodes(cluster: cluster, docker: docker)
    }

    public func getKubeconfig(cluster: String, internalAddress: Bool = false) async throws -> String {
        try KindNaming.validateClusterName(cluster)
        let docker = try await resolveDocker(ensureRunning: false)
        let engine = DockerEngine(client: docker)
        let nodes = try await discoverNodes(cluster: cluster, docker: docker)
        guard let cp = nodes.first(where: { $0.role == "control-plane" }) ?? nodes.first else {
            throw MicropodError.message("notFound: cluster '\(cluster)' not found")
        }
        let kubePath = cp.engine == "kind" ? "/etc/kubernetes/admin.conf" : "/etc/rancher/k3s/k3s.yaml"
        let raw = try await engine.exec(
            ContainerExecRequest(containerID: cp.id, arguments: ["cat", kubePath]))
        let serverURL: String
        if internalAddress {
            let ip = try await containerPrimaryIP(containerID: cp.id, docker: docker)
            serverURL = "https://\(ip):6443"
        } else if let port = cp.apiPort {
            serverURL = "https://127.0.0.1:\(port)"
        } else {
            serverURL = "https://127.0.0.1:6443"
        }
        return try KindKubeconfig.rewriteK3sKubeconfig(rawYAML: raw, clusterName: cluster, serverURL: serverURL)
    }

    public func exportKubeconfig(
        cluster: String,
        kubeconfigPath: String? = nil,
        internalAddress: Bool = false
    ) async throws -> URL {
        let yaml = try await getKubeconfig(cluster: cluster, internalAddress: internalAddress)
        let dest = KindKubeconfig.resolvePath(explicit: kubeconfigPath, environment: environment)
        try KindKubeconfig.merge(entryYAML: yaml, into: dest, setCurrentContext: true)
        return dest
    }

    /// Exports container logs and basic node diagnostics for `cluster` into `directory`.
    public func exportLogs(cluster: String, to directory: URL) async throws -> [URL] {
        try KindNaming.validateClusterName(cluster)
        let docker = try await resolveDocker(ensureRunning: false)
        let nodes = try await discoverNodes(cluster: cluster, docker: docker)
        guard !nodes.isEmpty else {
            throw MicropodError.message("notFound: cluster '\(cluster)' not found")
        }
        let fm = FileManager.default
        try fm.createDirectory(at: directory, withIntermediateDirectories: true)
        var written: [URL] = []
        for node in nodes {
            let nodeDir = directory.appendingPathComponent(node.name, isDirectory: true)
            try fm.createDirectory(at: nodeDir, withIntermediateDirectories: true)
            let logFile = nodeDir.appendingPathComponent("container.log")
            let resp = try await docker.request(
                "GET",
                "/containers/\(Self.escape(node.id))/logs",
                query: ["stdout": "1", "stderr": "1", "timestamps": "1"],
                timeout: .seconds(30)
            )
            let (out, err) = DockerClient.demux(resp.body)
            var combined = out
            if !err.isEmpty { combined.append(err) }
            if combined.isEmpty && !resp.body.isEmpty { combined = resp.body }
            try combined.write(to: logFile, options: .atomic)
            written.append(logFile)
        }
        return written
    }

    public func status(cluster: String) async throws -> ClusterStatus {
        try KindNaming.validateClusterName(cluster)
        let ctx = KindNaming.contextName(for: cluster)
        guard isReachable() else {
            return ClusterStatus(
                name: cluster, exists: false, running: false, engine: "k3s", context: ctx,
                apiServer: nil, readyNodes: 0, totalNodes: 0, nodes: [])
        }
        let docker = try await resolveDocker(ensureRunning: false)
        let engine = DockerEngine(client: docker)
        let nodes = try await discoverNodes(cluster: cluster, docker: docker)
        guard !nodes.isEmpty else {
            return ClusterStatus(
                name: cluster, exists: false, running: false, engine: "k3s", context: ctx,
                apiServer: nil, readyNodes: 0, totalNodes: 0, nodes: [])
        }
        let cp = nodes.first(where: { $0.role == "control-plane" }) ?? nodes[0]
        let running = cp.state == "running"
        let apiServer = cp.apiPort.map { "https://127.0.0.1:\($0)" }
        var readyCount = 0
        if running {
            let kubeFile = cp.engine == "kind" ? "/etc/kubernetes/admin.conf" : "/etc/rancher/k3s/k3s.yaml"
            if let out = try? await engine.exec(
                ContainerExecRequest(
                    containerID: cp.id,
                    arguments: [
                        "kubectl", "--kubeconfig", kubeFile, "get", "nodes", "-o",
                        "jsonpath={range .items[*]}{.status.conditions[?(@.type==\"Ready\")].status}{\"\\n\"}{end}",
                    ]
                ))
            {
                readyCount =
                    out.split(separator: "\n").filter { $0.trimmingCharacters(in: .whitespaces) == "True" }.count
            }
        }
        return ClusterStatus(
            name: cluster,
            exists: true,
            running: running,
            engine: cp.engine,
            context: ctx,
            apiServer: apiServer,
            readyNodes: readyCount,
            totalNodes: nodes.count,
            nodes: nodes
        )
    }

    // MARK: - Zero-Vsock Image Loading (works on BOTH micropod kind AND stock kind!)

    public func loadImages(
        cluster: String,
        images: [String],
        targetNodes: [String]? = nil
    ) async throws -> ImageLoadResult {
        try KindNaming.validateClusterName(cluster)
        guard !images.isEmpty else {
            throw MicropodError.message("invalidArgument: load docker-image requires at least one image name")
        }
        let startedAt = ContinuousClock.now
        let docker = try await resolveDocker(ensureRunning: true)
        let nodes = try await selectTargetNodes(cluster: cluster, filter: targetNodes, docker: docker)

        // For 2+ nodes, prefer the single-export multi-node fan-out endpoint
        // (`POST /micropod/containers/import-image`) so the OCI archive is exported ONCE
        // inside the guest and streamed concurrently into every node's containerd!
        var totalBytes: Int64 = 0
        var usedTransport = "guest-native"
        if nodes.count > 1,
            let fanout = try await importImagesIntoNodesFanout(nodes: nodes, images: images, docker: docker)
        {
            totalBytes = fanout
            usedTransport = "guest-native-fanout"
        } else {
            try await withThrowingTaskGroup(of: (Int64, String).self) { group in
                for node in nodes {
                    group.addTask {
                        try await self.importImagesIntoNode(node: node, images: images, docker: docker)
                    }
                }
                for try await (bytes, transport) in group {
                    totalBytes += bytes
                    if transport != "guest-native" { usedTransport = transport }
                }
            }
        }

        return ImageLoadResult(
            cluster: cluster,
            images: images,
            nodes: nodes.map(\.name),
            bytes: totalBytes,
            durationMS: elapsedMillis(since: startedAt),
            transport: usedTransport
        )
    }

    public func loadImageArchive(
        cluster: String,
        archiveURL: URL,
        targetNodes: [String]? = nil
    ) async throws -> ImageLoadResult {
        try KindNaming.validateClusterName(cluster)
        guard FileManager.default.fileExists(atPath: archiveURL.path) else {
            throw MicropodError.message("notFound: image archive '\(archiveURL.path)' does not exist")
        }
        let startedAt = ContinuousClock.now
        let docker = try await resolveDocker(ensureRunning: true)
        let nodes = try await selectTargetNodes(cluster: cluster, filter: targetNodes, docker: docker)
        let fileSize =
            (try? FileManager.default.attributesOfItem(atPath: archiveURL.path)[.size] as? Int64) ?? 0

        try await withThrowingTaskGroup(of: Void.self) { group in
            for node in nodes {
                group.addTask {
                    try await self.streamArchiveIntoNode(node: node, archiveURL: archiveURL, docker: docker)
                }
            }
            try await group.waitForAll()
        }

        return ImageLoadResult(
            cluster: cluster,
            images: [archiveURL.lastPathComponent],
            nodes: nodes.map(\.name),
            bytes: fileSize * Int64(nodes.count),
            durationMS: elapsedMillis(since: startedAt),
            transport: "exec-stream"
        )
    }

    // MARK: - Internal Helpers

    private func requirePrivilegedCapability(docker: DockerClient) async throws {
        let resp = try docker.check(try await docker.request("GET", "/version", timeout: .seconds(5)))
        guard let info = try resp.json() as? [String: Any] else { return }
        if let caps = info["MicropodCapabilities"] as? [String] {
            guard caps.contains("privileged-containers") else {
                throw MicropodError.message(
                    "failedPrecondition: privileged containers are disabled on this HVF machine — enable them once with:\n  micropod machine cache policy --privileged host"
                )
            }
        }
    }

    private func ensureImage(_ ref: String, docker: DockerClient) async throws {
        let checkResp = try await docker.request("GET", "/images/\(Self.escape(ref))/json", timeout: .seconds(15))
        if (200..<300).contains(checkResp.status) {
            return
        }
        for try await _ in docker.stream("POST", "/images/create", query: ["fromImage": ref]) {
            // Drain JSON pull progress frames until EOF.
        }
    }

    private func ensureNetwork(_ name: String, docker: DockerClient) async throws {
        let probe = try await docker.request("GET", "/networks/\(Self.escape(name))", timeout: .seconds(10))
        if (200..<300).contains(probe.status) { return }
        let body: [String: Any] = [
            "Name": name,
            "Driver": "bridge",
            "CheckDuplicate": true,
        ]
        _ = try docker.check(try await docker.request("POST", "/networks/create", json: body), also: [409])
    }

    internal func buildControlPlaneCreateBody(
        options: CreateOptions,
        containerName: String,
        apiPort: Int,
        listenAddress: String,
        cni: CNIMode,
        networkName: String?,
        token: String?
    ) -> [String: Any] {
        var disableList = ["traefik", "servicelb", "metrics-server", "local-storage"]
        if !options.coreDNS {
            disableList.append("coredns")
        }
        var k3sArgs: [String] = [
            "server",
            "--disable=\(disableList.joined(separator: ","))",
            "--disable-cloud-controller",
            "--disable-helm-controller",
            "--disable-network-policy",
            "--egress-selector-mode=disabled",
            "--cluster-cidr=\(options.podSubnet)",
            "--service-cidr=\(options.serviceSubnet)",
            "--tls-san=\(listenAddress)",
            "--tls-san=127.0.0.1",
            "--https-listen-port=6443",
            "--snapshotter=overlayfs",
            "--pause-image=\(options.pauseImage)",
            "--kube-apiserver-arg=profiling=false",
            "--kube-controller-manager-arg=profiling=false",
            "--kube-scheduler-arg=profiling=false",
            "--kube-controller-manager-arg=node-monitor-period=1s",
            "--kubelet-arg=node-status-update-frequency=5s",
            "--kubelet-arg=image-gc-high-threshold=100",
            "--kubelet-arg=eviction-hard=",
            "--kubelet-arg=eviction-soft=",
        ]
        if options.disableDefaultCNI || cni == .static {
            k3sArgs.append("--flannel-backend=none")
        } else {
            k3sArgs.append("--flannel-backend=host-gw")
        }
        for (k, v) in options.controlPlaneLabels.sorted(by: { $0.key < $1.key }) {
            k3sArgs.append("--node-label=\(k)=\(v)")
        }

        var exposedPorts: [String: [String: String]] = ["6443/tcp": [:]]
        var portBindings: [String: [[String: String]]] = [
            "6443/tcp": [["HostIp": listenAddress, "HostPort": String(apiPort)]]
        ]
        for mapping in options.extraPortMappings {
            let key = "\(mapping.containerPort)/\(mapping.protocol)"
            exposedPorts[key] = [:]
            portBindings[key, default: []].append([
                "HostIp": mapping.listenAddress,
                "HostPort": mapping.hostPort > 0 ? String(mapping.hostPort) : "",
            ])
        }

        var binds: [String] = []
        if options.persistent {
            binds.append("\(KindNaming.dataVolumeName(for: options.name)):/var/lib/rancher/k3s:rw")
        }
        for mount in options.extraMounts {
            let mode = mount.readOnly ? "ro" : "rw"
            binds.append("\(mount.hostPath):\(mount.containerPath):\(mode)")
        }

        var tmpfs: [String: String] = ["/run": "rw,exec,size=256m"]
        if !options.persistent {
            tmpfs["/var/lib/rancher/k3s/server/db"] = "rw,size=256m"
            tmpfs["/var/log"] = "rw,size=64m"
            tmpfs["/var/lib/cni"] = "rw,size=32m"
        }

        var env = ["K3S_KUBECONFIG_MODE=644"]
        if let token {
            env.append("K3S_TOKEN=\(token)")
        }

        var hostConfig: [String: Any] = [
            "Privileged": true,
            "SecurityOpt": ["seccomp=unconfined"],
            "CgroupnsMode": "private",
            "PortBindings": portBindings,
            "Tmpfs": tmpfs,
            "RestartPolicy": ["Name": "on-failure", "MaximumRetryCount": 1],
        ]
        if !binds.isEmpty { hostConfig["Binds"] = binds }
        if let networkName { hostConfig["NetworkMode"] = networkName }

        let labels: [String: String] = [
            Self.labelCluster: options.name,
            Self.labelKindCluster: options.name,
            Self.labelRole: "control-plane",
            Self.labelEngine: "k3s",
            Self.labelAPIPort: String(apiPort),
            Self.labelCNI: options.disableDefaultCNI ? "none" : cni.rawValue,
            Self.labelContainerdSock: "/run/k3s/containerd/containerd.sock",
        ]

        var body: [String: Any] = [
            "Image": options.image,
            "Hostname": containerName,
            "Env": env,
            "Labels": labels,
            "ExposedPorts": exposedPorts,
            "HostConfig": hostConfig,
        ]

        var preCmds: [String] = []
        if let regYAML = options.registriesYAML, !regYAML.isEmpty {
            preCmds.append(
                "mkdir -p /etc/rancher/k3s && printf '%s\\n' \(shellQuote(regYAML)) > /etc/rancher/k3s/registries.yaml")
        }
        if !options.disableDefaultCNI && cni == .static {
            let cniJSON = KindNaming.staticCNIConflistJSON(podSubnet: options.podSubnet)
            preCmds.append(
                "mkdir -p /var/lib/rancher/k3s/agent/etc/cni/net.d /etc/cni/net.d /opt/cni/bin "
                    + "&& for b in bridge host-local loopback portmap; do ln -sf /bin/$b /opt/cni/bin/$b; done "
                    + "&& printf '%s\\n' \(shellQuote(cniJSON)) | tee /etc/cni/net.d/10-micropod.conflist > /var/lib/rancher/k3s/agent/etc/cni/net.d/10-micropod.conflist"
            )
        }
        if !preCmds.isEmpty {
            let escapedArgs = k3sArgs.map(shellQuote).joined(separator: " ")
            let script = preCmds.joined(separator: " && ") + " && exec /bin/k3s \(escapedArgs)"
            body["Entrypoint"] = ["/bin/sh", "-c"]
            body["Cmd"] = [script]
        } else {
            body["Cmd"] = k3sArgs
        }
        return body
    }

    internal func buildWorkerCreateBody(
        options: CreateOptions,
        containerName: String,
        serverURL: String,
        token: String,
        networkName: String,
        nodeConfig: KindClusterConfig.Node? = nil
    ) -> [String: Any] {
        var cmd = [
            "agent",
            "--server=\(serverURL)",
            "--token=\(token)",
            "--snapshotter=overlayfs",
            "--pause-image=\(options.pauseImage)",
            "--kubelet-arg=node-status-update-frequency=5s",
            "--kubelet-arg=image-gc-high-threshold=100",
            "--kubelet-arg=eviction-hard=",
            "--kubelet-arg=eviction-soft=",
        ]
        if let nodeConfig {
            for (k, v) in nodeConfig.labels.sorted(by: { $0.key < $1.key }) {
                cmd.append("--node-label=\(k)=\(v)")
            }
        }

        var tmpfs: [String: String] = ["/run": "rw,exec,size=256m"]
        if !options.persistent {
            tmpfs["/var/log"] = "rw,size=64m"
            tmpfs["/var/lib/cni"] = "rw,size=32m"
        }
        var hostConfig: [String: Any] = [
            "Privileged": true,
            "SecurityOpt": ["seccomp=unconfined"],
            "CgroupnsMode": "private",
            "NetworkMode": networkName,
            "Tmpfs": tmpfs,
            "RestartPolicy": ["Name": "on-failure", "MaximumRetryCount": 1],
        ]
        var exposedPorts: [String: [String: String]] = [:]
        var portBindings: [String: [[String: String]]] = [:]
        var binds: [String] = []
        if let nodeConfig {
            for mapping in nodeConfig.extraPortMappings {
                let key = "\(mapping.containerPort)/\(mapping.protocol)"
                exposedPorts[key] = [:]
                portBindings[key, default: []].append([
                    "HostIp": mapping.listenAddress,
                    "HostPort": mapping.hostPort > 0 ? String(mapping.hostPort) : "",
                ])
            }
            for mount in nodeConfig.extraMounts {
                let mode = mount.readOnly ? "ro" : "rw"
                binds.append("\(mount.hostPath):\(mount.containerPath):\(mode)")
            }
        }
        if !portBindings.isEmpty { hostConfig["PortBindings"] = portBindings }
        if !binds.isEmpty { hostConfig["Binds"] = binds }

        let labels: [String: String] = [
            Self.labelCluster: options.name,
            Self.labelKindCluster: options.name,
            Self.labelRole: "worker",
            Self.labelEngine: "k3s",
            Self.labelCNI: options.disableDefaultCNI ? "none" : CNIMode.flannel.rawValue,
            Self.labelContainerdSock: "/run/k3s/containerd/containerd.sock",
        ]
        var body: [String: Any] = [
            "Image": options.image,
            "Hostname": containerName,
            "Labels": labels,
            "HostConfig": hostConfig,
        ]
        if !exposedPorts.isEmpty { body["ExposedPorts"] = exposedPorts }
        if let regYAML = options.registriesYAML, !regYAML.isEmpty {
            let escapedArgs = cmd.map(shellQuote).joined(separator: " ")
            let script =
                "mkdir -p /etc/rancher/k3s && printf '%s\\n' \(shellQuote(regYAML)) > /etc/rancher/k3s/registries.yaml "
                + "&& exec /bin/k3s \(escapedArgs)"
            body["Entrypoint"] = ["/bin/sh", "-c"]
            body["Cmd"] = [script]
        } else {
            body["Cmd"] = cmd
        }
        return body
    }

    private func preloadPauseImages(
        containerIDs: [String],
        pauseImage: String,
        docker: DockerClient,
        engine: DockerEngine,
        until deadline: ContinuousClock.Instant
    ) async {
        await withTaskGroup(of: Void.self) { group in
            for cid in containerIDs {
                group.addTask {
                    await self.preloadPauseImage(
                        containerID: cid, pauseImage: pauseImage, docker: docker, engine: engine, until: deadline)
                }
            }
        }
    }

    private func preloadPauseImage(
        containerID: String,
        pauseImage: String,
        docker: DockerClient,
        engine: DockerEngine,
        until deadline: ContinuousClock.Instant
    ) async {
        let secs = max(1, Int(remainingSeconds(until: deadline)))
        let waitScript =
            "i=0; while [ ! -S /run/k3s/containerd/containerd.sock ]; do i=$((i+1)); [ $i -ge \(secs * 10) ] && exit 1; sleep 0.1; done"
        guard
            let res = try? await engine.execDetailed(
                ContainerExecRequest(containerID: containerID, arguments: ["/bin/sh", "-c", waitScript])),
            res.exitCode == 0
        else { return }

        let payload: [String: Any] = [
            "images": [pauseImage],
            "socket": "/run/k3s/containerd/containerd.sock",
            "namespace": "k8s.io",
        ]
        if let resp = try? await docker.request(
            "POST", "/micropod/containers/\(Self.escape(containerID))/import-image", json: payload,
            timeout: .seconds(60)),
            (200..<300).contains(resp.status)
        {
            return
        }
        // Fallback if running against an older guest engine or restricted delegated socket.
        let node = ClusterNode(
            id: containerID, name: containerID, cluster: "", role: "control-plane",
            engine: "k3s", state: "running", apiPort: nil,
            containerdSocket: "/run/k3s/containerd/containerd.sock")
        _ = try? await fallbackImportImages(node: node, images: [pauseImage], docker: docker)
    }

    private func waitForKubeconfig(
        containerID: String,
        engine: DockerEngine,
        until deadline: ContinuousClock.Instant
    ) async throws -> String {
        let maxTicks = max(10, Int(remainingSeconds(until: deadline) * 10))
        let script =
            "i=0; while ! grep -q certificate-authority-data /etc/rancher/k3s/k3s.yaml 2>/dev/null; do "
            + "i=$((i+1)); [ $i -ge \(maxTicks) ] && exit 1; sleep 0.1; done; cat /etc/rancher/k3s/k3s.yaml"
        let res = try await engine.execDetailed(
            ContainerExecRequest(containerID: containerID, arguments: ["/bin/sh", "-c", script]))
        guard res.exitCode == 0, res.output.contains("certificate-authority-data") else {
            throw MicropodError.message("deadlineExceeded: timed out waiting for k3s kubeconfig")
        }
        return res.output
    }

    /// Waits for TCP :6443 (pure `/proc/net/tcp*` check — zero 70 MiB `k3s` binary forks
    /// while kube-apiserver boots), then verifies `/readyz == ok`, `expectedNodes` Ready,
    /// and the `default` ServiceAccount inside a single exec session.
    private func waitForClusterReady(
        containerID: String,
        expectedNodes: Int,
        engine: DockerEngine,
        until deadline: ContinuousClock.Instant
    ) async throws {
        let totalSecs = max(5, Int(remainingSeconds(until: deadline)))
        let portTicks = totalSecs * 10
        let pollTicks = totalSecs * 5
        // Port 6443 == 0x192B in /proc/net/tcp and /proc/net/tcp6 (state 0A = LISTEN).
        let script =
            "i=0; while ! grep -q ':192B .* 0A ' /proc/net/tcp /proc/net/tcp6 2>/dev/null; do "
            + "i=$((i+1)); [ $i -ge \(portTicks) ] && exit 10; sleep 0.1; done; "
            + "i=0; while [ \"$(kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml get --raw=/readyz 2>/dev/null)\" != \"ok\" ]; do "
            + "i=$((i+1)); [ $i -ge \(pollTicks) ] && exit 11; sleep 0.2; done; "
            + "i=0; while :; do "
            + "n=$(kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml get nodes -o 'jsonpath={range .items[*]}{.status.conditions[?(@.type==\"Ready\")].status}{\"\\n\"}{end}' 2>/dev/null | grep -c '^True$' || true); "
            + "[ \"$n\" -ge \(expectedNodes) ] && break; "
            + "i=$((i+1)); [ $i -ge \(pollTicks) ] && exit 12; sleep 0.2; done; "
            + "i=0; while ! kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml get sa default >/dev/null 2>&1; do "
            + "i=$((i+1)); [ $i -ge \(pollTicks) ] && exit 13; sleep 0.2; done"
        let res = try await engine.execDetailed(
            ContainerExecRequest(containerID: containerID, arguments: ["/bin/sh", "-c", script]))
        switch res.exitCode {
        case 0:
            return
        case 10, 11:
            throw MicropodError.message("deadlineExceeded: timed out waiting for Kubernetes API /readyz")
        case 12:
            throw MicropodError.message(
                "deadlineExceeded: timed out waiting for \(expectedNodes) node(s) to become Ready")
        case 13:
            throw MicropodError.message("deadlineExceeded: timed out waiting for default ServiceAccount")
        default:
            throw MicropodError.message("deadlineExceeded: cluster readiness check failed (exit \(res.exitCode))")
        }
    }

    private func remainingSeconds(until deadline: ContinuousClock.Instant) -> Double {
        let d = ContinuousClock.now.duration(to: deadline)
        let secs = Double(d.components.seconds) + Double(d.components.attoseconds) / 1e18
        return max(0, secs)
    }

    private func discoverNodes(cluster: String?, docker: DockerClient) async throws -> [ClusterNode] {
        let labelFilter = cluster.map { "\(Self.labelKindCluster)=\($0)" } ?? Self.labelKindCluster
        var query: [String: String] = ["all": "1"]
        if let filterData = try? JSONSerialization.data(withJSONObject: ["label": [labelFilter]]) {
            query["filters"] = String(decoding: filterData, as: UTF8.self)
        }
        let resp = try docker.check(
            try await docker.request("GET", "/containers/json", query: query, timeout: .seconds(15)))
        guard let list = try resp.json() as? [[String: Any]] else { return [] }
        var nodes: [ClusterNode] = []
        for item in list {
            guard let id = item["Id"] as? String else { continue }
            let labels = item["Labels"] as? [String: String] ?? [:]
            guard let foundCluster = labels[Self.labelCluster] ?? labels[Self.labelKindCluster], !foundCluster.isEmpty
            else {
                continue
            }
            if let cluster, foundCluster != cluster { continue }
            let rawNames = item["Names"] as? [String] ?? []
            let name = rawNames.first.map { $0.hasPrefix("/") ? String($0.dropFirst()) : $0 } ?? String(id.prefix(12))
            let engineKind = labels[Self.labelEngine] ?? "kind"
            let role = labels[Self.labelRole] ?? labels["io.x-k8s.kind.role"] ?? "control-plane"
            let state = (item["State"] as? String ?? "unknown").lowercased()
            let sock =
                labels[Self.labelContainerdSock]
                ?? (engineKind == "k3s" ? "/run/k3s/containerd/containerd.sock" : "/run/containerd/containerd.sock")
            var apiPort: Int? = labels[Self.labelAPIPort].flatMap(Int.init)
            if apiPort == nil, let ports = item["Ports"] as? [[String: Any]] {
                for p in ports {
                    if (p["PrivatePort"] as? Int) == 6443, let pub = p["PublicPort"] as? Int, pub > 0 {
                        apiPort = pub
                        break
                    }
                }
            }
            nodes.append(
                ClusterNode(
                    id: id,
                    name: name,
                    cluster: foundCluster,
                    role: role,
                    engine: engineKind,
                    state: state,
                    apiPort: apiPort,
                    containerdSocket: sock
                ))
        }
        return nodes.sorted { lhs, rhs in
            if lhs.role != rhs.role { return lhs.role == "control-plane" }
            return lhs.name < rhs.name
        }
    }

    private func selectTargetNodes(
        cluster: String,
        filter: [String]?,
        docker: DockerClient
    ) async throws -> [ClusterNode] {
        let all = try await discoverNodes(cluster: cluster, docker: docker)
        guard !all.isEmpty else {
            throw MicropodError.message("notFound: cluster '\(cluster)' not found")
        }
        let filtered: [ClusterNode]
        if let filter, !filter.isEmpty {
            let wanted = Set(filter)
            filtered = all.filter { wanted.contains($0.name) || wanted.contains($0.id) }
            if filtered.isEmpty {
                throw MicropodError.message(
                    "notFound: no matching nodes in cluster '\(cluster)' (available: \(all.map(\.name).joined(separator: ", ")))"
                )
            }
        } else {
            filtered = all
        }
        let running = filtered.filter { $0.state == "running" }
        guard !running.isEmpty else {
            throw MicropodError.message("failedPrecondition: cluster '\(cluster)' has no running nodes")
        }
        return running
    }

    private func importImagesIntoNodesFanout(
        nodes: [ClusterNode],
        images: [String],
        docker: DockerClient
    ) async throws -> Int64? {
        // Group by containerd socket (all nodes in a k3s or stock kind cluster share one socket).
        let sockets = Set(nodes.map(\.containerdSocket))
        guard sockets.count == 1, let socket = sockets.first else {
            return nil
        }
        let payload: [String: Any] = [
            "containers": nodes.map(\.id),
            "images": images,
            "socket": socket,
            "namespace": "k8s.io",
        ]
        let resp = try await docker.request(
            "POST",
            "/micropod/containers/import-image",
            json: payload,
            timeout: .seconds(600)
        )
        if (200..<300).contains(resp.status) {
            let obj = (try? resp.json()) as? [String: Any]
            let bytes = (obj?["bytes"] as? NSNumber)?.int64Value ?? 0
            return bytes
        }
        // Gracefully fall back to per-node import (and then exec-stream) on older
        // runners or delegated CI sockets that forbid /micropod/* routes.
        if resp.status == 403 || resp.status == 404 || resp.status == 501 {
            return nil
        }
        throw DockerClient.error(status: resp.status, resp.message)
    }

    private func importImagesIntoNode(
        node: ClusterNode,
        images: [String],
        docker: DockerClient
    ) async throws -> (Int64, String) {
        let payload: [String: Any] = [
            "images": images,
            "socket": node.containerdSocket,
            "namespace": "k8s.io",
        ]
        let resp = try await docker.request(
            "POST",
            "/micropod/containers/\(Self.escape(node.id))/import-image",
            json: payload,
            timeout: .seconds(600)
        )
        if (200..<300).contains(resp.status) {
            let obj = (try? resp.json()) as? [String: Any]
            let bytes = (obj?["bytes"] as? NSNumber)?.int64Value ?? 0
            return (bytes, "guest-native")
        }
        // Fallback for older guest runners or restricted delegated sockets (403).
        if resp.status == 403 || resp.status == 404 || resp.status == 501 {
            let bytes = try await fallbackImportImages(node: node, images: images, docker: docker)
            return (bytes, "exec-stream")
        }
        throw DockerClient.error(status: resp.status, resp.message)
    }

    private func fallbackImportImages(
        node: ClusterNode,
        images: [String],
        docker: DockerClient
    ) async throws -> Int64 {
        let tmpDir = FileManager.default.temporaryDirectory
        let tarURL = tmpDir.appendingPathComponent("mp-kind-load-\(UUID().uuidString).tar")
        defer { try? FileManager.default.removeItem(at: tarURL) }
        if images.count == 1 {
            try await docker.download("GET", "/images/\(Self.escape(images[0]))/get", to: tarURL)
        } else {
            // Multiple refs via /images/get?names=...
            let query = images.map { "names=\(Self.escape($0))" }.joined(separator: "&")
            try await docker.download("GET", "/images/get?\(query)", to: tarURL)
        }
        try await streamArchiveIntoNode(node: node, archiveURL: tarURL, docker: docker)
        return (try? FileManager.default.attributesOfItem(atPath: tarURL.path)[.size] as? Int64) ?? 0
    }

    private func streamArchiveIntoNode(
        node: ClusterNode,
        archiveURL: URL,
        docker: DockerClient
    ) async throws {
        let execCreateBody: [String: Any] = [
            "Cmd": ["ctr", "--address", node.containerdSocket, "-n", "k8s.io", "images", "import", "-"],
            "AttachStdin": true,
            "AttachStdout": true,
            "AttachStderr": true,
            "Tty": false,
        ]
        let created = try docker.check(
            try await docker.request("POST", "/containers/\(Self.escape(node.id))/exec", json: execCreateBody))
        guard let execID = (try created.json() as? [String: Any])?["Id"] as? String, !execID.isEmpty else {
            throw MicropodError.message("internal: docker exec create returned no id")
        }
        let startPayload = try JSONSerialization.data(withJSONObject: ["Detach": false, "Tty": false])
        let outputData: Data = try await docker.withRequestSocket(
            "POST", "/exec/\(Self.escape(execID))/start", length: startPayload.count, timeout: .seconds(600),
            upgrade: true
        ) { socket, head in
            try socket.write(head + startPayload)
            // Read HTTP 101 / 200 header before streaming stdin tar bytes.
            var headerBuf = Data()
            let sentinel = Data([13, 10, 13, 10])
            while headerBuf.range(of: sentinel) == nil {
                let chunk = try socket.read(max: 4096)
                if chunk.isEmpty { break }
                headerBuf.append(chunk)
            }
            var trailing = Data()
            var statusLine = ""
            if let range = headerBuf.range(of: sentinel) {
                let headerText = String(decoding: headerBuf[..<range.lowerBound], as: UTF8.self)
                statusLine = headerText.split(separator: "\r\n", maxSplits: 1).first.map(String.init) ?? ""
                trailing = Data(headerBuf[range.upperBound...])
            }
            if !statusLine.contains(" 101 ") && !statusLine.contains(" 200 ") {
                let errBody = String(decoding: trailing, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
                throw MicropodError.message(
                    "internal: docker exec start rejected (\(statusLine.isEmpty ? "EOF" : statusLine)): \(errBody)")
            }

            // Drain stdout/stderr concurrently while streaming stdin tar bytes so verbose
            // ctr output can never fill the kernel socket buffer and deadlock the write.
            let outBox = LockedDataBox(initial: trailing)
            let readDone = DispatchSemaphore(value: 0)
            let readFD = socket.fd
            Thread.detachNewThread {
                var rbuf = [UInt8](repeating: 0, count: 64 << 10)
                while true {
                    let n = Darwin.read(readFD, &rbuf, rbuf.count)
                    if n < 0 && errno == EINTR { continue }
                    if n <= 0 { break }
                    outBox.append(Data(rbuf[0..<n]))
                }
                readDone.signal()
            }

            let fd = open(archiveURL.path, O_RDONLY | O_CLOEXEC)
            guard fd >= 0 else {
                Darwin.shutdown(socket.fd, SHUT_RDWR)
                readDone.wait()
                throw MicropodError.message("notFound: cannot open \(archiveURL.path)")
            }
            defer { close(fd) }
            var buf = [UInt8](repeating: 0, count: 256 << 10)
            var writeErr: Error?
            while true {
                let n = Darwin.read(fd, &buf, buf.count)
                if n < 0, errno == EINTR { continue }
                if n <= 0 { break }
                do {
                    try socket.write(Data(buf[0..<n]))
                } catch {
                    writeErr = error
                    break
                }
            }
            Darwin.shutdown(socket.fd, SHUT_WR)
            readDone.wait()
            if let writeErr { throw writeErr }
            return outBox.take()
        }

        let inspect = try docker.check(try await docker.request("GET", "/exec/\(Self.escape(execID))/json"))
        let code = (try? inspect.json() as? [String: Any])?["ExitCode"] as? Int ?? -1
        if code != 0 {
            let (stdout, stderr) = DockerClient.demux(outputData)
            let msg =
                String(decoding: stderr.isEmpty ? stdout : stderr, as: UTF8.self)
                .trimmingCharacters(in: .whitespacesAndNewlines)
            throw MicropodError.message("internal: ctr images import failed (exit \(code)): \(msg)")
        }
    }

    private func containerNetworkIP(containerID: String, network: String, docker: DockerClient) async throws -> String {
        let resp = try docker.check(try await docker.request("GET", "/containers/\(Self.escape(containerID))/json"))
        guard let info = try resp.json() as? [String: Any],
            let netSettings = info["NetworkSettings"] as? [String: Any],
            let networks = netSettings["Networks"] as? [String: Any],
            let entry = networks[network] as? [String: Any],
            let ip = entry["IPAddress"] as? String, !ip.isEmpty
        else {
            return try await containerPrimaryIP(containerID: containerID, docker: docker)
        }
        return ip
    }

    private func containerPrimaryIP(containerID: String, docker: DockerClient) async throws -> String {
        let resp = try docker.check(try await docker.request("GET", "/containers/\(Self.escape(containerID))/json"))
        guard let info = try resp.json() as? [String: Any],
            let netSettings = info["NetworkSettings"] as? [String: Any]
        else {
            throw MicropodError.message("internal: container \(containerID) has no network settings")
        }
        if let ip = netSettings["IPAddress"] as? String, !ip.isEmpty {
            return ip
        }
        if let networks = netSettings["Networks"] as? [String: Any] {
            for (_, v) in networks {
                if let entry = v as? [String: Any], let ip = entry["IPAddress"] as? String, !ip.isEmpty {
                    return ip
                }
            }
        }
        throw MicropodError.message("internal: container \(containerID) has no IP address")
    }

    private func allocateLoopbackPort() throws -> Int {
        let fd = Darwin.socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else {
            throw MicropodError.message("internal: failed to allocate loopback port (errno \(errno))")
        }
        defer { Darwin.close(fd) }
        var addr = sockaddr_in()
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = 0
        addr.sin_addr = in_addr(s_addr: inet_addr("127.0.0.1"))
        let bound = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
            }
        }
        guard bound == 0 else {
            throw MicropodError.message("internal: failed to bind ephemeral loopback port (errno \(errno))")
        }
        var outAddr = sockaddr_in()
        var len = socklen_t(MemoryLayout<sockaddr_in>.size)
        let rc = withUnsafeMutablePointer(to: &outAddr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.getsockname(fd, $0, &len)
            }
        }
        guard rc == 0 else {
            throw MicropodError.message("internal: getsockname failed (errno \(errno))")
        }
        return Int(UInt16(bigEndian: outAddr.sin_port))
    }

    private func writeClusterCacheKubeconfig(_ yaml: String, clusterName: String) throws {
        let dir = FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".micropod/k8s/clusters/\(clusterName)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let url = dir.appendingPathComponent("kubeconfig")
        try Data(yaml.utf8).write(to: url, options: .atomic)
        try? FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
    }

    private func removeClusterCacheKubeconfig(clusterName: String) {
        let dir = FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".micropod/k8s/clusters/\(clusterName)")
        try? FileManager.default.removeItem(at: dir)
    }

    private func elapsedMillis(since start: ContinuousClock.Instant) -> Int {
        let d = start.duration(to: .now)
        return Int(d.components.seconds * 1000) + Int(d.components.attoseconds / 1_000_000_000_000_000)
    }

    private func shellQuote(_ s: String) -> String {
        "'" + s.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }

    private static func escape(_ value: String) -> String {
        value.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed.subtracting(CharacterSet(charactersIn: "/")))
            ?? value
    }

    private func escape(_ value: String) -> String { Self.escape(value) }
}

private final class LockedDataBox: @unchecked Sendable {
    private let lock = NSLock()
    private var data: Data
    init(initial: Data) { self.data = initial }
    func append(_ chunk: Data) { lock.withLock { data.append(chunk) } }
    func take() -> Data { lock.withLock { data } }
}
