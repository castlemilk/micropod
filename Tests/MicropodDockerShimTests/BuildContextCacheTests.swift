import Foundation
import MicropodCore
import MicropodSharedFS
import XCTest

@testable import MicropodDockerShim

/// Minimal ustar builder: stock metadata, caller-controlled names, mtimes
/// and order so tree-hash determinism is testable.
enum TarBuilder {
    static func file(
        name: String, content: Data, mtime: UInt32 = 1_700_000_000, mode: Int = 0o644
    ) -> Data {
        header(
            name: name, size: content.count, mtime: mtime, typeflag: 0x30, linkname: "", mode: mode)
            + padded(content)
    }

    static func dir(name: String, mtime: UInt32 = 1_700_000_000, mode: Int = 0o755) -> Data {
        header(name: name, size: 0, mtime: mtime, typeflag: 0x35, linkname: "", mode: mode)
    }

    static func symlink(name: String, target: String, mode: Int = 0o777) -> Data {
        header(name: name, size: 0, mtime: 1_700_000_000, typeflag: 0x32, linkname: target, mode: mode)
    }

    static func hardlink(name: String, target: String, mode: Int = 0o644) -> Data {
        header(name: name, size: 0, mtime: 1_700_000_000, typeflag: 0x31, linkname: target, mode: mode)
    }

    static func special(name: String, typeflag: UInt8) -> Data {
        header(name: name, size: 0, mtime: 1_700_000_000, typeflag: typeflag, linkname: "", mode: 0o644)
    }

    static func gnuLongFile(longName: String, shortName: String, content: Data) -> Data {
        let nameData = Data((longName + "\0").utf8)
        return header(name: "././@LongLink", size: nameData.count, mtime: 0, typeflag: 0x4C, linkname: "")
            + padded(nameData)
            + file(name: shortName, content: content)
    }

    static func paxRecord(_ key: String, _ value: String) -> String {
        let body = " \(key)=\(value)\n"
        var total = body.utf8.count + 1
        while "\(total)\(body)".utf8.count != total {
            total = "\(total)\(body)".utf8.count
        }
        return "\(total)\(body)"
    }

    static func paxHeader(entries: String) -> Data {
        let content = Data(entries.utf8)
        return header(name: "pax-header", size: content.count, mtime: 0, typeflag: 0x78, linkname: "")
            + padded(content)
    }

    static func paxGlobalHeader(entries: String) -> Data {
        let content = Data(entries.utf8)
        return header(name: "pax-global", size: content.count, mtime: 0, typeflag: 0x67, linkname: "")
            + padded(content)
    }

    static func gzip(_ data: Data) throws -> Data {
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: "/usr/bin/gzip")
        proc.arguments = ["-c"]
        let inPipe = Pipe()
        let outPipe = Pipe()
        proc.standardInput = inPipe
        proc.standardOutput = outPipe
        try proc.run()
        try inPipe.fileHandleForWriting.write(contentsOf: data)
        try inPipe.fileHandleForWriting.close()
        let compressed = outPipe.fileHandleForReading.readDataToEndOfFile()
        proc.waitUntilExit()
        return compressed
    }

    static func archive(_ parts: Data...) -> Data {
        archive(parts)
    }

    static func archive(_ parts: [Data]) -> Data {
        var out = Data()
        for part in parts { out.append(part) }
        out.append(Data(repeating: 0, count: 1024))
        return out
    }

    private static func header(
        name: String, size: Int, mtime: UInt32, typeflag: UInt8, linkname: String, mode: Int = 0o644
    ) -> Data {
        var h = Data(repeating: 0, count: 512)
        func put(_ string: String, at offset: Int, length: Int) {
            let bytes = Array(string.utf8.prefix(length))
            h.replaceSubrange(offset..<(offset + bytes.count), with: bytes)
        }
        put(name, at: 0, length: 100)
        put(String(format: "%07o", mode), at: 100, length: 8)
        put("0000000", at: 108, length: 8)
        put("0000000", at: 116, length: 8)
        put(String(format: "%011o", size), at: 124, length: 12)
        put(String(format: "%011o", mtime), at: 136, length: 12)
        h[156] = typeflag
        put(linkname, at: 157, length: 100)
        put("ustar", at: 257, length: 6)
        put("00", at: 263, length: 2)
        // Checksum over the header with the chksum field blanked.
        var sum = 0
        for i in 0..<512 { sum += (i >= 148 && i < 156) ? 32 : Int(h[i]) }
        put(String(format: "%06o", sum), at: 148, length: 8)
        return h
    }

    private static func padded(_ data: Data) -> Data {
        var out = data
        let remainder = data.count % 512
        if remainder != 0 { out.append(Data(repeating: 0, count: 512 - remainder)) }
        return out
    }
}

final class BuildContextCacheTests: XCTestCase {
    // MARK: - Tree-hash determinism

    func testTreeHashDeterministic() throws {
        let tar = TarBuilder.archive(
            TarBuilder.file(name: "a.txt", content: Data("hello".utf8)),
            TarBuilder.dir(name: "sub"),
            TarBuilder.file(name: "sub/b.txt", content: Data("world".utf8)))
        XCTAssertEqual(
            try BuildContextHasher.treeHash(tarData: tar),
            try BuildContextHasher.treeHash(tarData: tar))
    }

    func testTreeHashIgnoresOrderAndMtime() throws {
        let a = TarBuilder.archive(
            TarBuilder.file(name: "a.txt", content: Data("hello".utf8), mtime: 100),
            TarBuilder.file(name: "b.txt", content: Data("world".utf8), mtime: 100))
        let b = TarBuilder.archive(
            TarBuilder.file(name: "b.txt", content: Data("world".utf8), mtime: 999_999),
            TarBuilder.file(name: "a.txt", content: Data("hello".utf8), mtime: 999_999))
        XCTAssertEqual(
            try BuildContextHasher.treeHash(tarData: a),
            try BuildContextHasher.treeHash(tarData: b))
    }

    func testTreeHashChangesOnAnyByte() throws {
        let a = TarBuilder.archive(TarBuilder.file(name: "a.txt", content: Data("hello".utf8)))
        let b = TarBuilder.archive(TarBuilder.file(name: "a.txt", content: Data("hallo".utf8)))
        let c = TarBuilder.archive(TarBuilder.file(name: "b.txt", content: Data("hello".utf8)))
        let ha = try BuildContextHasher.treeHash(tarData: a)
        XCTAssertNotEqual(ha, try BuildContextHasher.treeHash(tarData: b))
        XCTAssertNotEqual(ha, try BuildContextHasher.treeHash(tarData: c))
        XCTAssertEqual(ha.count, 64, "sha256 hex digest")
    }

    func testTreeHashSymlinkAndDir() throws {
        let a = TarBuilder.archive(TarBuilder.symlink(name: "link", target: "a.txt"))
        let b = TarBuilder.archive(TarBuilder.symlink(name: "link", target: "b.txt"))
        XCTAssertNotEqual(
            try BuildContextHasher.treeHash(tarData: a),
            try BuildContextHasher.treeHash(tarData: b))
    }

    func testTreeHashSkipsPaxHeaders() throws {
        let file = TarBuilder.file(name: "a.txt", content: Data("hello".utf8))
        let plain = TarBuilder.archive(file)
        let withPax = TarBuilder.archive(
            TarBuilder.paxHeader(entries: TarBuilder.paxRecord("mtime", "123")), file)
        XCTAssertEqual(
            try BuildContextHasher.treeHash(tarData: plain),
            try BuildContextHasher.treeHash(tarData: withPax))
    }

    func testTreeHashSensitiveToExecutableModeBits() throws {
        let nonExec = TarBuilder.archive(
            TarBuilder.file(name: "run.sh", content: Data("#!/bin/sh\necho hi\n".utf8), mode: 0o644))
        let exec = TarBuilder.archive(
            TarBuilder.file(name: "run.sh", content: Data("#!/bin/sh\necho hi\n".utf8), mode: 0o755))
        XCTAssertNotEqual(
            try BuildContextHasher.treeHash(tarData: nonExec),
            try BuildContextHasher.treeHash(tarData: exec),
            "executable mode change must invalidate v2 tree hash")
    }

    func testTreeHashHonorsPaxPathLinkpathAndGlobalHeaders() throws {
        let content = Data("payload".utf8)
        let paxPath = TarBuilder.archive(
            TarBuilder.paxHeader(entries: TarBuilder.paxRecord("path", "dir/effective.txt")),
            TarBuilder.file(name: "ignored-ustar-name.txt", content: content))
        let directPath = TarBuilder.archive(
            TarBuilder.file(name: "dir/effective.txt", content: content))
        XCTAssertEqual(
            try BuildContextHasher.treeHash(tarData: paxPath),
            try BuildContextHasher.treeHash(tarData: directPath))

        let paxLinkA = TarBuilder.archive(
            TarBuilder.paxHeader(entries: TarBuilder.paxRecord("linkpath", "target-a")),
            TarBuilder.symlink(name: "ln", target: "short"))
        let paxLinkB = TarBuilder.archive(
            TarBuilder.paxHeader(entries: TarBuilder.paxRecord("linkpath", "target-b")),
            TarBuilder.symlink(name: "ln", target: "short"))
        XCTAssertNotEqual(
            try BuildContextHasher.treeHash(tarData: paxLinkA),
            try BuildContextHasher.treeHash(tarData: paxLinkB))

        // Global PAX header applies to subsequent members until cleared.
        let globalPax = TarBuilder.archive(
            TarBuilder.paxGlobalHeader(entries: TarBuilder.paxRecord("path", "global-name.txt")),
            TarBuilder.file(name: "placeholder", content: content))
        let directGlobal = TarBuilder.archive(
            TarBuilder.file(name: "global-name.txt", content: content))
        XCTAssertEqual(
            try BuildContextHasher.treeHash(tarData: globalPax),
            try BuildContextHasher.treeHash(tarData: directGlobal))
    }

    func testTreeHashLastWriterWinsForDuplicatePaths() throws {
        let dup = TarBuilder.archive(
            TarBuilder.file(name: "a.txt", content: Data("old-value".utf8), mode: 0o644),
            TarBuilder.file(name: "./a.txt", content: Data("new-value".utf8), mode: 0o755))
        let single = TarBuilder.archive(
            TarBuilder.file(name: "a.txt", content: Data("new-value".utf8), mode: 0o755))
        let dupManifest = try BuildContextHasher.treeManifest(tarData: dup)
        let singleManifest = try BuildContextHasher.treeManifest(tarData: single)
        XCTAssertEqual(dupManifest.treeHash, singleManifest.treeHash)
        XCTAssertEqual(dupManifest.files, singleManifest.files)
        XCTAssertEqual(dupManifest.files.count, 1)
    }

    func testTreeHashNormalizesPathsAndRejectsTraversalSymlinkEscapeAndUnsupportedTypes() throws {
        // Dot-slash and root dir entries normalize cleanly.
        let withDot = TarBuilder.archive(
            TarBuilder.dir(name: "./"),
            TarBuilder.file(name: "./sub/a.txt", content: Data("ok".utf8)))
        let plain = TarBuilder.archive(
            TarBuilder.file(name: "sub/a.txt", content: Data("ok".utf8)))
        XCTAssertEqual(
            try BuildContextHasher.treeHash(tarData: withDot),
            try BuildContextHasher.treeHash(tarData: plain))

        // Absolute member path rejected.
        let absTar = TarBuilder.archive(
            TarBuilder.file(name: "/etc/passwd", content: Data("x".utf8)))
        XCTAssertThrowsError(try BuildContextHasher.treeHash(tarData: absTar)) { error in
            XCTAssertEqual(error as? BuildContextHashError, .pathEscapesContext("/etc/passwd"))
        }

        // Parent traversal rejected.
        let dotdotTar = TarBuilder.archive(
            TarBuilder.file(name: "sub/../../escape.txt", content: Data("x".utf8)))
        XCTAssertThrowsError(try BuildContextHasher.treeHash(tarData: dotdotTar)) { error in
            XCTAssertEqual(error as? BuildContextHashError, .pathEscapesContext("sub/../../escape.txt"))
        }

        // Escaping symlink target rejected.
        let escapingSymlink = TarBuilder.archive(
            TarBuilder.symlink(name: "sub/out", target: "../../etc/passwd"))
        XCTAssertThrowsError(try BuildContextHasher.treeHash(tarData: escapingSymlink))

        // Member traversing an earlier in-archive symlink rejected.
        let symlinkTraverse = TarBuilder.archive(
            TarBuilder.symlink(name: "sub", target: "real"),
            TarBuilder.file(name: "sub/payload.txt", content: Data("hi".utf8)))
        XCTAssertThrowsError(try BuildContextHasher.treeHash(tarData: symlinkTraverse))

        // Hardlink escaping root rejected.
        let badHardlink = TarBuilder.archive(
            TarBuilder.hardlink(name: "hl", target: "../outside"))
        XCTAssertThrowsError(try BuildContextHasher.treeHash(tarData: badHardlink))

        // Device / FIFO special entries rejected.
        let fifoTar = TarBuilder.archive(TarBuilder.special(name: "pipe", typeflag: 0x36))
        XCTAssertThrowsError(try BuildContextHasher.treeHash(tarData: fifoTar)) { error in
            XCTAssertEqual(error as? BuildContextHashError, .unsupportedEntryType("6"))
        }

        // Expanded size cap enforced.
        let bigTar = TarBuilder.archive(
            TarBuilder.file(name: "big.bin", content: Data(repeating: 0x41, count: 2048)))
        XCTAssertThrowsError(
            try BuildContextHasher.treeHash(tarData: bigTar, maxExpandedBytes: 1024)
        ) { error in
            XCTAssertEqual(error as? BuildContextHashError, .expandedSizeExceeded(2048))
        }
    }

    func testInflateGzipBoundedRoundtripsAndRejectsDecompressionBomb() throws {
        let tar = TarBuilder.archive(
            TarBuilder.file(name: "Dockerfile", content: Data("FROM alpine\n".utf8)))
        let gz = try TarBuilder.gzip(tar)
        let inflated = try BuildContextHasher.inflateGzipBounded(gz, maxOutputBytes: 1 << 20)
        XCTAssertEqual(inflated, tar)

        // 256 KiB of zeros compresses to a few hundred bytes; enforce 4 KiB output cap.
        let bomb = try TarBuilder.gzip(Data(repeating: 0, count: 256 * 1024))
        XCTAssertLessThan(bomb.count, 2048)
        XCTAssertThrowsError(
            try BuildContextHasher.inflateGzipBounded(bomb, maxOutputBytes: 4096)
        ) { error in
            guard case .expandedSizeExceeded = error as? BuildContextHashError else {
                return XCTFail("expected expandedSizeExceeded, got \(error)")
            }
        }
    }

    func testResolveDockerfilePathConfinesToContextDir() throws {
        let root = try tempDir()
        defer { try? FileManager.default.removeItem(at: root) }
        let context = root.appendingPathComponent("context", isDirectory: true)
        let dockerSub = context.appendingPathComponent("docker", isDirectory: true)
        try FileManager.default.createDirectory(at: dockerSub, withIntermediateDirectories: true)
        let nestedDF = dockerSub.appendingPathComponent("Dockerfile.prod")
        try Data("FROM scratch\n".utf8).write(to: nestedDF)
        let outside = root.appendingPathComponent("host-secret")
        try Data("secret".utf8).write(to: outside)
        try FileManager.default.createSymbolicLink(
            at: context.appendingPathComponent("escape.df"), withDestinationURL: outside)
        try FileManager.default.createSymbolicLink(
            at: context.appendingPathComponent("internal.df"), withDestinationURL: nestedDF)

        let resolved = try Router.resolveDockerfilePath("./docker/Dockerfile.prod", in: context)
        XCTAssertEqual(resolved, nestedDF.standardizedFileURL.resolvingSymlinksInPath().path)

        let internalLink = try Router.resolveDockerfilePath("internal.df", in: context)
        XCTAssertEqual(internalLink, nestedDF.standardizedFileURL.resolvingSymlinksInPath().path)

        XCTAssertNil(try Router.resolveDockerfilePath(nil, in: context))
        XCTAssertThrowsError(try Router.resolveDockerfilePath("/etc/passwd", in: context))
        XCTAssertThrowsError(try Router.resolveDockerfilePath("../host-secret", in: context))
        XCTAssertThrowsError(try Router.resolveDockerfilePath("docker/../../host-secret", in: context))
        XCTAssertThrowsError(try Router.resolveDockerfilePath("escape.df", in: context))
    }

    func testTreeHashGnuLongName() throws {
        let long = String(repeating: "d/", count: 30) + "file.txt"
        let a = TarBuilder.archive(
            TarBuilder.gnuLongFile(longName: long, shortName: "truncated", content: Data("x".utf8)))
        let b = TarBuilder.archive(
            TarBuilder.gnuLongFile(
                longName: long + ".other", shortName: "truncated", content: Data("x".utf8)))
        // Parses (no throw) and keys on the long name, not the truncated one.
        XCTAssertNotEqual(
            try BuildContextHasher.treeHash(tarData: a),
            try BuildContextHasher.treeHash(tarData: b))
    }

    func testTreeHashRejectsGarbage() {
        XCTAssertThrowsError(try BuildContextHasher.treeHash(tarData: Data()))
        XCTAssertThrowsError(
            try BuildContextHasher.treeHash(tarData: Data(repeating: 0xFF, count: 512)))
        // Truncated: header claims 100 content bytes but the padded block
        // is cut short (file() has no end marker; drop into the content).
        var truncated = TarBuilder.file(name: "a.txt", content: Data(repeating: 1, count: 100))
        truncated.removeLast(400)
        XCTAssertThrowsError(try BuildContextHasher.treeHash(tarData: truncated))
    }

    // MARK: - Cache semantics

    private func tempDir() throws -> URL {
        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("bctx-test-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        return dir
    }

    private func contextFixture(_ dir: URL, files: [String: String]) throws -> URL {
        let context = dir.appendingPathComponent("context", isDirectory: true)
        try FileManager.default.createDirectory(at: context, withIntermediateDirectories: true)
        for (name, content) in files {
            try Data(content.utf8).write(to: context.appendingPathComponent(name))
        }
        return context
    }

    private func tarOf(files: [String: String]) -> Data {
        var parts: [Data] = []
        for name in files.keys.sorted() {
            parts.append(TarBuilder.file(name: name, content: Data(files[name]!.utf8)))
        }
        return TarBuilder.archive(parts)
    }

    func testStoreCheckoutRoundtrip() async throws {
        let dir = try tempDir()
        defer { try? FileManager.default.removeItem(at: dir) }
        let cache = BuildContextCache(root: dir.appendingPathComponent("cache"))
        let context = try contextFixture(dir, files: ["a.txt": "hello", "b.txt": "world"])
        let tar = tarOf(files: ["a.txt": "hello", "b.txt": "world"])
        let hashed = try BuildContextHasher.treeManifest(tarData: tar)
        let hash = hashed.treeHash
        XCTAssertEqual(
            hashed.files.map(\.path).sorted(), ["a.txt", "b.txt"],
            "manifest vends the file list the store persists")

        let miss = await cache.checkout(treeHash: hash, dest: dir.appendingPathComponent("miss"))
        XCTAssertFalse(miss)
        await cache.store(treeHash: hash, contextDir: context, tarBytes: 100, files: hashed.files)
        let stats = await cache.stats()
        XCTAssertEqual(stats.entries, 1)

        // The retained entry carries a chunk-addressed manifest.
        let manifestData = try Data(
            contentsOf: dir.appendingPathComponent("cache/\(hash)/manifest.json"))
        let manifest = try JSONDecoder().decode(BuildManifest.self, from: manifestData)
        XCTAssertEqual(manifest.treeHash, hash)
        XCTAssertEqual(Set(manifest.files.map(\.path)), ["a.txt", "b.txt"])
        XCTAssertTrue(manifest.files.allSatisfy { $0.sha256.count == 64 })

        let dest = dir.appendingPathComponent("hit")
        let __hit2 = await cache.checkout(treeHash: hash, dest: dest)
        XCTAssertTrue(__hit2)
        XCTAssertEqual(try Data(contentsOf: dest.appendingPathComponent("a.txt")), Data("hello".utf8))
        XCTAssertEqual(try Data(contentsOf: dest.appendingPathComponent("b.txt")), Data("world".utf8))
        await cache.release(hash)
    }

    func testLRUEvictsOldestFirst() async throws {
        let dir = try tempDir()
        defer { try? FileManager.default.removeItem(at: dir) }
        // 100-byte files under a 150-byte cap: two entries never coexist.
        let big = String(repeating: "x", count: 100)
        let cache = BuildContextCache(
            root: dir.appendingPathComponent("cache"), maxBytes: 150)
        let ctxA = try contextFixture(dir.appendingPathComponent("a"), files: ["f": big])
        let hashA = try BuildContextHasher.treeHash(tarData: tarOf(files: ["f": big]))
        await cache.store(treeHash: hashA, contextDir: ctxA, tarBytes: 100)
        let __hit3 = await cache.checkout(treeHash: hashA, dest: dir.appendingPathComponent("hit-a"))
        XCTAssertTrue(__hit3)
        await cache.release(hashA)

        let other = String(repeating: "y", count: 100)
        let ctxB = try contextFixture(dir.appendingPathComponent("b"), files: ["f": other])
        let hashB = try BuildContextHasher.treeHash(tarData: tarOf(files: ["f": other]))
        await cache.store(treeHash: hashB, contextDir: ctxB, tarBytes: 100)

        let evicted = await cache.checkout(treeHash: hashA, dest: dir.appendingPathComponent("hit-a2"))
        XCTAssertFalse(evicted, "oldest entry must be evicted")
        let __hit4 = await cache.checkout(treeHash: hashB, dest: dir.appendingPathComponent("hit-b"))
        XCTAssertTrue(__hit4)
        await cache.release(hashB)
    }

    func testInUseEntriesSurviveEviction() async throws {
        let dir = try tempDir()
        defer { try? FileManager.default.removeItem(at: dir) }
        let big = String(repeating: "x", count: 100)
        let cache = BuildContextCache(
            root: dir.appendingPathComponent("cache"), maxBytes: 150)
        let ctxA = try contextFixture(dir.appendingPathComponent("a"), files: ["f": big])
        let hashA = try BuildContextHasher.treeHash(tarData: tarOf(files: ["f": big]))
        await cache.store(treeHash: hashA, contextDir: ctxA, tarBytes: 100)
        let __hit5 = await cache.checkout(treeHash: hashA, dest: dir.appendingPathComponent("use-a"))
        XCTAssertTrue(__hit5)

        // Over cap, but A is pinned: the *new* unpinned entry pays instead.
        let other = String(repeating: "y", count: 100)
        let ctxB = try contextFixture(dir.appendingPathComponent("b"), files: ["f": other])
        let hashB = try BuildContextHasher.treeHash(tarData: tarOf(files: ["f": other]))
        await cache.store(treeHash: hashB, contextDir: ctxB, tarBytes: 100)
        let pinned = await cache.checkout(treeHash: hashA, dest: dir.appendingPathComponent("use-a2"))
        XCTAssertTrue(pinned, "pinned entry must survive")
        await cache.release(hashA)
        await cache.release(hashA)

        // Unpinned now: the next store evicts it.
        let third = String(repeating: "z", count: 100)
        let ctxC = try contextFixture(dir.appendingPathComponent("c"), files: ["f": third])
        let hashC = try BuildContextHasher.treeHash(tarData: tarOf(files: ["f": third]))
        await cache.store(treeHash: hashC, contextDir: ctxC, tarBytes: 100)
        let gone = await cache.checkout(treeHash: hashA, dest: dir.appendingPathComponent("use-a3"))
        XCTAssertFalse(gone)
    }

    func testEnsureManifestBackfillsOnce() async throws {
        let dir = try tempDir()
        defer { try? FileManager.default.removeItem(at: dir) }
        let cache = BuildContextCache(root: dir.appendingPathComponent("cache"))
        let context = try contextFixture(dir, files: ["a.txt": "hello"])
        let tar = tarOf(files: ["a.txt": "hello"])
        let hashed = try BuildContextHasher.treeManifest(tarData: tar)
        // Simulate a legacy-shaped entry (retained before manifests
        // existed) by removing the sidecar, then backfill on HIT.
        await cache.store(treeHash: hashed.treeHash, contextDir: context, tarBytes: 100)
        let manifestURL = dir.appendingPathComponent("cache/\(hashed.treeHash)/manifest.json")
        try FileManager.default.removeItem(at: manifestURL)
        XCTAssertFalse(FileManager.default.fileExists(atPath: manifestURL.path))
        await cache.ensureManifest(treeHash: hashed.treeHash, files: hashed.files, tarBytes: 100)
        let manifest = try JSONDecoder().decode(
            BuildManifest.self, from: Data(contentsOf: manifestURL))
        XCTAssertEqual(manifest.files.map(\.path), ["a.txt"])
        // Second call never overwrites (first writer wins).
        await cache.ensureManifest(treeHash: hashed.treeHash, files: [], tarBytes: 0)
        let again = try JSONDecoder().decode(
            BuildManifest.self, from: Data(contentsOf: manifestURL))
        XCTAssertEqual(again.files.map(\.path), ["a.txt"])
    }

    func testDisabledCacheIsNoOp() async throws {
        let dir = try tempDir()
        defer { try? FileManager.default.removeItem(at: dir) }
        let cache = BuildContextCache(
            root: dir.appendingPathComponent("cache"), disabled: true)
        let context = try contextFixture(dir, files: ["a.txt": "hello"])
        await cache.store(treeHash: String(repeating: "a", count: 64), contextDir: context, tarBytes: 10)
        let stats = await cache.stats()
        XCTAssertEqual(stats.entries, 0)
        let disabledHit = await cache.checkout(
            treeHash: String(repeating: "a", count: 64), dest: dir.appendingPathComponent("x"))
        XCTAssertFalse(disabledHit)
    }

    // MARK: - Unified byte accounting (#211)

    func testDuplicateContentTwoPathAccountingUnifiedAcrossRestoreEvictRestart() async throws {
        let dir = try tempDir()
        defer { try? FileManager.default.removeItem(at: dir) }
        let cacheRoot = dir.appendingPathComponent("cache")
        let payload = String(repeating: "a", count: 100)
        // Two paths with identical content: logical = 200B, distinct content = 100B.
        let ctxA = try contextFixture(
            dir.appendingPathComponent("a"), files: ["one.txt": payload, "two.txt": payload])
        let manifestA = try BuildContextHasher.treeManifest(
            tarData: tarOf(files: ["one.txt": payload, "two.txt": payload]))

        let cache = BuildContextCache(root: cacheRoot, maxBytes: 250)
        await cache.store(
            treeHash: manifestA.treeHash, contextDir: ctxA, tarBytes: 1024, files: manifestA.files)
        let afterInsert = await cache.stats()
        XCTAssertEqual(afterInsert.entries, 1)
        XCTAssertEqual(afterInsert.bytes, 200, "cap basis must use path-logical bytes (200)")

        // Re-store must not double-count or drift.
        await cache.store(
            treeHash: manifestA.treeHash, contextDir: ctxA, tarBytes: 1024, files: manifestA.files)
        let afterRestore = await cache.stats()
        XCTAssertEqual(afterRestore.entries, 1)
        XCTAssertEqual(afterRestore.bytes, 200)

        // Restart reconciliation agrees exactly with in-memory accounting.
        let restarted = BuildContextCache(root: cacheRoot, maxBytes: 250)
        let afterRestart = await restarted.stats()
        XCTAssertEqual(afterRestart.entries, 1)
        XCTAssertEqual(afterRestart.bytes, 200)

        // Inserting a second 200B context exceeds the 250B cap and evicts A cleanly.
        let payloadB = String(repeating: "b", count: 100)
        let ctxB = try contextFixture(
            dir.appendingPathComponent("b"), files: ["one.txt": payloadB, "two.txt": payloadB])
        let manifestB = try BuildContextHasher.treeManifest(
            tarData: tarOf(files: ["one.txt": payloadB, "two.txt": payloadB]))
        await restarted.store(
            treeHash: manifestB.treeHash, contextDir: ctxB, tarBytes: 1024, files: manifestB.files)
        let snap = await restarted.snapshot()
        XCTAssertEqual(snap.entries, 1)
        XCTAssertEqual(snap.logicalBytes, 200)
        XCTAssertEqual(snap.reclaimedLogicalBytes, 200)

        let (_, scanned) = BuildCacheStore.scan(root: cacheRoot)
        XCTAssertEqual(scanned.entries, 1)
        XCTAssertEqual(scanned.logicalBytes, 200)
        XCTAssertEqual(scanned.contentBytes, 100)
        XCTAssertEqual(scanned.distinctContentBytes, 100)
        XCTAssertTrue(scanned.contentAccountingComplete)
    }

    func testInjectedDeleteFailureDoesNotDecrementRetainedBudget() async throws {
        struct DeleteFailureDriver: BuildContextCacheDriver {
            let base = DefaultBuildContextCacheDriver()
            let blockedHashes: Set<String>
            struct ForcedDeleteError: Error {}
            func createDirectory(at url: URL) throws { try base.createDirectory(at: url) }
            func cloneDirectory(from src: URL, to dst: URL) -> Bool { base.cloneDirectory(from: src, to: dst) }
            func copyDirectory(from src: URL, to dst: URL) throws { try base.copyDirectory(from: src, to: dst) }
            func moveItem(from src: URL, to dst: URL) throws { try base.moveItem(from: src, to: dst) }
            func removeItem(at url: URL) throws {
                if blockedHashes.contains(url.lastPathComponent) { throw ForcedDeleteError() }
                try base.removeItem(at: url)
            }
            func touch(entry: URL) { base.touch(entry: entry) }
        }

        let dir = try tempDir()
        defer { try? FileManager.default.removeItem(at: dir) }
        let bigA = String(repeating: "x", count: 100)
        let ctxA = try contextFixture(dir.appendingPathComponent("a"), files: ["f": bigA])
        let manifestA = try BuildContextHasher.treeManifest(tarData: tarOf(files: ["f": bigA]))
        let bigB = String(repeating: "y", count: 100)
        let ctxB = try contextFixture(dir.appendingPathComponent("b"), files: ["f": bigB])
        let manifestB = try BuildContextHasher.treeManifest(tarData: tarOf(files: ["f": bigB]))

        // Case 1: Only A's delete fails — A stays accounted for at 100B so B pays the cap instead.
        let cacheRoot1 = dir.appendingPathComponent("cache-partial")
        let partialCache = BuildContextCache(
            root: cacheRoot1, maxBytes: 150,
            driver: DeleteFailureDriver(blockedHashes: [manifestA.treeHash]))
        await partialCache.store(
            treeHash: manifestA.treeHash, contextDir: ctxA, tarBytes: 100, files: manifestA.files)
        await partialCache.store(
            treeHash: manifestB.treeHash, contextDir: ctxB, tarBytes: 100, files: manifestB.files)
        let snap1 = await partialCache.snapshot()
        XCTAssertEqual(snap1.entries, 1)
        XCTAssertEqual(snap1.logicalBytes, 100)
        XCTAssertEqual(snap1.entryLogicalBytes[manifestA.treeHash], 100)
        XCTAssertNil(snap1.entryLogicalBytes[manifestB.treeHash])
        XCTAssertEqual(snap1.reclaimedLogicalBytes, 100)
        XCTAssertTrue(
            FileManager.default.fileExists(
                atPath: cacheRoot1.appendingPathComponent(manifestA.treeHash).path))

        // Case 2: Both deletes fail — neither entry is dropped and the budget stays 200B.
        let cacheRoot2 = dir.appendingPathComponent("cache-blocked")
        let blockedCache = BuildContextCache(
            root: cacheRoot2, maxBytes: 150,
            driver: DeleteFailureDriver(blockedHashes: [manifestA.treeHash, manifestB.treeHash]))
        await blockedCache.store(
            treeHash: manifestA.treeHash, contextDir: ctxA, tarBytes: 100, files: manifestA.files)
        await blockedCache.store(
            treeHash: manifestB.treeHash, contextDir: ctxB, tarBytes: 100, files: manifestB.files)
        let snap2 = await blockedCache.snapshot()
        XCTAssertEqual(snap2.entries, 2)
        XCTAssertEqual(snap2.logicalBytes, 200)
        XCTAssertEqual(snap2.reclaimedLogicalBytes, 0)
        XCTAssertTrue(
            FileManager.default.fileExists(
                atPath: cacheRoot2.appendingPathComponent(manifestA.treeHash).path))
        XCTAssertTrue(
            FileManager.default.fileExists(
                atPath: cacheRoot2.appendingPathComponent(manifestB.treeHash).path))
    }

    func testConcurrentSameHashStoreNeverDoubleCountsAndFailedReplacePreservesOriginal() async throws {
        let dir = try tempDir()
        defer { try? FileManager.default.removeItem(at: dir) }
        let cacheRoot = dir.appendingPathComponent("cache")
        let payload = String(repeating: "z", count: 120)
        let ctx = try contextFixture(dir.appendingPathComponent("src"), files: ["f.txt": payload])
        let manifest = try BuildContextHasher.treeManifest(tarData: tarOf(files: ["f.txt": payload]))

        let cache = BuildContextCache(root: cacheRoot, maxBytes: 10_000)
        await withTaskGroup(of: Void.self) { group in
            for _ in 0..<8 {
                group.addTask {
                    await cache.store(
                        treeHash: manifest.treeHash, contextDir: ctx, tarBytes: 512,
                        files: manifest.files)
                }
            }
        }
        let snap = await cache.snapshot()
        XCTAssertEqual(snap.entries, 1)
        XCTAssertEqual(snap.logicalBytes, 120)

        // Verify atomic swap rollback when promoting replacement fails.
        struct FailSecondMoveDriver: BuildContextCacheDriver {
            let base = DefaultBuildContextCacheDriver()
            struct MoveFail: Error {}
            func createDirectory(at url: URL) throws { try base.createDirectory(at: url) }
            func cloneDirectory(from src: URL, to dst: URL) -> Bool { base.cloneDirectory(from: src, to: dst) }
            func copyDirectory(from src: URL, to dst: URL) throws { try base.copyDirectory(from: src, to: dst) }
            func moveItem(from src: URL, to dst: URL) throws {
                if src.lastPathComponent.hasPrefix(".staging-") { throw MoveFail() }
                try base.moveItem(from: src, to: dst)
            }
            func removeItem(at url: URL) throws { try base.removeItem(at: url) }
            func touch(entry: URL) { base.touch(entry: entry) }
        }
        let guarded = BuildContextCache(
            root: cacheRoot, maxBytes: 10_000, driver: FailSecondMoveDriver())
        let replacementCtx = try contextFixture(
            dir.appendingPathComponent("bad"), files: ["f.txt": "corrupted"])
        await guarded.store(
            treeHash: manifest.treeHash, contextDir: replacementCtx, tarBytes: 64,
            files: manifest.files)
        let dest = dir.appendingPathComponent("checked-out")
        let hit = await guarded.checkout(treeHash: manifest.treeHash, dest: dest)
        XCTAssertTrue(hit, "original entry must be restored intact when atomic swap fails")
        XCTAssertEqual(
            try String(contentsOf: dest.appendingPathComponent("f.txt"), encoding: .utf8), payload)
        await guarded.release(manifest.treeHash)
    }

    // MARK: - Build request flags

    func testBuildFactoryPullFlag() {
        let without = ContainerBuildRequest(contextDirectory: "/tmp/ctx")
        XCTAssertFalse(ContainerCommandFactory.build(without).arguments.contains("--pull"))
        var with = ContainerBuildRequest(contextDirectory: "/tmp/ctx")
        with.pull = true
        let args = ContainerCommandFactory.build(with).arguments
        XCTAssertTrue(args.contains("--pull"), "args were \(args)")
        XCTAssertEqual(args.last, "/tmp/ctx", "context stays the final argv")
    }

    // MARK: - Cross-process advisory flock leases, crash cleanup, and prune (#200, #212)

    func testCrossProcessFlockLeasesProtectCheckoutFromSiblingEvictionAndPrune() async throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent(
            "bctx-lease-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }

        let cacheRoot = dir.appendingPathComponent("cache", isDirectory: true)
        // Plant orphaned staging/replacing dirs to verify startup crash cleanup (#212).
        try FileManager.default.createDirectory(
            at: cacheRoot.appendingPathComponent(".staging-orphan-1", isDirectory: true),
            withIntermediateDirectories: true)
        try FileManager.default.createDirectory(
            at: cacheRoot.appendingPathComponent(".replacing-orphan-2", isDirectory: true),
            withIntermediateDirectories: true)

        let payloadA = String(repeating: "a", count: 500)
        let payloadB = String(repeating: "b", count: 500)
        let tarA = TarBuilder.archive(TarBuilder.file(name: "a.txt", content: Data(payloadA.utf8)))
        let tarB = TarBuilder.archive(TarBuilder.file(name: "b.txt", content: Data(payloadB.utf8)))
        let manifestA = try BuildContextHasher.treeManifest(tarData: tarA)
        let manifestB = try BuildContextHasher.treeManifest(tarData: tarB)
        let ctxA = try contextFixture(dir.appendingPathComponent("ctx-a"), files: ["a.txt": payloadA])
        let ctxB = try contextFixture(dir.appendingPathComponent("ctx-b"), files: ["b.txt": payloadB])

        let instanceA = BuildContextCache(root: cacheRoot, maxBytes: 10_000)
        // Startup must clean orphaned staging/replacing directories.
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: cacheRoot.appendingPathComponent(".staging-orphan-1").path))
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: cacheRoot.appendingPathComponent(".replacing-orphan-2").path))

        await instanceA.store(treeHash: manifestA.treeHash, contextDir: ctxA, tarBytes: 512, files: manifestA.files)
        await instanceA.store(treeHash: manifestB.treeHash, contextDir: ctxB, tarBytes: 512, files: manifestB.files)

        // Instance A checks out entry A (acquiring advisory LOCK_SH lease on disk).
        let checkoutDest = dir.appendingPathComponent("co-a")
        let hit = await instanceA.checkout(treeHash: manifestA.treeHash, dest: checkoutDest)
        XCTAssertTrue(hit)

        // Sibling instance B (separate actor with zero in-memory pins) sees A as leased
        // and must NOT prune A, while pruning unleased B accurately.
        let instanceB = BuildContextCache(root: cacheRoot, maxBytes: 10_000)
        let entriesBefore = await instanceB.listEntries()
        let entryAInfo = try XCTUnwrap(entriesBefore.first { $0.id == manifestA.treeHash })
        let entryBInfo = try XCTUnwrap(entriesBefore.first { $0.id == manifestB.treeHash })
        XCTAssertTrue(entryAInfo.inUse, "sibling process must observe flock lease on entry A")
        XCTAssertFalse(entryBInfo.inUse)

        let pruneWhileLeased = await instanceB.prune(all: true)
        XCTAssertEqual(pruneWhileLeased.cachesDeleted, [manifestB.treeHash])
        XCTAssertEqual(pruneWhileLeased.spaceReclaimed, 500)
        XCTAssertTrue(
            FileManager.default.fileExists(
                atPath: cacheRoot.appendingPathComponent(manifestA.treeHash).path))

        // Once instance A releases its lease, instance B can prune entry A cleanly.
        await instanceA.release(manifestA.treeHash)
        let pruneAfterRelease = await instanceB.prune(all: true)
        XCTAssertEqual(pruneAfterRelease.cachesDeleted, [manifestA.treeHash])
        XCTAssertEqual(pruneAfterRelease.spaceReclaimed, 500)
    }
}
