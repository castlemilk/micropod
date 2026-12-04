import Foundation
import MicropodCore
import MicropodRuntime
import SwiftUI

// Pure mapping from what the routes answered to what the menu bar and the
// Rig tab show. No I/O here: RigMonitor feeds it, tests feed it fixtures.

// MARK: - Indicator

/// The rig at a glance, for the menu-bar icon.
enum RigIndicator: String, Equatable, Sendable {
    /// The machine serves and runs containers.
    case running
    /// The machine serves and runs none.
    case idle
    /// Under pressure, out of headroom, or starting/stopping.
    case busy
    /// Failed, not answering, the watchdog sees a sick guest, or the engine
    /// keeps failing to list.
    case unhealthy
    /// Stopped or not set up.
    case stopped

    var color: Color {
        switch self {
        case .running: Tokens.Palette.success
        case .idle, .stopped: Tokens.Palette.tertiary
        case .busy: Tokens.Palette.warning
        case .unhealthy: Tokens.Palette.danger
        }
    }

    var title: String {
        switch self {
        case .running: "running"
        case .idle: "idle"
        case .busy: "busy"
        case .unhealthy: "unhealthy"
        case .stopped: "stopped"
        }
    }

    /// The icon's mark beside the count: a filled dot, a hollow ring while
    /// idle or stopped, and a triangle when unhealthy, so the state reads
    /// without colour too.
    var symbol: String {
        switch self {
        case .running, .busy: "circle.fill"
        case .idle, .stopped: "circle"
        case .unhealthy: "exclamationmark.triangle.fill"
        }
    }
}

struct RigHealth: Equatable, Sendable {
    var indicator: RigIndicator
    /// Why, most important first ("guest hung since 10:43").
    var reasons: [String]

    /// Engine listings that may fail in a row before the rig is unhealthy:
    /// one miss under load is not an outage.
    static let engineFailuresBeforeUnhealthy = 2

    static func derive(
        phase: MachineModel.Phase, watchdogHealth: String?, engineFailures: Int, engineError: String?,
        running: Int, capacity: Micropod_V1_MachineCapacity?
    ) -> RigHealth {
        switch phase {
        case .failed: return RigHealth(indicator: .unhealthy, reasons: ["machine failed"])
        case .notReady: return RigHealth(indicator: .unhealthy, reasons: ["machine not answering"])
        case .unavailable: return RigHealth(indicator: .unhealthy, reasons: ["machine status unavailable"])
        case .stopped: return RigHealth(indicator: .stopped, reasons: ["machine stopped"])
        case .notInstalled: return RigHealth(indicator: .stopped, reasons: ["engine not set up yet"])
        case .starting: return RigHealth(indicator: .busy, reasons: ["machine starting"])
        case .stopping: return RigHealth(indicator: .busy, reasons: ["machine stopping"])
        case .running: break
        }
        var unhealthy: [String] = []
        if let watchdogHealth, !watchdogHealth.isEmpty, watchdogHealth != "ok" {
            unhealthy.append("watchdog: guest \(watchdogHealth)")
        }
        if engineFailures >= engineFailuresBeforeUnhealthy {
            unhealthy.append("engine not answering\(engineError.map { ": \($0)" } ?? "")")
        }
        if !unhealthy.isEmpty { return RigHealth(indicator: .unhealthy, reasons: unhealthy) }
        var busy: [String] = []
        if let capacity {
            if capacity.headroom.underPressure {
                busy.append(
                    "under pressure"
                        + (capacity.headroom.reasons.isEmpty
                            ? "" : ": " + capacity.headroom.reasons.joined(separator: ", ")))
            } else if capacity.hasHeadroom, capacity.headroom.containers == 0 {
                busy.append("no headroom (\(capacity.headroom.limitedBy))")
            }
            if capacity.usage.cpuBusyFraction >= 0.85 {
                busy.append("CPU \(Int(capacity.usage.cpuBusyFraction * 100))% busy")
            }
            if !capacity.host.memoryPressure.isEmpty, capacity.host.memoryPressure != "normal" {
                busy.append("Mac memory pressure \(capacity.host.memoryPressure)")
            }
        }
        if !busy.isEmpty { return RigHealth(indicator: .busy, reasons: busy) }
        return running > 0
            ? RigHealth(indicator: .running, reasons: ["\(running) running"])
            : RigHealth(indicator: .idle, reasons: ["no containers running"])
    }
}

// MARK: - Machine

struct RigFact: Identifiable, Equatable, Sendable {
    enum Tone: Equatable, Sendable { case normal, good, warning, danger }
    var id: String { label }
    var label: String
    var value: String
    var tone: Tone = .normal
    /// The full sentence behind a shortened value.
    var detail: String? = nil
}

enum RigMachineFacts {
    static func make(
        status: Micropod_V1_HVFMachineStatus?, record: RigMachineRecord?, update: Micropod_V1_HVFUpdateStatus?,
        version: RigEngineVersion?, capacity: Micropod_V1_MachineCapacity?, now: Date
    ) -> [RigFact] {
        var facts: [RigFact] = []
        let state = record?.state
        let running = status?.readiness == "running" || status?.phase == "running" || state?.phase == .running

        // Payload: what runs, and what is staged.
        let payloadVersion =
            update.flatMap { $0.hasRunningVersion ? $0.runningVersion : nil } ?? state?.loadedPayloadVersion
            ?? status.flatMap { $0.hasPayloadVersion ? $0.payloadVersion : nil }
        let revision =
            update.flatMap { $0.hasRunningRevision ? $0.runningRevision : nil } ?? state?.loadedPayloadRevision
        if let payloadVersion {
            var value = [payloadVersion, revision].compactMap { $0 }.joined(separator: " · ")
            var tone = RigFact.Tone.normal
            if status?.updatePending == true || update?.updatePending == true {
                let staged =
                    status.flatMap { $0.hasStagedVersion ? $0.stagedVersion : nil }
                    ?? update.flatMap { $0.hasStaged && !$0.staged.version.isEmpty ? $0.staged.version : nil }
                value += " · update \(staged ?? "staged") pending"
                tone = .warning
            }
            facts.append(RigFact(label: "Payload", value: value, tone: tone))
        }
        if let commit = version?.shortCommit {
            var value = commit
            var tone = RigFact.Tone.normal
            if let revision, !revision.isEmpty {
                if version?.gitCommit?.hasPrefix(revision) == true {
                    value += " · matches payload"
                } else {
                    value += " · payload is \(revision)"
                    tone = .warning
                }
            }
            facts.append(RigFact(label: "Engine", value: value, tone: tone))
            if let api = version?.apiVersion {
                facts.append(
                    RigFact(label: "Docker API", value: "\(version?.minAPIVersion.map { "\($0)–" } ?? "")\(api)"))
            }
        }
        if running, let since = state?.readyAt ?? state?.startedAt {
            facts.append(
                RigFact(
                    label: "Uptime",
                    value: "\(RigFormat.duration(now.timeIntervalSince(since))) (since \(RigFormat.clock(since)))"))
        }
        if let state {
            let watchdog = state.watchdogRestarts ?? 0
            var value = "\(state.restartCount) VMM restart\(state.restartCount == 1 ? "" : "s")"
            if state.watchdogMode != nil { value += " · \(watchdog) by the watchdog" }
            var detail: String?
            if let reason = state.lastExitReason {
                value += " · last: \(reason)"
                detail = state.lastExitMeaning.map { "\(reason): \($0)" } ?? reason
            }
            facts.append(
                RigFact(
                    label: "Restarts", value: value, tone: state.restartCount > 0 ? .warning : .normal, detail: detail))
            if let mode = state.watchdogMode {
                var value = mode
                var tone = RigFact.Tone.normal
                if running, let health = state.health {
                    value += " · guest \(health)"
                    if let since = state.healthSince { value += " since \(RigFormat.clock(since))" }
                    tone = health == "ok" ? .good : .danger
                } else if mode == "off" {
                    tone = .warning
                }
                facts.append(RigFact(label: "Watchdog", value: value, tone: tone))
            }
            if let reach = state.hostReach, !reach.isEmpty {
                let word = reach.split(separator: ":", maxSplits: 1).first.map(String.init) ?? reach
                facts.append(
                    RigFact(label: "Host reach", value: word, tone: word == "refused" ? .good : .warning, detail: reach)
                )
            }
        }
        if state?.watchdogMode != nil || record?.lastIncident != nil {
            if let incident = record?.lastIncident {
                var value = incident.event
                if let at = incident.at { value += " \(RigFormat.clock(at))" }
                if let seconds = incident.seconds { value += " · after \(seconds) s" }
                facts.append(
                    RigFact(
                        label: "Last decision", value: value, tone: incident.event == "restart" ? .warning : .normal,
                        detail: incident.evidence))
            } else {
                facts.append(RigFact(label: "Last decision", value: "none recorded"))
            }
        }
        if let capacity, capacity.cpus > 0 {
            var value = "\(capacity.cpus) vCPU · \(ByteFormat.string(capacity.memoryBytes))"
            if capacity.hasUsage {
                value += String(
                    format: " · %.1f CPU busy · load %.1f", capacity.usage.cpuBusyCpus, capacity.usage.load1)
            }
            facts.append(RigFact(label: "Compute", value: value))
            if capacity.hasOsDisk {
                facts.append(diskFact("OS disk", free: capacity.osDisk.freeBytes, total: capacity.osDisk.totalBytes))
            }
            if capacity.hasCacheDisk {
                facts.append(
                    diskFact("Cache disk", free: capacity.cacheDisk.freeBytes, total: capacity.cacheDisk.totalBytes))
            }
        } else if let status, status.hasCacheDisk, status.cacheDisk.hasFreeBytes, status.cacheDisk.hasSizeBytes {
            facts.append(diskFact("Cache disk", free: status.cacheDisk.freeBytes, total: status.cacheDisk.sizeBytes))
        }
        if let status, status.hasAutostart {
            let autostart = status.autostart
            let value = autostart.enabled ? "on\(autostart.loaded ? " · loaded" : " · not loaded")" : "off"
            facts.append(
                RigFact(
                    label: "Autostart", value: value, tone: autostart.hasProblem ? .warning : .normal,
                    detail: autostart.summary))
        }
        return facts
    }

    private static func diskFact(_ label: String, free: UInt64, total: UInt64) -> RigFact {
        let share = total > 0 ? Double(free) / Double(total) : 1
        return RigFact(
            label: label, value: "\(ByteFormat.string(free)) free of \(ByteFormat.string(total))",
            tone: share < 0.1 ? .danger : share < 0.2 ? .warning : .normal)
    }
}

// MARK: - Containers

/// What a polled stats pair gave for one running container.
struct RigContainerUsage: Equatable, Sendable {
    var cores: Double?
    var memoryBytes: UInt64
    var sampledAt: Date
}

struct RigContainerRow: Identifiable, Equatable, Sendable {
    var id: String
    var name: String
    var image: String
    var state: String
    var status: String
    var age: TimeInterval?
    var cores: Double?
    var memoryBytes: UInt64?
    /// The tier and whether the creator named it (else the policy default).
    var trust: String
    var trustFromLabel: Bool
    var scope: String?
    var kind: String?
    var owner: String?
    var exitCode: Int?
}

struct RigContainerGroup: Identifiable, Equatable, Sendable {
    var id: String
    var title: String
    var subtitle: String?
    var rows: [RigContainerRow]
    /// The engine's own count for the family (it includes containers made
    /// through the job's Docker socket that the listing cannot attribute).
    var familyRunning: Int?
    var familyTotal: Int?
    var requestedMemoryBytes: Int64?

    var running: Int { rows.count { $0.state == "running" } }
    var cores: Double? {
        let values = rows.compactMap(\.cores)
        return values.isEmpty ? nil : values.reduce(0, +)
    }
    var memoryBytes: UInt64? {
        let values = rows.compactMap(\.memoryBytes)
        return values.isEmpty ? nil : values.reduce(0, &+)
    }
}

struct RigContainerCounts: Equatable, Sendable {
    var running = 0
    var created = 0
    var exited = 0
    var paused = 0
    var other = 0
    var total = 0
    var exitedNonZero = 0
    var maxContainers: UInt32?
    var familyMax: UInt32?
    var headroom: UInt32?
    var limitedBy: String?
    var requestedMemoryBytes: Int64?

    var summary: String {
        var parts = ["\(running) running"]
        if created > 0 { parts.append("\(created) created") }
        if exited > 0 { parts.append("\(exited) exited\(exitedNonZero > 0 ? " (\(exitedNonZero) failed)" : "")") }
        if paused > 0 { parts.append("\(paused) paused") }
        if other > 0 { parts.append("\(other) other") }
        return parts.joined(separator: " · ")
    }

    var limits: String? {
        var parts: [String] = []
        if let maxContainers { parts.append("limit \(maxContainers)") }
        if let familyMax { parts.append("\(familyMax) per job socket") }
        if let headroom { parts.append("room for \(headroom) more\(limitedBy.map { " (by \($0))" } ?? "")") }
        return parts.isEmpty ? nil : parts.joined(separator: " · ")
    }
}

enum RigContainerGrouping {
    static func counts(_ containers: [RigContainer], capacity: Micropod_V1_MachineCapacity?) -> RigContainerCounts {
        var counts = RigContainerCounts()
        for container in containers {
            counts.total += 1
            switch container.state {
            case "running": counts.running += 1
            case "created": counts.created += 1
            case "exited", "dead":
                counts.exited += 1
                if let code = container.exitCode, code != 0 { counts.exitedNonZero += 1 }
            case "paused": counts.paused += 1
            default: counts.other += 1
            }
        }
        if let capacity {
            if capacity.maxContainers > 0 { counts.maxContainers = capacity.maxContainers }
            if capacity.familyContainersMax > 0 { counts.familyMax = capacity.familyContainersMax }
            if capacity.hasHeadroom {
                counts.headroom = capacity.headroom.containers
                counts.limitedBy = capacity.headroom.limitedBy.isEmpty ? nil : capacity.headroom.limitedBy
            }
            if capacity.containers.requestedMemoryBytes > 0 {
                counts.requestedMemoryBytes = capacity.containers.requestedMemoryBytes
            }
        }
        return counts
    }

    /// The group a container belongs to: its family label; else its own
    /// name when it owns a job socket (the engine names that family after
    /// it); else its compose project; else its runner pool; else nothing
    /// the listing can attribute.
    static func key(for container: RigContainer, families: Set<String>) -> (id: String, title: String) {
        if let family = container.familyLabel { return ("family:" + family, family) }
        if families.contains(container.name) || container.kind == "attempt" {
            return ("family:" + container.name, container.name)
        }
        if let project = container.composeProject { return ("compose:" + project, "compose \(project)") }
        if let owner = container.owner {
            let kind = container.kind ?? "containers"
            return ("owner:\(owner):\(kind)", "\(owner) · \(kind)")
        }
        return ("other", "Not attributed")
    }

    static func groups(
        _ containers: [RigContainer], capacity: Micropod_V1_MachineCapacity?, usage: [String: RigContainerUsage],
        defaultTrust: String?, now: Date, includeStopped: Bool = false
    ) -> [RigContainerGroup] {
        let familyRows = capacity?.containers.families ?? []
        let families = Set(familyRows.map(\.name).filter { !$0.isEmpty && $0 != "(other)" })
        var grouped: [String: RigContainerGroup] = [:]
        var order: [String] = []
        for container in containers where includeStopped || container.isRunning {
            let key = key(for: container, families: families)
            let sample = usage[container.id]
            let row = RigContainerRow(
                id: container.id, name: container.name, image: container.shortImage, state: container.state,
                status: container.status,
                age: container.created > 0 ? now.timeIntervalSince1970 - Double(container.created) : nil,
                cores: container.isRunning ? sample?.cores : nil,
                memoryBytes: container.isRunning ? sample?.memoryBytes : nil,
                trust: container.trustLabel ?? defaultTrust ?? "policy default",
                trustFromLabel: container.trustLabel != nil,
                scope: container.cacheScope, kind: container.kind, owner: container.owner, exitCode: container.exitCode)
            if grouped[key.id] == nil {
                order.append(key.id)
                let family = key.id.hasPrefix("family:") ? familyRows.first { "family:" + $0.name == key.id } : nil
                let subtitle = [container.owner, container.kind].compactMap { $0 }.joined(separator: " · ")
                grouped[key.id] = RigContainerGroup(
                    id: key.id, title: key.title, subtitle: subtitle.isEmpty ? nil : subtitle, rows: [],
                    familyRunning: family.map { Int($0.running) }, familyTotal: family.map { Int($0.total) },
                    requestedMemoryBytes: family.map(\.requestedMemoryBytes))
            }
            grouped[key.id]?.rows.append(row)
        }
        return order.compactMap { grouped[$0] }.map { group in
            var group = group
            group.rows.sort { ($0.cores ?? -1, $1.name) > ($1.cores ?? -1, $0.name) }
            return group
        }
        .sorted { lhs, rhs in
            if lhs.running != rhs.running { return lhs.running > rhs.running }
            if (lhs.cores ?? -1) != (rhs.cores ?? -1) { return (lhs.cores ?? -1) > (rhs.cores ?? -1) }
            return lhs.title.localizedStandardCompare(rhs.title) == .orderedAscending
        }
    }
}

// MARK: - Starts and failures

struct RigStartFacts: Equatable, Sendable {
    var p50Ms: Int?
    var p95Ms: Int?
    /// How many of the latest starts p50/p95 are over.
    var sampled: Int?
    var total: Int?
    var inFlight: Int?
    var maxMs: Int?
    var teardownP50: String?
    var teardownP95: String?
    var runtimeFailures: Int?
    var serverErrors: Int?
    /// The latest engine errors (5xx or a failed run), newest first.
    var recentErrors: [String] = []

    var startLine: String? {
        guard let p50Ms, let p95Ms else { return nil }
        var line = "p50 \(p50Ms) ms · p95 \(p95Ms) ms"
        if let sampled { line += " over \(sampled)" }
        return line
    }

    static func make(capacity: Micropod_V1_MachineCapacity?, metrics: RigEngineMetrics?) -> RigStartFacts {
        var facts = RigStartFacts()
        if let capacity, capacity.hasEngine, capacity.engine.startsSampled > 0 {
            facts.p50Ms = Int(capacity.engine.startP50Ms)
            facts.p95Ms = Int(capacity.engine.startP95Ms)
            facts.sampled = Int(capacity.engine.startsSampled)
            facts.inFlight = Int(capacity.engine.startsInFlight + capacity.engine.createsInFlight)
        }
        if let metrics {
            if let start = metrics.startMsHistogram {
                facts.total = start.count
                facts.maxMs = start.maxMs
                if facts.p50Ms == nil, let p50 = percentile(start, 0.5) { facts.p50Ms = p50 }
                if facts.p95Ms == nil, let p95 = percentile(start, 0.95) { facts.p95Ms = p95 }
            }
            if let teardown = metrics.teardownMsHistogram {
                facts.teardownP50 = percentile(teardown, 0.5).map { "≤ \($0) ms" }
                facts.teardownP95 = percentile(teardown, 0.95).map { "≤ \($0) ms" }
            }
            facts.runtimeFailures = metrics.runtimeFailures
            if let errors5xx = metrics.api?.errors5xx {
                let unsupported = metrics.api?.notImplemented501 ?? 0
                facts.serverErrors = max(0, errors5xx - unsupported)
            }
            facts.recentErrors = (metrics.recentIssues ?? [])
                .filter { (($0.status ?? 0) >= 500 && ($0.status ?? 0) != 501) || $0.source == "runtime" }
                .sorted { ($0.tsUnixNs ?? 0) > ($1.tsUnixNs ?? 0) }
                .prefix(5)
                .map { issue in
                    let route = [issue.method, issue.route].compactMap { $0 }.joined(separator: " ")
                    let message = issue.message ?? "error"
                    return route.isEmpty ? message : "\(route): \(message)"
                }
        }
        return facts
    }

    /// The smallest bucket bound holding the `q` quantile of a cumulative
    /// histogram: an upper bound, not an exact percentile.
    static func percentile(_ histogram: RigEngineMetrics.Histogram, _ q: Double) -> Int? {
        guard let count = histogram.count, count > 0, let buckets = histogram.leMs else { return nil }
        let target = Double(count) * q
        let bounds = buckets.compactMap { key, value in Int(key).map { ($0, value) } }.sorted { $0.0 < $1.0 }
        for (bound, cumulative) in bounds where Double(cumulative) >= target { return bound }
        return histogram.maxMs
    }
}

// MARK: - Caches

struct RigCacheScopeRow: Identifiable, Equatable, Sendable {
    var id: String { scope }
    var scope: String
    var tools: [String]
    var bytes: UInt64
    var files: UInt64
    var units: Int
    var lastUsed: Date?
    var inUse: Int
    var dirty: Int
    var readers: Int?
    /// Every job reads it (the shared L0 `global` scope, the policy default).
    var shared: Bool
}

struct RigCacheToolRow: Identifiable, Equatable, Sendable {
    var id: String { kind }
    var kind: String
    var bytes: UInt64
    var files: UInt64
    var units: Int
    var inUse: Int
}

struct RigSealedFacts: Equatable, Sendable {
    struct Toolchain: Equatable, Sendable, Identifiable {
        var id: String
        var goVersion: String?
        var reference: String
        var pinned: Bool
    }
    struct Generation: Equatable, Sendable, Identifiable {
        var id: String { "\(key)/\(series)" }
        var key: String
        var series: String
        var current: String?
        var bytes: UInt64?
        var files: UInt64?
        var published: Date?
    }
    struct Failure: Equatable, Sendable, Identifiable {
        var id: String
        var what: String
        var reason: String
        var retryAt: Date?
        var failures: Int?
    }

    var mode: String
    var whyNot: String?
    var toolchains: [Toolchain]
    var generations: [Generation]
    var usedBytes: UInt64?
    var maxBytes: UInt64?
    var heldBytes: UInt64?
    var queued: Int
    var queue: [String]
    var running: String?
    var published: Int
    var failed: [Failure]
    var lastPublish: Date?
}

struct RigCacheFacts: Equatable, Sendable {
    var unavailable: String?
    var totalBytes: UInt64?
    var budgetBytes: UInt64?
    var files: UInt64?
    var scopeCount: Int?
    var unitCount: Int?
    var inUse: Int?
    var dirty: Int?
    var l0Bytes: UInt64?
    var l1Bytes: UInt64?
    var scopes: [RigCacheScopeRow] = []
    var tools: [RigCacheToolRow] = []
    /// The shared L0 stores with content.
    var l0Units: [RigCacheReport.Unit] = []
    var sealed: RigSealedFacts?
    var evictions: String?
    var defaultScope: String?

    /// 0…1 of the budget.
    var utilization: Double? {
        guard let totalBytes, let budgetBytes, budgetBytes > 0 else { return nil }
        return min(1, Double(totalBytes) / Double(budgetBytes))
    }

    var totalLine: String? {
        guard let totalBytes else { return nil }
        var line = ByteFormat.string(totalBytes)
        if let budgetBytes { line += " of \(ByteFormat.string(budgetBytes))" }
        if let files { line += " · \(files.formatted()) files" }
        return line
    }

    static func make(_ report: RigCacheReport?, now: Date) -> RigCacheFacts {
        guard let report else { return RigCacheFacts() }
        var facts = RigCacheFacts(unavailable: report.unavailable)
        facts.totalBytes = report.totals?.totalBytes
        facts.budgetBytes = report.budget?.maxBytes ?? report.policy?.maxBytes
        facts.files = report.totals?.totalFiles
        facts.scopeCount = report.totals?.scopeCount
        facts.unitCount = report.totals?.unitCount
        facts.inUse = report.totals?.inUseCount
        facts.dirty = report.totals?.dirtyCount
        facts.l0Bytes = report.totals?.l0Bytes
        facts.l1Bytes = report.totals?.l1Bytes
        let units = report.units ?? []
        facts.defaultScope = nil
        var scopes: [String: RigCacheScopeRow] = [:]
        var tools: [String: RigCacheToolRow] = [:]
        for unit in units {
            var scope =
                scopes[unit.scope]
                ?? RigCacheScopeRow(
                    scope: unit.scope, tools: [], bytes: 0, files: 0, units: 0, lastUsed: nil, inUse: 0, dirty: 0,
                    readers: nil, shared: unit.scope == "global")
            if !scope.tools.contains(unit.kind) { scope.tools.append(unit.kind) }
            scope.bytes &+= unit.bytes
            scope.files &+= unit.files ?? 0
            scope.units += 1
            if let last = unit.lastUsedUnix, last > 0 {
                let date = Date(timeIntervalSince1970: TimeInterval(last))
                scope.lastUsed = max(scope.lastUsed ?? date, date)
            }
            if unit.inUse == true { scope.inUse += 1 }
            if unit.dirty == true { scope.dirty += 1 }
            if let readers = unit.readers { scope.readers = (scope.readers ?? 0) + readers }
            scopes[unit.scope] = scope

            var tool = tools[unit.kind] ?? RigCacheToolRow(kind: unit.kind, bytes: 0, files: 0, units: 0, inUse: 0)
            tool.bytes &+= unit.bytes
            tool.files &+= unit.files ?? 0
            tool.units += 1
            if unit.inUse == true { tool.inUse += 1 }
            tools[unit.kind] = tool
        }
        facts.scopes = scopes.values.sorted {
            $0.bytes != $1.bytes ? $0.bytes > $1.bytes : ($0.lastUsed ?? .distantPast) > ($1.lastUsed ?? .distantPast)
        }
        facts.tools = tools.values.sorted { $0.bytes != $1.bytes ? $0.bytes > $1.bytes : $0.kind < $1.kind }
        facts.l0Units = units.filter { $0.layer == "L0" && $0.bytes > 0 }.sorted { $0.bytes > $1.bytes }
        facts.sealed = report.sealed.map { sealed(from: $0) }
        if let evictions = report.evictions {
            var line = "\(evictions.evictions ?? 0) eviction\(evictions.evictions == 1 ? "" : "s")"
            if let units = evictions.evictedUnits, units > 0 {
                line += " · \(units) units, \(ByteFormat.string(evictions.evictedBytes ?? 0))"
            }
            if let last = evictions.lastSweepUnix, last > 0 {
                line += " · last sweep \(RigFormat.ago(Date(timeIntervalSince1970: TimeInterval(last)), now: now))"
                if let reason = evictions.lastSweepReason { line += " (\(reason))" }
            } else {
                line += " · no sweep since the engine started"
            }
            facts.evictions = line
        }
        return facts
    }

    static func sealed(from report: RigCacheReport.Sealed) -> RigSealedFacts {
        let keys = report.keys ?? []
        var generations: [RigSealedFacts.Generation] = []
        var failed: [RigSealedFacts.Failure] = []
        var published = 0
        var lastPublish: Int64 = 0
        for key in keys {
            let short = String(key.key.prefix(12))
            for (name, series) in (key.series ?? [:]).sorted(by: { $0.key < $1.key }) {
                generations.append(
                    .init(
                        key: short, series: name, current: series.current, bytes: series.bytes, files: series.files,
                        published: series.published.map { Date(timeIntervalSince1970: TimeInterval($0)) }))
                lastPublish = max(lastPublish, series.published ?? 0)
            }
            for batch in key.batches ?? [] {
                switch batch.status {
                case "published":
                    published += 1
                    lastPublish = max(lastPublish, batch.published ?? 0)
                case "failed":
                    let what = [batch.kind, batch.config, batch.scope].compactMap { $0 }.joined(separator: " ")
                    failed.append(
                        .init(
                            id: batch.id, what: what.isEmpty ? batch.id : what, reason: batch.reason ?? "failed",
                            retryAt: batch.failedUntil.map { Date(timeIntervalSince1970: TimeInterval($0)) },
                            failures: batch.failures))
                default: break
                }
            }
        }
        return RigSealedFacts(
            mode: report.mode ?? "off", whyNot: report.modulesWhyNot,
            toolchains: keys.map {
                .init(
                    id: $0.key, goVersion: $0.goVersion, reference: RigFormat.shortImage($0.ref ?? $0.key),
                    pinned: $0.pinned ?? false)
            },
            generations: generations, usedBytes: report.usedBytes, maxBytes: report.maxBytes,
            heldBytes: report.heldBytes, queued: report.queueDepth ?? report.queue?.count ?? 0,
            queue: report.queue ?? [],
            running: report.running.flatMap { $0.isEmpty ? nil : $0 }, published: published, failed: failed,
            lastPublish: lastPublish > 0 ? Date(timeIntervalSince1970: TimeInterval(lastPublish)) : nil)
    }
}

/// Images, volumes, the BuildKit cache and writable layers (`/system/df`).
struct RigStorageFacts: Equatable, Sendable {
    var images: Int?
    var layersBytes: Int64?
    var volumes: Int?
    var volumesBytes: Int64?
    var buildRecords: Int?
    var buildBytes: Int64?
    var buildInUse: Int?
    var writableBytes: Int64?

    static func make(_ usage: RigDiskUsage?) -> RigStorageFacts {
        guard let usage else { return RigStorageFacts() }
        func sum(_ values: [Int64?]) -> Int64 { values.compactMap { $0 }.reduce(0) { $0 &+ max(0, $1) } }
        return RigStorageFacts(
            images: usage.images?.count, layersBytes: usage.layersSize, volumes: usage.volumes?.count,
            volumesBytes: usage.volumes.map { sum($0.map { $0.usage?.size }) },
            buildRecords: usage.buildCache?.count, buildBytes: usage.buildCache.map { sum($0.map(\.size)) },
            buildInUse: usage.buildCache?.count { $0.inUse == true },
            writableBytes: usage.containers.map { sum($0.map(\.sizeRw)) })
    }
}

// MARK: - Activity

struct RigActivity: Identifiable, Equatable, Sendable {
    let id: UUID
    var at: Date
    var level: ActivityEntry.Level
    var category: String
    var message: String

    init(at: Date, level: ActivityEntry.Level = .info, category: String, message: String) {
        id = UUID()
        self.at = at
        self.level = level
        self.category = category
        self.message = message
    }

    static func == (lhs: RigActivity, rhs: RigActivity) -> Bool {
        lhs.at == rhs.at && lhs.level == rhs.level && lhs.category == rhs.category && lhs.message == rhs.message
    }
}

/// The parts of one poll that activity is derived from.
struct RigObservation: Equatable, Sendable {
    struct Container: Equatable, Sendable {
        var name: String
        var state: String
        var exitCode: Int?
    }
    var containers: [String: Container]? = nil
    /// Sealed store batch id → status.
    var batches: [String: String]? = nil
    var evictedUnits: Int? = nil
    var restarts: Int? = nil
    var watchdogRestarts: Int? = nil
    var health: String? = nil
    var newestIssue: Int64? = nil

    static func make(
        containers: [RigContainer]?, caches: RigCacheReport?, record: RigMachineRecord?, metrics: RigEngineMetrics?
    ) -> RigObservation {
        RigObservation(
            containers: containers.map { list in
                Dictionary(
                    list.map { ($0.id, Container(name: $0.name, state: $0.state, exitCode: $0.exitCode)) },
                    uniquingKeysWith: { first, _ in first })
            },
            batches: caches?.sealed.map { sealed in
                Dictionary(
                    (sealed.keys ?? []).flatMap { $0.batches ?? [] }.map { ($0.id, $0.status ?? "") },
                    uniquingKeysWith: { first, _ in first })
            },
            evictedUnits: caches?.evictions?.evictedUnits, restarts: record?.state?.restartCount,
            watchdogRestarts: record?.state?.watchdogRestarts, health: record?.state?.health,
            newestIssue: metrics?.recentIssues?.compactMap(\.tsUnixNs).max())
    }
}

enum RigActivityDiff {
    /// What changed between two polls. A part either poll did not read
    /// says nothing: the first poll of a part is the starting state.
    static func entries(
        from old: RigObservation, to new: RigObservation, metrics: RigEngineMetrics?, caches: RigCacheReport?, at: Date
    ) -> [RigActivity] {
        var out: [RigActivity] = []
        if let before = old.containers, let after = new.containers {
            for (id, container) in after.sorted(by: { $0.value.name < $1.value.name }) {
                switch before[id] {
                case nil:
                    out.append(
                        RigActivity(
                            at: at, category: "container",
                            message: container.state == "running"
                                ? "Started \(container.name)" : "Created \(container.name)"))
                case let was? where was.state != "running" && container.state == "running":
                    out.append(RigActivity(at: at, category: "container", message: "Started \(container.name)"))
                case let was? where was.state == "running" && container.state != "running":
                    let failed = container.exitCode.map { $0 != 0 } ?? false
                    out.append(
                        RigActivity(
                            at: at, level: failed ? .error : .info, category: "container",
                            message: failed
                                ? "\(container.name) exited (\(container.exitCode ?? -1))" : "\(container.name) exited")
                    )
                default: break
                }
            }
            for (id, container) in before.sorted(by: { $0.value.name < $1.value.name }) where after[id] == nil {
                out.append(RigActivity(at: at, category: "container", message: "Removed \(container.name)"))
            }
        }
        if let before = old.batches, let after = new.batches {
            let batches = (caches?.sealed?.keys ?? []).flatMap { $0.batches ?? [] }
            for batch in batches where after[batch.id] != before[batch.id] {
                let what = [batch.kind, batch.config, batch.scope].compactMap { $0 }.joined(separator: " ")
                switch batch.status {
                case "published":
                    out.append(
                        RigActivity(
                            at: at, level: .success, category: "seed",
                            message: "Seeded \(what) · \(RigFormat.bytes(batch.bytes))"))
                case "failed":
                    out.append(
                        RigActivity(
                            at: at, level: .error, category: "seed",
                            message: "Seed failed: \(what): \(batch.reason ?? "unknown reason")"))
                default: break
                }
            }
        }
        if let before = old.evictedUnits, let after = new.evictedUnits, after > before {
            out.append(RigActivity(at: at, category: "cache", message: "Evicted \(after - before) cache unit(s)"))
        }
        if let before = old.restarts, let after = new.restarts, after > before {
            out.append(
                RigActivity(
                    at: at, level: .error, category: "machine", message: "The VMM restarted (\(after) this boot)"))
        }
        if let before = old.health, let after = new.health, before != after {
            out.append(
                RigActivity(
                    at: at, level: after == "ok" ? .success : .error, category: "watchdog",
                    message: "Guest \(after) (was \(before))"))
        }
        if let before = old.newestIssue {
            for issue in (metrics?.recentIssues ?? [])
            where (issue.tsUnixNs ?? 0) > before && (issue.status ?? 0) >= 500 {
                out.append(
                    RigActivity(
                        at: issue.at ?? at, level: .error, category: "engine",
                        message:
                            "\(issue.method ?? "") \(issue.route ?? ""): \(issue.message ?? "HTTP \(issue.status ?? 0)")"
                    ))
            }
        }
        return out
    }

    /// One line on seeds and evictions since the engine started.
    static func countersLine(metrics: RigEngineMetrics?) -> String? {
        guard let metrics else { return nil }
        var published = 0
        var failed: [String: Int] = [:]
        for (key, count) in metrics.cacheSealedSeedTotal ?? [:] {
            let parts = key.split(separator: "/", omittingEmptySubsequences: false)
            guard parts.count >= 2 else { continue }
            if parts[1] == "published" { published += count }
            if parts[1] == "failed" {
                let reason = parts.count > 2 && !parts[2].isEmpty ? String(parts[2]) : "unknown"
                failed[reason, default: 0] += count
            }
        }
        var line = "Seeds \(published) published"
        if !failed.isEmpty {
            line +=
                " · \(failed.values.reduce(0, +)) failed ("
                + failed.sorted { $0.key < $1.key }.map { "\($0.key) \($0.value)" }.joined(separator: ", ") + ")"
        }
        if let running = metrics.cacheSealedSeedRunning, running > 0 { line += " · \(running) running" }
        line += " · evictions \(metrics.cacheEvictions ?? 0)"
        return line
    }
}
