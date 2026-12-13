import Foundation

/// Persisted opt-in config for the lightweight Kubernetes engine.
/// `~/Library/Application Support/micropod/k8s.json` — written by
/// `micropod k8s enable`, read by every `k8s` subcommand.
/// `MICROPOD_K8S_CONFIG` overrides the path (tests); `MICROPOD_K8S=1`
/// force-enables without a file (CI).
public struct K8sConfig: Codable, Sendable, Equatable {
    public var enabled: Bool
    public var image: String
    public var memory: String
    public var cpus: Double
    public var metalLB: Bool
    public var ingress: Bool
    public var lbPool: String?
    public var clusterName: String
    /// Optional registry mirror the cluster's containerd consults first —
    /// e.g. `http://192.168.64.1:15000` for a `registry:2` container on the
    /// host (reachable from the guest via the vmnet gateway). Mirrors are
    /// fall-through: misses pull the real upstream.
    public var registryMirror: String?
    /// Optional persistent data volume mounted at `/var/lib/rancher/k3s` so
    /// etcd/SQLite datastore and local-path PVCs survive VM recreation/upgrades.
    public var dataVolume: String?

    public static let defaults = K8sConfig(
        enabled: true,
        image: "docker.io/rancher/k3s:v1.34.1-k3s1",
        memory: "1G",
        cpus: 2,
        metalLB: true,
        ingress: true,
        lbPool: nil,
        clusterName: "micropod-k3s",
        registryMirror: nil,
        dataVolume: nil)

    public init(
        enabled: Bool, image: String, memory: String, cpus: Double, metalLB: Bool, ingress: Bool, lbPool: String?,
        clusterName: String, registryMirror: String? = nil, dataVolume: String? = nil
    ) {
        self.enabled = enabled
        self.image = image
        self.memory = memory
        self.cpus = cpus
        self.metalLB = metalLB
        self.ingress = ingress
        self.lbPool = lbPool
        self.clusterName = clusterName
        self.registryMirror = registryMirror
        self.dataVolume = dataVolume
    }
}

/// Persisted lifecycle phase for a managed local Kubernetes cluster.
public enum K8sClusterPhase: String, Codable, Sendable, Equatable {
    case absent
    case creating
    case running
    case stopping
    case stopped
    case upgrading
    case resetting
}

/// Parsed Kubernetes/k3s semantic version used to prevent silent datastore downgrades.
public struct K3sSemver: Comparable, Codable, Sendable, Equatable, CustomStringConvertible {
    public let major: Int
    public let minor: Int
    public let patch: Int

    public init(major: Int, minor: Int, patch: Int) {
        self.major = major
        self.minor = minor
        self.patch = patch
    }

    public var description: String { "v\(major).\(minor).\(patch)" }

    public static func < (lhs: K3sSemver, rhs: K3sSemver) -> Bool {
        if lhs.major != rhs.major { return lhs.major < rhs.major }
        if lhs.minor != rhs.minor { return lhs.minor < rhs.minor }
        return lhs.patch < rhs.patch
    }
}

/// Durable cluster state receipt persisted atomically alongside `k8s.json`
/// so interrupted creates/stops/upgrades reconcile cleanly and downgrades fail closed.
public struct K8sClusterState: Codable, Sendable, Equatable {
    public static let currentSchema = 1

    public var schema: Int
    public var clusterName: String
    public var image: String
    public var k3sVersion: K3sSemver?
    public var phase: K8sClusterPhase
    public var lastAddress: String?
    public var dataVolume: String?
    public var kubeconfigPath: String
    public var updatedAt: Date

    public init(
        schema: Int = Self.currentSchema,
        clusterName: String,
        image: String,
        k3sVersion: K3sSemver? = nil,
        phase: K8sClusterPhase,
        lastAddress: String? = nil,
        dataVolume: String? = nil,
        kubeconfigPath: String,
        updatedAt: Date = Date()
    ) {
        self.schema = schema
        self.clusterName = clusterName
        self.image = image
        self.k3sVersion = k3sVersion
        self.phase = phase
        self.lastAddress = lastAddress
        self.dataVolume = dataVolume
        self.kubeconfigPath = kubeconfigPath
        self.updatedAt = Date(timeIntervalSince1970: floor(updatedAt.timeIntervalSince1970))
    }
}

/// Explicit summary of cluster resources removed by `K8sService.reset(_:)`.
public struct K8sResetReceipt: Codable, Sendable, Equatable {
    public let clusterName: String
    public let removedContainer: Bool
    public let removedDataVolume: String?
    public let removedKubeconfig: String?
    public let removedStateFile: String?
}

public struct K8sStatus: Sendable {
    public var exists: Bool
    public var running: Bool
    public var address: String?
    public var apiReady: Bool
    public var nodeReady: Bool
    public var storageReady: Bool
    public var phase: K8sClusterPhase
    public var kubeconfigPath: String

    public init(
        exists: Bool,
        running: Bool,
        address: String?,
        nodeReady: Bool,
        kubeconfigPath: String,
        apiReady: Bool = false,
        storageReady: Bool = false,
        phase: K8sClusterPhase? = nil
    ) {
        self.exists = exists
        self.running = running
        self.address = address
        self.apiReady = apiReady
        self.nodeReady = nodeReady
        self.storageReady = storageReady
        self.phase = phase ?? (running ? .running : (exists ? .stopped : .absent))
        self.kubeconfigPath = kubeconfigPath
    }
}

public enum K8sError: Error, CustomStringConvertible, Sendable {
    case disabled
    case cliFailure(String)

    public var description: String {
        switch self {
        case .disabled:
            return "kubernetes engine is not enabled — run `micropod k8s enable` first"
        case .cliFailure(let msg): return msg
        }
    }
}

/// Lightweight Kubernetes on Micropod: a single micro-VM running `k3s server`
/// as its workload (etcd + apiserver + kubelet + containerd inside one VM),
/// MetalLB on the vmnet subnet for real LoadBalancer IPs, and the cluster's
/// kubeconfig rewritten to the VM address for host `kubectl`.
///
/// The VM needs more privilege than a normal container workload:
/// `--cap-add ALL` plus clearing the runtime's default read-only/masked
/// procfs paths (kubelet writes /proc/sys/kernel/panic on boot).
public struct K8sService: Sendable {
    private let client: ContainerCLIClient
    private let configURL: URL

    public init(client: ContainerCLIClient, configURL: URL? = nil) {
        self.client = client
        self.configURL = configURL ?? Self.defaultConfigURL()
    }

    static func defaultConfigURL() -> URL {
        if let override = ProcessInfo.processInfo.environment["MICROPOD_K8S_CONFIG"] {
            return URL(fileURLWithPath: override)
        }
        let base =
            FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent("Library/Application Support")
        return base.appendingPathComponent("micropod/k8s.json")
    }

    public var kubeconfigURL: URL {
        if let override = ProcessInfo.processInfo.environment["MICROPOD_K8S_KUBECONFIG"],
            !override.isEmpty
        {
            return URL(fileURLWithPath: override)
        }
        return URL(fileURLWithPath: NSHomeDirectory())
            .appendingPathComponent(".micropod/k8s/kubeconfig")
    }

    public var stateURL: URL {
        if let override = ProcessInfo.processInfo.environment["MICROPOD_K8S_STATE"],
            !override.isEmpty
        {
            return URL(fileURLWithPath: override)
        }
        return configURL.deletingLastPathComponent().appendingPathComponent("k8s-state.json")
    }

    public func loadState() -> K8sClusterState? {
        guard let data = try? Data(contentsOf: stateURL) else { return nil }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return try? decoder.decode(K8sClusterState.self, from: data)
    }

    public func saveState(_ state: K8sClusterState) throws {
        try FileManager.default.createDirectory(
            at: stateURL.deletingLastPathComponent(), withIntermediateDirectories: true)
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        let data = try encoder.encode(state)
        try data.write(to: stateURL, options: .atomic)
    }

    /// Parses a Kubernetes/k3s semver (`v1.34.1-k3s1`, `1.34.1+k3s1`, etc.)
    /// from an image reference so silent datastore downgrades can be refused.
    public static func parseK3sSemver(from image: String) -> K3sSemver? {
        let tag = image.split(separator: ":").last.map(String.init) ?? image
        guard let match = tag.firstMatch(of: /v?(\d+)\.(\d+)\.(\d+)/),
            let major = Int(match.1),
            let minor = Int(match.2),
            let patch = Int(match.3)
        else { return nil }
        return K3sSemver(major: major, minor: minor, patch: patch)
    }

    public func loadConfig() -> K8sConfig? {
        guard let data = try? Data(contentsOf: configURL) else { return nil }
        return try? MicropodJSON.decoder.decode(K8sConfig.self, from: data)
    }

    public func saveConfig(_ config: K8sConfig) throws {
        try FileManager.default.createDirectory(
            at: configURL.deletingLastPathComponent(), withIntermediateDirectories: true)
        let enc = JSONEncoder()
        enc.outputFormatting = [.prettyPrinted, .sortedKeys]
        try enc.encode(config).write(to: configURL)
    }

    /// Enabled iff the config file says so or MICROPOD_K8S is truthy.
    public var isEnabled: Bool {
        if let env = ProcessInfo.processInfo.environment["MICROPOD_K8S"],
            ["1", "true", "yes", "on"].contains(env.lowercased())
        {
            return true
        }
        return loadConfig()?.enabled == true
    }

    // MARK: - Lifecycle

    /// Create or reuse the k3s VM, wait for the API, write the host kubeconfig,
    /// then layer MetalLB + pool when enabled.
    /// `progress` is invoked with human-readable stage lines (CLI prints them).
    @discardableResult
    public func up(_ config: K8sConfig, progress: @Sendable (String) -> Void) async throws -> K8sStatus {
        let name = config.clusterName
        let requestedVersion = Self.parseK3sSemver(from: config.image)
        let priorState = loadState()

        if let priorState, priorState.clusterName == name,
            let priorVersion = priorState.k3sVersion,
            let requestedVersion,
            requestedVersion < priorVersion
        {
            throw K8sError.cliFailure(
                "failedPrecondition: cannot silently downgrade cluster '\(name)' datastore from "
                    + "\(priorVersion) to \(requestedVersion) — run `micropod k8s reset` first "
                    + "to intentionally discard cluster data")
        }

        let exists = await containerExists(name)
        let isUpgrade =
            exists
            && priorState?.clusterName == name
            && priorState?.k3sVersion != nil
            && requestedVersion != nil
            && requestedVersion! > priorState!.k3sVersion!

        try? saveState(
            K8sClusterState(
                clusterName: name,
                image: config.image,
                k3sVersion: requestedVersion ?? priorState?.k3sVersion,
                phase: isUpgrade ? .upgrading : .creating,
                lastAddress: priorState?.lastAddress,
                dataVolume: config.dataVolume ?? priorState?.dataVolume,
                kubeconfigPath: kubeconfigURL.path))

        if !exists {
            // registries.yaml must exist at first k3s boot — it's mounted in
            // via a host dir; writing it post-boot needs a restart (and the
            // vmnet IP churns on restart, which breaks the node identity).
            if let mirror = config.registryMirror {
                let etc = Self.etcDir
                try FileManager.default.createDirectory(at: etc, withIntermediateDirectories: true)
                try Self.registriesYAML(mirror: mirror).write(
                    to: etc.appendingPathComponent("registries.yaml"), atomically: true,
                    encoding: .utf8)
                progress("registry mirror: \(mirror)")
            }
            progress("creating \(name) from \(config.image)")
            _ = try await client.run(
                ContainerCommand(arguments: Self.runArgs(config)), timeout: .seconds(600))
        } else if isUpgrade {
            progress("upgrading \(name) from \(priorState?.image ?? "unknown") to \(config.image)")
            _ = try? await client.run(
                ContainerCommand(arguments: ["stop", name]), timeout: .seconds(60))
            _ = try await client.run(
                ContainerCommand(arguments: ["rm", "-f", name]), timeout: .seconds(120))
            _ = try await client.run(
                ContainerCommand(arguments: Self.runArgs(config)), timeout: .seconds(600))
        } else {
            progress("reusing existing \(name) VM (preserving cluster data)")
            _ = try? await client.run(
                ContainerCommand(arguments: ["start", name]), timeout: .seconds(60))
        }

        progress("waiting for the API (k3s boot ~30–60s)")
        try await waitForAPI(name, timeout: 180)

        guard let address = try await containerIPv4(name) else {
            throw K8sError.cliFailure("k3s VM has no vmnet address")
        }
        try await writeHostKubeconfig(name: name, address: address)
        progress("kubeconfig written to \(kubeconfigURL.path) (server https://\(address):6443)")

        try? saveState(
            K8sClusterState(
                clusterName: name,
                image: config.image,
                k3sVersion: requestedVersion ?? priorState?.k3sVersion,
                phase: .running,
                lastAddress: address,
                dataVolume: config.dataVolume ?? priorState?.dataVolume,
                kubeconfigPath: kubeconfigURL.path))

        if config.metalLB {
            progress("installing MetalLB")
            do {
                try await installMetalLB(name: name, address: address, lbPool: config.lbPool, progress: progress)
            } catch {
                // The cluster is usable without the LB layer — report rather
                // than fail, since registry pulls into the guest can be slow.
                progress("MetalLB install incomplete: \(error.localizedDescription)")
            }
        }
        return try await status(name: name)
    }

    /// Streaming variant of `up` for the Connect API — yields progress lines
    /// and finishes with the terminal cluster status.
    public func upEvents(_ config: K8sConfig) -> AsyncThrowingStream<(line: String, status: K8sStatus?), Error> {
        AsyncThrowingStream { cont in
            Task {
                do {
                    let final = try await up(config) { line in cont.yield((line, nil)) }
                    cont.yield(("", final))
                    cont.finish()
                } catch {
                    cont.finish(throwing: error)
                }
            }
        }
    }

    /// Streaming variant of `down`-less image loading for the Connect API.
    public struct LoadedImage: Sendable {
        public var ref: String
        public var bytes: Int64
    }

    /// Push an image into the cluster's containerd (`k8s.io` namespace) via
    /// the host — bypasses the guest's slow NAT registry path entirely.
    ///
    /// Sources, in order: `archivePath`/`archiveData` (a `container image
    /// save`/`docker save` tarball) injects directly; `ref` saves from the
    /// local image store first and pulls only on a miss.
    @discardableResult
    public func loadImage(
        name: String? = nil,
        ref: String? = nil,
        archivePath: URL? = nil,
        archiveData: Data? = nil,
        progress: @Sendable (String) -> Void = { _ in }
    ) async throws -> LoadedImage {
        guard isEnabled else { throw K8sError.disabled }
        let name = name ?? (loadConfig() ?? .defaults).clusterName
        let st = try await status(name: name)
        guard st.running else {
            throw K8sError.cliFailure("cluster \(name) is not running — `micropod k8s up` first")
        }

        // Stage under $HOME — `container image save` and `container copy`
        // can only read paths inside the home tree.
        let stageDir = FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".micropod/k8s")
        try? FileManager.default.createDirectory(at: stageDir, withIntermediateDirectories: true)
        var tmp: URL? = archivePath
        var ownedTmp: URL? = nil
        defer { if let ownedTmp { try? FileManager.default.removeItem(at: ownedTmp) } }
        let t0 = Date()
        func ms(_ d: TimeInterval) -> String { String(format: "%.1fs", d) }

        if let archiveData {
            let url = stageDir.appendingPathComponent("seed-\(UUID().uuidString).tar")
            try archiveData.write(to: url)
            tmp = url
            ownedTmp = url
        } else if let ref {
            let url = stageDir.appendingPathComponent("seed-\(UUID().uuidString).tar")
            ownedTmp = url
            // Source order: 1) Micropod's local image store (`image save` on a
            // present image never touches the network), 2) a local Docker
            // daemon's store via `docker save`-equivalent, 3) the registry via
            // the host puller.
            let saved =
                (try? await client.run(
                    ContainerCommand(arguments: ["image", "save", ref, "-o", url.path]),
                    timeout: .seconds(120))) != nil
            if saved {
                progress("exported \(ref) in \(ms(Date().timeIntervalSince(t0)))")
            } else if let sock = await daemonSave(ref: ref, to: url) {
                progress("fetched \(ref) from \(sock) in \(ms(Date().timeIntervalSince(t0)))")
            } else {
                progress("pulling \(ref) (host puller)")
                _ = try await client.run(
                    ContainerCommand(arguments: ["image", "pull", ref]), timeout: .seconds(600))
                _ = try await client.run(
                    ContainerCommand(arguments: ["image", "save", ref, "-o", url.path]),
                    timeout: .seconds(120))
            }
            tmp = url
        }
        guard let tar = tmp else {
            throw K8sError.cliFailure("loadImage needs a ref, a tar path, or archive bytes")
        }

        let bytes = (try? FileManager.default.attributesOfItem(atPath: tar.path)[.size] as? Int64) ?? nil
        progress("injecting into \(name) containerd")
        // Stream the archive over exec stdin (`ctr images import -`) — no
        // `container copy`, no guest-side file: ~7x faster end-to-end on a
        // 273MB image (11.5s → 1.6s measured). A fifo as exec stdin deadlocks
        // — `container exec -i` only forwards pipe stdin — so the tar must be
        // a real file.
        let tImport = Date()
        let importOut = try await client.run(
            ContainerCommand(
                arguments: ["exec", "-i", name, "ctr", "-n", "k8s.io", "images", "import", "-"],
                stdinFile: tar),
            timeout: .seconds(300))
        progress("imported in \(ms(Date().timeIntervalSince(tImport)))")
        // Output lines look like "name:tag <spaces> saved" — the ref is the
        // first whitespace-separated field.
        let imported = importOut.split(separator: "\n")
            .compactMap { $0.split(whereSeparator: \.isWhitespace).first.map(String.init) }
            .filter { !$0.isEmpty && !$0.hasPrefix("unpacking") && !$0.hasPrefix("done") }
        // kubelet resolves unqualified refs (`redis:alpine`) to
        // `docker.io/library/…`; tag that form for every imported name so
        // `image:` in a manifest matches what was loaded. One exec — CLI
        // spawn+XPC is ~300ms each, so batching N tags into a single
        // `sh -c` chain keeps multi-tag archives fast.
        let pairs = (imported + [ref].compactMap({ $0 }))
            .filter { !$0.contains("@") }  // digest refs aren't what manifests use
            .compactMap { name -> (String, String)? in
                guard let q = Self.qualifiedRef(name), q != name else { return nil }
                return (name, q)
            }
        if !pairs.isEmpty {
            let cmds = pairs.map {
                "ctr -n k8s.io images tag --force '\($0.0)' '\($0.1)'"
            }.joined(separator: "; ")
            _ = try? await client.run(
                ContainerCommand(
                    arguments: ["exec", name, "sh", "-c", cmds]),
                timeout: .seconds(30))
        }
        let resolved = ref ?? imported.first ?? archivePath?.lastPathComponent ?? "archive"
        return LoadedImage(ref: resolved, bytes: bytes ?? 0)
    }

    /// Local docker-daemon sockets to probe, in order: DOCKER_HOST, Docker
    /// Desktop, colima, Lima, then the system path.
    static func dockerSocketPaths() -> [String] {
        var paths: [String] = []
        if let host = ProcessInfo.processInfo.environment["DOCKER_HOST"],
            host.hasPrefix("unix://")
        {
            paths.append(String(host.dropFirst("unix://".count)))
        }
        let home = NSHomeDirectory()
        paths += [
            "\(home)/.docker/run/docker.sock",
            "\(home)/.colima/default/docker.sock",
            "\(home)/.lima/*/sock/docker.sock",
            "/var/run/docker.sock",
        ]
        // Expand the lima glob manually — FileManager has no glob.
        var out: [String] = []
        for p in paths {
            if p.contains("*") {
                let dir = (p as NSString).deletingLastPathComponent
                let sock = (p as NSString).lastPathComponent
                for entry in (try? FileManager.default.contentsOfDirectory(atPath: dir)) ?? [] {
                    out.append("\(dir)/\(entry)/\(sock)")
                }
            } else {
                out.append(p)
            }
        }
        return out.filter { FileManager.default.fileExists(atPath: $0) }
    }

    /// `docker save` equivalent against a local Docker daemon over its unix
    /// socket — `GET /images/{ref}/get` returns the OCI tar. Returns the
    /// socket that produced it, nil when no daemon has the image.
    private func daemonSave(ref: String, to url: URL) async -> String? {
        for sock in Self.dockerSocketPaths() {
            // Path form works for repo:tag and repo/name:tag refs.
            let code = try? await runProcess(
                "/usr/bin/curl",
                [
                    "-sf", "--max-time", "300", "--unix-socket", sock,
                    "http://localhost/images/\(ref)/get", "-o", url.path,
                ])
            if code == 0,
                (try? FileManager.default.attributesOfItem(atPath: url.path)[.size]
                    as? Int64) ?? 0 > 0
            {
                return sock
            }
        }
        return nil
    }

    /// Minimal process spawn for non-`container` tools (curl over a unix
    /// socket). Returns the exit code.
    private func runProcess(_ path: String, _ args: [String]) async throws -> Int32 {
        try await withCheckedThrowingContinuation { cont in
            let proc = Process()
            proc.executableURL = URL(fileURLWithPath: path)
            proc.arguments = args
            proc.standardOutput = FileHandle.nullDevice
            proc.standardError = FileHandle.nullDevice
            proc.terminationHandler = { p in cont.resume(returning: p.terminationStatus) }
            do {
                try proc.run()
            } catch {
                cont.resume(throwing: error)
            }
        }
    }

    /// Push a local image into the configured registry mirror so pods pull it
    /// at vmnet speed. Repeated pushes dedupe layers — a rebuild only moves
    /// changed layers, which is cheaper than re-streaming the tar archive.
    /// The push ref mirrors docker.io's path layout (`docker.io/foo:1` →
    /// `<mirror>/library/foo:1`) so `image: foo:1` resolves through the mirror.
    public func pushImage(ref: String, progress: @Sendable (String) -> Void = { _ in })
        async throws -> String
    {
        guard isEnabled else { throw K8sError.disabled }
        guard let mirror = (loadConfig() ?? .defaults).registryMirror,
            let mirrorRef = Self.mirrorPushRef(ref: ref, mirror: mirror)
        else {
            throw K8sError.cliFailure(
                "no registryMirror configured — set it in k8s.json or `micropod k8s enable --registry-mirror`")
        }
        _ = try await client.run(
            ContainerCommand(arguments: ["image", "tag", ref, mirrorRef]), timeout: .seconds(30))
        let scheme = mirror.hasPrefix("http://") ? "http" : "https"
        progress("pushing \(mirrorRef)")
        _ = try await client.run(
            ContainerCommand(arguments: ["image", "push", "--scheme", scheme, mirrorRef]),
            timeout: .seconds(600))
        return mirrorRef
    }

    /// Idempotently start a `registry:2` container published on :15000 —
    /// reachable from guests via the vmnet gateway (`192.168.64.1`).
    @discardableResult
    public func ensureMirrorRegistry(progress: @Sendable (String) -> Void = { _ in })
        async throws -> String
    {
        guard isEnabled else { throw K8sError.disabled }
        let exists = await containerExists("micropod-registry")
        if exists {
            _ = try? await client.run(
                ContainerCommand(arguments: ["start", "micropod-registry"]), timeout: .seconds(60))
            progress("micropod-registry already exists")
        } else {
            progress("starting registry:2 on :15000 (pulling on first run)")
            _ = try await client.run(
                ContainerCommand(arguments: [
                    "run", "-d", "--name", "micropod-registry",
                    "-p", "15000:5000", "docker.io/library/registry:2",
                ]), timeout: .seconds(600))
        }
        return "http://192.168.64.1:15000"
    }

    /// `docker.io/library/foo:4` → `localhost:15000/library/foo:4` when the
    /// mirror is `http://192.168.64.1:15000`: the guest's mirror request path
    /// matches docker.io's layout, so a pod's `image:` resolves identically.
    static func mirrorPushRef(ref: String, mirror: String) -> String? {
        guard let qualified = qualifiedRef(ref) else { return nil }
        var path = qualified
        if path.hasPrefix("docker.io/") { path = String(path.dropFirst("docker.io/".count)) }
        guard let url = URL(string: mirror), let host = url.host else { return nil }
        var authority = host
        if let port = url.port { authority += ":\(port)" }
        // Host-side alias: the guest reaches the mirror via the vmnet gateway,
        // the host via localhost (the published port binds all interfaces).
        if host == "192.168.64.1" { authority = "localhost" + (url.port.map { ":\($0)" } ?? "") }
        return "\(authority)/\(path)"
    }

    /// Image refs present in the cluster's containerd (`k8s.io` namespace).
    public func listImages(name: String? = nil) async throws -> [String] {
        guard isEnabled else { throw K8sError.disabled }
        let name = name ?? (loadConfig() ?? .defaults).clusterName
        let out = try await client.run(
            ContainerCommand(
                arguments: ["exec", name, "ctr", "-n", "k8s.io", "images", "list", "-q"]),
            timeout: .seconds(30))
        return out.split(separator: "\n").map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty && !$0.hasPrefix("sha256:") }
    }

    /// LoadK8sImage over the Connect API — progress lines then the loaded ref.
    public func loadImageEvents(
        ref: String?, archiveData: Data?, name: String? = nil
    ) -> AsyncThrowingStream<(line: String, image: LoadedImage?), Error> {
        AsyncThrowingStream { cont in
            Task {
                do {
                    let loaded = try await loadImage(
                        name: name, ref: ref, archiveData: archiveData
                    ) {
                        cont.yield(($0, nil))
                    }
                    cont.yield(("", loaded))
                    cont.finish()
                } catch {
                    cont.finish(throwing: error)
                }
            }
        }
    }

    /// Non-destructive cluster stop: stops the k3s VM while keeping the VM
    /// filesystem, datastore, local-path PVCs, and kubeconfig intact so a
    /// subsequent `up(_:)` resumes with existing workloads preserved.
    public func stop(_ config: K8sConfig) async throws {
        let name = config.clusterName
        guard await containerExists(name) else { return }
        let prior = loadState()
        try? saveState(
            K8sClusterState(
                clusterName: name,
                image: prior?.image ?? config.image,
                k3sVersion: prior?.k3sVersion ?? Self.parseK3sSemver(from: config.image),
                phase: .stopping,
                lastAddress: prior?.lastAddress,
                dataVolume: prior?.dataVolume ?? config.dataVolume,
                kubeconfigPath: kubeconfigURL.path))
        _ = try await client.run(
            ContainerCommand(arguments: ["stop", name]), timeout: .seconds(120))
        try? saveState(
            K8sClusterState(
                clusterName: name,
                image: prior?.image ?? config.image,
                k3sVersion: prior?.k3sVersion ?? Self.parseK3sSemver(from: config.image),
                phase: .stopped,
                lastAddress: nil,
                dataVolume: prior?.dataVolume ?? config.dataVolume,
                kubeconfigPath: kubeconfigURL.path))
    }

    /// Destructive cluster reset: removes ONLY this cluster's container,
    /// optional dedicated data volume, dedicated kubeconfig, and state file,
    /// leaving unrelated kubeconfigs and volumes untouched.
    @discardableResult
    public func reset(_ config: K8sConfig) async throws -> K8sResetReceipt {
        let name = config.clusterName
        let prior = loadState()
        let dataVolume = config.dataVolume ?? prior?.dataVolume
        try? saveState(
            K8sClusterState(
                clusterName: name,
                image: prior?.image ?? config.image,
                k3sVersion: prior?.k3sVersion ?? Self.parseK3sSemver(from: config.image),
                phase: .resetting,
                lastAddress: prior?.lastAddress,
                dataVolume: dataVolume,
                kubeconfigPath: kubeconfigURL.path))

        var removedContainer = false
        if await containerExists(name) {
            _ = try await client.run(
                ContainerCommand(arguments: ["rm", "-f", name]), timeout: .seconds(120))
            removedContainer = true
        }

        var removedDataVolume: String? = nil
        if let dataVolume, !dataVolume.isEmpty {
            _ = try? await client.run(
                ContainerCommand(arguments: ["volume", "rm", dataVolume]), timeout: .seconds(60))
            removedDataVolume = dataVolume
        }

        var removedKubeconfig: String? = nil
        if FileManager.default.fileExists(atPath: kubeconfigURL.path) {
            try? FileManager.default.removeItem(at: kubeconfigURL)
            removedKubeconfig = kubeconfigURL.path
        }

        var removedStateFile: String? = nil
        if FileManager.default.fileExists(atPath: stateURL.path) {
            try? FileManager.default.removeItem(at: stateURL)
            removedStateFile = stateURL.path
        }

        return K8sResetReceipt(
            clusterName: name,
            removedContainer: removedContainer,
            removedDataVolume: removedDataVolume,
            removedKubeconfig: removedKubeconfig,
            removedStateFile: removedStateFile)
    }

    /// Destructive teardown alias kept for existing API/CLI callers; prefer
    /// `stop(_:)` to pause with retained data or `reset(_:)` for explicit wipe.
    public func down(_ config: K8sConfig) async throws {
        _ = try await reset(config)
    }

    public func status(name: String) async throws -> K8sStatus {
        guard await containerExists(name) else {
            return K8sStatus(
                exists: false, running: false, address: nil, nodeReady: false,
                kubeconfigPath: kubeconfigURL.path, apiReady: false, storageReady: false,
                phase: .absent)
        }
        let address = try await containerIPv4(name)
        let running = address != nil
        let apiReady: Bool
        let nodeReady: Bool
        let storageReady: Bool
        if running {
            if let readyz = try? await kubectl(name, ["get", "--raw=/readyz"]) {
                apiReady = readyz.trimmingCharacters(in: .whitespacesAndNewlines) == "ok"
            } else {
                apiReady = false
            }
            if let out = try? await kubectl(name, ["get", "nodes", "-o", "json"]) {
                nodeReady = Self.nodesAreReady(fromJSON: out)
            } else {
                nodeReady = false
            }
            if let scOut = try? await kubectl(name, ["get", "storageclass", "-o", "json"]) {
                storageReady = Self.storageIsReady(fromJSON: scOut)
            } else {
                storageReady = false
            }
        } else {
            apiReady = false
            nodeReady = false
            storageReady = false
        }

        // Reconcile persisted transitional phases against live runtime reality.
        let priorPhase = loadState()?.clusterName == name ? loadState()?.phase : nil
        let reconciledPhase: K8sClusterPhase
        if running {
            reconciledPhase = .running
        } else if priorPhase == .creating || priorPhase == .upgrading || priorPhase == .resetting {
            reconciledPhase = .stopped
        } else {
            reconciledPhase = .stopped
        }

        return K8sStatus(
            exists: true, running: running, address: address,
            nodeReady: nodeReady, kubeconfigPath: kubeconfigURL.path,
            apiReady: apiReady || nodeReady, storageReady: storageReady,
            phase: reconciledPhase)
    }

    // MARK: - Internals (pure-ish, unit-tested)

    private struct NodeListPayload: Decodable {
        struct Node: Decodable {
            struct Status: Decodable {
                struct Condition: Decodable {
                    let type: String?
                    let status: String?
                }
                let conditions: [Condition]?
            }
            let status: Status?
        }
        let items: [Node]?
    }

    /// Parses `kubectl get nodes -o json` output and returns true iff the
    /// cluster reports at least one node and every node reports `Ready=True`
    /// in `status.conditions`. Fails closed on zero nodes, missing/False/Unknown
    /// conditions, plain text such as `NotReady`, or malformed JSON.
    static func nodesAreReady(fromJSON output: String) -> Bool {
        guard let data = output.data(using: .utf8),
            let list = try? JSONDecoder().decode(NodeListPayload.self, from: data),
            let items = list.items, !items.isEmpty
        else { return false }
        return items.allSatisfy { node in
            guard let conditions = node.status?.conditions else { return false }
            let readyConditions = conditions.filter { $0.type == "Ready" }
            return !readyConditions.isEmpty && readyConditions.allSatisfy { $0.status == "True" }
        }
    }

    private struct StorageClassListPayload: Decodable {
        struct Item: Decodable {
            let provisioner: String?
        }
        let items: [Item]?
    }

    /// Parses `kubectl get storageclass -o json` output and returns true iff at
    /// least one StorageClass with a non-empty provisioner (e.g., k3s
    /// `rancher.io/local-path`) is registered. Fails closed on empty or
    /// malformed output.
    public static func storageIsReady(fromJSON output: String) -> Bool {
        guard let data = output.data(using: .utf8),
            let list = try? JSONDecoder().decode(StorageClassListPayload.self, from: data),
            let items = list.items, !items.isEmpty
        else { return false }
        return items.contains { item in
            guard let provisioner = item.provisioner else { return false }
            return !provisioner.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        }
    }

    /// Host dir mounted at /etc/rancher/k3s in the guest (registries.yaml,
    /// and k3s.yaml lands here readable without exec).
    public static var etcDir: URL {
        FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".micropod/k8s/etc")
    }

    /// k3s registry config: every registry mirrors to `mirror` first.
    static func registriesYAML(mirror: String) -> String {
        """
        mirrors:
          "*":
            endpoint:
              - \(mirror)
        """
    }

    static func runArgs(_ config: K8sConfig) -> [String] {
        var args = [
            "run", "-d",
            "--name", config.clusterName,
            "--memory", config.memory,
            "--cpus", ContainerCommandFactory.cpuCountString(config.cpus),
            "--cap-add", "ALL",
            "--read-only-path", "NONE",
            "--masked-path", "NONE",
            "--label", "com.micropod.k8s=node",
        ]
        if config.registryMirror != nil {
            // /etc/rancher/k3s as a host mount — registries.yaml is present at
            // first boot, and k3s.yaml lands on the host for direct reads.
            args += ["-v", "\(Self.etcDir.path):/etc/rancher/k3s"]
        }
        if let dataVolume = config.dataVolume, !dataVolume.isEmpty {
            args += ["-v", "\(dataVolume):/var/lib/rancher/k3s"]
        }
        args += [
            config.image,
            "server",
            "--disable=servicelb",
        ]
        if !config.ingress { args.append("--disable=traefik") }
        return args
    }

    /// Docker-style normalization for image refs: `redis:alpine` →
    /// `docker.io/library/redis:alpine`, `org/img:1` → `docker.io/org/img:1`;
    /// refs whose first component is a registry (contains `.`/`:` or is
    /// `localhost`) pass through unchanged.
    static func qualifiedRef(_ ref: String) -> String? {
        var ref = ref
        // tag-less refs resolve to :latest
        let last = ref.split(separator: "/").last.map(String.init) ?? ref
        if !last.contains(":") { ref += ":latest" }
        let first = ref.split(separator: "/").first.map(String.init) ?? ref
        if ref.contains("/"),
            first.contains(".") || first.contains(":") || first == "localhost"
        {
            return ref
        }
        return ref.contains("/") ? "docker.io/\(ref)" : "docker.io/library/\(ref)"
    }

    /// kubeconfig served inside the VM points at 127.0.0.1 — the apiserver
    /// cert SANs cover the vmnet address, so host access is a server swap.
    static func rewriteKubeconfig(_ raw: String, address: String) -> String {
        raw.replacingOccurrences(of: "127.0.0.1:6443", with: "\(address):6443")
    }

    /// Rewrites ONLY the `server:` endpoint belonging to `clusterName` inside a
    /// multi-cluster kubeconfig YAML document, preserving all other clusters,
    /// certificates, users, and `current-context` untouched.
    public static func updateClusterEndpoint(in kubeconfigYAML: String, clusterName: String, address: String)
        -> String
    {
        let lines = kubeconfigYAML.split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        var out: [String] = []
        var inClusters = false
        var currentBlock: [String] = []

        func flushBlock() {
            guard !currentBlock.isEmpty else { return }
            let matchesTarget = currentBlock.contains { line in
                let trimmed = line.trimmingCharacters(in: .whitespaces)
                return trimmed == "name: \(clusterName)" || trimmed == "- name: \(clusterName)"
            }
            if matchesTarget {
                out += currentBlock.map { line in
                    let trimmed = line.trimmingCharacters(in: .whitespaces)
                    if trimmed.hasPrefix("server:") {
                        let indent = String(line.prefix { $0 == " " || $0 == "\t" })
                        return "\(indent)server: https://\(address):6443"
                    }
                    return line
                }
            } else {
                out += currentBlock
            }
            currentBlock.removeAll(keepingCapacity: true)
        }

        for line in lines {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            let isTopLevelKey =
                !line.hasPrefix(" ") && !line.hasPrefix("\t") && !line.hasPrefix("-") && trimmed.hasSuffix(":")
            if isTopLevelKey {
                flushBlock()
                inClusters = (trimmed == "clusters:")
                out.append(line)
                continue
            }
            if inClusters {
                if trimmed.hasPrefix("- ") {
                    flushBlock()
                }
                currentBlock.append(line)
            } else {
                out.append(line)
            }
        }
        flushBlock()
        return out.joined(separator: "\n")
    }

    /// Default MetalLB pool: the tail of the VM's own vmnet subnet
    /// (x.x.x.240–250), well clear of the DHCP leases VMs take low.
    public static func defaultLBPool(ipv4CIDR: String) -> String? {
        let ip = ipv4CIDR.split(separator: "/").first.map(String.init) ?? ipv4CIDR
        let parts = ip.split(separator: ".").compactMap { Int($0) }
        guard parts.count == 4 else { return nil }
        let base = parts.prefix(3).map(String.init).joined(separator: ".")
        return "\(base).240-\(base).250"
    }

    static func metalLBManifestURL(_ version: String) -> String {
        "https://raw.githubusercontent.com/metallb/metallb/\(version)/config/manifests/metallb-native.yaml"
    }

    static func poolManifest(_ range: String) -> String {
        """
        apiVersion: metallb.io/v1beta1
        kind: IPAddressPool
        metadata:
          name: micropod-vmnet
          namespace: metallb-system
        spec:
          addresses:
          - \(range)
        ---
        apiVersion: metallb.io/v1beta1
        kind: L2Advertisement
        metadata:
          name: micropod-vmnet
          namespace: metallb-system
        spec:
          ipAddressPools:
          - micropod-vmnet
        """
    }

    // MARK: - Runtime plumbing

    private func containerExists(_ name: String) async -> Bool {
        (try? await client.run(
            ContainerCommand(arguments: ["inspect", name]), timeout: .seconds(15))) != nil
    }

    /// `container inspect` emits a top-level array; `status.networks[].ipv4Address`
    /// carries the vmnet address as `a.b.c.d/prefix`.
    private func containerIPv4(_ name: String) async throws -> String? {
        guard
            let out = try? await client.run(
                ContainerCommand(arguments: ["inspect", name]), timeout: .seconds(15)),
            let data = out.data(using: .utf8),
            let json = try? JSONSerialization.jsonObject(with: data)
        else { return nil }
        let root: [String: Any]
        if let arr = json as? [[String: Any]] {
            root = arr.first ?? [:]
        } else if let dict = json as? [String: Any] {
            root = (dict["containers"] as? [[String: Any]])?.first ?? dict
        } else {
            return nil
        }
        let status = root["status"] as? [String: Any] ?? root
        let networks = status["networks"] as? [[String: Any]] ?? []
        let cidr = networks.first?["ipv4Address"] as? String
        return cidr?.split(separator: "/").first.map(String.init)
    }

    private func writeHostKubeconfig(name: String, address: String) async throws {
        let raw = try await kubectl(name, ["config", "view", "--raw"])
        guard !raw.isEmpty else {
            throw K8sError.cliFailure("could not read k3s kubeconfig from \(name)")
        }
        let rewritten = Self.rewriteKubeconfig(raw, address: address)
        try FileManager.default.createDirectory(
            at: kubeconfigURL.deletingLastPathComponent(), withIntermediateDirectories: true)
        try rewritten.write(to: kubeconfigURL, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes(
            [.posixPermissions: 0o600], ofItemAtPath: kubeconfigURL.path)
    }

    private func installMetalLB(
        name: String, address: String, lbPool: String?,
        progress: @Sendable (String) -> Void
    ) async throws {
        let pool = lbPool ?? Self.defaultLBPool(ipv4CIDR: "\(address)/24")
        guard let pool else {
            throw K8sError.cliFailure("could not derive a MetalLB pool — pass --lb-pool explicitly")
        }
        // Registry pulls through the guest's NAT are 10–20x slower than the
        // host puller; fetch host-side and inject into k3s's containerd.
        for ref in ["quay.io/metallb/controller:v0.14.9", "quay.io/metallb/speaker:v0.14.9"] {
            progress("seeding \(ref.split(separator: "/").last ?? "") via host puller")
            try await seedImage(name: name, ref: ref)
        }
        _ = try await kubectl(
            name,
            [
                "apply", "-f", Self.metalLBManifestURL("v0.14.9"),
            ])
        progress("waiting for MetalLB pods")
        try await waitForNamespace(name, namespace: "metallb-system", timeout: 300, progress: progress)
        _ = try await kubectl(name, ["apply", "-f", "-"], stdin: Self.poolManifest(pool))
        progress("MetalLB pool \(pool) (L2 on the VM subnet)")
    }

    /// Pull `ref` with the host puller (local store first), then inject into
    /// the guest's `k8s.io` containerd namespace — thin wrapper over
    /// `loadImage` used by `installMetalLB` before apply.
    private func seedImage(name: String, ref: String) async throws {
        _ = try await loadImage(name: name, ref: ref)
    }

    private func waitForAPI(_ name: String, timeout: Int) async throws {
        for _ in 0..<timeout {
            if let out = try? await kubectl(name, ["get", "--raw=/readyz"]), out.contains("ok") {
                return
            }
            try await Task.sleep(for: .seconds(2))
        }
        throw K8sError.cliFailure("k3s API did not become ready in \(timeout)s — check `micropod logs \(name)`")
    }

    private func waitForNamespace(
        _ name: String, namespace: String, timeout: Int,
        progress: @Sendable (String) -> Void
    ) async throws {
        var retriedStall = false
        for tick in 0..<timeout / 5 {
            if let out = try? await kubectl(
                name,
                [
                    "get", "pods", "-n", namespace, "--no-headers",
                ]), !out.isEmpty
            {
                let lines = out.split(separator: "\n")
                if lines.allSatisfy({ $0.contains("Running") }) { return }
                // Registry pulls inside the VM occasionally stall; one pod
                // restart unsticks containerd more often than not.
                if !retriedStall, tick > 24,
                    lines.contains(where: { $0.contains("ContainerCreating") })
                {
                    retriedStall = true
                    progress("a metallb image pull stalled — restarting the pod")
                    _ = try? await kubectl(
                        name,
                        [
                            "delete", "pod", "-n", namespace, "--all",
                        ])
                }
            }
            try await Task.sleep(for: .seconds(5))
        }
        throw K8sError.cliFailure(
            "metallb pods not running after \(timeout)s — check `kubectl --kubeconfig \(kubeconfigURL.path) -n metallb-system describe pods`"
        )
    }

    private func kubectl(_ name: String, _ args: [String], stdin: String? = nil) async throws -> String {
        var argv = ["exec"]
        if stdin != nil { argv.append("--interactive") }
        argv.append(name)
        argv += ["kubectl"] + args
        return try await client.run(
            ContainerCommand(
                arguments: argv,
                stdinData: stdin.map { Data($0.utf8) }),
            timeout: .seconds(120))
    }
}
