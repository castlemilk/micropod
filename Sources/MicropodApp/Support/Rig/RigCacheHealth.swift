import Foundation
import MicropodRuntime
import SwiftUI

// Cache health by workload: what the rig's CI jobs, project by project and
// trust tier by trust tier, get from each kind of cache. Pure mapping from
// reads the monitor already makes (the engine's cache inventory and
// counters, `/system/df`, the container listing) and the local Cuttlefish
// agent's per-job cache records. No I/O here.
//
// What it does not claim: a hit rate. The engine says whether a job found a
// store to attach and how big the store is now; neither says how much of a
// job's work the store saved. The one measured reuse ratio is the
// dependency proxy's, and it is shown as what it is.

// MARK: - Columns

/// One column of the matrix: an ecosystem's stores, whichever system keeps
/// them (an engine store of a scope, the shared L0 store every job reads, a
/// Cuttlefish golden volume).
enum RigCacheKind: String, CaseIterable, Identifiable, Sendable, Comparable {
    case goMod, goBuild, npm, pnpm, yarn, python, rust, corepack, jvm, bun, playwright, swiftpm, toolcache, git

    var id: String { rawValue }

    var title: String {
        switch self {
        case .goMod: "Go mod"
        case .goBuild: "Go build"
        case .npm: "npm"
        case .pnpm: "pnpm"
        case .yarn: "Yarn"
        case .python: "Python"
        case .rust: "Rust"
        case .corepack: "Corepack"
        case .jvm: "JVM"
        case .bun: "Bun"
        case .playwright: "Playwright"
        case .swiftpm: "SwiftPM"
        case .toolcache: "Toolcache"
        case .git: "Git"
        }
    }

    /// What the column holds, for its header's help.
    var detail: String {
        switch self {
        case .goMod: "Go module downloads (gomod; Cuttlefish dep go-mod)"
        case .goBuild: "Go build cache (gobuild by scope; the sealed store; Cuttlefish build go-build)"
        case .npm: "npm cache"
        case .pnpm: "pnpm store"
        case .yarn: "Yarn v1 and Berry caches"
        case .python: "pip and uv caches"
        case .rust: "cargo registry and sccache"
        case .corepack: "Corepack's package-manager downloads"
        case .jvm: "Maven and Gradle"
        case .bun: "Bun install cache"
        case .playwright: "Playwright browsers"
        case .swiftpm: "Swift Package Manager cache"
        case .toolcache: "Actions toolcache, action downloads and linters (Cuttlefish tool volumes)"
        case .git: "Git mirrors (Cuttlefish tool volume)"
        }
    }

    /// The column of an engine tool kind (`gomod`, `yarnberry`…).
    static func engine(_ kind: String) -> RigCacheKind? {
        switch kind {
        case "gomod": .goMod
        case "gobuild": .goBuild
        case "npm": .npm
        case "pnpm": .pnpm
        case "yarn", "yarnberry": .yarn
        case "pip", "uv": .python
        case "cargo", "sccache": .rust
        case "corepack": .corepack
        case "maven", "gradle": .jvm
        case "bun": .bun
        case "playwright": .playwright
        case "swiftpm": .swiftpm
        default: nil
        }
    }

    /// The column of a Cuttlefish cache volume, by its ecosystem or, for a
    /// tool volume, its mount path.
    static func golden(ecosystem: String?, path: String?) -> RigCacheKind {
        switch ecosystem ?? "" {
        case "go-mod", "gomod": return .goMod
        case "go-build", "gobuild": return .goBuild
        case "npm": return .npm
        case "pnpm": return .pnpm
        case "yarn", "yarnberry": return .yarn
        case "pip", "uv": return .python
        case "cargo": return .rust
        case "swiftpm", "swift": return .swiftpm
        default: break
        }
        let path = path ?? ""
        if path.hasSuffix("/ms-playwright") { return .playwright }
        if path.hasSuffix("/org.swift.swiftpm") { return .swiftpm }
        if path.hasSuffix("/.cache/pip") || path.hasSuffix("/.cache/uv") { return .python }
        if path.hasSuffix("/.cache/yarn") || path.hasSuffix("/.yarn/berry") { return .yarn }
        if path.hasSuffix("/git") { return .git }
        if path.hasSuffix("/go-build") { return .goBuild }
        if path.hasSuffix("/go-mod") || path.hasSuffix("/pkg/mod") { return .goMod }
        return .toolcache
    }

    /// The dependency proxy's client for the column.
    var proxyClient: String? {
        switch self {
        case .goMod: "go-mod"
        case .npm: "npm"
        case .pnpm: "pnpm"
        default: nil
        }
    }

    static func < (lhs: RigCacheKind, rhs: RigCacheKind) -> Bool {
        allCases.firstIndex(of: lhs)! < allCases.firstIndex(of: rhs)!
    }
}

// MARK: - States

/// A cell's state. Each has its own symbol, so the matrix reads without
/// colour.
enum RigCacheHealthState: String, CaseIterable, Identifiable, Sendable {
    case warm, idle, empty, missed, failing, bypassed, unknown, unused

    var id: String { rawValue }

    var title: String {
        switch self {
        case .warm: "Warm"
        case .idle: "Idle"
        case .empty: "Empty"
        case .missed: "Missed"
        case .failing: "Failing"
        case .bypassed: "Bypassed"
        case .unknown: "Not read"
        case .unused: "Not used"
        }
    }

    var meaning: String {
        switch self {
        case .warm: "holds content; the latest job found it"
        case .idle: "holds content no job has used for \(Int(RigCacheHealth.idleAfter / 86_400)) days or more"
        case .empty: "a store was attached but holds nothing"
        case .missed: "jobs wanted it and found nothing to read"
        case .failing: "a seed or a store failed"
        case .bypassed: "the job brought its own cache or turned caching off"
        case .unknown: "its size is not read yet"
        case .unused: "the tool is not in the job's image, or nothing asked for it"
        }
    }

    var symbol: String {
        switch self {
        case .warm: "checkmark.circle.fill"
        case .idle: "clock"
        case .empty: "circle.dashed"
        case .missed: "xmark.circle"
        case .failing: "exclamationmark.triangle.fill"
        case .bypassed: "arrow.uturn.right"
        case .unknown: "questionmark"
        case .unused: "minus"
        }
    }

    var color: Color {
        switch self {
        case .warm: Tokens.CacheHealth.warm
        case .idle: Tokens.CacheHealth.idle
        case .empty: Tokens.CacheHealth.empty
        case .missed: Tokens.CacheHealth.missed
        case .failing: Tokens.CacheHealth.failing
        case .bypassed: Tokens.CacheHealth.bypassed
        case .unknown, .unused: Tokens.CacheHealth.unused
        }
    }

    /// Higher is worse: a row's worst cell, the summary's order.
    var severity: Int {
        switch self {
        case .failing: 7
        case .missed: 6
        case .empty: 5
        case .idle: 4
        case .unknown: 3
        case .warm: 2
        case .bypassed: 1
        case .unused: 0
        }
    }
}

/// Why the engine did not attach a tool's store to a job (`cacheToolState`).
enum RigCacheSkip {
    /// The state a skip puts its cell in when it is the latest outcome.
    static func state(_ reason: String) -> RigCacheHealthState {
        switch reason {
        case "no-store-to-read", "busy-exclusive", "shared-store-retired": .missed
        case "store-failed", "probe-failed", "cache-disk-unavailable": .failing
        case "not-installed": .unused
        default: .bypassed
        }
    }

    /// Whether the job wanted the store (it would have read it).
    static func wanted(_ reason: String) -> Bool { [.missed, .failing].contains(state(reason)) }

    static func describe(_ reason: String) -> String {
        switch reason {
        case "no-store-to-read": "no store to read (no trusted job has written one)"
        case "busy-exclusive": "another job held the exclusive store"
        case "shared-store-retired": "the shared store was retired"
        case "store-failed": "the store could not be opened"
        case "probe-failed": "the tool probe failed"
        case "cache-disk-unavailable": "no cache disk"
        case "not-installed": "the tool is not in the image"
        case "user-env": "the job set its own cache variable"
        case "user-mount": "the job mounted its own cache"
        case "label-off": "caching turned off by label"
        case "disabled-by-image": "the image turned it off"
        case "image-prewarmed": "the image ships it warm"
        case "not-selected": "the policy did not select it"
        case "reserved-path": "its path is reserved"
        case "emulated-platform": "an emulated platform"
        default: reason
        }
    }
}

// MARK: - Cells

/// A store behind a cell.
struct RigCacheStoreRef: Identifiable, Equatable, Sendable {
    enum Source: String, Sendable {
        /// An engine store of the workload's scope (`scopes/<scope>/<unit>`).
        case scope
        /// The shared L0 store (`global`) every job reads.
        case shared
        /// A Cuttlefish golden volume (cloned for each trusted job).
        case golden
        /// A generation of the sealed Go store under a job's view.
        case sealed
    }

    var id: String
    var source: Source
    var title: String
    var bytes: UInt64?
    var files: UInt64?
    var lastUsed: Date?
    var created: Date?
    var inUse = false
    var dirty = false
}

/// What the jobs of the window did with one cell's stores.
struct RigCacheAttachTally: Equatable, Sendable {
    enum Outcome: Equatable, Sendable {
        /// Attached an engine store (`shared`: the L0 store) or a golden.
        case attached(shared: Bool)
        case golden(String)
        case skipped(String)
    }

    /// Jobs whose plan or golden list named the column.
    var jobs = 0
    /// Jobs that found a store and attached it.
    var attached = 0
    /// How: as its writer, through a copy-on-write view, bound read-only.
    var readWrite = 0
    var copyOnWrite = 0
    var readOnly = 0
    /// Attached the shared L0 store.
    var shared = 0
    /// Goldens created empty for the job.
    var cold = 0
    var goldenHits = 0
    var seeded = 0
    var skipped: [String: Int] = [:]
    var commits: [String: Int] = [:]
    var lastOutcome: Outcome?
    var lastAt: Date?
    /// Go build: sealed generations under the jobs' views → jobs, and
    /// under the latest job's.
    var lowers: [String: Int] = [:]
    var lastLowers: [String] = []
    /// Go build: what jobs wrote into their own layer.
    var upperBytes: UInt64 = 0
    var upperJobs = 0
    var upperMax: UInt64 = 0
    var harvest: [String: Int] = [:]

    var missed: Int { skipped.filter { RigCacheSkip.wanted($0.key) }.values.reduce(0, +) }
    var wanted: Int { attached + cold + missed }
}

/// The dependency proxy's answers to one client, summed over the window.
struct RigCacheProxyTally: Equatable, Sendable {
    var jobs = 0
    var requests: UInt64 = 0
    var localHits: UInt64 = 0
    var upstream: UInt64 = 0
    var errors: UInt64 = 0

    var localShare: Double? { requests > 0 ? Double(localHits) / Double(requests) : nil }

    mutating func add(_ client: RigCacheAttempt.ProxyClient) {
        jobs += 1
        requests &+= client.requests
        localHits &+= client.localHits
        upstream &+= client.upstream
        errors &+= client.errors
    }
}

struct RigCacheCell: Identifiable, Equatable, Sendable {
    var id: String { "\(workload)/\(kind.rawValue)" }
    var workload: String
    var kind: RigCacheKind
    var state: RigCacheHealthState = .unused
    /// The one number: a size, a job count, an age.
    var headline = ""
    /// Why the state, in a sentence.
    var why = ""
    var stores: [RigCacheStoreRef] = []
    var tally = RigCacheAttachTally()
    var proxy: RigCacheProxyTally?
    var sealedFailures: [String] = []
    /// Running jobs with a store of this column mounted by path now.
    var liveJobs = 0
    /// What the latest job read: the shared store if it attached that,
    /// else the workload's own.
    var bytes: UInt64?
    var lastUsed: Date?
    /// When the janitor's age rule takes the oldest store with content.
    var agesOut: Date?

    var accessibilityLabel: String {
        "\(kind.title): \(state.title)\(headline.isEmpty ? "" : ", \(headline)"). \(why)"
    }
}

// MARK: - Workloads

struct RigCacheWorkload: Identifiable, Equatable, Sendable {
    enum Tier: String, CaseIterable, Sendable {
        case shared, untrusted, trusted, unobserved

        var title: String {
            switch self {
            case .shared: "Shared by every job"
            case .untrusted: "Untrusted jobs"
            case .trusted: "Trusted jobs"
            case .unobserved: "No job seen"
            }
        }

        var detail: String {
            switch self {
            case .shared: "The L0 stores (scope global) every job may read copy-on-write"
            case .untrusted: "Read their scope's stores through copy-on-write views; their writes go with the job"
            case .trusted: "Write their scope's stores and their Cuttlefish golden volumes"
            case .unobserved: "Stores whose jobs this window has no record of"
            }
        }

        var short: String {
            switch self {
            case .shared: "shared"
            case .untrusted: "untrusted"
            case .trusted: "trusted"
            case .unobserved: "stores only"
            }
        }
    }

    enum Source: String, CaseIterable, Sendable {
        case cuttlefish = "Cuttlefish"
        case githubActions = "GitHub Actions"
    }

    var id: String
    var project: String
    var tier: Tier
    var scopes: [String] = []
    var sources: [Source] = []
    /// Jobs recorded in the window, and running now.
    var jobs = 0
    var running = 0
    var lastActivity: Date?
    var cells: [RigCacheKind: RigCacheCell] = [:]
    /// The engine's skips for the workload's scopes since it started, by
    /// reason (it does not count them by tool).
    var engineSkips: [String: Int] = [:]
    var proxy = RigCacheProxyTally()
    var worst: RigCacheHealthState = .unused
    /// Nothing cached, no job in the window, none running.
    var quiet = false

    var title: String { project }

    func cell(_ kind: RigCacheKind) -> RigCacheCell {
        cells[kind] ?? RigCacheCell(workload: id, kind: kind)
    }

    static func id(project: String, tier: Tier) -> String { "\(tier.rawValue):\(project)" }
}

// MARK: - Attention

struct RigCacheAttention: Identifiable, Equatable, Sendable {
    enum Severity: Int, Sendable, Comparable {
        case info, warning, danger
        static func < (lhs: Severity, rhs: Severity) -> Bool { lhs.rawValue < rhs.rawValue }
    }
    var id: String
    var severity: Severity
    var title: String
    var detail: String
    var workload: String?
    var kind: RigCacheKind?
    /// The title for one line of the menu-bar panel.
    var short: String? = nil

    var compactTitle: String { short ?? title }
}

// MARK: - Budget

/// The shared caches against their budget, in the janitor's order.
struct RigCacheBudget: Equatable, Sendable {
    struct Segment: Identifiable, Equatable, Sendable {
        var id: String { "\(scope)/\(unit)" }
        var scope: String
        var unit: String
        var kind: String
        var layer: String?
        var bytes: UInt64
        var lastUsed: Date?
        var inUse: Bool
        var dirty: Bool
        /// When the age rule takes it, used no more.
        var agesOut: Date?
        /// Neither held by a job nor marked dirty: the janitor may take it.
        var evictable: Bool { !inUse && !dirty }
    }

    var usedBytes: UInt64?
    var budgetBytes: UInt64?
    var maxAgeDays: Int?
    var diskFreeBytes: UInt64?
    var diskTotalBytes: UInt64?
    /// Units with content, most recently used first: the janitor takes from
    /// the end.
    var segments: [Segment] = []
    /// The first the janitor would take, least recently used first.
    var next: [Segment] = []
    /// Past the age limit now (the next sweep takes them).
    var dueByAge: [Segment] = []
    var evictions: Int?
    var evictedBytes: UInt64?
    var lastSweep: Date?
    var lastSweepReason: String?
    var skippedDirty: Int?
    /// Change since the oldest sample this process kept.
    var growth: (since: Date, delta: Int64)?

    var utilization: Double? {
        guard let usedBytes, let budgetBytes, budgetBytes > 0 else { return nil }
        return Double(usedBytes) / Double(budgetBytes)
    }

    var overBudget: Bool { (utilization ?? 0) > 1 }

    static func == (lhs: RigCacheBudget, rhs: RigCacheBudget) -> Bool {
        lhs.usedBytes == rhs.usedBytes && lhs.budgetBytes == rhs.budgetBytes && lhs.segments == rhs.segments
            && lhs.next == rhs.next && lhs.dueByAge == rhs.dueByAge && lhs.growth?.since == rhs.growth?.since
            && lhs.growth?.delta == rhs.growth?.delta && lhs.evictions == rhs.evictions
    }
}

// MARK: - Sealed store

struct RigSealedHealth: Equatable, Sendable {
    struct Series: Identifiable, Equatable, Sendable {
        var id: String { "\(key)/\(name)" }
        var key: String
        var goVersion: String?
        var name: String
        var current: String?
        var generations: [String]
        var held: [String]
        var bytes: UInt64?
        var files: UInt64?
        var published: Date?
    }

    struct Seed: Identifiable, Equatable, Sendable {
        var id: String
        var kind: String
        var config: String?
        var series: String?
        var generation: String?
        var status: String
        /// The workload whose job the seed came from (modules seeds).
        var workload: String?
        var bytes: UInt64?
        var cpuSeconds: Double?
        var published: Date?
        var lastUsed: Date?
        var reason: String?
        var failures: Int?
        var retryAt: Date?
    }

    struct Reader: Identifiable, Equatable, Sendable {
        var id: String
        var title: String
        /// "std@gen-000003" → jobs.
        var generations: [String: Int]
        var jobs: Int
        var upperBytes: UInt64
        var harvest: [String: Int]
    }

    var mode: String
    var whyNot: String?
    var usedBytes: UInt64?
    var maxBytes: UInt64?
    var heldBytes: UInt64?
    var queued: Int
    var running: String?
    var toolchains: [RigSealedFacts.Toolchain]
    var series: [Series]
    var seeds: [Seed]
    var readers: [Reader]
    /// Views over the store since the engine started.
    var views: [String: Int]
    var harvest: [String: Int]
}

// MARK: - Growth

/// Cache sizes as this process saw them: one sample per five minutes, a day
/// at most, in memory only.
struct RigCacheGrowth: Equatable, Sendable {
    struct Sample: Equatable, Sendable {
        var at: Date
        var total: UInt64
        /// "scope/unit" → bytes, units with content only.
        var units: [String: UInt64]
    }

    static let interval: TimeInterval = 300
    static let limit = 288

    var samples: [Sample] = []

    mutating func record(_ report: RigCacheReport, at date: Date) {
        if let last = samples.last, date.timeIntervalSince(last.at) < Self.interval, date >= last.at { return }
        var units: [String: UInt64] = [:]
        for unit in report.units ?? [] where unit.bytes > 0 { units["\(unit.scope)/\(unit.unit)"] = unit.bytes }
        let total = report.totals?.totalBytes ?? units.values.reduce(0, &+)
        samples.append(Sample(at: date, total: total, units: units))
        if samples.count > Self.limit { samples.removeFirst(samples.count - Self.limit) }
    }

    /// The change in `keys`' bytes (all units when nil) from the oldest
    /// sample to `current`, when the samples span at least `minimum`.
    func delta(keys: [String]?, current: UInt64, now: Date, minimum: TimeInterval = 600) -> (
        since: Date, delta: Int64
    )? {
        guard let first = samples.first, now.timeIntervalSince(first.at) >= minimum else { return nil }
        let before = keys.map { $0.reduce(UInt64(0)) { $0 &+ (first.units[$1] ?? 0) } } ?? first.total
        return (first.at, Int64(clamping: current) - Int64(clamping: before))
    }

    /// Bytes of `keys` (all when nil) at each sample, oldest first.
    func series(keys: [String]?) -> [(Date, UInt64)] {
        samples.map { sample in
            (sample.at, keys.map { $0.reduce(UInt64(0)) { $0 &+ (sample.units[$1] ?? 0) } } ?? sample.total)
        }
    }
}

// MARK: - Names

/// Which project a scope belongs to. A scope is `cf-<project>-<12 hex>` for
/// a Cuttlefish job and `cf-gha-<owner>-<repo>-<12 hex>` for an older
/// GitHub Actions one; the agent's records name it outright.
struct RigCacheNames: Sendable {
    var known: Set<String> = []
    var byScope: [String: String] = [:]

    static func parse(_ scope: String) -> (base: String, githubActions: Bool) {
        guard scope.hasPrefix("cf-") else { return (scope, false) }
        var base = String(scope.dropFirst(3))
        if let range = base.range(of: "-[0-9a-f]{12}$", options: .regularExpression) { base.removeSubrange(range) }
        if base.hasPrefix("gha-") { return (String(base.dropFirst(4)), true) }
        return (base.isEmpty ? scope : base, false)
    }

    func project(_ scope: String) -> String {
        if let named = byScope[scope] { return named }
        let (base, githubActions) = Self.parse(scope)
        guard githubActions else { return base }
        // `owner-repo`: the longest known project it ends with.
        return known.filter { base == $0 || base.hasSuffix("-" + $0) }.max { $0.count < $1.count } ?? base
    }

    func isGitHubActions(_ scope: String) -> Bool { Self.parse(scope).githubActions }
}

// MARK: - Report

struct RigCacheHealthInput: Sendable {
    var report: RigCacheReport?
    var disk: RigDiskUsage?
    var containers: [RigContainer]?
    var history: RigCacheHistoryWindow?
    var historyError: String?
    var metrics: RigEngineMetrics?
    var growth = RigCacheGrowth()
    var now: Date
}

/// What a cache health report was built from, but the clock: two equal
/// keys build the same report at the same time. The listing is kept
/// without its status lines and creation times ("Up 3 minutes" changes
/// every minute), which `RigCacheHealth.make` does not read; a change to
/// what it reads of a container belongs here too.
struct RigCacheHealthKey: Equatable {
    var report: RigCacheReport?
    var disk: RigDiskUsage?
    var listing: [RigContainer]?
    var history: RigCacheHistoryWindow?
    var historyError: String?
    var metrics: RigEngineMetrics?
    var growth: RigCacheGrowth
    var readsHistory: Bool

    init(_ input: RigCacheHealthInput, readsHistory: Bool) {
        report = input.report
        disk = input.disk
        listing = input.containers?.map {
            var container = $0
            container.status = ""
            container.created = 0
            return container
        }
        history = input.history
        historyError = input.historyError
        metrics = input.metrics
        growth = input.growth
        self.readsHistory = readsHistory
    }
}

struct RigCacheHealthReport: Equatable, Sendable {
    struct Group: Identifiable, Equatable, Sendable {
        var id: String { tier.rawValue }
        var tier: RigCacheWorkload.Tier
        var rows: [RigCacheWorkload]
    }

    var columns: [RigCacheKind] = []
    var groups: [Group] = []
    /// Workloads with nothing cached and no job seen, folded away.
    var quiet: [RigCacheWorkload] = []
    var counts: [RigCacheHealthState: Int] = [:]
    var attention: [RigCacheAttention] = []
    var jobs = 0
    var unreadablePlans = 0
    var history: HistoryStatus = .notRead
    var budget = RigCacheBudget()
    var sealed: RigSealedHealth?
    /// Nothing to show yet (no cache report).
    var empty = true

    enum HistoryStatus: Equatable, Sendable {
        case notRead
        case off
        case unavailable(String)
        /// Read; complete from `coveredFrom` when a backfill began inside
        /// the window.
        case read(coveredFrom: Date?, gap: Bool)
    }

    var workloads: [RigCacheWorkload] { groups.flatMap(\.rows) + quiet }

    func workload(_ id: String) -> RigCacheWorkload? { workloads.first { $0.id == id } }

    /// The summary line's states, worst first, with their cell counts.
    var summary: [(state: RigCacheHealthState, count: Int)] {
        RigCacheHealthState.allCases.filter { ![.unused].contains($0) }
            .compactMap { state in counts[state].flatMap { $0 > 0 ? (state, $0) : nil } }
            .sorted { $0.state.severity > $1.state.severity }
    }
}

enum RigCacheHealth {
    /// Content no job has used for this long is idle.
    static let idleAfter: TimeInterval = 7 * 86_400
    static let window = RigCacheHistoryWindow.span
    static let sharedProject = "global"

    static func names(_ input: RigCacheHealthInput) -> RigCacheNames {
        var names = RigCacheNames()
        for attempt in input.history?.attempts ?? [] {
            if let project = attempt.project {
                names.known.insert(project)
                if let scope = attempt.scope { names.byScope[scope] = project }
            }
        }
        for volume in input.disk?.volumes ?? [] {
            if let project = volume.labels?["cuttle.project"], !project.isEmpty { names.known.insert(project) }
        }
        var scopes = Set((input.report?.units ?? []).map(\.scope))
        scopes.formUnion((input.containers ?? []).compactMap(\.cacheScope))
        for scope in scopes {
            let (base, githubActions) = RigCacheNames.parse(scope)
            if !githubActions, scope.hasPrefix("cf-") { names.known.insert(base) }
        }
        return names
    }

    static func tier(_ trust: String?) -> RigCacheWorkload.Tier? {
        switch trust {
        case "trusted": .trusted
        case "untrusted", "readonly": .untrusted
        default: nil
        }
    }

    /// One job's outcome for each column: attached beats a skip, a miss
    /// beats a bypass, a bypass beats a missing tool.
    struct KindOutcome: Equatable, Sendable {
        var outcome: RigCacheAttachTally.Outcome
        var access: String?
        var lowers: [String] = []
        var upperBytes: UInt64?
        var harvest: String?
        var commit: String?

        var wanted: Bool {
            switch outcome {
            case .attached: true
            case .golden: true
            case .skipped(let reason): RigCacheSkip.wanted(reason)
            }
        }

        var found: Bool {
            switch outcome {
            case .attached: true
            case .golden(let golden): golden != "cold"
            case .skipped: false
            }
        }
    }

    static func outcomes(_ attempt: RigCacheAttempt) -> [RigCacheKind: KindOutcome] {
        var out: [RigCacheKind: KindOutcome] = [:]
        func rank(_ outcome: RigCacheAttachTally.Outcome) -> Int {
            switch outcome {
            case .attached, .golden: 9
            case .skipped(let reason): RigCacheSkip.state(reason).severity
            }
        }
        for tool in attempt.tools {
            guard let kind = RigCacheKind.engine(tool.kind) else { continue }
            let outcome: RigCacheAttachTally.Outcome =
                tool.attached ? .attached(shared: tool.scope == "global") : .skipped(tool.reason ?? "unknown")
            var next = KindOutcome(
                outcome: outcome, access: tool.access, lowers: tool.lowers, upperBytes: tool.upperBytes,
                harvest: tool.harvest)
            if let existing = out[kind] {
                if rank(existing.outcome) >= rank(outcome) { continue }
                if existing.upperBytes != nil, next.upperBytes == nil { next.upperBytes = existing.upperBytes }
            }
            out[kind] = next
        }
        for store in attempt.stores {
            let kind = RigCacheKind.golden(ecosystem: store.ecosystem, path: store.mountPath)
            if let existing = out[kind], case .attached = existing.outcome { continue }
            if let existing = out[kind], case .golden(let golden) = existing.outcome, golden != "cold" { continue }
            out[kind] = KindOutcome(outcome: .golden(store.golden), commit: store.commit)
        }
        return out
    }

    // MARK: Build

    static func make(_ input: RigCacheHealthInput) -> RigCacheHealthReport {
        var result = RigCacheHealthReport()
        result.empty = input.report == nil && input.history == nil
        let names = names(input)
        let now = input.now
        var rows: [String: RigCacheWorkload] = [:]

        func touch(_ project: String, _ tier: RigCacheWorkload.Tier) -> String {
            let id = RigCacheWorkload.id(project: project, tier: tier)
            if rows[id] == nil { rows[id] = RigCacheWorkload(id: id, project: project, tier: tier) }
            return id
        }
        func addScope(_ id: String, _ scope: String) {
            if !(rows[id]?.scopes.contains(scope) ?? true) { rows[id]?.scopes.append(scope) }
        }
        func addSource(_ id: String, _ source: RigCacheWorkload.Source) {
            if !(rows[id]?.sources.contains(source) ?? true) { rows[id]?.sources.append(source) }
        }
        func withCell(_ id: String, _ kind: RigCacheKind, _ body: (inout RigCacheCell) -> Void) {
            var cell = rows[id]?.cells[kind] ?? RigCacheCell(workload: id, kind: kind)
            body(&cell)
            rows[id]?.cells[kind] = cell
        }
        /// Scopes each row's jobs were seen using (records, the listing).
        var observed: [String: Set<String>] = [:]
        /// The rows a scope's stores and counters belong to: its project's
        /// rows that saw it used, or that saw no scope at all (a trusted
        /// job's record names none). A scope none of them used is the
        /// project's, under "no job seen".
        func rowsFor(scope: String, project: String) -> [String] {
            let matching = rows.values.filter { row in
                row.project == project && row.tier != .shared && row.tier != .unobserved
                    && (observed[row.id]?.contains(scope) ?? true)
            }
            .map(\.id).sorted()
            return matching.isEmpty ? [touch(project, .unobserved)] : matching
        }

        // 1. The agent's per-job records.
        switch (input.history, input.historyError) {
        case (let window?, _): result.history = .read(coveredFrom: window.coveredFrom(now: now), gap: window.gap)
        case (nil, let error?): result.history = .unavailable(error)
        default: break
        }
        let floor = now.addingTimeInterval(-window)
        for attempt in input.history?.attempts ?? []
        where attempt.at >= floor && attempt.at <= now.addingTimeInterval(60) {
            guard let tier = tier(attempt.trust) else {
                result.unreadablePlans += 1
                continue
            }
            let project = attempt.project ?? attempt.scope.map(names.project) ?? "unattributed"
            let id = touch(project, tier)
            result.jobs += 1
            rows[id]?.jobs += 1
            let previous = rows[id]?.lastActivity ?? attempt.at
            rows[id]?.lastActivity = max(previous, attempt.at)
            if let scope = attempt.scope {
                addScope(id, scope)
                observed[id, default: []].insert(scope)
            }
            addSource(id, .cuttlefish)
            for (kind, outcome) in outcomes(attempt) {
                withCell(id, kind) { cell in
                    var tally = cell.tally
                    tally.jobs += 1
                    switch outcome.outcome {
                    case .attached(let shared):
                        tally.attached += 1
                        if shared { tally.shared += 1 }
                        switch outcome.access ?? "" {
                        case "copy-on-write": tally.copyOnWrite += 1
                        case "read-only": tally.readOnly += 1
                        default: tally.readWrite += 1
                        }
                    case .golden(let golden):
                        switch golden {
                        case "cold": tally.cold += 1
                        case "seeded":
                            tally.seeded += 1
                            tally.attached += 1
                            tally.readWrite += 1
                        default:
                            tally.goldenHits += 1
                            tally.attached += 1
                            tally.readWrite += 1
                        }
                        if let commit = outcome.commit { tally.commits[commit, default: 0] += 1 }
                    case .skipped(let reason):
                        tally.skipped[reason, default: 0] += 1
                    }
                    if tally.lastAt.map({ attempt.at >= $0 }) ?? true {
                        tally.lastAt = attempt.at
                        tally.lastOutcome = outcome.outcome
                        tally.lastLowers = outcome.lowers.map(Self.generation)
                    }
                    for lower in outcome.lowers { tally.lowers[Self.generation(lower), default: 0] += 1 }
                    if let upper = outcome.upperBytes, upper > 0 {
                        tally.upperBytes &+= upper
                        tally.upperJobs += 1
                        tally.upperMax = max(tally.upperMax, upper)
                    }
                    if let harvest = outcome.harvest { tally.harvest[harvest, default: 0] += 1 }
                    cell.tally = tally
                }
            }
            if let proxy = attempt.proxy {
                rows[id]?.proxy.jobs += 1
                rows[id]?.proxy.requests &+= proxy.requests
                rows[id]?.proxy.localHits &+= proxy.localHits
                for client in proxy.clients where client.requests > 0 {
                    guard let kind = RigCacheKind.allCases.first(where: { $0.proxyClient == client.client }) else {
                        continue
                    }
                    withCell(id, kind) { cell in
                        var tally = cell.proxy ?? RigCacheProxyTally()
                        tally.add(client)
                        cell.proxy = tally
                    }
                }
            }
        }

        // 2. Running jobs (the listing) and their path mounts (`/system/df`).
        let defaultTier = tier(input.report?.policy?.defaultTrust) ?? .untrusted
        for container in input.containers ?? [] where container.isRunning {
            guard let scope = container.cacheScope else { continue }
            let id = touch(names.project(scope), tier(container.trustLabel) ?? defaultTier)
            rows[id]?.running += 1
            addScope(id, scope)
            observed[id, default: []].insert(scope)
            let owner = container.labels["cuttle.owner"] ?? ""
            addSource(
                id, owner.contains("gha-runner-pool") || names.isGitHubActions(scope) ? .githubActions : .cuttlefish)
        }
        for container in input.disk?.containers ?? [] where container.state == nil || container.state == "running" {
            guard let scope = container.labels?["io.micropod.cache.scope"], !scope.isEmpty else { continue }
            let id = RigCacheWorkload.id(
                project: names.project(scope),
                tier: tier(container.labels?["io.micropod.cache.trust"]) ?? defaultTier)
            guard rows[id] != nil else { continue }
            let prefix = "micropod-cache-\(scope)-"
            let kinds = Set(
                (container.mounts ?? []).compactMap { mount -> RigCacheKind? in
                    guard let name = mount.name, name.hasPrefix(prefix) else { return nil }
                    return RigCacheKind.engine(String(name.dropFirst(prefix.count)))
                })
            for kind in kinds { withCell(id, kind) { $0.liveJobs += 1 } }
        }

        // 3. Cuttlefish golden volumes.
        for volume in input.disk?.volumes ?? [] {
            guard let labels = volume.labels, labels["cuttle.kind"] == "cache", let name = volume.name else { continue }
            let project = labels["cuttle.project"].flatMap { $0.isEmpty ? nil : $0 } ?? "unattributed"
            let id = touch(project, labels["cuttle.trust"] == "untrusted" ? .untrusted : .trusted)
            addSource(id, .cuttlefish)
            let kind = RigCacheKind.golden(ecosystem: labels["cuttle.ecosystem"], path: labels["cuttle.path"])
            let what = [labels["cuttle.scope"], labels["cuttle.ecosystem"] ?? labels["cuttle.path"]]
                .compactMap { $0 }.joined(separator: " ")
            withCell(id, kind) { cell in
                cell.stores.append(
                    RigCacheStoreRef(
                        id: name, source: .golden, title: "golden \(what.isEmpty ? name : what)",
                        bytes: volume.usage?.size.flatMap { $0 >= 0 ? UInt64($0) : nil },
                        created: volume.createdAt.flatMap { CICacheTelemetry.date($0) },
                        inUse: (volume.usage?.refCount ?? 0) > 0))
            }
        }

        // 4. The engine's stores: the shared L0 ones, then each scope's.
        let units = input.report?.units ?? []
        let sharedUnits = units.filter { $0.scope == "global" }
        if !sharedUnits.isEmpty {
            let id = touch(sharedProject, .shared)
            addScope(id, "global")
        }
        for unit in units {
            guard let kind = RigCacheKind.engine(unit.kind) else { continue }
            let store = RigCacheStoreRef(
                id: "\(unit.scope)/\(unit.unit)", source: unit.scope == "global" ? .shared : .scope,
                title: "\(unit.scope)/\(unit.unit)", bytes: unit.bytes, files: unit.files,
                lastUsed: unit.lastUsedUnix.flatMap { $0 > 0 ? Date(timeIntervalSince1970: TimeInterval($0)) : nil },
                inUse: unit.inUse ?? false, dirty: unit.dirty ?? false)
            if unit.scope == "global" {
                withCell(RigCacheWorkload.id(project: sharedProject, tier: .shared), kind) { $0.stores.append(store) }
                continue
            }
            for id in rowsFor(scope: unit.scope, project: names.project(unit.scope)) {
                addScope(id, unit.scope)
                withCell(id, kind) { $0.stores.append(store) }
            }
        }
        // A job that attached the shared store read it: its cell shows it.
        let sharedStores = Dictionary(grouping: sharedUnits, by: { RigCacheKind.engine($0.kind) })
        for id in Array(rows.keys) where rows[id]?.tier != .shared {
            for (kind, cell) in rows[id]?.cells ?? [:] where cell.tally.shared > 0 {
                let stores = (sharedStores[kind] ?? []).map { unit in
                    RigCacheStoreRef(
                        id: "global/\(unit.unit)", source: .shared, title: "global/\(unit.unit) (shared)",
                        bytes: unit.bytes, files: unit.files,
                        lastUsed: unit.lastUsedUnix.flatMap {
                            $0 > 0 ? Date(timeIntervalSince1970: TimeInterval($0)) : nil
                        }, inUse: unit.inUse ?? false, dirty: unit.dirty ?? false)
                }
                withCell(id, kind) { $0.stores += stores }
            }
        }
        // The engine counts every attach of a shared store; the agent's
        // records say which workloads, so the shared row counts its jobs.
        let sharedID = RigCacheWorkload.id(project: sharedProject, tier: .shared)
        if rows[sharedID] != nil {
            for row in rows.values where row.tier != .shared {
                rows[sharedID]?.jobs += row.cells.values.map(\.tally.shared).max() ?? 0
                for (kind, cell) in row.cells where cell.tally.shared > 0 {
                    withCell(sharedID, kind) { shared in
                        shared.tally.jobs += cell.tally.shared
                        shared.tally.attached += cell.tally.shared
                        shared.tally.shared += cell.tally.shared
                        if let at = cell.tally.lastAt, shared.tally.lastAt.map({ at > $0 }) ?? true {
                            shared.tally.lastAt = at
                            shared.tally.lastOutcome = .attached(shared: true)
                        }
                    }
                }
            }
        }

        // The sealed generations the latest Go job's view stacked under its
        // scope's store: a generation's size is its series' published
        // batches up to it (each one is layered over the earlier ones).
        let sealedSizes = Self.sealedGenerationSizes(input.report?.sealed)
        for id in Array(rows.keys) {
            guard let cell = rows[id]?.cells[.goBuild], !cell.tally.lastLowers.isEmpty else { continue }
            withCell(id, .goBuild) { cell in
                cell.stores += cell.tally.lastLowers.map { generation in
                    RigCacheStoreRef(
                        id: "sealed/\(generation)", source: .sealed, title: "sealed \(generation)",
                        bytes: sealedSizes[generation], lastUsed: cell.tally.lastAt)
                }
            }
        }

        // 5. Sealed seeds that failed, and the engine's skips by scope.
        for key in input.report?.sealed?.keys ?? [] {
            for batch in key.batches ?? [] where batch.status == "failed" {
                let project = batch.scope.map(names.project)
                let what = [batch.kind, batch.config].compactMap { $0 }.joined(separator: " ")
                let line =
                    "\(what.isEmpty ? "seed" : what) seed failed: \(batch.reason ?? "unknown reason")"
                    + (batch.failures.map { " · \($0) tries" } ?? "")
                guard let project, let scope = batch.scope else { continue }
                for id in rowsFor(scope: scope, project: project) {
                    addScope(id, scope)
                    withCell(id, .goBuild) { $0.sealedFailures.append(line) }
                }
            }
        }
        for (scope, reasons) in input.report?.metrics?.skipByScope ?? [:] {
            for id in rowsFor(scope: scope, project: names.project(scope)) {
                addScope(id, scope)
                for (reason, count) in reasons { rows[id]?.engineSkips[reason, default: 0] += count }
            }
        }

        // 6. Classify.
        let maxAge = input.report?.budget?.maxAgeDays ?? input.report?.policy?.maxAgeDays
        for id in Array(rows.keys) {
            guard var row = rows[id] else { continue }
            for kind in Array(row.cells.keys) {
                guard var cell = row.cells[kind] else { continue }
                classify(&cell, now: now, maxAgeDays: maxAge)
                row.cells[kind] = cell
            }
            row.scopes.sort()
            row.worst = row.cells.values.map(\.state).max { $0.severity < $1.severity } ?? .unused
            let holds = row.cells.values.contains { ($0.bytes ?? 0) > 0 }
            row.quiet =
                row.tier != .shared && row.jobs == 0 && row.running == 0 && !holds
                && !row.cells.values.contains { $0.state == .failing } && row.engineSkips.isEmpty
            rows[id] = row
        }

        // 7. Columns, groups, counts.
        let all = Array(rows.values)
        result.columns = RigCacheKind.allCases.filter { kind in
            all.contains { row in !row.quiet && ![.unused].contains(row.cell(kind).state) }
        }
        for tier in RigCacheWorkload.Tier.allCases {
            let members = all.filter { $0.tier == tier && !$0.quiet }.sorted(by: order)
            if !members.isEmpty { result.groups.append(.init(tier: tier, rows: members)) }
        }
        result.quiet = all.filter(\.quiet).sorted {
            $0.project.localizedStandardCompare($1.project) == .orderedAscending
        }
        for row in all where !row.quiet {
            for kind in result.columns { result.counts[row.cell(kind).state, default: 0] += 1 }
        }

        result.budget = budget(input)
        result.sealed = sealed(input, names: names, rows: rows)
        result.attention = attention(result, input: input)
        return result
    }

    /// Busy workloads first, then the latest active, then by name.
    private static func order(_ lhs: RigCacheWorkload, _ rhs: RigCacheWorkload) -> Bool {
        if lhs.running != rhs.running { return lhs.running > rhs.running }
        if lhs.jobs != rhs.jobs { return lhs.jobs > rhs.jobs }
        let left = lhs.lastActivity ?? lhs.cells.values.compactMap(\.lastUsed).max() ?? .distantPast
        let right = rhs.lastActivity ?? rhs.cells.values.compactMap(\.lastUsed).max() ?? .distantPast
        if left != right { return left > right }
        return lhs.project.localizedStandardCompare(rhs.project) == .orderedAscending
    }

    /// A cell's size in at most four digits: "596 MB", "1.1 GB", "33 KB".
    static func compactBytes(_ value: UInt64) -> String {
        guard value > 0 else { return "0 B" }
        let units = ["B", "KB", "MB", "GB", "TB"]
        var amount = Double(value)
        var index = 0
        while amount >= 1000, index < units.count - 1 {
            amount /= 1000
            index += 1
        }
        let digits = amount >= 10 || index == 0 ? String(format: "%.0f", amount) : String(format: "%.1f", amount)
        return "\(digits.hasSuffix(".0") ? String(digits.dropLast(2)) : digits) \(units[index])"
    }

    /// "10 h", "3 d", "5 m": the largest unit only.
    static func shortAgo(_ date: Date?, now: Date) -> String {
        guard let date else { return "never" }
        let seconds = max(0, now.timeIntervalSince(date))
        if seconds < 60 { return "now" }
        if seconds < 3600 { return "\(Int(seconds / 60)) m ago" }
        if seconds < 86_400 { return "\(Int(seconds / 3600)) h ago" }
        return "\(Int(seconds / 86_400)) d ago"
    }

    /// "std@gen-000003" → bytes: the series' published batches up to and
    /// including that generation.
    static func sealedGenerationSizes(_ sealed: RigCacheReport.Sealed?) -> [String: UInt64] {
        var sizes: [String: UInt64] = [:]
        for key in sealed?.keys ?? [] {
            let batches = (key.batches ?? []).filter { $0.status == "published" }
            var generations = Set<String>()
            for batch in batches {
                if let series = batch.series, let gen = batch.gen { generations.insert("\(series)@\(gen)") }
            }
            for (name, series) in key.series ?? [:] {
                if let current = series.current { generations.insert("\(name)@\(current)") }
            }
            for generation in generations {
                let parts = generation.split(separator: "@", maxSplits: 1).map(String.init)
                guard parts.count == 2 else { continue }
                let total = batches.filter { $0.series == parts[0] && ($0.gen ?? "") <= parts[1] }
                    .reduce(UInt64(0)) { $0 &+ ($1.bytes ?? 0) }
                if total > 0 {
                    sizes[generation] = total
                } else if let series = key.series?[parts[0]], series.current == parts[1], let bytes = series.bytes {
                    sizes[generation] = bytes
                }
            }
        }
        return sizes
    }

    /// `sealed:9bbd1b0ecc87/std@gen-000003` → `std@gen-000003`.
    static func generation(_ lower: String) -> String {
        lower.split(separator: "/", maxSplits: 1).last.map(String.init) ?? lower
    }

    // MARK: Classification

    /// A cell's state from its latest job and its stores now.
    static func classify(_ cell: inout RigCacheCell, now: Date, maxAgeDays: Int?) {
        let tally = cell.tally
        // What the latest job read: the shared store if it attached that.
        var stores = cell.stores
        if case .attached(let shared)? = tally.lastOutcome {
            let matching = stores.filter { ($0.source == .shared) == shared }
            if !matching.isEmpty { stores = matching }
        } else if case .golden? = tally.lastOutcome {
            let goldens = stores.filter { $0.source == .golden }
            if !goldens.isEmpty { stores = goldens }
        }
        let sizes = stores.map(\.bytes)
        let bytes: UInt64? =
            sizes.contains(nil) && !sizes.contains { ($0 ?? 0) > 0 } ? nil : sizes.compactMap { $0 }.reduce(0, &+)
        cell.bytes = stores.isEmpty ? nil : bytes
        cell.lastUsed = ([tally.lastAt] + stores.map(\.lastUsed)).compactMap { $0 }.max()
        // Only the engine's stores are the shared-cache janitor's: the
        // sealed store and Cuttlefish goldens have their own lifecycles.
        if let maxAgeDays, maxAgeDays > 0,
            let oldest = stores.filter({ [.scope, .shared].contains($0.source) && ($0.bytes ?? 0) > 0 })
                .compactMap(\.lastUsed).min()
        {
            cell.agesOut = oldest.addingTimeInterval(TimeInterval(maxAgeDays) * 86_400)
        }

        if !cell.sealedFailures.isEmpty {
            cell.state = .failing
            cell.headline = "\(cell.sealedFailures.count) failed"
            cell.why = cell.sealedFailures[0]
            return
        }
        if case .skipped(let reason)? = tally.lastOutcome {
            let state = RigCacheSkip.state(reason)
            if state == .unused {
                // The job's image lacks the tool: a store beside it is not
                // this workload's to use.
                cell.state = .unused
                cell.headline = ""
                cell.why =
                    "The latest job's image does not have the tool"
                    + (bytes.map { $0 > 0 ? "; a store of \(RigFormat.bytes($0)) sits unused beside it." : "." } ?? ".")
                return
            }
            if state != .unused {
                cell.state = state
                switch state {
                case .missed:
                    let count = tally.skipped[reason] ?? 0
                    cell.headline = "\(count) job\(count == 1 ? "" : "s")"
                    cell.why =
                        "The latest job skipped it: \(RigCacheSkip.describe(reason)). \(count) of \(tally.jobs) jobs in the window did."
                case .failing:
                    cell.headline = "\(tally.skipped[reason] ?? 0) failed"
                    cell.why = "The latest job could not attach it: \(RigCacheSkip.describe(reason))."
                default:
                    cell.headline = ["label-off", "disabled-by-image"].contains(reason) ? "off" : "own"
                    cell.why = "The latest job did not use the rig's store: \(RigCacheSkip.describe(reason))."
                }
                return
            }
        }
        if case .golden("cold")? = tally.lastOutcome, (bytes ?? 0) == 0 {
            cell.state = .empty
            cell.headline = "0 B"
            cell.why = "The latest job's golden was created empty (cold)."
            return
        }
        guard !stores.isEmpty else {
            cell.state = .unused
            cell.headline = ""
            cell.why =
                tally.jobs > 0
                ? "Jobs ran without it: \(tally.skipped.keys.sorted().map(RigCacheSkip.describe).joined(separator: "; "))."
                : "No store and no job asked for one."
            return
        }
        guard let bytes else {
            cell.state = .unknown
            cell.headline = "—"
            cell.why = "The size of its store is not read yet (/system/df)."
            return
        }
        if bytes == 0 {
            cell.state = .empty
            cell.headline = "0 B"
            cell.why =
                tally.attached > 0
                ? "\(tally.attached) job\(tally.attached == 1 ? "" : "s") attached it; it holds nothing."
                : "Its store exists and holds nothing."
            return
        }
        if let last = cell.lastUsed, now.timeIntervalSince(last) >= idleAfter {
            cell.state = .idle
            cell.headline = "\(Int(now.timeIntervalSince(last) / 86_400)) d"
            cell.why = "Holds \(RigFormat.bytes(bytes)); no job has used it since \(RigFormat.clock(last))."
            return
        }
        cell.state = .warm
        cell.headline = RigCacheHealth.compactBytes(bytes)
        cell.why =
            tally.attached > 0
            ? "Holds \(RigFormat.bytes(bytes)); \(tally.attached) of \(tally.jobs) jobs in the window attached it."
            : "Holds \(RigFormat.bytes(bytes))\(cell.lastUsed.map { "; last used \(RigFormat.ago($0, now: now))" } ?? "")."
    }

    // MARK: Budget

    static func budget(_ input: RigCacheHealthInput) -> RigCacheBudget {
        guard let report = input.report else { return RigCacheBudget() }
        var budget = RigCacheBudget()
        budget.usedBytes = report.totals?.totalBytes
        budget.budgetBytes = report.budget?.maxBytes ?? report.policy?.maxBytes
        budget.maxAgeDays = report.budget?.maxAgeDays ?? report.policy?.maxAgeDays
        budget.diskFreeBytes = report.cacheDisk?.freeBytes
        budget.diskTotalBytes = report.cacheDisk?.sizeBytes
        let maxAge = budget.maxAgeDays.flatMap { $0 > 0 ? TimeInterval($0) * 86_400 : nil }
        budget.segments = (report.units ?? []).filter { $0.bytes > 0 }.map { unit in
            let last = unit.lastUsedUnix.flatMap { $0 > 0 ? Date(timeIntervalSince1970: TimeInterval($0)) : nil }
            return RigCacheBudget.Segment(
                scope: unit.scope, unit: unit.unit, kind: unit.kind, layer: unit.layer, bytes: unit.bytes,
                lastUsed: last, inUse: unit.inUse ?? false, dirty: unit.dirty ?? false,
                agesOut: maxAge.flatMap { age in last.map { $0.addingTimeInterval(age) } })
        }
        .sorted { ($0.lastUsed ?? .distantPast) > ($1.lastUsed ?? .distantPast) }
        // The janitor's order: least recently used first, skipping held and
        // dirty units (`pruneCaches`).
        let lru = budget.segments.reversed().filter(\.evictable)
        budget.next = Array(lru.prefix(3))
        budget.dueByAge = lru.filter { ($0.agesOut ?? .distantFuture) <= input.now }
        budget.evictions = report.evictions?.evictions
        budget.evictedBytes = report.evictions?.evictedBytes
        budget.lastSweep = report.evictions?.lastSweepUnix.flatMap {
            $0 > 0 ? Date(timeIntervalSince1970: TimeInterval($0)) : nil
        }
        budget.lastSweepReason = report.evictions?.lastSweepReason
        budget.skippedDirty = report.metrics?.pruneSkippedDirty ?? input.metrics?.cachePruneSkippedDirty
        if let used = budget.usedBytes { budget.growth = input.growth.delta(keys: nil, current: used, now: input.now) }
        return budget
    }

    // MARK: Sealed

    static func sealed(_ input: RigCacheHealthInput, names: RigCacheNames, rows: [String: RigCacheWorkload])
        -> RigSealedHealth?
    {
        guard let report = input.report?.sealed else { return nil }
        let facts = RigCacheFacts.sealed(from: report)
        var series: [RigSealedHealth.Series] = []
        var seeds: [RigSealedHealth.Seed] = []
        func date(_ unix: Int64?) -> Date? {
            unix.flatMap { $0 > 0 ? Date(timeIntervalSince1970: TimeInterval($0)) : nil }
        }
        for key in report.keys ?? [] {
            for (name, entry) in (key.series ?? [:]).sorted(by: { $0.key > $1.key }) {
                series.append(
                    .init(
                        key: String(key.key.prefix(12)), goVersion: key.goVersion, name: name, current: entry.current,
                        generations: entry.generations ?? entry.current.map { [$0] } ?? [], held: entry.held ?? [],
                        bytes: entry.bytes, files: entry.files, published: date(entry.published)))
            }
            for batch in key.batches ?? [] {
                seeds.append(
                    .init(
                        id: batch.id, kind: batch.kind ?? "seed", config: batch.config, series: batch.series,
                        generation: batch.gen, status: batch.status ?? "unknown",
                        workload: batch.scope.map(names.project), bytes: batch.bytes, cpuSeconds: batch.cpuSeconds,
                        published: date(batch.published), lastUsed: date(batch.lastUsed), reason: batch.reason,
                        failures: batch.failures, retryAt: date(batch.failedUntil)))
            }
        }
        seeds.sort { lhs, rhs in
            if (lhs.status == "failed") != (rhs.status == "failed") { return lhs.status == "failed" }
            return (lhs.published ?? .distantPast) > (rhs.published ?? .distantPast)
        }
        let readers: [RigSealedHealth.Reader] = rows.values.compactMap { row in
            let tally = row.cell(.goBuild).tally
            guard !tally.lowers.isEmpty else { return nil }
            return .init(
                id: row.id, title: "\(row.project) · \(row.tier.short)", generations: tally.lowers,
                jobs: tally.lowers.values.max() ?? 0, upperBytes: tally.upperBytes, harvest: tally.harvest)
        }
        .sorted { $0.jobs > $1.jobs }
        return RigSealedHealth(
            mode: facts.mode, whyNot: facts.whyNot, usedBytes: facts.usedBytes, maxBytes: facts.maxBytes,
            heldBytes: facts.heldBytes, queued: facts.queued, running: facts.running, toolchains: facts.toolchains,
            series: series, seeds: seeds, readers: readers, views: input.metrics?.cacheSealedViewsTotal ?? [:],
            harvest: input.metrics?.cacheSealedHarvestTotal ?? [:])
    }

    // MARK: Attention

    static func attention(_ result: RigCacheHealthReport, input: RigCacheHealthInput) -> [RigCacheAttention] {
        var items: [RigCacheAttention] = []
        let rows = result.groups.flatMap(\.rows)
        let budget = result.budget

        for seed in result.sealed?.seeds ?? [] where seed.status == "failed" {
            items.append(
                .init(
                    id: "seed:\(seed.id)", severity: .danger,
                    title:
                        "Sealed Go seed failing\(seed.workload.map { " for \($0)" } ?? ""): \(seed.reason ?? "unknown reason")",
                    detail: [
                        [seed.kind, seed.config].compactMap { $0 }.joined(separator: " "),
                        seed.failures.map { "\($0) tries" },
                        seed.retryAt.map { "next try after \(RigFormat.clock($0))" },
                    ].compactMap { $0 }.joined(separator: " · "),
                    workload: nil, kind: .goBuild,
                    short:
                        "Seed failing: \(seed.workload ?? [seed.kind, seed.config].compactMap { $0 }.joined(separator: " "))"
                ))
        }
        if let utilization = budget.utilization, utilization >= 0.8 {
            items.append(
                .init(
                    id: "budget", severity: utilization >= 0.95 ? .danger : .warning,
                    title:
                        "Shared caches at \(Int(utilization * 100))% of the \(RigFormat.bytes(budget.budgetBytes)) budget",
                    detail: budget.next.first.map {
                        "The janitor takes the least recently used first: next \($0.scope)/\($0.unit) (\(RigFormat.bytes($0.bytes)))."
                    } ?? "Every unit with content is held or dirty."))
        }
        if let free = budget.diskFreeBytes, let total = budget.diskTotalBytes, total > 0,
            Double(free) / Double(total) < 0.1
        {
            items.append(
                .init(
                    id: "disk", severity: .danger,
                    title: "Cache disk \(RigFormat.bytes(free)) free of \(RigFormat.bytes(total))", detail: ""))
        }
        if !budget.dueByAge.isEmpty {
            let bytes = budget.dueByAge.reduce(UInt64(0)) { $0 &+ $1.bytes }
            items.append(
                .init(
                    id: "age", severity: .info,
                    title:
                        "\(budget.dueByAge.count) unit\(budget.dueByAge.count == 1 ? "" : "s") past the \(budget.maxAgeDays ?? 0)-day limit (\(RigFormat.bytes(bytes)))",
                    detail: "The next janitor sweep removes them."))
        }
        if let skipped = budget.skippedDirty, skipped > 0 {
            items.append(
                .init(
                    id: "dirty", severity: .warning,
                    title: "The janitor skipped \(skipped) unsynced (dirty) unit\(skipped == 1 ? "" : "s")",
                    detail: "A dirty unit waits for the crash fence's sync; it is never evicted meanwhile."))
        }

        // Missed stores, one line per workload, Go build first.
        var missed: [(row: RigCacheWorkload, kinds: [RigCacheKind], jobs: Int)] = []
        for row in rows {
            let kinds = row.cells.values.filter { $0.state == .missed }.map(\.kind).sorted()
            guard !kinds.isEmpty else { continue }
            missed.append(
                (row, kinds, row.cells.values.filter { $0.state == .missed }.map { $0.tally.missed }.max() ?? 0))
        }
        missed.sort { lhs, rhs in
            let left = lhs.kinds.contains(.goBuild)
            let right = rhs.kinds.contains(.goBuild)
            if left != right { return left }
            return lhs.jobs > rhs.jobs
        }
        for entry in missed {
            let lead = entry.kinds.contains(.goBuild) ? RigCacheKind.goBuild : entry.kinds[0]
            let cell = entry.row.cell(lead)
            let others = entry.kinds.filter { $0 != lead }.map(\.title)
            items.append(
                .init(
                    id: "missed:\(entry.row.id)", severity: .warning,
                    title:
                        "\(entry.row.project) · \(entry.row.tier.short): \(cell.tally.missed) of \(cell.tally.jobs) jobs found no \(lead.title) store to read",
                    detail: (others.isEmpty ? "" : "Also missed: \(others.joined(separator: ", ")). ")
                        + "The tool is in the job's image; whether the job ran it is not reported. "
                        + (entry.row.tier == .untrusted
                            ? "Untrusted jobs only read what a trusted job of the scope wrote." : ""),
                    workload: entry.row.id, kind: lead,
                    short:
                        "\(entry.row.project): no \(([lead] + entry.kinds.filter { $0 != lead }).map(\.title).joined(separator: ", ")) store (\(cell.tally.missed) jobs)"
                ))
        }
        // Go build output a job cannot hand on.
        for row in rows {
            let cell = row.cell(.goBuild)
            // A job whose view took in 64 MB or more of new build output.
            guard cell.tally.upperMax >= 64 << 20 else { continue }
            let kept = cell.tally.harvest["queued", default: 0]
            items.append(
                .init(
                    id: "upper:\(row.id)", severity: kept > 0 ? .info : .warning,
                    title:
                        "\(row.project) · \(row.tier.short): Go jobs wrote \(RigFormat.bytes(cell.tally.upperBytes)) of build output into their own layers",
                    detail:
                        "\(cell.tally.upperJobs) job\(cell.tally.upperJobs == 1 ? "" : "s"); harvest "
                        + cell.tally.harvest.sorted { $0.key < $1.key }.map { "\($0.key) \($0.value)" }.joined(
                            separator: ", ")
                        + ". What is not harvested into a sealed seed goes with the job.",
                    workload: row.id, kind: .goBuild,
                    short: "\(row.project): Go jobs wrote \(RigFormat.bytes(cell.tally.upperBytes)) of build output"))
        }
        // The engine's own skip counters for workloads the agent has no
        // record of (GitHub Actions jobs).
        for row in rows where row.jobs == 0 {
            let misses = row.engineSkips.filter { RigCacheSkip.wanted($0.key) }.values.reduce(0, +)
            guard misses > 0 else { continue }
            items.append(
                .init(
                    id: "engine-missed:\(row.id)", severity: .warning,
                    title:
                        "\(row.project) · \(row.tier.short): \(misses) cache attach\(misses == 1 ? "" : "es") since the engine started found no store",
                    detail:
                        "The engine counts these by scope, not by tool: "
                        + row.engineSkips.sorted { $0.key < $1.key }.map { "\($0.key) \($0.value)" }.joined(
                            separator: ", ") + ".",
                    workload: row.id,
                    short: "\(row.project): \(misses) attach\(misses == 1 ? "" : "es") found no store"))
        }
        for row in rows {
            for cell in row.cells.values where cell.state == .idle && (cell.bytes ?? 0) >= 100 << 20 {
                items.append(
                    .init(
                        id: "idle:\(cell.id)", severity: .info,
                        title:
                            "\(row.project): \(cell.kind.title) holds \(RigFormat.bytes(cell.bytes)) unused for \(cell.headline)",
                        detail: cell.agesOut.map { "The age limit takes it after \(RigFormat.clock($0))." } ?? "",
                        workload: row.id, kind: cell.kind))
            }
        }
        if let evictions = budget.evictions, evictions > 0 {
            items.append(
                .init(
                    id: "evictions", severity: .info,
                    title:
                        "\(evictions) eviction sweep\(evictions == 1 ? "" : "s") since the engine started (\(RigFormat.bytes(budget.evictedBytes)))",
                    detail: budget.lastSweep.map {
                        "Last \(RigFormat.ago($0, now: input.now))\(budget.lastSweepReason.map { " (\($0))" } ?? "")."
                    } ?? ""))
        }
        return items.enumerated().sorted { lhs, rhs in
            lhs.element.severity != rhs.element.severity
                ? lhs.element.severity > rhs.element.severity : lhs.offset < rhs.offset
        }.map(\.element)
    }
}

// MARK: - Timeline

/// Each workload's jobs hour by hour: how many ran and how many of the
/// stores they wanted they found.
struct RigCacheTimeline: Equatable, Sendable {
    struct Bucket: Equatable, Sendable {
        var jobs = 0
        var wanted = 0
        var found = 0

        enum State: Equatable, Sendable { case none, nothingWanted, all, some, noneFound }

        var state: State {
            if jobs == 0 { return .none }
            if wanted == 0 { return .nothingWanted }
            if found >= wanted { return .all }
            return found == 0 ? .noneFound : .some
        }

        var share: Double? { wanted > 0 ? Double(found) / Double(wanted) : nil }
    }

    struct Row: Identifiable, Equatable, Sendable {
        var id: String
        var project: String
        var tier: RigCacheWorkload.Tier
        var buckets: [Bucket]
        var jobs: Int { buckets.reduce(0) { $0 + $1.jobs } }
    }

    var start: Date
    var hours: Int
    var rows: [Row]

    func hour(_ index: Int) -> Date { start.addingTimeInterval(TimeInterval(index) * 3600) }

    static func make(
        _ input: RigCacheHealthInput, kind: RigCacheKind?, hours: Int = 24, calendar: Calendar = .current
    ) -> RigCacheTimeline {
        let now = input.now
        let currentHour = calendar.dateInterval(of: .hour, for: now)?.start ?? now
        let start = currentHour.addingTimeInterval(-TimeInterval(hours - 1) * 3600)
        let names = RigCacheHealth.names(input)
        var rows: [String: Row] = [:]
        for attempt in input.history?.attempts ?? []
        where attempt.at >= start && attempt.at <= now.addingTimeInterval(60) {
            guard let tier = RigCacheHealth.tier(attempt.trust) else { continue }
            let project = attempt.project ?? attempt.scope.map(names.project) ?? "unattributed"
            let id = RigCacheWorkload.id(project: project, tier: tier)
            let index = min(hours - 1, max(0, Int(attempt.at.timeIntervalSince(start) / 3600)))
            var row =
                rows[id] ?? Row(id: id, project: project, tier: tier, buckets: Array(repeating: Bucket(), count: hours))
            row.buckets[index].jobs += 1
            for (column, outcome) in RigCacheHealth.outcomes(attempt) where kind == nil || column == kind {
                guard outcome.wanted else { continue }
                row.buckets[index].wanted += 1
                if outcome.found { row.buckets[index].found += 1 }
            }
            rows[id] = row
        }
        let tiers = RigCacheWorkload.Tier.allCases
        return RigCacheTimeline(
            start: start, hours: hours,
            rows: rows.values.sorted { lhs, rhs in
                if lhs.tier != rhs.tier {
                    return tiers.firstIndex(of: lhs.tier)! < tiers.firstIndex(of: rhs.tier)!
                }
                if lhs.jobs != rhs.jobs { return lhs.jobs > rhs.jobs }
                return lhs.project < rhs.project
            })
    }
}
