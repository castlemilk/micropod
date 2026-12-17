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
}
