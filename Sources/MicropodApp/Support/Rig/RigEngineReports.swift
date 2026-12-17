import Foundation
import MicropodCore
import MicropodRuntime

// The hvf machine's engine routes as the menu bar reads them. Every type
// decodes what the route sends today and tolerates a field it lacks, so an
// older or newer engine shows less rather than nothing.

/// One container as the machine's engine lists it (`GET /containers/json?all=1`).
/// Read from the engine, not the router's merged listing, which leaves out
/// an engine whose listing fails: here a failed listing is a failure.
struct RigContainer: Decodable, Equatable, Sendable, Identifiable {
    var id: String
    var names: [String]
    var image: String
    var state: String
    var status: String
    var created: Int64
    var labels: [String: String]

    private enum CodingKeys: String, CodingKey {
        case id = "Id"
        case names = "Names"
        case image = "Image"
        case state = "State"
        case status = "Status"
        case created = "Created"
        case labels = "Labels"
    }

    init(
        id: String, name: String, image: String = "", state: String = "running", status: String = "",
        created: Int64 = 0, labels: [String: String] = [:]
    ) {
        self.id = id
        names = ["/" + name]
        self.image = image
        self.state = state
        self.status = status
        self.created = created
        self.labels = labels
    }

    init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id)
        names = (try? c.decodeIfPresent([String].self, forKey: .names)) ?? []
        image = (try? c.decodeIfPresent(String.self, forKey: .image)) ?? ""
        state = (try? c.decodeIfPresent(String.self, forKey: .state)) ?? ""
        status = (try? c.decodeIfPresent(String.self, forKey: .status)) ?? ""
        created = (try? c.decodeIfPresent(Int64.self, forKey: .created)) ?? 0
        labels = (try? c.decodeIfPresent([String: String].self, forKey: .labels)) ?? [:]
    }

    var name: String {
        guard let first = names.first, !first.isEmpty else { return String(id.prefix(12)) }
        return first.hasPrefix("/") ? String(first.dropFirst()) : first
    }

    var isRunning: Bool { state == "running" }

    /// `io.micropod.cache.trust` as the creator set it; nil leaves the
    /// policy's default tier.
    var trustLabel: String? { labels["io.micropod.cache.trust"].flatMap { $0.isEmpty ? nil : $0 } }
    var cacheScope: String? { labels["io.micropod.cache.scope"].flatMap { $0.isEmpty ? nil : $0 } }
    /// `cuttle.kind`: attempt, runner, build, cache…
    var kind: String? { labels["cuttle.kind"].flatMap { $0.isEmpty ? nil : $0 } }
    var familyLabel: String? { labels["io.micropod.family"].flatMap { $0.isEmpty ? nil : $0 } }
    var composeProject: String? { labels["com.docker.compose.project"].flatMap { $0.isEmpty ? nil : $0 } }

    /// The runner pool or state directory that owns it (`cuttle.owner` is
    /// `host:/path/to/pool`): its last path component, never the path.
    var owner: String? {
        guard let raw = labels["cuttle.owner"], !raw.isEmpty else { return nil }
        let path = raw.split(separator: ":", maxSplits: 1).last.map(String.init) ?? raw
        let last = path.split(separator: "/").last.map(String.init)
        return last.flatMap { $0.isEmpty ? nil : $0 }
    }

    /// `registry/repo/name:tag@sha256:…` as `repo/name:tag`.
    var shortImage: String { RigFormat.shortImage(image) }

    /// `Exited (137) 3 minutes ago` → 137.
    var exitCode: Int? {
        guard state == "exited", let open = status.firstIndex(of: "("), let close = status.firstIndex(of: ")"),
            open < close
        else { return nil }
        return Int(status[status.index(after: open)..<close])
    }
}

/// The page a workload belongs to, as whatever created it labelled it: a
/// CI job, a pull request, a deploy. Any creator may set these labels; the
/// rig shows the name and links to the page, nothing more.
///
///   io.micropod.source.url    the page, https only (anything else, or a
///                             URL with credentials in it, is ignored)
///   io.micropod.source.title  its name ("shorted · test (ubuntu) #1234");
///                             without it the link reads as host and path
struct RigSourceLink: Equatable, Sendable {
    static let urlLabel = "io.micropod.source.url"
    static let titleLabel = "io.micropod.source.title"
    static let maxURL = 2048
    static let maxTitle = 120

    var url: URL
    var title: String?

    init?(labels: [String: String]) {
        guard let raw = labels[Self.urlLabel]?.trimmingCharacters(in: .whitespacesAndNewlines),
            !raw.isEmpty, raw.count <= Self.maxURL,
            let parts = URLComponents(string: raw), parts.scheme?.lowercased() == "https",
            let host = parts.host, !host.isEmpty, parts.user == nil, parts.password == nil,
            let url = parts.url
        else { return nil }
        self.url = url
        let title = (labels[Self.titleLabel] ?? "").components(separatedBy: .controlCharacters).joined(separator: " ")
            .trimmingCharacters(in: .whitespaces)
        self.title = title.isEmpty ? nil : String(title.prefix(Self.maxTitle))
    }

    /// The name, else the page's host and path.
    var label: String { title ?? ((url.host ?? "") + (url.path == "/" ? "" : url.path)) }
}

/// `GET /version`: the engine's commit and API range.
struct RigEngineVersion: Decodable, Equatable, Sendable {
    var gitCommit: String?
    var apiVersion: String?
    var minAPIVersion: String?
    var capabilities: [String]?

    private enum CodingKeys: String, CodingKey {
        case gitCommit = "GitCommit"
        case apiVersion = "ApiVersion"
        case minAPIVersion = "MinAPIVersion"
        case capabilities = "MicropodCapabilities"
    }

    init(gitCommit: String? = nil, apiVersion: String? = nil, minAPIVersion: String? = nil) {
        self.gitCommit = gitCommit
        self.apiVersion = apiVersion
        self.minAPIVersion = minAPIVersion
    }

    var shortCommit: String? { gitCommit.flatMap { $0.isEmpty ? nil : String($0.prefix(12)) } }
}

/// `GET /micropod/metrics`: the engine's counters since it started. A watch
/// route: reading it never moves the counters it reports.
struct RigEngineMetrics: Decodable, Equatable, Sendable {
    struct Histogram: Decodable, Equatable, Sendable {
        var count: Int?
        /// Cumulative counts by upper bound in milliseconds ("+Inf" too).
        var leMs: [String: Int]?
        var maxMs: Int?
        var totalMs: Int?
    }

    struct Issue: Decodable, Equatable, Sendable {
        var tsUnixNs: Int64?
        var kind: String?
        var source: String?
        var method: String?
        var route: String?
        var status: Int?
        var durationMs: Double?
        var message: String?

        var at: Date? { tsUnixNs.map { Date(timeIntervalSince1970: Double($0) / 1e9) } }
    }

    struct API: Decodable, Equatable, Sendable {
        var requestsTotal: Int?
        var errors4xx: Int?
        var notFound404Probes: Int?
        var errors5xx: Int?
        var notImplemented501: Int?
        var slowRequestsTotal: Int?

        init(
            requestsTotal: Int? = nil, errors4xx: Int? = nil, notFound404Probes: Int? = nil,
            errors5xx: Int? = nil, notImplemented501: Int? = nil, slowRequestsTotal: Int? = nil
        ) {
            self.requestsTotal = requestsTotal
            self.errors4xx = errors4xx
            self.notFound404Probes = notFound404Probes
            self.errors5xx = errors5xx
            self.notImplemented501 = notImplemented501
            self.slowRequestsTotal = slowRequestsTotal
        }

        /// The snake-case conversion turns "errors_5xx" into "errors5Xx",
        /// so keys are matched case-insensitively.
        init(from decoder: any Decoder) throws {
            struct Key: CodingKey {
                var stringValue: String
                var intValue: Int? { nil }
                init(stringValue: String) { self.stringValue = stringValue }
                init?(intValue: Int) { nil }
            }
            let c = try decoder.container(keyedBy: Key.self)
            func value(_ name: String) -> Int? {
                c.allKeys.first { $0.stringValue.lowercased() == name }.flatMap { try? c.decode(Int.self, forKey: $0) }
            }
            requestsTotal = value("requeststotal")
            errors4xx = value("errors4xx")
            notFound404Probes = value("notfound404probes")
            errors5xx = value("errors5xx")
            notImplemented501 = value("notimplemented501")
            slowRequestsTotal = value("slowrequeststotal")
        }
    }

    struct ServiceTmpfs: Decodable, Equatable, Sendable {
        var enabled: Bool?
        var configuredBytes: UInt64?
        var poolBytes: UInt64?
        var usedBytes: UInt64?
        var freeBytes: UInt64?
        var active: Int?
        var created: Int?
        var removed: Int?
        var fallbacks: Int?
    }

    struct VolumeReuse: Decodable, Equatable, Sendable {
        var unreferencedNamed: Int?
        var staleNamed72h: Int?
        var staleCachedBytes72h: Int64?
        var reusableCacheCount: Int?
        var reusableCacheCachedBytes: Int64?

        init(
            unreferencedNamed: Int? = nil, staleNamed72h: Int? = nil, staleCachedBytes72h: Int64? = nil,
            reusableCacheCount: Int? = nil, reusableCacheCachedBytes: Int64? = nil
        ) {
            self.unreferencedNamed = unreferencedNamed
            self.staleNamed72h = staleNamed72h
            self.staleCachedBytes72h = staleCachedBytes72h
            self.reusableCacheCount = reusableCacheCount
            self.reusableCacheCachedBytes = reusableCacheCachedBytes
        }

        init(from decoder: any Decoder) throws {
            struct Key: CodingKey {
                var stringValue: String
                var intValue: Int? { nil }
                init(stringValue: String) { self.stringValue = stringValue }
                init?(intValue: Int) { nil }
            }
            let c = try decoder.container(keyedBy: Key.self)
            func intVal(_ name: String) -> Int? {
                c.allKeys.first { $0.stringValue.lowercased() == name }.flatMap { try? c.decode(Int.self, forKey: $0) }
            }
            func int64Val(_ name: String) -> Int64? {
                c.allKeys.first { $0.stringValue.lowercased() == name }.flatMap {
                    try? c.decode(Int64.self, forKey: $0)
                }
            }
            unreferencedNamed = intVal("unreferencednamed")
            staleNamed72h = intVal("stalenamed72h")
            staleCachedBytes72h = int64Val("stalecachedbytes72h")
            reusableCacheCount = intVal("reusablecachecount")
            reusableCacheCachedBytes = int64Val("reusablecachecachedbytes")
        }
    }

    var startMsHistogram: Histogram?
    var teardownMsHistogram: Histogram?
    var runtimeFailures: Int?
    var containersCreated: Int?
    var runsFinished: Int?
    var recentIssues: [Issue]?
    /// `kind/status/reason` → count (`modules/failed/proxy`, `std/published/`).
    var cacheSealedSeedTotal: [String: Int]?
    var cacheSealedSeedRunning: Int?
    var cacheSealedQueueDepth: Int?
    var cacheEvictions: Int?
    var cacheEvictedUnits: Int?
    var cacheEvictedBytes: Int64?
    var cacheLastSweepUnix: Int64?
    var cachePruneSkippedDirty: Int?
    /// Jobs' views over the sealed Go store since the engine started, by
    /// what they stacked ("sealed", "sealed+scope").
    var cacheSealedViewsTotal: [String: Int]?
    /// What happened to a view's writes at exit (`queued`, `not-pinned`…).
    var cacheSealedHarvestTotal: [String: Int]?
    var cacheSealedViewUpperBytesTotal: Int64?
    var cacheSealedUnpinnedGoVersions: [String: Int]?
    var cacheSealedUnpinnedMatchedGoVersions: [String: Int]?
    var imageSyncs: Int?
    var imageSyncsSkipped: Int?
    var imagePullsLocalDigestHits: Int?
    var depproxyGoHits: Int?
    var depproxyGoMisses: Int?
    var depproxyNpmHits: Int?
    var depproxyNpmMisses: Int?
    var depproxyBytesSaved: Int64?
    var serviceTmpfsVolumes: ServiceTmpfs?
    var volumeReuse: VolumeReuse?
    var api: API?

    static func decode(_ data: Data) throws -> RigEngineMetrics {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(RigEngineMetrics.self, from: data)
    }
}

/// `GET /micropod/caches`: the shared dependency caches, their budget and
/// the sealed Go build store. A watch route.
struct RigCacheReport: Decodable, Equatable, Sendable {
    struct Unit: Decodable, Equatable, Sendable {
        var scope: String
        var kind: String
        var unit: String
        var layer: String?
        var bytes: UInt64
        var logicalBytes: UInt64?
        var files: UInt64?
        var lastUsedUnix: Int64?
        var inUse: Bool?
        var dirty: Bool?
        /// Containers reading it now, from engines that count them.
        var readers: Int?
    }

    struct Totals: Decodable, Equatable, Sendable {
        var totalBytes: UInt64?
        var logicalBytes: UInt64?
        var totalFiles: UInt64?
        var scopeCount: Int?
        var unitCount: Int?
        var inUseCount: Int?
        var dirtyCount: Int?
        var l0Bytes: UInt64?
        var l1Bytes: UInt64?
    }

    struct Budget: Decodable, Equatable, Sendable {
        var maxBytes: UInt64?
        var minFreeBytes: UInt64?
        var maxAgeDays: Int?
        var utilizationPct: Double?
    }

    struct Evictions: Decodable, Equatable, Sendable {
        var evictions: Int?
        var evictedUnits: Int?
        var evictedFiles: Int?
        var evictedBytes: UInt64?
        var lastSweepUnix: Int64?
        var lastSweepReason: String?
    }

    struct Disk: Decodable, Equatable, Sendable {
        var state: String?
        var mounted: Bool?
        var sizeBytes: UInt64?
        var freeBytes: UInt64?
    }

    struct Policy: Decodable, Equatable, Sendable {
        struct SealedGo: Decodable, Equatable, Sendable {
            var mode: String?
            var toolchains: [String]?
        }
        var mode: String?
        var defaultTrust: String?
        var sharedL0: Bool?
        var goTrimpath: Bool?
        var proxyUntrusted: Bool?
        var ephemeralServiceTmpfsBytes: UInt64?
        var maxBytes: UInt64?
        var maxAgeDays: Int?
        var sealedGo: SealedGo?
    }

    struct Sealed: Decodable, Equatable, Sendable {
        struct Series: Decodable, Equatable, Sendable {
            var current: String?
            var published: Int64?
            var files: UInt64?
            var bytes: UInt64?
            var generations: [String]?
            var held: [String]?
        }

        struct Batch: Decodable, Equatable, Sendable {
            var id: String
            var kind: String?
            var config: String?
            var series: String?
            var scope: String?
            var status: String?
            var gen: String?
            var files: UInt64?
            var bytes: UInt64?
            var cpuSeconds: Double?
            var published: Int64?
            var lastUsed: Int64?
            var reason: String?
            var failedUntil: Int64?
            var failures: Int?
        }

        struct Key: Decodable, Equatable, Sendable {
            var key: String
            var ref: String?
            var imageID: String?
            var pinned: Bool?
            var goVersion: String?
            var series: [String: Series]?
            var batches: [Batch]?
        }

        var mode: String?
        var modulesWhyNot: String?
        var keys: [Key]?
        var queueDepth: Int?
        var queue: [String]?
        var running: String?
        var maxBytes: UInt64?
        var usedBytes: UInt64?
        var heldBytes: UInt64?
    }

    /// The attach counters since the engine started, as the cache route
    /// carries them (decoded without key conversion: the keys are scopes).
    struct Counters: Decodable, Equatable, Sendable {
        /// Tool kind → attaches.
        var attach: [String: Int]?
        /// Skip reason → count.
        var skip: [String: Int]?
        /// Scope → skip reason → count. No tool kind: the engine counts
        /// a scope's skips together.
        var skipByScope: [String: [String: Int]]?
        var pruneSkippedDirty: Int?

        private enum CodingKeys: String, CodingKey {
            case attach = "cache_attach"
            case skip = "cache_skip"
            case skipByScope = "cache_skip_by_scope"
            case pruneSkippedDirty = "cache_prune_skipped_dirty"
        }

        init(
            attach: [String: Int]? = nil, skip: [String: Int]? = nil, skipByScope: [String: [String: Int]]? = nil,
            pruneSkippedDirty: Int? = nil
        ) {
            self.attach = attach
            self.skip = skip
            self.skipByScope = skipByScope
            self.pruneSkippedDirty = pruneSkippedDirty
        }
    }

    var units: [Unit]?
    var totals: Totals?
    var budget: Budget?
    var evictions: Evictions?
    var cacheDisk: Disk?
    var policy: Policy?
    var policyDigest: String?
    var sealed: Sealed?
    var metrics: Counters?
    /// Why this boot has no shared caches (no cache disk).
    var unavailable: String?

    static func decode(_ data: Data) throws -> RigCacheReport {
        try JSONDecoder().decode(RigCacheReport.self, from: data)
    }
}

/// `GET /system/df`: images, volumes, containers' writable layers and the
/// BuildKit cache. It walks the volumes, so it is read seldom.
struct RigDiskUsage: Decodable, Equatable, Sendable {
    struct Image: Decodable, Equatable, Sendable {
        var id: String?
        var size: Int64?
        var containers: Int64?
        var repoTags: [String]?
        private enum CodingKeys: String, CodingKey {
            case id = "Id"
            case size = "Size"
            case containers = "Containers"
            case repoTags = "RepoTags"
        }
    }

    struct Volume: Decodable, Equatable, Sendable {
        struct Usage: Decodable, Equatable, Sendable {
            var size: Int64?
            var refCount: Int64?
            private enum CodingKeys: String, CodingKey {
                case size = "Size"
                case refCount = "RefCount"
            }
        }
        var name: String?
        var usage: Usage?
        /// `cuttle.*` labels: a Cuttlefish cache volume's project, trust,
        /// scope (dep, tool, build), ecosystem and mount path.
        var labels: [String: String]?
        var createdAt: String?
        private enum CodingKeys: String, CodingKey {
            case name = "Name"
            case usage = "UsageData"
            case labels = "Labels"
            case createdAt = "CreatedAt"
        }
    }

    struct Container: Decodable, Equatable, Sendable {
        struct Mount: Decodable, Equatable, Sendable {
            var name: String?
            var destination: String?
            private enum CodingKeys: String, CodingKey {
                case name = "Name"
                case destination = "Destination"
            }
        }
        var sizeRw: Int64?
        var names: [String]?
        var state: String?
        var labels: [String: String]?
        /// The named volumes it mounts. Only the names are read: the engine
        /// records a cache store's bind source and flag, not the
        /// copy-on-write view an untrusted start gets over it.
        var mounts: [Mount]?
        private enum CodingKeys: String, CodingKey {
            case sizeRw = "SizeRw"
            case names = "Names"
            case state = "State"
            case labels = "Labels"
            case mounts = "Mounts"
        }
    }

    struct BuildRecord: Decodable, Equatable, Sendable {
        var id: String?
        var size: Int64?
        var inUse: Bool?
        var shared: Bool?
        var lastUsedAt: String?
        private enum CodingKeys: String, CodingKey {
            case id = "ID"
            case size = "Size"
            case inUse = "InUse"
            case shared = "Shared"
            case lastUsedAt = "LastUsedAt"
        }
    }

    var layersSize: Int64?
    var images: [Image]?
    var volumes: [Volume]?
    var containers: [Container]?
    var buildCache: [BuildRecord]?

    private enum CodingKeys: String, CodingKey {
        case layersSize = "LayersSize"
        case images = "Images"
        case volumes = "Volumes"
        case containers = "Containers"
        case buildCache = "BuildCache"
    }
}

/// One `GET /containers/{id}/stats?stream=false` sample. The engine sends
/// no previous sample with a one-shot read, so CPU comes from two polls.
struct RigStatsSample: Equatable, Sendable {
    var cpuTotal: UInt64
    var systemTotal: UInt64
    var onlineCPUs: Int
    var memoryUsage: UInt64
    var inactiveFile: UInt64?
    var memoryLimit: UInt64?

    /// Docker's working set: usage less the inactive page cache.
    var workingSetBytes: UInt64 {
        guard let inactiveFile, inactiveFile <= memoryUsage else { return memoryUsage }
        return memoryUsage - inactiveFile
    }

    /// CPUs used between two samples of one container; nil when they do
    /// not span time (the same sample, a reset counter).
    static func cores(previous: RigStatsSample, current: RigStatsSample) -> Double? {
        guard current.cpuTotal >= previous.cpuTotal, current.systemTotal > previous.systemTotal else { return nil }
        let cpu = Double(current.cpuTotal - previous.cpuTotal)
        let system = Double(current.systemTotal - previous.systemTotal)
        return cpu / system * Double(max(current.onlineCPUs, 1))
    }

    static func decode(_ data: Data) throws -> RigStatsSample {
        guard let json = try JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            throw MicropodError.message("internal: the stats sample is not a JSON object")
        }
        func number(_ path: String...) -> UInt64? {
            var value: Any? = json
            for key in path { value = (value as? [String: Any])?[key] }
            return (value as? NSNumber).map { $0.uint64Value }
        }
        guard let cpu = number("cpu_stats", "cpu_usage", "total_usage"),
            let system = number("cpu_stats", "system_cpu_usage"),
            let memory = number("memory_stats", "usage")
        else { throw MicropodError.message("internal: the stats sample has no CPU or memory counters") }
        return RigStatsSample(
            cpuTotal: cpu, systemTotal: system, onlineCPUs: Int(number("cpu_stats", "online_cpus") ?? 1),
            memoryUsage: memory, inactiveFile: number("memory_stats", "stats", "inactive_file"),
            memoryLimit: number("memory_stats", "limit"))
    }
}

/// The machine as its supervisor last published it (`<root>/run/state.json`)
/// and the guest watchdog's last decision (`<root>/logs/incidents.log`):
/// what `micropod machine status` prints that the API's status leaves out
/// (watchdog health, host reach, the payload revision). Local file reads.
struct RigMachineRecord: Equatable, Sendable {
    var state: HVFMachineState?
    var lastIncident: RigWatchdogIncident?
}

/// One line of `incidents.log`.
struct RigWatchdogIncident: Equatable, Sendable {
    var at: Date?
    var event: String
    var mode: String?
    var seconds: Int?
    var rounds: Int?
    var evidence: String?

    /// The last line of `tail` that parses.
    static func last(in tail: Data) -> RigWatchdogIncident? {
        let lines = tail.split(separator: 0x0A).reversed()
        for line in lines {
            guard let object = try? JSONSerialization.jsonObject(with: Data(line)) as? [String: Any],
                let event = object["event"] as? String
            else { continue }
            let at = (object["at"] as? String).flatMap { ISO8601DateFormatter().date(from: $0) }
            return RigWatchdogIncident(
                at: at, event: event, mode: object["mode"] as? String, seconds: object["seconds"] as? Int,
                rounds: object["rounds"] as? Int, evidence: object["evidence"] as? String)
        }
        return nil
    }
}

enum RigFormat {
    /// `registry.example/team/job:1.2@sha256:…` → `team/job:1.2`.
    static func shortImage(_ image: String) -> String {
        var reference = image
        if let at = reference.firstIndex(of: "@") { reference = String(reference[..<at]) }
        let parts = reference.split(separator: "/", omittingEmptySubsequences: false)
        if parts.count > 1, let first = parts.first,
            first.contains(".") || first.contains(":") || first == "localhost"
        {
            reference = parts.dropFirst().joined(separator: "/")
        }
        if reference.hasPrefix("library/") { reference = String(reference.dropFirst("library/".count)) }
        return reference.isEmpty ? image : reference
    }

    /// 3725 → "1 h 2 m"; 90061 → "1 d 1 h".
    static func duration(_ seconds: TimeInterval) -> String {
        let s = max(0, Int(seconds))
        if s < 60 { return "\(s) s" }
        if s < 3600 { return "\(s / 60) m \(s % 60) s" }
        if s < 86_400 { return "\(s / 3600) h \(s % 3600 / 60) m" }
        return "\(s / 86_400) d \(s % 86_400 / 3600) h"
    }

    /// File-style bytes, "0 B" for nothing (not the formatter's "Zero KB").
    static func bytes(_ value: UInt64) -> String { value == 0 ? "0 B" : ByteFormat.string(value) }
    static func bytes(_ value: UInt64?) -> String { value.map { bytes($0) } ?? "—" }
    static func bytes(_ value: Int64?) -> String { value.map { bytes(UInt64(max(0, $0))) } ?? "—" }

    static func cores(_ value: Double?) -> String {
        guard let value, value.isFinite else { return "—" }
        return String(format: value < 10 ? "%.2f" : "%.1f", value)
    }

    static func clock(_ date: Date) -> String {
        date.formatted(date: Calendar.current.isDateInToday(date) ? .omitted : .abbreviated, time: .shortened)
    }

    static func ago(_ date: Date?, now: Date) -> String {
        guard let date else { return "never" }
        let seconds = now.timeIntervalSince(date)
        if seconds < 5 { return "just now" }
        return "\(duration(seconds)) ago"
    }
}
