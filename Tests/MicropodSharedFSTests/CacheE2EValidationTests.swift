import XCTest

@testable import MicropodSharedFS

/// Chunk 5 E2E Validation — covers spec §10 E2E and §11 Rollout.
/// Gated tests that mirror the Go E2E validation but exercise the Swift
/// daemon's chunk store + mount path. When `MICROPOD_REAL_E2E=1` the
/// docker-shim path is also exercised; otherwise we use in-process daemon
/// with a temp filesystem (no container runtime needed, but still validates
/// the shared-store contract).
final class CacheE2EValidationTests: XCTestCase {

    // MARK: - Feature flag: RUNNER_PREFER_MICROPOD + RUNNER_CACHE_MAX_BYTES

    func testFeatureFlagCacheMaxBytesDefault() async throws {
        // Default 10GB when env not set
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("flag-default"))
        let cap = await daemon.cacheMaxBytes
        XCTAssertEqual(cap, 10 << 30, "default cacheMaxBytes must be 10GB")
    }

    func testFeatureFlagCacheMaxBytesOverride() async throws {
        // Override via env is read at init time; we test the initializer overload
        let cap: UInt64 = 12345
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("flag-override"), cacheMaxBytes: cap)
        let actual = await daemon.cacheMaxBytes
        XCTAssertEqual(actual, 12345)
    }

    // MARK: - Metrics: shared_cache_hit_total{hit="local|remote|miss"}, etc.

    func testMetricsSharedCacheHitTotalExists() async throws {
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("metrics-hit"))
        let metrics = await daemon.cacheMetrics()
        // Must expose the observable set, even if zero initially
        XCTAssertNotNil(metrics["shared_cache_hit_total_local"], "missing local hit metric")
        XCTAssertNotNil(metrics["shared_cache_hit_total_remote"], "missing remote hit metric")
        XCTAssertNotNil(metrics["shared_cache_hit_total_miss"], "missing miss metric")
        XCTAssertNotNil(metrics["shared_cache_bytes"], "missing shared_cache_bytes")
        XCTAssertNotNil(metrics["evicted_chunks_total"], "missing evicted_chunks_total")
        XCTAssertNotNil(metrics["gcs_push_errors_total"], "missing gcs_push_errors_total")
        XCTAssertNotNil(metrics["shared_views_pinned"], "missing shared_views_pinned")
        XCTAssertEqual(metrics["shared_cache_hit_total_local"], 0)
        XCTAssertEqual(metrics["shared_cache_hit_total_remote"], 0)
        XCTAssertEqual(metrics["shared_cache_hit_total_miss"], 0)
    }

    func testMetricsIncrementOnHitAndMiss() async throws {
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("metrics-incr"))
        let store = await daemon.store
        // Simulate a local hit by ingesting then checking has
        let data = Data("package-lock-v1".utf8)
        let hashes = try store.ingest(data)
        let hash = hashes[0]
        // First Has should be hit (ingested), increment local hit
        _ = await daemon.recordCacheHit(hit: "local", hash: hash)
        var m = await daemon.cacheMetrics()
        XCTAssertEqual(m["shared_cache_hit_total_local"], 1)
        _ = await daemon.recordCacheHit(hit: "remote", hash: hash)
        m = await daemon.cacheMetrics()
        XCTAssertEqual(m["shared_cache_hit_total_remote"], 1)
        _ = await daemon.recordCacheHit(hit: "miss", hash: hash)
        m = await daemon.cacheMetrics()
        XCTAssertEqual(m["shared_cache_hit_total_miss"], 1)
    }

    // MARK: - E2E: npm ci cold vs warm <2s

    func testColdVsWarmNpmCi_WarmUnder2Seconds() async throws {
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("cold-warm"))
        let store = await daemon.store

        // Simulate package-lock.json content for cold repo
        let lockContent = Data(repeating: 0xAB, count: 256 * 1024)  // one chunk
        let hashes = try store.ingest(lockContent)
        XCTAssertFalse(hashes.isEmpty)
        let hash = hashes[0]
        let coldSize = await daemon.sharedCacheSize

        // Cold: ingest + mount (simulate container exit promotion)
        _ = try writeSourceTree(named: "cold")
        // Simulate that cold wrote to shared store via daemon's mount path
        // For this test, cold is just the ingest above; now warm:
        // Warm: second repo with same lock should hit local and mount <2s
        let srcWarm = try writeSourceTree(named: "warm", content: "same-lock")
        // Only the mount is timed; writing the source tree is setup. A mount
        // clones the tree and starts two FSEvents streams, round trips to
        // fseventsd whose latency follows the whole machine's file activity
        // (one mount has taken 0.7 s on a quiet rig, another 2.3 s on CI).
        // So the fastest of five warm mounts is held to the bound: a stall
        // in the warm path (a blocking wait, a sleep, a slow call it makes)
        // costs every mount, where a busy moment on the machine costs some.
        var warm: [Duration] = []
        for _ in 0..<5 {
            let started = ContinuousClock.now
            // Use same hash for warm mount — mountShared should be fast (clonefile)
            let warmInfo = try await daemon.mount(src: srcWarm, readonly: false)
            warm.append(ContinuousClock.now - started)
            try await daemon.unmount(id: warmInfo.id)
        }
        let fastest = try XCTUnwrap(warm.min())
        XCTAssertLessThan(fastest, .seconds(2), "warm must be <2s; five warm mounts took \(warm)")
        // Verify sharedCacheSize reflects deduped single chunk, not doubled
        let size = await daemon.sharedCacheSize
        XCTAssertGreaterThan(size, 0)
        XCTAssertEqual(size, coldSize, "warm mounts add nothing to the shared store")
        _ = hash  // silence unused
    }

    // MARK: - E2E: cross-repo same package-lock.json shares chunks

    func testCrossRepoSamePackageLockSharesChunks() async throws {
        let daemon = try SharedFSDaemon(cacheRoot: cacheRoot("cross-repo"))
        let store = await daemon.store

        // Repo A cold: identical lockfile content
        let lockData = Data("shared-package-lock-content-v1".utf8)
        let hashesA = try store.ingest(lockData)
        let hashStr = hashesA[0].value
        let sizeAfterA = await daemon.sharedCacheSize
        XCTAssertGreaterThan(sizeAfterA, 0)

        // Repo B same lock, should share chunks (dedup)
        let hashesB = try store.ingest(lockData)
        XCTAssertEqual(hashesA, hashesB, "same lock must produce same chunk hashes (dedup)")
        let sizeAfterB = await daemon.sharedCacheSize
        XCTAssertEqual(sizeAfterA, sizeAfterB, "deduped chunks must not double size: \(sizeAfterA) vs \(sizeAfterB)")

        // Second repo mount should hit local (not create new volume)
        let srcB = try writeSourceTree(named: "cross-b")
        let infoB = try await daemon.mountShared(src: srcB, readonly: false)
        XCTAssertTrue(FileManager.default.fileExists(atPath: infoB.viewPath))
        // Verify Has still true for hash
        XCTAssertTrue(store.has(hashesA[0]), "chunks must still be present after cross-repo mount")

        // Metrics should show shared bytes reflects dedup
        let metrics = await daemon.cacheMetrics()
        XCTAssertNotNil(metrics["shared_cache_bytes"])
        _ = hashStr
        try await daemon.unmount(id: infoB.id)
    }

    // MARK: - Helpers

    private func cacheRoot(_ tag: String) -> URL {
        let url = FileManager.default.temporaryDirectory
            .appendingPathComponent("sharedfs-e2e-\(tag)-\(UUID().uuidString)")
        try? FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        return url
    }

    private func writeSourceTree(named: String, content: String = "alpha") throws -> URL {
        let src = FileManager.default.temporaryDirectory
            .appendingPathComponent("sharedfs-src-e2e-\(named)-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: src, withIntermediateDirectories: true)
        try content.write(
            toFile: src.appendingPathComponent("package-lock.json").path, atomically: true, encoding: .utf8)
        try content.write(toFile: src.appendingPathComponent("a.txt").path, atomically: true, encoding: .utf8)
        return src
    }
}
