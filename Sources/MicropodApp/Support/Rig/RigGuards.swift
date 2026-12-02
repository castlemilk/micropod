import Foundation
import MicropodCore
import MicropodRuntime

// The rules each rig control goes by, as pure functions so tests can hold
// them to account. No control runs on its own: every request that changes
// the rig comes from a plan the operator confirmed.

// MARK: - Machine start, stop and restart

/// A machine start, stop or restart the operator asked for, and what it
/// would interrupt.
struct RigMachinePlan: Identifiable, Equatable, Sendable {
    struct Target: Equatable, Sendable {
        var id: String
        var name: String
    }

    let id: UUID
    var action: MachineModel.Action
    /// The running containers it interrupts; nil when the engine could not
    /// list them.
    var running: [Target]?
    /// The API's count, shown when the listing is missing.
    var apiRunning: Int?
    /// The listing named containers that were not there at the last ask.
    var changed: Bool
    /// A restart that applies a change of the engine's size: saved first,
    /// then the machine restarts.
    var resize: RigResize?

    init(
        action: MachineModel.Action, running: [Target]?, apiRunning: Int? = nil, changed: Bool = false,
        resize: RigResize? = nil, id: UUID = UUID()
    ) {
        self.id = id
        self.action = action
        self.running = running
        self.apiRunning = apiRunning
        self.changed = changed
        self.resize = resize
    }

    static let namesShown = 8

    var title: String {
        if resize != nil { return "Apply and restart the engine?" }
        return switch action {
        case .start: "Start the machine?"
        case .stop: "Stop the machine?"
        case .restart: "Restart the machine?"
        }
    }

    var confirmLabel: String {
        if resize != nil {
            return running?.isEmpty == false
                ? "Apply and stop \(running!.count) container\(running!.count == 1 ? "" : "s")" : "Apply and restart"
        }
        return switch action {
        case .start: "Start"
        case .stop:
            running?.isEmpty == false ? "Stop \(running!.count) container\(running!.count == 1 ? "" : "s")" : "Stop"
        case .restart:
            running?.isEmpty == false
                ? "Restart and stop \(running!.count) container\(running!.count == 1 ? "" : "s")"
                : "Restart"
        }
    }

    var message: String {
        if action == .start {
            return "The machine boots and its engine starts taking containers again. Nothing else changes."
        }
        let verb = action == .stop ? "Stopping" : "Restarting"
        var lines: [String] = []
        if let resize {
            lines.append(resize.request == nil ? "The restart applies what waits:" : "Saves, then restarts to apply:")
            lines += resize.changes.map { "• \($0)" }
            lines += resize.warnings.map { "Note: \($0)" }
            lines.append("")
        }
        if changed { lines.append("The running containers changed since you asked.") }
        guard let running else {
            lines.append(
                "Micropod could not list the machine's containers"
                    + (apiRunning.map { "; the API reports \($0) running" } ?? "") + ".")
            lines.append(
                "The request goes without force: the API refuses it while containers run, and Micropod will not force it without naming them."
            )
            return lines.joined(separator: "\n")
        }
        if running.isEmpty {
            lines.append("No container is running on the machine. \(verb) it interrupts nothing.")
            return lines.joined(separator: "\n")
        }
        lines.append("\(verb) the machine stops \(running.count) running container\(running.count == 1 ? "" : "s"):")
        for target in running.prefix(Self.namesShown) { lines.append("• \(target.name)") }
        if running.count > Self.namesShown { lines.append("• and \(running.count - Self.namesShown) more") }
        lines.append("CI jobs in them fail. Nothing restarts them.")
        return lines.joined(separator: "\n")
    }
}

enum RigMachineGuard {
    enum Decision: Equatable, Sendable {
        /// Ask the operator with this plan.
        case confirm(RigMachinePlan)
        /// The action does not fit the machine's state.
        case refuse(String)
    }

    enum Execution: Equatable, Sendable {
        /// Send it; `force` only when the confirmed plan named every
        /// container it interrupts.
        case send(force: Bool)
        /// The running containers changed: ask again with these.
        case reconfirm(RigMachinePlan)
        case refuse(String)
    }

    /// The containers a listing shows running.
    static func targets(_ containers: [RigContainer]?) -> [RigMachinePlan.Target]? {
        containers.map { list in
            list.filter(\.isRunning).map { .init(id: $0.id, name: $0.name) }.sorted { $0.name < $1.name }
        }
    }

    /// The plan for `action` in `phase`. A listing older than `freshFor` is
    /// treated as missing.
    static func plan(
        _ action: MachineModel.Action, phase: MachineModel.Phase, containers: [RigContainer]?, listedAt: Date?,
        apiRunning: Int?, now: Date, freshFor: TimeInterval = 30
    ) -> Decision {
        switch action {
        case .start:
            guard [.stopped, .failed, .notReady].contains(phase) else {
                return .refuse("The machine is \(phaseWord(phase)); there is nothing to start.")
            }
            return .confirm(RigMachinePlan(action: .start, running: []))
        case .stop:
            guard [.running, .notReady].contains(phase) else {
                return .refuse("The machine is \(phaseWord(phase)); it cannot be stopped now.")
            }
        case .restart:
            guard phase == .running else {
                return .refuse("The machine is \(phaseWord(phase)); only a running machine restarts.")
            }
        }
        let fresh = listedAt.map { now.timeIntervalSince($0) <= freshFor } ?? false
        return .confirm(
            RigMachinePlan(action: action, running: fresh ? targets(containers) : nil, apiRunning: apiRunning))
    }

    /// After the operator confirmed `plan`, with a listing read just now.
    static func execute(confirmed plan: RigMachinePlan, current containers: [RigContainer]?, phase: MachineModel.Phase)
        -> Execution
    {
        if plan.action == .start {
            return [.stopped, .failed, .notReady].contains(phase)
                ? .send(force: false) : .refuse("The machine is \(phaseWord(phase)) now; it was not started.")
        }
        if plan.action == .restart, phase != .running {
            return .refuse("The machine is \(phaseWord(phase)) now; it was not restarted.")
        }
        if plan.action == .stop, ![.running, .notReady].contains(phase) {
            return .refuse("The machine is \(phaseWord(phase)) now; it was not stopped.")
        }
        guard let confirmed = plan.running else {
            // Nothing was named, so nothing may be forced.
            return .send(force: false)
        }
        guard let now = targets(containers) else {
            return .refuse("Micropod could not list the machine's containers again; nothing was sent.")
        }
        let named = Set(confirmed.map(\.id))
        if now.contains(where: { !named.contains($0.id) }) {
            return .reconfirm(RigMachinePlan(action: plan.action, running: now, changed: true, resize: plan.resize))
        }
        return .send(force: !now.isEmpty)
    }

    private static func phaseWord(_ phase: MachineModel.Phase) -> String {
        switch phase {
        case .running: "running"
        case .starting: "starting"
        case .stopping: "stopping"
        case .stopped: "stopped"
        case .failed: "failed"
        case .notInstalled: "not set up"
        case .notReady: "not answering"
        case .unavailable: "unreachable"
        }
    }
}

// MARK: - Engine resources

/// What the operator moved on the engine resources' sliders: a value per
/// resource (`MachineResource.name`) in its unit. A value equal to what the
/// next start gets is no change and is not kept.
struct RigResizeDraft: Equatable, Sendable {
    private(set) var values: [String: UInt64] = [:]

    var isEmpty: Bool { values.isEmpty }

    mutating func set(_ resource: Micropod_V1_MachineResource, _ value: UInt64) {
        values[resource.name] = value == resource.configured ? nil : value
    }

    mutating func revert() { values = [:] }

    func value(_ resource: Micropod_V1_MachineResource) -> UInt64 { values[resource.name] ?? resource.configured }

    func moved(_ resource: Micropod_V1_MachineResource) -> Bool {
        values[resource.name].map { $0 != resource.configured } ?? false
    }

    /// The request that sends exactly what was moved from what the next
    /// start gets; nil when nothing was.
    func request(against report: Micropod_V1_MachineResources) -> Micropod_V1_SetMachineResourcesRequest? {
        var request = Micropod_V1_SetMachineResourcesRequest()
        var named = false
        for resource in report.resources {
            guard let value = values[resource.name], value != resource.configured else { continue }
            switch resource.name {
            case "cpus": request.cpus = UInt32(clamping: value)
            case "memory": request.memoryBytes = value
            case "os_disk": request.osDiskBytes = value
            case "cache_disk": request.cacheDiskBytes = value
            case "cache_budget": request.cacheBudgetBytes = value
            case "cache_max_age": request.cacheMaxAgeDays = UInt32(clamping: value)
            case "cache_min_free": request.cacheMinFreeBytes = value
            default: continue
            }
            named = true
        }
        return named ? request : nil
    }
}

/// A change of the engine's size as the API's dry run said it would go.
struct RigResize: Equatable, Sendable {
    /// What is sent once confirmed; nil when a restart only applies what
    /// already waits.
    var request: Micropod_V1_SetMachineResourcesRequest?
    var changes: [String]
    var warnings: [String]
}

/// "Save engine resources?" or "Discard what waits?": the change, as the
/// API's dry run put it, before anything is written.
struct RigResizePlan: Identifiable, Equatable, Sendable {
    let id: UUID
    var resize: RigResize

    init(resize: RigResize, id: UUID = UUID()) {
        self.id = id
        self.resize = resize
    }

    var reverting: Bool { resize.request?.revertPending == true }

    /// vCPUs, memory or a disk: saved now, applied at the next restart.
    var waitsForRestart: Bool {
        guard let request = resize.request, !reverting else { return false }
        return request.hasCpus || request.hasMemoryBytes || request.hasOsDiskBytes || request.hasCacheDiskBytes
    }

    var title: String { reverting ? "Discard the changes that wait?" : "Save engine resources?" }
    var confirmLabel: String { reverting ? "Discard" : "Save" }

    var message: String {
        var lines = resize.changes.map { "• \($0)" }
        lines += resize.warnings.map { "Note: \($0)" }
        if reverting {
            lines.append("Nothing restarts; the machine keeps the size it runs with.")
        } else if waitsForRestart {
            lines.append(
                "Nothing restarts now. vCPUs, memory and disks take effect at the next restart (Apply and restart engine…); a disk grows offline then and is never shrunk."
            )
        } else {
            lines.append("Takes effect at once; nothing restarts.")
        }
        return lines.joined(separator: "\n")
    }
}

enum RigResizeGuard {
    /// What waits for the next restart, from the API's report: the lines a
    /// restart plan shows when nothing new is saved first.
    static func pendingLines(_ report: Micropod_V1_MachineResources?) -> [String] {
        guard let report else { return [] }
        return report.resources.compactMap { resource in
            guard resource.hasPending else { return nil }
            let now = resource.hasCurrent ? RigSizingFormat.value(resource, resource.current) : "—"
            return
                "\(RigSizingFormat.title(resource.name)) \(now) → \(RigSizingFormat.value(resource, resource.pending))"
        }
    }

    /// A restart applies what was moved or what waits; the machine must run.
    static func canApplyWithRestart(
        draft: RigResizeDraft, report: Micropod_V1_MachineResources?, phase: MachineModel.Phase
    ) -> Bool {
        guard phase == .running, let report else { return false }
        let restartKinds = ["cpus", "memory", "os_disk", "cache_disk"]
        let moved = report.resources.contains { restartKinds.contains($0.name) && draft.moved($0) }
        return moved || report.resources.contains(where: \.hasPending)
    }
}

/// The engine's sizes for people: whole GiB, vCPUs and days.
enum RigSizingFormat {
    static func title(_ name: String) -> String {
        switch name {
        case "cpus": "CPU cores"
        case "memory": "Memory"
        case "os_disk": "OS disk"
        case "cache_disk": "Cache disk"
        case "cache_budget": "Cache budget"
        case "cache_max_age": "Cache max age"
        case "cache_min_free": "Cache min free"
        default: name
        }
    }

    static func value(_ resource: Micropod_V1_MachineResource, _ value: UInt64) -> String {
        if value == 0, resource.name.hasPrefix("cache_") { return resource.name == "cache_budget" ? "No limit" : "Off" }
        switch resource.unit {
        case "vcpus": return "\(value) vCPU"
        case "days": return value == 1 ? "1 day" : "\(value) days"
        default: return bytes(value)
        }
    }

    /// "64 GiB", "47.5 GiB", "512 MiB".
    static func bytes(_ value: UInt64) -> String {
        let gib = Double(value) / Double(1 << 30)
        if value >= 1 << 30 {
            return gib == gib.rounded() ? "\(Int(gib)) GiB" : String(format: "%.1f GiB", gib)
        }
        return "\(value >> 20) MiB"
    }

    static func bytes(_ value: Double) -> String { bytes(UInt64(max(0, value))) }
}

// MARK: - Cache scope prune

/// What a whole-scope prune would do, read from the inventory the panel
/// already holds. It is the engine's own selection replayed locally: every
/// unit of the scope, least recently used first, at most `maxUnits`, a unit
/// in use or marked dirty skipped. Nothing is asked of the engine to make
/// it: its dry run takes each unit's lock, which a container starting at
/// that moment can lose its start to.
struct RigPrunePreview: Identifiable, Equatable, Sendable {
    struct Item: Equatable, Sendable, Identifiable {
        var id: String { unit }
        var unit: String
        var kind: String
        var bytes: UInt64
        var files: UInt64?
        var lastUsed: Date?
    }

    let id: UUID
    var scope: String
    var readAt: Date
    var evict: [Item]
    var skippedInUse: [Item]
    var skippedDirty: [Item]
    /// Units past `maxUnits`, left for a second prune.
    var beyondLimit: Int
    /// Every job reads this scope.
    var shared: Bool

    var freedBytes: UInt64 { evict.reduce(0) { $0 &+ $1.bytes } }
    var freedFiles: UInt64 { evict.reduce(0) { $0 &+ ($1.files ?? 0) } }
    var canPrune: Bool { !evict.isEmpty }
}

enum RigPruneGuard {
    /// The engine's per-request bound (`janitorMaxUnitsPerSweep`).
    static let maxUnits = 50
    /// A preview older than this is read again before anything is pruned.
    static let previewLifetime: TimeInterval = 120
    /// The engine's scope names (`scopeName` in the guest).
    static let scopePattern = "^[a-z0-9][a-z0-9_-]{0,62}$"
    static let reason = "micropod-app"

    enum Refusal: Error, Equatable, Sendable {
        case invalidScope(String)
        case unknownScope(String)
        case cachesUnavailable(String)
        case stale
        case changed
        case nothingToPrune

        var message: String {
            switch self {
            case .invalidScope(let scope): "'\(scope)' is not a cache scope name."
            case .unknownScope(let scope): "The machine has no cache scope '\(scope)'."
            case .cachesUnavailable(let why): "The machine has no shared caches this boot: \(why)."
            case .stale: "The preview is out of date; preview the prune again."
            case .changed: "The scope changed since the preview (a unit came into use or was added); preview again."
            case .nothingToPrune: "Every unit of the scope is in use or dirty; nothing would be pruned."
            }
        }
    }

    static func preview(scope: String, report: RigCacheReport, readAt: Date, id: UUID = UUID()) -> Result<
        RigPrunePreview, Refusal
    > {
        guard scope.range(of: scopePattern, options: .regularExpression) != nil else {
            return .failure(.invalidScope(scope))
        }
        if let why = report.unavailable { return .failure(.cachesUnavailable(why)) }
        let units = (report.units ?? []).filter { $0.scope == scope }
        guard !units.isEmpty else { return .failure(.unknownScope(scope)) }
        let ordered = units.sorted {
            ($0.lastUsedUnix ?? 0, $0.unit) < ($1.lastUsedUnix ?? 0, $1.unit)
        }
        var evict: [RigPrunePreview.Item] = []
        var inUse: [RigPrunePreview.Item] = []
        var dirty: [RigPrunePreview.Item] = []
        var touched = 0
        for unit in ordered {
            guard touched < maxUnits else { break }
            touched += 1
            let item = RigPrunePreview.Item(
                unit: unit.unit, kind: unit.kind, bytes: unit.bytes, files: unit.files,
                lastUsed: unit.lastUsedUnix.flatMap { $0 > 0 ? Date(timeIntervalSince1970: TimeInterval($0)) : nil })
            if unit.inUse == true {
                inUse.append(item)
            } else if unit.dirty == true {
                dirty.append(item)
            } else {
                evict.append(item)
            }
        }
        return .success(
            RigPrunePreview(
                id: id, scope: scope, readAt: readAt, evict: evict, skippedInUse: inUse, skippedDirty: dirty,
                beyondLimit: max(0, ordered.count - maxUnits), shared: scope == "global" || scope == "default"))
    }

    /// The request for a confirmed preview, once the inventory read after
    /// the confirmation still matches it.
    static func request(confirming preview: RigPrunePreview, current: RigCacheReport, readAt: Date, now: Date)
        -> Result<Micropod_V1_PruneCachesRequest, Refusal>
    {
        guard now.timeIntervalSince(preview.readAt) <= previewLifetime else { return .failure(.stale) }
        guard preview.canPrune else { return .failure(.nothingToPrune) }
        switch Self.preview(scope: preview.scope, report: current, readAt: readAt) {
        case .failure(let refusal): return .failure(refusal)
        case .success(let again):
            // Every unit the operator was shown as evicted must still be
            // idle, and no new unit may have joined the scope.
            let shown = Set(preview.evict.map(\.unit))
            let now = Set(again.evict.map(\.unit))
            guard now == shown else { return .failure(.changed) }
        }
        return .success(
            Micropod_V1_PruneCachesRequest.with {
                $0.apply = true
                $0.scope = preview.scope
                $0.maxUnits = Int64(maxUnits)
                $0.reason = reason
            })
    }
}

// MARK: - Read-only helpers

/// `micropod machine status` for the clipboard: the CLI beside the rig's
/// launchd job, read-only, without its update notice.
struct RigStatusCommand: Equatable, Sendable {
    var executable: URL
    var arguments: [String]
    var environment: [String: String]

    static func make(
        binDirectory: URL = CLIInstall.binDirectory,
        environment base: [String: String] = ProcessInfo.processInfo.environment
    ) -> RigStatusCommand {
        var environment = base
        environment["MICROPOD_NO_UPDATE_NOTIFIER"] = "1"
        environment["NO_COLOR"] = "1"
        return RigStatusCommand(
            executable: binDirectory.appendingPathComponent("micropod"), arguments: ["machine", "status"],
            environment: environment)
    }

    static let timeout: Duration = .seconds(20)
}

/// The machine's logs, opened read-only in Console.
enum RigLogs {
    enum Kind: String, CaseIterable, Identifiable, Sendable {
        case console, supervisor, incidents
        var id: String { rawValue }
        var title: String {
            switch self {
            case .console: "Guest console log"
            case .supervisor: "Supervisor log"
            case .incidents: "Watchdog incidents"
            }
        }
    }

    static func url(_ kind: Kind, layout: HVFMachineLayout) -> URL {
        switch kind {
        case .console: layout.consoleLog
        case .supervisor: layout.supervisorLog
        case .incidents: layout.incidentsLog
        }
    }
}

enum RigContainerReference {
    /// One request path segment, as the engine client allows
    /// (`HVFMachineClient.containerReference`).
    static func isValid(_ id: String) -> Bool {
        id.range(of: HVFMachineClient.containerReference, options: .regularExpression) != nil
    }
}

/// `docker inspect` output with each environment value hidden: a CI job's
/// environment can carry tokens the operator did not mean to show.
enum RigInspectRedaction {
    static let hidden = "<hidden>"

    static func redact(_ data: Data) -> String {
        guard var object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            return String(decoding: data, as: UTF8.self)
        }
        if var config = object["Config"] as? [String: Any], let env = config["Env"] as? [String] {
            config["Env"] = env.map { entry in
                guard let equals = entry.firstIndex(of: "=") else { return entry }
                return String(entry[...equals]) + hidden
            }
            object["Config"] = config
        }
        guard
            let pretty = try? JSONSerialization.data(
                withJSONObject: object, options: [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes])
        else { return String(decoding: data, as: UTF8.self) }
        return String(decoding: pretty, as: UTF8.self)
    }
}
