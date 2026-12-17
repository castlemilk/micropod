import Foundation
import MicropodCore

/// Live acceleration recommendation report (`GET /micropod/recommendations`).
///
/// Generated directly inside the guest engine with zero disk walks from live
/// metrics, cache policy, sealed Go state, active containers, cached images,
/// and volume reuse tracking.
public struct HVFRecommendationsReport: Codable, Sendable, Equatable {
    public struct ActiveAccelerator: Codable, Sendable, Equatable, Identifiable {
        public let id: String
        public let title: String
        /// `active`, `partial`, or `off`.
        public let status: String
        public let detail: String

        public init(id: String, title: String, status: String, detail: String) {
            self.id = id
            self.title = title
            self.status = status
            self.detail = detail
        }
    }

    public struct Recommendation: Codable, Sendable, Equatable, Identifiable {
        public let id: String
        /// `toolchains`, `caches`, `storage`, or `runtime`.
        public let category: String
        /// `high`, `medium`, or `low`.
        public let impact: String
        public let title: String
        public let summary: String
        public let current: String
        public let recommended: String
        public let evidence: [String]?
        public let command: String?
        public let affected: [String]?

        public init(
            id: String, category: String, impact: String, title: String, summary: String,
            current: String, recommended: String, evidence: [String]? = nil,
            command: String? = nil, affected: [String]? = nil
        ) {
            self.id = id
            self.category = category
            self.impact = impact
            self.title = title
            self.summary = summary
            self.current = current
            self.recommended = recommended
            self.evidence = evidence
            self.command = command
            self.affected = affected
        }
    }

    public struct VersionUsageRow: Codable, Sendable, Equatable, Identifiable {
        public var id: String { version }
        public let version: String
        public let count: Int
        public let images: [String]?

        public init(version: String, count: Int, images: [String]? = nil) {
            self.version = version
            self.count = count
            self.images = images
        }
    }

    public struct VersionAlignmentGroup: Codable, Sendable, Equatable, Identifiable {
        public var id: String { ecosystem }
        public let ecosystem: String
        public let dominantVersion: String
        public let versions: [VersionUsageRow]
        public let fragmented: Bool

        private enum CodingKeys: String, CodingKey {
            case ecosystem
            case dominantVersion = "dominant_version"
            case versions
            case fragmented
        }

        public init(ecosystem: String, dominantVersion: String, versions: [VersionUsageRow], fragmented: Bool) {
            self.ecosystem = ecosystem
            self.dominantVersion = dominantVersion
            self.versions = versions
            self.fragmented = fragmented
        }
    }

    public let generatedAt: String
    public let score: Int
    public let activeAccelerators: [ActiveAccelerator]
    public let recommendations: [Recommendation]
    public let versionGroups: [VersionAlignmentGroup]

    private enum CodingKeys: String, CodingKey {
        case generatedAt = "generated_at"
        case score
        case activeAccelerators = "active_accelerators"
        case recommendations
        case versionGroups = "version_groups"
    }

    public init(
        generatedAt: String, score: Int, activeAccelerators: [ActiveAccelerator],
        recommendations: [Recommendation], versionGroups: [VersionAlignmentGroup]
    ) {
        self.generatedAt = generatedAt
        self.score = score
        self.activeAccelerators = activeAccelerators
        self.recommendations = recommendations
        self.versionGroups = versionGroups
    }

    /// Return a copy whose `recommendations` are filtered by optional category
    /// (`toolchains`, `caches`, `storage`, `runtime`) and/or impact (`high`,
    /// `medium`, `low`).
    public func filtered(category: String? = nil, impact: String? = nil) -> HVFRecommendationsReport {
        let cat = category?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() ?? ""
        let imp = impact?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() ?? ""
        guard !cat.isEmpty || !imp.isEmpty else { return self }
        let kept = recommendations.filter { rec in
            (cat.isEmpty || rec.category.lowercased() == cat)
                && (imp.isEmpty || rec.impact.lowercased() == imp)
        }
        return HVFRecommendationsReport(
            generatedAt: generatedAt, score: score, activeAccelerators: activeAccelerators,
            recommendations: kept, versionGroups: versionGroups)
    }
}

/// One unreferenced named volume row returned by `GET /micropod/volumes/stale`
/// and `POST /micropod/volumes/prune`.
public struct HVFStaleVolumeRow: Codable, Sendable, Equatable, Identifiable {
    public var id: String { name }
    public let name: String
    public let sizeBytes: Int64
    public let sizeCached: Bool
    public let unusedSeconds: Int64
    public let useCount: UInt64
    public let createdAt: String?
    public let lastActiveAt: String?
    public let reusableCache: Bool
    public let labels: [String: String]?

    private enum CodingKeys: String, CodingKey {
        case name
        case sizeBytes = "size_bytes"
        case sizeCached = "size_cached"
        case unusedSeconds = "unused_seconds"
        case useCount = "use_count"
        case createdAt = "created_at"
        case lastActiveAt = "last_active_at"
        case reusableCache = "reusable_cache"
        case labels
    }

    public init(
        name: String, sizeBytes: Int64, sizeCached: Bool, unusedSeconds: Int64, useCount: UInt64,
        createdAt: String? = nil, lastActiveAt: String? = nil, reusableCache: Bool, labels: [String: String]? = nil
    ) {
        self.name = name
        self.sizeBytes = sizeBytes
        self.sizeCached = sizeCached
        self.unusedSeconds = unusedSeconds
        self.useCount = useCount
        self.createdAt = createdAt
        self.lastActiveAt = lastActiveAt
        self.reusableCache = reusableCache
        self.labels = labels
    }
}

/// Reuse-aware unreferenced named volume classification (`GET /micropod/volumes/stale`).
public struct HVFStaleVolumesReport: Codable, Sendable, Equatable {
    public let unusedForSeconds: Int64
    public let unreferencedNamed: Int
    public let staleCount: Int
    public let staleBytes: Int64
    public let reusableCacheCount: Int
    public let reusableCacheBytes: Int64
    public let recentCount: Int
    public let recentBytes: Int64
    public let stale: [HVFStaleVolumeRow]
    public let reusableCaches: [HVFStaleVolumeRow]

    private enum CodingKeys: String, CodingKey {
        case unusedForSeconds = "unused_for_seconds"
        case unreferencedNamed = "unreferenced_named"
        case staleCount = "stale_count"
        case staleBytes = "stale_bytes"
        case reusableCacheCount = "reusable_cache_count"
        case reusableCacheBytes = "reusable_cache_bytes"
        case recentCount = "recent_count"
        case recentBytes = "recent_bytes"
        case stale
        case reusableCaches = "reusable_caches"
    }

    public init(
        unusedForSeconds: Int64, unreferencedNamed: Int, staleCount: Int, staleBytes: Int64,
        reusableCacheCount: Int, reusableCacheBytes: Int64, recentCount: Int, recentBytes: Int64,
        stale: [HVFStaleVolumeRow], reusableCaches: [HVFStaleVolumeRow]
    ) {
        self.unusedForSeconds = unusedForSeconds
        self.unreferencedNamed = unreferencedNamed
        self.staleCount = staleCount
        self.staleBytes = staleBytes
        self.reusableCacheCount = reusableCacheCount
        self.reusableCacheBytes = reusableCacheBytes
        self.recentCount = recentCount
        self.recentBytes = recentBytes
        self.stale = stale
        self.reusableCaches = reusableCaches
    }
}

/// Reuse-aware stale volume prune response (`POST /micropod/volumes/prune`).
public struct HVFStaleVolumesPruneResult: Codable, Sendable, Equatable {
    public let dryRun: Bool
    public let unusedForSeconds: Int64
    public let keepCaches: Bool
    public let pruned: [HVFStaleVolumeRow]
    public let reclaimedBytes: Int64
    public let keptReusableCaches: Int
    public let keptReusableBytes: Int64

    private enum CodingKeys: String, CodingKey {
        case dryRun = "dry_run"
        case unusedForSeconds = "unused_for_seconds"
        case keepCaches = "keep_caches"
        case pruned
        case reclaimedBytes = "reclaimed_bytes"
        case keptReusableCaches = "kept_reusable_caches"
        case keptReusableBytes = "kept_reusable_bytes"
    }

    public init(
        dryRun: Bool, unusedForSeconds: Int64, keepCaches: Bool, pruned: [HVFStaleVolumeRow],
        reclaimedBytes: Int64, keptReusableCaches: Int, keptReusableBytes: Int64
    ) {
        self.dryRun = dryRun
        self.unusedForSeconds = unusedForSeconds
        self.keepCaches = keepCaches
        self.pruned = pruned
        self.reclaimedBytes = reclaimedBytes
        self.keptReusableCaches = keptReusableCaches
        self.keptReusableBytes = keptReusableBytes
    }
}

extension HVFMachineClient {
    /// Fetch live acceleration recommendations and version alignment analysis
    /// from the guest engine (`GET /micropod/recommendations`).
    public func recommendations(timeout: Duration = .seconds(10)) async throws -> HVFRecommendationsReport {
        guard FileManager.default.fileExists(atPath: layout.dockerSocket.path) else {
            throw MicropodError.message(
                "failedPrecondition: hvf machine is not running (no socket at \(layout.dockerSocket.path)); "
                    + "start with `micropod machine start`")
        }
        let resp = try await docker.request("GET", "/micropod/recommendations", timeout: timeout)
        guard resp.status == 200 else {
            throw MicropodError.message(
                "guest recommendations failed (HTTP \(resp.status)): \(String(decoding: resp.body, as: UTF8.self))")
        }
        return try JSONDecoder().decode(HVFRecommendationsReport.self, from: resp.body)
    }

    /// Inspect reuse-aware unreferenced named volumes (`GET /micropod/volumes/stale`).
    public func staleVolumes(
        unusedFor: String? = nil, measure: Bool = false, timeout: Duration = .seconds(30)
    ) async throws -> HVFStaleVolumesReport {
        guard FileManager.default.fileExists(atPath: layout.dockerSocket.path) else {
            throw MicropodError.message(
                "failedPrecondition: hvf machine is not running (no socket at \(layout.dockerSocket.path)); "
                    + "start with `micropod machine start`")
        }
        var query: [String: String] = [:]
        if let unusedFor, !unusedFor.isEmpty { query["unused_for"] = unusedFor }
        if measure { query["measure"] = "1" }
        let resp = try await docker.request("GET", "/micropod/volumes/stale", query: query, timeout: timeout)
        guard resp.status == 200 else {
            let body = String(decoding: resp.body, as: UTF8.self)
            if resp.status == 400 {
                throw MicropodError.message("invalidArgument: \(body)")
            }
            throw MicropodError.message("guest stale volumes failed (HTTP \(resp.status)): \(body)")
        }
        return try JSONDecoder().decode(HVFStaleVolumesReport.self, from: resp.body)
    }

    /// Prune abandoned unreferenced named volumes while keeping reusable caches
    /// by default (`POST /micropod/volumes/prune`). Defaults to a dry run unless
    /// `apply` is true.
    public func pruneStaleVolumes(
        unusedFor: String? = nil, keepCaches: Bool = true, apply: Bool = false, timeout: Duration = .seconds(120)
    ) async throws -> HVFStaleVolumesPruneResult {
        guard FileManager.default.fileExists(atPath: layout.dockerSocket.path) else {
            throw MicropodError.message(
                "failedPrecondition: hvf machine is not running (no socket at \(layout.dockerSocket.path)); "
                    + "start with `micropod machine start`")
        }
        var query: [String: String] = [
            "keep_caches": keepCaches ? "1" : "0",
            "dry_run": apply ? "0" : "1",
        ]
        if apply { query["apply"] = "1" }
        if let unusedFor, !unusedFor.isEmpty { query["unused_for"] = unusedFor }
        let resp = try await docker.request("POST", "/micropod/volumes/prune", query: query, timeout: timeout)
        guard resp.status == 200 else {
            let body = String(decoding: resp.body, as: UTF8.self)
            if resp.status == 400 {
                throw MicropodError.message("invalidArgument: \(body)")
            }
            throw MicropodError.message("guest stale volume prune failed (HTTP \(resp.status)): \(body)")
        }
        return try JSONDecoder().decode(HVFStaleVolumesPruneResult.self, from: resp.body)
    }
}
