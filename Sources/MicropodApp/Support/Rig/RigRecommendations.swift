import Foundation
import MicropodCore
import MicropodRuntime
import SwiftUI

/// Category filter for acceleration recommendations.
enum RigRecommendationCategory: String, CaseIterable, Identifiable, Sendable {
    case all
    case toolchains
    case caches
    case storage
    case runtime

    var id: String { rawValue }

    var title: String {
        switch self {
        case .all: "All"
        case .toolchains: "Toolchains & Versions"
        case .caches: "Caches"
        case .storage: "Storage"
        case .runtime: "Runtime"
        }
    }

    var shortTitle: String {
        switch self {
        case .all: "All"
        case .toolchains: "Toolchains"
        case .caches: "Caches"
        case .storage: "Storage"
        case .runtime: "Runtime"
        }
    }

    var symbol: String {
        switch self {
        case .all: "sparkles"
        case .toolchains: "square.stack.3d.up"
        case .caches: "archivebox"
        case .storage: "internaldrive"
        case .runtime: "cpu"
        }
    }

    static func parse(_ raw: String) -> RigRecommendationCategory {
        switch raw.lowercased() {
        case "toolchains": .toolchains
        case "caches": .caches
        case "storage": .storage
        case "runtime": .runtime
        default: .caches
        }
    }
}

/// Priority impact level for a recommendation.
enum RigRecommendationImpact: String, Comparable, Sendable {
    case high
    case medium
    case low

    var rank: Int {
        switch self {
        case .high: 0
        case .medium: 1
        case .low: 2
        }
    }

    static func < (lhs: Self, rhs: Self) -> Bool { lhs.rank < rhs.rank }

    var title: String {
        switch self {
        case .high: "High impact"
        case .medium: "Medium impact"
        case .low: "Low impact"
        }
    }

    var shortTitle: String {
        switch self {
        case .high: "High"
        case .medium: "Medium"
        case .low: "Low"
        }
    }

    var symbol: String {
        switch self {
        case .high: "bolt.fill"
        case .medium: "arrow.up.right.circle.fill"
        case .low: "info.circle.fill"
        }
    }

    var color: Color {
        switch self {
        case .high: Tokens.Palette.danger
        case .medium: Tokens.Palette.warning
        case .low: Tokens.Palette.accentText
        }
    }

    static func parse(_ raw: String) -> RigRecommendationImpact {
        switch raw.lowercased() {
        case "high": .high
        case "medium": .medium
        default: .low
        }
    }
}

/// Status of an individual engine accelerator feature.
enum RigAcceleratorState: String, Sendable {
    case active
    case partial
    case off

    var title: String {
        switch self {
        case .active: "Active"
        case .partial: "Partial"
        case .off: "Off"
        }
    }

    var symbol: String {
        switch self {
        case .active: "checkmark.circle.fill"
        case .partial: "circle.lefthalf.filled"
        case .off: "minus.circle"
        }
    }

    var color: Color {
        switch self {
        case .active: Tokens.Palette.success
        case .partial: Tokens.Palette.warning
        case .off: Tokens.Palette.tertiary
        }
    }

    static func parse(_ raw: String) -> RigAcceleratorState {
        switch raw.lowercased() {
        case "active": .active
        case "partial": .partial
        default: .off
        }
    }
}

struct RigAcceleratorItem: Identifiable, Equatable, Sendable {
    var id: String
    var title: String
    var state: RigAcceleratorState
    var detail: String
}

struct RigRecommendationItem: Identifiable, Equatable, Sendable {
    var id: String
    var category: RigRecommendationCategory
    var impact: RigRecommendationImpact
    var title: String
    var summary: String
    var current: String
    var recommended: String
    var evidence: [String]
    var command: String?
    var affected: [String]
}

struct RigVersionUsageItem: Identifiable, Equatable, Sendable {
    var id: String { version }
    var version: String
    var count: Int
    var images: [String]
}

struct RigVersionGroupItem: Identifiable, Equatable, Sendable {
    var id: String { ecosystem }
    var ecosystem: String
    var displayName: String
    var dominantVersion: String
    var versions: [RigVersionUsageItem]
    var fragmented: Bool

    var totalUses: Int { versions.reduce(0) { $0 + $1.count } }
}

/// Live quantified savings observed since the engine booted.
struct RigAccelerationSavings: Equatable, Sendable {
    var depproxyBytesSaved: Int64
    var depproxyHits: Int
    var imageSyncsSkipped: Int
    var imageSyncsTotal: Int
    var localDigestPullHits: Int
    var serviceTmpfsCreated: Int
    var serviceTmpfsActive: Int
    var sealedViewsTotal: Int

    var hasAnySignal: Bool {
        depproxyBytesSaved > 0 || depproxyHits > 0 || imageSyncsSkipped > 0
            || localDigestPullHits > 0 || serviceTmpfsCreated > 0 || sealedViewsTotal > 0
    }
}

/// Full acceleration recommendations snapshot consumed by `AccelerateView`,
/// `RigView`, and `CacheView`.
struct RigRecommendationsSnapshot: Equatable, Sendable {
    var hasData: Bool
    var fromLiveEngineRoute: Bool
    var score: Int
    var accelerators: [RigAcceleratorItem]
    var recommendations: [RigRecommendationItem]
    var versionGroups: [RigVersionGroupItem]
    var savings: RigAccelerationSavings

    var highCount: Int { recommendations.count(where: { $0.impact == .high }) }
    var mediumCount: Int { recommendations.count(where: { $0.impact == .medium }) }
    var fragmentedCount: Int { versionGroups.count(where: \.fragmented) }
    var activeAcceleratorCount: Int { accelerators.count(where: { $0.state == .active }) }

    var scoreColor: Color {
        if score >= 85 { return Tokens.Palette.success }
        if score >= 60 { return Tokens.Palette.warning }
        return Tokens.Palette.danger
    }

    var scoreLabel: String {
        if !hasData { return "Waiting for engine telemetry" }
        if recommendations.isEmpty { return "Fully tuned for reuse" }
        if highCount > 0 { return "\(highCount) high-impact win\(highCount == 1 ? "" : "s") available" }
        return "\(recommendations.count) optimization\(recommendations.count == 1 ? "" : "s") available"
    }

    func count(in category: RigRecommendationCategory) -> Int {
        guard category != .all else { return recommendations.count }
        return recommendations.count(where: { $0.category == category })
    }

    func items(in category: RigRecommendationCategory) -> [RigRecommendationItem] {
        guard category != .all else { return recommendations }
        return recommendations.filter { $0.category == category }
    }

    func plainTextSummary() -> String {
        var lines = [
            "Micropod Acceleration Score: \(score)/100 (\(activeAcceleratorCount)/\(accelerators.count) active, \(recommendations.count) recommendations)"
        ]
        if !versionGroups.isEmpty {
            lines.append("")
            lines.append("Version Alignment:")
            for grp in versionGroups {
                let status =
                    grp.fragmented ? "Consolidate -> \(grp.dominantVersion)" : "Aligned (\(grp.dominantVersion))"
                let vers = grp.versions.prefix(4).map { "\($0.version) (\($0.count))" }.joined(separator: ", ")
                lines.append("  \(grp.displayName): \(status) [\(vers)]")
            }
        }
        if !recommendations.isEmpty {
            lines.append("")
            lines.append("Recommendations:")
            for rec in recommendations {
                lines.append("  [\(rec.impact.shortTitle.uppercased())/\(rec.category.shortTitle)] \(rec.title)")
                lines.append("    \(rec.summary)")
                lines.append("    Now: \(rec.current) -> Recommended: \(rec.recommended)")
                if let cmd = rec.command, !cmd.isEmpty {
                    lines.append("    Command: \(cmd)")
                }
            }
        }
        return lines.joined(separator: "\n")
    }
}

/// Pure, deterministic builder for `RigRecommendationsSnapshot`.
///
/// Consumes `GET /micropod/recommendations` when available and transparently
/// falls back to deriving the same signals from `metrics`, `caches`,
/// `containers`, and `diskUsage` on engines that predate the route.
enum RigRecommendations {
    static func derive(
        live: HVFRecommendationsReport?,
        metrics: RigEngineMetrics?,
        caches: RigCacheReport?,
        containers: [RigContainer]?,
        diskUsage: RigDiskUsage?
    ) -> RigRecommendationsSnapshot {
        let savings = buildSavings(metrics: metrics)
        if let live {
            let accelerators = live.activeAccelerators.map {
                RigAcceleratorItem(
                    id: $0.id, title: $0.title, state: RigAcceleratorState.parse($0.status), detail: $0.detail)
            }
            let recs = live.recommendations.map {
                RigRecommendationItem(
                    id: $0.id,
                    category: RigRecommendationCategory.parse($0.category),
                    impact: RigRecommendationImpact.parse($0.impact),
                    title: $0.title,
                    summary: $0.summary,
                    current: $0.current,
                    recommended: $0.recommended,
                    evidence: $0.evidence ?? [],
                    command: $0.command?.isEmpty == true ? nil : $0.command,
                    affected: $0.affected ?? [])
            }
            let groups = live.versionGroups.map { grp in
                RigVersionGroupItem(
                    ecosystem: grp.ecosystem,
                    displayName: ecosystemDisplayName(grp.ecosystem),
                    dominantVersion: grp.dominantVersion,
                    versions: grp.versions.map {
                        RigVersionUsageItem(version: $0.version, count: $0.count, images: $0.images ?? [])
                    },
                    fragmented: grp.fragmented)
            }
            return RigRecommendationsSnapshot(
                hasData: true,
                fromLiveEngineRoute: true,
                score: max(0, min(100, live.score)),
                accelerators: accelerators,
                recommendations: recs,
                versionGroups: groups,
                savings: savings)
        }

        let hasAny = metrics != nil || caches != nil || containers != nil || diskUsage != nil
        guard hasAny else {
            return RigRecommendationsSnapshot(
                hasData: false,
                fromLiveEngineRoute: false,
                score: 100,
                accelerators: [],
                recommendations: [],
                versionGroups: [],
                savings: savings)
        }

        return deriveFallback(
            metrics: metrics, caches: caches, containers: containers, diskUsage: diskUsage, savings: savings)
    }

    private static func buildSavings(metrics: RigEngineMetrics?) -> RigAccelerationSavings {
        let goHits = metrics?.depproxyGoHits ?? 0
        let npmHits = metrics?.depproxyNpmHits ?? 0
        let sealedViews = (metrics?.cacheSealedViewsTotal ?? [:]).values.reduce(0, +)
        return RigAccelerationSavings(
            depproxyBytesSaved: metrics?.depproxyBytesSaved ?? 0,
            depproxyHits: goHits + npmHits,
            imageSyncsSkipped: metrics?.imageSyncsSkipped ?? 0,
            imageSyncsTotal: metrics?.imageSyncs ?? 0,
            localDigestPullHits: metrics?.imagePullsLocalDigestHits ?? 0,
            serviceTmpfsCreated: metrics?.serviceTmpfsVolumes?.created ?? 0,
            serviceTmpfsActive: metrics?.serviceTmpfsVolumes?.active ?? 0,
            sealedViewsTotal: sealedViews)
    }

    /// Fallback derivation when connected to an engine without `/micropod/recommendations`.
    private static func deriveFallback(
        metrics: RigEngineMetrics?,
        caches: RigCacheReport?,
        containers: [RigContainer]?,
        diskUsage: RigDiskUsage?,
        savings: RigAccelerationSavings
    ) -> RigRecommendationsSnapshot {
        let policy = caches?.policy
        let skips = caches?.metrics?.skip ?? [:]
        let attaches = caches?.metrics?.attach ?? [:]
        let unpinnedGo = metrics?.cacheSealedUnpinnedGoVersions ?? [:]
        let matchedGo = metrics?.cacheSealedUnpinnedMatchedGoVersions ?? [:]
        let pinnedGoVers = Set(
            (caches?.sealed?.keys ?? []).compactMap { key -> String? in
                guard key.pinned == true, let v = key.goVersion, !v.isEmpty else { return nil }
                return v
            })

        // Version alignment groups from running containers, cached images, and Go toolchain telemetry.
        var ecoCounts: [String: [String: (count: Int, images: Set<String>)]] = [:]
        func normalizeVersion(_ eco: String, _ ver: String) -> String {
            guard eco == "go" else { return ver }
            let trimmed = ver.trimmingCharacters(in: .whitespacesAndNewlines)
            if trimmed.hasPrefix("go") { return trimmed }
            if let first = trimmed.first, first.isNumber, !trimmed.contains("-") {
                return "go\(trimmed)"
            }
            return trimmed
        }
        func record(_ eco: String, _ ver: String, _ img: String, weight: Int) {
            let norm = normalizeVersion(eco, ver)
            guard !eco.isEmpty, !norm.isEmpty else { return }
            var byVer = ecoCounts[eco] ?? [:]
            var entry = byVer[norm] ?? (0, [])
            entry.count += weight
            if !img.isEmpty { entry.images.insert(img) }
            byVer[norm] = entry
            ecoCounts[eco] = byVer
        }

        var hasServiceWorkload = (skips["service-image"] ?? 0) > 0 || (metrics?.serviceTmpfsVolumes?.created ?? 0) > 0
        for c in containers ?? [] {
            if let (eco, ver) = canonicalEcosystemVersion(c.image) {
                record(eco, ver, c.image, weight: 1)
                if eco == "postgres" || eco == "redis" || eco == "valkey" { hasServiceWorkload = true }
            }
        }
        var seenTags = Set<String>()
        for im in diskUsage?.images ?? [] {
            for tag in im.repoTags ?? [] where seenTags.insert(tag).inserted {
                if let (eco, ver) = canonicalEcosystemVersion(tag) {
                    let norm = normalizeVersion(eco, ver)
                    if ecoCounts[eco]?[norm] == nil {
                        record(eco, norm, tag, weight: 1)
                    } else {
                        ecoCounts[eco]?[norm]?.images.insert(tag)
                    }
                    if eco == "postgres" || eco == "redis" || eco == "valkey" { hasServiceWorkload = true }
                }
            }
        }
        for (ver, n) in unpinnedGo { record("go", ver, "toolchain:\(ver)", weight: max(1, n)) }
        for (ver, n) in matchedGo { record("go", ver, "toolchain:\(ver)", weight: max(1, n)) }
        let normPinnedGoVers = Set(pinnedGoVers.map { normalizeVersion("go", $0) })
        for ver in normPinnedGoVers where ecoCounts["go"]?[ver] == nil {
            record("go", ver, "pinned:\(ver)", weight: 1)
        }

        var versionGroups: [RigVersionGroupItem] = []
        for (eco, byVer) in ecoCounts {
            let rows = byVer.map { ver, acc in
                RigVersionUsageItem(version: ver, count: acc.count, images: acc.images.sorted())
            }.sorted { lhs, rhs in
                if lhs.count != rhs.count { return lhs.count > rhs.count }
                return lhs.version > rhs.version
            }
            guard var dominant = rows.first else { continue }
            if eco == "go", !normPinnedGoVers.isEmpty {
                let pinnedRows = rows.filter { normPinnedGoVers.contains($0.version) }
                if let bestPinned = pinnedRows.first {
                    dominant = bestPinned
                }
            }
            versionGroups.append(
                RigVersionGroupItem(
                    ecosystem: eco,
                    displayName: ecosystemDisplayName(eco),
                    dominantVersion: dominant.version,
                    versions: rows,
                    fragmented: rows.count >= 2))
        }
        versionGroups.sort { lhs, rhs in
            if lhs.fragmented != rhs.fragmented { return lhs.fragmented && !rhs.fragmented }
            return lhs.ecosystem < rhs.ecosystem
        }

        // Active accelerators summary.
        let sealedMode = caches?.sealed?.mode ?? policy?.sealedGo?.mode ?? "off"
        let sealedState: RigAcceleratorState =
            sealedMode == "off" ? .off : (unpinnedGo.isEmpty ? .active : .partial)
        let sealedDetail: String =
            sealedMode == "off"
            ? "Disabled (each job builds Go packages independently)"
            : "\(sealedMode) mode · \(pinnedGoVers.isEmpty ? "\(policy?.sealedGo?.toolchains?.count ?? 0) pinned" : pinnedGoVers.sorted().joined(separator: ", "))"
        let tmpfs = metrics?.serviceTmpfsVolumes
        let tmpfsOn = tmpfs?.enabled == true || (policy?.ephemeralServiceTmpfsBytes ?? 0) > 0
        let tmpfsDetail: String
        if let tmpfs, tmpfs.enabled == true {
            let pool = ByteFormat.string(Int64(tmpfs.poolBytes ?? tmpfs.configuredBytes ?? 0))
            tmpfsDetail = "\(pool) RAM pool · \(tmpfs.active ?? 0) active / \(tmpfs.created ?? 0) created"
        } else if let cfg = policy?.ephemeralServiceTmpfsBytes, cfg > 0 {
            tmpfsDetail = "\(ByteFormat.string(Int64(cfg))) RAM pool configured"
        } else {
            tmpfsDetail = "Disabled (ephemeral DB/broker volumes write to ext4)"
        }
        let sharedL0 = policy?.sharedL0 ?? true
        let goTrimpath = policy?.goTrimpath ?? true
        let accelerators: [RigAcceleratorItem] = [
            RigAcceleratorItem(
                id: "sealed-go", title: "Sealed Go Build Store", state: sealedState, detail: sealedDetail),
            RigAcceleratorItem(
                id: "shared-l0", title: "Shared L0 Package Tier", state: sharedL0 ? .active : .off,
                detail: sharedL0
                    ? "gomod, npm, and pnpm shared read-only across scopes" : "Disabled (per-scope downloads)"),
            RigAcceleratorItem(
                id: "service-tmpfs", title: "Ephemeral Service Tmpfs",
                state: !tmpfsOn ? .off : ((tmpfs?.fallbacks ?? 0) > 0 ? .partial : .active),
                detail: tmpfsDetail),
            RigAcceleratorItem(
                id: "depproxy", title: "Built-in Dependency Proxy", state: .active,
                detail:
                    "\(savings.depproxyHits) cache hit(s) · \(ByteFormat.string(savings.depproxyBytesSaved)) served locally"
            ),
            RigAcceleratorItem(
                id: "image-sync-skip", title: "Pull Durability & Digest Fast-Path", state: .active,
                detail:
                    "\(savings.imageSyncsSkipped) syncfs skipped · \(savings.localDigestPullHits) local digest hit(s)"),
            RigAcceleratorItem(
                id: "go-trimpath", title: "Automatic Go -trimpath", state: goTrimpath ? .active : .off,
                detail: goTrimpath
                    ? "Portable Go build cache keys across checkout paths"
                    : "Disabled (workspace paths fragment GOCACHE)"),
        ]

        // Recommendations.
        var recs: [RigRecommendationItem] = []

        if !unpinnedGo.isEmpty {
            let sorted = unpinnedGo.sorted { lhs, rhs in
                lhs.value != rhs.value ? lhs.value > rhs.value : lhs.key > rhs.key
            }
            let top = sorted[0]
            let verNum = top.key.hasPrefix("go") ? String(top.key.dropFirst(2)) : top.key
            let totalBuilds = sorted.reduce(0) { $0 + $1.value }
            recs.append(
                RigRecommendationItem(
                    id: "unpinned-go-toolchain",
                    category: .toolchains,
                    impact: .high,
                    title: "Pin \(top.key) or align builds to reuse the sealed Go store",
                    summary:
                        "\(totalBuilds) build(s) compiled with \(sorted.map(\.key).joined(separator: ", ")) without a matching pinned sealed toolchain, missing shared stdlib and third-party module reuse.",
                    current:
                        "\(sorted.map { "\($0.key) (\($0.value))" }.joined(separator: ", ")) unpinned",
                    recommended:
                        pinnedGoVers.isEmpty
                        ? "Pin golang:\(verNum) digest in sealedGo.toolchains"
                        : "Pin golang:\(verNum) or align builds onto \(pinnedGoVers.sorted().joined(separator: ", "))",
                    evidence: sorted.prefix(4).map { "\($0.key): \($0.value) unpinned build(s)" },
                    command:
                        "micropod cache policy --sealed-go-add docker.io/library/golang@<sha256-of-golang:\(verNum)>",
                    affected: sorted.map(\.key)))
        }

        for grp in versionGroups where grp.fragmented {
            let vers = grp.versions.map(\.version)
            let impact: RigRecommendationImpact
            if grp.ecosystem == "go" && !unpinnedGo.isEmpty {
                impact = .high
            } else if grp.ecosystem == "go" || grp.versions.count >= 3 || grp.totalUses >= 4 {
                impact = .medium
            } else {
                impact = .low
            }
            recs.append(
                RigRecommendationItem(
                    id: "align-versions-\(grp.ecosystem)",
                    category: .toolchains,
                    impact: impact,
                    title: "Standardize \(grp.displayName) builds on \(grp.dominantVersion) for higher cache reuse",
                    summary:
                        "\(grp.versions.count) distinct \(grp.displayName) versions are active on this rig (\(vers.prefix(4).joined(separator: ", "))). Consolidating onto one version eliminates duplicate layers and fragmented dependency caches.",
                    current:
                        "\(grp.versions.count) \(grp.displayName) versions (\(vers.prefix(4).joined(separator: ", ")))",
                    recommended: "Align projects onto \(grp.ecosystem):\(grp.dominantVersion)",
                    evidence: grp.versions.prefix(4).map { "\($0.version) (\($0.count))" },
                    command: nil,
                    affected: vers))
        }

        if !tmpfsOn && hasServiceWorkload {
            recs.append(
                RigRecommendationItem(
                    id: "enable-service-tmpfs",
                    category: .storage,
                    impact: .high,
                    title: "Enable in-memory tmpfs for ephemeral database & broker volumes",
                    summary:
                        "Database/broker service containers are writing to ext4. Enabling an ephemeral tmpfs pool accelerates commits 2x-4x and eliminates OS-disk fsync flush pressure.",
                    current: "service tmpfs disabled",
                    recommended: "Enable 8 GiB ephemeral service tmpfs pool",
                    evidence: ["ephemeral DB/service workloads detected"],
                    command: "micropod cache policy --ephemeral-service-tmpfs 8g",
                    affected: []))
        } else if let tmpfs, tmpfs.enabled == true, let fb = tmpfs.fallbacks, fb > 0 {
            recs.append(
                RigRecommendationItem(
                    id: "expand-service-tmpfs",
                    category: .storage,
                    impact: .medium,
                    title: "Expand ephemeral service tmpfs pool to prevent ext4 fallbacks",
                    summary:
                        "\(fb) ephemeral service volume(s) fell back to ext4 because the tmpfs pool ran low on free headroom.",
                    current: "\(fb) fallback(s)",
                    recommended: "Increase --ephemeral-service-tmpfs headroom",
                    evidence: ["\(fb) ext4 fallback(s)"],
                    command: "micropod cache policy --ephemeral-service-tmpfs 12g",
                    affected: []))
        }

        if let reuse = metrics?.volumeReuse, let stale = reuse.staleNamed72h, stale > 0 {
            let bytes = reuse.staleCachedBytes72h ?? 0
            let cachesKept = reuse.reusableCacheCount ?? 0
            recs.append(
                RigRecommendationItem(
                    id: "prune-stale-volumes",
                    category: .storage,
                    impact: bytes >= (2 << 30) ? .high : .medium,
                    title: "Prune \(stale) abandoned named volume(s) untouched for 72h+",
                    summary:
                        "Unreferenced non-cache volumes hold \(ByteFormat.string(bytes)) on disk.ext4. Reuse-aware pruning removes them asynchronously while preserving all \(cachesKept) reusable cache volumes.",
                    current: "\(stale) stale volumes (\(ByteFormat.string(bytes)))",
                    recommended: "Prune stale volumes (keeps \(cachesKept) reusable caches)",
                    evidence: ["\(stale) stale >72h", "\(ByteFormat.string(bytes)) reclaimable"],
                    command:
                        "curl --unix-socket ~/.micropod/hvf/run/docker.sock -X POST 'http://localhost/micropod/volumes/prune?unused_for=72h&keep_caches=1&dry_run=1'",
                    affected: []))
        }

        let bypasses = (skips["user-mount"] ?? 0) + (skips["user-env"] ?? 0)
        if bypasses >= 5 {
            recs.append(
                RigRecommendationItem(
                    id: "remove-cache-bypasses",
                    category: .caches,
                    impact: .medium,
                    title: "Remove manual cache mounts to unlock shared L0 & sealed caching",
                    summary:
                        "\(bypasses) container cache attachment(s) were bypassed by custom mounts or env overrides, missing cross-job sharing.",
                    current: "\(skips["user-mount"] ?? 0) user-mount + \(skips["user-env"] ?? 0) user-env",
                    recommended: "Let Micropod auto-attach managed caches",
                    evidence: ["user-mount: \(skips["user-mount"] ?? 0)", "user-env: \(skips["user-env"] ?? 0)"],
                    command: nil,
                    affected: []))
        }

        if let emu = skips["emulated-platform"], emu > 0 {
            recs.append(
                RigRecommendationItem(
                    id: "avoid-emulated-amd64",
                    category: .runtime,
                    impact: .medium,
                    title: "Replace emulated linux/amd64 runs with native arm64 or cross-compile",
                    summary:
                        "\(emu) container(s) ran under linux/amd64 emulation, skipping native dependency caches.",
                    current: "\(emu) emulated linux/amd64 container(s)",
                    recommended: "Use native linux/arm64 images or cross-compile from $BUILDPLATFORM",
                    evidence: ["emulated-platform skips: \(emu)"],
                    command: nil,
                    affected: []))
        }

        let hasGo =
            (attaches["gobuild"] ?? 0) > 0 || ecoCounts["go"] != nil || !unpinnedGo.isEmpty || !matchedGo.isEmpty
        if policy?.sharedL0 == false {
            recs.append(
                RigRecommendationItem(
                    id: "enable-shared-l0",
                    category: .caches,
                    impact: .high,
                    title: "Enable shared L0 tier for gomod, npm, and pnpm",
                    summary: "Sharing read-only L0 downloads across scopes prevents duplicate package pulls.",
                    current: "sharedL0: off",
                    recommended: "sharedL0: on",
                    evidence: [],
                    command: "micropod cache policy --share-l0 on",
                    affected: []))
        }
        if policy?.goTrimpath == false && hasGo {
            recs.append(
                RigRecommendationItem(
                    id: "enable-go-trimpath",
                    category: .caches,
                    impact: .medium,
                    title: "Enable automatic Go -trimpath for portable build caches",
                    summary: "Without -trimpath, checkout directory paths invalidate Go build cache entries.",
                    current: "goTrimpath: off",
                    recommended: "goTrimpath: on",
                    evidence: [],
                    command: "micropod cache policy --go-trimpath on",
                    affected: []))
        }

        recs.sort { lhs, rhs in
            if lhs.impact != rhs.impact { return lhs.impact < rhs.impact }
            return lhs.id < rhs.id
        }

        var score = 100
        for rec in recs {
            switch rec.impact {
            case .high: score -= 18
            case .medium: score -= 9
            case .low: score -= 4
            }
        }
        return RigRecommendationsSnapshot(
            hasData: true,
            fromLiveEngineRoute: false,
            score: max(0, score),
            accelerators: accelerators,
            recommendations: recs,
            versionGroups: versionGroups,
            savings: savings)
    }

    static func ecosystemDisplayName(_ eco: String) -> String {
        switch eco {
        case "go": "Go"
        case "node": "Node.js"
        case "python": "Python"
        case "rust": "Rust"
        case "postgres": "PostgreSQL"
        case "redis": "Redis"
        case "valkey": "Valkey"
        case "alpine": "Alpine"
        case "debian": "Debian"
        case "ubuntu": "Ubuntu"
        case "golangci-lint": "golangci-lint"
        default: eco.prefix(1).uppercased() + eco.dropFirst()
        }
    }

    /// Mirrors the guest engine's `canonicalEcosystemVersion` so fallback mode
    /// detects the exact same runtime/service fragmentation across containers & images.
    static func canonicalEcosystemVersion(_ raw: String) -> (ecosystem: String, version: String)? {
        var ref = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !ref.isEmpty, !ref.contains("micropod.invalid") else { return nil }
        if let at = ref.firstIndex(of: "@") { ref = String(ref[..<at]) }
        let lastSlash = ref.lastIndex(of: "/")
        guard let colon = ref.lastIndex(of: ":"), lastSlash.map({ colon > $0 }) ?? true else { return nil }
        let repo = ref[..<colon].lowercased()
        let tag = ref[ref.index(after: colon)...].trimmingCharacters(in: .whitespaces)
        guard !tag.isEmpty, tag != "latest", tag != "<none>", !tag.hasPrefix("sha256") else { return nil }
        let base = lastSlash.map { String(repo[repo.index(after: $0)...]) } ?? repo
        switch base {
        case "golang", "go":
            let v = tag.hasPrefix("go") ? tag : "go" + tag
            return ("go", v)
        case "node", "nodejs": return ("node", tag)
        case "python": return ("python", tag)
        case "rust": return ("rust", tag)
        case "postgres", "postgresql": return ("postgres", tag)
        case "redis": return ("redis", tag)
        case "valkey": return ("valkey", tag)
        case "alpine": return ("alpine", tag)
        case "debian": return ("debian", tag)
        case "ubuntu": return ("ubuntu", tag)
        case "golangci-lint": return ("golangci-lint", tag)
        default: return nil
        }
    }
}
