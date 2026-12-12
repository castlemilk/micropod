import XCTest

@testable import MicropodSharedFS

/// Build-context manifests: per-file chunk-store digests that make
/// cross-context sharing measurable without touching any content.
final class BuildCacheTests: XCTestCase {
    private func entry(_ root: URL, hash: String, files: [(String, String, UInt64)]) throws {
        let dir = root.appendingPathComponent(hash, isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let manifest = BuildManifest(
            treeHash: hash,
            files: files.map { BuildFileEntry(path: $0.0, sha256: $0.1, size: $0.2) },
            tarBytes: 1000)
        let data = try JSONEncoder().encode(manifest)
        try data.write(to: dir.appendingPathComponent("manifest.json"), options: .atomic)
    }

    func testSharedBytesCountsMultiEntryDigestsOnce() {
        let a = BuildManifest(
            treeHash: String(repeating: "a", count: 64),
            files: [
                BuildFileEntry(path: "Dockerfile", sha256: "d1", size: 100),
                BuildFileEntry(path: "app.go", sha256: "a1", size: 500),
            ], tarBytes: 1000)
        let b = BuildManifest(
            treeHash: String(repeating: "b", count: 64),
            files: [
                BuildFileEntry(path: "Dockerfile", sha256: "d1", size: 100),
                BuildFileEntry(path: "other.go", sha256: "b1", size: 700),
            ], tarBytes: 1200)
        // d1 shared (counted once at 100); a1/b1 unique.
        XCTAssertEqual(BuildCacheStore.sharedBytes(manifests: [a, b]), 100)
        XCTAssertEqual(BuildCacheStore.sharedBytes(manifests: [a]), 0)
        XCTAssertEqual(a.contentBytes, 600)
    }

    func testScanReadsManifestsAndSkipsGarbage() throws {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("bcache-test-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        try entry(root, hash: String(repeating: "a", count: 64), files: [("f.txt", "h1", 42)])
        // Non-digest directory + corrupt manifest must be skipped, not crash.
        try FileManager.default.createDirectory(
            at: root.appendingPathComponent("notahash", isDirectory: true),
            withIntermediateDirectories: true)
        let bad = root.appendingPathComponent(String(repeating: "b", count: 64), isDirectory: true)
        try FileManager.default.createDirectory(at: bad, withIntermediateDirectories: true)
        try Data("not json".utf8).write(to: bad.appendingPathComponent("manifest.json"))

        let (manifests, stats) = BuildCacheStore.scan(root: root)
        XCTAssertEqual(manifests.count, 1)
        XCTAssertEqual(manifests.first?.files.first?.path, "f.txt")
        XCTAssertEqual(stats.entries, 1)
        XCTAssertEqual(stats.contentBytes, 42)
        XCTAssertEqual(stats.sharedBytes, 0)
    }

    func testScanEmptyRootIsZero() throws {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("bcache-empty-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        let (_, stats) = BuildCacheStore.scan(root: root)
        XCTAssertEqual(stats.entries, 0)
        XCTAssertEqual(stats.contentBytes, 0)
        XCTAssertEqual(stats.sharedBytes, 0)
        XCTAssertTrue(stats.contentAccountingComplete)
        XCTAssertEqual(stats.unknownContentEntries, 0)
    }

    func testLegacyContextDoesNotEstablishZeroContentBytes() throws {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("bcache-legacy-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }
        let legacy = root.appendingPathComponent(String(repeating: "l", count: 64), isDirectory: true)
        try FileManager.default.createDirectory(at: legacy, withIntermediateDirectories: true)
        try Data(#"{"bytes":24000000}"#.utf8).write(to: legacy.appendingPathComponent("meta.json"))

        let (manifests, stats) = BuildCacheStore.scan(root: root)
        XCTAssertEqual(stats.entries, 1)
        XCTAssertEqual(stats.contentBytes, 0)  // Known subtotal, not measured total.
        XCTAssertEqual(stats.unknownContentEntries, 1)
        XCTAssertFalse(stats.contentAccountingComplete)
        XCTAssertFalse(try XCTUnwrap(manifests.first).contentBytesKnown)
        XCTAssertEqual(manifests.first?.legacyBytes, 24_000_000)
    }

    func testMixedLegacyAndManifestContentRemainsPartial() throws {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("bcache-mixed-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }
        try entry(root, hash: String(repeating: "a", count: 64), files: [("f", "digest", 42)])
        let legacy = root.appendingPathComponent(String(repeating: "b", count: 64), isDirectory: true)
        try FileManager.default.createDirectory(at: legacy, withIntermediateDirectories: true)
        try Data(#"{"bytes":1000000}"#.utf8).write(to: legacy.appendingPathComponent("meta.json"))

        let (_, stats) = BuildCacheStore.scan(root: root)
        XCTAssertEqual(stats.entries, 2)
        XCTAssertEqual(stats.contentBytes, 42)
        XCTAssertEqual(stats.sharedBytes, 0)
        XCTAssertEqual(stats.unknownContentEntries, 1)
        XCTAssertFalse(stats.contentAccountingComplete)
    }

    func testEmptyModernManifestIsMeasuredZeroEvenAtLegacySentinelDate() throws {
        let modern = BuildManifest(
            treeHash: String(repeating: "a", count: 64), files: [], tarBytes: 0,
            storedAt: .distantPast)
        let decoded = try JSONDecoder().decode(BuildManifest.self, from: JSONEncoder().encode(modern))
        XCTAssertTrue(decoded.contentBytesKnown)
        XCTAssertEqual(decoded.contentBytes, 0)
        XCTAssertNil(decoded.legacyBytes)
    }

    func testLargeLegacyByteMetadataDoesNotTrapOrBecomeKnownContent() throws {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("bcache-large-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }
        let legacy = root.appendingPathComponent(String(repeating: "a", count: 64), isDirectory: true)
        try FileManager.default.createDirectory(at: legacy, withIntermediateDirectories: true)
        try Data(#"{"bytes":18446744073709551615}"#.utf8).write(to: legacy.appendingPathComponent("meta.json"))
        let manifest = try XCTUnwrap(BuildCacheStore.readManifest(entry: legacy))
        XCTAssertEqual(manifest.legacyBytes, UInt64.max)
        XCTAssertFalse(manifest.contentBytesKnown)
    }

    func testSeparatedByteScopesAndStaleEntryReporting() throws {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("bcache-scopes-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: root) }
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)

        // Entry A has two paths with the SAME digest (logical 200, per-entry content 100).
        try entry(
            root, hash: String(repeating: "a", count: 64),
            files: [("p1", "d-shared", 100), ("p2", "d-shared", 100)])
        // Entry B shares d-shared (100) and adds unique d-only (300) -> logical 400, content 400.
        try entry(
            root, hash: String(repeating: "b", count: 64),
            files: [("p1", "d-shared", 100), ("u", "d-only", 300)])
        // Corrupt/stale entry directory without valid manifest.
        let stale = root.appendingPathComponent(String(repeating: "c", count: 64), isDirectory: true)
        try FileManager.default.createDirectory(at: stale, withIntermediateDirectories: true)
        // Hidden staging dir must be ignored completely.
        let staging = root.appendingPathComponent(".staging-\(String(repeating: "d", count: 64))", isDirectory: true)
        try FileManager.default.createDirectory(at: staging, withIntermediateDirectories: true)

        let (_, stats) = BuildCacheStore.scan(root: root)
        XCTAssertEqual(stats.entries, 2)
        XCTAssertEqual(stats.logicalBytes, 600, "path-logical sum across entries (200 + 400)")
        XCTAssertEqual(stats.contentBytes, 500, "per-entry distinct content sum (100 + 400)")
        XCTAssertEqual(stats.distinctContentBytes, 400, "global unique content union (100 + 300)")
        XCTAssertEqual(stats.sharedBytes, 100, "matching-digest bytes in >= 2 entries")
        XCTAssertEqual(stats.representationStoredBytes, 2000, "tarBytes sum")
        XCTAssertNil(stats.allocatedBytes, "unmeasured allocation stays explicit nil")
        XCTAssertEqual(stats.staleEntries, 1)
        XCTAssertFalse(stats.contentAccountingComplete)
    }
}
