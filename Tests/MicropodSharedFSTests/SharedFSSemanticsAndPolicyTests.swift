import Darwin
import Foundation
import XCTest

@testable import MicropodSharedFS

final class SharedFSSemanticsAndPolicyTests: XCTestCase {
    private var root: URL!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("sharedfs-qual-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        if let root {
            try? FileManager.default.removeItem(at: root)
        }
    }

    private func makeSourceAndView() throws -> (source: URL, view: URL) {
        let source = root.appendingPathComponent("src", isDirectory: true)
        let view = root.appendingPathComponent("view", isDirectory: true)
        try FileManager.default.createDirectory(at: source, withIntermediateDirectories: true)
        return (source, view)
    }

    // MARK: - #161 SharedFS Semantics & Integrity

    func testUnicodeSpacesAndSpecialFilenamesRoundTrip() throws {
        let (source, view) = try makeSourceAndView()
        let nestedDir = source.appendingPathComponent("folder with spaces/日本語", isDirectory: true)
        try FileManager.default.createDirectory(at: nestedDir, withIntermediateDirectories: true)
        let unicodeFile = nestedDir.appendingPathComponent("café résumé #1.txt")
        let initial = Data("hello unicode 🌍\n".utf8)
        try initial.write(to: unicodeFile)

        try SharedView.build(source: source, root: view)
        var sync = try SharedViewSync(source: source, view: view)

        let viewFile = view.appendingPathComponent("folder with spaces/日本語/café résumé #1.txt")
        XCTAssertEqual(try Data(contentsOf: viewFile), initial)

        let updated = Data("updated from view 🚀\n".utf8)
        try updated.write(to: viewFile)
        let propagated = try sync.synchronize(changedPath: viewFile.path, fromView: true)
        XCTAssertEqual(propagated, ["folder with spaces/日本語/café résumé #1.txt"])
        XCTAssertEqual(try Data(contentsOf: unicodeFile), updated)
    }

    func testOpenFileDescriptorSurvivesAtomicReplacementAndUnlink() throws {
        let (source, view) = try makeSourceAndView()
        let srcFile = source.appendingPathComponent("data.bin")
        let v1 = Data("version-one-original-inode-payload".utf8)
        try v1.write(to: srcFile)

        try SharedView.build(source: source, root: view)
        var sync = try SharedViewSync(source: source, view: view)

        let viewFile = view.appendingPathComponent("data.bin")
        let openFD = Darwin.open(viewFile.path, O_RDONLY | O_CLOEXEC)
        XCTAssertGreaterThanOrEqual(openFD, 0)
        defer { Darwin.close(openFD) }

        // Atomic replacement from source -> view must swap inode via rename so open FD keeps v1.
        let v2 = Data("version-two-replacement-inode".utf8)
        try v2.write(to: srcFile)
        _ = try sync.synchronize(changedPath: srcFile.path, fromView: false)

        // New readers see v2.
        XCTAssertEqual(try Data(contentsOf: viewFile), v2)

        // Pre-existing open FD still reads uncorrupted v1 from original inode.
        var buf = [UInt8](repeating: 0, count: 128)
        let n1 = Darwin.pread(openFD, &buf, buf.count, 0)
        XCTAssertEqual(Data(buf.prefix(max(0, n1))), v1)

        // Unlink on source removes path on view, yet the open FD remains readable.
        try FileManager.default.removeItem(at: srcFile)
        _ = try sync.synchronize(changedPath: srcFile.path, fromView: false)
        XCTAssertFalse(FileManager.default.fileExists(atPath: viewFile.path))

        let n2 = Darwin.pread(openFD, &buf, buf.count, 0)
        XCTAssertEqual(Data(buf.prefix(max(0, n2))), v1)
    }

    func testFileToDirectoryAndDirectoryToFileTypeReplacements() throws {
        let (source, view) = try makeSourceAndView()
        let srcEntry = source.appendingPathComponent("entry")
        try Data("plain-file".utf8).write(to: srcEntry)

        try SharedView.build(source: source, root: view)
        var sync = try SharedViewSync(source: source, view: view)
        let viewEntry = view.appendingPathComponent("entry")
        XCTAssertEqual(try Data(contentsOf: viewEntry), Data("plain-file".utf8))

        // Replace regular file with a directory containing a nested file.
        try FileManager.default.removeItem(at: srcEntry)
        try FileManager.default.createDirectory(at: srcEntry, withIntermediateDirectories: true)
        try Data("nested-child".utf8).write(to: srcEntry.appendingPathComponent("child.txt"))

        _ = try sync.synchronize(
            event: FSEvent(
                path: source.path, flags: UInt32(kFSEventStreamEventFlagMustScanSubDirs), eventID: 1),
            fromView: false)
        var isDir: ObjCBool = false
        XCTAssertTrue(FileManager.default.fileExists(atPath: viewEntry.path, isDirectory: &isDir))
        XCTAssertTrue(isDir.boolValue)
        XCTAssertEqual(
            try Data(contentsOf: viewEntry.appendingPathComponent("child.txt")),
            Data("nested-child".utf8))

        // Replace directory back with a regular file.
        try FileManager.default.removeItem(at: srcEntry)
        try Data("back-to-file".utf8).write(to: srcEntry)
        _ = try sync.synchronize(
            event: FSEvent(
                path: source.path, flags: UInt32(kFSEventStreamEventFlagMustScanSubDirs), eventID: 2),
            fromView: false)
        isDir = false
        XCTAssertTrue(FileManager.default.fileExists(atPath: viewEntry.path, isDirectory: &isDir))
        XCTAssertFalse(isDir.boolValue)
        XCTAssertEqual(try Data(contentsOf: viewEntry), Data("back-to-file".utf8))
    }

    func testRapidRenameAndDeleteStormConvergesCleanly() throws {
        let (source, view) = try makeSourceAndView()
        try Data("seed".utf8).write(to: source.appendingPathComponent("seed.txt"))

        try SharedView.build(source: source, root: view)
        var sync = try SharedViewSync(source: source, view: view)

        let fm = FileManager.default
        for i in 0..<100 {
            let a = source.appendingPathComponent("storm-\(i).txt")
            let b = source.appendingPathComponent("storm-\(i)-renamed.txt")
            try Data("payload-\(i)".utf8).write(to: a)
            try fm.moveItem(at: a, to: b)
            if i % 3 == 0 {
                try fm.removeItem(at: b)
            } else {
                try Data("payload-\(i)-updated".utf8).write(to: b)
            }
        }

        _ = try sync.synchronize(
            event: FSEvent(
                path: source.path, flags: UInt32(kFSEventStreamEventFlagMustScanSubDirs), eventID: 3),
            fromView: false)

        let srcItems = try fm.contentsOfDirectory(atPath: source.path).sorted()
        let viewItems = try fm.contentsOfDirectory(atPath: view.path).sorted()
        XCTAssertEqual(srcItems, viewItems)
        XCTAssertFalse(viewItems.contains(where: { $0.hasPrefix(".micropod-sync-") || $0.contains(".clone-") }))
        for name in srcItems {
            XCTAssertEqual(
                try Data(contentsOf: source.appendingPathComponent(name)),
                try Data(contentsOf: view.appendingPathComponent(name)))
        }
    }

    func testDeterministicConflictResolutionPolicies() throws {
        // 1. sourceWins preserves source edit against concurrent view edit.
        do {
            let (source, view) = try makeSourceAndView()
            let srcFile = source.appendingPathComponent("conflict.txt")
            try Data("base".utf8).write(to: srcFile)
            try SharedView.build(source: source, root: view)
            var sync = try SharedViewSync(source: source, view: view, conflictPolicy: .sourceWins)
            let viewFile = view.appendingPathComponent("conflict.txt")

            try Data("source-edit".utf8).write(to: srcFile)
            try Data("view-edit".utf8).write(to: viewFile)

            let viewProp = try sync.synchronize(changedPath: viewFile.path, fromView: true)
            XCTAssertTrue(viewProp.isEmpty)
            XCTAssertEqual(sync.conflictsResolved, 1)
            XCTAssertEqual(try Data(contentsOf: srcFile), Data("source-edit".utf8))

            let srcProp = try sync.synchronize(changedPath: srcFile.path, fromView: false)
            XCTAssertEqual(srcProp, ["conflict.txt"])
            XCTAssertEqual(try Data(contentsOf: viewFile), Data("source-edit".utf8))
        }

        // 2. viewWins preserves view edit against concurrent source edit.
        do {
            let subRoot = root.appendingPathComponent("view-wins", isDirectory: true)
            let source = subRoot.appendingPathComponent("src", isDirectory: true)
            let view = subRoot.appendingPathComponent("view", isDirectory: true)
            try FileManager.default.createDirectory(at: source, withIntermediateDirectories: true)
            let srcFile = source.appendingPathComponent("conflict.txt")
            try Data("base".utf8).write(to: srcFile)
            try SharedView.build(source: source, root: view)
            var sync = try SharedViewSync(source: source, view: view, conflictPolicy: .viewWins)
            let viewFile = view.appendingPathComponent("conflict.txt")

            try Data("source-edit".utf8).write(to: srcFile)
            try Data("view-edit".utf8).write(to: viewFile)

            let srcProp = try sync.synchronize(changedPath: srcFile.path, fromView: false)
            XCTAssertTrue(srcProp.isEmpty)
            XCTAssertEqual(sync.conflictsResolved, 1)
            XCTAssertEqual(try Data(contentsOf: viewFile), Data("view-edit".utf8))

            let viewProp = try sync.synchronize(changedPath: viewFile.path, fromView: true)
            XCTAssertEqual(viewProp, ["conflict.txt"])
            XCTAssertEqual(try Data(contentsOf: srcFile), Data("view-edit".utf8))
        }

        // 3. Identical concurrent edits do not count as a conflict.
        do {
            let subRoot = root.appendingPathComponent("identical-edit", isDirectory: true)
            let source = subRoot.appendingPathComponent("src", isDirectory: true)
            let view = subRoot.appendingPathComponent("view", isDirectory: true)
            try FileManager.default.createDirectory(at: source, withIntermediateDirectories: true)
            let srcFile = source.appendingPathComponent("same.txt")
            try Data("base".utf8).write(to: srcFile)
            try SharedView.build(source: source, root: view)
            var sync = try SharedViewSync(source: source, view: view, conflictPolicy: .sourceWins)
            let viewFile = view.appendingPathComponent("same.txt")

            try Data("converged".utf8).write(to: srcFile)
            try Data("converged".utf8).write(to: viewFile)
            _ = try sync.synchronize(changedPath: viewFile.path, fromView: true)
            XCTAssertEqual(sync.conflictsResolved, 0)
            XCTAssertEqual(try Data(contentsOf: srcFile), Data("converged".utf8))
        }
    }

    func testCorruptChunkMaterialisationPreservesExistingTarget() throws {
        let storeRoot = root.appendingPathComponent("chunks", isDirectory: true)
        let store = try ChunkStore(root: storeRoot)
        let payload = Data((0..<8192).map { UInt8(($0 * 31) & 0xFF) })
        let hashes = try store.ingest(payload)
        XCTAssertEqual(hashes.count, 1)

        // Corrupt chunk payload bytes on disk (inside the body, not just a stream trailer).
        let chunkPath = storeRoot.appendingPathComponent(hashes[0].value)
        var raw = try Data(contentsOf: chunkPath)
        raw[min(raw.count - 1, max(8, raw.count / 2))] ^= 0xFF
        try raw.write(to: chunkPath)

        let targetDir = root.appendingPathComponent("targets", isDirectory: true)
        try FileManager.default.createDirectory(at: targetDir, withIntermediateDirectories: true)
        let target = targetDir.appendingPathComponent("important.bin")
        let previousBytes = Data("must-not-be-clobbered".utf8)
        try previousBytes.write(to: target)

        XCTAssertThrowsError(
            try store.materialise(.regularFile(hashes: hashes, expectedDigest: nil), into: target, durable: true))
        XCTAssertEqual(try Data(contentsOf: target), previousBytes)

        let remaining = try FileManager.default.contentsOfDirectory(atPath: targetDir.path)
        XCTAssertEqual(remaining, ["important.bin"])
    }

    // MARK: - #163 Typed Metadata Index, Generation Fencing & Large-Tree Rescan

    func testStaleGenerationFencingRejectsOutdatedEvent() throws {
        let (source, view) = try makeSourceAndView()
        let srcFile = source.appendingPathComponent("doc.txt")
        try Data("v1".utf8).write(to: srcFile)

        try SharedView.build(source: source, root: view)
        var sync = try SharedViewSync(source: source, view: view)
        let initialGeneration = sync.generation

        // Advance generation via a root rescan.
        try Data("v2-from-source".utf8).write(to: srcFile)
        _ = try sync.synchronize(
            event: FSEvent(
                path: source.path, flags: UInt32(kFSEventStreamEventFlagMustScanSubDirs), eventID: 10),
            fromView: false)
        XCTAssertGreaterThan(sync.generation, initialGeneration)

        // Simulate stale queued view event carrying the old generation.
        let viewFile = view.appendingPathComponent("doc.txt")
        try Data("stale-view-write".utf8).write(to: viewFile)
        let propagated = try sync.synchronize(
            event: FSEvent(path: viewFile.path, flags: 0, eventID: 11),
            fromView: true,
            expectedGeneration: initialGeneration)
        XCTAssertTrue(propagated.isEmpty)
        XCTAssertEqual(sync.staleGenerationsRejected, 1)
        XCTAssertEqual(try Data(contentsOf: srcFile), Data("v2-from-source".utf8))
    }

    func testLargeTreeIncrementalRescanSkipsUnchangedFiles() throws {
        let (source, view) = try makeSourceAndView()
        let dirCount = 20
        let filesPerDir = 100
        let totalFiles = dirCount * filesPerDir

        for d in 0..<dirCount {
            let dir = source.appendingPathComponent(String(format: "dir-%02d", d), isDirectory: true)
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
            for f in 0..<filesPerDir {
                let file = dir.appendingPathComponent(String(format: "file-%03d.txt", f))
                try Data("d\(d)-f\(f)".utf8).write(to: file)
            }
        }

        try SharedView.build(source: source, root: view)
        var sync = try SharedViewSync(source: source, view: view)
        XCTAssertEqual(sync.hashComputations, totalFiles)

        // 1. Edit 1 of 2,000 files on view and run a full root rescan -> must hash ONLY 1 file.
        let editedRel = "dir-10/file-042.txt"
        let viewEdited = view.appendingPathComponent(editedRel)
        let srcEdited = source.appendingPathComponent(editedRel)
        try Data("modified-one-of-2000".utf8).write(to: viewEdited)

        let hashesBeforeEdit = sync.hashComputations
        let prop1 = try sync.synchronize(
            event: FSEvent(
                path: view.path, flags: UInt32(kFSEventStreamEventFlagMustScanSubDirs), eventID: 20),
            fromView: true)
        XCTAssertEqual(prop1, [editedRel])
        XCTAssertEqual(sync.hashComputations - hashesBeforeEdit, 1)
        XCTAssertEqual(try Data(contentsOf: srcEdited), Data("modified-one-of-2000".utf8))

        // 2. Mode-only edit (chmod +x) on 1 of 2,000 files -> must hash ONLY 1 file and update mode.
        let chmodRel = "dir-03/file-007.txt"
        let viewChmod = view.appendingPathComponent(chmodRel)
        let srcChmod = source.appendingPathComponent(chmodRel)
        XCTAssertEqual(Darwin.chmod(viewChmod.path, 0o755), 0)

        let hashesBeforeChmod = sync.hashComputations
        let prop2 = try sync.synchronize(
            event: FSEvent(
                path: view.path, flags: UInt32(kFSEventStreamEventFlagMustScanSubDirs), eventID: 21),
            fromView: true)
        XCTAssertEqual(prop2, [chmodRel])
        XCTAssertEqual(sync.hashComputations - hashesBeforeChmod, 1)
        var st = stat()
        XCTAssertEqual(lstat(srcChmod.path, &st), 0)
        XCTAssertEqual(st.st_mode & 0o777, 0o755)

        // 3. Prime source stat index once, then edit 1 source file and run a full source rescan -> 1 hash.
        _ = try sync.synchronize(
            event: FSEvent(
                path: source.path, flags: UInt32(kFSEventStreamEventFlagMustScanSubDirs), eventID: 22),
            fromView: false)
        let srcTargetRel = "dir-19/file-099.txt"
        try Data("modified-from-source".utf8).write(to: source.appendingPathComponent(srcTargetRel))

        let hashesBeforeSourceEdit = sync.hashComputations
        let prop3 = try sync.synchronize(
            event: FSEvent(
                path: source.path, flags: UInt32(kFSEventStreamEventFlagMustScanSubDirs), eventID: 23),
            fromView: false)
        XCTAssertEqual(prop3, [srcTargetRel])
        XCTAssertEqual(sync.hashComputations - hashesBeforeSourceEdit, 1)
        XCTAssertEqual(
            try Data(contentsOf: view.appendingPathComponent(srcTargetRel)),
            Data("modified-from-source".utf8))
    }

    // MARK: - #166 Streaming Bounded Copy & Durable Write Path

    func testDurableStreamingCopyPreservesPermissionsTimestampsAndXattrs() throws {
        let src = root.appendingPathComponent("large-src.bin")
        let dst = root.appendingPathComponent("large-dst.bin")
        let payload = Data((0..<(1024 * 1024)).map { UInt8($0 & 0xFF) })
        try payload.write(to: src)

        XCTAssertEqual(Darwin.chmod(src.path, 0o751), 0)
        let xattrValue = Data("durable-xattr-value".utf8)
        let setResult = xattrValue.withUnsafeBytes { raw in
            setxattr(src.path, "com.micropod.test", raw.baseAddress, raw.count, 0, 0)
        }
        XCTAssertEqual(setResult, 0)

        let expectedMtime = Date(timeIntervalSince1970: 1_700_000_123)
        try FileManager.default.setAttributes([.modificationDate: expectedMtime], ofItemAtPath: src.path)

        try boundedMetadataPreservingCopy(from: src, to: dst, durable: true)

        XCTAssertEqual(try Data(contentsOf: dst), payload)
        var st = stat()
        XCTAssertEqual(lstat(dst.path, &st), 0)
        XCTAssertEqual(st.st_mode & 0o777, 0o751)
        XCTAssertEqual(st.st_mtimespec.tv_sec, 1_700_000_123)

        var readXattr = [UInt8](repeating: 0, count: 64)
        let xattrLen = getxattr(dst.path, "com.micropod.test", &readXattr, readXattr.count, 0, 0)
        XCTAssertEqual(Data(readXattr.prefix(max(0, xattrLen))), xattrValue)

        let dirItems = try FileManager.default.contentsOfDirectory(atPath: root.path)
        XCTAssertFalse(dirItems.contains(where: { $0.contains(".copy-") }))
    }

    func testDurableChunkMaterialiseAndTombstone() throws {
        let store = try ChunkStore(
            root: root.appendingPathComponent("durable-store", isDirectory: true),
            blockSize: 4096)
        let chunkA = Data(repeating: 0x11, count: 4096)
        let chunkB = Data(repeating: 0x22, count: 4096)
        let combined = chunkA + chunkB
        let hashes = try store.ingest(combined)
        XCTAssertEqual(hashes.count, 2)
        let combinedDigest = try ChunkHash.compute(combined)

        let target = root.appendingPathComponent("materialised.bin")
        try store.materialise(
            .regularFile(hashes: hashes, expectedDigest: combinedDigest),
            into: target,
            durable: true)
        XCTAssertEqual(try Data(contentsOf: target), combined)

        try store.materialise(.tombstone, into: target, durable: true)
        XCTAssertFalse(FileManager.default.fileExists(atPath: target.path))
    }

    // MARK: - #167 Per-Share Cache Policies & Capability Checks

    func testShareCachePolicyValidationAndConcurrentMixedMounts() async throws {
        let source = root.appendingPathComponent("policy-src", isDirectory: true)
        let daemonRoot = root.appendingPathComponent("daemon", isDirectory: true)
        try FileManager.default.createDirectory(at: source, withIntermediateDirectories: true)
        let srcFile = source.appendingPathComponent("config.txt")
        try Data("initial-v1".utf8).write(to: srcFile)

        let daemon = try SharedFSDaemon(cacheRoot: daemonRoot)

        // Capability check: writeThrough + readonly must be rejected.
        XCTAssertThrowsError(try ShareCachePolicy.writeThrough.validate(readonly: true))
        do {
            _ = try await daemon.mount(src: source, readonly: true, policy: .writeThrough)
            XCTFail("Expected writeThrough + readonly to be rejected")
        } catch let err as SharedFSError {
            XCTAssertTrue("\(err)".contains("writeThrough"))
        }

        // Mount same source concurrently under immutable, liveSynced, and writeThrough.
        let immutableMount = try await daemon.mount(src: source, readonly: true, policy: .immutable)
        let liveMount = try await daemon.mount(src: source, readonly: false, policy: .liveSynced)
        let wtMount = try await daemon.mount(src: source, readonly: false, policy: .writeThrough)

        XCTAssertEqual(immutableMount.cachePolicy, .immutable)
        XCTAssertTrue(immutableMount.readonly)
        XCTAssertEqual(liveMount.cachePolicy, .liveSynced)
        XCTAssertEqual(wtMount.cachePolicy, .writeThrough)

        let listed = try await daemon.list()
        XCTAssertEqual(listed.count, 3)
        let snapshot = try await daemon.cacheSnapshot()
        XCTAssertEqual(snapshot.activeMounts.count, 3)
        XCTAssertEqual(
            snapshot.activeMounts.first(where: { $0.id == immutableMount.id })?.cachePolicy,
            .immutable)

        // sync() back to source must be refused on immutable mounts.
        do {
            _ = try await daemon.sync(id: immutableMount.id)
            XCTFail("Expected sync on immutable mount to be refused")
        } catch let err as SharedFSError {
            XCTAssertTrue("\(err)".contains("immutable"))
        }

        // Mutate source: immutable snapshot stays frozen until explicit refresh().
        try Data("updated-v2".utf8).write(to: srcFile)
        let immutableFile = URL(fileURLWithPath: immutableMount.viewPath).appendingPathComponent("config.txt")
        XCTAssertEqual(try Data(contentsOf: immutableFile), Data("initial-v1".utf8))

        let refreshed = try await daemon.refresh(id: immutableMount.id)
        XCTAssertEqual(refreshed.cachePolicy, .immutable)
        XCTAssertEqual(try Data(contentsOf: immutableFile), Data("updated-v2".utf8))

        // Unmounting immutable mount does not disrupt sibling mounts.
        try await daemon.unmount(id: immutableMount.id)
        let liveInspect = try await daemon.inspect(id: liveMount.id)
        let wtInspect = try await daemon.inspect(id: wtMount.id)
        XCTAssertEqual(liveInspect.cachePolicy, .liveSynced)
        XCTAssertEqual(wtInspect.cachePolicy, .writeThrough)

        try await daemon.unmount(id: liveMount.id)
        try await daemon.unmount(id: wtMount.id)
    }

    func testMountInfoDictionaryRoundTripsCachePolicy() {
        let now = Date()
        let info = MountInfo(
            id: ViewID("v-policy"),
            src: "/tmp/src",
            viewPath: "/tmp/view",
            sizeBytes: 42,
            readonly: true,
            createdAt: now,
            cachePolicy: .immutable)
        let dict = info.toDictionary()
        XCTAssertEqual(dict["cachePolicy"] as? String, "immutable")
        let decoded = MountInfo(dictionary: dict)
        XCTAssertEqual(decoded.id, ViewID("v-policy"))
        XCTAssertEqual(decoded.cachePolicy, .immutable)
        XCTAssertTrue(decoded.readonly)
    }
}
