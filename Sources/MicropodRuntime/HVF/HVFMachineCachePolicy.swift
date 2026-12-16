import Foundation
import MicropodCore

/// The machine-wide dependency-cache policy: the optional `cache` section
/// of machine.json, rendered for the guest engine as
/// `<root>/run/guest-config/cache-policy.json`.
///
/// The guest engine attaches the caches of every container started through
/// the machine's Docker socket by this policy; per container, the labels
/// `io.micropod.cache` and `io.micropod.cache.scope` refine it. Keys this
/// host does not know are kept in machine.json and passed to the guest as
/// they are, so a newer guest's settings survive an older CLI.
///
/// ```json
/// {
///   "allowedScopes" : ["*"],
///   "buildkit" : { "registerBuildx" : false },
///   "defaultScope" : "default",
///   "goTrimpath" : true,
///   "mode" : "auto",
///   "pnpmLegacyEnv" : true,
///   "tools" : ["gomod", "gobuild", "npm", "pnpm", "yarn", "yarnberry", "pip", "uv", "cargo", "corepack"],
///   "version" : 1
/// }
/// ```
public struct HVFMachineCachePolicy: Codable, Sendable, Equatable {
    public static let currentVersion = 1
    /// The rendered file's name in `HVFMachineLayout.guestConfigDirectory`.
    public static let fileName = "cache-policy.json"

    public enum Mode: String, Codable, Sendable, Equatable, CaseIterable {
        /// Attach every enabled tool's cache to every container.
        case auto
        /// Attach nothing, whatever a container asks for.
        case off
    }

    /// A container's cache trust tier. A trusted container writes the shared
    /// stores it uses; an untrusted one only reads them (copy-on-write views
    /// or read-only binds), through every path: auto-attached caches, legacy
    /// alias volumes and `docker cp`.
    public enum Trust: String, Codable, Sendable, Equatable, CaseIterable {
        case trusted
        case untrusted
    }

    /// Which containers the host may hand the machine's Docker API by
    /// binding `/var/run/docker.sock` into them (the delegated, family-scoped
    /// socket a CI step uses for Testcontainers, compose and `docker build`).
    public enum DockerSocket: String, Codable, Sendable, Equatable, CaseIterable {
        /// Only a trusted container: the shipped default.
        case trusted
        /// A container of any tier. For a machine whose owner accepts that
        /// its jobs share one engine (a CI rig in shared-engine mode): an
        /// untrusted job then shares the machine's kernel, image store and
        /// BuildKit layer cache with every other job. Nothing about cache
        /// trust changes: an untrusted container and everything it creates
        /// on its socket still only read the shared dependency caches.
        case any
    }

    /// Whose image names a job's `docker tag`, build, load and pull write, and
    /// which names its references resolve to (guest/runner
    /// `docker_image_scope_linux.go`).
    public enum ImageNames: String, Codable, Sendable, Equatable, CaseIterable {
        /// The machine's one set of names: a tag any job writes is what every
        /// job, and this Mac's owner, then runs by that tag. The shipped
        /// default.
        case shared
        /// A job family's names are its own: what it tags, builds, loads or
        /// pulls is a record of its own, its references resolve to its own
        /// records first and then to the machine's, and it never writes the
        /// machine's. For a machine that gives jobs of any tier a Docker
        /// socket (shared-engine mode).
        case family
    }

    /// What a container that names no CPU, memory or process limit gets.
    public enum DefaultLimits: String, Codable, Sendable, Equatable, CaseIterable {
        /// One CPU, 1 GiB and 512 processes: the shipped default.
        case job
        /// No CPU quota, the machine's memory and 65536 processes, as a
        /// Docker daemon gives: for a machine whose scheduler admits work by
        /// the machine's real load (`GetMachineCapacity`), and for clients
        /// that never name a limit (a GitHub Actions runner's job and
        /// service containers, compose files, Testcontainers).
        case none
    }

    /// Who may create a privileged container (`docker run --privileged`:
    /// every capability and device, no seccomp or AppArmor), as local
    /// Kubernetes (kind) and docker-in-docker need. A privileged container is
    /// root on the machine's kernel, which every job on the machine shares.
    public enum PrivilegedContainers: String, Codable, Sendable, Equatable, CaseIterable {
        /// Refused on every socket: the shipped default.
        case off
        /// Only requests on the machine's own Docker socket (the Mac's side).
        case host
        /// The machine's own socket, and the Docker socket of a job container
        /// of the trusted tier. An untrusted job never gets one.
        case trusted
    }

    /// `sealedGo`: the sealed rig-wide Go build store the guest engine's own
    /// seeder fills with compiled standard-library and public third-party
    /// packages, and every Go build-cache view of every tier reads as its top
    /// lower (guest/runner `caches_sealed_linux.go`). Host-owned: nothing a
    /// container or a Docker API call does can turn it on or put anything in
    /// it.
    ///
    /// ```json
    /// "sealedGo": {"mode": "std", "toolchains": ["docker.io/library/golang@sha256:<64 hex>"]}
    /// ```
    public struct SealedGo: Codable, Sendable, Equatable {
        public enum Mode: String, Codable, Sendable, Equatable, CaseIterable {
            /// Nothing seeded, no view takes it: the default.
            case off
            /// The standard library of each pinned toolchain, per build
            /// configuration (`configs`).
            case std
            /// Also the public third-party packages readers compiled
            /// themselves, from checksum-verified module source the rig's
            /// dependency proxy holds (needs `goProxy`, `proxyUntrusted`, and
            /// a depproxy that answers only-if-cached; runs as std otherwise).
            case modules
        }

        /// The build configurations a std batch can be made in.
        public static let configNames = ["cgo1", "cgo0", "notrimpath", "race"]
        public static let maxToolchains = 4

        public var mode: Mode
        /// The toolchain images, each named by its digest only
        /// (`repository@sha256:<64 hex>`): a tag can be moved by any job
        /// with the machine's Docker socket, a digest cannot.
        public var toolchains: [String]
        /// nil: cgo1, cgo0 and notrimpath.
        public var configs: [String]?
        /// The store's bytes on the cache disk (default 8 GiB), counted
        /// apart from the scopes' `maxBytes`.
        public var maxBytes: UInt64?
        /// Each requesting scope's share of `maxBytes` (default 2 GiB).
        public var scopeQuotaBytes: UInt64?
        public var seedCPUs: Int?
        public var seedIdleBusyCPUs: Int?
        public var seedFreezeBusyCPUs: Int?
        public var seedsPerHour: Int?
        public var seedsPerScopeHour: Int?
        /// Unknown keys, passed through.
        public var extra: [String: JSONValue]

        static let knownKeys: Set<String> = [
            "mode", "toolchains", "configs", "maxBytes", "scopeQuotaBytes", "seedCPUs", "seedIdleBusyCPUs",
            "seedFreezeBusyCPUs", "seedsPerHour", "seedsPerScopeHour",
        ]

        public init(
            mode: Mode = .off, toolchains: [String] = [], configs: [String]? = nil, maxBytes: UInt64? = nil,
            scopeQuotaBytes: UInt64? = nil, seedCPUs: Int? = nil, seedIdleBusyCPUs: Int? = nil,
            seedFreezeBusyCPUs: Int? = nil, seedsPerHour: Int? = nil, seedsPerScopeHour: Int? = nil,
            extra: [String: JSONValue] = [:]
        ) {
            self.mode = mode
            self.toolchains = toolchains
            self.configs = configs
            self.maxBytes = maxBytes
            self.scopeQuotaBytes = scopeQuotaBytes
            self.seedCPUs = seedCPUs
            self.seedIdleBusyCPUs = seedIdleBusyCPUs
            self.seedFreezeBusyCPUs = seedFreezeBusyCPUs
            self.seedsPerHour = seedsPerHour
            self.seedsPerScopeHour = seedsPerScopeHour
            self.extra = extra
        }

        public init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: HVFJSONKey.self)
            func key(_ name: String) -> HVFJSONKey { HVFJSONKey(name) }
            if let raw = try c.decodeIfPresent(String.self, forKey: key("mode")) {
                guard let mode = Mode(rawValue: raw) else {
                    throw DecodingError.dataCorruptedError(
                        forKey: key("mode"), in: c,
                        debugDescription: "sealedGo mode must be off, std or modules, got '\(raw)'")
                }
                self.mode = mode
            } else {
                mode = .off
            }
            toolchains = try c.decodeIfPresent([String].self, forKey: key("toolchains")) ?? []
            configs = try c.decodeIfPresent([String].self, forKey: key("configs"))
            maxBytes = try c.decodeIfPresent(UInt64.self, forKey: key("maxBytes"))
            scopeQuotaBytes = try c.decodeIfPresent(UInt64.self, forKey: key("scopeQuotaBytes"))
            seedCPUs = try c.decodeIfPresent(Int.self, forKey: key("seedCPUs"))
            seedIdleBusyCPUs = try c.decodeIfPresent(Int.self, forKey: key("seedIdleBusyCPUs"))
            seedFreezeBusyCPUs = try c.decodeIfPresent(Int.self, forKey: key("seedFreezeBusyCPUs"))
            seedsPerHour = try c.decodeIfPresent(Int.self, forKey: key("seedsPerHour"))
            seedsPerScopeHour = try c.decodeIfPresent(Int.self, forKey: key("seedsPerScopeHour"))
            extra = try HVFJSONKey.unknown(in: c, known: Self.knownKeys)
        }

        public func encode(to encoder: any Encoder) throws {
            var c = encoder.container(keyedBy: HVFJSONKey.self)
            try c.encode(mode.rawValue, forKey: HVFJSONKey("mode"))
            if !toolchains.isEmpty { try c.encode(toolchains, forKey: HVFJSONKey("toolchains")) }
            try c.encodeIfPresent(configs, forKey: HVFJSONKey("configs"))
            try c.encodeIfPresent(maxBytes, forKey: HVFJSONKey("maxBytes"))
            try c.encodeIfPresent(scopeQuotaBytes, forKey: HVFJSONKey("scopeQuotaBytes"))
            try c.encodeIfPresent(seedCPUs, forKey: HVFJSONKey("seedCPUs"))
            try c.encodeIfPresent(seedIdleBusyCPUs, forKey: HVFJSONKey("seedIdleBusyCPUs"))
            try c.encodeIfPresent(seedFreezeBusyCPUs, forKey: HVFJSONKey("seedFreezeBusyCPUs"))
            try c.encodeIfPresent(seedsPerHour, forKey: HVFJSONKey("seedsPerHour"))
            try c.encodeIfPresent(seedsPerScopeHour, forKey: HVFJSONKey("seedsPerScopeHour"))
            for (name, value) in extra where !Self.knownKeys.contains(name) {
                try c.encode(value, forKey: HVFJSONKey(name))
            }
        }

        /// `repository@sha256:<64 lowercase hex>`, with no tag, in the
        /// reference grammar: what the guest accepts as a pinned toolchain.
        public static func isDigestReference(_ ref: String) -> Bool {
            canonicalDigestReference(ref) != nil
        }

        /// The guest's reading of a pinned toolchain (guest/runner
        /// sealedToolchainRef: reference.ParseNormalizedNamed of
        /// github.com/distribution/reference v0.6.0): the normalized reference
        /// (`docker.io/library/golang@sha256:...` for `golang@sha256:...`), or
        /// nil for every reference the guest refuses, which would fail the
        /// whole cache policy closed there. One `@`, `sha256:` and 64
        /// lowercase hex digits, no whitespace, no tag; the repository's path
        /// lowercase components (`[a-z0-9]+` joined by `.`, `_`, `__` or
        /// dashes) of at most 255 characters, behind an optional registry
        /// host (and port) that Docker's rule tells from a first path
        /// component. The shared table guest/runner/testdata/
        /// sealed_toolchain_refs.json holds the guest's answers.
        public static func canonicalDigestReference(_ ref: String) -> String? {
            guard !ref.contains(where: { $0.isWhitespace }), let at = ref.firstIndex(of: "@"),
                ref.lastIndex(of: "@") == at
            else { return nil }
            let name = String(ref[..<at])
            let digest = String(ref[ref.index(after: at)...])
            guard digest.hasPrefix("sha256:") else { return nil }
            let hex = digest.dropFirst("sha256:".count)
            guard hex.count == 64, hex.allSatisfy({ ("0"..."9").contains($0) || ("a"..."f").contains($0) }) else {
                return nil
            }
            // splitDockerDomain: a first component that is localhost, names a
            // host (a dot or a port) or is not lowercase is the registry;
            // anything else is a Docker Hub path.
            var domain = "docker.io"
            var path = name
            if let slash = name.firstIndex(of: "/") {
                let first = String(name[..<slash])
                if first == "localhost" || first.contains(".") || first.contains(":") || first.lowercased() != first {
                    domain = first == "index.docker.io" ? "docker.io" : first
                    path = String(name[name.index(after: slash)...])
                }
            }
            if domain == "docker.io", !path.contains("/") { path = "library/" + path }
            guard path.utf8.count <= 255, Self.matches(Self.pathPattern, path), Self.matches(Self.domainPattern, domain)
            else { return nil }
            return domain + "/" + path + "@" + digest
        }

        // The reference grammar (distribution/reference regexp.go).
        static let pathPattern = #"^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$"#
        static let domainPattern =
            #"^(?:(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9])(?:\.(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9]))*|\[[a-fA-F0-9:]+\])(?::[0-9]+)?$"#

        static func matches(_ pattern: String, _ s: String) -> Bool {
            guard let re = try? NSRegularExpression(pattern: pattern) else { return false }
            let range = NSRange(s.startIndex..., in: s)
            return re.firstMatch(in: s, options: [], range: range)?.range == range
        }

        public func validate() throws {
            func invalid(_ detail: String) -> MicropodError {
                .message("invalidArgument: hvf cache policy: sealedGo \(detail)")
            }
            guard toolchains.count <= Self.maxToolchains else {
                throw invalid("names \(toolchains.count) toolchains (at most \(Self.maxToolchains))")
            }
            for ref in toolchains where !Self.isDigestReference(ref) {
                throw invalid("toolchain '\(ref)' must be an image named by its sha256 digest (repository@sha256:...)")
            }
            // Twice by the guest's normalized name: golang@sha256:X and
            // docker.io/library/golang@sha256:X are one toolchain.
            let canonical = toolchains.compactMap(Self.canonicalDigestReference)
            guard Set(canonical).count == canonical.count else { throw invalid("names a toolchain twice") }
            for config in configs ?? [] where !Self.configNames.contains(config) {
                throw invalid("config '\(config)' must be one of \(Self.configNames.joined(separator: ", "))")
            }
            func range(_ name: String, _ value: Int?, _ low: Int, _ high: Int) throws {
                if let value, !(low...high).contains(value) {
                    throw invalid("\(name) \(value) is outside \(low)...\(high)")
                }
            }
            try range("seedCPUs", seedCPUs, 1, 64)
            try range("seedIdleBusyCPUs", seedIdleBusyCPUs, 1, 1024)
            try range("seedFreezeBusyCPUs", seedFreezeBusyCPUs, 1, 1024)
            try range("seedsPerHour", seedsPerHour, 1, 1000)
            try range("seedsPerScopeHour", seedsPerScopeHour, 1, 1000)
            if let maxBytes, maxBytes != 0, maxBytes < 1 << 30 { throw invalid("maxBytes \(maxBytes) is below 1 GiB") }
            if mode != .off, toolchains.isEmpty { throw invalid("mode \(mode.rawValue) names no toolchain") }
        }
    }

    /// `buildkit` settings: what `machine start` does about BuildKit.
    public struct BuildKit: Codable, Sendable, Equatable {
        /// `machine start` installs the fallback buildx builder
        /// (`machine builder install`) when the engine cannot serve
        /// `docker build` on its Docker socket.
        public var registerBuildx: Bool
        /// Unknown keys, passed through.
        public var extra: [String: JSONValue]

        public init(registerBuildx: Bool = false, extra: [String: JSONValue] = [:]) {
            self.registerBuildx = registerBuildx
            self.extra = extra
        }

        public init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: HVFJSONKey.self)
            registerBuildx = try c.decodeIfPresent(Bool.self, forKey: HVFJSONKey("registerBuildx")) ?? false
            extra = try HVFJSONKey.unknown(in: c, known: ["registerBuildx"])
        }

        public func encode(to encoder: any Encoder) throws {
            var c = encoder.container(keyedBy: HVFJSONKey.self)
            try c.encode(registerBuildx, forKey: HVFJSONKey("registerBuildx"))
            for (key, value) in extra { try c.encode(value, forKey: HVFJSONKey(key)) }
        }
    }

    /// The guest engine's cache kinds, in its table order.
    public static let toolKinds = [
        "gomod", "gobuild", "golangcilint", "npm", "pnpm", "yarn", "yarnberry", "pip", "uv", "cargo", "corepack",
        "maven", "gradle", "bun", "sccache", "playwright", "swiftpm",
    ]
    /// The kinds `sharedL0` shares across projects in scope `global`: the
    /// stores whose tools verify what they read by content hash on every
    /// read (Go's module cache against go.sum and the checksum database,
    /// npm's cacache and pnpm's store against their integrity hashes). Every
    /// other store stays in the container's own scope (guest cacheTable).
    public static let globalKinds = ["gomod", "npm", "pnpm"]
    /// Names that stand for several kinds.
    public static let toolGroups: [String: [String]] = ["go": ["gomod", "gobuild"]]
    /// Every name a tool list may use: the kinds and the groups.
    public static var toolNames: [String] { ["go"] + toolKinds }

    public var version: Int
    public var mode: Mode
    /// The scope a container without one gets. "" attaches caches only to
    /// containers that name a scope.
    public var defaultScope: String
    /// Scopes containers may name: exact names, or a prefix ending in `*`
    /// (`"*"` allows every scope). A disallowed scope fails the create
    /// (HTTP 400) rather than falling back.
    public var allowedScopes: [String]
    /// The kinds (or groups) that attach; the rendered file names kinds only.
    public var tools: [String]
    /// Append ` -trimpath` to GOFLAGS when the Go build cache attaches.
    public var goTrimpath: Bool
    /// Also set `npm_config_store_dir`, which pnpm 9 and 10 read (pnpm 11
    /// and later read only `pnpm_config_store_dir`).
    public var pnpmLegacyEnv: Bool
    /// Fleet sharing: share the stores in `globalKinds` (gomod, npm, pnpm)
    /// in scope `global` even when containers name a project scope; every
    /// other store, L1 build caches included, stays in the container's scope.
    public var sharedL0: Bool
    /// The tier of a container that names none (`io.micropod.cache.trust`).
    /// nil is not set: trusted, the shipped default, where an unlabeled
    /// `docker run` warms the caches. Nothing sets untrusted by itself, on a
    /// rig neither (`rigDefaultTrustHint`): only the owner does. A container may lower
    /// its own tier, but may claim trusted only while this is trusted or on
    /// the host-facing Docker socket; one created from inside a container is
    /// never more trusted than that container.
    public var defaultTrust: Trust?
    /// Also inject `goProxy` and `npmRegistry` into untrusted containers.
    public var proxyUntrusted: Bool
    /// Who may be given a Docker socket (`DockerSocket`). nil is not set:
    /// trusted containers only. Host-owned like `defaultTrust`: the CLI
    /// writes it, and the API changes it only on the owner's private socket.
    public var dockerSocket: DockerSocket?
    /// What a container naming no limit gets (`DefaultLimits`). nil is not
    /// set: `job`. Host-owned like `dockerSocket`.
    public var defaultLimits: DefaultLimits?
    /// Who may create privileged containers (`PrivilegedContainers`). nil is
    /// not set: `off`. Host-owned like `dockerSocket`.
    public var privilegedContainers: PrivilegedContainers?
    /// Whose image names a job writes (`ImageNames`). nil is not set:
    /// `shared`. Host-owned like `dockerSocket`: the CLI writes it, and the
    /// API changes it only on the owner's private socket. The guest reads it
    /// from its policy file, so a running machine applies a change at once.
    public var imageNames: ImageNames?
    /// What machine.json said when its `imageNames` was neither `shared`,
    /// `family` nor empty: read as `family`, as the guest reads it, and named
    /// in `loadWarnings`. Never saved: the next save writes `family`.
    public var imageNamesAsRead: String?
    /// Optional L0 rig Go proxy list, a `GOPROXY` value (e.g.
    /// `http://10.42.0.1:7677/go|direct`). A gateway URL opens a host port
    /// only as `HVFHostPortAllowlist` allows.
    public var goProxy: String?
    /// Optional L0 rig npm registry URL (e.g. `http://10.42.0.1:7677/npm`).
    public var npmRegistry: String?
    /// Optional total cache byte ceiling enforced by the bounded LRU janitor.
    public var maxBytes: UInt64?
    /// Optional idle age cap in days enforced by the bounded LRU janitor.
    public var maxAgeDays: Int?
    /// Optional free-space floor on the guest cache filesystem triggering
    /// pressure-responsive LRU eviction.
    public var minFreeBytes: UInt64?
    public var buildkit: BuildKit
    /// The sealed rig-wide Go build store (`SealedGo`); nil is off.
    public var sealedGo: SealedGo?
    /// A Go build-cache view's private upper gets a fresh `trim.txt`, so Go
    /// does not scan and white out an aged store in every view. nil is on.
    public var goViewTrimStamp: Bool?
    /// The engine removes an anonymous volume (64 hex digits, labelled
    /// `com.docker.volume.anonymous`) once no container has referenced it
    /// for this many seconds; never a named volume. nil is not set: off,
    /// the shipped default, as Docker removes no volume of its own accord
    /// (only `docker volume prune`, `rm -v` and `--rm` do). For a CI rig
    /// where nobody prunes. Host-owned like `privilegedContainers`: only
    /// the CLI and machine.json set it.
    public var pruneAnonymousVolumesAfterSeconds: Int?
    /// In-memory tmpfs pool cap (bytes) for anonymous image VOLUMEs of
    /// ephemeral database/broker service containers (postgres, redis, valkey,
    /// mongo, rabbitmq, clickhouse). nil is not set: off, the shipped default,
    /// keeping every anonymous volume on ext4. Host-owned like
    /// `pruneAnonymousVolumesAfterSeconds`: only the CLI and machine.json set it.
    public var ephemeralServiceTmpfsBytes: UInt64?
    /// The janitor's caps, watermarks, live trim, schedule and protected
    /// scopes (`Eviction`, HVFMachineCacheEviction.swift); nil is every
    /// default. Applies to a running machine within seconds.
    public var eviction: Eviction?
    /// Unknown keys, passed through to machine.json and the guest.
    public var extra: [String: JSONValue]

    public init(
        version: Int = HVFMachineCachePolicy.currentVersion, mode: Mode = .auto, defaultScope: String = "default",
        allowedScopes: [String] = ["*"], tools: [String] = HVFMachineCachePolicy.toolKinds, goTrimpath: Bool = true,
        pnpmLegacyEnv: Bool = true, sharedL0: Bool = false, goProxy: String? = nil, npmRegistry: String? = nil,
        maxBytes: UInt64? = nil, maxAgeDays: Int? = nil, minFreeBytes: UInt64? = nil,
        defaultTrust: Trust? = nil, proxyUntrusted: Bool = false, dockerSocket: DockerSocket? = nil,
        defaultLimits: DefaultLimits? = nil, privilegedContainers: PrivilegedContainers? = nil,
        imageNames: ImageNames? = nil, buildkit: BuildKit = BuildKit(), sealedGo: SealedGo? = nil,
        goViewTrimStamp: Bool? = nil, pruneAnonymousVolumesAfterSeconds: Int? = nil,
        ephemeralServiceTmpfsBytes: UInt64? = nil,
        extra: [String: JSONValue] = [:]
    ) {
        self.version = version
        self.mode = mode
        self.defaultScope = defaultScope
        self.allowedScopes = allowedScopes
        self.tools = tools
        self.goTrimpath = goTrimpath
        self.pnpmLegacyEnv = pnpmLegacyEnv
        self.sharedL0 = sharedL0
        self.goProxy = goProxy
        self.npmRegistry = npmRegistry
        self.maxBytes = maxBytes
        self.maxAgeDays = maxAgeDays
        self.minFreeBytes = minFreeBytes
        self.defaultTrust = defaultTrust
        self.proxyUntrusted = proxyUntrusted
        self.dockerSocket = dockerSocket
        self.defaultLimits = defaultLimits
        self.privilegedContainers = privilegedContainers
        self.imageNames = imageNames
        self.buildkit = buildkit
        self.sealedGo = sealedGo
        self.goViewTrimStamp = goViewTrimStamp
        self.pruneAnonymousVolumesAfterSeconds = pruneAnonymousVolumesAfterSeconds
        self.ephemeralServiceTmpfsBytes = ephemeralServiceTmpfsBytes
        self.extra = extra
    }

    /// `defaultTrust` as the guest applies it.
    public var effectiveDefaultTrust: Trust { defaultTrust ?? .trusted }

    /// `dockerSocket` as the guest applies it.
    public var effectiveDockerSocket: DockerSocket { dockerSocket ?? .trusted }

    /// `defaultLimits` as the guest applies it.
    public var effectiveDefaultLimits: DefaultLimits { defaultLimits ?? .job }

    /// `privilegedContainers` as the guest applies it.
    public var effectivePrivilegedContainers: PrivilegedContainers { privilegedContainers ?? .off }

    /// `imageNames` as the guest applies it.
    public var effectiveImageNames: ImageNames { imageNames ?? .shared }

    /// What `--prune-anonymous-volumes on` sets: an hour.
    public static let defaultPruneAnonymousVolumesAfterSeconds = 3600
    /// The values the guest accepts for `pruneAnonymousVolumesAfterSeconds`
    /// (guest/runner docker_anonymous_volumes_linux.go): no shorter than the
    /// engine's 5-minute sweep, at most a year. It reads any other as off.
    public static let pruneAnonymousVolumesRange = 300...31_536_000
    /// What `--ephemeral-service-tmpfs on` sets: 4 GiB (clamped by the guest
    /// to at most half of VM RAM).
    public static let defaultEphemeralServiceTmpfsBytes: UInt64 = 4 << 30
    /// The values the guest accepts for `ephemeralServiceTmpfsBytes`
    /// (guest/runner docker_service_tmpfs_linux.go): 256 MiB to 32 GiB.
    public static let ephemeralServiceTmpfsRange: ClosedRange<UInt64> = (256 << 20)...(32 << 30)

    /// machine.json `cache.imageNames` read as the guest reads it
    /// (guest/runner caches_linux.go): absent, `null` or `""` is not set
    /// (shared), and any value but `shared` or `family`, a string or not,
    /// is `family`, the stricter reading. Before Micropod knew the key it
    /// passed any value through, so a machine.json that ran under 0.14.6
    /// must still load; only the CLI and the API refuse such a value.
    static func decodeImageNames(_ c: KeyedDecodingContainer<HVFJSONKey>) throws -> (ImageNames?, String?) {
        let key = HVFJSONKey("imageNames")
        guard c.contains(key), try !c.decodeNil(forKey: key) else { return (nil, nil) }
        if let raw = try? c.decode(String.self, forKey: key) {
            if raw.isEmpty { return (nil, nil) }
            if let names = ImageNames(rawValue: raw) { return (names, nil) }
            return (.family, "\"\(raw)\"")
        }
        let value = try c.decode(JSONValue.self, forKey: key)
        let text = (try? JSONEncoder().encode(value)).map { String(decoding: $0, as: UTF8.self) } ?? "a non-string"
        return (.family, text)
    }

    /// What the host read differently from what machine.json says, one line
    /// each, for the supervisor log and `machine cache policy`.
    public var loadWarnings: [String] {
        guard let imageNamesAsRead else { return [] }
        return [
            "machine.json cache.imageNames is \(imageNamesAsRead), which is neither shared nor family: read as "
                + "family, as the guest reads it; `micropod machine cache policy --image-names family` (or shared) "
                + "writes a valid value"
        ]
    }

    static let knownKeys: Set<String> = [
        "version", "mode", "defaultScope", "allowedScopes", "tools", "goTrimpath", "pnpmLegacyEnv",
        "sharedL0", "goProxy", "npmRegistry", "maxBytes", "maxAgeDays", "minFreeBytes", "defaultTrust",
        "proxyUntrusted", "dockerSocket", "defaultLimits", "privilegedContainers", "imageNames", "buildkit",
        "sealedGo", "goViewTrimStamp", "pruneAnonymousVolumesAfterSeconds", "ephemeralServiceTmpfsBytes", "eviction",
    ]

    /// Missing keys take their defaults, like the rest of machine.json.
    public init(from decoder: any Decoder) throws {
        let defaults = HVFMachineCachePolicy()
        let c = try decoder.container(keyedBy: HVFJSONKey.self)
        func key(_ name: String) -> HVFJSONKey { HVFJSONKey(name) }
        version = try c.decodeIfPresent(Int.self, forKey: key("version")) ?? defaults.version
        if let raw = try c.decodeIfPresent(String.self, forKey: key("mode")) {
            guard let mode = Mode(rawValue: raw) else {
                throw DecodingError.dataCorruptedError(
                    forKey: key("mode"), in: c, debugDescription: "cache mode must be auto or off, got '\(raw)'")
            }
            self.mode = mode
        } else {
            mode = defaults.mode
        }
        defaultScope = try c.decodeIfPresent(String.self, forKey: key("defaultScope")) ?? defaults.defaultScope
        allowedScopes = try c.decodeIfPresent([String].self, forKey: key("allowedScopes")) ?? defaults.allowedScopes
        tools = try c.decodeIfPresent([String].self, forKey: key("tools")) ?? defaults.tools
        goTrimpath = try c.decodeIfPresent(Bool.self, forKey: key("goTrimpath")) ?? defaults.goTrimpath
        pnpmLegacyEnv = try c.decodeIfPresent(Bool.self, forKey: key("pnpmLegacyEnv")) ?? defaults.pnpmLegacyEnv
        sharedL0 = try c.decodeIfPresent(Bool.self, forKey: key("sharedL0")) ?? defaults.sharedL0
        goProxy = try c.decodeIfPresent(String.self, forKey: key("goProxy")).flatMap { $0.isEmpty ? nil : $0 }
        npmRegistry = try c.decodeIfPresent(String.self, forKey: key("npmRegistry")).flatMap { $0.isEmpty ? nil : $0 }
        maxBytes = try c.decodeIfPresent(UInt64.self, forKey: key("maxBytes")).flatMap { $0 > 0 ? $0 : nil }
        maxAgeDays = try c.decodeIfPresent(Int.self, forKey: key("maxAgeDays")).flatMap { $0 > 0 ? $0 : nil }
        minFreeBytes = try c.decodeIfPresent(UInt64.self, forKey: key("minFreeBytes")).flatMap { $0 > 0 ? $0 : nil }
        if let raw = try c.decodeIfPresent(String.self, forKey: key("defaultTrust")) {
            guard let trust = Trust(rawValue: raw) else {
                throw DecodingError.dataCorruptedError(
                    forKey: key("defaultTrust"), in: c,
                    debugDescription: "cache defaultTrust must be trusted or untrusted, got '\(raw)'")
            }
            defaultTrust = trust
        } else {
            defaultTrust = nil
        }
        proxyUntrusted = try c.decodeIfPresent(Bool.self, forKey: key("proxyUntrusted")) ?? false
        if let raw = try c.decodeIfPresent(String.self, forKey: key("dockerSocket")) {
            guard let socket = DockerSocket(rawValue: raw) else {
                throw DecodingError.dataCorruptedError(
                    forKey: key("dockerSocket"), in: c,
                    debugDescription: "cache dockerSocket must be trusted or any, got '\(raw)'")
            }
            dockerSocket = socket
        } else {
            dockerSocket = nil
        }
        if let raw = try c.decodeIfPresent(String.self, forKey: key("defaultLimits")) {
            guard let limits = DefaultLimits(rawValue: raw) else {
                throw DecodingError.dataCorruptedError(
                    forKey: key("defaultLimits"), in: c,
                    debugDescription: "cache defaultLimits must be job or none, got '\(raw)'")
            }
            defaultLimits = limits
        } else {
            defaultLimits = nil
        }
        if let raw = try c.decodeIfPresent(String.self, forKey: key("privilegedContainers")) {
            guard let privileged = PrivilegedContainers(rawValue: raw) else {
                throw DecodingError.dataCorruptedError(
                    forKey: key("privilegedContainers"), in: c,
                    debugDescription: "cache privilegedContainers must be off, host or trusted, got '\(raw)'")
            }
            privilegedContainers = privileged
        } else {
            privilegedContainers = nil
        }
        (imageNames, imageNamesAsRead) = try Self.decodeImageNames(c)
        buildkit = try c.decodeIfPresent(BuildKit.self, forKey: key("buildkit")) ?? defaults.buildkit
        sealedGo = try c.decodeIfPresent(SealedGo.self, forKey: key("sealedGo"))
        goViewTrimStamp = try c.decodeIfPresent(Bool.self, forKey: key("goViewTrimStamp"))
        pruneAnonymousVolumesAfterSeconds = try c.decodeIfPresent(
            Int.self, forKey: key("pruneAnonymousVolumesAfterSeconds")
        ).flatMap { $0 > 0 ? $0 : nil }
        ephemeralServiceTmpfsBytes = try c.decodeIfPresent(
            UInt64.self, forKey: key("ephemeralServiceTmpfsBytes")
        ).flatMap { $0 > 0 ? $0 : nil }
        eviction = try c.decodeIfPresent(Eviction.self, forKey: key("eviction")).flatMap { $0.isEmpty ? nil : $0 }
        extra = try HVFJSONKey.unknown(in: c, known: Self.knownKeys)
    }

    /// As machine.json keeps it: `tools` exactly as configured.
    public func encode(to encoder: any Encoder) throws {
        try encode(to: encoder, tools: tools)
    }

    private func encode(to encoder: any Encoder, tools: [String]) throws {
        var c = encoder.container(keyedBy: HVFJSONKey.self)
        try c.encode(version, forKey: HVFJSONKey("version"))
        try c.encode(mode.rawValue, forKey: HVFJSONKey("mode"))
        try c.encode(defaultScope, forKey: HVFJSONKey("defaultScope"))
        try c.encode(allowedScopes, forKey: HVFJSONKey("allowedScopes"))
        try c.encode(tools, forKey: HVFJSONKey("tools"))
        try c.encode(goTrimpath, forKey: HVFJSONKey("goTrimpath"))
        try c.encode(pnpmLegacyEnv, forKey: HVFJSONKey("pnpmLegacyEnv"))
        if sharedL0 { try c.encode(sharedL0, forKey: HVFJSONKey("sharedL0")) }
        if let goProxy, !goProxy.isEmpty { try c.encode(goProxy, forKey: HVFJSONKey("goProxy")) }
        if let npmRegistry, !npmRegistry.isEmpty { try c.encode(npmRegistry, forKey: HVFJSONKey("npmRegistry")) }
        if let maxBytes, maxBytes > 0 { try c.encode(maxBytes, forKey: HVFJSONKey("maxBytes")) }
        if let maxAgeDays, maxAgeDays > 0 { try c.encode(maxAgeDays, forKey: HVFJSONKey("maxAgeDays")) }
        if let minFreeBytes, minFreeBytes > 0 { try c.encode(minFreeBytes, forKey: HVFJSONKey("minFreeBytes")) }
        if let defaultTrust { try c.encode(defaultTrust.rawValue, forKey: HVFJSONKey("defaultTrust")) }
        if proxyUntrusted { try c.encode(proxyUntrusted, forKey: HVFJSONKey("proxyUntrusted")) }
        if let dockerSocket { try c.encode(dockerSocket.rawValue, forKey: HVFJSONKey("dockerSocket")) }
        if let defaultLimits { try c.encode(defaultLimits.rawValue, forKey: HVFJSONKey("defaultLimits")) }
        if let privilegedContainers {
            try c.encode(privilegedContainers.rawValue, forKey: HVFJSONKey("privilegedContainers"))
        }
        if let imageNames { try c.encode(imageNames.rawValue, forKey: HVFJSONKey("imageNames")) }
        try c.encode(buildkit, forKey: HVFJSONKey("buildkit"))
        try c.encodeIfPresent(sealedGo, forKey: HVFJSONKey("sealedGo"))
        try c.encodeIfPresent(goViewTrimStamp, forKey: HVFJSONKey("goViewTrimStamp"))
        if let pruneAnonymousVolumesAfterSeconds, pruneAnonymousVolumesAfterSeconds > 0 {
            try c.encode(pruneAnonymousVolumesAfterSeconds, forKey: HVFJSONKey("pruneAnonymousVolumesAfterSeconds"))
        }
        if let ephemeralServiceTmpfsBytes, ephemeralServiceTmpfsBytes > 0 {
            try c.encode(ephemeralServiceTmpfsBytes, forKey: HVFJSONKey("ephemeralServiceTmpfsBytes"))
        }
        if let eviction, !eviction.isEmpty { try c.encode(eviction, forKey: HVFJSONKey("eviction")) }
        for (name, value) in extra where !Self.knownKeys.contains(name) {
            try c.encode(value, forKey: HVFJSONKey(name))
        }
    }

    // MARK: Validation

    /// `^[a-z0-9][a-z0-9_-]{0,62}$`, the guest engine's scope grammar.
    public static func isValidScope(_ scope: String) -> Bool {
        let bytes = Array(scope.utf8)
        guard (1...63).contains(bytes.count), isLowerAlphanumeric(bytes[0]) else { return false }
        return bytes.dropFirst().allSatisfy {
            isLowerAlphanumeric($0) || $0 == UInt8(ascii: "_") || $0 == UInt8(ascii: "-")
        }
    }

    private static func isLowerAlphanumeric(_ byte: UInt8) -> Bool {
        (UInt8(ascii: "a")...UInt8(ascii: "z")).contains(byte) || (UInt8(ascii: "0")...UInt8(ascii: "9")).contains(byte)
    }

    /// `*`, a scope name, or a scope-name prefix followed by `*`.
    public static func isValidScopePattern(_ pattern: String) -> Bool {
        if pattern == "*" { return true }
        guard pattern.hasSuffix("*") else { return isValidScope(pattern) }
        return isValidScope(String(pattern.dropLast()))
    }

    /// Whether `allowedScopes` admits `scope`.
    public func allows(scope: String) -> Bool {
        allowedScopes.contains { pattern in
            if pattern == "*" || pattern == scope { return true }
            return pattern.hasSuffix("*") && scope.hasPrefix(String(pattern.dropLast()))
        }
    }

    /// The entries of a `GOPROXY` list, trimmed, empty ones dropped (Go skips
    /// them). Go separates entries with `,` (fall through on 404/410) and
    /// `|` (fall through on any error), so both split: splitting on `,`
    /// alone let `http://x|file:///p` pass as one http URL.
    public static func goProxyElements(_ raw: String) -> [String] {
        raw.split(whereSeparator: { $0 == "," || $0 == "|" })
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty }
    }

    /// `raw` as an http or https URL with a host and, when it names one, a
    /// port in 1...65535; nil otherwise. Strict: a string Foundation would
    /// have to repair (whitespace, a stray `%`, a list separator) is
    /// refused rather than reinterpreted.
    public static func proxyURL(_ raw: String) -> URLComponents? {
        guard !raw.isEmpty, !raw.contains(where: { $0.isWhitespace || $0 == "," || $0 == "|" }),
            let url = URLComponents(string: raw), url.string == raw,
            let scheme = url.scheme?.lowercased(), scheme == "http" || scheme == "https",
            let host = url.host, !host.isEmpty
        else { return nil }
        if let port = url.port, !(1...Int(UInt16.max)).contains(port) { return nil }
        return url
    }

    /// Expands groups, drops repeats and orders by the guest's table; throws
    /// for a name the guest does not know.
    public static func normalizedTools(_ names: [String]) throws -> [String] {
        var kinds = Set<String>()
        for raw in names {
            let name = raw.trimmingCharacters(in: .whitespaces).lowercased()
            if let group = toolGroups[name] {
                kinds.formUnion(group)
            } else if toolKinds.contains(name) {
                kinds.insert(name)
            } else {
                throw MicropodError.message(
                    "invalidArgument: hvf cache policy: unknown tool '\(raw)' (known: \(toolNames.joined(separator: ", ")))"
                )
            }
        }
        return toolKinds.filter(kinds.contains)
    }

    public func validate() throws {
        func invalid(_ detail: String) -> MicropodError { .message("invalidArgument: hvf cache policy: \(detail)") }
        guard version == Self.currentVersion else {
            throw MicropodError.message(
                "failedPrecondition: hvf cache policy version \(version) is not supported (want \(Self.currentVersion))"
            )
        }
        if !defaultScope.isEmpty, !Self.isValidScope(defaultScope) {
            throw invalid("default scope '\(defaultScope)' must match ^[a-z0-9][a-z0-9_-]{0,62}$ (or be empty)")
        }
        for pattern in allowedScopes where !Self.isValidScopePattern(pattern) {
            throw invalid("allowed scope '\(pattern)' must be '*', a scope name, or a scope-name prefix ending in '*'")
        }
        // A default scope the allow-list refuses would fail every create.
        if !defaultScope.isEmpty, !allows(scope: defaultScope) {
            throw invalid(
                "default scope '\(defaultScope)' is not in the allowed scopes [\(allowedScopes.joined(separator: ", "))]"
            )
        }
        _ = try Self.normalizedTools(tools)
        if let goProxy, !goProxy.isEmpty {
            let parts = Self.goProxyElements(goProxy)
            guard !parts.isEmpty, parts.allSatisfy({ $0 == "direct" || $0 == "off" || Self.proxyURL($0) != nil })
            else {
                throw invalid(
                    "goProxy '\(goProxy)' entries (separated by ',' or '|') must be http:// or https:// URLs "
                        + "with a host, direct, or off")
            }
        }
        if let npmRegistry, !npmRegistry.isEmpty {
            guard Self.proxyURL(npmRegistry) != nil else {
                throw invalid("npmRegistry '\(npmRegistry)' must be one http:// or https:// URL with a host")
            }
        }
        if let maxAgeDays, maxAgeDays < 0 {
            throw invalid("maxAgeDays must be non-negative")
        }
        if let seconds = pruneAnonymousVolumesAfterSeconds, !Self.pruneAnonymousVolumesRange.contains(seconds) {
            throw invalid(
                "pruneAnonymousVolumesAfterSeconds \(seconds) is outside \(Self.pruneAnonymousVolumesRange.lowerBound)..."
                    + "\(Self.pruneAnonymousVolumesRange.upperBound) (5 minutes to 365 days)")
        }
        if let bytes = ephemeralServiceTmpfsBytes, !Self.ephemeralServiceTmpfsRange.contains(bytes) {
            throw invalid(
                "ephemeralServiceTmpfsBytes \(bytes) is outside \(Self.ephemeralServiceTmpfsRange.lowerBound)..."
                    + "\(Self.ephemeralServiceTmpfsRange.upperBound) (256 MiB to 32 GiB)")
        }
        try sealedGo?.validate()
        try eviction?.validate(maxBytes: maxBytes, minFreeBytes: minFreeBytes)
    }

    // MARK: Rendering

    /// The guest engine's copy: this policy with `tools` as kinds in table
    /// order, sorted keys, one trailing newline.
    public func render() throws -> Data {
        try validate()
        let rendered = RenderedPolicy(policy: self, tools: try Self.normalizedTools(tools))
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        return try encoder.encode(rendered) + Data("\n".utf8)
    }

    private struct RenderedPolicy: Encodable {
        let policy: HVFMachineCachePolicy
        let tools: [String]
        func encode(to encoder: any Encoder) throws { try policy.encode(to: encoder, tools: tools) }
    }

    /// `caches: …` in `machine status`, the supervisor's log line at every
    /// start and `cache status`. A machine that hands any container a Docker
    /// socket says so here, whatever the cache mode.
    public var summary: String {
        let socket =
            (effectiveDockerSocket == .any ? "; \(Self.dockerSocketAnySummary)" : "")
            + (effectiveImageNames == .family ? "; \(Self.imageNamesFamilySummary)" : "")
            + (effectiveDefaultLimits == .none ? "; \(Self.defaultLimitsNoneSummary)" : "")
            + (Self.privilegedContainersSummary(effectivePrivilegedContainers).map { "; \($0)" } ?? "")
            + (pruneAnonymousVolumesAfterSeconds.map { "; \(Self.pruneAnonymousVolumesSummary($0))" } ?? "")
            + (ephemeralServiceTmpfsBytes.map { "; \(Self.ephemeralServiceTmpfsSummary($0))" } ?? "")
        switch mode {
        case .off: return "off\(socket)"
        case .auto:
            let scope =
                defaultScope.isEmpty ? "no default scope (only containers naming a scope)" : "scope \(defaultScope)"
            let kinds = (try? Self.normalizedTools(tools)) ?? tools
            let which = kinds == Self.toolKinds ? "" : ", tools \(kinds.joined(separator: ","))"
            let trust = effectiveDefaultTrust == .untrusted ? ", untrusted by default" : ""
            let sealed = sealedGo.map { $0.mode == .off ? "" : ", sealed Go store \($0.mode.rawValue)" } ?? ""
            return "auto, \(scope)\(which)\(trust)\(sealed)\(socket)"
        }
    }

    /// What `defaultLimits: none` relaxes, in one line.
    public static let defaultLimitsNoneSummary =
        "no default container limits (a container naming no limit gets no CPU quota and the machine's memory, "
        + "not 1 CPU and 1 GiB)"

    /// What `dockerSocket: any` relaxes, in one line.
    public static let dockerSocketAnySummary =
        "docker socket for any container (shared engine: untrusted jobs get a family-scoped Docker socket and "
        + "share this machine's kernel, images and build cache; they still only read the dependency caches)"

    /// What changing `before` to `after` exposes (`warnings`) and what it
    /// leaves as it was (`notes`), in plain words; empty when it changed
    /// neither. The CLI prints them, and the API returns the warnings.
    public static func changeNotices(from before: HVFMachineCachePolicy, to after: HVFMachineCachePolicy) -> (
        warnings: [String], notes: [String]
    ) {
        switch (before.effectiveImageNames, after.effectiveImageNames) {
        case (.family, .shared):
            return (
                [imageNamesSharedExposure],
                [
                    "the names job families wrote under family stay until each family goes, and nothing resolves "
                        + "them meanwhile"
                ]
            )
        case (.shared, .family):
            return (
                [],
                [
                    "image names family applies to what jobs write from now on: the machine's own tags stay as they "
                        + "are, and any job could write them until now; pull them again from the machine's own "
                        + "socket to have each name what its registry publishes (docs/shared-engine-rig.md)"
                ]
            )
        default:
            return ([], [])
        }
    }

    /// What `imageNames: family` keeps apart, in one line.
    public static let imageNamesFamilySummary =
        "image names per job family (a job's tag, build, load and pull write names of its own, never the "
        + "machine's)"

    /// What `imageNames: shared` exposes, said when a change turns it on.
    public static let imageNamesSharedExposure =
        "image names shared: a job's docker tag, build, load or pull on its Docker socket writes the machine's "
        + "own names, so an image this Mac's owner or another job later runs by tag can be one a job put there"

    /// What `privilegedContainers: host` relaxes, in one line.
    public static let privilegedContainersHostSummary =
        "privileged containers on the machine's own Docker socket only (kind, docker-in-docker; each is root on "
        + "the machine's kernel, which every job shares)"

    /// What `privilegedContainers: trusted` relaxes, in one line.
    public static let privilegedContainersTrustedSummary =
        "privileged containers on the machine's own Docker socket and for trusted jobs (kind, docker-in-docker; "
        + "each is root on the machine's kernel, which every job shares; an untrusted job never gets one)"

    /// What `pruneAnonymousVolumesAfterSeconds` removes, in one line; off
    /// says nothing.
    public static func pruneAnonymousVolumesSummary(_ seconds: Int) -> String {
        "anonymous volumes no container has referenced for \(HVFAnonymousVolumes.duration(seconds)) are removed "
            + "(Docker keeps them until docker volume prune; named volumes are never removed)"
    }

    /// What `ephemeralServiceTmpfsBytes` accelerates, in one line.
    public static func ephemeralServiceTmpfsSummary(_ bytes: UInt64) -> String {
        "ephemeral database/broker service volumes backed by tmpfs pool up to \(Self.formatByteCap(bytes)) "
            + "(clamped to 50% of VM RAM; falls back to ext4 under memory pressure)"
    }

    public static func formatByteCap(_ bytes: UInt64) -> String {
        if bytes >= (1 << 30), bytes % (1 << 30) == 0 {
            return "\(bytes >> 30) GiB"
        }
        if bytes >= (1 << 20), bytes % (1 << 20) == 0 {
            return "\(bytes >> 20) MiB"
        }
        return String(format: "%.1f GiB", Double(bytes) / 1_073_741_824)
    }

    /// The summary's words for `setting`; nil for `off`, which says nothing.
    public static func privilegedContainersSummary(_ setting: PrivilegedContainers) -> String? {
        switch setting {
        case .off: return nil
        case .host: return privilegedContainersHostSummary
        case .trusted: return privilegedContainersTrustedSummary
        }
    }
}

// MARK: - The rendered file

extension HVFMachineCachePolicy {
    /// Renders the policy machine.json holds now into
    /// `layout.cachePolicyFile` (temporary file + rename, so the guest
    /// reads the old or the new file and never a torn one), creating the
    /// share directory (0700) first. `fallback` stands in when machine.json
    /// cannot be read: a supervisor passes the configuration it booted with.
    @discardableResult
    public static func writeGuestFile(layout: HVFMachineLayout, fallback: HVFMachineConfig? = nil) throws
        -> HVFMachineCachePolicy
    {
        let config: HVFMachineConfig
        if let fallback {
            config = (try? HVFMachineConfig.load(from: layout.config)) ?? fallback
        } else {
            config = try HVFMachineConfig.load(from: layout.config)
        }
        let policy = config.effectiveCachePolicy
        try write(policy, layout: layout)
        return policy
    }

    /// The image names the running machine's guest applies, read from the
    /// policy file it reads (`layout.cachePolicyFile`) as the guest reads
    /// it: a missing or unreadable file fails closed there, so it is
    /// `family`. nil while no supervisor holds the machine, which applies
    /// nothing; its next launch renders machine.json again.
    public static func appliedImageNames(layout: HVFMachineLayout) -> ImageNames? {
        guard HVFFileLock.isHeld(layout.supervisorLock) else { return nil }
        guard let data = try? Data(contentsOf: layout.cachePolicyFile),
            let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
        else { return .family }
        switch object["imageNames"] {
        case nil, is NSNull: return .shared
        case let raw as String: return raw.isEmpty || raw == ImageNames.shared.rawValue ? .shared : .family
        default: return .family
        }
    }

    public static func write(_ policy: HVFMachineCachePolicy, layout: HVFMachineLayout) throws {
        let directory = layout.guestConfigDirectory
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        guard chmod(directory.path, 0o700) == 0 else { throw HVFFiles.posixError("chmod \(directory.path)") }
        try HVFFiles.writeAtomically(try policy.render(), to: layout.cachePolicyFile)
    }
}

// MARK: - Dynamic JSON keys

/// A coding key for objects whose keys are not all known up front.
struct HVFJSONKey: CodingKey, Hashable {
    let stringValue: String
    var intValue: Int? { nil }

    init(_ name: String) { stringValue = name }
    init?(stringValue: String) { self.stringValue = stringValue }
    init?(intValue: Int) { nil }

    /// Every key of `container` outside `known`, as loose JSON.
    static func unknown(in container: KeyedDecodingContainer<HVFJSONKey>, known: Set<String>) throws
        -> [String: JSONValue]
    {
        var extra: [String: JSONValue] = [:]
        for key in container.allKeys where !known.contains(key.stringValue) {
            extra[key.stringValue] = try container.decode(JSONValue.self, forKey: key)
        }
        return extra
    }
}

// MARK: - Rigs

extension HVFMachineCachePolicy {
    /// What `rigDefaultTrustHint` returns.
    public static let rigDefaultTrustHint =
        "this host runs CI (Cuttlefish), which names the cache tier of every container it creates; containers "
        + "without io.micropod.cache.trust stay trusted here, so your own docker run warms the caches. "
        + "`micropod cache policy --default-trust untrusted` makes them read-only readers instead"

    /// A hint for `machine install` on a host Cuttlefish runs CI on
    /// (`RuntimeRigClient.hasConfiguredRig`) whose standard machine
    /// (`~/.micropod/hvf`) has no `defaultTrust` of its own; nil otherwise.
    /// It never changes machine.json: such a Mac is often also its owner's
    /// development machine, where untrusted-by-default would stop every
    /// unlabeled `docker run`, compose service and Testcontainers container
    /// from warming the caches, and Cuttlefish labels each attempt's tier
    /// itself (trusted, or untrusted and read-only), so the default does not
    /// decide anything for its containers. Choosing untrusted by default is
    /// the owner's call.
    public static func rigDefaultTrustHint(
        layout: HVFMachineLayout, home: URL = FileManager.default.homeDirectoryForCurrentUser,
        isRig: (URL) -> Bool = { RuntimeRigClient.hasConfiguredRig(ownerHome: $0) }
    ) -> String? {
        guard layout.isStandardRoot(home: home), FileManager.default.fileExists(atPath: layout.config.path),
            let config = try? HVFMachineConfig.load(from: layout.config),
            config.effectiveCachePolicy.defaultTrust == nil, isRig(home)
        else { return nil }
        return rigDefaultTrustHint
    }
}
