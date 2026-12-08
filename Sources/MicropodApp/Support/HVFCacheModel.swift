import Foundation
import MicropodCore
import MicropodRuntime
import Observation
import SwiftProtobuf

/// The HVF machine's shared dependency caches (`caches.ext4`) over `CacheService`
/// (`GetCacheStatus`, `ListCacheUnits`, `GetCachePolicy`, `SetCachePolicy`,
/// `SampleCacheDedupe`, `ExplainContainerCache`, `PruneCaches`).
protocol HVFCacheControlling: Sendable {
    func status(includeStats: Bool) async throws -> Micropod_V1_CacheStatus
    func listUnits(scope: String, layer: String, tool: String) async throws -> Micropod_V1_ListCacheUnitsResponse
    func policy() async throws -> Micropod_V1_CachePolicy
    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse
    func trim(_ request: Micropod_V1_TrimCachesRequest) async throws -> Micropod_V1_PruneCachesResponse
    func dedupe(buckets: Int) async throws -> Micropod_V1_CacheDedupeSample
    func updatePolicy(_ request: Micropod_V1_SetCachePolicyRequest) async throws -> Micropod_V1_SetCachePolicyResponse
    func explain(container: String) async throws -> Micropod_V1_ContainerCacheExplain
}

extension HVFCacheControlling {
    func listUnits(scope: String = "", layer: String = "", tool: String = "") async throws
        -> Micropod_V1_ListCacheUnitsResponse
    {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "cache unit listing is not available")
    }

    func policy() async throws -> Micropod_V1_CachePolicy {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "cache policy is not available")
    }

    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "cache prune is not available")
    }

    func dedupe(buckets: Int = 32) async throws -> Micropod_V1_CacheDedupeSample {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "cache dedupe sampling is not available")
    }

    func trim(_ request: Micropod_V1_TrimCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "cache trims are not available")
    }

    func updatePolicy(_ request: Micropod_V1_SetCachePolicyRequest) async throws -> Micropod_V1_SetCachePolicyResponse {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "cache policy updates are not available")
    }

    func explain(container: String) async throws -> Micropod_V1_ContainerCacheExplain {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "container cache explain is not available")
    }
}

/// `HVFCacheControlling` through `LocalAPI` (api.sock, then loopback TCP).
struct LocalAPIHVFCacheClient: HVFCacheControlling {
    let api: LocalAPI

    init(api: LocalAPI = .live()) { self.api = api }

    func status(includeStats: Bool = true) async throws -> Micropod_V1_CacheStatus {
        try await api.unary(
            "CacheService", "GetCacheStatus",
            Micropod_V1_GetCacheStatusRequest.with { $0.includeStats = includeStats },
            as: Micropod_V1_CacheStatus.self, timeout: 15)
    }

    func listUnits(scope: String = "", layer: String = "", tool: String = "") async throws
        -> Micropod_V1_ListCacheUnitsResponse
    {
        try await api.unary(
            "CacheService", "ListCacheUnits",
            Micropod_V1_ListCacheUnitsRequest.with {
                $0.scope = scope
                $0.layer = layer
                $0.tool = tool
            },
            as: Micropod_V1_ListCacheUnitsResponse.self, timeout: 15)
    }

    func policy() async throws -> Micropod_V1_CachePolicy {
        try await api.unary(
            "CacheService", "GetCachePolicy", Micropod_V1_Empty(),
            as: Micropod_V1_CachePolicy.self, timeout: 10)
    }

    /// A pass may run for the policy's budget (at most an hour); the daemon
    /// answers when it ends.
    static let passWaitSeconds = 3660

    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        try await api.unary(
            "CacheService", "PruneCaches", request,
            as: Micropod_V1_PruneCachesResponse.self, timeout: Self.passWaitSeconds)
    }

    func trim(_ request: Micropod_V1_TrimCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        try await api.unary(
            "CacheService", "TrimCaches", request,
            as: Micropod_V1_PruneCachesResponse.self, timeout: Self.passWaitSeconds)
    }

    func dedupe(buckets: Int = 32) async throws -> Micropod_V1_CacheDedupeSample {
        try await api.unary(
            "CacheService", "SampleCacheDedupe",
            Micropod_V1_SampleCacheDedupeRequest.with { $0.buckets = UInt32(max(1, min(256, buckets))) },
            as: Micropod_V1_CacheDedupeSample.self, timeout: 30)
    }

    func updatePolicy(_ request: Micropod_V1_SetCachePolicyRequest) async throws -> Micropod_V1_SetCachePolicyResponse {
        try await api.unary(
            "CacheService", "SetCachePolicy", request,
            as: Micropod_V1_SetCachePolicyResponse.self, timeout: 15)
    }

    func explain(container: String) async throws -> Micropod_V1_ContainerCacheExplain {
        try await api.unary(
            "CacheService", "ExplainContainerCache",
            Micropod_V1_ContainerRef.with { $0.id = container },
            as: Micropod_V1_ContainerCacheExplain.self, timeout: 10)
    }
}

/// Safe preset targets for dry-run / apply eviction in the desktop UI.
enum HVFPrunePreset: String, CaseIterable, Identifiable, Sendable {
    case olderThan14d
    case olderThan7d
    case olderThan30d
    case partialGoTrim
    case allIdle

    var id: String { rawValue }

    var title: String {
        switch self {
        case .olderThan14d: "Idle > 14 days"
        case .olderThan7d: "Idle > 7 days"
        case .olderThan30d: "Idle > 30 days"
        case .partialGoTrim: "Trim Go build > 7d"
        case .allIdle: "All idle units"
        }
    }

    var olderThanDays: Int? {
        switch self {
        case .olderThan14d: 14
        case .olderThan7d, .partialGoTrim: 7
        case .olderThan30d: 30
        case .allIdle: nil
        }
    }

    var tool: String? {
        self == .partialGoTrim ? "gobuild" : nil
    }

    var partialGoBuild: Bool? {
        self == .partialGoTrim ? true : nil
    }
}

/// Lightweight host APFS disk allocation summary for `~/.micropod/hvf`.
struct HVFHostDiskFootprint: Equatable, Sendable {
    var osAllocatedBytes: UInt64?
    var osImageBytes: UInt64?
    var cacheAllocatedBytes: UInt64?
    var cacheImageBytes: UInt64?
    var payloadVersionCount: Int

    static func read(environment: [String: String] = ProcessInfo.processInfo.environment) -> HVFHostDiskFootprint? {
        let layout = HVFMachineLayout(environment: environment)
        let os = HVFMachineDisks.sizes(.os, layout: layout)
        let cache = HVFMachineDisks.sizes(.cache, layout: layout)
        let versions =
            (try? FileManager.default.contentsOfDirectory(atPath: layout.versionsDirectory.path))?
            .filter { !$0.hasPrefix(".") }.count ?? 0
        guard os != nil || cache != nil || versions > 0 else { return nil }
        return HVFHostDiskFootprint(
            osAllocatedBytes: os?.allocatedBytes,
            osImageBytes: os?.imageBytes,
            cacheAllocatedBytes: cache?.allocatedBytes,
            cacheImageBytes: cache?.imageBytes,
            payloadVersionCount: versions)
    }
}

/// Observable state for HVF shared dependency caches (`caches.ext4`), driving
/// both `CacheView` and compact tray telemetry. Supports safe dry-run -> apply
/// eviction so operators always inspect what would be freed first.
@MainActor
@Observable
final class HVFCacheModel {
    private(set) var status: Micropod_V1_CacheStatus?
    private(set) var policy: Micropod_V1_CachePolicy?
    private(set) var units: [Micropod_V1_CacheUnit] = []
    private(set) var isRefreshing = false
    private(set) var isPruning = false
    private(set) var error: String?
    private(set) var measuredAt: Date?
    private(set) var prunePreview: Micropod_V1_PruneCachesResponse?
    private(set) var lastPruneResult: Micropod_V1_PruneCachesResponse?
    private(set) var pruneError: String?
    private(set) var dedupeSample: Micropod_V1_CacheDedupeSample?
    private(set) var isSamplingDedupe = false
    private(set) var dedupeError: String?
    private(set) var isUpdatingPolicy = false
    private(set) var policyError: String?
    private(set) var policyWarnings: [String] = []
    private(set) var hostDiskFootprint: HVFHostDiskFootprint?

    @ObservationIgnored let client: any HVFCacheControlling

    init(client: any HVFCacheControlling = LocalAPIHVFCacheClient()) {
        self.client = client
    }

    // MARK: - Refresh & filtering

    func refresh() async {
        guard !isRefreshing else { return }
        isRefreshing = true
        defer { isRefreshing = false }
        let diskTask = Task.detached(priority: .utility) { HVFHostDiskFootprint.read() }
        do {
            let loaded = try await client.status(includeStats: true)
            status = loaded
            units = loaded.units
            if loaded.hasPolicy {
                policy = loaded.policy
            } else if let fetchedPolicy = try? await client.policy() {
                policy = fetchedPolicy
            }
            error = nil
            measuredAt = Date()
        } catch {
            // Even when the guest is stopped (`failed_precondition`), `GetCachePolicy`
            // reads machine.json locally so policy visibility stays accurate.
            if let fetchedPolicy = try? await client.policy() {
                policy = fetchedPolicy
            }
            self.error = Self.describe(error)
        }
        hostDiskFootprint = await diskTask.value
    }

    func refreshUnits(scope: String = "", layer: String = "", tool: String = "") async {
        do {
            let response = try await client.listUnits(scope: scope, layer: layer, tool: tool)
            units = response.units
            error = nil
        } catch {
            self.error = Self.describe(error)
        }
    }

    // MARK: - Safe dry-run -> apply prune

    func previewPrune(
        scope: String? = nil, tool: String? = nil, olderThanDays: Int? = nil,
        partialGoBuild: Bool? = nil, maxBytes: UInt64? = nil, all: Bool = true
    ) async {
        guard !isPruning else { return }
        isPruning = true
        pruneError = nil
        defer { isPruning = false }
        do {
            let request = Self.pruneRequest(
                apply: false, scope: scope, tool: tool, olderThanDays: olderThanDays,
                partialGoBuild: partialGoBuild, maxBytes: maxBytes, all: all)
            prunePreview = try await client.prune(request)
        } catch {
            pruneError = Self.describe(error)
        }
    }

    func applyPrune(
        scope: String? = nil, tool: String? = nil, olderThanDays: Int? = nil,
        partialGoBuild: Bool? = nil, maxBytes: UInt64? = nil, all: Bool = true
    ) async {
        guard !isPruning else { return }
        isPruning = true
        pruneError = nil
        defer { isPruning = false }
        do {
            let request = Self.pruneRequest(
                apply: true, scope: scope, tool: tool, olderThanDays: olderThanDays,
                partialGoBuild: partialGoBuild, maxBytes: maxBytes, all: all)
            lastPruneResult = try await client.prune(request)
            prunePreview = nil
            await refresh()
        } catch {
            pruneError = Self.describe(error)
        }
    }

    func sampleDedupe(buckets: Int = 32) async {
        guard !isSamplingDedupe else { return }
        isSamplingDedupe = true
        dedupeError = nil
        defer { isSamplingDedupe = false }
        do {
            dedupeSample = try await client.dedupe(buckets: buckets)
        } catch {
            dedupeError = Self.describe(error)
        }
    }

    func updatePolicy(_ request: Micropod_V1_SetCachePolicyRequest) async {
        guard !isUpdatingPolicy else { return }
        isUpdatingPolicy = true
        policyError = nil
        policyWarnings = []
        defer { isUpdatingPolicy = false }
        do {
            let response = try await client.updatePolicy(request)
            policy = response.policy
            policyWarnings = response.warnings
            await refresh()
        } catch {
            policyError = Self.describe(error)
        }
    }

    func clearPrunePreview() {
        prunePreview = nil
        pruneError = nil
    }

    /// Settings' "Trim now": one pass to the policy's own targets, as the
    /// janitor would run it (caps first, in-use Go build caches live-trimmed),
    /// then a refresh.
    func trimNow() async {
        guard !isPruning, let request = Self.trimNowRequest(pressure: pressure, policy: effectivePolicy) else {
            return
        }
        isPruning = true
        pruneError = nil
        defer { isPruning = false }
        do {
            lastPruneResult = try await client.trim(request)
            await refresh()
        } catch {
            pruneError = Self.describe(error)
        }
    }

    /// The request "Trim now" sends: the stores down to the ceiling (when
    /// there is one) and the cache disk up to its low-water target, which
    /// also takes every unit over its cap back to it. nil without either (a
    /// guest that reports no pressure and a policy with no ceiling): never a
    /// sweep of every idle unit.
    static func trimNowRequest(pressure: Micropod_V1_CachePressure?, policy: Micropod_V1_CachePolicy?)
        -> Micropod_V1_TrimCachesRequest?
    {
        var req = Micropod_V1_TrimCachesRequest()
        req.apply = true
        req.reason = "desktop-trim"
        if let policy, policy.hasMaxBytes, policy.maxBytes > 0 { req.maxBytes = policy.maxBytes }
        if let pressure, pressure.warnFreeBytes > 0 { req.targetFreeBytes = pressure.warnFreeBytes }
        return req.hasMaxBytes || req.hasTargetFreeBytes ? req : nil
    }

    var pressure: Micropod_V1_CachePressure? {
        guard let status, status.hasPressure else { return nil }
        return status.pressure
    }

    var janitor: Micropod_V1_CacheJanitor? {
        guard let status, status.hasJanitor else { return nil }
        return status.janitor
    }

    /// Bytes per scope (largest first), and whether any unit of it is over
    /// its cap.
    var scopeUsage: [HVFCacheScopeUsage] {
        var bytes: [String: UInt64] = [:]
        var over: Set<String> = []
        for unit in units {
            bytes[unit.scope, default: 0] += unit.bytes
            if unit.hasOverCapBytes, unit.overCapBytes > 0 { over.insert(unit.scope) }
        }
        return bytes.map { HVFCacheScopeUsage(scope: $0.key, bytes: $0.value, overCap: over.contains($0.key)) }
            .sorted { $0.bytes != $1.bytes ? $0.bytes > $1.bytes : $0.scope < $1.scope }
    }

    /// Previews and unit tests.
    func applyForPreview(
        _ status: Micropod_V1_CacheStatus?, policy: Micropod_V1_CachePolicy? = nil, error: String? = nil,
        hostDiskFootprint: HVFHostDiskFootprint? = nil
    ) {
        self.status = status
        self.units = status?.units ?? []
        self.policy = policy ?? (status?.hasPolicy == true ? status?.policy : nil)
        self.error = error
        self.measuredAt = status != nil ? Date() : nil
        self.hostDiskFootprint = hostDiskFootprint
    }

    static func pruneRequest(
        apply: Bool, scope: String? = nil, tool: String? = nil, olderThanDays: Int? = nil,
        partialGoBuild: Bool? = nil, maxBytes: UInt64? = nil, all: Bool = true
    ) -> Micropod_V1_PruneCachesRequest {
        Micropod_V1_PruneCachesRequest.with { req in
            req.apply = apply
            var hasFilter = false
            if let scope, !scope.isEmpty {
                req.scope = scope
                hasFilter = true
            }
            if let tool, !tool.isEmpty {
                req.tool = tool
                hasFilter = true
            }
            if let days = olderThanDays, days > 0 {
                req.olderThanSecs = Int64(days) * 86_400
                hasFilter = true
            }
            if let maxBytes, maxBytes > 0 {
                req.maxBytes = maxBytes
                hasFilter = true
            }
            if let partialGoBuild {
                req.partialGoBuild = partialGoBuild
            }
            req.all = !hasFilter && all
            req.reason = "desktop"
        }
    }

    // MARK: - Derived presentation

    var isAvailable: Bool { status != nil }

    var effectivePolicy: Micropod_V1_CachePolicy? {
        if let status, status.hasPolicy { return status.policy }
        return policy
    }

    var totalBytes: UInt64 { status?.totals.totalBytes ?? 0 }
    var l0Bytes: UInt64 { status?.totals.l0Bytes ?? 0 }
    var l1Bytes: UInt64 { status?.totals.l1Bytes ?? 0 }
    var unitCount: Int { Int(status?.totals.unitCount ?? Int32(units.count)) }
    var scopeCount: Int { Int(status?.totals.scopeCount ?? Int32(Set(units.map(\.scope)).count)) }
    var inUseCount: Int { Int(status?.totals.inUseCount ?? Int32(units.count(where: \.inUse))) }
    var dirtyCount: Int {
        if let totals = status?.totals, totals.hasDirtyCount { return Int(totals.dirtyCount) }
        return units.count { $0.hasDirty && $0.dirty }
    }

    var diskSizeBytes: UInt64? {
        guard let disk = status?.cacheDisk, disk.hasSizeBytes, disk.sizeBytes > 0 else { return nil }
        return disk.sizeBytes
    }

    var diskFreeBytes: UInt64? {
        guard let disk = status?.cacheDisk, disk.hasFreeBytes else { return nil }
        return disk.freeBytes
    }

    var diskUsedBytes: UInt64? {
        guard let size = diskSizeBytes, let free = diskFreeBytes else { return nil }
        return size >= free ? size - free : 0
    }

    var budgetCapBytes: UInt64 {
        if let max = status?.budget.maxBytes, max > 0 { return max }
        if let diskSize = diskSizeBytes { return diskSize }
        return 0
    }

    var budgetMinFreeBytes: UInt64 {
        status?.budget.minFreeBytes ?? effectivePolicy?.minFreeBytes ?? 0
    }

    var budgetUtilizationPct: Double? {
        guard let budget = status?.budget, budget.hasUtilizationPct else { return nil }
        return budget.utilizationPct
    }

    var emptyUnitCount: Int {
        units.count { $0.bytes == 0 }
    }

    var emptyScopeCount: Int {
        guard let scopes = status?.scopes else { return 0 }
        return scopes.values.count { $0.units.isEmpty }
    }

    var attachTotal: UInt64 {
        guard let m = status?.metrics, status?.hasMetrics == true else { return 0 }
        return m.attach.values.reduce(0, +)
    }

    var actionableSkipCounts: [(reason: String, count: UInt64)] {
        guard let m = status?.metrics, status?.hasMetrics == true else { return [] }
        return m.skip
            .filter { $0.key != "not-installed" && $0.value > 0 }
            .sorted { lhs, rhs in lhs.value != rhs.value ? lhs.value > rhs.value : lhs.key < rhs.key }
            .map { (reason: $0.key, count: $0.value) }
    }

    var sealedGo: Micropod_V1_SealedGoStatus? {
        guard let status, status.hasSealed else { return nil }
        return status.sealed
    }

    var sealedBatchErrorCount: Int {
        guard let sealed = sealedGo else { return 0 }
        return sealed.keys.flatMap(\.batches).reduce(0) { $0 + Int($1.errorCount) }
    }

    var evictionShortfall: Micropod_V1_CacheEvictionShortfall? {
        guard let ev = status?.evictions, ev.hasShortfall else { return nil }
        return ev.shortfall
    }

    var sortedUnits: [Micropod_V1_CacheUnit] {
        units.sorted { lhs, rhs in
            if lhs.bytes != rhs.bytes { return lhs.bytes > rhs.bytes }
            if lhs.scope != rhs.scope { return lhs.scope < rhs.scope }
            return lhs.unit < rhs.unit
        }
    }

    var availableScopes: [String] {
        Array(Set(units.map(\.scope))).sorted()
    }

    var unavailableMessage: String? {
        if let status, status.hasUnavailable, !status.unavailable.isEmpty { return status.unavailable }
        return nil
    }

    private static func describe(_ error: Error) -> String {
        if let remote = error as? LocalAPI.RemoteError { return remote.message }
        return error.localizedDescription
    }
}

/// One scope's bytes in the Caches settings, and whether a unit of it is
/// over its cap.
struct HVFCacheScopeUsage: Identifiable, Equatable {
    let scope: String
    let bytes: UInt64
    let overCap: Bool
    var id: String { scope }
}
