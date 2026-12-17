import Foundation
import MicropodCore

// MARK: - Live Guest Cache Inspection, Dedupe & Prune Models

public struct HVFCacheUnitUsage: Codable, Sendable, Equatable {
    public let scope: String
    public let kind: String
    public let unit: String
    public let uid: UInt32?
    public let layer: String
    public let path: String
    public let bytes: UInt64
    public let logicalBytes: UInt64
    public let files: UInt64
    public let lastUsedUnix: Int64
    /// Newest file/dir modification time observed when measuring the unit.
    public var lastWrittenUnix: Int64? = nil
    public let inUse: Bool
    /// The guest's crash fence has the unit (or an alias volume's kind-wide
    /// unit covering it) marked dirty: a writer may have left unsynced
    /// entries. The janitor and `cache prune` never touch a dirty unit.
    /// Absent from guests that predate the fence.
    public var dirty: Bool? = nil
    /// What of a live-trimmable store nobody used within the live-trim idle
    /// age: what a live trim could take while it is in use.
    public var coldBytes: UInt64? = nil
    /// What the copy-on-write views of the unit hold in their uppers on the
    /// cache disk (trusted writers' new entries, which reach the store only
    /// when each container exits): not in `bytes`, and no pass can free it.
    public var viewUpperBytes: UInt64? = nil
    /// The unit's cap, and what it holds above it.
    public var capBytes: UInt64? = nil
    public var overCapBytes: UInt64? = nil
    /// The policy protects the unit's scope from every eviction.
    public var protected: Bool? = nil
    /// The unit's kind may lose cold entries while in use (Go's build cache).
    public var liveTrim: Bool? = nil
}

public struct HVFCacheTotals: Codable, Sendable, Equatable {
    public let totalBytes: UInt64
    public let logicalBytes: UInt64
    public let totalFiles: UInt64
    public let scopeCount: Int
    public let unitCount: Int
    public let inUseCount: Int
    public let l0Bytes: UInt64
    public let l1Bytes: UInt64
    /// Units the crash fence has marked dirty.
    public var dirtyCount: Int? = nil
    /// The units' `viewUpperBytes`, beside `totalBytes`.
    public var viewUpperBytes: UInt64? = nil
}

public struct HVFCacheBudgetStatus: Codable, Sendable, Equatable {
    public let maxBytes: UInt64
    public let minFreeBytes: UInt64
    public let maxAgeDays: Int
    public let utilizationPct: Double?
}

public struct HVFCacheEvictionSummary: Codable, Sendable, Equatable {
    public struct ReasonCount: Codable, Sendable, Equatable {
        public let units: UInt64
        public let files: UInt64
        public let bytes: UInt64
    }

    public struct Shortfall: Codable, Sendable, Equatable {
        public let unix: Int64
        public let trigger: String
        public let needBytes: UInt64
        public let shortBytes: UInt64
        public let freeBytes: UInt64
        public let reserveBytes: UInt64
    }

    public let evictions: UInt64
    public let evictedUnits: UInt64
    public let evictedFiles: UInt64
    public let evictedBytes: UInt64
    public let lastSweepUnix: Int64?
    public let lastSweepReason: String?
    public var byReason: [String: ReasonCount]? = nil
    public var shortfall: Shortfall? = nil
}

/// Guest-side attach/skip/janitor/probe telemetry from `GET /micropod/caches`.
public struct HVFCacheRuntimeMetrics: Codable, Sendable, Equatable {
    public var attach: [String: UInt64]? = nil
    public var skip: [String: UInt64]? = nil
    public var janitorPasses: [String: UInt64]? = nil
    public var janitorShortfalls: UInt64? = nil
    public var probes: UInt64? = nil
    public var probeFailures: UInt64? = nil
    public var pruneSkippedDirty: UInt64? = nil

    enum CodingKeys: String, CodingKey {
        case attach = "cache_attach"
        case skip = "cache_skip"
        case janitorPasses = "cache_janitor_passes"
        case janitorShortfalls = "cache_janitor_shortfalls"
        case probes = "cache_probes"
        case probeFailures = "cache_probe_failures"
        case pruneSkippedDirty = "cache_prune_skipped_dirty"
    }
}

public struct HVFCacheInspection: Codable, Sendable, Equatable {
    public let root: String
    public let mountPoint: String
    public let mountL0Point: String?
    public let policy: HVFMachineCachePolicy?
    public let policyDigest: String
    public let scopes: [String: [String]]
    public let units: [HVFCacheUnitUsage]?
    public let totals: HVFCacheTotals?
    public let budget: HVFCacheBudgetStatus?
    public let evictions: HVFCacheEvictionSummary?
    /// Guest attach/skip/janitor/probe telemetry counters.
    public var metrics: HVFCacheRuntimeMetrics? = nil
    /// Units (`scope/unit`) the engine moved to trash at its start because an
    /// unclean stop left them marked dirty.
    public var discardedAtStart: [String]? = nil
    /// Marked units the engine kept at its start because their boot stopped
    /// cleanly (or is still running).
    public var keptAtStart: [String]? = nil
    /// The persistent cache disk (caches.ext4) as the guest sees it: guest
    /// init's outcome and what its mountinfo shows. Absent from guests that
    /// predate it; an engine that sent guest init's word alone decodes too.
    public var cacheDisk: HVFCacheDiskState? = nil
    /// Why the guest has no shared caches this boot (the cache disk should be
    /// mounted but is not): every container then runs uncached. Absent while
    /// shared caches work.
    public var unavailable: String? = nil
    /// The sealed rig-wide Go build store. Absent from guests that predate it.
    public var sealed: HVFSealedGoReport? = nil
    /// The cache disk's state by the policy's thresholds, what a pass could
    /// free now and what is pinned. Absent from guests that predate it.
    public var pressure: HVFCachePressure? = nil
    /// The janitor's schedule and latest passes. Absent from guests that
    /// predate it.
    public var janitor: HVFCacheJanitorState? = nil
    /// What the guest's cache routes can do beyond the first release's
    /// (`cache-pressure`, `cache-trim`, `unit-explain`, `eviction-policy`,
    /// `live-trim`, `cache-reclaim`: capabilities, not
    /// settings).
    /// A request that needs one is sent only when the guest names it.
    public var features: [String]? = nil
    /// The policy's live-trim setting, `on` or `off` (the default). Absent
    /// from guests that predate it.
    public var liveTrim: String? = nil

    /// The reason shared caches are off this boot, or nil while they work.
    public var sharedCachesOffReason: String? {
        guard let why = unavailable?.trimmingCharacters(in: .whitespacesAndNewlines), !why.isEmpty else {
            return nil
        }
        return why
    }
}

/// The guest's sealed Go build store (`GET /micropod/caches`: `sealed`).
public struct HVFSealedGoReport: Codable, Sendable, Equatable {
    public struct Series: Codable, Sendable, Equatable {
        public var current: String?
        public var published: Int64?
        public var files: UInt64?
        public var bytes: UInt64?
        public var generations: [String]?
        public var held: [String]?
    }

    public struct Batch: Codable, Sendable, Equatable {
        public var id: String
        public var kind: String
        public var config: String
        public var status: String
        public var scope: String?
        public var files: UInt64?
        public var bytes: UInt64?
        public var reason: String?
        public var cpuSeconds: Double?
        public var errors: [String]?
    }

    public struct Key: Codable, Sendable, Equatable {
        public var key: String
        public var ref: String?
        public var imageID: String?
        public var pinned: Bool
        public var goVersion: String?
        public var series: [String: Series]?
        public var batches: [Batch]?
    }

    public var mode: String
    public var modulesWhyNot: String?
    public var keys: [Key]?
    public var queueDepth: Int?
    public var running: String?
    public var maxBytes: UInt64?
    public var usedBytes: UInt64?
    public var heldBytes: UInt64?
    /// The guest kernel's overlayfs defaults (`metacopy`, `index`, ...).
    public var overlay: [String: String]?
}

/// The cache disk's pressure (`GET /micropod/caches/pressure`, and
/// `pressure` in the inventory): `ok`, `warn` (free space under the
/// low-water target, or the stores over the ceiling) or `critical` (under
/// the floor, where the janitor runs on its own), with what a pass could
/// free now and what is pinned, so a caller that admits work by the disk's
/// free space can tell a disk full of reclaimable cache from one that is
/// stuck.
public struct HVFCachePressure: Codable, Sendable, Equatable {
    public struct Pinned: Codable, Sendable, Equatable {
        /// Who holds a unit in use (the guest's `pinned-holders` feature),
        /// as `GET /micropod/caches/explain`'s `liveTrim.gate` counts them:
        /// its lock's shared holders, those in another process, and the
        /// holding containers the guest recorded (for the Go build cache)
        /// by how each reaches the store.
        public struct Holders: Codable, Sendable, Equatable {
            public let total: Int
            public let containers: Int
            public let views: Int
            public let direct: Int
            public let readOnly: Int
            public let foreign: Int
        }

        /// A container holding the unit: its short ID, name, creation time
        /// and the family it counts under (absent for the host's own).
        public struct HolderContainer: Codable, Sendable, Equatable {
            public let id: String
            public let name: String
            public let createdUnix: Int64
            public var owner: String? = nil
        }

        public let scope: String
        public let unit: String
        public let bytes: UInt64
        /// `in-use`, `in-use-recent`, `dirty`, `protected` or `view-upper`.
        public let reason: String
        /// For a person; a program reads `holders` and `containers`.
        public var why: String? = nil
        /// Absent when nothing holds the unit, and from guests before the
        /// feature.
        public var holders: Holders? = nil
        /// The holding containers the guest knows, oldest first, at most 16;
        /// `moreContainers` counts the rest.
        public var containers: [HolderContainer]? = nil
        public var moreContainers: Int? = nil
    }

    public let state: String
    public var reason: String? = nil
    public let totalBytes: UInt64
    public let freeBytes: UInt64
    public let criticalFreeBytes: UInt64
    public let warnFreeBytes: UInt64
    public let storesBytes: UInt64
    public var ceilingBytes: UInt64? = nil
    public let reclaimableBytes: UInt64
    public let pinnedBytes: UInt64
    public var pinnedByReason: [String: UInt64]? = nil
    public var pinned: [Pinned]? = nil
    public var needBytes: UInt64? = nil
    public let stuck: Bool
    public let measuredUnix: Int64
    public var features: [String]? = nil
    /// The policy's live-trim setting, `on` or `off`.
    public var liveTrim: String? = nil
}

/// One janitor pass (`janitor.recent`).
public struct HVFCacheJanitorPass: Codable, Sendable, Equatable {
    public let unix: Int64
    public let trigger: String
    public let durationMs: Int64
    public var targetFreeBytes: UInt64? = nil
    public var targetStoresBytes: UInt64? = nil
    public let freedBytes: UInt64
    public let freedFiles: UInt64
    public var liveTrimmedBytes: UInt64? = nil
    public let units: UInt64
    public var skipped: [String: HVFCacheEvictionSummary.ReasonCount]? = nil
    public var shortBytes: UInt64? = nil
    /// `time-budget` or `canceled` when the pass ended before its targets.
    public var stoppedBy: String? = nil
    public let freeAfterBytes: UInt64
    /// What the reclaim after the pass discarded for the Mac to free, when
    /// one ran.
    public var reclaimedBytes: UInt64? = nil
}

/// The janitor's schedule, when it runs next, its latest passes and the
/// latest reclaim.
public struct HVFCacheJanitorState: Codable, Sendable, Equatable {
    public let intervalSeconds: Int64
    public let passBudgetSeconds: Int64
    public var nextRunUnix: Int64? = nil
    public let running: Bool
    public var last: HVFCacheJanitorPass? = nil
    public var recent: [HVFCacheJanitorPass]? = nil
    /// The latest reclaim, the janitor's or a requested one. Absent before
    /// the first this boot, and from guests that predate reclaims.
    public var lastReclaim: HVFCacheReclaimRecord? = nil
}

/// One disk's reclaim: what FITRIM discarded of the filesystem's free blocks
/// (the Mac frees up to that, in whole 4 KiB blocks), and whether it got
/// through the whole filesystem.
public struct HVFCacheDiskReclaim: Codable, Sendable, Equatable {
    /// `cache` or `system` (the OS disk).
    public let disk: String
    /// The filesystem's mount point in the guest.
    public let path: String
    public let discardedBytes: UInt64
    /// The ranges (1 GiB each) trimmed.
    public let ranges: Int
    public let durationMs: Int64
    /// Every range was trimmed; otherwise its budget or its requester ended
    /// it, and the next reclaim resumes at the first range left.
    public let complete: Bool
    public var error: String? = nil
    /// The filesystem or its disk takes no discards.
    public var unsupported: Bool? = nil
}

/// One reclaim as `janitor.lastReclaim` records it.
public struct HVFCacheReclaimRecord: Codable, Sendable, Equatable {
    public let unix: Int64
    /// `janitor` (on its own, once its passes have freed 1 GiB) or `request`.
    public let trigger: String
    public let discardedBytes: UInt64
    public var disks: [HVFCacheDiskReclaim]? = nil
}

/// A reclaim's answer (`POST /micropod/caches/reclaim`).
public struct HVFCacheReclaimResult: Codable, Sendable, Equatable {
    public let discardedBytes: UInt64
    public let disks: [HVFCacheDiskReclaim]
}

/// Why one unit is or is not evictable now (`GET /micropod/caches/explain`).
public struct HVFCacheUnitExplain: Codable, Sendable, Equatable {
    public struct LiveTrim: Codable, Sendable, Equatable {
        public struct Gate: Codable, Sendable, Equatable {
            public let ok: Bool
            public var why: String? = nil
            public let holders: Int
            public var direct: Int? = nil
            public var views: Int? = nil
            public var readOnly: Int? = nil
            public var foreign: Int? = nil
        }

        /// The kind's own rule, and why.
        public let kind: Bool
        public let kindWhy: String
        /// The policy's word on it, and why not.
        public let policy: Bool
        public var policyWhy: String? = nil
        public let idleSeconds: Int64
        /// Who holds the unit and whether that lets a live trim in (in use only).
        public var gate: Gate? = nil
    }

    public let usage: HVFCacheUnitUsage
    /// `whole`, `trim`, `live-trim` or `no`.
    public let evictable: String
    public let summary: String
    public let reasons: [String]
    public let liveTrim: LiveTrim
    public var capFrom: String? = nil
    public var protectedBy: String? = nil
    public let priority: Int
    public var scopeCapBytes: UInt64? = nil
    public var maxAgeDays: Int? = nil
    public var ageEvictable: Bool? = nil
}

public struct HVFCacheDedupeSample: Codable, Sendable, Equatable {
    public let scopesSampled: [String]
    public let bucketsSampled: Int
    public let totalObjects: UInt64
    public let uniqueObjects: UInt64
    public let duplicateObjects: UInt64
    public let duplicateBytes: UInt64
    public let estimatedFullDuplicateBytes: UInt64
}

public struct HVFCachePruneRequest: Encodable, Sendable, Equatable {
    public var scope: String?
    public var tool: String?
    public var olderThanSecs: Int64?
    public var maxBytes: UInt64?
    public var partialGoBuild: Bool?
    public var safetyCutoffSecs: Int64?
    public var maxUnits: Int?
    /// Required, never defaulted: a caller that forgets it must not evict.
    /// Always encoded, so the guest never falls back to its own default.
    public var dryRun: Bool
    public var reason: String?

    public init(
        scope: String? = nil, tool: String? = nil, olderThanSecs: Int64? = nil, maxBytes: UInt64? = nil,
        partialGoBuild: Bool? = nil, safetyCutoffSecs: Int64? = nil, maxUnits: Int? = nil, dryRun: Bool,
        reason: String? = nil
    ) {
        self.scope = scope
        self.tool = tool
        self.olderThanSecs = olderThanSecs
        self.maxBytes = maxBytes
        self.partialGoBuild = partialGoBuild
        self.safetyCutoffSecs = safetyCutoffSecs
        self.maxUnits = maxUnits
        self.dryRun = dryRun
        self.reason = reason
    }
}

/// One pass to a target (`POST /micropod/caches/trim`): the stores' total
/// (`maxBytes`) or the cache disk's free space (`targetFreeBytes`), narrowed
/// to a scope, a tool or a unit, freeing no more than the target takes. A
/// route of its own, so an engine that predates it refuses it instead of
/// reading it as a wider prune.
public struct HVFCacheTrimRequest: Sendable, Equatable {
    public var scope: String?
    public var tool: String?
    /// One unit (`gobuild`, `pip.u1000`), of `scope` or of every scope.
    public var unit: String?
    public var maxBytes: UInt64?
    public var targetFreeBytes: UInt64?
    /// false keeps the pass's in-use units whole; a request can never turn
    /// live trim on (only the policy does), so true is never sent.
    public var live: Bool?
    public var dryRun: Bool
    public var reason: String?

    public init(
        scope: String? = nil, tool: String? = nil, unit: String? = nil, maxBytes: UInt64? = nil,
        targetFreeBytes: UInt64? = nil, live: Bool? = nil, dryRun: Bool, reason: String? = nil
    ) {
        self.scope = scope
        self.tool = tool
        self.unit = unit
        self.maxBytes = maxBytes
        self.targetFreeBytes = targetFreeBytes
        self.live = live
        self.dryRun = dryRun
        self.reason = reason
    }

    /// The JSON body: only what is set; `live` only when false.
    public var body: [String: Any] {
        var out: [String: Any] = ["dryRun": dryRun]
        if let scope { out["scope"] = scope }
        if let tool { out["tool"] = tool }
        if let unit { out["unit"] = unit }
        if let maxBytes { out["maxBytes"] = maxBytes }
        if let targetFreeBytes { out["targetFreeBytes"] = targetFreeBytes }
        if live == false { out["live"] = false }
        if let reason { out["reason"] = reason }
        return out
    }
}

/// The guest cache feature a trim needs (`HVFCacheInspection.features`).
public let hvfCacheTrimFeature = "cache-trim"

/// A reclaim (`POST /micropod/caches/reclaim`): FITRIM of the cache disk's
/// filesystem, and of the OS disk's with `system`, so the Mac's sparse disk
/// images give back the blocks the guest holds free. Only blocks the
/// filesystem reports free are discarded.
public struct HVFCacheReclaimRequest: Sendable, Equatable {
    /// Also the OS disk.
    public var system: Bool
    /// How long it may run; nil (and the most) is the policy's pass budget.
    public var budgetSeconds: Int64?
    /// Optional minimum free extent length to discard in bytes (guest defaults to 1 MiB).
    public var minExtentBytes: UInt64?

    public init(system: Bool = false, budgetSeconds: Int64? = nil, minExtentBytes: UInt64? = nil) {
        self.system = system
        self.budgetSeconds = budgetSeconds
        self.minExtentBytes = minExtentBytes
    }

    /// The JSON body: only what is set.
    public var body: [String: Any] {
        var out: [String: Any] = [:]
        if system { out["system"] = true }
        if let budgetSeconds { out["budgetSeconds"] = budgetSeconds }
        if let minExtentBytes { out["minExtentBytes"] = minExtentBytes }
        return out
    }
}

/// The guest cache feature a reclaim needs (`HVFCacheInspection.features`).
public let hvfCacheReclaimFeature = "cache-reclaim"

public struct HVFCachePruneAction: Codable, Sendable, Equatable {
    public let scope: String
    public let unit: String
    /// evicted, partial-evicted, live-trimmed, skipped-in-use, skipped-dirty,
    /// skipped-protected; a dry run's would-evict, would-partial-evict,
    /// would-live-trim.
    public let action: String
    public let files: UInt64?
    public let bytes: UInt64
    /// Why an evicted or trimmed unit went (age, budget, cap, pressure,
    /// quota, prune).
    public var reason: String? = nil
    /// Why a skipped unit's bytes stayed: in-use, in-use-recent, dirty,
    /// protected; and the same in words.
    public var pin: String? = nil
    public var why: String? = nil
}

public struct HVFCachePruneResult: Codable, Sendable, Equatable {
    public let dryRun: Bool
    public let reason: String
    public let freedBytes: UInt64
    public let freedFiles: UInt64
    public let evictedUnits: UInt64
    public let skippedInUse: UInt64
    public let beforeBytes: UInt64
    public let afterBytes: UInt64
    public let actions: [HVFCachePruneAction]
    /// Units left alone because the crash fence still had them marked dirty.
    public var skippedDirty: UInt64? = nil
    /// What live trims took from units in use (part of freedBytes).
    public var liveTrimmedBytes: UInt64? = nil
    public var liveTrimmedFiles: UInt64? = nil
    public var skippedProtected: UInt64? = nil
    /// What skipped units held, by why (in-use, in-use-recent, dirty, protected).
    public var skipped: [String: HVFCacheEvictionSummary.ReasonCount]? = nil
    public var needBytes: UInt64? = nil
    public var shortBytes: UInt64? = nil
    public var targetFreeBytes: UInt64? = nil
    /// `time-budget`, `canceled` or `max-units` when the pass ended before
    /// its target for that.
    public var stoppedBy: String? = nil
    /// The pass ended with nothing it set out to free left (shortBytes 0).
    /// Absent from guests that predate it.
    public var targetReached: Bool? = nil
}

public struct HVFContainerCacheTool: Codable, Sendable, Equatable {
    public let mode: String
    public let path: String?
    public let reason: String?
    public let layer: String?
    public let scope: String?
    /// How the latest start reached the store: `copy-on-write` (a view of
    /// the container's own, whose writes go with it) or `read-only`; nil is
    /// the store itself, read-write. Absent from guests before the trust tier.
    public var access: String? = nil
}

public struct HVFContainerCachePlan: Codable, Sendable, Equatable {
    public let scope: String?
    public let uid: UInt32?
    public let gid: UInt32?
    public let home: String?
    public let reason: String?
    public let policyDigest: String?
    public let tools: [String: HVFContainerCacheTool]?
    /// The container's cache trust tier: `untrusted` or `readonly`; nil is
    /// trusted (the guest leaves it out then).
    public var trust: String? = nil
    /// Where the tier came from: `policy-default`, `label`, `claim-refused`,
    /// `creator` or `legacy-policy-default`.
    public var trustFrom: String? = nil
    /// The dependency proxy decision per tool kind (`gomod`, `npm`, `pnpm`):
    /// `injected`, or why it was left out (`reader-tier`, `request-env`,
    /// `npmrc-registry`, `goenv-proxy`, `proxy-unreachable`).
    public var proxy: [String: String]? = nil

    /// `trust`, with trusted for nil.
    public var effectiveTrust: String { trust.flatMap { $0.isEmpty ? nil : $0 } ?? "trusted" }
}

public struct HVFContainerCacheExplain: Codable, Sendable, Equatable {
    public let containerId: String
    public let containerName: String
    public let image: String
    public let state: String
    public let cache: HVFContainerCachePlan?
}

// MARK: - HVFMachineClient Cache Queries

extension HVFMachineClient {
    /// Fetch live cache inventory, per-unit byte usage, lock state, budget & evictions.
    public func cacheInspection(includeStats: Bool = true, timeout: Duration = .seconds(10)) async throws
        -> HVFCacheInspection
    {
        try ensureSocketReachable()
        let query = includeStats ? [:] : ["stats": "0"]
        let resp = try await docker.request("GET", "/micropod/caches", query: query, timeout: timeout)
        guard resp.status == 200 else {
            throw MicropodError.message(
                "guest cache inspection failed (HTTP \(resp.status)): \(String(decoding: resp.body, as: UTF8.self))")
        }
        return try JSONDecoder().decode(HVFCacheInspection.self, from: resp.body)
    }

    /// Run cross-scope Go build-cache duplication sampling across `buckets` (1..256).
    public func cacheDedupe(buckets: Int = 16, timeout: Duration = .seconds(15)) async throws -> HVFCacheDedupeSample {
        try ensureSocketReachable()
        let resp = try await docker.request(
            "GET", "/micropod/caches/dedupe", query: ["buckets": "\(buckets)"], timeout: timeout)
        guard resp.status == 200 else {
            throw MicropodError.message(
                "guest cache dedupe failed (HTTP \(resp.status)): \(String(decoding: resp.body, as: UTF8.self))")
        }
        return try JSONDecoder().decode(HVFCacheDedupeSample.self, from: resp.body)
    }

    /// Run lock-safe bounded LRU / partial Go-build cache pruning.
    public func cachePrune(_ request: HVFCachePruneRequest, timeout: Duration = .seconds(30)) async throws
        -> HVFCachePruneResult
    {
        try ensureSocketReachable()
        var payload: [String: Any] = ["dryRun": request.dryRun]
        if let scope = request.scope { payload["scope"] = scope }
        if let tool = request.tool { payload["tool"] = tool }
        if let older = request.olderThanSecs { payload["olderThanSecs"] = older }
        if let maxB = request.maxBytes { payload["maxBytes"] = maxB }
        if let partial = request.partialGoBuild { payload["partialGoBuild"] = partial }
        if let cutoff = request.safetyCutoffSecs { payload["safetyCutoffSecs"] = cutoff }
        if let maxU = request.maxUnits { payload["maxUnits"] = maxU }
        if let reason = request.reason { payload["reason"] = reason }
        let resp = try await docker.request("POST", "/micropod/caches/prune", json: payload, timeout: timeout)
        guard resp.status == 200 else {
            throw MicropodError.message(
                "guest cache prune failed (HTTP \(resp.status)): \(String(decoding: resp.body, as: UTF8.self))")
        }
        return try JSONDecoder().decode(HVFCachePruneResult.self, from: resp.body)
    }

    /// One pass to a target (`HVFCacheTrimRequest`), sent only to a guest
    /// that names the `trim` feature: an engine that predates it would read
    /// a narrowed request as a wider prune, so its absence refuses the trim
    /// here and nothing is sent. `timeout` should cover the policy's pass
    /// budget (eviction.passBudgetSeconds, 120 s by default) and a margin.
    public func cacheTrim(_ request: HVFCacheTrimRequest, timeout: Duration = .seconds(150)) async throws
        -> HVFCachePruneResult
    {
        guard request.maxBytes != nil || request.targetFreeBytes != nil else {
            throw MicropodError.message(
                "invalidArgument: a trim names a target: maxBytes (the stores' total) or targetFreeBytes (the cache "
                    + "disk's free space)")
        }
        guard try await cacheFeatures().contains(hvfCacheTrimFeature) else {
            throw MicropodError.message(
                "failedPrecondition: the running engine predates cache trims (it names no `cache-trim` feature), and an "
                    + "older engine would read a narrowed request as a wider prune; nothing was sent. Update the "
                    + "engine payload (`micropod update hvf status`), or use `micropod cache prune` with --scope, "
                    + "--tool, --older-than or --max-bytes")
        }
        let resp = try await docker.request("POST", "/micropod/caches/trim", json: request.body, timeout: timeout)
        guard resp.status == 200 else {
            throw MicropodError.message(
                "guest cache trim failed (HTTP \(resp.status)): \(String(decoding: resp.body, as: UTF8.self))")
        }
        return try JSONDecoder().decode(HVFCachePruneResult.self, from: resp.body)
    }

    /// Give the Mac back the space the caches freed (`HVFCacheReclaimRequest`),
    /// sent only to a guest that names the `cache-reclaim` feature (an
    /// engine that predates it has no such route; nothing is sent then).
    /// `timeout` defaults to the reclaim's budget and a margin
    /// (`cacheReclaimWait`).
    public func reclaimCacheDisks(
        system: Bool = false, budgetSeconds: Int64? = nil, minExtentBytes: UInt64? = nil, timeout: Duration? = nil
    )
        async throws -> HVFCacheReclaimResult
    {
        if let budgetSeconds, budgetSeconds <= 0 {
            throw MicropodError.message("invalidArgument: a reclaim's budgetSeconds must be positive")
        }
        guard try await cacheFeatures().contains(hvfCacheReclaimFeature) else {
            throw MicropodError.message(
                "failedPrecondition: the running engine predates cache reclaims (it names no `cache-reclaim` "
                    + "feature); nothing was sent. Update the engine payload (`micropod update hvf status`); until "
                    + "then the guest gives freed blocks back only when it trims its disks while idle")
        }
        let request = HVFCacheReclaimRequest(
            system: system, budgetSeconds: budgetSeconds, minExtentBytes: minExtentBytes)
        let resp = try await docker.request(
            "POST", "/micropod/caches/reclaim", json: request.body,
            timeout: timeout ?? cacheReclaimWait(budgetSeconds: budgetSeconds))
        let detail = String(decoding: resp.body, as: UTF8.self)
        switch resp.status {
        case 200:
            return try JSONDecoder().decode(HVFCacheReclaimResult.self, from: resp.body)
        case 400:
            throw MicropodError.message("invalidArgument: guest cache reclaim refused the request: \(detail)")
        case 409:
            throw MicropodError.message("failedPrecondition: another cache reclaim is running: \(detail)")
        case 503:
            throw MicropodError.message("failedPrecondition: the guest has no cache disk to reclaim: \(detail)")
        default:
            throw MicropodError.message("guest cache reclaim failed (HTTP \(resp.status)): \(detail)")
        }
    }

    /// How long a reclaim may take: its budget (the policy's pass budget,
    /// eviction.passBudgetSeconds, or less when asked; the guest stops there
    /// and answers) and 30 s.
    public func cacheReclaimWait(budgetSeconds: Int64?) -> Duration {
        let policy = Int64(
            (try? HVFMachineConfig.loadKept(from: layout.config))?.effectiveCachePolicy.effectiveEviction
                .effectivePassBudgetSeconds ?? HVFMachineCachePolicy.Eviction.defaultPassBudgetSeconds)
        return .seconds(min(budgetSeconds ?? policy, policy) + 30)
    }

    /// The guest's cache features, from its pressure answer (one statfs; a
    /// walk only for the first since the engine started); none from a guest
    /// that predates it (it answers 501 or 404).
    public func cacheFeatures(timeout: Duration = .seconds(120)) async throws -> [String] {
        try ensureSocketReachable()
        let resp = try await docker.request("GET", "/micropod/caches/pressure", timeout: timeout)
        guard resp.status == 200 else { return [] }
        return (try? JSONDecoder().decode(HVFCachePressure.self, from: resp.body))?.features ?? []
    }

    /// The cache disk's pressure: its state now and, from the last time the
    /// stores were measured (or now, with `measure`), what a pass could free
    /// and what is pinned. Cheap without `measure`: one statfs in the guest.
    public func cachePressure(measure: Bool = false, timeout: Duration = .seconds(10)) async throws
        -> HVFCachePressure
    {
        try ensureSocketReachable()
        let query = measure ? ["measure": "1"] : [:]
        let resp = try await docker.request("GET", "/micropod/caches/pressure", query: query, timeout: timeout)
        guard resp.status == 200 else {
            throw MicropodError.message(
                "guest cache pressure failed (HTTP \(resp.status)): \(String(decoding: resp.body, as: UTF8.self))")
        }
        return try JSONDecoder().decode(HVFCachePressure.self, from: resp.body)
    }

    /// Why one unit (`scope/unit`) is or is not evictable now.
    public func explainCacheUnit(scope: String, unit: String, timeout: Duration = .seconds(30)) async throws
        -> HVFCacheUnitExplain
    {
        try ensureSocketReachable()
        let resp = try await docker.request(
            "GET", "/micropod/caches/explain", query: ["scope": scope, "unit": unit], timeout: timeout)
        if resp.status == 404 {
            throw MicropodError.message("notFound: \(String(decoding: resp.body, as: UTF8.self))")
        }
        guard resp.status == 200 else {
            throw MicropodError.message(
                "guest cache explain failed (HTTP \(resp.status)): \(String(decoding: resp.body, as: UTF8.self))")
        }
        return try JSONDecoder().decode(HVFCacheUnitExplain.self, from: resp.body)
    }

    /// Inspect a container's `MicropodCache` attach/skip decision plan.
    /// A Docker container id or name, as one request path segment.
    public static let containerReference = "^[A-Za-z0-9][A-Za-z0-9_.-]{0,254}$"

    public func explainContainerCache(_ container: String, timeout: Duration = .seconds(5)) async throws
        -> HVFContainerCacheExplain
    {
        // One path segment: '/', '?' or '#' would name another guest route.
        guard container.range(of: Self.containerReference, options: .regularExpression) != nil else {
            throw MicropodError.message("invalidArgument: '\(container)' is not a container id or name")
        }
        try ensureSocketReachable()
        let resp = try await docker.request("GET", "/containers/\(container)/json", timeout: timeout)
        if resp.status == 404 {
            throw MicropodError.message("notFound: container '\(container)' not found on the hvf machine")
        }
        guard resp.status == 200 else {
            throw MicropodError.message(
                "container '\(container)' not found or inspect failed (HTTP \(resp.status))")
        }
        struct RawInspect: Decodable {
            struct State: Decodable { let Status: String? }
            let Id: String
            let Name: String?
            let Image: String?
            let State: State?
            let MicropodCache: HVFContainerCachePlan?
        }
        let raw = try JSONDecoder().decode(RawInspect.self, from: resp.body)
        let cleanName = (raw.Name ?? raw.Id).trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        return HVFContainerCacheExplain(
            containerId: raw.Id,
            containerName: cleanName,
            image: raw.Image ?? "",
            state: raw.State?.Status ?? "unknown",
            cache: raw.MicropodCache)
    }

    private func ensureSocketReachable() throws {
        guard FileManager.default.fileExists(atPath: layout.dockerSocket.path) else {
            throw MicropodError.message(
                "failedPrecondition: hvf machine is not running (no socket at \(layout.dockerSocket.path)); "
                    + "start with `micropod machine start`")
        }
    }

    /// Docker Engine `/system/df` summary from the shared HVF machine.
    public func systemDF(timeout: Duration = .seconds(30)) async throws -> HVFSystemDFReport {
        try ensureSocketReachable()
        let resp = try await docker.request("GET", "/system/df", timeout: timeout)
        guard resp.status == 200 else {
            throw MicropodError.message(
                "hvf system df failed (HTTP \(resp.status)): \(String(decoding: resp.body, as: UTF8.self))")
        }
        return try HVFSystemDFReport.decode(from: resp.body)
    }
}

/// Structured Docker `/system/df` report from the shared HVF engine.
public struct HVFSystemDFReport: Codable, Sendable, Equatable {
    public struct Category: Codable, Sendable, Equatable {
        public let totalCount: Int
        public let activeCount: Int
        public let sizeBytes: UInt64
        public let reclaimableBytes: UInt64
    }

    public struct ImageEntry: Codable, Sendable, Equatable {
        public let id: String
        public let names: [String]
        public let sizeBytes: UInt64
        public let containers: Int
        public let created: Int64
    }

    public struct VolumeEntry: Codable, Sendable, Equatable {
        public let name: String
        public let sizeBytes: UInt64
        public let refCount: Int
    }

    public let images: Category
    public let containers: Category
    public let volumes: Category
    public let buildCache: Category
    public let imageEntries: [ImageEntry]
    public let volumeEntries: [VolumeEntry]

    public static func decode(from data: Data) throws -> HVFSystemDFReport {
        struct RawDF: Decodable {
            struct Image: Decodable {
                let Id: String?
                let RepoTags: [String]?
                let RepoDigests: [String]?
                let Size: Int64?
                let Containers: Int?
                let Created: Int64?
            }
            struct Container: Decodable {
                let Id: String?
                let State: String?
                let SizeRw: Int64?
            }
            struct Volume: Decodable {
                struct Usage: Decodable {
                    let Size: Int64?
                    let RefCount: Int?
                }
                let Name: String?
                let UsageData: Usage?
            }
            struct BuildRecord: Decodable {
                let Size: Int64?
                let InUse: Bool?
                let Shared: Bool?
            }
            let Images: [Image]?
            let Containers: [Container]?
            let Volumes: [Volume]?
            let BuildCache: [BuildRecord]?
        }
        let raw = try JSONDecoder().decode(RawDF.self, from: data)
        let rawImages = raw.Images ?? []
        let imageEntries = rawImages.map { img in
            let tags = (img.RepoTags ?? []).filter { $0 != "<none>:<none>" }
            let digests = (img.RepoDigests ?? []).filter { !$0.hasPrefix("<none>") }
            return ImageEntry(
                id: img.Id ?? "",
                names: tags.isEmpty ? digests : tags,
                sizeBytes: UInt64(max(0, img.Size ?? 0)),
                containers: max(0, img.Containers ?? 0),
                created: img.Created ?? 0)
        }
        let activeImages = imageEntries.filter { $0.containers > 0 }
        let imagesCat = Category(
            totalCount: imageEntries.count,
            activeCount: activeImages.count,
            sizeBytes: imageEntries.reduce(0) { $0 + $1.sizeBytes },
            reclaimableBytes: imageEntries.filter { $0.containers == 0 }.reduce(0) { $0 + $1.sizeBytes })

        let rawContainers = raw.Containers ?? []
        let runningCount = rawContainers.filter { ($0.State ?? "").lowercased() == "running" }.count
        let containerSize = rawContainers.reduce(UInt64(0)) { $0 + UInt64(max(0, $1.SizeRw ?? 0)) }
        let containerReclaim =
            rawContainers
            .filter { ($0.State ?? "").lowercased() != "running" }
            .reduce(UInt64(0)) { $0 + UInt64(max(0, $1.SizeRw ?? 0)) }
        let containersCat = Category(
            totalCount: rawContainers.count,
            activeCount: runningCount,
            sizeBytes: containerSize,
            reclaimableBytes: containerReclaim)

        let volumeEntries = (raw.Volumes ?? []).map { vol in
            VolumeEntry(
                name: vol.Name ?? "",
                sizeBytes: UInt64(max(0, vol.UsageData?.Size ?? 0)),
                refCount: max(0, vol.UsageData?.RefCount ?? 0))
        }
        let volumesCat = Category(
            totalCount: volumeEntries.count,
            activeCount: volumeEntries.filter { $0.refCount > 0 }.count,
            sizeBytes: volumeEntries.reduce(0) { $0 + $1.sizeBytes },
            reclaimableBytes: volumeEntries.filter { $0.refCount == 0 }.reduce(0) { $0 + $1.sizeBytes })

        let rawBuild = raw.BuildCache ?? []
        let buildCat = Category(
            totalCount: rawBuild.count,
            activeCount: rawBuild.filter { $0.InUse == true }.count,
            sizeBytes: rawBuild.reduce(0) { $0 + UInt64(max(0, $1.Size ?? 0)) },
            reclaimableBytes: rawBuild.filter { $0.InUse != true }.reduce(0) { $0 + UInt64(max(0, $1.Size ?? 0)) })

        return HVFSystemDFReport(
            images: imagesCat,
            containers: containersCat,
            volumes: volumesCat,
            buildCache: buildCat,
            imageEntries: imageEntries,
            volumeEntries: volumeEntries)
    }

    public func toProto() -> Micropod_V1_DiskUsage {
        func mapCategory(_ cat: Category) -> Micropod_V1_DiskCategory {
            Micropod_V1_DiskCategory.with {
                $0.total = UInt64(max(0, cat.totalCount))
                $0.active = UInt64(max(0, cat.activeCount))
                $0.sizeBytes = cat.sizeBytes
                $0.reclaimableBytes = cat.reclaimableBytes
            }
        }
        return Micropod_V1_DiskUsage.with {
            $0.containers = mapCategory(containers)
            $0.images = mapCategory(images)
            $0.volumes = mapCategory(volumes)
            $0.totalReclaimableBytes =
                containers.reclaimableBytes + images.reclaimableBytes
                + volumes.reclaimableBytes + buildCache.reclaimableBytes
        }
    }
}
