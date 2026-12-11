import CPtyShim
import Darwin
import Foundation
import XCTest

@testable import MicropodCore
@testable import MicropodRuntimeHostKit

/// `RuntimeHost` laid out in a temporary directory: nothing here reaches the
/// real `/Library/Application Support/Micropod`.
private struct StorageFixture {
    let root: URL
    let outside: URL

    init() throws {
        let base = FileManager.default.temporaryDirectory.appendingPathComponent("rhp-" + UUID().uuidString)
        root = base.appendingPathComponent("RuntimeHost")
        outside = base.appendingPathComponent("outside")
        for directory in ["apple/versions", "apple/staging", "apple/packages", "tools", "components"] {
            try FileManager.default.createDirectory(
                at: root.appendingPathComponent(directory), withIntermediateDirectories: true)
        }
        try FileManager.default.createDirectory(at: outside, withIntermediateDirectories: true)
        try Data("keep me".utf8).write(to: outside.appendingPathComponent("sentinel"))
    }

    func remove() { try? FileManager.default.removeItem(at: root.deletingLastPathComponent()) }

    static func selection() -> ManagedRuntimeLocation.Selection {
        .init(
            version: AppleRuntimeRelease.supported.version,
            packageSHA256: AppleRuntimeRelease.supported.packageSHA256, incarnation: UUID())
    }

    @discardableResult
    func version(_ selection: ManagedRuntimeLocation.Selection, bytes: Int = 8192) throws -> URL {
        let directory = root.appendingPathComponent("apple/versions/" + selection.directoryName)
        try FileManager.default.createDirectory(
            at: directory.appendingPathComponent("bin"), withIntermediateDirectories: true)
        try Data(repeating: 7, count: bytes).write(to: directory.appendingPathComponent("bin/container"))
        try Data("{}".utf8).write(to: directory.appendingPathComponent("micropod-receipt.json"))
        return directory
    }

    @discardableResult
    func tool(_ name: String) throws -> URL {
        let directory = root.appendingPathComponent("tools/" + name)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        try Data(repeating: 1, count: 4096).write(to: directory.appendingPathComponent("MicropodRuntimeHost"))
        return directory
    }

    func exists(_ relative: String) -> Bool {
        var info = stat()
        return lstat(root.appendingPathComponent(relative).path, &info) == 0
    }

    func names(_ relative: String) throws -> Set<String> {
        Set(try FileManager.default.contentsOfDirectory(atPath: root.appendingPathComponent(relative).path))
    }
}

private let digestA = String(repeating: "a", count: 64)
private let digestB = String(repeating: "b", count: 64)
private let digestC = String(repeating: "c", count: 64)

final class RuntimeHostPrunerTests: XCTestCase {
    func testNamesAreRecognisedOnlyInTheShapesTheRuntimeWrites() {
        let selection = StorageFixture.selection()
        XCTAssertTrue(RuntimeHostStorage.isVersionDirectoryName(selection.directoryName))
        XCTAssertTrue(
            RuntimeHostStorage.isVersionDirectoryName(
                ManagedRuntimeLocation.Selection(
                    version: "1.5.0", packageSHA256: digestA, incarnation: nil
                ).directoryName))
        for name in [
            "1.5.0", "1.5.0-" + digestA.uppercased(), "-" + digestA, ".1.5.0-" + digestA, "1.5.0-" + digestA + "-x",
            "1.5.0-" + String(repeating: "a", count: 63), "1.5.0/x-" + digestA,
        ] {
            XCTAssertFalse(RuntimeHostStorage.isVersionDirectoryName(name), name)
        }
        XCTAssertTrue(RuntimeHostStorage.isToolDirectoryName(digestA))
        XCTAssertTrue(RuntimeHostStorage.isToolDirectoryName(digestA + "-" + digestB))
        for name in [digestA + "-", digestA + "-" + digestB + "-" + digestC, "x", digestA.uppercased()] {
            XCTAssertFalse(RuntimeHostStorage.isToolDirectoryName(name), name)
        }
        XCTAssertTrue(RuntimeHostStorage.isTemporaryToolName(".api-" + UUID().uuidString))
        XCTAssertTrue(RuntimeHostStorage.isTemporaryToolName(".worker-" + UUID().uuidString))
        XCTAssertFalse(RuntimeHostStorage.isTemporaryToolName(".api-nope"))
        XCTAssertFalse(RuntimeHostStorage.isTemporaryToolName(".other-" + UUID().uuidString))
    }

    func testPruneRemovesOnlyWhatNoRecordKeeps() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let serving = StorageFixture.selection()
        let pending = StorageFixture.selection()
        let rollback = StorageFixture.selection()
        let abandoned = (0..<3).map { _ in StorageFixture.selection() }
        for selection in [serving, pending, rollback] + abandoned { try fixture.version(selection) }
        try fixture.tool(digestA)  // worker
        try fixture.tool(digestB + "-" + digestC)  // dedicated API and guest tool
        try fixture.tool(digestC)  // an old worker
        let temporary = ".api-" + UUID().uuidString
        try Data("partial".utf8).write(to: fixture.root.appendingPathComponent("tools/" + temporary))
        let staged = UUID().uuidString
        try FileManager.default.createDirectory(
            at: fixture.root.appendingPathComponent("apple/staging/\(staged)/payload"),
            withIntermediateDirectories: true)
        try Data("pkg".utf8).write(to: fixture.root.appendingPathComponent("apple/packages/" + digestA + ".pkg"))
        try Data("x".utf8).write(to: fixture.root.appendingPathComponent("apple/versions/notes.txt"))
        try Data("x".utf8).write(to: fixture.root.appendingPathComponent("components/history.json"))

        var references = RuntimeHostReferences()
        references.keep(serving, for: "serving")
        references.keep(pending, for: "staged for the next restart")
        references.keep(rollback, for: "rollback")
        references.keepTool(digestA, for: "worker")
        references.keepTool(digestB + "-" + digestC, for: "dedicated API")
        let pruner = RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in [] })

        let preview = pruner.report(references: references)
        XCTAssertTrue(preview.complete)
        XCTAssertEqual(
            Set(preview.items.filter(\.reclaimable).map(\.name)),
            Set(abandoned.map(\.directoryName) + [digestC, temporary, staged]))
        XCTAssertGreaterThan(preview.reclaimableBytes, 0)
        XCTAssertEqual(try fixture.names("apple/versions").count, 7, "A report removes nothing")

        let report = try pruner.prune(references: references, uids: [getuid()])
        XCTAssertEqual(
            Set(report.removed?.map(\.name) ?? []), Set(abandoned.map(\.directoryName) + [digestC, temporary, staged]))
        XCTAssertEqual(report.removedBytes, preview.reclaimableBytes)
        XCTAssertEqual(report.reclaimableBytes, 0)
        XCTAssertNil(report.note)
        XCTAssertEqual(
            try fixture.names("apple/versions"),
            [serving.directoryName, pending.directoryName, rollback.directoryName, "notes.txt"])
        XCTAssertEqual(try fixture.names("tools"), [digestA, digestB + "-" + digestC])
        XCTAssertEqual(try fixture.names("apple/staging"), [])
        XCTAssertEqual(try fixture.names("apple/packages"), [digestA + ".pkg"], "The offline repair cache stays")
        XCTAssertTrue(fixture.exists("components/history.json"), "Component history is the update's to prune")
        let kept = Dictionary(uniqueKeysWithValues: report.items.map { ($0.name, $0.keptFor) })
        XCTAssertEqual(kept[serving.directoryName], ["serving"])
        XCTAssertEqual(kept[rollback.directoryName], ["rollback"])
        XCTAssertEqual(kept["notes.txt"], ["unrecognized"])

        // Nothing left to do: the process list is not even consulted.
        let idle = RuntimeHostPruner(
            root: fixture.root,
            liveExecutables: { _ in
                XCTFail("Listed processes with nothing to remove")
                return []
            })
        XCTAssertEqual(try idle.prune(references: references, uids: [getuid()]).removed, [])
    }

    func testPruneNeverFollowsALink() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let abandoned = StorageFixture.selection()
        let directory = try fixture.version(abandoned)
        try FileManager.default.createSymbolicLink(
            at: directory.appendingPathComponent("bin/escape"), withDestinationURL: fixture.outside)
        // A version-shaped name that is a link: not a directory, so not removed.
        let linked = StorageFixture.selection()
        try FileManager.default.createSymbolicLink(
            at: fixture.root.appendingPathComponent("apple/versions/" + linked.directoryName),
            withDestinationURL: fixture.outside)
        // A link left in staging is unlinked as itself.
        try FileManager.default.createSymbolicLink(
            at: fixture.root.appendingPathComponent("apple/staging/link"), withDestinationURL: fixture.outside)

        let report = try RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in [] })
            .prune(references: RuntimeHostReferences(), uids: [])
        XCTAssertEqual(Set(report.removed?.map(\.name) ?? []), [abandoned.directoryName, "link"])
        XCTAssertEqual(try fixture.names("apple/versions"), [linked.directoryName])
        XCTAssertEqual(try fixture.names("apple/staging"), [])
        XCTAssertEqual(
            try String(contentsOf: fixture.outside.appendingPathComponent("sentinel"), encoding: .utf8), "keep me")
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: fixture.outside.path), ["sentinel"])
        XCTAssertEqual(
            report.items.first { $0.name == linked.directoryName }?.kind,
            IsolatedRuntimeStorageReport.Kind.unrecognized)
    }

    func testWhatALiveProcessRunsFromIsKeptAndAnUnknownProcessListRemovesNothing() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let running = StorageFixture.selection()
        let abandoned = StorageFixture.selection()
        let runningDirectory = try fixture.version(running)
        try fixture.version(abandoned)
        let runningTool = try fixture.tool(digestA)
        let paths = [
            runningDirectory.appendingPathComponent("bin/container").path,
            runningTool.appendingPathComponent("MicropodRuntimeHost").path, "/usr/bin/true",
        ]
        let report = try RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in .init(paths: paths) })
            .prune(references: RuntimeHostReferences(), uids: [getuid()])
        XCTAssertEqual(report.removed?.map(\.name), [abandoned.directoryName])
        XCTAssertEqual(try fixture.names("apple/versions"), [running.directoryName])
        XCTAssertEqual(try fixture.names("tools"), [digestA])
        XCTAssertEqual(
            report.items.first { $0.name == running.directoryName }?.keptFor, ["running process"])

        try fixture.version(abandoned)
        let unknown = RuntimeHostPruner(
            root: fixture.root, liveExecutables: { _ in throw MicropodError.message("unlistable") })
        XCTAssertThrowsError(try unknown.prune(references: RuntimeHostReferences(), uids: [getuid()]))
        XCTAssertTrue(fixture.exists("apple/versions/" + abandoned.directoryName))
    }

    func testUnknownRecordsKeepEverything() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        try fixture.version(StorageFixture.selection())
        var references = RuntimeHostReferences()
        references.keepEverything(for: "unreadable")
        let report = try RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in [] })
            .prune(references: references, uids: [])
        XCTAssertEqual(report.removed, [])
        XCTAssertEqual(report.reclaimableBytes, 0)
        XCTAssertEqual(report.note, "unreadable")
        XCTAssertEqual(report.items.first?.keptFor, ["records unreadable"])
        XCTAssertEqual(try fixture.names("apple/versions").count, 1)
    }

    func testAnOpenDirectoryIsNotPrunedFrom() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let abandoned = StorageFixture.selection()
        try fixture.version(abandoned)
        let versions = fixture.root.appendingPathComponent("apple/versions")
        try FileManager.default.setAttributes([.posixPermissions: 0o777], ofItemAtPath: versions.path)
        let report = try RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in [] })
            .prune(references: RuntimeHostReferences(), uids: [])
        XCTAssertEqual(report.removed, [])
        XCTAssertNotNil(report.note)
        XCTAssertEqual(report.failed?.map(\.name), [abandoned.directoryName])
        XCTAssertTrue(fixture.exists("apple/versions/" + abandoned.directoryName))
    }

    // MARK: The real process lister

    /// Starts an ad-hoc signed copy of /bin/sleep at `executable`; it is
    /// ended at teardown. macOS 26.5.2 kills a plain copy of /bin/sleep at
    /// launch (SIGKILL), which 26.5.1 runs; a copy signed ad hoc runs on both.
    private func sleeper(at executable: URL) throws -> Process {
        try FileManager.default.copyItem(at: URL(fileURLWithPath: "/bin/sleep"), to: executable)
        let sign = Process()
        sign.executableURL = URL(fileURLWithPath: "/usr/bin/codesign")
        sign.arguments = ["--sign", "-", "--force", executable.path]
        sign.standardOutput = FileHandle.nullDevice
        sign.standardError = FileHandle.nullDevice
        try sign.run()
        sign.waitUntilExit()
        XCTAssertEqual(sign.terminationStatus, 0, "codesign --sign - \(executable.path)")
        let process = Process()
        process.executableURL = executable
        // Outlives any test under load; teardown ends it.
        process.arguments = ["3600"]
        // posix_spawn returns once the child runs the new image.
        try process.run()
        addTeardownBlock {
            process.terminate()
            process.waitUntilExit()
        }
        return process
    }

    // proc_pidpath cannot name an executable deleted (or replaced, as an app
    // updated in place) while it runs; on a long-running Mac some always
    // are. Such a process used to make every prune remove nothing.
    func testTheRealProcessListerPlacesAProcessWhoseExecutableWasDeleted() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let copy = fixture.outside.appendingPathComponent("sleep")
        let process = try sleeper(at: copy)
        var info = stat()
        XCTAssertEqual(lstat(copy.path, &info), 0)
        let identity = RuntimeFileIdentity(device: UInt32(bitPattern: info.st_dev), inode: UInt64(info.st_ino))
        try FileManager.default.removeItem(at: copy)
        var buffer = [CChar](repeating: 0, count: 4096)
        XCTAssertEqual(
            micropod_process_path(process.processIdentifier, &buffer, Int32(buffer.count)), -1,
            "The kernel can no longer name the executable")

        let use = try RuntimeHostPruner.processExecutables([getuid()])
        XCTAssertTrue(use.files.contains(identity), "It is placed by the file it still maps")
        XCTAssertTrue(use.paths.contains { $0.hasSuffix("/outside/sleep") }, "Its start path is kept as a hint")

        let abandoned = StorageFixture.selection()
        try fixture.version(abandoned)
        let report = try RuntimeHostPruner(root: fixture.root).prune(
            references: RuntimeHostReferences(), uids: [getuid()])
        XCTAssertEqual(report.removed?.map(\.name), [abandoned.directoryName])
        XCTAssertNil(report.incomplete)
        XCTAssertTrue(process.isRunning)
    }

    func testTheRealProcessListerKeepsTheCopyALiveProcessRunsFrom() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let running = StorageFixture.selection()
        let abandoned = StorageFixture.selection()
        let directory = try fixture.version(running)
        try fixture.version(abandoned)
        let process = try sleeper(at: directory.appendingPathComponent("bin/sleep"))
        // The kernel names it /private/var/…; the fixture lives at /var/….
        let pruner = RuntimeHostPruner(root: fixture.root)

        let preview = pruner.report(references: RuntimeHostReferences(), uids: [getuid()])
        XCTAssertEqual(preview.items.filter(\.reclaimable).map(\.name), [abandoned.directoryName])
        let report = try pruner.prune(references: RuntimeHostReferences(), uids: [getuid()])
        XCTAssertEqual(report.removed?.map(\.name), [abandoned.directoryName], report.note ?? "")
        XCTAssertEqual(report.items.first { $0.name == running.directoryName }?.keptFor, ["running process"])
        XCTAssertTrue(fixture.exists("apple/versions/\(running.directoryName)/bin/sleep"))
        XCTAssertTrue(process.isRunning)
    }

    /// Placed by inode, a process keeps the item holding a file it maps,
    /// whatever path (if any) the kernel gives that file.
    func testAFileALiveProcessMapsKeepsTheItemHoldingIt() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let mapped = StorageFixture.selection()
        let abandoned = StorageFixture.selection()
        let directory = try fixture.version(mapped)
        try fixture.version(abandoned)
        let tool = try fixture.tool(digestA)
        var info = stat()
        XCTAssertEqual(lstat(directory.appendingPathComponent("bin/container").path, &info), 0)
        var toolInfo = stat()
        XCTAssertEqual(lstat(tool.appendingPathComponent("MicropodRuntimeHost").path, &toolInfo), 0)
        let files: Set = [RuntimeFileIdentity(info), RuntimeFileIdentity(toolInfo)]
        let pruner = RuntimeHostPruner(
            root: fixture.root, liveExecutables: { _ in .init(paths: ["/usr/bin/true"], files: files) })
        let preview = pruner.report(references: RuntimeHostReferences(), uids: [getuid()])
        let report = try pruner.prune(references: RuntimeHostReferences(), uids: [getuid()])
        XCTAssertEqual(report.removed?.map(\.name), [abandoned.directoryName])
        XCTAssertEqual(report.removed?.map(\.name), preview.items.filter(\.reclaimable).map(\.name))
        XCTAssertEqual(report.items.first { $0.name == mapped.directoryName }?.keptFor, ["running process"])
        XCTAssertEqual(report.items.first { $0.name == digestA }?.keptFor, ["running process"])
    }

    /// A dry run is the prune's own decision: an unknown process list or an
    /// operation in flight makes nothing reclaimable.
    func testADryRunReclaimsNothingAPruneWouldNotRemove() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let abandoned = StorageFixture.selection()
        try fixture.version(abandoned)
        let unknown = RuntimeHostPruner(
            root: fixture.root, liveExecutables: { _ in throw MicropodError.message("process 7 is unplaceable") })
        let unplaced = unknown.report(references: RuntimeHostReferences(), uids: [getuid()])
        XCTAssertEqual(unplaced.reclaimableBytes, 0)
        XCTAssertEqual(unplaced.items.first?.keptFor, ["process unidentified"])
        XCTAssertTrue(unplaced.note?.contains("process 7") == true, unplaced.note ?? "")

        let idle = RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in [] })
        let waiting = idle.report(
            references: RuntimeHostReferences(), uids: [], blocked: ("operation in progress", "an update is staging"))
        XCTAssertEqual(waiting.reclaimableBytes, 0)
        XCTAssertEqual(waiting.items.first?.keptFor, ["operation in progress"])
        XCTAssertEqual(waiting.note, "Pruning waits: an update is staging")
        XCTAssertGreaterThan(idle.report(references: RuntimeHostReferences(), uids: []).reclaimableBytes, 0)
    }

    // MARK: Links, failures, interruption

    func testASymlinkedVersionsDirectoryIsNeitherListedNorPrunedThrough() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let elsewhere = fixture.outside.appendingPathComponent("versions")
        let target = StorageFixture.selection()
        let copy = elsewhere.appendingPathComponent(target.directoryName + "/bin/container")
        try FileManager.default.createDirectory(
            at: copy.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data("x".utf8).write(to: copy)
        let versions = fixture.root.appendingPathComponent("apple/versions")
        try FileManager.default.removeItem(at: versions)
        try FileManager.default.createSymbolicLink(at: versions, withDestinationURL: elsewhere)

        let report = try RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in [] })
            .prune(references: RuntimeHostReferences(), uids: [])
        XCTAssertEqual(report.removed, [])
        XCTAssertFalse(report.complete, "An area that is not a real directory is reported as unread")
        XCTAssertFalse(report.items.contains { $0.name == target.directoryName })
        XCTAssertTrue(FileManager.default.fileExists(atPath: copy.path))
        XCTAssertThrowsError(try RuntimeHostPruner.requireProtected(versions, under: fixture.root))

        // Nor through a linked parent: `apple` itself a link.
        try FileManager.default.removeItem(at: versions)
        let apple = fixture.root.appendingPathComponent("apple")
        let otherApple = fixture.outside.appendingPathComponent("apple")
        try FileManager.default.moveItem(at: apple, to: otherApple)
        try FileManager.default.createDirectory(
            at: otherApple.appendingPathComponent("versions"), withIntermediateDirectories: true)
        try FileManager.default.moveItem(
            at: elsewhere.appendingPathComponent(target.directoryName),
            to: otherApple.appendingPathComponent("versions/" + target.directoryName))
        try FileManager.default.createSymbolicLink(at: apple, withDestinationURL: otherApple)
        let throughParent = try RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in [] })
            .prune(references: RuntimeHostReferences(), uids: [])
        XCTAssertEqual(throughParent.removed, [])
        XCTAssertEqual(throughParent.failed?.map(\.name), [target.directoryName])
        XCTAssertTrue(
            FileManager.default.fileExists(
                atPath: otherApple.appendingPathComponent("versions/\(target.directoryName)/bin/container").path))
    }

    func testAnItemThatCannotBeRemovedIsNamedAndTheRestStillGo() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let deep = StorageFixture.selection()
        let other = StorageFixture.selection()
        var nested = try fixture.version(deep)
        try fixture.version(other)
        for _ in 0...RuntimeSecureCopy.maximumRemovalDepth { nested.appendPathComponent("d") }
        try FileManager.default.createDirectory(at: nested, withIntermediateDirectories: true)

        let report = try RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in [] })
            .prune(references: RuntimeHostReferences(), uids: [])
        XCTAssertEqual(report.removed?.map(\.name), [other.directoryName])
        XCTAssertEqual(report.failed?.map(\.name), [deep.directoryName])
        XCTAssertTrue(report.note?.hasPrefix("Could not remove 1 item(s)") == true, report.note ?? "")
        XCTAssertNil(report.incomplete)
    }

    func testACancelledPruneStopsBeforeTheNextItem() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        for _ in 0..<2 { try fixture.version(StorageFixture.selection()) }
        let progress = RuntimeHostPruneProgress()
        progress.cancel()
        let report = try RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in [] })
            .prune(references: RuntimeHostReferences(), uids: [], progress: progress)
        XCTAssertEqual(report.removed, [])
        XCTAssertEqual(report.incomplete, true)
        XCTAssertTrue(report.note?.contains("stopped early") == true, report.note ?? "")
        XCTAssertEqual(try fixture.names("apple/versions").count, 2)
        XCTAssertGreaterThan(report.reclaimableBytes, 0, "What was left is still reclaimable")
    }

    func testReadableReferencesComeFromTheDedicatedAPIConfigurations() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let serving = StorageFixture.selection()
        let staged = StorageFixture.selection()
        let abandoned = StorageFixture.selection()
        for selection in [serving, staged, abandoned] { try fixture.version(selection) }
        try RuntimeDurableFile.write(
            IsolatedRuntimeAPIConfiguration(
                instance: UUID(), selection: serving, executableSHA256: digestA, guestSHA256: digestB),
            to: fixture.root.appendingPathComponent("api-configuration.json"))
        try RuntimeDurableFile.write(
            IsolatedRuntimeAPIConfiguration(
                instance: UUID(), selection: staged, executableSHA256: digestC, guestSHA256: nil),
            to: fixture.root.appendingPathComponent("pending-api-configuration.json"))
        let references = RuntimeHostStorage.readableReferences(root: fixture.root, owner: geteuid())
        XCTAssertEqual(references.versions[serving.directoryName], ["dedicated API"])
        XCTAssertEqual(references.versions[staged.directoryName], ["staged dedicated API"])
        XCTAssertEqual(references.tools[digestA + "-" + digestB], ["dedicated API"])
        XCTAssertEqual(references.tools[digestC], ["staged dedicated API"])
        let report = RuntimeHostStorage.inventory(root: fixture.root, references: references)
        XCTAssertEqual(report.items.filter(\.reclaimable).map(\.name), [abandoned.directoryName])
        XCTAssertEqual(report.totalBytes, report.items.reduce(0) { $0 + $1.bytes })
    }

    func testReportsStayBoundedAndOlderClientsStillDecodeThem() throws {
        let fixture = try StorageFixture()
        defer { fixture.remove() }
        let count = RuntimeHostStorage.maximumItems * 2 + 4
        var references = RuntimeHostReferences()
        for index in 0..<count {
            let selection = StorageFixture.selection()
            try FileManager.default.createDirectory(
                at: fixture.root.appendingPathComponent("apple/versions/" + selection.directoryName),
                withIntermediateDirectories: false)
            // Half kept, with every reason a record gives: the longest items.
            if index.isMultiple(of: 2) {
                for reason in ["serving", "staged for the next restart", "rollback", "dedicated API", "running"] {
                    references.keep(selection, for: reason)
                }
            }
        }
        let report = RuntimeHostStorage.inventory(root: fixture.root, references: references)
        XCTAssertTrue(report.truncated)
        XCTAssertEqual(report.items.count, RuntimeHostStorage.maximumItems)
        let all = RuntimeHostStorage.inventoryItems(root: fixture.root, references: references).items
        XCTAssertEqual(report.totalBytes, all.reduce(0) { $0 + $1.bytes }, "Totals count what is not listed")

        // The largest reply: a full listing and a full removal list.
        let pruned = try RuntimeHostPruner(root: fixture.root, liveExecutables: { _ in [] })
            .prune(references: references, uids: [])
        XCTAssertEqual(pruned.removed?.count, RuntimeHostStorage.maximumItems)
        XCTAssertEqual(try fixture.names("apple/versions").count, count / 2, "Every unkept copy went, listed or not")
        var worst = report
        worst.removed = report.items
        worst.removedBytes = 0
        worst.failed = report.items.prefix(RuntimeHostStorage.maximumFailures).map {
            .init(kind: $0.kind, name: $0.name, error: String(repeating: "e", count: 4096))
        }
        worst.incomplete = true
        worst.note = String(repeating: "x", count: 512)
        var status = IsolatedRuntimeStatus(phase: "idle")
        status.storage = worst
        let data = try JSONEncoder().encode(status)
        XCTAssertLessThan(data.count, 65536 / 2, "A storage reply fits the client's response cap with room")
        XCTAssertEqual(try JSONDecoder().decode(IsolatedRuntimeStatus.self, from: data).storage, worst)
        // A status without the field (an older helper) decodes as nil.
        var plain = IsolatedRuntimeStatus(phase: "idle")
        plain.storage = nil
        XCTAssertNil(try JSONDecoder().decode(IsolatedRuntimeStatus.self, from: JSONEncoder().encode(plain)).storage)
    }
}
