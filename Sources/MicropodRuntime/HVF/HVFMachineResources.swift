import Darwin
import Foundation
import MicropodCore

/// The machine's size: its vCPUs, memory, OS and cache disks and the engine
/// cache's budget. For each, what the running machine has, what the next
/// start gets, what waits for a restart, what is in use and the bounds this
/// Mac allows (`micropod machine resources|resize`, RigService
/// `GetMachineResources` and `SetMachineResources`).
///
/// What a change needs:
/// - vCPUs and memory are micropod-vmm's `--cpus` and `--memory-mib`, which a
///   supervisor reads from machine.json when it starts. A change is written
///   there at once and applies at the next restart (a VMM the supervisor
///   relaunches after a crash keeps the size the supervisor started with).
/// - A disk grows offline only (`HVFMachineDisks.grow`). A larger size is
///   recorded in `<root>/resources.json`, and the next start through
///   Micropod (`machine start|restart`, ControlMachine, an on-demand start)
///   grows the disk before it launches the supervisor. A disk is never
///   shrunk. A start by launchd at login leaves the grow waiting.
/// - The cache budget (machine.json `cache.maxBytes`, `maxAgeDays`,
///   `minFreeBytes`) applies at once: the guest engine re-reads its policy.
///
/// A change of vCPUs or memory keeps the size before it (the record's
/// `previous`) until a boot with the new size answers. If that first boot
/// fails, the supervisor writes the previous size back to machine.json,
/// relaunches with it and records why; `machine resources` shows the outcome
/// and the command that asks again.
public enum HVFMachineResources {
    // MARK: Model

    public enum Kind: String, Sendable, CaseIterable, Codable {
        case cpus, memory
        case osDisk = "os_disk"
        case cacheDisk = "cache_disk"
        case cacheBudget = "cache_budget"
        case cacheMaxAge = "cache_max_age"
        case cacheMinFree = "cache_min_free"

        public var unit: String {
            switch self {
            case .cpus: "vcpus"
            case .cacheMaxAge: "days"
            default: "bytes"
            }
        }

        public var title: String {
            switch self {
            case .cpus: "vCPUs"
            case .memory: "memory"
            case .osDisk: "OS disk"
            case .cacheDisk: "cache disk"
            case .cacheBudget: "cache budget"
            case .cacheMaxAge: "cache max age"
            case .cacheMinFree: "cache free-space floor"
            }
        }

        /// 0 turns the setting off.
        public var zeroClears: Bool { [.cacheBudget, .cacheMaxAge, .cacheMinFree].contains(self) }
        public var isDisk: Bool { self == .osDisk || self == .cacheDisk }
        public var disk: HVFMachineDisks.Disk? {
            switch self {
            case .osDisk: .os
            case .cacheDisk: .cache
            default: nil
            }
        }

        /// `value` in this resource's unit, for people.
        public func format(_ value: UInt64) -> String {
            if zeroClears, value == 0 { return "off" }
            switch self {
            case .cpus: return "\(value)"
            case .cacheMaxAge: return value == 1 ? "1 day" : "\(value) days"
            default: return HVFMachineResources.size(value)
            }
        }

        /// "2–96 GiB", "1–365 days", "1–18".
        public func formatRange(_ low: UInt64, _ high: UInt64) -> String {
            if self == .cacheMaxAge { return "\(low)–\(high) days" }
            let (a, b) = (format(low), format(high))
            for unit in [" GiB", " MiB", " days"] where a.hasSuffix(unit) && b.hasSuffix(unit) {
                return "\(a.dropLast(unit.count))–\(b)"
            }
            return "\(a)–\(b)"
        }
    }

    public enum Applies: String, Sendable, Codable {
        /// Takes effect at once.
        case live
        /// Takes effect at the next restart (or start).
        case restart
        case unavailable
    }

    public struct Resource: Sendable, Equatable, Encodable {
        public var kind: Kind
        /// What the running machine has; nil while it does not run.
        public var current: UInt64?
        /// What the next start gets.
        public var configured: UInt64
        /// A change that waits for the next restart or start.
        public var pending: UInt64?
        /// In use now (busy vCPUs, bytes); nil while the machine does not serve.
        public var used: Double?
        public var min: UInt64
        public var max: UInt64
        public var step: UInt64
        public var applies: Applies
        /// Where min and max come from.
        public var bounds: String
        public var unavailable: String?
        public var hostAllocatedBytes: UInt64?
    }

    /// The Mac's share of the bounds.
    public struct Host: Sendable, Equatable, Encodable {
        public var cpus: Int
        public var memoryBytes: UInt64
        /// The volume that holds the machine's disks.
        public var volumeFreeBytes: UInt64
        public var volumeTotalBytes: UInt64

        public init(cpus: Int, memoryBytes: UInt64, volumeFreeBytes: UInt64, volumeTotalBytes: UInt64) {
            self.cpus = cpus
            self.memoryBytes = memoryBytes
            self.volumeFreeBytes = volumeFreeBytes
            self.volumeTotalBytes = volumeTotalBytes
        }

        /// Kept for macOS and its apps: a quarter of the Mac's memory, at
        /// least 8 GiB.
        public var memoryReserveBytes: UInt64 { Swift.max(8 << 30, memoryBytes / 4) }
        /// Kept free on the volume: 5% of it, at least 16 GiB. APFS slows and
        /// macOS warns as a volume nears full, and a guest write the host
        /// cannot place fails inside the guest.
        public var volumeReserveBytes: UInt64 { Swift.max(16 << 30, volumeTotalBytes / 20) }

        /// The Mac's cores and memory, and the free space of `url`'s volume
        /// (blocks available to this user, not purgeable space).
        public static func read(volumeOf url: URL) -> Host {
            var fs = statfs()
            var free: UInt64 = 0
            var total: UInt64 = 0
            if statfs(url.path, &fs) == 0 {
                free = UInt64(fs.f_bavail) * UInt64(fs.f_bsize)
                total = UInt64(fs.f_blocks) * UInt64(fs.f_bsize)
            }
            return Host(
                cpus: ProcessInfo.processInfo.activeProcessorCount,
                memoryBytes: ProcessInfo.processInfo.physicalMemory, volumeFreeBytes: free, volumeTotalBytes: total)
        }
    }

    /// vCPUs and memory, as machine.json and micropod-vmm name them.
    public struct Size: Codable, Sendable, Equatable {
        public var cpus: Int
        public var memoryMiB: Int

        public init(cpus: Int, memoryMiB: Int) {
            self.cpus = cpus
            self.memoryMiB = memoryMiB
        }

        public init(_ config: HVFMachineConfig) { self.init(cpus: config.cpus, memoryMiB: config.memoryMiB) }

        public var summary: String { "\(cpus) vCPU and \(size(UInt64(memoryMiB) << 20))" }
    }

    /// What the last start made of a change.
    public struct Outcome: Codable, Sendable, Equatable {
        public var at: Date
        public var failed: Bool
        public var detail: String
    }

    /// `<root>/resources.json`: what waits for the next start, and what the
    /// last one made of it.
    public struct Record: Codable, Sendable, Equatable {
        public static let currentSchema = 1
        public var schema = Record.currentSchema
        /// Disk sizes (bytes) the next start grows to, by `HVFMachineDisks.Disk`.
        public var disks: [String: UInt64] = [:]
        /// The size that last booted, kept while `target` has not.
        public var previous: Size?
        /// The size machine.json was changed to; nil once a boot with it answered.
        public var target: Size?
        public var outcome: Outcome?
        public var updatedAt = Date()

        public init() {}

        var isEmpty: Bool { disks.isEmpty && previous == nil && target == nil && outcome == nil }

        /// An unproven change of vCPUs or memory that `config` holds.
        func unproven(_ config: HVFMachineConfig) -> (previous: Size, target: Size)? {
            guard let previous, let target, target == Size(config), previous != target else { return nil }
            return (previous, target)
        }
    }

    public struct Report: Sendable, Equatable, Encodable {
        public var resources: [Resource]
        public var phase: HVFMachinePhase
        /// The supervisor publishes running (the guest may still be checked).
        public var running: Bool
        /// What the running VMM was launched with, when it could be read.
        public var runningSize: Size?
        public var host: Host
        /// What the sparse disks may still write before they are full.
        public var disksUnwrittenBytes: UInt64
        /// What a disk grow may still add, both disks together.
        public var diskRoomBytes: UInt64
        public var containersRunning: Int?
        public var outcome: Outcome?
        public var notes: [String]
        /// machine.json did not load: nothing can be changed.
        public var configError: String?

        /// A change waits and the machine runs.
        public var restartPending: Bool { running && resources.contains { $0.pending != nil } }

        public subscript(kind: Kind) -> Resource? { resources.first { $0.kind == kind } }
    }

    /// A requested change; nil leaves a resource as it is, 0 turns a cache
    /// setting off.
    public struct Change: Sendable, Equatable {
        public var cpus: Int?
        public var memoryBytes: UInt64?
        public var osDiskBytes: UInt64?
        public var cacheDiskBytes: UInt64?
        public var cacheBudgetBytes: UInt64?
        public var cacheMaxAgeDays: Int?
        public var cacheMinFreeBytes: UInt64?

        public init(
            cpus: Int? = nil, memoryBytes: UInt64? = nil, osDiskBytes: UInt64? = nil, cacheDiskBytes: UInt64? = nil,
            cacheBudgetBytes: UInt64? = nil, cacheMaxAgeDays: Int? = nil, cacheMinFreeBytes: UInt64? = nil
        ) {
            self.cpus = cpus
            self.memoryBytes = memoryBytes
            self.osDiskBytes = osDiskBytes
            self.cacheDiskBytes = cacheDiskBytes
            self.cacheBudgetBytes = cacheBudgetBytes
            self.cacheMaxAgeDays = cacheMaxAgeDays
            self.cacheMinFreeBytes = cacheMinFreeBytes
        }

        public init(_ request: Micropod_V1_SetMachineResourcesRequest) {
            self.init(
                cpus: request.hasCpus ? Int(request.cpus) : nil,
                memoryBytes: request.hasMemoryBytes ? request.memoryBytes : nil,
                osDiskBytes: request.hasOsDiskBytes ? request.osDiskBytes : nil,
                cacheDiskBytes: request.hasCacheDiskBytes ? request.cacheDiskBytes : nil,
                cacheBudgetBytes: request.hasCacheBudgetBytes ? request.cacheBudgetBytes : nil,
                cacheMaxAgeDays: request.hasCacheMaxAgeDays ? Int(request.cacheMaxAgeDays) : nil,
                cacheMinFreeBytes: request.hasCacheMinFreeBytes ? request.cacheMinFreeBytes : nil)
        }

        public var isEmpty: Bool { self == Change() }

        /// Each named value as its resource's unit.
        var values: [(Kind, UInt64)] {
            var out: [(Kind, UInt64)] = []
            if let cpus { out.append((.cpus, UInt64(Swift.max(0, cpus)))) }
            if let memoryBytes { out.append((.memory, memoryBytes)) }
            if let osDiskBytes { out.append((.osDisk, osDiskBytes)) }
            if let cacheDiskBytes { out.append((.cacheDisk, cacheDiskBytes)) }
            if let cacheBudgetBytes { out.append((.cacheBudget, cacheBudgetBytes)) }
            if let cacheMaxAgeDays { out.append((.cacheMaxAge, UInt64(Swift.max(0, cacheMaxAgeDays)))) }
            if let cacheMinFreeBytes { out.append((.cacheMinFree, cacheMinFreeBytes)) }
            return out
        }
    }

    /// What a change (or a revert) did, or would do.
    public struct Applied: Sendable, Equatable, Encodable {
        public var report: Report
        public var changes: [String]
        public var warnings: [String]
        public var dryRun: Bool

        public init(report: Report, changes: [String], warnings: [String], dryRun: Bool) {
            self.report = report
            self.changes = changes
            self.warnings = warnings
            self.dryRun = dryRun
        }
    }

    // MARK: Bounds

    static let gib: UInt64 = 1 << 30
    static let mib: UInt64 = 1 << 20
    /// The smallest machine the engine stays usable in: the maintenance
    /// boot's 2 GiB. Below it containerd, the engine and BuildKit start
    /// short of memory before any container runs.
    public static let minimumMemoryBytes: UInt64 = 2 << 30
    public static let minimumCPUs = 1
    /// machine.json's own limits (`HVFMachineConfig.validate`).
    static let maximumCPUs = 64
    static let maximumMemoryBytes: UInt64 = 262_144 << 20
    /// An ext4 disk without 64-bit block numbers (`HVFMachineDisks.grow`).
    static let maximumDiskBytes: UInt64 = 16 << 40
    public static let maximumCacheAgeDays: UInt64 = 365

    /// "96 GiB", "47.5 GiB", "512 MiB".
    public static func size(_ bytes: UInt64) -> String {
        if bytes >= gib {
            let value = Double(bytes) / Double(gib)
            return value == value.rounded() ? "\(Int(value)) GiB" : String(format: "%.1f GiB", value)
        }
        return "\(bytes / mib) MiB"
    }

    // MARK: Reading

    /// The machine's size now. Reads machine.json, the record, the disk
    /// images and the volume; `capacity` (the guest's, while it serves)
    /// gives what is in use.
    public static func report(
        layout: HVFMachineLayout, capacity: Micropod_V1_MachineCapacity?,
        inspector: any HVFProcessInspecting = HVFDarwinProcessInspector(), host: Host? = nil
    ) -> Report {
        let alive = HVFFileLock.isHeld(layout.supervisorLock)
        let state = try? HVFMachineState.load(from: layout.state)
        let phase: HVFMachinePhase =
            if alive { state?.phase ?? .starting } else if state?.phase == .failed { .failed } else { .stopped }
        var configError: String?
        var config = HVFMachineConfig()
        do {
            config = try HVFMachineConfig.load(from: layout.config)
        } catch {
            configError = error.localizedDescription
        }
        var disks: [HVFMachineDisks.Disk: HVFMachineDisks.Sizes] = [:]
        for disk in HVFMachineDisks.Disk.allCases {
            if let sizes = HVFMachineDisks.sizes(disk, layout: layout) { disks[disk] = sizes }
        }
        let resize = layout.resolvePayload().tools.appendingPathComponent("e2fsprogs/resize2fs")
        let growUnavailable =
            FileManager.default.isExecutableFile(atPath: resize.path)
            ? nil
            : "the installed payload has no e2fsprogs to grow a disk with; update the machine's payload first"
        return report(
            Inputs(
                config: config, configError: configError, phase: phase, running: alive && phase == .running,
                runningSize: alive ? runningSize(state: state, inspector: inspector) : nil, disks: disks,
                record: (try? loadRecord(layout)) ?? Record(), host: host ?? .read(volumeOf: layout.root),
                capacity: capacity, growUnavailable: growUnavailable))
    }

    /// What `report(layout:…)` reads, so the arithmetic runs under test.
    struct Inputs {
        var config: HVFMachineConfig
        var configError: String?
        var phase: HVFMachinePhase
        var running: Bool
        var runningSize: Size?
        var disks: [HVFMachineDisks.Disk: HVFMachineDisks.Sizes]
        var record: Record
        var host: Host
        var capacity: Micropod_V1_MachineCapacity?
        var growUnavailable: String?
    }

    static func report(_ i: Inputs) -> Report {
        let config = i.config
        let record = i.record
        let capacity = i.capacity
        var resources: [Resource] = []
        var notes: [String] = []

        // vCPUs and memory: machine.json is what the next start gets.
        let unproven = record.unproven(config)
        func pendingSize(_ value: Int, running: Int?, previous: Int?) -> UInt64? {
            if let running { return running == value ? nil : UInt64(value) }
            // Stopped: a change that never booted waits for the next start.
            guard unproven != nil, previous != value else { return nil }
            return UInt64(value)
        }
        let hostCPUs = Swift.max(1, i.host.cpus)
        let maxCPUs = UInt64(Swift.min(hostCPUs, maximumCPUs))
        resources.append(
            Resource(
                kind: .cpus, current: i.runningSize.map { UInt64($0.cpus) }, configured: UInt64(config.cpus),
                pending: pendingSize(config.cpus, running: i.runningSize?.cpus, previous: unproven?.previous.cpus),
                used: capacity.map { $0.usage.cpuBusyCpus }, min: UInt64(minimumCPUs),
                max: Swift.max(maxCPUs, UInt64(config.cpus)), step: 1, applies: .restart,
                bounds: "\(minimumCPUs) to \(maxCPUs): this Mac's \(hostCPUs) cores"))

        let memoryReserve = i.host.memoryReserveBytes
        let hostMemory =
            i.host.memoryBytes > memoryReserve ? (i.host.memoryBytes - memoryReserve) / gib * gib : minimumMemoryBytes
        let maxMemory = Swift.min(Swift.max(hostMemory, minimumMemoryBytes), maximumMemoryBytes)
        let configuredMemory = UInt64(config.memoryMiB) << 20
        resources.append(
            Resource(
                kind: .memory, current: i.runningSize.map { UInt64($0.memoryMiB) << 20 }, configured: configuredMemory,
                pending: pendingSize(
                    config.memoryMiB, running: i.runningSize?.memoryMiB, previous: unproven?.previous.memoryMiB
                ).map { $0 << 20 },
                used: capacity.map { Double($0.usage.memoryUsedBytes) }, min: minimumMemoryBytes,
                max: Swift.max(maxMemory, configuredMemory), step: gib, applies: .restart,
                bounds:
                    "\(size(minimumMemoryBytes)) to \(size(maxMemory)): this Mac's \(size(i.host.memoryBytes)) less \(size(memoryReserve)) kept for macOS"
            ))

        // Disks: a larger size waits in the record; what the sparse images
        // may still write is spoken for on the volume.
        func target(_ disk: HVFMachineDisks.Disk) -> UInt64? {
            guard let sizes = i.disks[disk] else { return nil }
            return Swift.max(sizes.imageBytes, record.disks[disk.rawValue] ?? 0)
        }
        var unwritten: UInt64 = 0
        for (disk, sizes) in i.disks {
            let allocated = sizes.allocatedBytes ?? 0
            let size = target(disk) ?? sizes.imageBytes
            unwritten += size > allocated ? size - allocated : 0
        }
        let volumeReserve = i.host.volumeReserveBytes
        let spoken = volumeReserve + unwritten
        let room = i.host.volumeFreeBytes > spoken ? i.host.volumeFreeBytes - spoken : 0
        for (kind, disk) in [(Kind.osDisk, HVFMachineDisks.Disk.os), (.cacheDisk, .cache)] {
            guard let sizes = i.disks[disk], let size = target(disk) else {
                let why =
                    disk == .cache
                    ? "this machine has no cache disk; its dependency caches are on the OS disk"
                    : "the machine is not installed (no disk.ext4)"
                resources.append(
                    Resource(
                        kind: kind, configured: 0, min: 0, max: 0, step: gib, applies: .unavailable, bounds: why,
                        unavailable: why))
                continue
            }
            let maxBytes = Swift.max(size, Swift.min(maximumDiskBytes, (size + room) / gib * gib))
            var used: Double?
            if let capacity {
                let fs = disk == .os ? capacity.osDisk : (capacity.hasCacheDisk ? capacity.cacheDisk : nil)
                if let fs, fs.totalBytes >= fs.freeBytes { used = Double(fs.totalBytes - fs.freeBytes) }
            }
            resources.append(
                Resource(
                    kind: kind, current: i.running ? sizes.imageBytes : nil, configured: size,
                    pending: size > sizes.imageBytes ? size : nil, used: used, min: sizes.imageBytes, max: maxBytes,
                    step: gib, applies: i.growUnavailable == nil ? .restart : .unavailable,
                    bounds:
                        "\(Self.size(sizes.imageBytes)) (never shrunk) to \(Self.size(maxBytes)): \(Self.size(i.host.volumeFreeBytes)) free on this Mac's volume, less \(Self.size(volumeReserve)) kept free and \(Self.size(unwritten)) the disks may still write",
                    unavailable: i.growUnavailable, hostAllocatedBytes: sizes.allocatedBytes))
        }

        // The cache budget lives where the stores do: the cache disk, else
        // the OS disk; a machine with neither yet is bounded by ext4.
        let policy = config.effectiveCachePolicy
        let storeDisk = target(.cache) ?? target(.os) ?? maximumDiskBytes
        let storeName =
            target(.cache) != nil ? "the cache disk" : target(.os) != nil ? "the OS disk" : "the largest disk"
        let budgetMax = Swift.max(gib, storeDisk / gib * gib)
        var storeUsed: Double?
        if let capacity {
            let fs = capacity.hasCacheDisk ? capacity.cacheDisk : capacity.osDisk
            if fs.totalBytes >= fs.freeBytes { storeUsed = Double(fs.totalBytes - fs.freeBytes) }
        }
        let budget = policy.maxBytes ?? 0
        resources.append(
            Resource(
                kind: .cacheBudget, current: budget, configured: budget, used: storeUsed, min: gib,
                max: Swift.max(budgetMax, budget), step: gib, applies: .live,
                bounds: "1 GiB to \(size(budgetMax)): \(storeName); 0 is no ceiling"))
        let age = UInt64(Swift.max(0, policy.maxAgeDays ?? 0))
        resources.append(
            Resource(
                kind: .cacheMaxAge, current: age, configured: age, min: 1, max: Swift.max(maximumCacheAgeDays, age),
                step: 1, applies: .live,
                bounds: "1 to \(maximumCacheAgeDays) days idle; 0 keeps stores whatever their age"))
        let floorMax = Swift.max(gib, storeDisk / 2 / gib * gib)
        let floor = policy.minFreeBytes ?? 0
        resources.append(
            Resource(
                kind: .cacheMinFree, current: floor, configured: floor, min: gib, max: Swift.max(floorMax, floor),
                step: gib, applies: .live,
                bounds: "1 GiB to \(size(floorMax)): half of \(storeName); 0 evicts on the budget and age alone"))

        if let error = i.configError {
            for index in resources.indices {
                resources[index].applies = .unavailable
                resources[index].unavailable = error
            }
            notes.append("machine.json does not load, so nothing can be changed until it does: \(error)")
        }
        if i.running, i.runningSize == nil {
            notes.append("the running machine's vCPUs and memory could not be read")
        }
        if capacity == nil {
            notes.append(
                i.running
                    ? "the guest did not report what is in use"
                    : "the machine is not running: what is in use is unknown"
            )
        }
        if resources.contains(where: { $0.pending != nil }) {
            notes.append(
                i.running
                    ? "a restart applies what waits: `micropod machine restart` (or `machine resize --restart`)"
                    : "the next start applies what waits")
        }
        if let cacheDisk = target(.cache), budget > 0, budget <= cacheDisk / 2 {
            let suggestedGiB = Swift.max(1, (cacheDisk * 3 / 4) / gib)
            notes.append(
                "the cache budget (\(size(budget))) is at most half of the \(size(cacheDisk)) cache disk: raise it with `micropod machine resize --cache-budget \(suggestedGiB)g` (or `off`) to use the spare space"
            )
        }
        if let outcome = record.outcome, outcome.failed {
            notes.append(outcome.detail)
        }
        return Report(
            resources: resources, phase: i.phase, running: i.running, runningSize: i.runningSize, host: i.host,
            disksUnwrittenBytes: unwritten, diskRoomBytes: room,
            containersRunning: capacity.map { Int($0.containers.running) }, outcome: record.outcome, notes: notes,
            configError: i.configError)
    }

    /// The vCPUs and memory the live VMM was launched with: the
    /// supervisor's record, else the VMM's own argv (a supervisor that
    /// predates the record), proven to be the same process by its start time.
    static func runningSize(state: HVFMachineState?, inspector: any HVFProcessInspecting) -> Size? {
        guard let state, [.running, .starting].contains(state.phase) else { return nil }
        if let cpus = state.cpus, let memory = state.memoryMiB { return Size(cpus: cpus, memoryMiB: memory) }
        guard let vmm = state.vmmPID, let facts = inspector.facts(vmm) else { return nil }
        if let recorded = state.vmmStartSeconds, let actual = facts.startSeconds, recorded != actual { return nil }
        return size(arguments: facts.arguments)
    }

    /// `--cpus N --memory-mib M` from a micropod-vmm argv.
    static func size(arguments: [String]) -> Size? {
        func value(_ flag: String) -> Int? {
            guard let index = arguments.lastIndex(of: flag), index + 1 < arguments.count else { return nil }
            return Int(arguments[index + 1])
        }
        guard let cpus = value("--cpus"), let memory = value("--memory-mib") else { return nil }
        return Size(cpus: cpus, memoryMiB: memory)
    }

    // MARK: Checking

    /// Every reason `change` cannot be made, against `report`; empty when it
    /// can. A value equal to what the next start gets is no change and
    /// always passes.
    public static func validate(_ change: Change, against report: Report) -> [String] {
        var problems: [String] = []
        for (kind, value) in change.values {
            guard let resource = report[kind], value != resource.configured else { continue }
            if let why = resource.unavailable {
                problems.append("the \(kind.title) cannot be changed: \(why)")
                continue
            }
            if kind.zeroClears, value == 0 { continue }
            if kind == .memory || kind.isDisk, value % mib != 0 {
                problems.append("the \(kind.title) must be a whole number of MiB, got \(value) bytes")
                continue
            }
            if kind.isDisk, value < resource.min {
                problems.append(
                    "the \(kind.title) is \(size(resource.min)); a disk is never shrunk (asked for \(size(value)))")
                continue
            }
            guard value >= resource.min, value <= resource.max else {
                problems.append(
                    "the \(kind.title) must be \(kind.format(resource.min)) to \(kind.format(resource.max))"
                        + (kind.zeroClears ? " or 0 (off)" : "") + ", got \(kind.format(value)) (\(resource.bounds))")
                continue
            }
        }
        // Each disk's max counts the room once; growing both shares it.
        var growth: UInt64 = 0
        for (kind, value) in change.values where kind.isDisk {
            if let resource = report[kind], value > resource.configured { growth += value - resource.configured }
        }
        if growth > report.diskRoomBytes, problems.isEmpty {
            problems.append(
                "growing the disks by \(size(growth)) together needs more than the \(size(report.diskRoomBytes)) this Mac's volume can spare"
            )
        }
        return problems
    }

    // MARK: Changing

    /// Checks `change` against the bounds now and, unless `dryRun`, writes
    /// it: vCPUs and memory to machine.json (the file before goes to
    /// machine.json.previous), a disk's new size to the record, the cache
    /// budget to machine.json and, while a supervisor runs, to the guest's
    /// policy file. Nothing is written unless every value passes.
    public static func apply(
        _ change: Change, layout: HVFMachineLayout, capacity: Micropod_V1_MachineCapacity?, dryRun: Bool = false,
        inspector: any HVFProcessInspecting = HVFDarwinProcessInspector(), host: Host? = nil
    ) throws -> Applied {
        try layout.validatePaths()
        if layout.installInProgress { throw layout.installInProgressError() }
        return try withRecordLock(layout, readOnly: dryRun) {
            let before = report(layout: layout, capacity: capacity, inspector: inspector, host: host)
            if let error = before.configError {
                throw MicropodError.message("failedPrecondition: \(error); nothing was changed")
            }
            let problems = validate(change, against: before)
            guard problems.isEmpty else {
                throw MicropodError.message("invalidArgument: \(problems.joined(separator: "; ")); nothing was changed")
            }
            // machine.json is loaded, changed and saved under its writer
            // lock: a change saved meanwhile (a host port, the cache policy)
            // is not undone.
            let writing = dryRun ? nil : try HVFMachineConfig.lockConfig(layout)
            defer { writing?.release() }
            var config = try HVFMachineConfig.load(from: layout.config)
            let original = config
            var record = try loadRecord(layout)
            var changes: [String] = []
            var warnings: [String] = []
            let when = before.running ? "at the next restart" : "at the next start"

            // vCPUs and memory.
            if let cpus = change.cpus, cpus != config.cpus {
                changes.append("vCPUs \(config.cpus) → \(cpus) \(when)")
                config.cpus = cpus
            }
            if let memory = change.memoryBytes, Int(memory >> 20) != config.memoryMiB {
                changes.append("memory \(size(UInt64(config.memoryMiB) << 20)) → \(size(memory)) \(when)")
                config.memoryMiB = Int(memory >> 20)
            }
            if Size(config) != Size(original) {
                // The size known to boot: what runs, else what an unproven
                // change replaced, else what the last start had.
                if record.unproven(original) == nil { record.previous = before.runningSize ?? Size(original) }
                record.target = Size(config)
                if record.target == record.previous {
                    record.target = nil
                    record.previous = nil
                }
            }

            // Disks: recorded; grown before the next boot.
            for kind in [Kind.osDisk, .cacheDisk] {
                guard let disk = kind.disk, let value = kind == .osDisk ? change.osDiskBytes : change.cacheDiskBytes,
                    let resource = before[kind], value != resource.configured
                else { continue }
                if value <= resource.min {
                    record.disks[disk.rawValue] = nil
                    changes.append(
                        "\(kind.title): the grow to \(size(resource.configured)) is dropped; it stays \(size(resource.min))"
                    )
                } else {
                    record.disks[disk.rawValue] = value
                    changes.append(
                        "\(kind.title) \(size(resource.configured)) → \(size(value)) \(when), grown offline before the boot"
                    )
                }
            }

            // The cache budget: at once.
            var policy = config.effectiveCachePolicy
            func line(_ kind: Kind, _ old: UInt64, _ new: UInt64) {
                changes.append("\(kind.title) \(kind.format(old)) → \(kind.format(new)) now")
            }
            if let value = change.cacheBudgetBytes, value != policy.maxBytes ?? 0 {
                line(.cacheBudget, policy.maxBytes ?? 0, value)
                policy.maxBytes = value == 0 ? nil : value
            }
            if let value = change.cacheMaxAgeDays, value != policy.maxAgeDays ?? 0 {
                line(.cacheMaxAge, UInt64(policy.maxAgeDays ?? 0), UInt64(value))
                policy.maxAgeDays = value == 0 ? nil : value
            }
            if let value = change.cacheMinFreeBytes, value != policy.minFreeBytes ?? 0 {
                line(.cacheMinFree, policy.minFreeBytes ?? 0, value)
                policy.minFreeBytes = value == 0 ? nil : value
            }
            let policyChanged = policy != config.effectiveCachePolicy
            if policyChanged { config.cache = policy }

            warnings += Self.warnings(change, before: before)
            guard !changes.isEmpty else {
                return Applied(report: before, changes: [], warnings: ["nothing to change"] + warnings, dryRun: dryRun)
            }
            if dryRun { return Applied(report: before, changes: changes, warnings: warnings, dryRun: true) }

            if config != original {
                try keepBeforeResize(layout)
                try config.save(to: layout.config)
                // A live supervisor launched its VMM with the old policy:
                // replace the guest's copy. Otherwise the next launch renders it.
                if policyChanged, HVFFileLock.isHeld(layout.supervisorLock) {
                    try HVFMachineCachePolicy.write(policy, layout: layout)
                }
            }
            writing?.release()
            try saveRecord(record, layout: layout)
            let after = report(layout: layout, capacity: capacity, inspector: inspector, host: host)
            return Applied(report: after, changes: changes, warnings: warnings, dryRun: false)
        }
    }

    /// What a change may cost the work running now.
    static func warnings(_ change: Change, before: Report) -> [String] {
        var out: [String] = []
        if let memory = change.memoryBytes, let used = before[.memory]?.used, Double(memory) < used {
            out.append(
                "the guest uses \(size(UInt64(used))) now: after the restart \(size(memory)) may not hold the same work"
            )
        }
        if let cpus = change.cpus, let busy = before[.cpus]?.used, Double(cpus) < busy {
            out.append(String(format: "%.1f vCPUs are busy now: %d will queue the same work", busy, cpus))
        }
        if let budget = change.cacheBudgetBytes, budget > 0, let used = before[.cacheBudget]?.used,
            Double(budget) < used
        {
            out.append(
                "the stores' disk holds \(size(UInt64(used))) now: the janitor evicts the least recently used units toward \(size(budget)), skipping units in use"
            )
        }
        if let cacheDisk = change.cacheDiskBytes,
            let oldDisk = before[.cacheDisk]?.configured, cacheDisk > oldDisk,
            change.cacheBudgetBytes == nil,
            let budget = before[.cacheBudget]?.configured, budget > 0, budget < cacheDisk
        {
            let suggestedGiB = Swift.max(1, (cacheDisk * 3 / 4) / gib)
            out.append(
                "the cache budget is still \(size(budget)); the janitor will keep evicting at \(size(budget)) until you raise it (e.g. `micropod machine resize --cache-budget \(suggestedGiB)g` or `off`)"
            )
        }
        return out
    }

    /// Drops what waits for a restart: vCPUs and memory back to what runs
    /// (stopped: to the size before a change that never booted), and every
    /// disk grow.
    public static func revertPending(
        layout: HVFMachineLayout, capacity: Micropod_V1_MachineCapacity?, dryRun: Bool = false,
        inspector: any HVFProcessInspecting = HVFDarwinProcessInspector(), host: Host? = nil
    ) throws -> Applied {
        try layout.validatePaths()
        if layout.installInProgress { throw layout.installInProgressError() }
        return try withRecordLock(layout, readOnly: dryRun) {
            let before = report(layout: layout, capacity: capacity, inspector: inspector, host: host)
            if let error = before.configError {
                throw MicropodError.message("failedPrecondition: \(error); nothing was changed")
            }
            let writing = dryRun ? nil : try HVFMachineConfig.lockConfig(layout)
            defer { writing?.release() }
            var config = try HVFMachineConfig.load(from: layout.config)
            let original = config
            var record = try loadRecord(layout)
            var changes: [String] = []
            if let back = before.runningSize ?? record.unproven(config)?.previous, back != Size(config) {
                if back.cpus != config.cpus { changes.append("vCPUs \(config.cpus) → \(back.cpus) (what it had)") }
                if back.memoryMiB != config.memoryMiB {
                    changes.append(
                        "memory \(size(UInt64(config.memoryMiB) << 20)) → \(size(UInt64(back.memoryMiB) << 20)) (what it had)"
                    )
                }
                config.cpus = back.cpus
                config.memoryMiB = back.memoryMiB
            }
            record.previous = nil
            record.target = nil
            for kind in [Kind.osDisk, .cacheDisk] {
                guard let resource = before[kind], let pending = resource.pending else { continue }
                changes.append("\(kind.title): the grow to \(size(pending)) is dropped; it stays \(size(resource.min))")
            }
            record.disks = [:]
            guard !changes.isEmpty else {
                return Applied(report: before, changes: [], warnings: ["nothing waits for a restart"], dryRun: dryRun)
            }
            if dryRun { return Applied(report: before, changes: changes, warnings: [], dryRun: true) }
            if config != original {
                try keepBeforeResize(layout)
                try config.save(to: layout.config)
            }
            writing?.release()
            try saveRecord(record, layout: layout)
            let after = report(layout: layout, capacity: capacity, inspector: inspector, host: host)
            return Applied(report: after, changes: changes, warnings: [], dryRun: false)
        }
    }

    // MARK: At the next start

    /// Grows each disk the record names before the machine boots, while no
    /// supervisor runs (the grow checks that again under the install lock).
    /// Returns what it did, or nil when nothing waited. Never throws: a grow
    /// that failed is recorded as the outcome and dropped (the disk is
    /// unchanged), so the boot goes on and the next start does not repeat it;
    /// one that could not start yet (`failedPrecondition`: the machine is
    /// being started, an install or update runs) stays for the next start.
    @discardableResult
    public static func growPendingDisks(
        layout: HVFMachineLayout, timeout: Duration = .seconds(900), log: @Sendable (String) -> Void = { _ in }
    ) async -> String? {
        guard FileManager.default.fileExists(atPath: layout.resourcesRecord.path),
            let record = try? loadRecord(layout), !record.disks.isEmpty
        else { return nil }
        var targets: [HVFMachineDisks.Disk: UInt64] = [:]
        for (name, bytes) in record.disks {
            guard let disk = HVFMachineDisks.Disk(rawValue: name),
                let sizes = HVFMachineDisks.sizes(disk, layout: layout),
                bytes > sizes.imageBytes
            else { continue }
            targets[disk] = bytes
        }
        guard !targets.isEmpty else {
            try? update(layout) { $0.disks = [:] }
            return nil
        }
        let asked = targets.map { "\($0.key.label) to \(size($0.value))" }.sorted().joined(separator: " and ")
        log("growing the \(asked) before the boot")
        do {
            let grown = try await HVFMachineDisks.grow(targets, layout: layout, timeout: timeout, progress: log)
            let detail =
                grown.isEmpty
                ? "the \(asked) already had that size"
                : "grew the "
                    + grown.map {
                        "\($0.disk.label) \(size($0.before.imageBytes)) → \(size($0.after.imageBytes))"
                    }.joined(separator: " and ")
            try? update(layout) { record in
                for disk in targets.keys { record.disks[disk.rawValue] = nil }
                record.outcome = Outcome(at: Date(), failed: false, detail: detail)
            }
            log(detail)
            return detail
        } catch {
            let message = error.localizedDescription
            let waits = message.hasPrefix("failedPrecondition:")
            let detail =
                waits
                ? "the \(asked) waits for the next start: \(message)"
                : "growing the \(asked) failed, the disks are unchanged: \(message). Ask again with `micropod machine resize` once the cause is fixed"
            try? update(layout) { record in
                if !waits { for disk in targets.keys { record.disks[disk.rawValue] = nil } }
                record.outcome = Outcome(at: Date(), failed: true, detail: detail)
            }
            log("WARNING: \(detail)")
            return detail
        }
    }

    /// The size a supervisor falls back to when the first boot of an
    /// unproven change of vCPUs or memory fails; nil when `config` holds
    /// none (or the size before it would not load either).
    public static func fallback(layout: HVFMachineLayout, config: HVFMachineConfig) -> HVFMachineConfig? {
        guard FileManager.default.fileExists(atPath: layout.resourcesRecord.path),
            let record = try? loadRecord(layout), let (previous, _) = record.unproven(config)
        else { return nil }
        var fallback = config
        fallback.cpus = previous.cpus
        fallback.memoryMiB = previous.memoryMiB
        guard (try? fallback.validate()) != nil else { return nil }
        return fallback
    }

    /// A boot with `config` answered: a change it held is proven.
    static func noteBooted(layout: HVFMachineLayout, config: HVFMachineConfig) {
        guard FileManager.default.fileExists(atPath: layout.resourcesRecord.path),
            let record = try? loadRecord(layout), record.unproven(config) != nil
        else { return }
        try? update(layout) { record in
            guard record.unproven(config) != nil else { return }
            record.previous = nil
            record.target = nil
            record.outcome = Outcome(at: Date(), failed: false, detail: "booted with \(Size(config).summary)")
        }
    }

    /// The first boot with `failed` did not answer: machine.json gets
    /// `fallback`'s vCPUs and memory back (unless someone changed them
    /// since) and the record says why and how to ask again.
    static func noteRolledBack(
        layout: HVFMachineLayout, failed: HVFMachineConfig, fallback: HVFMachineConfig, reason: String
    ) throws -> String {
        let tried = Size(failed)
        let detail =
            "the first boot with \(tried.summary) failed (\(reason)), so the machine went back to \(Size(fallback).summary). "
            + "To try again: `micropod machine resize --cpus \(tried.cpus) --memory \(tried.memoryMiB)m`"
        try HVFMachineConfig.withConfigLock(layout) {
            if var config = try? HVFMachineConfig.load(from: layout.config), Size(config) == tried {
                config.cpus = fallback.cpus
                config.memoryMiB = fallback.memoryMiB
                try config.save(to: layout.config)
            }
        }
        try update(layout) { record in
            record.previous = nil
            record.target = nil
            record.outcome = Outcome(at: Date(), failed: true, detail: detail)
        }
        return detail
    }

    // MARK: Files

    static func loadRecord(_ layout: HVFMachineLayout) throws -> Record {
        let data: Data
        do {
            data = try Data(contentsOf: layout.resourcesRecord)
        } catch CocoaError.fileReadNoSuchFile {
            return Record()
        }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        let record: Record
        do {
            record = try decoder.decode(Record.self, from: data)
        } catch {
            throw MicropodError.message("internal: unreadable \(layout.resourcesRecord.path): \(error)")
        }
        guard record.schema == Record.currentSchema else {
            throw MicropodError.message(
                "failedPrecondition: \(layout.resourcesRecord.path) schema \(record.schema) is not supported")
        }
        return record
    }

    static func saveRecord(_ record: Record, layout: HVFMachineLayout) throws {
        if record.isEmpty {
            if unlink(layout.resourcesRecord.path) != 0, errno != ENOENT {
                throw HVFFiles.posixError("remove \(layout.resourcesRecord.path)")
            }
            return
        }
        var record = record
        record.updatedAt = Date()
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        try HVFFiles.writeAtomically(try encoder.encode(record), to: layout.resourcesRecord)
    }

    /// Read, change and write the record under its lock.
    static func update(_ layout: HVFMachineLayout, _ body: (inout Record) throws -> Void) throws {
        try withRecordLock(layout) {
            var record = try loadRecord(layout)
            try body(&record)
            try saveRecord(record, layout: layout)
        }
    }

    /// `body` under the record's lock; a dry run (`readOnly`) takes none, so
    /// it creates no file either.
    static func withRecordLock<T>(_ layout: HVFMachineLayout, readOnly: Bool = false, _ body: () throws -> T) throws
        -> T
    {
        if readOnly { return try body() }
        guard let lock = try HVFFileLock.acquire(layout.resourcesLock, wait: .seconds(5)) else {
            throw MicropodError.message("unavailable: another change of the machine's size is being saved; retry")
        }
        defer { lock.release() }
        return try body()
    }

    /// machine.json as it is now, kept as machine.json.previous.
    static func keepBeforeResize(_ layout: HVFMachineLayout) throws {
        guard let data = try? Data(contentsOf: layout.config) else { return }
        try HVFFiles.writeAtomically(data, to: layout.configBeforeResize)
    }
}

// MARK: - Messages

extension HVFMachineResources.Report {
    /// As RigService answers it.
    public var message: Micropod_V1_MachineResources {
        .with { m in
            m.resources = resources.map { r in
                .with {
                    $0.name = r.kind.rawValue
                    $0.unit = r.kind.unit
                    if let current = r.current { $0.current = current }
                    $0.configured = r.configured
                    if let pending = r.pending { $0.pending = pending }
                    if let used = r.used { $0.used = used }
                    $0.min = r.min
                    $0.max = r.max
                    $0.step = r.step
                    $0.applies = r.applies.rawValue
                    $0.bounds = r.bounds
                    if let why = r.unavailable { $0.unavailable = why }
                    if let allocated = r.hostAllocatedBytes { $0.hostAllocatedBytes = allocated }
                }
            }
            m.phase = phase.rawValue
            m.restartPending = restartPending
            m.host = .with {
                $0.cpus = UInt32(clamping: host.cpus)
                $0.memoryBytes = host.memoryBytes
                $0.memoryReserveBytes = host.memoryReserveBytes
                $0.volumeFreeBytes = host.volumeFreeBytes
                $0.volumeReserveBytes = host.volumeReserveBytes
                $0.disksUnwrittenBytes = disksUnwrittenBytes
            }
            if let running = containersRunning { m.containersRunning = UInt32(clamping: running) }
            if let outcome {
                m.lastOutcome = outcome.detail
                m.lastOutcomeAt = ISO8601DateFormatter().string(from: outcome.at)
                m.lastOutcomeFailed = outcome.failed
            }
            m.notes = notes
        }
    }
}
