import Foundation
import Yams

/// Subset of `kind`'s `kind.x-k8s.io/v1alpha4` Cluster configuration supported
/// natively by `micropod kind`.
public struct KindClusterConfig: Sendable, Equatable {
    public struct PortMapping: Sendable, Equatable, Codable {
        public var containerPort: Int
        public var hostPort: Int
        public var listenAddress: String
        public var `protocol`: String

        public init(
            containerPort: Int,
            hostPort: Int? = nil,
            listenAddress: String = "127.0.0.1",
            protocol proto: String = "tcp"
        ) {
            self.containerPort = containerPort
            // CI cache measurement: a one-file change (reverted before merge).
            self.hostPort = hostPort ?? containerPort
            self.listenAddress = listenAddress
            self.protocol = proto.lowercased()
        }
    }

    public struct ExtraMount: Sendable, Equatable, Codable {
        public var hostPath: String
        public var containerPath: String
        public var readOnly: Bool

        public init(hostPath: String, containerPath: String, readOnly: Bool = false) {
            self.hostPath = hostPath
            self.containerPath = containerPath
            self.readOnly = readOnly
        }
    }

    public struct Node: Sendable, Equatable, Codable {
        public var role: String
        public var image: String?
        public var extraPortMappings: [PortMapping]
        public var extraMounts: [ExtraMount]

        public init(
            role: String = "control-plane",
            image: String? = nil,
            extraPortMappings: [PortMapping] = [],
            extraMounts: [ExtraMount] = []
        ) {
            self.role = role
            self.image = image
            self.extraPortMappings = extraPortMappings
            self.extraMounts = extraMounts
        }
    }

    public struct Networking: Sendable, Equatable, Codable {
        public var apiServerAddress: String?
        public var apiServerPort: Int?
        public var podSubnet: String?
        public var serviceSubnet: String?
        public var disableDefaultCNI: Bool

        public init(
            apiServerAddress: String? = nil,
            apiServerPort: Int? = nil,
            podSubnet: String? = nil,
            serviceSubnet: String? = nil,
            disableDefaultCNI: Bool = false
        ) {
            self.apiServerAddress = apiServerAddress
            self.apiServerPort = apiServerPort
            self.podSubnet = podSubnet
            self.serviceSubnet = serviceSubnet
            self.disableDefaultCNI = disableDefaultCNI
        }
    }

    public var name: String?
    public var networking: Networking
    public var nodes: [Node]

    public init(name: String? = nil, networking: Networking = Networking(), nodes: [Node] = []) {
        self.name = name
        self.networking = networking
        self.nodes = nodes
    }

    /// Parse a `kind` Cluster YAML file (`kind.x-k8s.io/v1alpha4`).
    public static func parse(yaml: String) throws -> KindClusterConfig {
        guard let loaded = try Yams.load(yaml: yaml) else {
            return KindClusterConfig()
        }
        guard let root = loaded as? [String: Any] else {
            throw MicropodError.message("invalidArgument: kind config YAML must be a mapping")
        }
        if let kind = root["kind"] as? String, kind != "Cluster" {
            throw MicropodError.message("invalidArgument: unsupported kind config 'kind: \(kind)' (expected Cluster)")
        }
        var config = KindClusterConfig()
        if let name = root["name"] as? String, !name.isEmpty {
            config.name = name
        }
        if let net = root["networking"] as? [String: Any] {
            config.networking.apiServerAddress = net["apiServerAddress"] as? String
            if let port = net["apiServerPort"] as? Int, port > 0 {
                config.networking.apiServerPort = port
            }
            config.networking.podSubnet = net["podSubnet"] as? String
            config.networking.serviceSubnet = net["serviceSubnet"] as? String
            config.networking.disableDefaultCNI = (net["disableDefaultCNI"] as? Bool) ?? false
        }
        if let rawNodes = root["nodes"] as? [[String: Any]] {
            for item in rawNodes {
                let role = (item["role"] as? String) ?? "control-plane"
                guard role == "control-plane" || role == "worker" else {
                    throw MicropodError.message("invalidArgument: unsupported node role '\(role)'")
                }
                let image = item["image"] as? String
                var ports: [PortMapping] = []
                if let rawPorts = item["extraPortMappings"] as? [[String: Any]] {
                    for p in rawPorts {
                        guard let cp = p["containerPort"] as? Int, cp > 0, cp <= 65535 else {
                            throw MicropodError.message(
                                "invalidArgument: extraPortMappings requires valid containerPort")
                        }
                        let hp = (p["hostPort"] as? Int).flatMap { $0 > 0 ? $0 : nil } ?? cp
                        guard hp > 0, hp <= 65535 else {
                            throw MicropodError.message("invalidArgument: extraPortMappings invalid hostPort \(hp)")
                        }
                        let addr = (p["listenAddress"] as? String).flatMap { $0.isEmpty ? nil : $0 } ?? "127.0.0.1"
                        let proto = ((p["protocol"] as? String) ?? "tcp").lowercased()
                        guard proto == "tcp" || proto == "udp" else {
                            throw MicropodError.message("invalidArgument: unsupported port mapping protocol '\(proto)'")
                        }
                        ports.append(PortMapping(containerPort: cp, hostPort: hp, listenAddress: addr, protocol: proto))
                    }
                }
                var mounts: [ExtraMount] = []
                if let rawMounts = item["extraMounts"] as? [[String: Any]] {
                    for m in rawMounts {
                        guard let hostPath = m["hostPath"] as? String, !hostPath.isEmpty,
                            let containerPath = m["containerPath"] as? String, !containerPath.isEmpty
                        else {
                            throw MicropodError.message(
                                "invalidArgument: extraMounts requires hostPath and containerPath")
                        }
                        let ro = (m["readOnly"] as? Bool) ?? false
                        mounts.append(ExtraMount(hostPath: hostPath, containerPath: containerPath, readOnly: ro))
                    }
                }
                config.nodes.append(Node(role: role, image: image, extraPortMappings: ports, extraMounts: mounts))
            }
        }
        return config
    }

    public static func load(from url: URL) throws -> KindClusterConfig {
        let yaml = try String(contentsOf: url, encoding: .utf8)
        return try parse(yaml: yaml)
    }

    /// Number of worker nodes defined in this config.
    public var workerCount: Int {
        nodes.filter { $0.role == "worker" }.count
    }

    /// Control-plane port mappings merged across any control-plane node entries.
    public var controlPlanePortMappings: [PortMapping] {
        nodes.filter { $0.role == "control-plane" }.flatMap(\.extraPortMappings)
    }

    /// Control-plane extra mounts merged across any control-plane node entries.
    public var controlPlaneMounts: [ExtraMount] {
        nodes.filter { $0.role == "control-plane" }.flatMap(\.extraMounts)
    }
}

/// Validates cluster names against Kubernetes/Docker naming rules.
public enum KindNaming {
    public static let defaultClusterName = "kind"

    public static func validateClusterName(_ name: String) throws {
        guard !name.isEmpty, name.count <= 40 else {
            throw MicropodError.message("invalidArgument: cluster name '\(name)' must be 1..40 characters")
        }
        let pattern = #"^[a-z0-9]([a-z0-9-]*[a-z0-9])?$"#
        guard name.range(of: pattern, options: .regularExpression) != nil else {
            throw MicropodError.message(
                "invalidArgument: cluster name '\(name)' must match [a-z0-9-] and start/end with alphanumeric")
        }
    }

    /// Standard `kind` context/cluster/user name: `kind-<name>`.
    public static func contextName(for cluster: String) -> String {
        "kind-\(cluster)"
    }

    /// Container name for the control-plane node.
    public static func controlPlaneContainerName(for cluster: String) -> String {
        "mp-kind-\(cluster)-control-plane"
    }

    /// Container name for worker index `i` (1-based).
    public static func workerContainerName(for cluster: String, index: Int) -> String {
        index == 1 ? "mp-kind-\(cluster)-worker" : "mp-kind-\(cluster)-worker\(index)"
    }

    /// Bridge network name for a multi-node cluster.
    public static func networkName(for cluster: String) -> String {
        "mp-kind-\(cluster)"
    }

    /// Named persistent data volume for `--persistent` mode.
    public static func dataVolumeName(for cluster: String) -> String {
        "mp-kind-\(cluster)-data"
    }

    /// Static CNI conflist JSON for single-node zero-latency CNI (`--flannel-backend=none`).
    /// Uses `isDefaultGateway: true` without duplicating `routes: [0.0.0.0/0]` so
    /// the bridge CNI plugin creates a single clean default route.
    public static func staticCNIConflistJSON(podSubnet: String = "10.244.0.0/24") -> String {
        // Clamp /16 podSubnet to a /24 host-local range for single-node bridge.
        let subnet: String
        if podSubnet.hasSuffix("/16") {
            subnet = String(podSubnet.dropLast(3)) + "/24"
        } else {
            subnet = podSubnet
        }
        return
            #"{"name":"cbr0","cniVersion":"1.0.0","plugins":[{"type":"bridge","bridge":"cni0","isGateway":true,"isDefaultGateway":true,"forceAddress":false,"ipMasq":true,"hairpinMode":true,"ipam":{"type":"host-local","ranges":[[{"subnet":""#
            + subnet
            + #""}]]}},{"type":"portmap","capabilities":{"portMappings":true}},{"type":"loopback"}]}"#
    }
}

/// Parses Go/kind duration strings like `60s`, `2m`, `1m30s`, `500ms`.
public enum KindDurationParser {
    public static func parseSeconds(_ raw: String) throws -> TimeInterval {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            throw MicropodError.message("invalidArgument: empty duration")
        }
        if let plain = Double(trimmed), plain >= 0 {
            return plain
        }
        var total: TimeInterval = 0
        var idx = trimmed.startIndex
        var matched = false
        while idx < trimmed.endIndex {
            let numStart = idx
            while idx < trimmed.endIndex && (trimmed[idx].isNumber || trimmed[idx] == ".") {
                idx = trimmed.index(after: idx)
            }
            guard idx > numStart, let value = Double(trimmed[numStart..<idx]) else {
                throw MicropodError.message("invalidArgument: invalid duration '\(raw)'")
            }
            let unitStart = idx
            while idx < trimmed.endIndex && trimmed[idx].isLetter {
                idx = trimmed.index(after: idx)
            }
            let unit = String(trimmed[unitStart..<idx])
            switch unit {
            case "ms": total += value / 1000.0
            case "s": total += value
            case "m": total += value * 60.0
            case "h": total += value * 3600.0
            default:
                throw MicropodError.message("invalidArgument: unknown duration unit '\(unit)' in '\(raw)'")
            }
            matched = true
        }
        guard matched else {
            throw MicropodError.message("invalidArgument: invalid duration '\(raw)'")
        }
        return total
    }
}

/// Rewrites, merges, and cleans up `kind-<name>` entries in kubeconfig YAML files.
public enum KindKubeconfig {
    /// Resolves the target kubeconfig file path matching `kind` precedence:
    /// explicit `--kubeconfig`, else first path in `$KUBECONFIG`, else `~/.kube/config`.
    public static func resolvePath(
        explicit: String?,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        home: URL = FileManager.default.homeDirectoryForCurrentUser
    ) -> URL {
        if let explicit, !explicit.isEmpty {
            return URL(fileURLWithPath: (explicit as NSString).expandingTildeInPath)
        }
        if let env = environment["KUBECONFIG"], !env.isEmpty {
            let first = env.split(separator: ":").first.map(String.init) ?? env
            if !first.isEmpty {
                return URL(fileURLWithPath: (first as NSString).expandingTildeInPath)
            }
        }
        return home.appendingPathComponent(".kube/config")
    }

    /// Rewrites a raw `k3s.yaml` (whose cluster/user/context are named `default`)
    /// into a standalone `kind`-compatible kubeconfig named `kind-<clusterName>`
    /// pointing at `serverURL`.
    public static func rewriteK3sKubeconfig(
        rawYAML: String,
        clusterName: String,
        serverURL: String
    ) throws -> String {
        guard var doc = try Yams.load(yaml: rawYAML) as? [String: Any] else {
            throw MicropodError.message("internal: invalid kubeconfig YAML returned by k3s")
        }
        let ctxName = KindNaming.contextName(for: clusterName)
        if var clusters = doc["clusters"] as? [[String: Any]], !clusters.isEmpty {
            var entry = clusters[0]
            entry["name"] = ctxName
            if var inner = entry["cluster"] as? [String: Any] {
                inner["server"] = serverURL
                entry["cluster"] = inner
            }
            clusters[0] = entry
            doc["clusters"] = clusters
        }
        if var users = doc["users"] as? [[String: Any]], !users.isEmpty {
            var entry = users[0]
            entry["name"] = ctxName
            users[0] = entry
            doc["users"] = users
        }
        doc["contexts"] = [
            [
                "name": ctxName,
                "context": [
                    "cluster": ctxName,
                    "user": ctxName,
                ],
            ]
        ]
        doc["current-context"] = ctxName
        return try Yams.dump(object: doc, sortKeys: true)
    }

    /// Merges a single-cluster kubeconfig YAML (`entryYAML`) into the kubeconfig
    /// document at `destination`, preserving all unrelated clusters/users/contexts.
    public static func merge(
        entryYAML: String,
        into destination: URL,
        setCurrentContext: Bool = true
    ) throws {
        guard let incoming = try Yams.load(yaml: entryYAML) as? [String: Any] else {
            throw MicropodError.message("internal: invalid incoming kubeconfig YAML")
        }
        var existing: [String: Any] = [
            "apiVersion": "v1",
            "kind": "Config",
            "preferences": [String: Any](),
            "clusters": [[String: Any]](),
            "contexts": [[String: Any]](),
            "users": [[String: Any]](),
        ]
        if FileManager.default.fileExists(atPath: destination.path),
            let raw = try? String(contentsOf: destination, encoding: .utf8),
            !raw.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
            let parsed = try Yams.load(yaml: raw) as? [String: Any]
        {
            existing = parsed
        }

        existing["clusters"] = upsertNamedList(
            existing["clusters"] as? [[String: Any]] ?? [],
            incoming: incoming["clusters"] as? [[String: Any]] ?? [])
        existing["users"] = upsertNamedList(
            existing["users"] as? [[String: Any]] ?? [],
            incoming: incoming["users"] as? [[String: Any]] ?? [])
        existing["contexts"] = upsertNamedList(
            existing["contexts"] as? [[String: Any]] ?? [],
            incoming: incoming["contexts"] as? [[String: Any]] ?? [])
        if setCurrentContext, let current = incoming["current-context"] as? String, !current.isEmpty {
            existing["current-context"] = current
        }

        let dumped = try Yams.dump(object: existing, sortKeys: true)
        try writeSecure(dumped, to: destination)
    }

    /// Removes `kind-<clusterName>` from `destination` if present.
    public static func remove(clusterName: String, from destination: URL) throws {
        guard FileManager.default.fileExists(atPath: destination.path) else { return }
        let raw = try String(contentsOf: destination, encoding: .utf8)
        guard !raw.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
            var doc = try Yams.load(yaml: raw) as? [String: Any]
        else { return }
        let target = KindNaming.contextName(for: clusterName)
        let filterOut: (Any?) -> [[String: Any]] = { value in
            (value as? [[String: Any]] ?? []).filter { ($0["name"] as? String) != target }
        }
        doc["clusters"] = filterOut(doc["clusters"])
        doc["users"] = filterOut(doc["users"])
        let remainingContexts = filterOut(doc["contexts"])
        doc["contexts"] = remainingContexts
        if (doc["current-context"] as? String) == target {
            doc["current-context"] = remainingContexts.first?["name"] as? String ?? ""
        }
        let dumped = try Yams.dump(object: doc, sortKeys: true)
        try writeSecure(dumped, to: destination)
    }

    private static func upsertNamedList(_ base: [[String: Any]], incoming: [[String: Any]]) -> [[String: Any]] {
        var result = base
        for item in incoming {
            guard let name = item["name"] as? String else { continue }
            if let idx = result.firstIndex(where: { ($0["name"] as? String) == name }) {
                result[idx] = item
            } else {
                result.append(item)
            }
        }
        return result
    }

    private static func writeSecure(_ content: String, to url: URL) throws {
        try FileManager.default.createDirectory(
            at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let tmp = url.deletingLastPathComponent().appendingPathComponent(
            ".\(url.lastPathComponent).\(UUID().uuidString).tmp")
        try Data(content.utf8).write(to: tmp, options: .atomic)
        try? FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: tmp.path)
        _ = try FileManager.default.replaceItemAt(url, withItemAt: tmp)
    }
}
