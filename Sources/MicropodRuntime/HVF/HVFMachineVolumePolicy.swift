import Foundation
import MicropodCore

/// A macOS host directory exposed to the HVF Linux machine via Virtio-FS
/// (`--share mp-vol-<name>:<hostPath>`) and governed by `HVFMachineVolumePolicy`.
///
/// Unlike the primary `workspace` share (which defaults to `$HOME`), extra shares
/// default to `defaultAccess = .deny`: containers only reach paths inside an
/// extra share when a matching `HVFVolumeGrant` authorizes them (by GitHub
/// runner, project, cache scope, or container labels).
public struct HVFMachineShare: Codable, Sendable, Equatable {
    public enum DefaultAccess: String, Codable, Sendable, Equatable, CaseIterable {
        /// Containers need an explicit matching grant to mount or bind this share.
        case deny
        /// Host-socket containers without a matching grant may bind read-only.
        case ro
        /// Host-socket containers without a matching grant may bind read-write (unless `readOnly` is true).
        case rw
    }

    public var name: String
    public var hostPath: String
    public var guestPath: String?
    public var readOnly: Bool
    public var defaultAccess: DefaultAccess
    /// When false (the default), a missing host directory at VM boot (e.g. an
    /// unplugged external drive under `/Volumes`) is skipped with a warning
    /// instead of blocking VM startup.
    public var required: Bool

    public init(
        name: String,
        hostPath: String,
        guestPath: String? = nil,
        readOnly: Bool = false,
        defaultAccess: DefaultAccess = .deny,
        required: Bool = false
    ) {
        self.name = name
        self.hostPath = hostPath
        self.guestPath = guestPath
        self.readOnly = readOnly
        self.defaultAccess = defaultAccess
        self.required = required
    }

    /// Virtio-FS mount tag passed to `micropod-vmm --share <tag>:<hostPath>`.
    public var virtiofsTag: String { "mp-vol-\(name)" }

    /// Mount point inside the Linux VM. Defaults to `hostPath` so host-side
    /// `-v /Volumes/...:/data` paths resolve identically inside the VM.
    public var effectiveGuestPath: String {
        if let guestPath, !guestPath.isEmpty { return guestPath }
        return hostPath
    }

    enum CodingKeys: String, CodingKey {
        case name, hostPath, guestPath, readOnly, defaultAccess, required
    }

    public init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        name = try c.decode(String.self, forKey: .name)
        hostPath = try c.decode(String.self, forKey: .hostPath)
        guestPath = try c.decodeIfPresent(String.self, forKey: .guestPath)
        readOnly = try c.decodeIfPresent(Bool.self, forKey: .readOnly) ?? false
        defaultAccess = try c.decodeIfPresent(DefaultAccess.self, forKey: .defaultAccess) ?? .deny
        required = try c.decodeIfPresent(Bool.self, forKey: .required) ?? false
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(name, forKey: .name)
        try c.encode(hostPath, forKey: .hostPath)
        try c.encodeIfPresent(guestPath, forKey: .guestPath)
        if readOnly { try c.encode(readOnly, forKey: .readOnly) }
        if defaultAccess != .deny { try c.encode(defaultAccess, forKey: .defaultAccess) }
        if required { try c.encode(required, forKey: .required) }
    }

    public func validate(machineRoot: URL? = nil) throws {
        let namePattern = #"^[a-z0-9][a-z0-9_-]{0,31}$"#
        guard name.range(of: namePattern, options: .regularExpression) != nil else {
            throw MicropodError.message(
                "invalidArgument: share name '\(name)' must be 1..32 chars matching [a-z0-9_-] starting with alphanumeric"
            )
        }
        try Self.validateCanonicalAbsolutePath(hostPath, what: "share '\(name)' hostPath")
        try HVFMachineLayout.validateSpecPath(hostPath, what: "share '\(name)' hostPath")
        if let guestPath, !guestPath.isEmpty {
            try Self.validateCanonicalAbsolutePath(guestPath, what: "share '\(name)' guestPath")
            guard !Self.isReservedGuestPath(guestPath) else {
                throw MicropodError.message(
                    "invalidArgument: share '\(name)' guestPath '\(guestPath)' collides with a reserved VM path")
            }
        }
        if let machineRoot {
            let rootPath = HVFMachineLayout.canonicalPath(machineRoot.path)
            let canonicalHost = HVFMachineLayout.canonicalPath(hostPath)
            if canonicalHost == rootPath || canonicalHost.hasPrefix(rootPath + "/")
                || rootPath.hasPrefix(canonicalHost + "/")
            {
                throw MicropodError.message(
                    "invalidArgument: share '\(name)' hostPath '\(hostPath)' must not overlap the HVF machine directory '\(rootPath)'"
                )
            }
        }
    }

    static func validateCanonicalAbsolutePath(_ path: String, what: String) throws {
        let components = path.split(separator: "/", omittingEmptySubsequences: false).dropFirst()
        guard path.hasPrefix("/"), path != "/",
            !components.contains(where: { $0.isEmpty || $0 == "." || $0 == ".." })
        else {
            throw MicropodError.message("invalidArgument: \(what) must be a canonical absolute path, got '\(path)'")
        }
    }

    static func isReservedGuestPath(_ path: String) -> Bool {
        let reserved = [
            "/proc", "/sys", "/dev", "/run", "/etc", "/bin", "/sbin", "/usr", "/lib", "/opt/micropod-oci",
            "/var/lib/micropod", "/var/lib/containerd",
        ]
        return reserved.contains { path == $0 || path.hasPrefix($0 + "/") }
    }
}

/// Container identity selectors used to scope a volume grant to specific
/// GitHub Actions runners, Cuttlefish projects, cache scopes, or labels.
public struct HVFVolumeMatcher: Codable, Sendable, Equatable {
    /// GitHub runner / repository patterns (e.g. `"dorja-labs/sfh-next"`, `"skunkworq/*"`).
    /// Matches `io.micropod.runner`, `io.micropod.github.repository`, `github.repository`,
    /// or the trailing runner pool segment of `cuttle.owner` (normalizing `/` <-> `_`).
    public var runners: [String]
    /// Project patterns (e.g. `"sfh-next"`, `"cuttlefish"`).
    /// Matches `io.micropod.project` or `io.micropod.cache.scope` (`<project>` or `cf-<project>-*`).
    public var projects: [String]
    /// Glob patterns matched against `io.micropod.cache.scope`.
    public var scopes: [String]
    /// Key -> glob value matched against container labels (all entries must match).
    public var labels: [String: String]
    /// Glob patterns matched against the container name.
    public var names: [String]

    public init(
        runners: [String] = [],
        projects: [String] = [],
        scopes: [String] = [],
        labels: [String: String] = [:],
        names: [String] = []
    ) {
        self.runners = runners
        self.projects = projects
        self.scopes = scopes
        self.labels = labels
        self.names = names
    }

    public var isEmpty: Bool {
        runners.isEmpty && projects.isEmpty && scopes.isEmpty && labels.isEmpty && names.isEmpty
    }

    enum CodingKeys: String, CodingKey {
        case runners, projects, scopes, labels, names
    }

    public init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        runners = try c.decodeIfPresent([String].self, forKey: .runners) ?? []
        projects = try c.decodeIfPresent([String].self, forKey: .projects) ?? []
        scopes = try c.decodeIfPresent([String].self, forKey: .scopes) ?? []
        labels = try c.decodeIfPresent([String: String].self, forKey: .labels) ?? [:]
        names = try c.decodeIfPresent([String].self, forKey: .names) ?? []
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        if !runners.isEmpty { try c.encode(runners, forKey: .runners) }
        if !projects.isEmpty { try c.encode(projects, forKey: .projects) }
        if !scopes.isEmpty { try c.encode(scopes, forKey: .scopes) }
        if !labels.isEmpty { try c.encode(labels, forKey: .labels) }
        if !names.isEmpty { try c.encode(names, forKey: .names) }
    }
}

/// A per-project / per-GitHub-runner volume grant. Hot-reloaded by the guest
/// engine via `<root>/run/guest-config/volumes-policy.json` without restarting
/// the HVF machine.
public struct HVFVolumeGrant: Codable, Sendable, Equatable {
    public enum TrustRequirement: String, Codable, Sendable, Equatable, CaseIterable {
        case any
        case trusted
    }

    public var id: String
    /// Either `"share:<shareName>[/<subpath>]"` or `"volume:<dockerVolumeName>[/<subpath>]"`.
    public var source: String
    /// Container mount path (required when `autoMount` is true).
    public var target: String?
    /// Automatically mount this volume into matching containers on create.
    public var autoMount: Bool
    /// Force read-only for every matched container.
    public var readOnly: Bool
    /// Automatically downgrade untrusted containers (e.g. untrusted PR runners)
    /// to read-only even when `readOnly` is false. Defaults to `true`.
    public var untrustedReadOnly: Bool
    /// Minimum trust tier required (`any` or `trusted`).
    public var trust: TrustRequirement
    public var match: HVFVolumeMatcher
    /// Optional environment variables injected when `autoMount` attaches this grant.
    public var env: [String: String]

    public init(
        id: String,
        source: String,
        target: String? = nil,
        autoMount: Bool = false,
        readOnly: Bool = false,
        untrustedReadOnly: Bool = true,
        trust: TrustRequirement = .any,
        match: HVFVolumeMatcher = HVFVolumeMatcher(),
        env: [String: String] = [:]
    ) {
        self.id = id
        self.source = source
        self.target = target
        self.autoMount = autoMount
        self.readOnly = readOnly
        self.untrustedReadOnly = untrustedReadOnly
        self.trust = trust
        self.match = match
        self.env = env
    }

    enum CodingKeys: String, CodingKey {
        case id, source, target, autoMount, readOnly, untrustedReadOnly, trust, match, env
    }

    public init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id)
        source = try c.decode(String.self, forKey: .source)
        target = try c.decodeIfPresent(String.self, forKey: .target)
        autoMount = try c.decodeIfPresent(Bool.self, forKey: .autoMount) ?? false
        readOnly = try c.decodeIfPresent(Bool.self, forKey: .readOnly) ?? false
        untrustedReadOnly = try c.decodeIfPresent(Bool.self, forKey: .untrustedReadOnly) ?? true
        trust = try c.decodeIfPresent(TrustRequirement.self, forKey: .trust) ?? .any
        match = try c.decodeIfPresent(HVFVolumeMatcher.self, forKey: .match) ?? HVFVolumeMatcher()
        env = try c.decodeIfPresent([String: String].self, forKey: .env) ?? [:]
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(source, forKey: .source)
        try c.encodeIfPresent(target, forKey: .target)
        if autoMount { try c.encode(autoMount, forKey: .autoMount) }
        if readOnly { try c.encode(readOnly, forKey: .readOnly) }
        try c.encode(untrustedReadOnly, forKey: .untrustedReadOnly)
        if trust != .any { try c.encode(trust, forKey: .trust) }
        try c.encode(match, forKey: .match)
        if !env.isEmpty { try c.encode(env, forKey: .env) }
    }

    public func parsedSource() throws -> (kind: String, name: String, subpath: String) {
        if let rest = source.dropPrefix("share:") {
            let (name, sub) = Self.splitNameAndSubpath(rest)
            guard !name.isEmpty else {
                throw MicropodError.message("invalidArgument: grant '\(id)' source '\(source)' lacks a share name")
            }
            return ("share", name, sub)
        }
        if let rest = source.dropPrefix("volume:") {
            let (name, sub) = Self.splitNameAndSubpath(rest)
            let volPattern = #"^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$"#
            guard name.range(of: volPattern, options: .regularExpression) != nil else {
                throw MicropodError.message("invalidArgument: grant '\(id)' invalid Docker volume name '\(name)'")
            }
            return ("volume", name, sub)
        }
        throw MicropodError.message(
            "invalidArgument: grant '\(id)' source '\(source)' must start with 'share:<name>' or 'volume:<name>'")
    }

    private static func splitNameAndSubpath(_ raw: String) -> (String, String) {
        if let slash = raw.firstIndex(of: "/") {
            let name = String(raw[..<slash])
            let sub = String(raw[raw.index(after: slash)...])
            return (name, sub)
        }
        return (raw, "")
    }

    public func validate(sharesByName: [String: HVFMachineShare]) throws {
        let idPattern = #"^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$"#
        guard id.range(of: idPattern, options: .regularExpression) != nil else {
            throw MicropodError.message("invalidArgument: volume grant id '\(id)' must match [A-Za-z0-9_.-]")
        }
        let parsed = try parsedSource()
        if !parsed.subpath.isEmpty {
            let parts = parsed.subpath.split(separator: "/", omittingEmptySubsequences: false)
            guard !parts.contains(where: { $0.isEmpty || $0 == "." || $0 == ".." }) else {
                throw MicropodError.message(
                    "invalidArgument: grant '\(id)' source subpath '\(parsed.subpath)' must be clean and relative")
            }
        }
        if parsed.kind == "share" && sharesByName[parsed.name] == nil {
            throw MicropodError.message(
                "invalidArgument: grant '\(id)' references unknown share '\(parsed.name)' — add it first with `micropod machine volume share add \(parsed.name) <host-path>`"
            )
        }
        if autoMount {
            guard let target, !target.isEmpty else {
                throw MicropodError.message("invalidArgument: grant '\(id)' with autoMount requires a target path")
            }
            try HVFMachineShare.validateCanonicalAbsolutePath(target, what: "grant '\(id)' target")
        } else if let target, !target.isEmpty {
            try HVFMachineShare.validateCanonicalAbsolutePath(target, what: "grant '\(id)' target")
        }
        guard !match.isEmpty else {
            throw MicropodError.message(
                "invalidArgument: grant '\(id)' must specify at least one selector (--runner, --project, --scope, --label, or --name)"
            )
        }
        for key in env.keys {
            guard !key.isEmpty, !key.contains("="), !key.contains("\0") else {
                throw MicropodError.message("invalidArgument: grant '\(id)' invalid env variable name '\(key)'")
            }
        }
    }
}

/// Machine-wide per-project / per-runner volume policy persisted in
/// `machine.json` (`volumes`) and rendered to
/// `<root>/run/guest-config/volumes-policy.json` alongside active `shares`.
public struct HVFMachineVolumePolicy: Codable, Sendable, Equatable {
    public static let currentVersion = 1
    public static let fileName = "volumes-policy.json"

    public var version: Int
    public var grants: [HVFVolumeGrant]

    public init(version: Int = HVFMachineVolumePolicy.currentVersion, grants: [HVFVolumeGrant] = []) {
        self.version = version
        self.grants = grants
    }

    public func validate(shares: [HVFMachineShare], machineRoot: URL? = nil) throws {
        guard version == Self.currentVersion else {
            throw MicropodError.message("invalidArgument: unsupported volumes policy version \(version)")
        }
        var sharesByName: [String: HVFMachineShare] = [:]
        var guestPaths = Set<String>()
        for share in shares {
            try share.validate(machineRoot: machineRoot)
            guard sharesByName[share.name] == nil else {
                throw MicropodError.message("invalidArgument: duplicate share name '\(share.name)'")
            }
            let gp = share.effectiveGuestPath
            guard guestPaths.insert(gp).inserted else {
                throw MicropodError.message("invalidArgument: duplicate share guestPath '\(gp)'")
            }
            sharesByName[share.name] = share
        }
        var seenIDs = Set<String>()
        for grant in grants {
            guard seenIDs.insert(grant.id).inserted else {
                throw MicropodError.message("invalidArgument: duplicate volume grant id '\(grant.id)'")
            }
            try grant.validate(sharesByName: sharesByName)
        }
    }

    /// Wire payload written to `<root>/run/guest-config/volumes-policy.json`
    /// and read by both `vmm/guest-init` and `guest/runner`.
    public struct RenderedGuestPolicy: Codable, Sendable, Equatable {
        public struct ShareEntry: Codable, Sendable, Equatable {
            public var name: String
            public var tag: String
            public var hostPath: String
            public var guestPath: String
            public var readOnly: Bool
            public var defaultAccess: String
            public var required: Bool
        }

        public var version: Int
        public var shares: [ShareEntry]
        public var grants: [HVFVolumeGrant]
    }

    public static func render(config: HVFMachineConfig) -> RenderedGuestPolicy {
        let shareEntries = config.shares.map {
            RenderedGuestPolicy.ShareEntry(
                name: $0.name,
                tag: $0.virtiofsTag,
                hostPath: $0.hostPath,
                guestPath: $0.effectiveGuestPath,
                readOnly: $0.readOnly,
                defaultAccess: $0.defaultAccess.rawValue,
                required: $0.required
            )
        }
        let policy = config.volumes ?? HVFMachineVolumePolicy()
        return RenderedGuestPolicy(version: policy.version, shares: shareEntries, grants: policy.grants)
    }

    @discardableResult
    public static func writeGuestFile(layout: HVFMachineLayout, fallback: HVFMachineConfig? = nil) throws
        -> RenderedGuestPolicy
    {
        let config: HVFMachineConfig
        if FileManager.default.fileExists(atPath: layout.config.path) {
            config = try HVFMachineConfig.load(from: layout.config)
        } else if let fallback {
            config = fallback
        } else {
            config = HVFMachineConfig()
        }
        let rendered = render(config: config)
        try FileManager.default.createDirectory(at: layout.guestConfigDirectory, withIntermediateDirectories: true)
        let enc = JSONEncoder()
        enc.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        try HVFFiles.writeAtomically(try enc.encode(rendered), to: layout.volumePolicyFile)
        return rendered
    }

    /// Accepts `share:<name>[/sub]`, `volume:<name>[/sub]`, or an absolute host
    /// path inside a configured share (automatically normalizing it to
    /// `share:<name>[/sub]`).
    public static func normalizeGrantSource(_ raw: String, shares: [HVFMachineShare]) throws -> String {
        if raw.hasPrefix("share:") || raw.hasPrefix("volume:") {
            return raw
        }
        if raw.hasPrefix("/") || raw.hasPrefix("~") {
            let expanded = HVFMachineLayout.canonicalPath(NSString(string: raw).expandingTildeInPath)
            var best: (share: HVFMachineShare, base: String)?
            for sh in shares {
                for base in [sh.hostPath, sh.effectiveGuestPath] {
                    if expanded == base || expanded.hasPrefix(base + "/") {
                        if best == nil || base.count > best!.base.count {
                            best = (sh, base)
                        }
                    }
                }
            }
            guard let match = best else {
                throw MicropodError.message(
                    "invalidArgument: host path '\(expanded)' is not inside any configured share — add one first with `micropod machine volume share add <name> <host-path>`"
                )
            }
            if expanded == match.base {
                return "share:\(match.share.name)"
            }
            let sub = String(expanded.dropFirst(match.base.count + 1))
            return "share:\(match.share.name)/\(sub)"
        }
        throw MicropodError.message(
            "invalidArgument: volume grant source must be share:<name>[/sub], volume:<name>[/sub], or a path inside a configured share (got '\(raw)')"
        )
    }

    // MARK: - Local Policy Evaluation (mirrors guest/runner/volumes_policy_linux.go for `explain`)

    public struct EvaluationInput: Sendable, Equatable {
        public var containerName: String
        public var scope: String
        public var labels: [String: String]
        public var trusted: Bool

        public init(
            containerName: String = "",
            scope: String = "",
            labels: [String: String] = [:],
            trusted: Bool = false
        ) {
            self.containerName = containerName
            self.scope = scope
            self.labels = labels
            self.trusted = trusted
        }
    }

    public struct MatchedGrant: Codable, Sendable, Equatable {
        public var id: String
        public var source: String
        public var resolvedSource: String
        public var target: String?
        public var autoMount: Bool
        public var effectiveReadOnly: Bool
        public var env: [String: String]
    }

    public static func evaluate(
        config: HVFMachineConfig,
        input: EvaluationInput
    ) -> [MatchedGrant] {
        let sharesByName = Dictionary(uniqueKeysWithValues: config.shares.map { ($0.name, $0) })
        let policy = config.volumes ?? HVFMachineVolumePolicy()
        var out: [MatchedGrant] = []
        for grant in policy.grants {
            guard matches(grant: grant, input: input) else { continue }
            guard let parsed = try? grant.parsedSource() else { continue }
            var ro = grant.readOnly
            if !input.trusted && grant.untrustedReadOnly { ro = true }
            let resolved: String
            if parsed.kind == "share" {
                guard let sh = sharesByName[parsed.name] else { continue }
                if sh.readOnly { ro = true }
                resolved = parsed.subpath.isEmpty ? sh.effectiveGuestPath : "\(sh.effectiveGuestPath)/\(parsed.subpath)"
            } else {
                resolved = parsed.subpath.isEmpty ? "volume:\(parsed.name)" : "volume:\(parsed.name)/\(parsed.subpath)"
            }
            out.append(
                MatchedGrant(
                    id: grant.id,
                    source: grant.source,
                    resolvedSource: resolved,
                    target: grant.target,
                    autoMount: grant.autoMount,
                    effectiveReadOnly: ro,
                    env: grant.env
                ))
        }
        return out
    }

    public static func matches(grant: HVFVolumeGrant, input: EvaluationInput) -> Bool {
        if grant.trust == .trusted && !input.trusted { return false }
        let m = grant.match
        if m.isEmpty { return false }
        if !m.runners.isEmpty {
            let candidates = runnerCandidates(labels: input.labels)
            if !m.runners.contains(where: { pattern in
                candidates.contains { runnerMatches(pattern: pattern, candidate: $0) }
            }) {
                return false
            }
        }
        if !m.projects.isEmpty {
            let projectLabel = input.labels["io.micropod.project"] ?? ""
            let scope = effectiveScope(input: input)
            let ok = m.projects.contains { pat in
                if !projectLabel.isEmpty && globMatch(pattern: pat.lowercased(), text: projectLabel.lowercased()) {
                    return true
                }
                if !scope.isEmpty {
                    let s = scope.lowercased()
                    let p = pat.lowercased()
                    if globMatch(pattern: p, text: s) || globMatch(pattern: "cf-\(p)-*", text: s) {
                        return true
                    }
                }
                return false
            }
            if !ok { return false }
        }
        if !m.scopes.isEmpty {
            let scope = effectiveScope(input: input)
            if scope.isEmpty || !m.scopes.contains(where: { globMatch(pattern: $0, text: scope) }) {
                return false
            }
        }
        if !m.labels.isEmpty {
            for (k, pat) in m.labels {
                guard let val = input.labels[k], globMatch(pattern: pat, text: val) else {
                    return false
                }
            }
        }
        if !m.names.isEmpty {
            if input.containerName.isEmpty
                || !m.names.contains(where: { globMatch(pattern: $0, text: input.containerName) })
            {
                return false
            }
        }
        return true
    }

    private static func effectiveScope(input: EvaluationInput) -> String {
        if !input.scope.isEmpty { return input.scope }
        return input.labels["io.micropod.cache.scope"] ?? input.labels["com.micropod.cache.scope"] ?? ""
    }

    private static func runnerCandidates(labels: [String: String]) -> [String] {
        var out: [String] = []
        for key in ["io.micropod.runner", "io.micropod.github.repository", "github.repository"] {
            if let v = labels[key], !v.isEmpty { out.append(v) }
        }
        if let owner = labels["cuttle.owner"], !owner.isEmpty {
            out.append(owner)
            if let slash = owner.lastIndex(of: "/") {
                let tail = String(owner[owner.index(after: slash)...])
                if !tail.isEmpty { out.append(tail) }
            }
        }
        return out
    }

    private static func runnerMatches(pattern: String, candidate: String) -> Bool {
        let p = pattern.lowercased()
        let c = candidate.lowercased()
        if globMatch(pattern: p, text: c) { return true }
        // Match GitHub "owner/repo" against Cuttlefish runner pool's "owner_repo" dir name.
        let pUnderscore = p.replacingOccurrences(of: "/", with: "_")
        if globMatch(pattern: pUnderscore, text: c) { return true }
        return false
    }

    /// Simple `*` / `?` wildcard matcher (matches Go's `volumeGlobMatch` byte-for-byte).
    public static func globMatch(pattern: String, text: String) -> Bool {
        let p = Array(pattern)
        let s = Array(text)
        var pi = 0
        var si = 0
        var starIdx = -1
        var matchIdx = 0
        while si < s.count {
            if pi < p.count && (p[pi] == "?" || p[pi] == s[si]) {
                pi += 1
                si += 1
            } else if pi < p.count && p[pi] == "*" {
                starIdx = pi
                matchIdx = si
                pi += 1
            } else if starIdx != -1 {
                pi = starIdx + 1
                matchIdx += 1
                si = matchIdx
            } else {
                return false
            }
        }
        while pi < p.count && p[pi] == "*" { pi += 1 }
        return pi == p.count
    }
}

// MARK: - Live Guest Volume Policy Inspection (`GET /micropod/volumes/policy`)

public struct HVFVolumePolicyStatus: Codable, Sendable, Equatable {
    public struct ShareStatus: Codable, Sendable, Equatable {
        public let name: String
        public let tag: String
        public let hostPath: String
        public let guestPath: String
        public let readOnly: Bool
        public let defaultAccess: String
        public let required: Bool
        public let configured: Bool
        public let mounted: Bool
        public let status: String
    }

    public struct Counters: Codable, Sendable, Equatable {
        public let autoMounts: UInt64
        public let explicitAllows: UInt64
        public let denies: UInt64
        public let skippedUnmounted: UInt64
    }

    public let version: Int
    public let policyFile: String
    public let hostConfig: String
    public let failedClosed: Bool
    public let shares: [ShareStatus]
    public let grants: [HVFVolumeGrant]
    public let counters: Counters
}

extension HVFMachineClient {
    /// Query live extra-share mount state, active volume grants and counters from `GET /micropod/volumes/policy`.
    public func volumePolicyStatus(timeout: Duration = .seconds(5)) async throws -> HVFVolumePolicyStatus {
        guard FileManager.default.fileExists(atPath: layout.dockerSocket.path) else {
            throw MicropodError.message("hvf machine is not running (no socket at \(layout.dockerSocket.path))")
        }
        let resp = try await docker.request("GET", "/micropod/volumes/policy", timeout: timeout)
        guard resp.status == 200 else {
            throw MicropodError.message(
                "guest volume policy inspection failed (HTTP \(resp.status)): \(String(decoding: resp.body, as: UTF8.self))"
            )
        }
        return try JSONDecoder().decode(HVFVolumePolicyStatus.self, from: resp.body)
    }
}

private extension String {
    func dropPrefix(_ prefix: String) -> String? {
        guard hasPrefix(prefix) else { return nil }
        return String(dropFirst(prefix.count))
    }
}
