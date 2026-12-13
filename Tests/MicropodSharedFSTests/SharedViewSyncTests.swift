import CoreServices
import Darwin
import Foundation
import XCTest

@testable import MicropodSharedFS

final class SharedViewSyncTests: XCTestCase {
    private func fixture() throws -> (URL, URL, SharedViewSync) {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        let source = root.appendingPathComponent("source")
        let view = root.appendingPathComponent("view")
        try FileManager.default.createDirectory(at: source, withIntermediateDirectories: true)
        try "alpha".write(to: source.appendingPathComponent("a.txt"), atomically: true, encoding: .utf8)
        try SharedView.build(source: source, root: view)
        addTeardownBlock { try FileManager.default.removeItem(at: root) }
        return (source, view, try SharedViewSync(source: source, view: view))
    }

    func testDelayedInitialSourceEventPreservesNewViewWrite() throws {
        let (source, view, initial) = try fixture()
        var sync = initial
        try "container-write".write(to: view.appendingPathComponent("a.txt"), atomically: true, encoding: .utf8)
        XCTAssertEqual(try sync.synchronize(changedPath: source.path, fromView: false), [])
        XCTAssertEqual(try String(contentsOf: view.appendingPathComponent("a.txt"), encoding: .utf8), "container-write")
        XCTAssertEqual(try sync.synchronize(changedPath: view.path, fromView: true), ["a.txt"])
        XCTAssertEqual(
            try String(contentsOf: source.appendingPathComponent("a.txt"), encoding: .utf8), "container-write")
    }

    func testCopiedViewEchoCannotOverwriteNewerSourceWrite() throws {
        let (source, view, initial) = try fixture()
        var sync = initial
        try "host-first".write(to: source.appendingPathComponent("a.txt"), atomically: true, encoding: .utf8)
        _ = try sync.synchronize(changedPath: source.path, fromView: false)
        try "host-second".write(to: source.appendingPathComponent("a.txt"), atomically: true, encoding: .utf8)
        XCTAssertEqual(try sync.synchronize(changedPath: view.path, fromView: true), [])
        XCTAssertEqual(try String(contentsOf: source.appendingPathComponent("a.txt"), encoding: .utf8), "host-second")
        _ = try sync.synchronize(changedPath: source.path, fromView: false)
        XCTAssertEqual(try String(contentsOf: view.appendingPathComponent("a.txt"), encoding: .utf8), "host-second")
    }

    func testSourceWriteBetweenCloneAndWatcherRegistrationStillPropagates() throws {
        let (source, view, _) = try fixture()
        try "after-clone".write(to: source.appendingPathComponent("a.txt"), atomically: true, encoding: .utf8)
        var sync = try SharedViewSync(source: source, view: view)
        XCTAssertEqual(try sync.synchronize(changedPath: source.path, fromView: false), ["a.txt"])
        XCTAssertEqual(try String(contentsOf: view.appendingPathComponent("a.txt"), encoding: .utf8), "after-clone")
    }

    func testStagingNotificationCannotPublishAnUncommittedSnapshot() throws {
        let (source, view, initial) = try fixture()
        var sync = initial
        let staging = view.appendingPathComponent(".sharedfs-uncommitted")
        try "partial snapshot".write(to: staging, atomically: true, encoding: .utf8)
        XCTAssertEqual(try sync.synchronize(changedPath: staging.path, fromView: true), [])
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: source.appendingPathComponent(staging.lastPathComponent).path))
    }

    func testOldSourceDirectoryEventPreservesNewViewFileAndDeletionPropagates() throws {
        let (source, view, initial) = try fixture()
        var sync = initial
        try "new".write(to: view.appendingPathComponent("new.txt"), atomically: true, encoding: .utf8)
        try FileManager.default.removeItem(at: view.appendingPathComponent("a.txt"))
        _ = try sync.synchronize(changedPath: source.path, fromView: false)
        XCTAssertTrue(FileManager.default.fileExists(atPath: view.appendingPathComponent("new.txt").path))
        XCTAssertFalse(FileManager.default.fileExists(atPath: view.appendingPathComponent("a.txt").path))
        XCTAssertEqual(try sync.synchronize(changedPath: view.path, fromView: true), ["a.txt", "new.txt"])
        XCTAssertFalse(FileManager.default.fileExists(atPath: source.appendingPathComponent("a.txt").path))
        XCTAssertEqual(try String(contentsOf: source.appendingPathComponent("new.txt"), encoding: .utf8), "new")
    }

    func testNestedDirectoryEventIgnoresUnreadableSiblingAndPropagatesRenameInBothDirections() throws {
        try XCTSkipIf(geteuid() == 0, "Root can traverse mode-000 directories")
        let (source, view, initial) = try fixture()
        var sync = initial
        let fm = FileManager.default
        for (origin, destination, fromView) in [(source, view, false), (view, source, true)] {
            let folder = origin.appendingPathComponent("work")
            let peer = destination.appendingPathComponent("work")
            let sibling = fromView ? "work-view-only" : "work-source-only"
            let blocked = origin.appendingPathComponent(sibling)
            try fm.createDirectory(at: folder, withIntermediateDirectories: true)
            try fm.createDirectory(at: blocked, withIntermediateDirectories: true)
            try "outside this event".write(
                to: blocked.appendingPathComponent("external"), atomically: true, encoding: .utf8)
            try fm.setAttributes([.posixPermissions: 0], ofItemAtPath: blocked.path)
            defer { try? fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: blocked.path) }
            let first = fromView ? "two" : "one"
            let last = fromView ? "three" : "two"
            let old = folder.appendingPathComponent(first)
            let new = folder.appendingPathComponent(last)
            try "edited \(first)".write(to: old, atomically: true, encoding: .utf8)
            XCTAssertEqual(try sync.synchronize(changedPath: folder.path, fromView: fromView), ["work/" + first])
            try fm.moveItem(at: old, to: new)
            XCTAssertEqual(
                try sync.synchronize(changedPath: folder.path, fromView: fromView),
                ["work/" + first, "work/" + last].sorted())
            XCTAssertEqual(
                try String(contentsOf: peer.appendingPathComponent(last), encoding: .utf8), "edited \(first)")
            XCTAssertFalse(fm.fileExists(atPath: peer.appendingPathComponent(first).path))
            XCTAssertFalse(fm.fileExists(atPath: destination.appendingPathComponent(sibling + "/external").path))
        }
    }

    func testRemovedSubtreeDropsOnlyItsTrackedDescendantsAndCanBeRecreatedFromThePeer() throws {
        let (source, view, _) = try fixture()
        let fm = FileManager.default
        let nested = ["pkg/first", "pkg/deep/a", "pkg/deep/b"]
        let sibling = "pkg-old/first"
        for root in [source, view] {
            for name in nested + [sibling] {
                let file = root.appendingPathComponent(name)
                try fm.createDirectory(at: file.deletingLastPathComponent(), withIntermediateDirectories: true)
                try name.write(to: file, atomically: true, encoding: .utf8)
            }
        }
        var sync = try SharedViewSync(source: source, view: view)
        try fm.removeItem(at: source.appendingPathComponent("pkg"))
        XCTAssertEqual(
            try sync.synchronize(changedPath: source.appendingPathComponent("pkg").path, fromView: false),
            nested.sorted())
        for name in nested {
            XCTAssertFalse(fm.fileExists(atPath: view.appendingPathComponent(name).path))
        }
        XCTAssertFalse(fm.fileExists(atPath: view.appendingPathComponent("pkg").path))
        XCTAssertEqual(try String(contentsOf: view.appendingPathComponent(sibling), encoding: .utf8), sibling)
        XCTAssertEqual(
            try sync.synchronize(changedPath: source.appendingPathComponent("pkg").path, fromView: false), [])

        let fresh = "pkg/deep/recreated"
        let input = view.appendingPathComponent(fresh)
        try fm.createDirectory(at: input.deletingLastPathComponent(), withIntermediateDirectories: true)
        try "new content".write(to: input, atomically: true, encoding: .utf8)
        XCTAssertEqual(try sync.synchronize(changedPath: input.path, fromView: true), [fresh])
        XCTAssertEqual(try String(contentsOf: source.appendingPathComponent(fresh), encoding: .utf8), "new content")
        try fm.removeItem(at: view.appendingPathComponent("pkg"))
        XCTAssertEqual(
            try sync.synchronize(changedPath: view.appendingPathComponent("pkg").path, fromView: true), [fresh])
        XCTAssertFalse(fm.fileExists(atPath: source.appendingPathComponent(fresh).path))
        XCTAssertEqual(try String(contentsOf: source.appendingPathComponent(sibling), encoding: .utf8), sibling)
    }

    func testMetadataIndexSkipsRehashingUnchangedFiles() throws {
        let (source, view, initial) = try fixture()
        var sync = initial
        // First source scan caches source stat fingerprint for unchanged a.txt.
        XCTAssertEqual(try sync.synchronize(changedPath: source.path, fromView: false), [])
        let hashesAfterWarmup = sync.hashComputations

        // Repeated directory scans on both view and source must skip hashing
        // unchanged files completely.
        XCTAssertEqual(try sync.synchronize(changedPath: view.path, fromView: true), [])
        XCTAssertEqual(try sync.synchronize(changedPath: source.path, fromView: false), [])
        XCTAssertEqual(sync.hashComputations, hashesAfterWarmup)

        // Mutating one file only hashes that single changed file.
        try "updated".write(to: view.appendingPathComponent("a.txt"), atomically: true, encoding: .utf8)
        XCTAssertEqual(try sync.synchronize(changedPath: view.path, fromView: true), ["a.txt"])
        XCTAssertEqual(sync.hashComputations, hashesAfterWarmup + 1)
    }

    func testModeOnlyChmodChangePropagatesWithoutContentDiff() throws {
        let (source, view, initial) = try fixture()
        var sync = initial
        let viewScript = view.appendingPathComponent("run.sh")
        let srcScript = source.appendingPathComponent("run.sh")
        try "#!/bin/sh\necho ok\n".write(to: viewScript, atomically: true, encoding: .utf8)
        XCTAssertEqual(chmod(viewScript.path, 0o644), 0)
        XCTAssertEqual(try sync.synchronize(changedPath: viewScript.path, fromView: true), ["run.sh"])

        let genBefore = sync.generation
        XCTAssertEqual(chmod(viewScript.path, 0o755), 0)
        XCTAssertEqual(try sync.synchronize(changedPath: viewScript.path, fromView: true), ["run.sh"])
        XCTAssertGreaterThan(sync.generation, genBefore)

        var st = stat()
        XCTAssertEqual(lstat(srcScript.path, &st), 0)
        XCTAssertEqual(st.st_mode & 0o777, 0o755)
    }

    func testDotfilesSymlinksAndEmptyDirectoriesPropagateWhileNoiseIsIgnored() throws {
        let (source, view, initial) = try fixture()
        var sync = initial
        let fm = FileManager.default

        // Legitimate dotfiles & nested dot-directories must propagate.
        try "SECRET=1\n".write(to: source.appendingPathComponent(".env"), atomically: true, encoding: .utf8)
        try fm.createDirectory(
            at: source.appendingPathComponent(".github/workflows"), withIntermediateDirectories: true)
        try "name: ci\n".write(
            to: source.appendingPathComponent(".github/workflows/ci.yml"), atomically: true, encoding: .utf8)

        // Relative and dangling symlinks must propagate as symlinks without dereferencing.
        try fm.createSymbolicLink(
            atPath: source.appendingPathComponent("link-a").path, withDestinationPath: "a.txt")
        try fm.createSymbolicLink(
            atPath: source.appendingPathComponent("dangling-link").path,
            withDestinationPath: "/nonexistent/micropod-target")

        // Empty directory must propagate.
        try fm.createDirectory(at: source.appendingPathComponent("empty-dir"), withIntermediateDirectories: true)

        // macOS / internal noise must be ignored.
        try "noise".write(to: source.appendingPathComponent(".DS_Store"), atomically: true, encoding: .utf8)
        try "noise".write(to: source.appendingPathComponent("._a.txt"), atomically: true, encoding: .utf8)

        let propagated = try sync.synchronize(changedPath: source.path, fromView: false)
        XCTAssertEqual(
            propagated,
            [".env", ".github/workflows/ci.yml", "dangling-link", "empty-dir", "link-a"])

        XCTAssertEqual(try String(contentsOf: view.appendingPathComponent(".env"), encoding: .utf8), "SECRET=1\n")
        XCTAssertEqual(
            try String(contentsOf: view.appendingPathComponent(".github/workflows/ci.yml"), encoding: .utf8),
            "name: ci\n")
        XCTAssertEqual(
            try fm.destinationOfSymbolicLink(atPath: view.appendingPathComponent("link-a").path), "a.txt")
        XCTAssertEqual(
            try fm.destinationOfSymbolicLink(atPath: view.appendingPathComponent("dangling-link").path),
            "/nonexistent/micropod-target")
        var isDir: ObjCBool = false
        XCTAssertTrue(fm.fileExists(atPath: view.appendingPathComponent("empty-dir").path, isDirectory: &isDir))
        XCTAssertTrue(isDir.boolValue)
        XCTAssertFalse(fm.fileExists(atPath: view.appendingPathComponent(".DS_Store").path))
        XCTAssertFalse(fm.fileExists(atPath: view.appendingPathComponent("._a.txt").path))

        // Deleting symlink and empty directory propagates removal cleanly.
        try fm.removeItem(at: source.appendingPathComponent("dangling-link"))
        try fm.removeItem(at: source.appendingPathComponent("empty-dir"))
        XCTAssertEqual(
            try sync.synchronize(changedPath: source.path, fromView: false),
            ["dangling-link", "empty-dir"])
        XCTAssertFalse(fm.fileExists(atPath: view.appendingPathComponent("empty-dir").path))
        var st = stat()
        XCTAssertNotEqual(lstat(view.appendingPathComponent("dangling-link").path, &st), 0)
    }

    func testRescanAndDroppedFlagsTriggerBoundedAndRootRescans() throws {
        let (source, view, initial) = try fixture()
        var sync = initial
        let fm = FileManager.default

        // Subtree rescan flag (MustScanSubDirs) reconciles nested directory write.
        let nestedDir = source.appendingPathComponent("sub")
        try fm.createDirectory(at: nestedDir, withIntermediateDirectories: true)
        try "nested".write(to: nestedDir.appendingPathComponent("item.txt"), atomically: true, encoding: .utf8)
        let subtreeEvent = FSEvent(
            path: nestedDir.path,
            flags: FSEventStreamEventFlags(kFSEventStreamEventFlagMustScanSubDirs),
            eventID: 42)
        XCTAssertTrue(subtreeEvent.requiresSubtreeRescan)
        XCTAssertFalse(subtreeEvent.requiresRootRescan)
        XCTAssertEqual(try sync.synchronize(event: subtreeEvent, fromView: false), ["sub/item.txt"])
        XCTAssertEqual(sync.rescanCount, 1)

        // Dropped/RootChanged flags force a full root rescan even when event path is nested.
        try "after-drop".write(to: view.appendingPathComponent("recovered.txt"), atomically: true, encoding: .utf8)
        let droppedEvent = FSEvent(
            path: view.appendingPathComponent("sub").path,
            flags: FSEventStreamEventFlags(kFSEventStreamEventFlagUserDropped),
            eventID: 99)
        XCTAssertTrue(droppedEvent.isDropped)
        XCTAssertTrue(droppedEvent.requiresRootRescan)
        XCTAssertEqual(try sync.synchronize(event: droppedEvent, fromView: true), ["recovered.txt"])
        XCTAssertEqual(sync.rescanCount, 2)
        XCTAssertEqual(
            try String(contentsOf: source.appendingPathComponent("recovered.txt"), encoding: .utf8),
            "after-drop")

        let rootChanged = FSEvent(
            path: source.path,
            flags: FSEventStreamEventFlags(kFSEventStreamEventFlagRootChanged),
            eventID: 100)
        XCTAssertTrue(rootChanged.isRootChanged)
        XCTAssertTrue(rootChanged.requiresRootRescan)
    }

    func testUnicodeNamesXattrsAndRenameStormPropagateCorrectly() throws {
        let (source, view, initial) = try fixture()
        var sync = initial
        let fm = FileManager.default

        let unicodeName = "café-日本語.txt"
        let srcUnicode = source.appendingPathComponent(unicodeName)
        try "hello-unicode".write(to: srcUnicode, atomically: true, encoding: .utf8)
        let attrName = "com.micropod.test.tag"
        let attrValue = Array("v1".utf8)
        XCTAssertEqual(setxattr(srcUnicode.path, attrName, attrValue, attrValue.count, 0, 0), 0)

        XCTAssertEqual(try sync.synchronize(changedPath: srcUnicode.path, fromView: false), [unicodeName])
        let viewUnicode = view.appendingPathComponent(unicodeName)
        XCTAssertEqual(try String(contentsOf: viewUnicode, encoding: .utf8), "hello-unicode")

        var readBuf = [UInt8](repeating: 0, count: 16)
        let readLen = getxattr(viewUnicode.path, attrName, &readBuf, readBuf.count, 0, 0)
        XCTAssertEqual(readLen, attrValue.count)
        XCTAssertEqual(Array(readBuf.prefix(max(0, readLen))), attrValue)

        // Rename/replace/unlink storm from view -> source and back.
        let stormDir = view.appendingPathComponent("storm")
        try fm.createDirectory(at: stormDir, withIntermediateDirectories: true)
        for i in 0..<8 {
            let f = stormDir.appendingPathComponent("f\(i).txt")
            try "gen0-\(i)".write(to: f, atomically: true, encoding: .utf8)
        }
        _ = try sync.synchronize(changedPath: stormDir.path, fromView: true)

        try fm.moveItem(
            at: stormDir.appendingPathComponent("f0.txt"),
            to: stormDir.appendingPathComponent("f0-renamed.txt"))
        try fm.removeItem(at: stormDir.appendingPathComponent("f1.txt"))
        try "gen1-2".write(
            to: stormDir.appendingPathComponent("f2.txt"), atomically: true, encoding: .utf8)
        let stormPropagated = try sync.synchronize(changedPath: stormDir.path, fromView: true)
        XCTAssertEqual(
            stormPropagated,
            ["storm/f0-renamed.txt", "storm/f0.txt", "storm/f1.txt", "storm/f2.txt"])
        XCTAssertFalse(fm.fileExists(atPath: source.appendingPathComponent("storm/f0.txt").path))
        XCTAssertFalse(fm.fileExists(atPath: source.appendingPathComponent("storm/f1.txt").path))
        XCTAssertEqual(
            try String(contentsOf: source.appendingPathComponent("storm/f0-renamed.txt"), encoding: .utf8),
            "gen0-0")
        XCTAssertEqual(
            try String(contentsOf: source.appendingPathComponent("storm/f2.txt"), encoding: .utf8),
            "gen1-2")
    }

    func testIndexedSingleFileEditAvoidsHashingUnrelatedFilesAtScale() throws {
        let (source, view, _) = try fixture()
        let fm = FileManager.default
        let fileCount = 500
        for root in [source, view] {
            let dir = root.appendingPathComponent("tree")
            try fm.createDirectory(at: dir, withIntermediateDirectories: true)
            for i in 0..<fileCount {
                try "payload-\(i)".write(
                    to: dir.appendingPathComponent("item-\(i).txt"), atomically: false, encoding: .utf8)
            }
        }

        var sync = try SharedViewSync(source: source, view: view)
        // Warm up source side stat index once.
        XCTAssertEqual(try sync.synchronize(changedPath: source.path, fromView: false), [])
        let hashesBeforeEdit = sync.hashComputations

        // Edit exactly one file and trigger a full-tree scan on source.
        let edited = source.appendingPathComponent("tree/item-250.txt")
        try "updated-250".write(to: edited, atomically: true, encoding: .utf8)
        XCTAssertEqual(try sync.synchronize(changedPath: source.path, fromView: false), ["tree/item-250.txt"])
        // Only the 1 modified file was hashed (not the other 499 unchanged files).
        XCTAssertEqual(sync.hashComputations - hashesBeforeEdit, 1)
        XCTAssertEqual(
            try String(contentsOf: view.appendingPathComponent("tree/item-250.txt"), encoding: .utf8),
            "updated-250")
    }
}
