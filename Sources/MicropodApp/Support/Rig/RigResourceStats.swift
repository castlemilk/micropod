import Foundation
import MicropodCore
import MicropodRuntime

// The engine's resource series (GET /micropod/stats/*, docs/shared-engine-rig.md
// "Resource series") as the Rig tab and the menu bar draw them: the one list
// request, the merge of a polled answer into the 10-minute grid the
// sparklines are drawn on, and the rows, groups and machine figures derived
// from it. No I/O here: RigMonitor reads, tests feed fixtures.

// MARK: - Query

enum RigResourceQuery {
    /// The list's sparkline window and bucket width: 10 minutes at 15 s.
    static let listSeconds: UInt32 = 600
    static let listStepSeconds: UInt32 = 15
    static var listBuckets: Int { Int(listSeconds / listStepSeconds) }

    /// The container columns the list's sparklines need.
    static let containerFields = [
        "cpu_cores", "mem_working_set_bytes", "mem_pressure_full_avg10", "rootfs_bytes", "volumes_bytes", "pids",
        "mem_events_oom_kill",
    ]
    /// The same for an engine before the avg10 and memory.events columns:
    /// it refuses a field it does not know, so the list asks again with
    /// these (the share of the interval stands in for avg10).
    static let legacyContainerFields = [
        "cpu_cores", "mem_working_set_bytes", "mem_pressure_full_pct", "rootfs_bytes", "volumes_bytes", "pids",
    ]
    static let machineFields = [
        "cpu_cores", "mem_used_bytes", "cpu_pressure_some_pct", "mem_pressure_some_pct", "mem_pressure_full_pct",
        "io_pressure_some_pct", "io_pressure_full_pct", "os_disk_free_bytes", "cache_disk_free_bytes",
        "os_disk_read_bps", "os_disk_write_bps", "cache_disk_read_bps", "cache_disk_write_bps", "containers_running",
    ]

    /// The list request: every container's latest sample and its 10-minute
    /// series, the families and the machine. `after` (the grid's last bucket)
    /// asks only for the buckets from that one on.
    static func list(legacy: Bool, after: Int64?) -> Micropod_V1_EngineStatsQuery {
        var query = Micropod_V1_EngineStatsQuery()
        query.sinceSeconds = listSeconds
        query.stepSeconds = listStepSeconds
        query.fields = legacy ? legacyContainerFields : containerFields
        query.machineFields = machineFields
        if let after, after > 0 { query.afterUnixMs = after }
        return query
    }

    /// The engine route's query parameters for `query` (the host API's
    /// EngineStatsQuery spelled as the guest route takes it).
    static func parameters(_ query: Micropod_V1_EngineStatsQuery) -> [String: String] {
        var out: [String: String] = [:]
        if query.sinceSeconds > 0 { out["since"] = String(query.sinceSeconds) }
        if query.afterUnixMs > 0 { out["after"] = String(query.afterUnixMs) }
        if query.stepSeconds > 0 { out["step"] = String(query.stepSeconds) }
        if !query.fields.isEmpty { out["fields"] = query.fields.joined(separator: ",") }
        if !query.machineFields.isEmpty { out["machine_fields"] = query.machineFields.joined(separator: ",") }
        if !query.state.isEmpty { out["state"] = query.state }
        if !query.family.isEmpty { out["family"] = query.family }
        if !query.labels.isEmpty { out["labels"] = query.labels }
        return out
    }
}

/// The detail pane's windows: each at most a few hundred buckets.
enum RigResourceWindow: String, CaseIterable, Identifiable, Sendable {
    case tenMinutes = "10 min"
    case hour = "1 h"
    case day = "24 h"

    var id: String { rawValue }
    var seconds: UInt32 {
        switch self {
        case .tenMinutes: 600
        case .hour: 3600
        case .day: 86_400
        }
    }
    var stepSeconds: UInt32 {
        switch self {
        case .tenMinutes: 5
        case .hour: 30
        case .day: 300
        }
    }
    /// How often the pane reads again while it shows: about one new bucket.
    var refresh: TimeInterval {
        switch self {
        case .tenMinutes: 10
        case .hour: 30
        case .day: 60
        }
    }

    func query() -> Micropod_V1_EngineStatsQuery {
        var query = Micropod_V1_EngineStatsQuery()
        query.sinceSeconds = seconds
        query.stepSeconds = stepSeconds
        query.labels = "all"
        return query
    }
}

/// Why the engine's stats answer is missing.
enum RigEngineStatsError: Error, LocalizedError, Equatable, Sendable {
    /// The engine has no stats routes (HTTP 404 or 501): a payload before
    /// them. The monitor samples `docker stats` instead.
    case unsupported(String)
    /// The engine refused the query (HTTP 400 or 409): an older stats
    /// schema that does not know a field, or an ambiguous prefix.
    case refused(String)
    /// The sampler is off (machine.json cache.stats.mode) or not running.
    case off(String)
    /// No such container (it went with its series).
    case notFound(String)

    var errorDescription: String? {
        switch self {
        case .unsupported(let message): "the engine keeps no resource series: \(message)"
        case .refused(let message): "the engine refused the stats query: \(message)"
        case .off(let message): "the engine's stats sampler is off: \(message)"
        case .notFound(let message): message
        }
    }

    /// The HTTP status of a guest stats answer that is not 200.
    static func from(status: Int, message: String) -> RigEngineStatsError {
        switch status {
        case 404 where message.hasPrefix("no stats for container"): .notFound(message)
        case 404, 405, 501: .unsupported("HTTP \(status): \(message)")
        case 400, 409: .refused(message)
        case 503: .off(message)
        default: .refused("HTTP \(status): \(message)")
        }
    }

    /// A field the engine does not know: ask again with the older columns.
    var isUnknownField: Bool {
        if case .refused(let message) = self { return message.contains("unknown field") }
        return false
    }
}

// MARK: - Grid and merge

/// One answer's series grid: bucket i covers [start + i*step, start + (i+1)*step).
struct RigStatsGrid: Equatable, Sendable {
    var startMs: Int64
    var stepMs: Int64
    var count: Int

    var endMs: Int64 { startMs + Int64(count) * stepMs }
    var lastBucketMs: Int64 { startMs + Int64(max(count - 1, 0)) * stepMs }
}

/// What the monitor keeps of the engine's list answers: the latest answer
/// with every series on one fixed 10-minute grid, filled from the answers
/// polled with `after`.
struct RigResourceSnapshot: Equatable, Sendable {
    var sampledUnixMs: Int64
    var intervalSeconds: Double
    var grid: RigStatsGrid
    var containers: [Micropod_V1_EngineContainerStats]
    var families: [Micropod_V1_EngineFamilyStats]
    var machine: Micropod_V1_EngineMachineStats?
    var sampler: Micropod_V1_EngineStatsSampler?
    /// The engine predates the avg10 and memory.events columns.
    var legacy: Bool

    var sampledAt: Date { Date(timeIntervalSince1970: Double(sampledUnixMs) / 1000) }

    /// Seconds a stopped container stays listed (the engine's retention).
    var retainExitedSeconds: Double {
        guard let sampler, sampler.retainExitedSeconds > 0 else { return 1800 }
        return sampler.retainExitedSeconds
    }
}

enum RigResourceMerge {
    typealias ContainerColumn = (String, WritableKeyPath<Micropod_V1_EngineContainerSeries, [Double]>)
    typealias MachineColumn = (String, WritableKeyPath<Micropod_V1_EngineMachineSeries, [Double]>)

    /// The container series columns, by their JSON name.
    nonisolated(unsafe) static let containerColumns: [ContainerColumn] = [
        ("cpu_cores", \.cpuCores), ("cpu_throttled_cores", \.cpuThrottledCores), ("mem_bytes", \.memBytes),
        ("mem_working_set_bytes", \.memWorkingSetBytes), ("mem_pressure_some_pct", \.memPressureSomePct),
        ("mem_pressure_full_pct", \.memPressureFullPct), ("cpu_pressure_some_pct", \.cpuPressureSomePct),
        ("io_pressure_some_pct", \.ioPressureSomePct), ("io_read_bps", \.ioReadBps), ("io_write_bps", \.ioWriteBps),
        ("pids", \.pids), ("rootfs_bytes", \.rootfsBytes), ("volumes_bytes", \.volumesBytes),
        ("mem_pressure_some_avg10", \.memPressureSomeAvg10), ("mem_pressure_full_avg10", \.memPressureFullAvg10),
        ("mem_events_max", \.memEventsMax), ("mem_events_oom", \.memEventsOom),
        ("mem_events_oom_kill", \.memEventsOomKill),
    ]

    nonisolated(unsafe) static let machineColumns: [MachineColumn] = [
        ("cpu_cores", \.cpuCores), ("mem_used_bytes", \.memUsedBytes), ("mem_available_bytes", \.memAvailableBytes),
        ("cpu_pressure_some_pct", \.cpuPressureSomePct), ("mem_pressure_some_pct", \.memPressureSomePct),
        ("mem_pressure_full_pct", \.memPressureFullPct), ("io_pressure_some_pct", \.ioPressureSomePct),
        ("io_pressure_full_pct", \.ioPressureFullPct), ("os_disk_free_bytes", \.osDiskFreeBytes),
        ("cache_disk_free_bytes", \.cacheDiskFreeBytes), ("containers_running", \.containersRunning),
        ("containers_cpu_cores", \.containersCpuCores), ("containers_mem_bytes", \.containersMemBytes),
        ("containers_mem_working_set_bytes", \.containersMemWorkingSetBytes),
        ("containers_io_read_bps", \.containersIoReadBps), ("containers_io_write_bps", \.containersIoWriteBps),
        ("containers_pids", \.containersPids), ("load1", \.load1), ("os_disk_read_bps", \.osDiskReadBps),
        ("os_disk_write_bps", \.osDiskWriteBps), ("cache_disk_read_bps", \.cacheDiskReadBps),
        ("cache_disk_write_bps", \.cacheDiskWriteBps),
    ]

    /// The grid an answer's series are on: the machine's, else the first
    /// series it carries.
    static func grid(of answer: Micropod_V1_EngineContainerStatsList) -> RigStatsGrid? {
        if answer.hasMachine, answer.machine.hasSeries, answer.machine.series.stepMs > 0 {
            let s = answer.machine.series
            return RigStatsGrid(startMs: s.startUnixMs, stepMs: s.stepMs, count: Int(s.count))
        }
        let series =
            answer.containers.first(where: { $0.hasSeries && $0.series.stepMs > 0 })?.series
            ?? answer.families.first(where: { $0.hasSeries && $0.series.stepMs > 0 })?.series
        return series.map { RigStatsGrid(startMs: $0.startUnixMs, stepMs: $0.stepMs, count: Int($0.count)) }
    }

    /// One column on `target`: the new answer's buckets where it has them,
    /// the previous grid's before the answer's first, NaN elsewhere. A
    /// column neither carries stays empty.
    static func column(
        old: [Double], oldGrid: RigStatsGrid?, new: [Double], newGrid: RigStatsGrid, target: RigStatsGrid
    ) -> [Double] {
        if old.isEmpty, new.isEmpty { return [] }
        var out = [Double](repeating: .nan, count: target.count)
        func place(_ values: [Double], _ grid: RigStatsGrid, before limit: Int64) {
            guard grid.stepMs == target.stepMs else { return }
            for (i, value) in values.enumerated() {
                let t = grid.startMs + Int64(i) * grid.stepMs
                guard t >= target.startMs, t < target.endMs, t < limit else { continue }
                let index = Int((t - target.startMs) / target.stepMs)
                out[index] = value
            }
        }
        if let oldGrid { place(old, oldGrid, before: newGrid.startMs) }
        place(new, newGrid, before: .max)
        return out
    }

    /// The answer merged with what the monitor held: every series on the
    /// `buckets`-wide grid ending with the answer's last bucket. A previous
    /// snapshot on another step, or of another column set, is not merged.
    static func merge(
        previous: RigResourceSnapshot?, answer: Micropod_V1_EngineContainerStatsList, legacy: Bool,
        buckets: Int = RigResourceQuery.listBuckets
    ) -> RigResourceSnapshot {
        guard let answerGrid = grid(of: answer), answerGrid.count > 0 else {
            return RigResourceSnapshot(
                sampledUnixMs: answer.sampledUnixMs, intervalSeconds: answer.intervalSeconds,
                grid: RigStatsGrid(startMs: 0, stepMs: 0, count: 0), containers: answer.containers,
                families: answer.families, machine: answer.hasMachine ? answer.machine : nil,
                sampler: answer.hasSampler ? answer.sampler : nil, legacy: legacy)
        }
        let target = RigStatsGrid(
            startMs: answerGrid.endMs - Int64(buckets) * answerGrid.stepMs, stepMs: answerGrid.stepMs, count: buckets)
        let usable = previous.flatMap { $0.grid.stepMs == answerGrid.stepMs && $0.legacy == legacy ? $0 : nil }
        let oldGrid = usable?.grid

        func mergeSeries(_ new: Micropod_V1_EngineContainerSeries, _ old: Micropod_V1_EngineContainerSeries?)
            -> Micropod_V1_EngineContainerSeries
        {
            let newGrid = RigStatsGrid(startMs: new.startUnixMs, stepMs: new.stepMs, count: Int(new.count))
            var out = Micropod_V1_EngineContainerSeries()
            out.startUnixMs = target.startMs
            out.stepMs = target.stepMs
            out.count = UInt32(target.count)
            for (_, path) in containerColumns {
                out[keyPath: path] = column(
                    old: old?[keyPath: path] ?? [], oldGrid: old == nil ? nil : oldGrid, new: new[keyPath: path],
                    newGrid: newGrid, target: target)
            }
            return out
        }

        let oldContainers = Dictionary(
            (usable?.containers ?? []).map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        var containers = answer.containers
        for index in containers.indices where containers[index].hasSeries {
            let old = oldContainers[containers[index].id].flatMap { $0.hasSeries ? $0.series : nil }
            containers[index].series = mergeSeries(containers[index].series, old)
        }
        let oldFamilies = Dictionary(
            (usable?.families ?? []).map { ($0.name, $0) }, uniquingKeysWith: { first, _ in first })
        var families = answer.families
        for index in families.indices where families[index].hasSeries {
            let old = oldFamilies[families[index].name].flatMap { $0.hasSeries ? $0.series : nil }
            families[index].series = mergeSeries(families[index].series, old)
        }
        var machine: Micropod_V1_EngineMachineStats? = answer.hasMachine ? answer.machine : nil
        if var current = machine, current.hasSeries {
            let new = current.series
            let old = usable?.machine.flatMap { $0.hasSeries ? $0.series : nil }
            let newGrid = RigStatsGrid(startMs: new.startUnixMs, stepMs: new.stepMs, count: Int(new.count))
            var out = Micropod_V1_EngineMachineSeries()
            out.startUnixMs = target.startMs
            out.stepMs = target.stepMs
            out.count = UInt32(target.count)
            for (_, path) in machineColumns {
                out[keyPath: path] = column(
                    old: old?[keyPath: path] ?? [], oldGrid: old == nil ? nil : oldGrid, new: new[keyPath: path],
                    newGrid: newGrid, target: target)
            }
            current.series = out
            machine = current
        }
        return RigResourceSnapshot(
            sampledUnixMs: answer.sampledUnixMs, intervalSeconds: answer.intervalSeconds, grid: target,
            containers: containers, families: families, machine: machine,
            sampler: answer.hasSampler ? answer.sampler : usable?.sampler, legacy: legacy)
    }
}

// MARK: - Series helpers

enum RigSeries {
    /// The newest value that is a number.
    static func last(_ values: [Double]) -> Double? { values.last(where: { $0.isFinite }) }
    static func max(_ values: [Double]) -> Double? { values.filter(\.isFinite).max() }

    /// a + b bucket by bucket; NaN only where both are.
    static func sum(_ a: [Double], _ b: [Double]) -> [Double] {
        guard !a.isEmpty else { return b }
        guard !b.isEmpty else { return a }
        return zip(a, b).map { x, y in
            switch (x.isFinite, y.isFinite) {
            case (true, true): x + y
            case (true, false): x
            case (false, true): y
            case (false, false): .nan
            }
        }
    }

    static func sum(_ columns: [[Double]]) -> [Double] { columns.reduce([]) { sum($0, $1) } }
}

// MARK: - Pressure rule

/// The engine's memory-pressure rule as it judges one container.
struct RigPressureGuard: Equatable, Sendable {
    enum State: String, Sendable {
        case cool, hot
        case wouldKill = "would_kill"
        case killed
        case killFailed = "kill_failed"
        case off
        case unknown
    }

    var state: State
    var hotSince: Date?
    var hotSeconds: Double
    var peakFullAvg10: Double
    var reason: String?

    init(_ message: Micropod_V1_EnginePressureGuardState) {
        state = State(rawValue: message.state) ?? .unknown
        hotSince =
            message.hotSinceUnixMs > 0 ? Date(timeIntervalSince1970: Double(message.hotSinceUnixMs) / 1000) : nil
        hotSeconds = message.hotSeconds
        peakFullAvg10 = message.peakFullAvg10
        reason = message.reason.isEmpty ? nil : message.reason
    }

    init(state: State, hotSince: Date? = nil, hotSeconds: Double = 0, peakFullAvg10: Double = 0, reason: String? = nil)
    {
        self.state = state
        self.hotSince = hotSince
        self.hotSeconds = hotSeconds
        self.peakFullAvg10 = peakFullAvg10
        self.reason = reason
    }

    /// Worth a mark on the row: hot now, or a verdict.
    var notable: Bool { [.hot, .wouldKill, .killed, .killFailed].contains(state) }

    var title: String {
        switch state {
        case .cool: "no pressure"
        case .hot: "thrashing at its limit"
        case .wouldKill: "would be killed (report only)"
        case .killed: "killed for memory pressure"
        case .killFailed: "pressure kill failed"
        case .off: "not judged"
        case .unknown: "unknown"
        }
    }

    var symbol: String {
        switch state {
        case .hot: "flame"
        case .wouldKill: "exclamationmark.triangle"
        case .killed, .killFailed: "xmark.octagon"
        default: "checkmark.circle"
        }
    }
}

// MARK: - Rows and groups

/// One container as the resource list shows it.
struct RigResourceRow: Identifiable, Equatable, Sendable {
    enum Phase: Equatable, Sendable { case running, paused, starting, stopped, removed }

    var id: String
    var name: String
    var image: String
    var imageFull: String
    var state: String
    var phase: Phase
    var family: String
    var ownerID: String
    var trust: String
    var cacheScope: String
    var labels: [String: String]
    var created: Date?
    var started: Date?
    var finished: Date?
    var exitCode: Int32
    var oomKilled: Bool
    var restarts: Int
    var cpuLimit: Double?
    var memoryLimit: UInt64?
    var pidsLimit: UInt64?

    // The latest sample.
    var cpu: Double?
    var memory: UInt64?
    var memoryPeak: UInt64?
    var pressureFull: Double?
    var rootfs: UInt64?
    var volumes: UInt64?
    var pids: UInt64?
    var oomKills: UInt64?
    var guardState: RigPressureGuard?

    // The 10-minute series, one value a bucket (NaN where none).
    var cpuSeries: [Double] = []
    var memorySeries: [Double] = []
    var pressureSeries: [Double] = []
    var diskSeries: [Double] = []
    var pidsSeries: [Double] = []
    var oomKillSeries: [Double] = []

    var isRunning: Bool { phase == .running || phase == .paused || phase == .starting }
    var disk: UInt64? {
        switch (rootfs, volumes) {
        case (nil, nil): nil
        case (let a, let b): (a ?? 0) &+ (b ?? 0)
        }
    }

    /// The short project (the runner pool or state directory that owns it).
    var project: String? {
        guard let raw = labels["cuttle.owner"], !raw.isEmpty else { return nil }
        let path = raw.split(separator: ":", maxSplits: 1).last.map(String.init) ?? raw
        return path.split(separator: "/").last.map(String.init).flatMap { $0.isEmpty ? nil : $0 }
    }
    var kind: String? { labels["cuttle.kind"].flatMap { $0.isEmpty ? nil : $0 } }
    var run: String? {
        (labels["cuttle.run_id"] ?? labels["cuttle.run"]).flatMap { $0.isEmpty ? nil : $0 }
    }
    /// The page it belongs to (`RigSourceLink`), when its creator named one.
    var sourceLink: RigSourceLink? { RigSourceLink(labels: labels) }

    /// Why it stopped, most specific first; nil while it runs or for a
    /// clean exit.
    var endReason: String? {
        guard !isRunning else { return nil }
        if guardState?.state == .killed { return "killed: memory pressure" }
        if oomKilled { return exitCode == 137 ? "OOM killed (137)" : "OOM kill (exit \(exitCode))" }
        if finished == nil { return phase == .removed ? "removed while running" : nil }
        return exitCode == 0 ? nil : "exit \(exitCode)"
    }

    /// Seconds from its start to now (running) or to its exit.
    func age(now: Date) -> TimeInterval? {
        if isRunning, let started { return now.timeIntervalSince(started) }
        if let finished { return now.timeIntervalSince(finished) }
        return created.map { now.timeIntervalSince($0) }
    }

    /// The share of its memory limit in use, 0…1.
    var memoryFraction: Double? {
        guard let memory, let memoryLimit, memoryLimit > 0 else { return nil }
        return Double(memory) / Double(memoryLimit)
    }

    static func make(
        _ c: Micropod_V1_EngineContainerStats, machineCPUs: Double?, machineMemory: UInt64?
    ) -> RigResourceRow {
        let phase: Phase =
            switch c.state {
            case "running": .running
            case "paused": .paused
            case "restarting",
                "created" where c.startedUnixMs > 0 && c.finishedUnixMs == 0:
                .starting
            case "removed": .removed
            default: .stopped
            }
        func date(_ ms: Int64) -> Date? { ms > 0 ? Date(timeIntervalSince1970: Double(ms) / 1000) : nil }
        var row = RigResourceRow(
            id: c.id, name: c.name.isEmpty ? String(c.id.prefix(12)) : c.name, image: RigFormat.shortImage(c.image),
            imageFull: c.image, state: c.state, phase: phase, family: c.family, ownerID: c.ownerID, trust: c.trust,
            cacheScope: c.cacheScope, labels: c.labels, created: date(c.createdUnixMs), started: date(c.startedUnixMs),
            finished: date(c.finishedUnixMs), exitCode: c.exitCode, oomKilled: c.oomKilled, restarts: Int(c.restarts),
            cpuLimit: c.limits.cpus > 0 ? c.limits.cpus : nil,
            memoryLimit: c.limits.memoryBytes > 0 ? c.limits.memoryBytes : nil,
            pidsLimit: c.limits.pids > 0 ? c.limits.pids : nil)
        if c.hasLatest {
            let l = c.latest
            row.cpu = l.hasCpuCores ? l.cpuCores : nil
            row.memory = l.hasMemWorkingSetBytes ? l.memWorkingSetBytes : (l.hasMemBytes ? l.memBytes : nil)
            row.memoryPeak = l.hasMemPeakBytes ? l.memPeakBytes : nil
            if l.hasMemMaxBytes { row.memoryLimit = l.memMaxBytes }
            row.pressureFull =
                l.hasMemPressureFullAvg10
                ? l.memPressureFullAvg10 : (l.hasMemPressureFullPct ? l.memPressureFullPct : nil)
            row.rootfs = l.hasRootfsBytes ? l.rootfsBytes : nil
            row.volumes = l.hasVolumesBytes ? l.volumesBytes : nil
            row.pids = l.hasPids ? l.pids : nil
            row.oomKills = l.hasOomKills ? l.oomKills : nil
        }
        if row.memoryLimit != nil, let machineMemory, row.memoryLimit! >= machineMemory { row.memoryLimit = nil }
        _ = machineCPUs
        if c.hasPressureGuard { row.guardState = RigPressureGuard(c.pressureGuard) }
        if c.hasSeries {
            let s = c.series
            row.cpuSeries = s.cpuCores
            row.memorySeries = s.memWorkingSetBytes.isEmpty ? s.memBytes : s.memWorkingSetBytes
            row.pressureSeries = s.memPressureFullAvg10.isEmpty ? s.memPressureFullPct : s.memPressureFullAvg10
            row.diskSeries = RigSeries.sum(s.rootfsBytes, s.volumesBytes)
            row.pidsSeries = s.pids
            row.oomKillSeries = s.memEventsOomKill
        }
        return row
    }
}

/// The containers of one job: a family, else what the labels attribute.
struct RigResourceGroup: Identifiable, Equatable, Sendable {
    var id: String
    var title: String
    /// Project, trust tier, run, kind: what the job is.
    var facts: [String]
    var rows: [RigResourceRow]

    var running: Int { rows.count(where: \.isRunning) }
    var cpu: Double? { sumLatest(\.cpu) }
    var memory: UInt64? {
        let values = rows.filter(\.isRunning).compactMap(\.memory)
        return values.isEmpty ? nil : values.reduce(0, &+)
    }
    var disk: UInt64? {
        let values = rows.filter(\.isRunning).compactMap(\.disk)
        return values.isEmpty ? nil : values.reduce(0, &+)
    }
    var pids: UInt64? {
        let values = rows.filter(\.isRunning).compactMap(\.pids)
        return values.isEmpty ? nil : values.reduce(0, &+)
    }
    var cpuSeries: [Double] { RigSeries.sum(rows.map(\.cpuSeries)) }
    var memorySeries: [Double] { RigSeries.sum(rows.map(\.memorySeries)) }
    var diskSeries: [Double] { RigSeries.sum(rows.map(\.diskSeries)) }
    var pidsSeries: [Double] { RigSeries.sum(rows.map(\.pidsSeries)) }
    var cpuLimit: Double? {
        let limits = rows.filter(\.isRunning).map(\.cpuLimit)
        return limits.isEmpty || limits.contains(nil) ? nil : limits.compactMap { $0 }.reduce(0, +)
    }
    var memoryLimit: UInt64? {
        let limits = rows.filter(\.isRunning).map(\.memoryLimit)
        return limits.isEmpty || limits.contains(nil) ? nil : limits.compactMap { $0 }.reduce(0, &+)
    }
    var notable: Bool { rows.contains { $0.guardState?.notable == true && $0.isRunning } }

    private func sumLatest(_ path: KeyPath<RigResourceRow, Double?>) -> Double? {
        let values = rows.filter(\.isRunning).compactMap { $0[keyPath: path] }
        return values.isEmpty ? nil : values.reduce(0, +)
    }
}

enum RigResourceSort: String, CaseIterable, Identifiable, Sendable {
    case name, image, state, cpu, memory, disk, pids
    var id: String { rawValue }

    var title: String {
        switch self {
        case .name: "Name"
        case .image: "Image"
        case .state: "State"
        case .cpu: "CPU"
        case .memory: "Memory"
        case .disk: "Disk"
        case .pids: "PIDs"
        }
    }

    /// Figures sort largest first on the first click; names A to Z.
    var defaultAscending: Bool { self == .name || self == .image }
}

struct RigResourceOrder: Equatable, Sendable {
    var key: RigResourceSort = .cpu
    var ascending = false

    mutating func select(_ key: RigResourceSort) {
        if self.key == key {
            ascending.toggle()
        } else {
            self.key = key
            ascending = key.defaultAscending
        }
    }
}

enum RigResourceGrouping {
    /// Where a container is listed: its engine family; else its compose
    /// project; else its runner pool and kind; else unattributed.
    static func key(for row: RigResourceRow) -> (id: String, title: String) {
        if !row.family.isEmpty { return ("family:" + row.family, row.family) }
        if let project = row.labels["com.docker.compose.project"], !project.isEmpty {
            return ("compose:" + project, "compose \(project)")
        }
        if let owner = row.project {
            let kind = row.kind ?? "containers"
            return ("owner:\(owner):\(kind)", "\(owner) · \(kind)")
        }
        return ("other", "Not attributed")
    }

    /// Whether a stopped container is still shown: within the engine's
    /// retention of its exit, or every one when asked.
    static func shows(_ row: RigResourceRow, now: Date, retain: TimeInterval, allStopped: Bool) -> Bool {
        if row.isRunning || allStopped { return true }
        if row.phase == .removed { return true }
        guard let finished = row.finished else { return false }
        return now.timeIntervalSince(finished) <= retain
    }

    static func groups(
        _ snapshot: RigResourceSnapshot, now: Date, order: RigResourceOrder, allStopped: Bool = false
    ) -> [RigResourceGroup] {
        let cpus = snapshot.machine.map { Double($0.cpus) }
        let memory = snapshot.machine.map(\.memoryBytes)
        var grouped: [String: RigResourceGroup] = [:]
        for container in snapshot.containers {
            let row = RigResourceRow.make(container, machineCPUs: cpus, machineMemory: memory)
            guard shows(row, now: now, retain: snapshot.retainExitedSeconds, allStopped: allStopped) else { continue }
            let key = key(for: row)
            if grouped[key.id] == nil {
                grouped[key.id] = RigResourceGroup(id: key.id, title: key.title, facts: facts(of: row), rows: [])
            }
            grouped[key.id]?.rows.append(row)
        }
        // A job is described by its attempt (or the container it is named
        // after), not by whichever step was listed first.
        for id in grouped.keys {
            guard let rows = grouped[id]?.rows,
                let lead = rows.first(where: { $0.kind == "attempt" || $0.name == $0.family })
            else { continue }
            grouped[id]?.facts = facts(of: lead)
        }
        return sort(Array(grouped.values), by: order, now: now)
    }

    static func facts(of row: RigResourceRow) -> [String] {
        var facts: [String] = []
        if let project = row.project { facts.append(project) }
        if !row.trust.isEmpty { facts.append(row.trust) }
        if let run = row.run { facts.append("run \(run)") }
        if facts.isEmpty, !row.cacheScope.isEmpty { facts.append(row.cacheScope) }
        return facts
    }

    /// Rows by `order` within each group, and the groups by the same key
    /// over their running members (names by title). Running rows come
    /// before stopped ones on a figure.
    static func sort(_ groups: [RigResourceGroup], by order: RigResourceOrder, now: Date) -> [RigResourceGroup] {
        let sortedGroups = groups.map { group -> RigResourceGroup in
            var group = group
            group.rows.sort { compare($0, $1, order: order, now: now) }
            return group
        }
        return sortedGroups.sorted { a, b in
            let ascending = order.ascending
            switch order.key {
            case .name, .image:
                let result = a.title.localizedStandardCompare(b.title)
                if result != .orderedSame {
                    return ascending ? result == .orderedAscending : result == .orderedDescending
                }
            case .state:
                if a.running != b.running { return ascending ? a.running < b.running : a.running > b.running }
            case .cpu, .memory, .disk, .pids:
                let x = groupValue(a, order.key) ?? -1
                let y = groupValue(b, order.key) ?? -1
                if x != y { return ascending ? x < y : x > y }
            }
            if a.running != b.running { return a.running > b.running }
            return a.title.localizedStandardCompare(b.title) == .orderedAscending
        }
    }

    static func groupValue(_ group: RigResourceGroup, _ key: RigResourceSort) -> Double? {
        switch key {
        case .cpu: group.cpu
        case .memory: group.memory.map { Double($0) }
        case .disk: group.disk.map { Double($0) }
        case .pids: group.pids.map { Double($0) }
        default: nil
        }
    }

    static func value(_ row: RigResourceRow, _ key: RigResourceSort) -> Double? {
        switch key {
        case .cpu: row.isRunning ? row.cpu : nil
        case .memory: row.isRunning ? row.memory.map { Double($0) } : nil
        case .disk: row.disk.map { Double($0) }
        case .pids: row.isRunning ? row.pids.map { Double($0) } : nil
        default: nil
        }
    }

    static func compare(_ a: RigResourceRow, _ b: RigResourceRow, order: RigResourceOrder, now: Date) -> Bool {
        let ascending = order.ascending
        switch order.key {
        case .name:
            let result = a.name.localizedStandardCompare(b.name)
            if result != .orderedSame { return ascending ? result == .orderedAscending : result == .orderedDescending }
        case .image:
            let result = a.image.localizedStandardCompare(b.image)
            if result != .orderedSame { return ascending ? result == .orderedAscending : result == .orderedDescending }
        case .state:
            // Running first (descending), then the youngest.
            if a.isRunning != b.isRunning { return ascending ? !a.isRunning : a.isRunning }
            let x = a.age(now: now) ?? .infinity
            let y = b.age(now: now) ?? .infinity
            if x != y { return ascending ? x > y : x < y }
        case .cpu, .memory, .disk, .pids:
            // A stopped row has no current figure: it goes last whatever the
            // direction.
            switch (value(a, order.key), value(b, order.key)) {
            case (let x?, let y?) where x != y: return ascending ? x < y : x > y
            case (.some, nil): return true
            case (nil, .some): return false
            default: break
            }
        }
        if a.isRunning != b.isRunning { return a.isRunning }
        return a.name.localizedStandardCompare(b.name) == .orderedAscending
    }

    /// The containers with the most CPU, or memory, now.
    static func top(_ snapshot: RigResourceSnapshot, by key: RigResourceSort, count: Int = 3) -> [RigResourceRow] {
        let cpus = snapshot.machine.map { Double($0.cpus) }
        let memory = snapshot.machine.map(\.memoryBytes)
        return snapshot.containers.map { RigResourceRow.make($0, machineCPUs: cpus, machineMemory: memory) }
            .filter { $0.isRunning && value($0, key) != nil }
            .sorted { (value($0, key) ?? 0, $1.name) > (value($1, key) ?? 0, $0.name) }
            .prefix(count).map { $0 }
    }
}

// MARK: - The machine

/// One figure of the machine for the aggregate strip: its sparkline, its
/// value now and what that is out of.
struct RigMachineMetric: Identifiable, Equatable, Sendable {
    enum Kind: String, Sendable {
        case cpu, memory, psiCPU, psiMemory, psiIO, osDisk, cacheDisk, diskRead, diskWrite, running
    }
    enum Tone: Equatable, Sendable { case normal, warning, danger }

    var kind: Kind
    var title: String
    var value: String
    var detail: String?
    var series: [Double]
    /// The top of the sparkline's scale (a capacity); nil scales to the
    /// series' own maximum.
    var scaleMax: Double?
    var tone: Tone = .normal
    /// The full sentence for the tooltip and VoiceOver.
    var help: String

    var id: String { kind.rawValue }
}

enum RigMachineMetrics {
    static func make(_ snapshot: RigResourceSnapshot) -> [RigMachineMetric] {
        guard let machine = snapshot.machine else { return [] }
        let latest = machine.hasLatest ? machine.latest : Micropod_V1_EngineMachineSample()
        let series = machine.hasSeries ? machine.series : Micropod_V1_EngineMachineSeries()
        var out: [RigMachineMetric] = []
        let cpus = Double(machine.cpus)

        let cpu = latest.hasCpuCores ? latest.cpuCores : nil
        out.append(
            RigMachineMetric(
                kind: .cpu, title: "CPU",
                value: cpu.map { "\(RigStatsFormat.cores($0)) of \(machine.cpus)" } ?? "—",
                detail: "vCPUs busy", series: series.cpuCores, scaleMax: cpus > 0 ? cpus : nil,
                tone: cpu.map { cpus > 0 && $0 / cpus >= 0.9 ? .warning : .normal } ?? .normal,
                help: cpu.map {
                    "The machine's CPUs busy: \(RigStatsFormat.cores($0)) of \(machine.cpus) vCPUs (containers \(RigStatsFormat.cores(latest.hasContainersCpuCores ? latest.containersCpuCores : nil)))"
                } ?? "Not sampled yet"))

        let used = latest.hasMemUsedBytes ? latest.memUsedBytes : nil
        let total = machine.memoryBytes
        out.append(
            RigMachineMetric(
                kind: .memory, title: "Memory",
                value: used.map { "\(RigStatsFormat.bytes($0)) of \(RigStatsFormat.bytes(total))" } ?? "—",
                detail: "in use", series: series.memUsedBytes, scaleMax: total > 0 ? Double(total) : nil,
                tone: used.map { total > 0 && Double($0) / Double(total) >= 0.9 ? .warning : .normal } ?? .normal,
                help: used.map {
                    "Memory in use (MemTotal − MemAvailable): \(RigStatsFormat.bytes($0)) of \(RigStatsFormat.bytes(total))"
                } ?? "Not sampled yet"))

        func psi(_ kind: RigMachineMetric.Kind, _ title: String, _ some: Double?, _ full: Double?, _ values: [Double])
            -> RigMachineMetric
        {
            let worst = Swift.max(some ?? 0, full ?? 0)
            var help = "\(title): share of the last \(Int(snapshot.intervalSeconds)) s some task waited"
            if let some { help += ": \(RigStatsFormat.percent(some))" }
            if let full { help += "; all tasks waited \(RigStatsFormat.percent(full))" }
            return RigMachineMetric(
                kind: kind, title: title, value: some.map(RigStatsFormat.percent) ?? "—",
                detail: full.map { "full \(RigStatsFormat.percent($0))" } ?? "some", series: values, scaleMax: 100,
                tone: worst >= 40 ? .danger : worst >= 10 ? .warning : .normal, help: help)
        }
        out.append(
            psi(
                .psiCPU, "CPU pressure", latest.hasCpuPressureSomePct ? latest.cpuPressureSomePct : nil, nil,
                series.cpuPressureSomePct))
        out.append(
            psi(
                .psiMemory, "Memory pressure", latest.hasMemPressureSomePct ? latest.memPressureSomePct : nil,
                latest.hasMemPressureFullPct ? latest.memPressureFullPct : nil, series.memPressureSomePct))
        out.append(
            psi(
                .psiIO, "IO pressure", latest.hasIoPressureSomePct ? latest.ioPressureSomePct : nil,
                latest.hasIoPressureFullPct ? latest.ioPressureFullPct : nil, series.ioPressureSomePct))

        func free(_ kind: RigMachineMetric.Kind, _ title: String, _ value: UInt64?, _ total: UInt64, _ s: [Double])
            -> RigMachineMetric
        {
            let share = value.map { total > 0 ? Double($0) / Double(total) : 1 }
            return RigMachineMetric(
                kind: kind, title: title, value: value.map { RigStatsFormat.bytes($0) } ?? "—",
                detail: total > 0 ? "free of \(RigStatsFormat.bytes(total))" : "free", series: s,
                scaleMax: total > 0 ? Double(total) : nil,
                tone: share.map { $0 < 0.1 ? .danger : $0 < 0.2 ? .warning : .normal } ?? .normal,
                help:
                    "\(title) free\(value.map { ": \(RigStatsFormat.bytes($0))" } ?? "")\(total > 0 ? " of \(RigStatsFormat.bytes(total))" : "")"
            )
        }
        out.append(
            free(
                .osDisk, "OS disk", latest.hasOsDiskFreeBytes ? latest.osDiskFreeBytes : nil,
                machine.osDiskTotalBytes, series.osDiskFreeBytes))
        if machine.cacheDiskTotalBytes > 0 || latest.hasCacheDiskFreeBytes {
            out.append(
                free(
                    .cacheDisk, "Cache disk", latest.hasCacheDiskFreeBytes ? latest.cacheDiskFreeBytes : nil,
                    machine.cacheDiskTotalBytes, series.cacheDiskFreeBytes))
        }

        func rate(
            _ kind: RigMachineMetric.Kind, _ title: String, _ os: Double?, _ cache: Double?, _ osSeries: [Double],
            _ cacheSeries: [Double]
        ) -> RigMachineMetric {
            let total: Double? = (os == nil && cache == nil) ? nil : (os ?? 0) + (cache ?? 0)
            var help = "\(title), both disks"
            if let os { help += ": OS \(RigStatsFormat.rate(os))" }
            if let cache { help += ", cache \(RigStatsFormat.rate(cache))" }
            help += ". The machine's own disk IO, whoever caused it: the guest does not account IO per container."
            return RigMachineMetric(
                kind: kind, title: title, value: total.map(RigStatsFormat.rate) ?? "—", detail: "OS + cache disk",
                series: RigSeries.sum(osSeries, cacheSeries), scaleMax: nil, help: help)
        }
        out.append(
            rate(
                .diskRead, "Disk read", latest.hasOsDiskReadBps ? latest.osDiskReadBps : nil,
                latest.hasCacheDiskReadBps ? latest.cacheDiskReadBps : nil, series.osDiskReadBps,
                series.cacheDiskReadBps))
        out.append(
            rate(
                .diskWrite, "Disk write", latest.hasOsDiskWriteBps ? latest.osDiskWriteBps : nil,
                latest.hasCacheDiskWriteBps ? latest.cacheDiskWriteBps : nil, series.osDiskWriteBps,
                series.cacheDiskWriteBps))

        let running = latest.hasContainersRunning ? latest.containersRunning : nil
        out.append(
            RigMachineMetric(
                kind: .running, title: "Running", value: running.map { "\($0)" } ?? "—", detail: "containers",
                series: series.containersRunning, scaleMax: nil,
                help: "Containers running at the latest sample\(running.map { ": \($0)" } ?? "")"))
        return out
    }
}

// MARK: - Formatting

enum RigStatsFormat {
    /// 0.004 → "0.00", 0.98 → "0.98", 12.34 → "12.3".
    static func cores(_ value: Double?) -> String {
        guard let value, value.isFinite else { return "—" }
        return String(format: value < 10 ? "%.2f" : "%.1f", Swift.max(0, value))
    }

    /// "0.98 cores" or "0.98 of 4 cores".
    static func cores(_ value: Double?, limit: Double?) -> String {
        guard let value, value.isFinite else { return "—" }
        guard let limit, limit > 0 else { return "\(cores(value)) cores" }
        return "\(cores(value)) of \(trimmed(limit)) cores"
    }

    /// Binary units, as memory limits are set: 512 MiB, 1.5 GiB.
    static func bytes(_ value: UInt64) -> String {
        let units = ["B", "KiB", "MiB", "GiB", "TiB"]
        var v = Double(value)
        var unit = 0
        while v >= 1024, unit < units.count - 1 {
            v /= 1024
            unit += 1
        }
        if unit == 0 { return "\(value) B" }
        return "\(String(format: v < 10 ? "%.2f" : v < 100 ? "%.1f" : "%.0f", v)) \(units[unit])"
    }

    static func bytes(_ value: UInt64?) -> String { value.map { bytes($0) } ?? "—" }
    static func bytes(_ value: Double?) -> String {
        guard let value, value.isFinite else { return "—" }
        return bytes(UInt64(Swift.max(0, value)))
    }

    /// Bytes per second: 0 B/s, 12.3 MiB/s.
    static func rate(_ value: Double) -> String {
        guard value.isFinite else { return "—" }
        return value < 1 ? "0 B/s" : "\(bytes(UInt64(value)))/s"
    }

    /// 4.123 → "4.1%", 62 → "62%", 0 → "0%".
    static func percent(_ value: Double) -> String {
        guard value.isFinite else { return "—" }
        if value == 0 { return "0%" }
        return value < 10 ? String(format: "%.1f%%", value) : String(format: "%.0f%%", value)
    }

    static func count(_ value: UInt64?) -> String { value.map { $0.formatted() } ?? "—" }

    /// 4 → "4", 1.5 → "1.5".
    static func trimmed(_ value: Double) -> String {
        value == value.rounded() ? String(Int(value)) : String(format: "%.2g", value)
    }

    /// A retention as it is set: 1800 → "30 min", 5400 → "90 min", 86400 → "24 h".
    static func minutes(_ seconds: Double) -> String {
        let minutes = Int((seconds / 60).rounded())
        return minutes >= 120 && minutes % 60 == 0 ? "\(minutes / 60) h" : "\(minutes) min"
    }

    /// An age as a list cell has room for: 42 s, 6 m, 2 h 5 m, 3 d 4 h.
    static func age(_ seconds: TimeInterval) -> String {
        let s = Swift.max(0, Int(seconds))
        if s < 60 { return "\(s) s" }
        if s < 3600 { return "\(s / 60) m" }
        if s < 86_400 { return "\(s / 3600) h \(s % 3600 / 60) m" }
        return "\(s / 86_400) d \(s % 86_400 / 3600) h"
    }

    /// "up 12 m", "exited 137 · 3 m ago", "removed" (one removed while it
    /// ran has no exit to date).
    static func state(_ row: RigResourceRow, now: Date) -> String {
        let age = row.age(now: now).map(age)
        switch row.phase {
        case .running, .starting: return age.map { "up \($0)" } ?? row.state
        case .paused: return "paused"
        case .stopped, .removed:
            guard row.finished != nil else { return row.phase == .removed ? "removed" : row.state }
            return "\(row.phase == .removed ? "removed" : row.state) \(row.exitCode)\(age.map { " · \($0) ago" } ?? "")"
        }
    }
}
