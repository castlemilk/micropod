import AppKit
import Foundation
import MicropodCore
import MicropodRuntime
import Observation

/// One source's latest answer, kept when a later read fails.
struct RigSourced<Value: Sendable>: Sendable {
    var value: Value?
    var updatedAt: Date?
    var error: String?
    /// Reads that failed in a row.
    var failures = 0

    func isStale(now: Date, after seconds: TimeInterval) -> Bool {
        guard let updatedAt else { return true }
        return now.timeIntervalSince(updatedAt) > seconds
    }
}

/// Two answers are the same when their value, error and failure count are;
/// `updatedAt` is left out. Observation does not tell the views about an
/// equal value (it still stores it), so a read that only confirms what is
/// shown moves `updatedAt` without re-rendering the panel, the menu-bar
/// label or the Rig tab.
extension RigSourced: Equatable where Value: Equatable {
    static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.value == rhs.value && lhs.error == rhs.error && lhs.failures == rhs.failures
    }
}

/// The rig the menu bar watches: the hvf machine's engine, its capacity and
/// caches, read on a modest cadence that slows while nothing is on screen and
/// backs off when a source fails. Every read is off the main actor with its
/// own deadline and at most one read per source is in flight, so a busy or
/// hung machine costs stale numbers, never a beach ball.
@MainActor
@Observable
final class RigMonitor {
    enum Source: String, CaseIterable, Sendable {
        case record, containers, capacity, version, metrics, caches, update, diskUsage, stats, cacheHistory,
            engineStats, sizing, recommendations

        /// Seconds between reads while the panel or window shows, and while
        /// neither does (nil: not read then). The icon needs the record, the
        /// listing and the capacity; the rest is read only when shown, but
        /// for `readOnceHidden`.
        var cadence: (visible: TimeInterval, hidden: TimeInterval?) {
            switch self {
            case .record: (5, 30)
            case .containers: (5, 30)
            case .capacity: (5, 30)
            case .version: (60, 600)
            case .metrics: (15, nil)
            case .caches: (15, nil)
            case .update: (60, nil)
            case .diskUsage: (120, nil)
            // Each sample is one recorded engine request per container, so
            // it is the slowest of the shown reads (`sampleStats`).
            case .stats: (15, nil)
            // The local Cuttlefish agent's per-job cache records: only the
            // ones after the last read, a page or so a minute.
            case .cacheHistory: (60, nil)
            // The engine's resource series: one watch-route request for
            // every container's latest sample and sparkline, polled with
            // `after` so each answer is a bucket or two. The engine samples
            // every 5 s; reading faster gains nothing.
            case .engineStats: (10, nil)
            // The machine's size (`GetMachineResources`): files on the Mac
            // and the guest's capacity answer, which the engine keeps in
            // memory. What it reports changes when someone resizes.
            case .sizing: (30, nil)
            // Acceleration recommendations (`GET /micropod/recommendations`):
            // zero-walk watch route from in-memory counters, policy and image store.
            case .recommendations: (30, nil)
            }
        }

        /// Read once while nothing shows (at start), so the panel's first
        /// open draws its resources, start latency and payload at once
        /// rather than growing as they arrive: answers the engine and the
        /// API keep in memory. The cache inventory and `/system/df` walk the
        /// disks, and the agent's records are read only while shown: those
        /// wait for the panel.
        var readOnceHidden: Bool { [.metrics, .update, .engineStats, .sizing, .recommendations].contains(self) }

        /// Needs the guest engine (skipped while the machine does not serve).
        /// The agent's history is on the Mac and outlives the machine, and a
        /// stopped machine still has a size.
        var needsEngine: Bool { ![.record, .update, .cacheHistory, .sizing].contains(self) }
    }

    /// The longest a failing source waits before it is read again.
    nonisolated static let maximumBackoff: TimeInterval = 120
    /// Running containers sampled for CPU and memory per pass, and at once.
    static let statsLimit = 48
    static let statsConcurrency = 4
    /// A container younger than this is not sampled: a short-lived one is
    /// the likeliest to exit under the request.
    static let statsMinimumAge: TimeInterval = 10
    /// Settings switch for per-container CPU and memory (on by default).
    static let sampleStatsKey = "rig.sampleContainerStats"
    /// Settings switch for the Cuttlefish agent's cache history (on).
    static let readCacheHistoryKey = "rig.readCacheHistory"
    static let activityLimit = 100
    /// How long an engine without the stats routes (or with its sampler
    /// off) waits before it is asked again: a payload update brings them.
    static let engineStatsReprobe: TimeInterval = 300

    /// Whether the engine keeps resource series (`/micropod/stats/*`).
    enum EngineStatsSupport: Equatable, Sendable {
        case unknown
        case supported
        /// An older engine (no routes) or a sampler switched off: CPU and
        /// memory come from `docker stats` instead.
        case unsupported(String)

        var isSupported: Bool { self == .supported }
        var isUnsupported: Bool {
            if case .unsupported = self { return true }
            return false
        }
    }

    private(set) var record = RigSourced<RigMachineRecord>()
    private(set) var containers = RigSourced<[RigContainer]>()
    private(set) var capacity = RigSourced<Micropod_V1_MachineCapacity>()
    private(set) var version = RigSourced<RigEngineVersion>()
    private(set) var metrics = RigSourced<RigEngineMetrics>()
    private(set) var caches = RigSourced<RigCacheReport>()
    private(set) var update = RigSourced<Micropod_V1_HVFUpdateStatus>()
    private(set) var diskUsage = RigSourced<RigDiskUsage>()
    private(set) var cacheHistory = RigSourced<RigCacheHistoryWindow>()
    /// The engine's resource series on the 10-minute grid.
    private(set) var resources = RigSourced<RigResourceSnapshot>()
    private(set) var engineStatsSupport = EngineStatsSupport.unknown
    /// The machine's size, what waits for a restart and the bounds.
    private(set) var sizing = RigSourced<Micropod_V1_MachineResources>()
    /// Live engine acceleration recommendations (`GET /micropod/recommendations`).
    private(set) var recommendations = RigSourced<HVFRecommendationsReport>()
    /// Cache sizes as this process has seen them, for growth.
    private(set) var cacheGrowth = RigCacheGrowth()
    private(set) var usage: [String: RigContainerUsage] = [:]
    private(set) var activity: [RigActivity] = []
    private(set) var engineReachable = false
    private(set) var visible = false

    @ObservationIgnored let reader: any RigReading
    @ObservationIgnored private var loop: Task<Void, Never>?
    @ObservationIgnored private var due: [Source: Date] = [:]
    @ObservationIgnored private var inFlight: Set<Source> = []
    @ObservationIgnored private var previousStats: [String: RigStatsSample] = [:]
    @ObservationIgnored private var observation = RigObservation()
    /// The last cache health built and what from (`cacheHealth(now:)`).
    @ObservationIgnored private var healthMemo: (key: RigCacheHealthKey, at: Date, report: RigCacheHealthReport)?
    @ObservationIgnored private let clock: @Sendable () -> Date
    /// Whether to sample per-container CPU and memory (`sampleStatsKey`).
    @ObservationIgnored var samplesStats: @MainActor () -> Bool = {
        UserDefaults.standard.object(forKey: RigMonitor.sampleStatsKey) as? Bool ?? true
    }
    /// Whether to read the agent's cache history (`readCacheHistoryKey`).
    @ObservationIgnored var readsCacheHistory: @MainActor () -> Bool = {
        UserDefaults.standard.object(forKey: RigMonitor.readCacheHistoryKey) as? Bool ?? true
    }

    init(reader: any RigReading, clock: @escaping @Sendable () -> Date = { Date() }) {
        self.reader = reader
        self.clock = clock
    }

    var isRunning: Bool { loop != nil }

    func start() {
        guard loop == nil else { return }
        loop = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                let wait = await self.pass()
                try? await Task.sleep(for: .seconds(wait))
            }
        }
    }

    func stop() {
        loop?.cancel()
        loop = nil
    }

    /// The panel or a window opened or closed. Opening reads at once what
    /// is shown and older than its visible cadence; an answer read within
    /// it (the listing a few seconds ago, `/system/df` a minute ago) keeps
    /// its turn, so opening the panel again and again does not make the
    /// engine walk its caches and volumes each time.
    func setVisible(_ visible: Bool) {
        let opened = visible && !self.visible
        self.visible = visible
        guard opened else { return }
        due = Self.dueOnOpen(due: due, readAt: { self.readAt($0) }, now: clock())
        restartLoop()
    }

    /// Every source is due now (the refresh button).
    func refreshNow() {
        due = [:]
        restartLoop()
    }

    private func restartLoop() {
        if loop != nil {
            stop()
            start()
        }
    }

    /// When each source is next read after the panel or a window opens:
    /// at the latest its visible cadence after its last good read, now for
    /// one never read (or not read since it last failed).
    nonisolated static func dueOnOpen(due: [Source: Date], readAt: (Source) -> Date?, now: Date) -> [Source: Date] {
        var next = due
        for source in Source.allCases {
            let fresh = readAt(source).map { $0.addingTimeInterval(source.cadence.visible) } ?? now
            next[source] = min(due[source] ?? now, fresh)
        }
        return next
    }

    /// The last good read of a source (`docker stats` samples keep none).
    func readAt(_ source: Source) -> Date? {
        switch source {
        case .record: record.updatedAt
        case .containers: containers.updatedAt
        case .capacity: capacity.updatedAt
        case .version: version.updatedAt
        case .metrics: metrics.updatedAt
        case .caches: caches.updatedAt
        case .update: update.updatedAt
        case .diskUsage: diskUsage.updatedAt
        case .cacheHistory: cacheHistory.updatedAt
        case .engineStats: resources.updatedAt
        case .sizing: sizing.updatedAt
        case .recommendations: recommendations.updatedAt
        case .stats: nil
        }
    }

    // MARK: Derived

    var runningContainers: [RigContainer] { (containers.value ?? []).filter(\.isRunning) }

    func health(machine: MachineModel) -> RigHealth {
        RigHealth.derive(
            phase: machine.phase, watchdogHealth: record.value?.state?.health, engineFailures: containers.failures,
            engineError: containers.error,
            running: containers.value.map { $0.count(where: \.isRunning) }
                ?? Int(machine.status?.containersRunning ?? 0),
            capacity: capacity.value)
    }

    /// How long a cache health report stands for its inputs: its ages and
    /// its 24-hour window move with the clock.
    static let cacheHealthReuse: TimeInterval = 10

    /// The cache health the panel and the Rig tab draw. Building it walks
    /// a day of job records, so it is built again only when what it reads
    /// changed or it is `cacheHealthReuse` old; the panel and the Rig tab
    /// re-render for other reads (the record, the capacity, the resource
    /// series) many times in between. It reads every input either way, so
    /// a view that calls it is told when one changes.
    func cacheHealth(now: Date) -> RigCacheHealthReport { cacheHealthBuilt(now: now).report }

    /// The cache health and the clock it was built at, for views that tell
    /// its ages: drawn with that time, a reused report draws the same view,
    /// which SwiftUI then does not draw again.
    func cacheHealthBuilt(now: Date) -> (report: RigCacheHealthReport, at: Date) {
        let input = cacheHealthInput(now: now)
        let history = readsCacheHistory()
        let key = RigCacheHealthKey(input, readsHistory: history)
        if let memo = healthMemo, memo.key == key, now >= memo.at,
            now.timeIntervalSince(memo.at) < Self.cacheHealthReuse
        {
            return (memo.report, memo.at)
        }
        var report = RigCacheHealth.make(input)
        if !history { report.history = .off }
        healthMemo = (key, now, report)
        return (report, now)
    }

    /// Acceleration recommendations: uses the live engine report when present
    /// and falls back cleanly to deriving recommendations from local signals.
    func accelerationRecommendations() -> RigRecommendationsSnapshot {
        RigRecommendations.derive(
            live: recommendations.value, metrics: metrics.value, caches: caches.value,
            containers: containers.value, diskUsage: diskUsage.value)
    }

    var openRecommendationCount: Int? {
        let count = accelerationRecommendations().recommendations.count
        return count > 0 ? count : nil
    }

    /// The running count for the icon: the engine's listing, else the API's.
    func runningCount(machine: MachineModel) -> Int? {
        if let list = containers.value, containers.failures == 0 { return list.count(where: \.isRunning) }
        guard let status = machine.status, status.hasContainersRunning else {
            return containers.value?.count(where: \.isRunning)
        }
        return Int(status.containersRunning)
    }

    // MARK: Polling

    /// Starts every due read and returns how long to sleep before the next
    /// look (never long while shown, at most 30 s while hidden).
    func pass() async -> TimeInterval {
        let now = clock()
        engineReachable = await reader.engineReachable()
        var nextWake = visible ? 1.0 : 30.0
        for source in Source.allCases {
            // Hidden, what only the panel shows and costs the engine no
            // walk is read once (never yet scheduled), then waits for the
            // panel to open.
            let hidden =
                source.cadence.hidden ?? (source.readOnceHidden && due[source] == nil ? source.cadence.visible : nil)
            guard let cadence = visible ? source.cadence.visible : hidden else { continue }
            if source.needsEngine, !engineReachable { continue }
            // Per-container CPU and memory come from the engine's series
            // when it keeps them; `docker stats` only for an older engine.
            if source == .stats,
                runningContainers.isEmpty || !samplesStats() || !engineStatsSupport.isUnsupported
            {
                continue
            }
            if source == .cacheHistory, !readsCacheHistory() { continue }
            let when = due[source] ?? .distantPast
            let interval =
                source == .engineStats && engineStatsSupport.isUnsupported
                ? max(cadence, Self.engineStatsReprobe) : cadence
            if when > now {
                nextWake = min(nextWake, when.timeIntervalSince(now))
                continue
            }
            guard !inFlight.contains(source) else { continue }
            inFlight.insert(source)
            due[source] = now.addingTimeInterval(interval)
            Task { [weak self] in
                await self?.read(source, interval: interval)
            }
        }
        return max(0.5, nextWake)
    }

    /// One read of `source`. Public to tests, which drive it without the loop.
    func read(_ source: Source, interval: TimeInterval? = nil) async {
        defer { inFlight.remove(source) }
        let interval = interval ?? source.cadence.visible
        let reader = reader
        do {
            switch source {
            case .record:
                let value = try await reader.machineRecord()
                record = succeeded(record, value)
                observe()
            case .containers:
                let value = try await reader.containers()
                containers = succeeded(containers, value)
                observe()
            case .capacity: capacity = succeeded(capacity, try await reader.capacity())
            case .version: version = succeeded(version, try await reader.version())
            case .metrics:
                metrics = succeeded(metrics, try await reader.metrics())
                observe()
            case .caches:
                caches = succeeded(caches, try await reader.caches())
                if let report = caches.value { cacheGrowth.record(report, at: clock()) }
                observe()
            case .update: update = succeeded(update, try await reader.updateStatus())
            case .diskUsage: diskUsage = succeeded(diskUsage, try await reader.diskUsage())
            case .stats: await sampleStats()
            case .cacheHistory: cacheHistory = succeeded(cacheHistory, try await readCacheHistory())
            case .engineStats: try await readEngineStats()
            case .sizing: sizing = succeeded(sizing, try await reader.machineResources())
            case .recommendations: recommendations = succeeded(recommendations, try await reader.recommendations())
            }
        } catch {
            let message = MachineModel.describe(error)
            switch source {
            case .record: record = failed(record, message)
            case .containers: containers = failed(containers, message)
            case .capacity: capacity = failed(capacity, message)
            case .version: version = failed(version, message)
            case .metrics: metrics = failed(metrics, message)
            case .caches: caches = failed(caches, message)
            case .update: update = failed(update, message)
            case .diskUsage: diskUsage = failed(diskUsage, message)
            case .cacheHistory: cacheHistory = failed(cacheHistory, message)
            case .engineStats: resources = failed(resources, message)
            case .sizing: sizing = failed(sizing, message)
            case .recommendations: recommendations = failed(recommendations, message)
            case .stats: break
            }
            let failures = failureCount(source)
            due[source] = clock().addingTimeInterval(Self.backoff(interval: interval, failures: failures))
        }
    }

    /// The wait after `failures` failed reads in a row: the interval, then
    /// doubling, at most `maximumBackoff`.
    nonisolated static func backoff(interval: TimeInterval, failures: Int) -> TimeInterval {
        guard failures > 0 else { return interval }
        return min(maximumBackoff, interval * pow(2, Double(min(failures, 6))))
    }

    private func failureCount(_ source: Source) -> Int {
        switch source {
        case .record: record.failures
        case .containers: containers.failures
        case .capacity: capacity.failures
        case .version: version.failures
        case .metrics: metrics.failures
        case .caches: caches.failures
        case .update: update.failures
        case .diskUsage: diskUsage.failures
        case .cacheHistory: cacheHistory.failures
        case .engineStats: resources.failures
        case .sizing: sizing.failures
        case .recommendations: recommendations.failures
        case .stats: 0
        }
    }

    private func succeeded<V>(_ old: RigSourced<V>, _ value: V) -> RigSourced<V> {
        RigSourced(value: value, updatedAt: clock(), error: nil, failures: 0)
    }

    private func failed<V>(_ old: RigSourced<V>, _ message: String) -> RigSourced<V> {
        var next = old
        next.error = message
        next.failures += 1
        return next
    }

    /// CPU and memory for the running containers, two polls apart.
    ///
    /// `/containers/{id}/stats` is not one of the engine's watch routes: it
    /// is counted, and a container that exits under the request answers 409
    /// or 500 into the engine's recent issues. So the listing is read again
    /// first and only containers it shows running for `statsMinimumAge` are
    /// sampled, which leaves the race to a container's last moments.
    private func sampleStats() async {
        let reader = reader
        await read(.containers)
        guard containers.failures == 0 else { return }
        let listedAt = clock().timeIntervalSince1970
        let ids = Array(
            runningContainers.filter { listedAt - Double($0.created) >= Self.statsMinimumAge }
                .sorted { $0.created > $1.created }.prefix(Self.statsLimit).map(\.id))
        var samples: [String: RigStatsSample] = [:]
        await withTaskGroup(of: (String, RigStatsSample?).self) { group in
            var next = ids.makeIterator()
            for _ in 0..<Self.statsConcurrency {
                guard let id = next.next() else { break }
                group.addTask { (id, try? await reader.stats(id: id)) }
            }
            for await (id, sample) in group {
                if let sample { samples[id] = sample }
                if let id = next.next() { group.addTask { (id, try? await reader.stats(id: id)) } }
            }
        }
        let now = clock()
        var fresh: [String: RigContainerUsage] = [:]
        for (id, sample) in samples {
            let cores = previousStats[id].flatMap { RigStatsSample.cores(previous: $0, current: sample) }
            fresh[id] = RigContainerUsage(
                cores: cores ?? usage[id]?.cores, memoryBytes: sample.workingSetBytes, sampledAt: now)
        }
        previousStats = samples
        usage = fresh
    }

    /// The engine's list answer merged into the 10-minute grid. The first
    /// read asks for the whole window; later ones only for the buckets from
    /// the grid's last on. An engine without the routes, or whose sampler
    /// is off, is asked again every `engineStatsReprobe` and `docker stats`
    /// is sampled meanwhile; one that does not know the avg10 columns is
    /// asked with the older ones.
    private func readEngineStats() async throws {
        let reader = reader
        let previous = resources.value
        var legacy = previous?.legacy ?? false
        let after = previous.flatMap { $0.grid.count > 0 ? $0.grid.lastBucketMs : nil }
        var answer: Micropod_V1_EngineContainerStatsList
        do {
            do {
                answer = try await reader.engineStats(RigResourceQuery.list(legacy: legacy, after: after))
            } catch let error as RigEngineStatsError where error.isUnknownField && !legacy {
                legacy = true
                answer = try await reader.engineStats(RigResourceQuery.list(legacy: true, after: nil))
            }
        } catch let error as RigEngineStatsError {
            switch error {
            case .unsupported(let message), .off(let message):
                engineStatsSupport = .unsupported(message)
                resources = RigSourced()
                due[.engineStats] = clock().addingTimeInterval(Self.engineStatsReprobe)
                return
            default: throw error
            }
        }
        // Every series onto the grid, off the main actor: the views keep
        // drawing the last snapshot meanwhile.
        let clock = clock
        let (snapshot, usage) = await Task.detached(priority: .userInitiated) { [answer, legacy] in
            let snapshot = RigResourceMerge.merge(previous: previous, answer: answer, legacy: legacy)
            return (snapshot, Self.usage(from: snapshot, at: clock()))
        }.value
        resources = succeeded(resources, snapshot)
        if !engineStatsSupport.isSupported {
            engineStatsSupport = .supported
            previousStats = [:]
        }
        self.usage = usage
    }

    /// CPU and working set by container from the series' latest samples,
    /// for the views that show `usage`.
    nonisolated static func usage(from snapshot: RigResourceSnapshot, at now: Date) -> [String: RigContainerUsage] {
        var out: [String: RigContainerUsage] = [:]
        for container in snapshot.containers where container.state == "running" && container.hasLatest {
            let latest = container.latest
            guard latest.hasMemWorkingSetBytes || latest.hasCpuCores else { continue }
            out[container.id] = RigContainerUsage(
                cores: latest.hasCpuCores ? latest.cpuCores : nil,
                memoryBytes: latest.hasMemWorkingSetBytes ? latest.memWorkingSetBytes : 0, sampledAt: now)
        }
        return out
    }

    /// The records after the window's cursor: a first read jumps to the
    /// newest `backfillRecords`, later reads take at most a few pages.
    private func readCacheHistory() async throws -> RigCacheHistoryWindow {
        var window = cacheHistory.value ?? RigCacheHistoryWindow()
        let reader = reader
        var page = try await reader.cacheHistory(after: window.cursor)
        var limit = RigCacheHistoryWindow.laterReadPages
        if let jump = window.jump(for: page) {
            let requested = window.cursor
            window.reset(historyId: page.historyId, from: jump)
            limit = RigCacheHistoryWindow.firstReadPages
            // The page in hand holds the records after the jump when it
            // was read from before the jump and reaches past it.
            if !(requested <= jump && jump < page.nextAfter) {
                page = try await reader.cacheHistory(after: jump)
            }
        }
        var pages = 1
        while window.apply(page, now: clock()), pages < limit {
            page = try await reader.cacheHistory(after: window.cursor)
            pages += 1
        }
        return window
    }

    /// Records what changed since the last poll as activity.
    private func observe() {
        let next = RigObservation.make(
            containers: containers.value, caches: caches.value, record: record.value, metrics: metrics.value)
        let entries = RigActivityDiff.entries(
            from: observation, to: next, metrics: metrics.value, caches: caches.value, at: clock())
        observation = next
        guard !entries.isEmpty else { return }
        activity.insert(contentsOf: entries.reversed(), at: 0)
        if activity.count > Self.activityLimit { activity.removeLast(activity.count - Self.activityLimit) }
    }

    // MARK: Previews and tests

    func applyForPreview(
        record: RigMachineRecord? = nil, containers: [RigContainer]? = nil,
        capacity: Micropod_V1_MachineCapacity? = nil,
        version: RigEngineVersion? = nil, metrics: RigEngineMetrics? = nil, caches: RigCacheReport? = nil,
        update: Micropod_V1_HVFUpdateStatus? = nil, diskUsage: RigDiskUsage? = nil,
        usage: [String: RigContainerUsage] = [:], activity: [RigActivity] = [], containersError: String? = nil,
        cacheHistory: RigCacheHistoryWindow? = nil, cacheHistoryError: String? = nil,
        cacheGrowth: RigCacheGrowth? = nil, resources: RigResourceSnapshot? = nil,
        sizing: Micropod_V1_MachineResources? = nil,
        recommendations: HVFRecommendationsReport? = nil
    ) {
        let now = clock()
        self.sizing = RigSourced(value: sizing, updatedAt: sizing == nil ? nil : now)
        self.recommendations = RigSourced(value: recommendations, updatedAt: recommendations == nil ? nil : now)
        self.record = RigSourced(value: record, updatedAt: record == nil ? nil : now)
        self.containers = RigSourced(
            value: containers, updatedAt: containers == nil ? nil : now, error: containersError,
            failures: containersError == nil ? 0 : RigHealth.engineFailuresBeforeUnhealthy)
        self.capacity = RigSourced(value: capacity, updatedAt: capacity == nil ? nil : now)
        self.version = RigSourced(value: version, updatedAt: version == nil ? nil : now)
        self.metrics = RigSourced(value: metrics, updatedAt: metrics == nil ? nil : now)
        self.caches = RigSourced(value: caches, updatedAt: caches == nil ? nil : now)
        self.update = RigSourced(value: update, updatedAt: update == nil ? nil : now)
        self.diskUsage = RigSourced(value: diskUsage, updatedAt: diskUsage == nil ? nil : now)
        self.cacheHistory = RigSourced(
            value: cacheHistory, updatedAt: cacheHistory == nil ? nil : now, error: cacheHistoryError,
            failures: cacheHistoryError == nil ? 0 : 1)
        if let cacheGrowth { self.cacheGrowth = cacheGrowth }
        self.resources = RigSourced(value: resources, updatedAt: resources == nil ? nil : now)
        engineStatsSupport = resources == nil ? .unknown : .supported
        self.usage = resources.map { Self.usage(from: $0, at: now) } ?? usage
        self.activity = activity
        engineReachable = containers != nil
    }
}
