import Foundation
import MicropodCore
import Observation
import SwiftProtobuf

/// The HVF machine's shared dependency caches (`caches.ext4`) over `CacheService`
/// (`GetCacheStatus`, `ListCacheUnits`, `GetCachePolicy`, `PruneCaches`).
protocol HVFCacheControlling: Sendable {
    func status(includeStats: Bool) async throws -> Micropod_V1_CacheStatus
    func listUnits(scope: String, layer: String, tool: String) async throws -> Micropod_V1_ListCacheUnitsResponse
    func policy() async throws -> Micropod_V1_CachePolicy
    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse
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

    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        try await api.unary(
            "CacheService", "PruneCaches", request,
            as: Micropod_V1_PruneCachesResponse.self, timeout: 120)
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

    @ObservationIgnored let client: any HVFCacheControlling

    init(client: any HVFCacheControlling = LocalAPIHVFCacheClient()) {
        self.client = client
    }

    // MARK: - Refresh & filtering

    func refresh() async {
        guard !isRefreshing else { return }
        isRefreshing = true
        defer { isRefreshing = false }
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

    func previewPrune(scope: String? = nil, tool: String? = nil, olderThanDays: Int? = nil, all: Bool = true) async {
        guard !isPruning else { return }
        isPruning = true
        pruneError = nil
        defer { isPruning = false }
        do {
            let request = Self.pruneRequest(
                apply: false, scope: scope, tool: tool, olderThanDays: olderThanDays, all: all)
            prunePreview = try await client.prune(request)
        } catch {
            pruneError = Self.describe(error)
        }
    }

    func applyPrune(scope: String? = nil, tool: String? = nil, olderThanDays: Int? = nil, all: Bool = true) async {
        guard !isPruning else { return }
        isPruning = true
        pruneError = nil
        defer { isPruning = false }
        do {
            let request = Self.pruneRequest(
                apply: true, scope: scope, tool: tool, olderThanDays: olderThanDays, all: all)
            lastPruneResult = try await client.prune(request)
            prunePreview = nil
            await refresh()
        } catch {
            pruneError = Self.describe(error)
        }
    }

    func clearPrunePreview() {
        prunePreview = nil
        pruneError = nil
    }

    /// Previews and unit tests.
    func applyForPreview(
        _ status: Micropod_V1_CacheStatus?, policy: Micropod_V1_CachePolicy? = nil, error: String? = nil
    ) {
        self.status = status
        self.units = status?.units ?? []
        self.policy = policy ?? (status?.hasPolicy == true ? status?.policy : nil)
        self.error = error
        self.measuredAt = status != nil ? Date() : nil
    }

    static func pruneRequest(
        apply: Bool, scope: String? = nil, tool: String? = nil, olderThanDays: Int? = nil, all: Bool = true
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
