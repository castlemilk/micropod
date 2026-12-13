import Darwin
import Foundation
import XCTest

@testable import MicropodCore

final class VolumeBackupTests: XCTestCase {
    private var root: URL!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("vol-backup-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        if let root {
            try? FileManager.default.removeItem(at: root)
        }
    }

    private func makeSourceImage(name: String = "source.img", byteCount: Int = 600 * 1024, mode: mode_t = 0o640) throws
        -> (url: URL, data: Data)
    {
        let url = root.appendingPathComponent(name)
        let data = Data((0..<byteCount).map { UInt8(($0 * 13 + 7) & 0xFF) })
        try data.write(to: url)
        XCTAssertEqual(Darwin.chmod(url.path, mode), 0)
        return (url, data)
    }

    // MARK: - #171 Verifiable Volume Backup & Restore

    func testExportVerifyAndRestoreRoundTripPreservesBytesAndPermissions() throws {
        let (srcURL, payload) = try makeSourceImage(mode: 0o640)
        let backupDir = root.appendingPathComponent("backup", isDirectory: true)

        let manifest = try VolumeBackup.export(
            volumeName: "pg-data",
            sourceImage: srcURL,
            destinationDir: backupDir)

        XCTAssertEqual(manifest.schema, VolumeBackupManifest.currentSchema)
        XCTAssertEqual(manifest.minRestoreSchema, VolumeBackupManifest.currentSchema)
        XCTAssertEqual(manifest.volumeName, "pg-data")
        XCTAssertEqual(manifest.format, "ext4-raw")
        XCTAssertEqual(manifest.logicalBytes, UInt64(payload.count))
        XCTAssertEqual(manifest.posixPermissions, 0o640)
        XCTAssertEqual(manifest.consistencyMode, .quiesced)
        XCTAssertEqual(manifest.sha256.count, 64)

        let verified = try VolumeBackup.verify(backupDir: backupDir)
        XCTAssertEqual(verified.manifest, manifest)
        XCTAssertEqual(verified.verifiedBytes, UInt64(payload.count))
        XCTAssertEqual(verified.actualSHA256, manifest.sha256)

        let restoredURL = root.appendingPathComponent("restored/pg-data.img")
        let restored = try VolumeBackup.restore(backupDir: backupDir, targetImage: restoredURL)
        XCTAssertEqual(restored.actualSHA256, manifest.sha256)
        XCTAssertEqual(try Data(contentsOf: restoredURL), payload)

        var st = Darwin.stat()
        XCTAssertEqual(lstat(restoredURL.path, &st), 0)
        XCTAssertEqual(st.st_mode & 0o777, 0o640)

        let dirItems = try FileManager.default.contentsOfDirectory(
            atPath: restoredURL.deletingLastPathComponent().path)
        XCTAssertEqual(dirItems, ["pg-data.img"])
    }

    func testExportRefusesActiveWritersUnlessAllowLiveExplicitlyPassed() throws {
        let (srcURL, _) = try makeSourceImage(byteCount: 16 * 1024)
        let refusedDir = root.appendingPathComponent("refused-backup", isDirectory: true)

        XCTAssertThrowsError(
            try VolumeBackup.export(
                volumeName: "app-db",
                sourceImage: srcURL,
                destinationDir: refusedDir,
                activeWriters: ["api-1 (running)"],
                allowLive: false)
        ) { error in
            XCTAssertTrue("\(error)".contains("failedPrecondition"))
            XCTAssertTrue("\(error)".contains("api-1 (running)"))
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: refusedDir.path))

        let liveDir = root.appendingPathComponent("live-backup", isDirectory: true)
        let manifest = try VolumeBackup.export(
            volumeName: "app-db",
            sourceImage: srcURL,
            destinationDir: liveDir,
            activeWriters: ["api-1 (running)"],
            allowLive: true)
        XCTAssertEqual(manifest.consistencyMode, .allowLive)
        XCTAssertTrue(manifest.applicationConsistencyNote.contains("api-1 (running)"))
    }

    func testRestoreSafetyOnCollisionCorruptArchiveAndSchemaMismatch() throws {
        let (srcURL, payload) = try makeSourceImage(byteCount: 64 * 1024)
        let backupDir = root.appendingPathComponent("backup-safe", isDirectory: true)
        _ = try VolumeBackup.export(volumeName: "cache-vol", sourceImage: srcURL, destinationDir: backupDir)

        let targetDir = root.appendingPathComponent("targets", isDirectory: true)
        try FileManager.default.createDirectory(at: targetDir, withIntermediateDirectories: true)
        let existingTarget = targetDir.appendingPathComponent("existing.img")
        let sentinel = Data("existing-production-volume-bytes".utf8)
        try sentinel.write(to: existingTarget)

        // 1. Collision refused without --replace.
        XCTAssertThrowsError(
            try VolumeBackup.restore(backupDir: backupDir, targetImage: existingTarget, replaceExisting: false)
        ) { error in
            XCTAssertTrue("\(error)".contains("alreadyExists"))
        }
        XCTAssertEqual(try Data(contentsOf: existingTarget), sentinel)

        // 2. Active writers refused even with --replace.
        XCTAssertThrowsError(
            try VolumeBackup.restore(
                backupDir: backupDir,
                targetImage: existingTarget,
                replaceExisting: true,
                activeWriters: ["worker (stopping)"])
        ) { error in
            XCTAssertTrue("\(error)".contains("failedPrecondition"))
        }
        XCTAssertEqual(try Data(contentsOf: existingTarget), sentinel)

        // 3. Incompatible future minRestoreSchema rejected, preserving existing target.
        let futureDir = root.appendingPathComponent("backup-future", isDirectory: true)
        try FileManager.default.copyItem(at: backupDir, to: futureDir)
        let manifestURL = futureDir.appendingPathComponent(VolumeBackup.manifestFilename)
        var manifestJSON = String(decoding: try Data(contentsOf: manifestURL), as: UTF8.self)
        manifestJSON = manifestJSON.replacingOccurrences(
            of: "\"minRestoreSchema\" : 1", with: "\"minRestoreSchema\" : 99")
        try Data(manifestJSON.utf8).write(to: manifestURL)
        XCTAssertThrowsError(
            try VolumeBackup.restore(backupDir: futureDir, targetImage: existingTarget, replaceExisting: true)
        ) { error in
            XCTAssertTrue("\(error)".contains("restore schema"))
        }
        XCTAssertEqual(try Data(contentsOf: existingTarget), sentinel)

        // 4. Forward-compatible archive (schema 2, minRestoreSchema 1) restores cleanly.
        let compatDir = root.appendingPathComponent("backup-compat", isDirectory: true)
        try FileManager.default.copyItem(at: backupDir, to: compatDir)
        let compatManifestURL = compatDir.appendingPathComponent(VolumeBackup.manifestFilename)
        var compatJSON = String(decoding: try Data(contentsOf: compatManifestURL), as: UTF8.self)
        compatJSON = compatJSON.replacingOccurrences(of: "\"schema\" : 1", with: "\"schema\" : 2")
        try Data(compatJSON.utf8).write(to: compatManifestURL)
        let compatTarget = targetDir.appendingPathComponent("compat.img")
        _ = try VolumeBackup.restore(backupDir: compatDir, targetImage: compatTarget)
        XCTAssertEqual(try Data(contentsOf: compatTarget), payload)

        // 5. Corrupt archive bytes fail checksum verification before touching existing target.
        let corruptImg = backupDir.appendingPathComponent(VolumeBackup.imageFilename)
        var bytes = try Data(contentsOf: corruptImg)
        bytes[1024] ^= 0xFF
        try bytes.write(to: corruptImg)
        XCTAssertThrowsError(
            try VolumeBackup.restore(backupDir: backupDir, targetImage: existingTarget, replaceExisting: true)
        ) { error in
            XCTAssertTrue("\(error)".contains("checksum mismatch"))
        }
        XCTAssertEqual(try Data(contentsOf: existingTarget), sentinel)

        // 6. Truncated archive fails size check before touching existing target.
        try bytes.prefix(100).write(to: corruptImg)
        XCTAssertThrowsError(
            try VolumeBackup.restore(backupDir: backupDir, targetImage: existingTarget, replaceExisting: true)
        ) { error in
            XCTAssertTrue("\(error)".contains("size mismatch"))
        }
        XCTAssertEqual(try Data(contentsOf: existingTarget), sentinel)
    }

    func testInterruptedExportAndRestoreCleanUpStagingAndPreserveTarget() throws {
        // 600 KiB forces at least 3 chunks (256 KiB buffer) so chunk 1 triggers mid-stream failure.
        let (srcURL, _) = try makeSourceImage(byteCount: 600 * 1024)
        let failedExportDir = root.appendingPathComponent("interrupted-export", isDirectory: true)

        XCTAssertThrowsError(
            try VolumeBackup.export(
                volumeName: "big-vol",
                sourceImage: srcURL,
                destinationDir: failedExportDir,
                writeHook: { chunkIndex, _ in
                    if chunkIndex == 1 {
                        throw MicropodError.message("simulated ENOSPC on chunk 1")
                    }
                })
        ) { error in
            XCTAssertTrue("\(error)".contains("simulated ENOSPC"))
        }
        let exportItems = (try? FileManager.default.contentsOfDirectory(atPath: failedExportDir.path)) ?? []
        XCTAssertTrue(exportItems.isEmpty, "Interrupted export must clean up all staging files: \(exportItems)")

        // Now perform a valid export, then simulate mid-stream ENOSPC during atomic replace restore.
        let goodBackupDir = root.appendingPathComponent("good-backup", isDirectory: true)
        _ = try VolumeBackup.export(volumeName: "big-vol", sourceImage: srcURL, destinationDir: goodBackupDir)

        let targetDir = root.appendingPathComponent("restore-enospc", isDirectory: true)
        try FileManager.default.createDirectory(at: targetDir, withIntermediateDirectories: true)
        let target = targetDir.appendingPathComponent("live.img")
        let original = Data("intact-original-volume-image".utf8)
        try original.write(to: target)

        XCTAssertThrowsError(
            try VolumeBackup.restore(
                backupDir: goodBackupDir,
                targetImage: target,
                replaceExisting: true,
                writeHook: { chunkIndex, _ in
                    if chunkIndex == 1 {
                        throw MicropodError.message("No space left on device")
                    }
                })
        )
        XCTAssertEqual(try Data(contentsOf: target), original)
        let remaining = try FileManager.default.contentsOfDirectory(atPath: targetDir.path)
        XCTAssertEqual(remaining, ["live.img"])
    }

    // MARK: - #168 Storage Ownership & Truthful Allocation Reconciliation

    func testStorageAccountantReconcilesSparseClonesAndUnavailableAttribution() throws {
        // 1. Sparse 64 MiB persistent named volume holding 64 KiB in the middle
        // (matching APFS's sparse allocation threshold so logicalBytes >> allocatedBytes).
        let volDir = root.appendingPathComponent("volumes", isDirectory: true)
        try FileManager.default.createDirectory(at: volDir, withIntermediateDirectories: true)
        let sparseFile = volDir.appendingPathComponent("sparse.img")
        XCTAssertTrue(FileManager.default.createFile(atPath: sparseFile.path, contents: nil))
        let handle = try FileHandle(forWritingTo: sparseFile)
        try handle.truncate(atOffset: 64 << 20)
        try handle.seek(toOffset: 32 << 20)
        try handle.write(contentsOf: Data(repeating: 0x5A, count: 64 << 10))
        try handle.close()

        // 2. APFS CoW clone of the sparse volume (non-additive extents).
        let cloneDir = root.appendingPathComponent("clones", isDirectory: true)
        try FileManager.default.createDirectory(at: cloneDir, withIntermediateDirectories: true)
        let cloneFile = cloneDir.appendingPathComponent("sparse.clone.img")
        if clonefile(sparseFile.path, cloneFile.path, 0) != 0 {
            try FileManager.default.copyItem(at: sparseFile, to: cloneFile)
        }

        // 3. Disposable build cache directory with a hard link (must not double-count inode blocks).
        let cacheDir = root.appendingPathComponent("build-cache", isDirectory: true)
        try FileManager.default.createDirectory(at: cacheDir, withIntermediateDirectories: true)
        let cacheA = cacheDir.appendingPathComponent("blob-a")
        let cacheB = cacheDir.appendingPathComponent("blob-b-hardlink")
        try Data(repeating: 0x33, count: 16 * 1024).write(to: cacheA)
        XCTAssertEqual(Darwin.link(cacheA.path, cacheB.path), 0)

        let missingPath = root.appendingPathComponent("nonexistent-store")

        let goldenEntry = StorageAccountant.inspect(
            path: sparseFile,
            domain: .namedVolumes,
            owner: "volume:sparse",
            format: "ext4-raw")
        let cloneEntry = StorageAccountant.inspect(
            path: cloneFile,
            domain: .volumeClones,
            owner: "container:c1",
            format: "apfs-clone",
            cloneSharedOverlap: true)
        let cacheEntry = StorageAccountant.inspect(
            path: cacheDir,
            domain: .buildContexts,
            owner: "build-cache",
            format: "manifest-v1",
            distinctContentBytes: 16 * 1024,
            storedBytes: 16 * 1024)
        let missingEntry = StorageAccountant.inspect(
            path: missingPath,
            domain: .k8sState,
            owner: "k3s",
            format: "ext4-raw")

        // Sparse check: logical size is 64 MiB, allocated blocks are far smaller.
        XCTAssertEqual(goldenEntry.logicalBytes, 64 << 20)
        XCTAssertNotNil(goldenEntry.allocatedBytes)
        XCTAssertLessThan(goldenEntry.allocatedBytes ?? .max, 8 << 20)
        XCTAssertFalse(goldenEntry.isDisposableCache)

        // Hard-link check: logical is 32 KiB, allocated counts inode once.
        XCTAssertEqual(cacheEntry.logicalBytes, 32 * 1024)
        XCTAssertTrue(cacheEntry.isDisposableCache)
        XCTAssertEqual(cacheEntry.distinctContentBytes, 16 * 1024)

        // Missing path check: explicit unavailable attribution instead of fake 0.
        XCTAssertNil(missingEntry.allocatedBytes)
        XCTAssertTrue(missingEntry.unavailableAttribution.contains("path-missing-or-unreadable"))

        // Reconcile: clone overlap MUST NOT be summed into additiveAllocatedBytes.
        let report = StorageAccountant.reconcile(entries: [goldenEntry, cloneEntry, cacheEntry, missingEntry])
        let expectedAdditive = (goldenEntry.allocatedBytes ?? 0) + (cacheEntry.allocatedBytes ?? 0)
        XCTAssertEqual(report.additiveAllocatedBytes, expectedAdditive)
        XCTAssertEqual(report.nonAdditiveCloneAllocatedBytes, cloneEntry.allocatedBytes ?? 0)
        XCTAssertEqual(report.persistentAllocatedBytes, goldenEntry.allocatedBytes ?? 0)
        XCTAssertEqual(report.disposableCacheAllocatedBytes, cacheEntry.allocatedBytes ?? 0)
        XCTAssertTrue(report.unavailableDomains.contains(.k8sState))
        XCTAssertTrue(report.unavailableDomains.contains(.volumeClones))
    }
}
