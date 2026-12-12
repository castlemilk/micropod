import XCTest

@testable import MicropodSharedFS

final class ChunkStoreTests: XCTestCase {
    func testIngestAndMaterialiseRoundTrip() throws {
        let store = try ChunkStore(root: tempDir("chunkstore"))
        let data = Data((0..<10_000).map { UInt8($0 & 0xff) })
        let hashes = try store.ingest(data)
        XCTAssertFalse(hashes.isEmpty)
        XCTAssertTrue(hashes.allSatisfy { store.exists($0) })
        let target = tempDir("chunkstore").appendingPathComponent("roundtrip.bin")
        XCTAssertTrue(try store.materialise(hashes, into: target))
        XCTAssertEqual(try Data(contentsOf: target), data)
    }

    func testDedupAcrossIngestions() throws {
        let store = try ChunkStore(root: tempDir("dedup"))
        let block = Data(repeating: 0xab, count: 1024)
        let h1 = try store.ingest(block)
        let h2 = try store.ingest(block)
        XCTAssertEqual(h1, h2)
        XCTAssertFalse(h1.isEmpty)
        for hash in h1 { XCTAssertTrue(store.exists(hash)) }
    }

    func testEmptyIngestProducesNoChunks() throws {
        let store = try ChunkStore(root: tempDir("empty"))
        XCTAssertEqual(try store.ingest(Data()), [])
    }

    func testMultiBlockIngestProducesMultipleChunks() throws {
        _ = try ChunkStore(root: tempDir("multi"))
        // Use a smaller blockSize to force multi-block for the test.
        let smallStore = try ChunkStore(root: tempDir("multi2"), blockSize: 100)
        let data = Data(repeating: 0x42, count: 350)
        let hashes = try smallStore.ingest(data)
        XCTAssertEqual(hashes.count, 4)  // 100+100+100+50
    }

    func testMaterialiseEmptyHashesRemovesFile() throws {
        let store = try ChunkStore(root: tempDir("empty-mat"))
        let target = tempDir("empty-mat").appendingPathComponent("empty.bin")
        try Data().write(to: target)
        XCTAssertTrue(try store.materialise([], into: target))
        XCTAssertFalse(FileManager.default.fileExists(atPath: target.path))
    }

    func testHashStability() throws {
        let h1 = try ChunkHash.compute(Data("hello".utf8))
        let h2 = try ChunkHash.compute(Data("hello".utf8))
        XCTAssertEqual(h1, h2)
        XCTAssertEqual(h1.value.count, 64)
        let h3 = try ChunkHash.compute(Data("world".utf8))
        XCTAssertNotEqual(h1, h3)
    }

    func testIngestFilePropagatesFailureOnEveryChunkBoundary() throws {
        struct InjectedWriteFailure: Error {}
        let dir = tempDir("ingest-fail-boundaries")
        defer { try? FileManager.default.removeItem(at: dir) }
        let src = dir.appendingPathComponent("source.bin")
        // 4 distinct 100-byte chunks so every chunk hits the write path.
        var payload = Data()
        for chunk in 0..<4 {
            payload.append(Data(repeating: UInt8(0x10 + chunk), count: 100))
        }
        try payload.write(to: src)

        for failAt in 0..<4 {
            let store = try ChunkStore(root: dir.appendingPathComponent("store-\(failAt)"), blockSize: 100)
            var seen = 0
            XCTAssertThrowsError(
                try store.ingestFile(
                    src,
                    maxRetries: 1,
                    writeChunk: { data, url in
                        defer { seen += 1 }
                        if seen == failAt { throw InjectedWriteFailure() }
                        try data.write(to: url, options: .atomic)
                    }),
                "chunk failure at index \(failAt) must throw rather than return a partial manifest")
        }
    }

    func testCorruptPlainChunkFailsChecksumVerificationOnRead() throws {
        let dir = tempDir("corrupt-plain")
        defer { try? FileManager.default.removeItem(at: dir) }
        let store = try ChunkStore(root: dir.appendingPathComponent("store"), blockSize: 1024, transcodeEnabled: false)
        let hashes = try store.ingest(Data("verified plain payload".utf8))
        let chunkFile = store.chunkPath(hashes[0])
        try Data("tampered plain payload".utf8).write(to: chunkFile)

        let target = dir.appendingPathComponent("out.bin")
        XCTAssertThrowsError(try store.materialise(hashes, into: target))
    }

    func testExistingTargetSurvivesFailedMaterialisation() throws {
        let dir = tempDir("atomic-mat")
        defer { try? FileManager.default.removeItem(at: dir) }
        let store = try ChunkStore(root: dir.appendingPathComponent("store"), blockSize: 100, transcodeEnabled: false)
        var payload = Data()
        payload.append(Data(repeating: 0xAA, count: 100))
        payload.append(Data(repeating: 0xBB, count: 100))
        let hashes = try store.ingest(payload)
        // Corrupt the second chunk after the first chunk would already be written.
        try Data(repeating: 0xCC, count: 100).write(to: store.chunkPath(hashes[1]))

        let target = dir.appendingPathComponent("target.bin")
        try Data("keep-me-intact".utf8).write(to: target)

        XCTAssertThrowsError(try store.materialise(hashes, into: target))
        XCTAssertEqual(try Data(contentsOf: target), Data("keep-me-intact".utf8))
        let leftover = try FileManager.default.contentsOfDirectory(atPath: dir.path)
            .filter { $0.contains(".mat-") }
        XCTAssertTrue(leftover.isEmpty, "failed materialisation must not leak temp files: \(leftover)")
    }

    func testExplicitRegularEmptyFileIsDistinctFromTombstone() throws {
        let dir = tempDir("empty-vs-tombstone")
        defer { try? FileManager.default.removeItem(at: dir) }
        let store = try ChunkStore(root: dir.appendingPathComponent("store"))
        let target = dir.appendingPathComponent("entry.bin")
        try Data("non-empty".utf8).write(to: target)

        let emptyDigest = try ChunkHash.compute(Data())
        try store.materialise(.regularFile(hashes: [], expectedDigest: emptyDigest), into: target)
        XCTAssertTrue(FileManager.default.fileExists(atPath: target.path), "empty regular file must exist")
        XCTAssertEqual(try Data(contentsOf: target), Data())

        try store.materialise(.tombstone, into: target)
        XCTAssertFalse(FileManager.default.fileExists(atPath: target.path), "tombstone must remove target")
    }

    func testIngestFileDetectsConcurrentSourceMutation() throws {
        let dir = tempDir("concurrent-mutate")
        defer { try? FileManager.default.removeItem(at: dir) }
        let store = try ChunkStore(root: dir.appendingPathComponent("store"), blockSize: 100)
        let src = dir.appendingPathComponent("changing.bin")
        let v1 = Data(repeating: 0x11, count: 250)
        let v2 = Data(repeating: 0x22, count: 250)
        try v1.write(to: src)

        // Mutate once during the first attempt: retry succeeds and returns a consistent snapshot of v2.
        var mutatedOnce = false
        let (hashes, digest) = try store.ingestFile(
            src,
            maxRetries: 3,
            afterChunkRead: { index in
                if !mutatedOnce, index == 0 {
                    mutatedOnce = true
                    try v2.write(to: src, options: .atomic)
                }
            })
        XCTAssertEqual(digest, try ChunkHash.compute(v2))
        let out = dir.appendingPathComponent("rebuilt.bin")
        try store.materialise(.regularFile(hashes: hashes, expectedDigest: digest), into: out)
        XCTAssertEqual(try Data(contentsOf: out), v2)

        // Mutate on every attempt past retry bound: must throw rather than return mismatched digest/chunks.
        var step: UInt8 = 0x30
        XCTAssertThrowsError(
            try store.ingestFile(
                src,
                maxRetries: 2,
                afterChunkRead: { index in
                    if index == 0 {
                        step &+= 1
                        try Data(repeating: step, count: 250).write(to: src, options: .atomic)
                    }
                }))
    }

    // MARK: - helpers

    private func tempDir(_ tag: String) -> URL {
        let url = FileManager.default.temporaryDirectory
            .appendingPathComponent("sharedfs-test-\(tag)-\(UUID().uuidString)")
        try? FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        return url
    }
}
