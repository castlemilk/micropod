import XCTest

@testable import MicropodRuntime

/// Pure-logic coverage for `SandboxVM` — no VM boots here. The live boot
/// path is exercised by `scripts/bench_runtimes.py`.
final class SandboxVMTests: XCTestCase {
    func testMergeEnvOverridesByKey() {
        let merged = SandboxVM.mergeEnv(["PATH=/bin", "A=1"], ["A=2", "B=3"])
        XCTAssertEqual(merged, ["PATH=/bin", "A=2", "B=3"])
    }

    func testMergeEnvBareKeyCopiesHostValue() {
        let merged = SandboxVM.mergeEnv([], ["HOME", "MICROPOD_SANDBOX_DEFINITELY_UNSET"])
        // The environment's value, which is not NSHomeDirectory() when
        // CFFIXED_USER_HOME moves the latter.
        XCTAssertEqual(merged, ["HOME=\(ProcessInfo.processInfo.environment["HOME"] ?? "")"])
    }

    /// ro/rw shares never touch the run directory; only overlays clone into it.
    private let runDir = FileManager.default.temporaryDirectory.appendingPathComponent("sbx-unused")

    func testShareMountParsesReadOnly() throws {
        let tmp = FileManager.default.temporaryDirectory.path
        let ro = try SandboxVM.shareMount("\(tmp):/data:ro", runDir: runDir, index: 0)
        XCTAssertEqual(ro.destination, "/data")
        XCTAssertEqual(ro.options, ["ro"])
        XCTAssertEqual(ro.type, "virtiofs")
        XCTAssertEqual(try SandboxVM.shareMount("\(tmp):/data", runDir: runDir, index: 0).options, [])
        XCTAssertEqual(try SandboxVM.shareMount("\(tmp):/data:rw", runDir: runDir, index: 0).options, [])
    }

    func testShareMountRejectsBadSpecs() {
        let tmp = FileManager.default.temporaryDirectory.path
        XCTAssertThrowsError(try SandboxVM.shareMount("\(tmp)", runDir: runDir, index: 0))
        XCTAssertThrowsError(try SandboxVM.shareMount("\(tmp):relative", runDir: runDir, index: 0))
        XCTAssertThrowsError(try SandboxVM.shareMount("\(tmp):/data:bogus", runDir: runDir, index: 0))
        XCTAssertThrowsError(try SandboxVM.shareMount("/no/such/dir/for/sandbox:/data", runDir: runDir, index: 0))
    }

    func testNormalizeDefaultsRegistryAndTag() throws {
        XCTAssertEqual(try SandboxVM.normalize("alpine"), "docker.io/library/alpine:latest")
        XCTAssertEqual(try SandboxVM.normalize("golang:1"), "docker.io/library/golang:1")
        XCTAssertEqual(try SandboxVM.normalize("ghcr.io/a/b:v1"), "ghcr.io/a/b:v1")
    }

    func testCheckpointNameValidation() {
        let disk = URL(fileURLWithPath: "/nonexistent.ext4")
        for bad in ["", "../escape", "a/b", "-flag", ".hidden"] {
            XCTAssertThrowsError(
                try SandboxVM.saveCheckpoint(name: bad, disk: disk, image: "x", diskBytes: 1),
                "expected '\(bad)' to be rejected")
        }
    }

    private func makeCheckpointDir() throws -> URL {
        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("sbx-ckpt-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        return dir
    }

    func testCheckpointSaveLoadListOverwriteAndDeleteAreAtomicAndVerified() throws {
        let dir = try makeCheckpointDir()
        defer { try? FileManager.default.removeItem(at: dir) }

        let src1 = dir.appendingPathComponent("run1.ext4")
        let bytes1 = Data(repeating: 0x11, count: 8192)
        try bytes1.write(to: src1)
        try SandboxVM.saveCheckpoint(
            name: "base", disk: src1, image: "alpine:3.20", diskBytes: 8192, in: dir)

        let loaded1 = try SandboxVM.loadCheckpoint("base", in: dir, verifyChecksum: true)
        XCTAssertEqual(loaded1.meta.version, SandboxVM.Checkpoint.currentVersion)
        XCTAssertEqual(loaded1.meta.scope, .diskOnly)
        XCTAssertNotNil(loaded1.meta.generation)
        XCTAssertEqual(loaded1.meta.diskFileSizeBytes, 8192)
        XCTAssertEqual(try Data(contentsOf: loaded1.diskURL), bytes1)

        let listed1 = SandboxVM.listCheckpoints(in: dir)
        XCTAssertEqual(listed1.count, 1)
        XCTAssertEqual(listed1.first?.scope, .diskOnly)
        XCTAssertEqual(listed1.first?.generation, loaded1.meta.generation)

        // Overwrite with generation 2: new generation + checksum, superseded blob cleaned up.
        let src2 = dir.appendingPathComponent("run2.ext4")
        let bytes2 = Data(repeating: 0x22, count: 12288)
        try bytes2.write(to: src2)
        try SandboxVM.saveCheckpoint(
            name: "base", disk: src2, image: "alpine:3.21", diskBytes: 12288, in: dir)

        let loaded2 = try SandboxVM.loadCheckpoint("base", in: dir, verifyChecksum: true)
        XCTAssertNotEqual(loaded2.meta.generation, loaded1.meta.generation)
        XCTAssertNotEqual(loaded2.meta.diskSHA256, loaded1.meta.diskSHA256)
        XCTAssertEqual(loaded2.meta.image, "alpine:3.21")
        XCTAssertEqual(try Data(contentsOf: loaded2.diskURL), bytes2)
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: loaded1.diskURL.path),
            "superseded generation disk blob should be cleaned up after atomic flip")

        // Delete removes metadata and disk blob cleanly.
        try SandboxVM.deleteCheckpoint("base", in: dir)
        XCTAssertTrue(SandboxVM.listCheckpoints(in: dir).isEmpty)
        XCTAssertFalse(FileManager.default.fileExists(atPath: loaded2.diskURL.path))
        XCTAssertThrowsError(try SandboxVM.deleteCheckpoint("base", in: dir))
    }

    func testCheckpointDetectsDiskCorruptionAndTruncation() throws {
        let dir = try makeCheckpointDir()
        defer { try? FileManager.default.removeItem(at: dir) }

        let src = dir.appendingPathComponent("run.ext4")
        try Data(repeating: 0xAA, count: 4096).write(to: src)
        try SandboxVM.saveCheckpoint(
            name: "checked", disk: src, image: "ubuntu:24.04", diskBytes: 4096, in: dir)

        let loaded = try SandboxVM.loadCheckpoint("checked", in: dir, verifyChecksum: true)
        // Flip one byte in place (same size, corrupt payload).
        var mutated = try Data(contentsOf: loaded.diskURL)
        mutated[100] ^= 0xFF
        try mutated.write(to: loaded.diskURL)
        XCTAssertThrowsError(
            try SandboxVM.loadCheckpoint("checked", in: dir, verifyChecksum: true),
            "corrupted disk bytes must fail checksum verification")

        // Truncate disk (size mismatch).
        try Data(repeating: 0xAA, count: 1024).write(to: loaded.diskURL)
        XCTAssertThrowsError(
            try SandboxVM.loadCheckpoint("checked", in: dir, verifyChecksum: false),
            "truncated disk must fail size verification")
    }

    func testCheckpointFailedOverwriteRollsBackAndPreservesPreviousGeneration() throws {
        let dir = try makeCheckpointDir()
        defer { try? FileManager.default.removeItem(at: dir) }

        let src1 = dir.appendingPathComponent("gen1.ext4")
        let bytes1 = Data(repeating: 0x33, count: 4096)
        try bytes1.write(to: src1)
        try SandboxVM.saveCheckpoint(
            name: "durable", disk: src1, image: "alpine:3.20", diskBytes: 4096, in: dir)
        let before = try SandboxVM.loadCheckpoint("durable", in: dir, verifyChecksum: true)

        // Inject a crash while publishing generation 2 metadata.
        struct CrashOnMetadataWrite: Error {}
        let src2 = dir.appendingPathComponent("gen2.ext4")
        try Data(repeating: 0x44, count: 8192).write(to: src2)
        XCTAssertThrowsError(
            try SandboxVM.saveCheckpoint(
                name: "durable", disk: src2, image: "alpine:3.21", diskBytes: 8192, in: dir,
                writeMetadata: { _, _ in throw CrashOnMetadataWrite() }))

        // Generation 1 metadata AND disk bytes must still match and verify cleanly.
        let after = try SandboxVM.loadCheckpoint("durable", in: dir, verifyChecksum: true)
        XCTAssertEqual(after.meta.generation, before.meta.generation)
        XCTAssertEqual(after.meta.image, "alpine:3.20")
        XCTAssertEqual(try Data(contentsOf: after.diskURL), bytes1)
    }

    func testLegacyV1CheckpointLoadsListsAndDeletesCleanly() throws {
        let dir = try makeCheckpointDir()
        defer { try? FileManager.default.removeItem(at: dir) }

        let diskURL = dir.appendingPathComponent("legacy.ext4")
        try Data(repeating: 0x55, count: 2048).write(to: diskURL)
        let v1JSON = #"{"image":"alpine:3.19","diskBytes":2048,"created":"2026-01-01T00:00:00Z"}"#
        try Data(v1JSON.utf8).write(to: dir.appendingPathComponent("legacy.json"))

        let loaded = try SandboxVM.loadCheckpoint("legacy", in: dir, verifyChecksum: true)
        XCTAssertEqual(loaded.meta.image, "alpine:3.19")
        XCTAssertEqual(loaded.diskURL, diskURL)
        XCTAssertEqual(SandboxVM.listCheckpoints(in: dir).map(\.name), ["legacy"])
        XCTAssertEqual(SandboxVM.listCheckpoints(in: dir).first?.scope, .diskOnly)

        try SandboxVM.deleteCheckpoint("legacy", in: dir)
        XCTAssertTrue(SandboxVM.listCheckpoints(in: dir).isEmpty)
        XCTAssertFalse(FileManager.default.fileExists(atPath: diskURL.path))
    }

    func testBaseDiskCacheKeyPreservesExactByteSizesWithoutTruncation() {
        let digest = "sha256:abcdef0123456789"
        XCTAssertEqual(
            SandboxVM.baseDiskCacheKey(digest: digest, diskBytes: 4 * (1 << 30)),
            "sha256-abcdef0123456789-4g.ext4")
        XCTAssertEqual(
            SandboxVM.baseDiskCacheKey(digest: digest, diskBytes: 1536 * (1 << 20)),
            "sha256-abcdef0123456789-1536m.ext4")
        let nonMiB: UInt64 = 10 * (1 << 20) + 4096
        let keyA = SandboxVM.baseDiskCacheKey(digest: digest, diskBytes: 10 * (1 << 20))
        let keyB = SandboxVM.baseDiskCacheKey(digest: digest, diskBytes: nonMiB)
        XCTAssertNotEqual(keyA, keyB, "sub-MiB byte differences must not collide in base disk cache")
        XCTAssertEqual(keyB, "sha256-abcdef0123456789-\(nonMiB)b.ext4")
    }
}
