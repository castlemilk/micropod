import Foundation
import XCTest

@testable import MicropodCore

final class StorageLocationTests: XCTestCase {
    private var root: URL!
    private var paths: StorageLocation.Paths!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("storage-\(UUID().uuidString)")
        let home = root.appendingPathComponent("home")
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
        paths = StorageLocation.Paths(home: home)
    }

    override func tearDownWithError() throws {
        try? StorageLocation.removeTree(at: root.path)
    }

    /// The HVF machine's tree has read-only directories (`versions/<v>`, `tools`).
    private func seedMachineTree() throws -> URL {
        let hvf = paths.micropodHome.appendingPathComponent("hvf")
        try seed(hvf, file: "disk.ext4", contents: "vm-disk")
        let version = hvf.appendingPathComponent("versions/0.14.6")
        try seed(version, file: "micropod-vmm", contents: "binary")
        XCTAssertEqual(chmod(version.path, 0o555), 0)
        return hvf
    }

    /// Records runtime stop/start calls in order.
    private final class Control: @unchecked Sendable {
        var calls: [Bool] = []
        func callAsFunction(_ start: Bool) async throws { calls.append(start) }
    }

    private final class StepRecorder: @unchecked Sendable {
        private let lock = NSLock()
        private var recorded: [StorageLocation.Step] = []
        func add(_ step: StorageLocation.Step) { lock.withLock { recorded.append(step) } }
        var steps: [StorageLocation.Step] { lock.withLock { recorded } }
    }

    private func seed(_ url: URL, file: String = "data", contents: String = "x") throws {
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        try Data(contents.utf8).write(to: url.appendingPathComponent(file))
    }

    func testConfigRoundTripsAndDefaultsToInternal() throws {
        XCTAssertNil(StorageLocation.loadConfig(paths).root)
        try StorageLocation.saveConfig(.init(root: "/Volumes/Ext/micropod"), paths)
        XCTAssertEqual(StorageLocation.loadConfig(paths).root, "/Volumes/Ext/micropod")
        try Data("not json".utf8).write(to: paths.configFile)
        XCTAssertNil(StorageLocation.loadConfig(paths).root, "an unreadable config reads as internal")
    }

    func testValidationRefusesRelativeUnmountedAndSelfNestedPaths() {
        XCTAssertEqual(StorageLocation.validate(root: "relative/dir", paths: paths), [.notAbsolute("relative/dir")])
        let unmounted = "/Volumes/NoSuchDrive-\(UUID().uuidString)/micropod"
        XCTAssertEqual(StorageLocation.validate(root: unmounted, paths: paths), [.volumeNotMounted(unmounted)])
        let nested = paths.micropodHome.appendingPathComponent("store").path
        XCTAssertEqual(StorageLocation.validate(root: nested, paths: paths), [.insideDefaultLocation(nested)])
        // A fresh directory on the (APFS) boot volume is fine.
        XCTAssertEqual(StorageLocation.validate(root: root.appendingPathComponent("ext").path, paths: paths), [])
    }

    func testApplyMigratesLinksKeepsOldDataAndRestartsRuntime() async throws {
        XCTAssertTrue(StorageLocation.movedMicropodDirectories.contains("hvf"))
        try seed(paths.containerAppRoot.appendingPathComponent("volumes"), contents: "golden")
        try seed(paths.micropodHome.appendingPathComponent("sandbox"), contents: "rootfs")
        try seed(paths.micropodHome.appendingPathComponent("hvf"), file: "disk.ext4", contents: "vm-disk")
        let target = root.appendingPathComponent("ext/micropod")
        let control = Control()
        let recorder = StepRecorder()

        try await StorageLocation.apply(
            root: target.path, migrate: true, paths: paths, control: { try await control($0) },
            progress: { recorder.add($0) })

        XCTAssertEqual(control.calls, [false, true], "stop, then start")
        let fm = FileManager.default
        // The default paths are links into the new root, and the data came along.
        XCTAssertEqual(
            try fm.destinationOfSymbolicLink(atPath: paths.containerAppRoot.path),
            target.appendingPathComponent("container").path)
        XCTAssertEqual(
            try String(
                contentsOf: paths.containerAppRoot.appendingPathComponent("volumes/data"), encoding: .utf8), "golden")
        XCTAssertEqual(
            try String(
                contentsOf: target.appendingPathComponent("micropod/sandbox/data"), encoding: .utf8), "rootfs")
        XCTAssertEqual(
            try String(
                contentsOf: target.appendingPathComponent("micropod/hvf/disk.ext4"), encoding: .utf8), "vm-disk")
        // The originals are kept aside, not deleted.
        XCTAssertTrue(fm.fileExists(atPath: paths.containerAppRoot.path + StorageLocation.oldDataSuffix))
        XCTAssertEqual(StorageLocation.loadConfig(paths).root, target.standardizedFileURL.path)
        let steps = recorder.steps
        XCTAssertTrue(steps.contains(.stopRuntime) && steps.last == .startRuntime)

        let status = StorageLocation.status(paths: paths)
        XCTAssertTrue(status.healthy, "\(status.problems)")
        XCTAssertTrue(status.trees.first { $0.name == "container" }?.moved ?? false)
        XCTAssertTrue(status.trees.first { $0.name == "hvf" }?.moved ?? false)

        // Applying again is a no-op that still bounces the runtime.
        try await StorageLocation.apply(
            root: target.path, migrate: true, paths: paths, control: { try await control($0) })
        XCTAssertEqual(control.calls, [false, true, false, true])

        XCTAssertEqual(try StorageLocation.removeOldData(paths: paths).count, 3)
        XCTAssertFalse(fm.fileExists(atPath: paths.containerAppRoot.path + StorageLocation.oldDataSuffix))
    }

    func testMissingVolumeIsReportedNotRecreated() async throws {
        try seed(paths.containerAppRoot, contents: "golden")
        let target = root.appendingPathComponent("ext/micropod")
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        // The drive goes away.
        try FileManager.default.removeItem(at: target)
        let status = StorageLocation.status(paths: paths)
        XCTAssertFalse(status.healthy)
        XCTAssertTrue(status.trees.first { $0.name == "container" }?.missing ?? false)
        XCTAssertTrue(status.problems.contains { $0.contains("not mounted") }, "\(status.problems)")
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: target.path), "status never recreates the missing location")
    }

    func testFreshStartDoesNotCopyAndResetBringsDataBack() async throws {
        try seed(paths.containerAppRoot, contents: "golden")
        let target = root.appendingPathComponent("ext/micropod")
        try await StorageLocation.apply(root: target.path, migrate: false, paths: paths, control: { _ in })
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: target.appendingPathComponent("container/data").path),
            "a fresh start copies nothing")
        try seed(target.appendingPathComponent("container"), file: "new", contents: "made-on-ext")

        try await StorageLocation.reset(migrate: true, paths: paths, control: { _ in })
        XCTAssertNil(try? FileManager.default.destinationOfSymbolicLink(atPath: paths.containerAppRoot.path))
        XCTAssertEqual(
            try String(contentsOf: paths.containerAppRoot.appendingPathComponent("new"), encoding: .utf8),
            "made-on-ext")
        XCTAssertNil(StorageLocation.loadConfig(paths).root)
    }

    func testApplyRefusesAnInvalidRootBeforeStoppingAnything() async throws {
        let control = Control()
        do {
            try await StorageLocation.apply(
                root: "/Volumes/NoSuchDrive-\(UUID().uuidString)/x", migrate: true, paths: paths,
                control: { try await control($0) })
            XCTFail("expected a refusal")
        } catch {
            XCTAssertTrue("\(error)".contains("not on a mounted volume"), "\(error)")
        }
        XCTAssertEqual(control.calls, [], "the runtime is never stopped for a bad path")
    }

    func testApplyResetAndRelinkRefuseWhileTheHVFMachineRuns() async throws {
        try seed(paths.micropodHome.appendingPathComponent("hvf"), file: "disk.ext4", contents: "vm-disk")
        let run = paths.micropodHome.appendingPathComponent("hvf/run")
        try FileManager.default.createDirectory(at: run, withIntermediateDirectories: true)
        let lockPath = run.appendingPathComponent("supervisor.lock").path
        XCTAssertTrue(FileManager.default.createFile(atPath: lockPath, contents: nil))
        XCTAssertFalse(StorageLocation.hvfMachineRunning(paths: paths), "an unheld lock file is a stopped machine")

        // The supervisor holds its lock exclusively while the machine runs.
        let held = open(lockPath, O_RDONLY | O_CLOEXEC)
        XCTAssertGreaterThanOrEqual(held, 0)
        XCTAssertEqual(flock(held, LOCK_EX | LOCK_NB), 0)
        defer { close(held) }
        XCTAssertTrue(StorageLocation.hvfMachineRunning(paths: paths))

        let control = Control()
        let target = root.appendingPathComponent("ext/micropod")
        for attempt in ["apply", "reset"] {
            do {
                if attempt == "apply" {
                    try await StorageLocation.apply(
                        root: target.path, migrate: true, paths: paths, control: { try await control($0) })
                } else {
                    try await StorageLocation.reset(migrate: true, paths: paths, control: { try await control($0) })
                }
                XCTFail("\(attempt) must refuse while the machine runs")
            } catch {
                XCTAssertTrue("\(error)".contains("micropod machine stop"), "\(error)")
            }
        }
        XCTAssertEqual(control.calls, [], "nothing was stopped")
        XCTAssertNil(
            try? FileManager.default.destinationOfSymbolicLink(
                atPath: paths.micropodHome.appendingPathComponent("hvf").path), "the machine's data did not move")
    }

    func testMigrationKeepsTheMachineDisksSparse() async throws {
        let hvf = paths.micropodHome.appendingPathComponent("hvf")
        try FileManager.default.createDirectory(at: hvf, withIntermediateDirectories: true)
        let disk = hvf.appendingPathComponent("disk.ext4")
        XCTAssertTrue(FileManager.default.createFile(atPath: disk.path, contents: nil))
        let handle = try FileHandle(forWritingTo: disk)
        try handle.truncate(atOffset: 256 << 20)
        try handle.seek(toOffset: 128 << 20)
        try handle.write(contentsOf: Data(repeating: 7, count: 64 << 10))
        try handle.close()
        let target = root.appendingPathComponent("ext/micropod")

        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })

        var copied = stat()
        XCTAssertEqual(lstat(target.appendingPathComponent("micropod/hvf/disk.ext4").path, &copied), 0)
        XCTAssertEqual(copied.st_size, 256 << 20)
        XCTAssertLessThan(Int64(copied.st_blocks) * 512, 16 << 20, "the 256 MiB image holding 64 KiB stayed sparse")
    }

    /// What the injected copy saw while the move ran.
    private final class MoveProbe: @unchecked Sendable {
        var copies: [String] = []
        var relocationHeld: [Bool] = []
        var supervisorCouldStart: [Bool] = []
    }

    /// A supervisor runs only while it holds `run/supervisor.lock`: try to take it.
    private static func supervisorCouldStart(_ hvf: String) -> Bool {
        let fd = open(hvf + "/run/supervisor.lock", O_RDWR | O_CREAT | O_CLOEXEC, 0o600)
        guard fd >= 0 else { return false }
        defer { close(fd) }
        return flock(fd, LOCK_EX | LOCK_NB) == 0
    }

    func testMoveHoldsTheMachineLockFromTheFirstCopyToTheLastLink() async throws {
        try seed(paths.micropodHome.appendingPathComponent("hvf"), file: "disk.ext4", contents: "vm-disk")
        try seed(paths.micropodHome.appendingPathComponent("hvf/run"), file: "supervisor.lock", contents: "")
        try seed(paths.containerAppRoot, contents: "golden")
        let target = root.appendingPathComponent("ext/micropod")
        let probe = MoveProbe()
        let paths = self.paths!
        let hvf = paths.micropodHome.appendingPathComponent("hvf").path
        try await StorageLocation.apply(
            root: target.path, migrate: true, paths: paths, control: { _ in },
            copy: { from, to in
                // A container request arrives in the middle of a slow copy.
                probe.copies.append(from.lastPathComponent)
                probe.relocationHeld.append(StorageLocation.relocationInProgress(paths: paths))
                probe.supervisorCouldStart.append(Self.supervisorCouldStart(hvf))
                try StorageLocation.defaultCopier(from, to)
            },
            progress: { step in
                if case .link(let name, _, let to) = step, name == "hvf" {
                    probe.supervisorCouldStart.append(Self.supervisorCouldStart(to))
                }
            })
        XCTAssertEqual(probe.copies.sorted(), ["com.apple.container", "hvf"])
        XCTAssertEqual(probe.relocationHeld, [true, true], "clients are told a move runs")
        XCTAssertEqual(probe.supervisorCouldStart, [false, false, false], "no supervisor could start during the move")
        XCTAssertFalse(StorageLocation.relocationInProgress(paths: paths), "released when the move ends")
        XCTAssertTrue(Self.supervisorCouldStart(hvf), "the machine can start on the moved tree afterwards")
    }

    func testACopyThatDoesNotMatchIsNeverPutInPlace() async throws {
        try seed(paths.micropodHome.appendingPathComponent("hvf"), file: "disk.ext4", contents: "vm-disk")
        let target = root.appendingPathComponent("ext/micropod")
        do {
            try await StorageLocation.apply(
                root: target.path, migrate: true, paths: paths, control: { _ in },
                copy: { from, to in
                    try StorageLocation.defaultCopier(from, to)
                    let disk = to.appendingPathComponent("disk.ext4")
                    if FileManager.default.fileExists(atPath: disk.path) {
                        // Same length, other bytes: a torn copy.
                        let handle = try FileHandle(forWritingTo: disk)
                        try handle.write(contentsOf: Data("VM-DISK".utf8))
                        try handle.close()
                    }
                })
            XCTFail("a torn copy was accepted")
        } catch {
            XCTAssertTrue("\(error)".contains("does not match"), "\(error)")
        }
        let hvf = paths.micropodHome.appendingPathComponent("hvf")
        XCTAssertNil(try? FileManager.default.destinationOfSymbolicLink(atPath: hvf.path), "nothing points at it")
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: target.appendingPathComponent("micropod/.hvf.copying").path),
            "the rejected copy does not keep the disk full")
        XCTAssertEqual(try String(contentsOf: hvf.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk")
        XCTAssertFalse(FileManager.default.fileExists(atPath: hvf.path + StorageLocation.oldDataSuffix))
        XCTAssertNil(StorageLocation.loadConfig(paths).root)
    }

    private struct Cut: Error {}

    func testAMoveCutShortAfterAnyStepFinishesWhenRunAgain() async throws {
        for step in ["placing", "placed", "copied", "aside", "linked"] {
            try? StorageLocation.removeTree(at: root.path)
            try setUpWithError()
            let paths = self.paths!
            let hvf = paths.micropodHome.appendingPathComponent("hvf")
            try seed(hvf, file: "disk.ext4", contents: "vm-disk")
            let target = root.appendingPathComponent("ext/micropod")
            do {
                try await StorageLocation.apply(
                    root: target.path, migrate: true, paths: paths, control: { _ in },
                    checkpoint: { tree, reached in if tree == "hvf" && reached == step { throw Cut() } })
                XCTFail("\(step): the cut did not happen")
            } catch is Cut {}
            if step == "aside" {
                // The machine's data is only at its aside and on the target now.
                XCTAssertFalse(FileManager.default.fileExists(atPath: hvf.path))
                XCTAssertThrowsError(try StorageLocation.removeOldData(paths: paths), "the aside may be the only copy")
                XCTAssertTrue(FileManager.default.fileExists(atPath: hvf.path + StorageLocation.oldDataSuffix))
                // Something recreated an empty directory at the default path.
                try FileManager.default.createDirectory(at: hvf, withIntermediateDirectories: true)
            }
            try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
            let moved = target.appendingPathComponent("micropod/hvf")
            XCTAssertEqual(
                try FileManager.default.destinationOfSymbolicLink(atPath: hvf.path), moved.path, "\(step)")
            XCTAssertEqual(
                try String(contentsOf: moved.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk", step)
            XCTAssertEqual(StorageLocation.loadConfig(paths).root, target.standardizedFileURL.path, step)
            XCTAssertEqual(
                StorageLocation.loadJournal(paths)?.finished, true, "\(step): the finished move is on record")
            XCTAssertEqual(try StorageLocation.removeOldData(paths: paths).count, 1, step)
        }
    }

    func testResetRefusesWhenTheDataIsNotThereAndChangesNothing() async throws {
        try seed(paths.micropodHome.appendingPathComponent("hvf"), file: "disk.ext4", contents: "vm-disk")
        let target = root.appendingPathComponent("ext/micropod")
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        // The volume is locked or unplugged.
        try FileManager.default.moveItem(at: target, to: root.appendingPathComponent("unplugged"))
        let control = Control()
        do {
            try await StorageLocation.reset(migrate: true, paths: paths, control: { try await control($0) })
            XCTFail("reset copied from a missing volume")
        } catch {
            XCTAssertTrue("\(error)".contains("not available"), "\(error)")
        }
        XCTAssertEqual(control.calls, [], "nothing was stopped")
        let hvf = paths.micropodHome.appendingPathComponent("hvf").path
        XCTAssertNotNil(
            try? FileManager.default.destinationOfSymbolicLink(atPath: hvf), "still a link, not an empty dir")
        XCTAssertEqual(StorageLocation.loadConfig(paths).root, target.standardizedFileURL.path)
    }

    func testResetRefusesWhenTheDataDoesNotFitTheInternalDisk() async throws {
        try seed(paths.micropodHome.appendingPathComponent("hvf"), file: "disk.ext4", contents: "vm-disk")
        let target = root.appendingPathComponent("ext/micropod")
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        let control = Control()
        do {
            try await StorageLocation.reset(
                migrate: true, paths: paths, control: { try await control($0) }, available: { _ in 1024 })
            XCTFail("reset started without room")
        } catch {
            XCTAssertTrue("\(error)".contains("free"), "\(error)")
        }
        XCTAssertEqual(control.calls, [])
    }

    func testResetCutShortByAFullDiskKeepsTheLinkAndFinishesOnRetry() async throws {
        try seed(paths.micropodHome.appendingPathComponent("hvf"), file: "disk.ext4", contents: "vm-disk")
        try seed(paths.containerAppRoot, contents: "golden")
        let target = root.appendingPathComponent("ext/micropod")
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        let hvf = paths.micropodHome.appendingPathComponent("hvf")
        do {
            try await StorageLocation.reset(
                migrate: true, paths: paths, control: { _ in },
                copy: { from, to in
                    if from.lastPathComponent == "hvf" {
                        // Half a copy, then the disk is full.
                        try FileManager.default.createDirectory(at: to, withIntermediateDirectories: true)
                        try Data("partial".utf8).write(to: to.appendingPathComponent("disk.ext4"))
                        throw POSIXError(.ENOSPC)
                    }
                    try StorageLocation.defaultCopier(from, to)
                })
            XCTFail("the full disk was not reported")
        } catch {
            XCTAssertEqual((error as? POSIXError)?.code, .ENOSPC, "\(error)")
        }
        XCTAssertNotNil(try? FileManager.default.destinationOfSymbolicLink(atPath: hvf.path), "hvf still links")
        XCTAssertEqual(StorageLocation.loadConfig(paths).root, target.standardizedFileURL.path, "setting kept")

        try await StorageLocation.reset(migrate: true, paths: paths, control: { _ in })
        XCTAssertNil(try? FileManager.default.destinationOfSymbolicLink(atPath: hvf.path))
        XCTAssertEqual(try String(contentsOf: hvf.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk")
        XCTAssertEqual(
            try String(contentsOf: paths.containerAppRoot.appendingPathComponent("data"), encoding: .utf8), "golden")
        XCTAssertFalse(
            FileManager.default.fileExists(
                atPath: paths.micropodHome.appendingPathComponent(".hvf.reset-staging").path),
            "leftover staging was removed")
        XCTAssertNil(StorageLocation.loadConfig(paths).root)
    }

    func testAFailedCopyOfReadOnlyDirectoriesLeavesNoStagingAndTheRetryWorks() async throws {
        let hvf = try seedMachineTree()
        let target = root.appendingPathComponent("ext/micropod")
        let staging = target.appendingPathComponent("micropod/.hvf.copying")
        do {
            try await StorageLocation.apply(
                root: target.path, migrate: true, paths: paths, control: { _ in },
                copy: { from, to in
                    try StorageLocation.defaultCopier(from, to)
                    // The read-only directory is copied (mode 0555); then the disk is full.
                    if from.lastPathComponent == "hvf" { throw POSIXError(.ENOSPC) }
                })
            XCTFail("the full disk was not reported")
        } catch {
            XCTAssertEqual((error as? POSIXError)?.code, .ENOSPC, "\(error)")
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: staging.path), "the partial copy was removed")

        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        XCTAssertFalse(FileManager.default.fileExists(atPath: staging.path))
        let moved = target.appendingPathComponent("micropod/hvf")
        XCTAssertEqual(try FileManager.default.destinationOfSymbolicLink(atPath: hvf.path), moved.path)
        XCTAssertEqual(
            try String(contentsOf: moved.appendingPathComponent("versions/0.14.6/micropod-vmm"), encoding: .utf8),
            "binary")
    }

    func testAFailedResetOfReadOnlyDirectoriesLeavesNoStagingAndTheRetryWorks() async throws {
        let hvf = try seedMachineTree()
        let target = root.appendingPathComponent("ext/micropod")
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        let staging = paths.micropodHome.appendingPathComponent(".hvf.reset-staging")
        do {
            try await StorageLocation.reset(
                migrate: true, paths: paths, control: { _ in },
                copy: { from, to in
                    try StorageLocation.defaultCopier(from, to)
                    if from.lastPathComponent == "hvf" { throw POSIXError(.ENOSPC) }
                })
            XCTFail("the full disk was not reported")
        } catch {
            XCTAssertEqual((error as? POSIXError)?.code, .ENOSPC, "\(error)")
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: staging.path), "the partial copy was removed")
        try await StorageLocation.reset(migrate: true, paths: paths, control: { _ in })
        XCTAssertNil(try? FileManager.default.destinationOfSymbolicLink(atPath: hvf.path))
        XCTAssertEqual(
            try String(contentsOf: hvf.appendingPathComponent("versions/0.14.6/micropod-vmm"), encoding: .utf8),
            "binary")
        XCTAssertFalse(FileManager.default.fileExists(atPath: staging.path))
    }

    func testAPlacedCopyThatNoLongerVerifiesIsCopiedAgain() async throws {
        let hvf = try seedMachineTree()
        let target = root.appendingPathComponent("ext/micropod")
        do {
            try await StorageLocation.apply(
                root: target.path, migrate: true, paths: paths, control: { _ in },
                checkpoint: { tree, step in if tree == "hvf" && step == "placed" { throw Cut() } })
            XCTFail("the cut did not happen")
        } catch is Cut {}
        // The placed copy changed before the retry.
        let placed = target.appendingPathComponent("micropod/hvf/disk.ext4")
        try Data("changed".utf8).write(to: placed)
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        XCTAssertEqual(try String(contentsOf: placed, encoding: .utf8), "vm-disk", "copied again from the source")
        XCTAssertNotNil(try? FileManager.default.destinationOfSymbolicLink(atPath: hvf.path))
    }

    func testTheCheckSaysHowMuchItHashes() async throws {
        let hvf = paths.micropodHome.appendingPathComponent("hvf")
        try seed(hvf, file: "disk.ext4", contents: String(repeating: "x", count: 1000))
        let recorder = StepRecorder()
        try await StorageLocation.apply(
            root: root.appendingPathComponent("ext/micropod").path, migrate: true, paths: paths, control: { _ in },
            progress: { recorder.add($0) })
        XCTAssertTrue(recorder.steps.contains(.verify(name: "hvf", bytes: 2000)), "\(recorder.steps)")

        var reports: [Int64] = []
        var meter = StorageLocation.HashMeter(report: { reports.append($0) })
        meter.add(4 << 30)
        meter.add(4 << 30)
        meter.add(1 << 30)
        XCTAssertEqual(reports, [8 << 30], "one report per 8 GiB hashed")
    }

    func testRemoveTreeEmptiesReadOnlyDirectoriesAndNeverFollowsLinks() throws {
        let tree = root.appendingPathComponent("staging")
        let sealed = tree.appendingPathComponent("versions/v1")
        try seed(sealed, file: "binary", contents: "x")
        XCTAssertEqual(chmod(sealed.appendingPathComponent("binary").path, 0o444), 0)
        XCTAssertEqual(chmod(sealed.path, 0o555), 0)
        let outside = root.appendingPathComponent("outside")
        try seed(outside, file: "keep", contents: "keep")
        try FileManager.default.createSymbolicLink(
            at: tree.appendingPathComponent("link"), withDestinationURL: outside)
        try StorageLocation.removeTree(at: tree.path)
        XCTAssertFalse(FileManager.default.fileExists(atPath: tree.path))
        XCTAssertTrue(FileManager.default.fileExists(atPath: outside.appendingPathComponent("keep").path))
        XCTAssertNoThrow(try StorageLocation.removeTree(at: tree.path), "a missing tree is already removed")
    }

    func testAMoveRefusesWhileAWriterRunsAndNamesIt() async throws {
        try seed(paths.micropodHome.appendingPathComponent("hvf"), file: "disk.ext4", contents: "vm-disk")
        let writer = try StorageLocation.holdForWriting(paths, purpose: "a payload update")
        let control = Control()
        let target = root.appendingPathComponent("ext/micropod")
        do {
            try await StorageLocation.apply(
                root: target.path, migrate: true, paths: paths, control: { try await control($0) })
            XCTFail("the move started under a running writer")
        } catch {
            XCTAssertTrue("\(error)".contains("a payload update is running"), "\(error)")
        }
        XCTAssertEqual(control.calls, [], "nothing was stopped")
        writer.release()
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        XCTAssertNotNil(
            try? FileManager.default.destinationOfSymbolicLink(
                atPath: paths.micropodHome.appendingPathComponent("hvf").path))
    }

    private final class WriterProbe: @unchecked Sendable {
        var refusals: [String] = []
    }

    func testAWriterRefusesWhileAMoveRuns() async throws {
        try seed(paths.micropodHome.appendingPathComponent("hvf"), file: "disk.ext4", contents: "vm-disk")
        let probe = WriterProbe()
        let paths = self.paths!
        try await StorageLocation.apply(
            root: root.appendingPathComponent("ext/micropod").path, migrate: true, paths: paths, control: { _ in },
            copy: { from, to in
                // An install starts in the middle of the move.
                do {
                    let started = try StorageLocation.holdForWriting(paths, purpose: "machine install")
                    started.release()
                    probe.refusals.append("started")
                } catch {
                    probe.refusals.append("\(error)")
                }
                try StorageLocation.defaultCopier(from, to)
            })
        XCTAssertEqual(probe.refusals.count, 1)
        XCTAssertTrue(probe.refusals.allSatisfy { $0.contains("being moved") }, "\(probe.refusals)")
    }

    func testACopyMadeStaleBeforeTheLinkIsCopiedAgain() async throws {
        let hvf = try seedMachineTree()
        let target = root.appendingPathComponent("ext/micropod")
        do {
            try await StorageLocation.apply(
                root: target.path, migrate: true, paths: paths, control: { _ in },
                checkpoint: { tree, step in if tree == "hvf" && step == "copied" { throw Cut() } })
            XCTFail("the cut did not happen")
        } catch is Cut {}
        // The default path still served the source, and the machine changed it.
        try Data("newer".utf8).write(to: hvf.appendingPathComponent("disk.ext4"))
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        XCTAssertEqual(
            try String(contentsOf: target.appendingPathComponent("micropod/hvf/disk.ext4"), encoding: .utf8), "newer")
    }

    func testRemovalPathsComeFromTheLayoutAndLiveDataIsRefused() async throws {
        let hvf = try seedMachineTree()
        let target = root.appendingPathComponent("ext/micropod")
        let staging = try StorageLocation.location(of: .copyStaging(tree: "hvf", root: target), paths: paths)
        XCTAssertEqual(staging.path, target.appendingPathComponent("micropod/.hvf.copying").path)
        XCTAssertEqual(
            try StorageLocation.location(of: .resetStaging(tree: "hvf"), paths: paths).path,
            paths.micropodHome.appendingPathComponent(".hvf.reset-staging").path)
        XCTAssertThrowsError(try StorageLocation.location(of: .resetStaging(tree: "nope"), paths: paths))

        let home = paths.home.standardizedFileURL.path
        for live in [
            "/", home, root.standardizedFileURL.path, paths.micropodHome.path, hvf.path, hvf.path + ".pre-relocate",
        ] {
            XCTAssertNotNil(StorageLocation.liveDataRefusal(live, paths: paths), "\(live) was not refused")
        }
        XCTAssertNil(StorageLocation.liveDataRefusal(staging.path, paths: paths))

        // A staging name that is a link to live data.
        try FileManager.default.createDirectory(
            at: staging.deletingLastPathComponent(), withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(at: staging, withDestinationURL: hvf)
        XCTAssertThrowsError(try StorageLocation.removeTree(.copyStaging(tree: "hvf", root: target), paths: paths))
        try FileManager.default.removeItem(at: staging)
        // A copy the default path links to.
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        XCTAssertThrowsError(try StorageLocation.removeTree(.placedCopy(tree: "hvf", root: target), paths: paths))
        let moved = target.appendingPathComponent("micropod/hvf")
        XCTAssertEqual(
            try String(contentsOf: moved.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk",
            "nothing live was touched")
    }

    func testRemoveTreeNeverEntersAnotherVolume() throws {
        let staging = root.appendingPathComponent(".hvf.copying")
        try seed(staging.appendingPathComponent("mounted"), file: "theirs", contents: "theirs")
        XCTAssertThrowsError(
            try StorageLocation.removeTree(
                at: staging.path,
                device: { path, device in
                    path.hasSuffix("/mounted") ? device &+ 1 : device
                })
        ) { error in
            XCTAssertTrue("\(error)".contains("on another volume"), "\(error)")
        }
        XCTAssertEqual(
            try String(contentsOf: staging.appendingPathComponent("mounted/theirs"), encoding: .utf8), "theirs")
    }

    func testAMoveKilledAfterTheMoveAsideNeverRemovesTheVerifiedCopy() async throws {
        let hvf = try seedMachineTree()
        let target = root.appendingPathComponent("ext/micropod")
        let aside = URL(fileURLWithPath: hvf.path + StorageLocation.oldDataSuffix)
        do {
            try await StorageLocation.apply(
                root: target.path, migrate: true, paths: paths, control: { _ in },
                checkpoint: { tree, step in if tree == "hvf" && step == "copied" { throw Cut() } })
            XCTFail("the cut did not happen")
        } catch is Cut {}
        // Killed after the move-aside, before it was journalled.
        try FileManager.default.moveItem(at: hvf, to: aside)
        // An install recreates the default path before the retry.
        try seed(hvf, file: "machine.json", contents: "{}")
        let moved = target.appendingPathComponent("micropod/hvf")
        do {
            try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
            XCTFail("the move linked past data at the default path")
        } catch {
            XCTAssertTrue("\(error)".contains("holds data again"), "\(error)")
        }
        XCTAssertEqual(try String(contentsOf: moved.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk")
        XCTAssertEqual(
            try String(contentsOf: moved.appendingPathComponent("versions/0.14.6/micropod-vmm"), encoding: .utf8),
            "binary", "the verified copy is untouched")

        // Moved away, the same command links the verified copy.
        try FileManager.default.removeItem(at: hvf)
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        XCTAssertEqual(try FileManager.default.destinationOfSymbolicLink(atPath: hvf.path), moved.path)
        XCTAssertEqual(try String(contentsOf: moved.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk")
        XCTAssertTrue(FileManager.default.fileExists(atPath: aside.path), "the original stays aside")
    }

    func testRemoveTreeNeverFollowsALinkSwappedInDuringTheWalk() throws {
        let staging = root.appendingPathComponent(".hvf.copying")
        try seed(staging.appendingPathComponent("sub"), file: "f", contents: "x")
        let outside = root.appendingPathComponent("outside")
        try seed(outside, file: "keep", contents: "keep")
        try StorageLocation.removeTree(at: staging.path) { path in
            guard path.hasSuffix("/sub") else { return }
            // Between the listing and the open, the directory becomes a link.
            try? FileManager.default.removeItem(atPath: path)
            try? FileManager.default.createSymbolicLink(atPath: path, withDestinationPath: outside.path)
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: staging.path))
        XCTAssertEqual(try String(contentsOf: outside.appendingPathComponent("keep"), encoding: .utf8), "keep")
    }

    func testAMoveCutAfterDroppingTheEarlierLinkNeverDeletesItsCopy() async throws {
        let hvf = try seedMachineTree()
        let first = root.appendingPathComponent("ext/first")
        try await StorageLocation.apply(root: first.path, migrate: true, paths: paths, control: { _ in })
        let earlier = first.appendingPathComponent("micropod/hvf")
        let second = root.appendingPathComponent("ext/second")
        let copy = second.appendingPathComponent("micropod/hvf")
        do {
            try await StorageLocation.apply(
                root: second.path, migrate: true, paths: paths, control: { _ in },
                checkpoint: { tree, step in if tree == "hvf" && step == "link-removed" { throw Cut() } })
            XCTFail("the cut did not happen")
        } catch is Cut {}
        XCTAssertNil(try? FileManager.default.destinationOfSymbolicLink(atPath: hvf.path), "the link to A is gone")
        // An install recreates the default path before the retry.
        try seed(hvf, file: "machine.json", contents: "{}")
        do {
            try await StorageLocation.apply(root: second.path, migrate: true, paths: paths, control: { _ in })
            XCTFail("the move used the recreated directory as its source")
        } catch {
            XCTAssertTrue("\(error)".contains("holds data again"), "\(error)")
        }
        for tree in [copy, earlier] {
            XCTAssertEqual(
                try String(contentsOf: tree.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk")
            XCTAssertEqual(
                try String(contentsOf: tree.appendingPathComponent("versions/0.14.6/micropod-vmm"), encoding: .utf8),
                "binary", "\(tree.path) is untouched")
        }

        // Moved away, the same command checks the copy against A and links it.
        try FileManager.default.removeItem(at: hvf)
        try await StorageLocation.apply(root: second.path, migrate: true, paths: paths, control: { _ in })
        XCTAssertEqual(try FileManager.default.destinationOfSymbolicLink(atPath: hvf.path), copy.path)
        XCTAssertEqual(try String(contentsOf: copy.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk")
        XCTAssertEqual(StorageLocation.loadConfig(paths).root, second.standardizedFileURL.path)
    }

    func testAMoveCutAfterDroppingTheEarlierLinkWaitsWhileThatVolumeIsAway() async throws {
        let hvf = try seedMachineTree()
        let first = root.appendingPathComponent("ext/first")
        try await StorageLocation.apply(root: first.path, migrate: true, paths: paths, control: { _ in })
        let second = root.appendingPathComponent("ext/second")
        let copy = second.appendingPathComponent("micropod/hvf")
        do {
            try await StorageLocation.apply(
                root: second.path, migrate: true, paths: paths, control: { _ in },
                checkpoint: { tree, step in if tree == "hvf" && step == "link-removed" { throw Cut() } })
            XCTFail("the cut did not happen")
        } catch is Cut {}
        // A's volume is unplugged, and an install recreates the default path.
        try FileManager.default.moveItem(at: first, to: root.appendingPathComponent("unplugged"))
        try seed(hvf, file: "machine.json", contents: "{}")
        do {
            try await StorageLocation.apply(root: second.path, migrate: true, paths: paths, control: { _ in })
            XCTFail("the move went on without A and with data at the default path")
        } catch {
            XCTAssertTrue("\(error)".contains("holds data again"), "\(error)")
        }
        XCTAssertEqual(try String(contentsOf: copy.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk")
        XCTAssertEqual(
            try String(contentsOf: copy.appendingPathComponent("versions/0.14.6/micropod-vmm"), encoding: .utf8),
            "binary", "the verified copy is untouched")

        // With the default path empty, the copy checked before the drop is linked.
        try FileManager.default.removeItem(at: hvf)
        try await StorageLocation.apply(root: second.path, migrate: true, paths: paths, control: { _ in })
        XCTAssertEqual(try FileManager.default.destinationOfSymbolicLink(atPath: hvf.path), copy.path)
    }

    func testRemoveOldNeverDeletesTheOriginalLeftByAResetAndSaysHowToCheck() async throws {
        let hvf = try seedMachineTree()
        let aside = hvf.path + StorageLocation.oldDataSuffix
        try await StorageLocation.apply(
            root: root.appendingPathComponent("ext/micropod").path, migrate: true, paths: paths, control: { _ in })
        try await StorageLocation.reset(migrate: true, paths: paths, control: { _ in })
        XCTAssertEqual(StorageLocation.leftoverOriginals(paths: paths).map(\.aside), [aside])
        XCTAssertThrowsError(try StorageLocation.removeOldData(paths: paths)) { error in
            let message = "\(error)"
            XCTAssertTrue(message.contains("is the original from before the first move"), message)
            XCTAssertTrue(message.contains("du -sh") && message.contains("chmod -R u+w"), message)
        }
        XCTAssertTrue(FileManager.default.fileExists(atPath: aside), "nothing was deleted")
    }

    func testRemoveOldFailsClosedWithoutAFinishedMoveOnRecord() async throws {
        let hvf = try seedMachineTree()
        let aside = hvf.path + StorageLocation.oldDataSuffix
        try await StorageLocation.apply(
            root: root.appendingPathComponent("ext/micropod").path, migrate: true, paths: paths, control: { _ in })
        try FileManager.default.removeItem(at: StorageLocation.journalURL(paths))
        XCTAssertThrowsError(try StorageLocation.removeOldData(paths: paths)) { error in
            XCTAssertTrue("\(error)".contains("no finished move"), "\(error)")
        }
        XCTAssertTrue(FileManager.default.fileExists(atPath: aside), "a missing journal counts as unfinished")
    }

    func testRemoveOldDeletesAnOriginalWithReadOnlyDirectories() async throws {
        let hvf = try seedMachineTree()
        let aside = hvf.path + StorageLocation.oldDataSuffix
        try await StorageLocation.apply(
            root: root.appendingPathComponent("ext/micropod").path, migrate: true, paths: paths, control: { _ in })
        XCTAssertNotNil(
            StorageLocation.liveDataRefusal(aside, paths: paths), "the other kinds still refuse the aside")
        XCTAssertEqual(try StorageLocation.removeOldData(paths: paths), [aside])
        XCTAssertFalse(FileManager.default.fileExists(atPath: aside), "the 0555 versions/<v> went too")
    }

    func testRemoveOldKeepsTheOriginalWhenTheMovedCopyIsEmpty() async throws {
        let hvf = try seedMachineTree()
        let aside = hvf.path + StorageLocation.oldDataSuffix
        let target = root.appendingPathComponent("ext/micropod")
        try await StorageLocation.apply(root: target.path, migrate: true, paths: paths, control: { _ in })
        // An emptied or replaced volume is mounted at the same path.
        let moved = target.appendingPathComponent("micropod/hvf")
        try StorageLocation.removeTree(at: moved.path)
        try FileManager.default.createDirectory(at: moved, withIntermediateDirectories: true)
        XCTAssertThrowsError(try StorageLocation.removeOldData(paths: paths)) { error in
            XCTAssertTrue("\(error)".contains("which is empty now"), "\(error)")
        }
        XCTAssertThrowsError(try StorageLocation.removeTree(.movedAside(tree: "hvf"), paths: paths))
        XCTAssertTrue(FileManager.default.fileExists(atPath: aside))
    }

    func testResetAbandonsAnUnfinishedMoveSoALaterSetStartsFresh() async throws {
        let hvf = try seedMachineTree()
        let first = root.appendingPathComponent("ext/first")
        try await StorageLocation.apply(root: first.path, migrate: true, paths: paths, control: { _ in })
        let earlier = first.appendingPathComponent("micropod/hvf")
        let second = root.appendingPathComponent("ext/second")
        do {
            try await StorageLocation.apply(
                root: second.path, migrate: true, paths: paths, control: { _ in },
                checkpoint: { tree, step in if tree == "hvf" && step == "link-removed" { throw Cut() } })
            XCTFail("the cut did not happen")
        } catch is Cut {}
        // Repaired by hand: the default path points at A again. Then a reset.
        try FileManager.default.createSymbolicLink(at: hvf, withDestinationURL: earlier)
        try await StorageLocation.reset(migrate: true, paths: paths, control: { _ in })
        XCTAssertEqual(StorageLocation.loadJournal(paths)?.abandoned, true)
        XCTAssertEqual(try String(contentsOf: hvf.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk")

        // Following the notes: the old original and the stale copy go; set again.
        try StorageLocation.removeTree(at: hvf.path + StorageLocation.oldDataSuffix)
        try StorageLocation.removeTree(at: second.path)
        try await StorageLocation.apply(root: second.path, migrate: true, paths: paths, control: { _ in })
        let moved = second.appendingPathComponent("micropod/hvf")
        XCTAssertEqual(try FileManager.default.destinationOfSymbolicLink(atPath: hvf.path), moved.path)
        XCTAssertEqual(try String(contentsOf: moved.appendingPathComponent("disk.ext4"), encoding: .utf8), "vm-disk")
        let journal = StorageLocation.loadJournal(paths)
        XCTAssertEqual(journal?.finished, true)
        XCTAssertNil(journal?.abandoned, "a fresh journal, not the abandoned one")
        XCTAssertNil(journal?.unlinking?["hvf"], "nothing resumed from the old move")
    }

    // MARK: - Drive discovery

    private func vol(
        _ name: String, at mount: String, format: String = "apfs", uuid: String? = nil,
        internal isInternalDisk: Bool = false, removable: Bool = false, free: Int64 = 100 << 30,
        total: Int64 = 500 << 30
    ) -> StorageLocation.Volume {
        StorageLocation.Volume(
            mountPoint: URL(fileURLWithPath: mount), name: name, format: format, availableBytes: free,
            totalBytes: total, isInternal: isInternalDisk, isRemovable: removable, uuid: uuid)
    }

    private func desc(
        _ v: StorageLocation.Volume, local: Bool = true, readOnly: Bool = false, root: Bool = false,
        image: Bool = false
    ) -> StorageLocation.VolumeDescriptor {
        StorageLocation.VolumeDescriptor(
            volume: v, isLocal: local, isReadOnly: readOnly, isRootFileSystem: root, isDiskImage: image)
    }

    func testClassificationKeepsDrivesAndHidesSystemBackupImageAndNetworkVolumes() {
        let home = vol("Macintosh HD - Data", at: "/System/Volumes/Data", uuid: "HOME", internal: true)
        let descriptors = [
            desc(vol("Macintosh HD", at: "/", internal: true), readOnly: true, root: true),
            desc(home),
            desc(vol("Preboot", at: "/System/Volumes/Preboot", internal: true)),
            desc(vol("Recovery", at: "/Volumes/Recovery", internal: true)),
            desc(vol("Backups of Ben's Mac", at: "/Volumes/Backups of Ben's Mac", uuid: "TM")),
            desc(vol("Installer", at: "/Volumes/Installer", uuid: "DMG"), image: true),
            desc(vol("share", at: "/Volumes/share", format: "smbfs", uuid: "NET"), local: false),
            desc(vol("Archive", at: "/Volumes/Archive", format: "exfat", uuid: "EXF")),
            desc(vol("Rig SSD", at: "/Volumes/Rig SSD", uuid: "SSD")),
            desc(vol("SD", at: "/Volumes/SD", uuid: "SDC", removable: true)),
            desc(vol("Rig SSD", at: "/Volumes/Rig SSD", uuid: "SSD")),  // reported twice
        ]
        let picked = StorageLocation.classify(descriptors, homeVolume: home.mountPoint)
        XCTAssertEqual(picked.map(\.name), ["Macintosh HD - Data", "Archive", "Rig SSD", "SD"])
        XCTAssertEqual(picked.map(\.kind), [.internal, .external, .external, .removable])
        XCTAssertNotNil(picked[1].unusableReason, "exFAT is listed but cannot hold the data")
        XCTAssertNil(picked[2].unusableReason)
        XCTAssertEqual(picked[2].defaultFolder.path, "/Volumes/Rig SSD/Micropod")
    }

    func testDiskImageMountPointsComeFromHdiutil() throws {
        let plist: [String: Any] = [
            "images": [
                ["system-entities": [["dev-entry": "/dev/disk9"], ["mount-point": "/Volumes/Installer/"]]],
                ["system-entities": [["mount-point": "/Volumes/Other"]]],
            ]
        ]
        let data = try PropertyListSerialization.data(fromPropertyList: plist, format: .xml, options: 0)
        XCTAssertEqual(StorageLocation.parseDiskImageMountPoints(data), ["/Volumes/Installer", "/Volumes/Other"])
        XCTAssertEqual(StorageLocation.parseDiskImageMountPoints(Data("junk".utf8)), [])
    }

    func testSetTargetResolvesPathNameOrUUID() {
        let drives = [vol("Rig SSD", at: "/Volumes/Rig SSD", uuid: "ABCD-1234")]
        XCTAssertEqual(StorageLocation.resolveTarget("/Volumes/X/data", volumes: drives), "/Volumes/X/data")
        XCTAssertEqual(StorageLocation.resolveTarget("Rig SSD", volumes: drives), "/Volumes/Rig SSD/Micropod")
        XCTAssertEqual(StorageLocation.resolveTarget("rig ssd", volumes: drives), "/Volumes/Rig SSD/Micropod")
        XCTAssertEqual(StorageLocation.resolveTarget("abcd-1234", volumes: drives), "/Volumes/Rig SSD/Micropod")
        XCTAssertNil(StorageLocation.resolveTarget("Nope", volumes: drives))
    }

    func testConfigRemembersTheDriveByUUIDAndFollowsItsMountPoint() {
        let drive = vol("Rig SSD", at: "/Volumes/Rig SSD", uuid: "ABCD")
        let config = StorageLocation.Config.at(URL(fileURLWithPath: "/Volumes/Rig SSD/Micropod"), on: drive)
        XCTAssertEqual(config.volumeUUID, "ABCD")
        XCTAssertEqual(config.relativePath, "Micropod")
        // Remounted as "Rig SSD 1" (another volume took the name), then renamed.
        let moved = vol("Rig SSD", at: "/Volumes/Rig SSD 1", uuid: "abcd")
        XCTAssertEqual(config.resolvedRoot(mounted: [moved]), "/Volumes/Rig SSD 1/Micropod")
        XCTAssertEqual(config.resolvedRoot(mounted: []), "/Volumes/Rig SSD/Micropod", "unmounted: as recorded")
        // The internal disk keeps no volume identity.
        let internalDisk = vol("Data", at: "/System/Volumes/Data", uuid: "HOME", internal: true)
        XCTAssertNil(StorageLocation.Config.at(URL(fileURLWithPath: "/Users/me/x"), on: internalDisk).volumeUUID)
    }

    func testDisconnectedDriveAndRemountAreReportedAndRelinked() throws {
        // Data "moved" to a drive that was mounted at <root>/old-mount.
        let oldMount = root.appendingPathComponent("old-mount")
        let newMount = root.appendingPathComponent("new-mount")
        let target = oldMount.appendingPathComponent("Micropod")
        for (_, source, dest) in paths.trees(under: target) {
            try seed(dest)
            try FileManager.default.createDirectory(
                at: source.deletingLastPathComponent(), withIntermediateDirectories: true)
            try FileManager.default.createSymbolicLink(at: source, withDestinationURL: dest)
        }
        try StorageLocation.saveConfig(
            .init(root: target.path, volumeUUID: "U1", volumeName: "Rig SSD", relativePath: "Micropod"), paths)

        let disconnected = StorageLocation.status(paths: paths, mounted: [])
        XCTAssertTrue(disconnected.driveDisconnected)
        XCTAssertTrue(disconnected.problems.first?.contains("Rig SSD is not connected") ?? false)

        // The drive comes back at another mount point.
        try FileManager.default.moveItem(at: oldMount, to: newMount)
        let drive = vol("Rig SSD", at: newMount.path, uuid: "U1")
        let remounted = StorageLocation.status(paths: paths, mounted: [drive])
        XCTAssertFalse(remounted.driveDisconnected)
        XCTAssertEqual(remounted.relinkTo, newMount.appendingPathComponent("Micropod").path)

        let relinked = try StorageLocation.relink(paths: paths, mounted: [drive])
        XCTAssertEqual(relinked.count, paths.trees(under: target).count)
        let after = StorageLocation.status(paths: paths, mounted: [drive])
        XCTAssertTrue(after.healthy, "\(after.problems)")
        XCTAssertNil(after.relinkTo)
        XCTAssertTrue(
            FileManager.default.fileExists(atPath: paths.containerAppRoot.appendingPathComponent("data").path))
    }

    func testMoveRefusesBeforeStoppingWhenTheDataDoesNotFit() async throws {
        try seed(paths.containerAppRoot)
        let control = Control()
        let target = root.appendingPathComponent("ext/micropod")
        do {
            try await StorageLocation.apply(
                root: target.path, migrate: true, paths: paths, control: { try await control($0) },
                estimate: { _ in Int64.max / 4 })
            XCTFail("expected a refusal")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("free"), "\(error)")
        }
        XCTAssertEqual(control.calls, [], "the runtime was never stopped")
        XCTAssertEqual(StorageLocation.requiredBytes(forData: 100 << 30), (100 << 30) + (10 << 30))
        XCTAssertEqual(StorageLocation.requiredBytes(forData: 1 << 30), (1 << 30) + (5 << 30))
    }
}
