import Foundation
import MicropodRuntime
import XCTest

@testable import MicropodApp

final class RigRecommendationsTests: XCTestCase {
    func testDecodesNewMetricsFieldsIncludingVolumeReuseAndTmpfs() throws {
        let json = """
            {
              "image_syncs": 40,
              "image_syncs_skipped": 22,
              "image_pulls_local_digest_hits": 9,
              "depproxy_go_hits": 140,
              "depproxy_go_misses": 12,
              "depproxy_npm_hits": 80,
              "depproxy_npm_misses": 5,
              "depproxy_bytes_saved": 524288000,
              "cache_sealed_views_total": {"sealed": 18, "sealed+scope": 4},
              "cache_sealed_unpinned_go_versions": {"go1.27.5": 7},
              "cache_sealed_unpinned_matched_go_versions": {"go1.27.4": 2},
              "service_tmpfs_volumes": {
                "enabled": true,
                "configured_bytes": 8589934592,
                "pool_bytes": 8589934592,
                "used_bytes": 134217728,
                "active": 3,
                "created": 26,
                "removed": 23,
                "fallbacks": 0
              },
              "volume_reuse": {
                "unreferenced_named": 12,
                "stale_named_72h": 5,
                "stale_cached_bytes_72h": 3221225472,
                "reusable_cache_count": 7,
                "reusable_cache_cached_bytes": 1073741824
              }
            }
            """
        let metrics = try RigEngineMetrics.decode(Data(json.utf8))
        XCTAssertEqual(metrics.imageSyncs, 40)
        XCTAssertEqual(metrics.imageSyncsSkipped, 22)
        XCTAssertEqual(metrics.imagePullsLocalDigestHits, 9)
        XCTAssertEqual(metrics.depproxyBytesSaved, 524_288_000)
        XCTAssertEqual(metrics.cacheSealedUnpinnedGoVersions?["go1.27.5"], 7)
        XCTAssertEqual(metrics.serviceTmpfsVolumes?.enabled, true)
        XCTAssertEqual(metrics.serviceTmpfsVolumes?.created, 26)
        XCTAssertEqual(metrics.volumeReuse?.staleNamed72h, 5)
        XCTAssertEqual(metrics.volumeReuse?.staleCachedBytes72h, 3_221_225_472)
        XCTAssertEqual(metrics.volumeReuse?.reusableCacheCount, 7)
    }

    func testDerivePrefersLiveReportAndEnrichesWithSavings() throws {
        let liveJSON = """
            {
              "generated_at": "2026-12-17T04:00:00Z",
              "score": 82,
              "active_accelerators": [
                {"id": "sealed-go", "title": "Sealed Go Build Store", "status": "active", "detail": "modules mode"},
                {"id": "service-tmpfs", "title": "Ephemeral Service Tmpfs", "status": "active", "detail": "8 GiB RAM pool"}
              ],
              "recommendations": [
                {
                  "id": "align-versions-node",
                  "category": "toolchains",
                  "impact": "medium",
                  "title": "Standardize Node.js builds on 22-alpine for higher cache reuse",
                  "summary": "2 Node.js versions active.",
                  "current": "2 versions (22-alpine, 20-alpine)",
                  "recommended": "Align projects onto node:22-alpine",
                  "evidence": ["22-alpine (4)", "20-alpine (1)"],
                  "affected": ["22-alpine", "20-alpine"]
                }
              ],
              "version_groups": [
                {
                  "ecosystem": "node",
                  "dominant_version": "22-alpine",
                  "versions": [
                    {"version": "22-alpine", "count": 4, "images": ["node:22-alpine"]},
                    {"version": "20-alpine", "count": 1, "images": ["node:20-alpine"]}
                  ],
                  "fragmented": true
                }
              ]
            }
            """
        let live = try JSONDecoder().decode(HVFRecommendationsReport.self, from: Data(liveJSON.utf8))
        var metrics = RigEngineMetrics()
        metrics.depproxyGoHits = 100
        metrics.depproxyNpmHits = 50
        metrics.depproxyBytesSaved = 200_000_000
        metrics.imageSyncsSkipped = 17
        metrics.imagePullsLocalDigestHits = 6
        metrics.cacheSealedViewsTotal = ["sealed": 12]

        let snap = RigRecommendations.derive(
            live: live, metrics: metrics, caches: nil, containers: nil, diskUsage: nil)
        XCTAssertTrue(snap.hasData)
        XCTAssertTrue(snap.fromLiveEngineRoute)
        XCTAssertEqual(snap.score, 82)
        XCTAssertEqual(snap.activeAcceleratorCount, 2)
        XCTAssertEqual(snap.fragmentedCount, 1)
        XCTAssertEqual(snap.count(in: .all), 1)
        XCTAssertEqual(snap.count(in: .toolchains), 1)
        XCTAssertEqual(snap.count(in: .storage), 0)
        XCTAssertEqual(snap.savings.depproxyHits, 150)
        XCTAssertEqual(snap.savings.localDigestPullHits, 6)
        XCTAssertEqual(snap.savings.sealedViewsTotal, 12)
        XCTAssertTrue(snap.plainTextSummary().contains("Node.js: Consolidate -> 22-alpine"))
    }

    func testFallbackDerivesRecommendationsWhenLiveRouteAbsent() {
        var metrics = RigEngineMetrics()
        metrics.cacheSealedUnpinnedGoVersions = ["go1.27.5": 4]
        metrics.volumeReuse = RigEngineMetrics.VolumeReuse(
            unreferencedNamed: 6, staleNamed72h: 3, staleCachedBytes72h: 3 << 30,
            reusableCacheCount: 4, reusableCacheCachedBytes: 1 << 30)

        let caches = RigCacheReport(
            policy: RigCacheReport.Policy(
                mode: "auto", sharedL0: false, goTrimpath: false,
                sealedGo: RigCacheReport.Policy.SealedGo(
                    mode: "modules", toolchains: ["docker.io/library/golang@sha256:aa"])),
            sealed: RigCacheReport.Sealed(
                mode: "modules",
                keys: [RigCacheReport.Sealed.Key(key: "abc", pinned: true, goVersion: "go1.27.4")]),
            metrics: RigCacheReport.Counters(
                attach: ["gobuild": 10],
                skip: ["user-mount": 6, "emulated-platform": 2]))

        let containers = [
            RigContainer(id: "1", name: "pg-1", image: "postgres:16-alpine"),
            RigContainer(id: "2", name: "pg-2", image: "postgres:16-alpine"),
            RigContainer(id: "3", name: "pg-3", image: "postgres:17-alpine"),
        ]

        let snap = RigRecommendations.derive(
            live: nil, metrics: metrics, caches: caches, containers: containers, diskUsage: nil)
        XCTAssertTrue(snap.hasData)
        XCTAssertFalse(snap.fromLiveEngineRoute)
        XCTAssertLessThan(snap.score, 60)

        let ids = Set(snap.recommendations.map(\.id))
        for expected in [
            "unpinned-go-toolchain",
            "align-versions-go",
            "align-versions-postgres",
            "enable-service-tmpfs",
            "prune-stale-volumes",
            "remove-cache-bypasses",
            "avoid-emulated-amd64",
            "enable-shared-l0",
            "enable-go-trimpath",
        ] {
            XCTAssertTrue(ids.contains(expected), "missing \(expected) in \(ids)")
        }

        let pg = snap.versionGroups.first { $0.ecosystem == "postgres" }
        XCTAssertEqual(pg?.dominantVersion, "16-alpine")
        XCTAssertEqual(pg?.fragmented, true)

        let goGrp = snap.versionGroups.first { $0.ecosystem == "go" }
        XCTAssertEqual(goGrp?.dominantVersion, "go1.27.4")
        XCTAssertEqual(goGrp?.fragmented, true)
    }

    func testFallbackCoalescesBareGoImageTagAndPrefersPinnedToolchain() {
        var metrics = RigEngineMetrics()
        metrics.cacheSealedUnpinnedGoVersions = ["go1.26.4": 7]
        metrics.cacheSealedUnpinnedMatchedGoVersions = ["go1.27.5": 2, "go1.27.4": 1]

        let caches = RigCacheReport(
            policy: RigCacheReport.Policy(
                mode: "auto", sharedL0: true, goTrimpath: true,
                sealedGo: RigCacheReport.Policy.SealedGo(
                    mode: "modules", toolchains: ["docker.io/library/golang@sha256:aa"])),
            sealed: RigCacheReport.Sealed(
                mode: "modules",
                keys: [
                    RigCacheReport.Sealed.Key(key: "k1", pinned: true, goVersion: "go1.27.5"),
                    RigCacheReport.Sealed.Key(key: "k2", pinned: true, goVersion: "go1.27.4"),
                ]),
            metrics: nil)

        let disk = RigDiskUsage(
            images: [RigDiskUsage.Image(id: "img1", repoTags: ["docker.io/library/golang:1.27.4"])])
        let snap = RigRecommendations.derive(
            live: nil, metrics: metrics, caches: caches, containers: [], diskUsage: disk)
        let goGrp = snap.versionGroups.first { $0.ecosystem == "go" }
        XCTAssertNotNil(goGrp)
        XCTAssertEqual(goGrp?.versions.count, 3)
        XCTAssertFalse(goGrp?.versions.contains(where: { $0.version == "1.27.4" }) ?? true)
        XCTAssertEqual(goGrp?.dominantVersion, "go1.27.5")
    }
}
