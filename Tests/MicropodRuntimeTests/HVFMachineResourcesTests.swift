import Darwin
import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// `micropod machine resources|resize` and RigService's sizing on throwaway
/// roots: bounds from a stated Mac, every refusal before anything is written,
/// what is written where, what a restart applies, and a resize whose first
/// boot fails going back to the size before it. No VM boots: the supervisor
/// runs scripted VMMs and the disk grow a VMM that exits at once.
final class HVFMachineResourcesTests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout { HVFMachineLayout(root: root) }
    private let gib: UInt64 = 1 << 30

    /// 18 cores, 128 GiB, 1 TiB free of 2 TiB: room to grow, deterministic.
    private let host = HVFMachineResources.Host(
        cpus: 18, memoryBytes: 128 << 30, volumeFreeBytes: 1 << 40, volumeTotalBytes: 2 << 40)

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp/mpres-t-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
        try HVFMachineConfig().save(to: layout.config)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: root)
    }

    /// A sparse image of `bytes` whose ext4 superblock says the same size.
    private func image(_ url: URL, bytes: UInt64) throws {
        FileManager.default.createFile(atPath: url.path, contents: nil)
        let handle = try FileHandle(forWritingTo: url)
        defer { try? handle.close() }
        var sb = [UInt8](repeating: 0, count: 1024)
        let blocks = bytes / 4096
        for i in 0..<4 { sb[0x04 + i] = UInt8((blocks >> (8 * UInt64(i))) & 0xff) }
        sb[0x18] = 2
        sb[0x38] = 0x53
        sb[0x39] = 0xEF
        try handle.seek(toOffset: 1024)
        handle.write(Data(sb))
        try handle.truncate(atOffset: bytes)
    }

    /// The payload's resize2fs: a disk can grow only with it.
    private var resize2fs: URL { layout.tools.appendingPathComponent("e2fsprogs/resize2fs") }

    private func installGrowTools() throws {
        try FileManager.default.createDirectory(
            at: resize2fs.deletingLastPathComponent(), withIntermediateDirectories: true)
        XCTAssertTrue(FileManager.default.createFile(atPath: resize2fs.path, contents: Data("x".utf8)))
        XCTAssertEqual(chmod(resize2fs.path, 0o755), 0)
    }

    private func config() throws -> HVFMachineConfig { try HVFMachineConfig.load(from: layout.config) }
    private func record() throws -> HVFMachineResources.Record { try HVFMachineResources.loadRecord(layout) }

    private func report() -> HVFMachineResources.Report {
        HVFMachineResources.report(layout: layout, capacity: nil, inspector: FakeInspector(), host: host)
    }

    private func apply(_ change: HVFMachineResources.Change, dryRun: Bool = false) throws -> HVFMachineResources.Applied
    {
        try HVFMachineResources.apply(
            change, layout: layout, capacity: nil, dryRun: dryRun, inspector: FakeInspector(), host: host)
    }

    // MARK: Bounds

    /// The live rig's numbers: 18 cores, 128 GiB, two 96 GiB disks (94 and
    /// 24 GiB written), 248 GiB free of a 1858 GiB volume.
    private func rigInputs(record: HVFMachineResources.Record = .init()) -> HVFMachineResources.Inputs {
        HVFMachineResources.Inputs(
            config: HVFMachineConfig(cpus: 16, memoryMiB: 49152, cache: HVFMachineCachePolicy(maxBytes: 28 << 30)),
            phase: .running, running: true, runningSize: .init(cpus: 16, memoryMiB: 49152),
            disks: [
                .os: .init(imageBytes: 96 << 30, filesystemBytes: 96 << 30, allocatedBytes: 94 << 30),
                .cache: .init(imageBytes: 96 << 30, filesystemBytes: 96 << 30, allocatedBytes: 24 << 30),
            ],
            record: record,
            host: .init(cpus: 18, memoryBytes: 128 << 30, volumeFreeBytes: 248 << 30, volumeTotalBytes: 1858 << 30),
            capacity: .with {
                $0.usage.cpuBusyCpus = 3.2
                $0.usage.memoryUsedBytes = 21 << 30
                $0.osDisk = .with {
                    $0.totalBytes = 96 << 30
                    $0.freeBytes = 26 << 30
                }
                $0.cacheDisk = .with {
                    $0.totalBytes = 96 << 30
                    $0.freeBytes = 73 << 30
                }
                $0.containers.running = 5
            })
    }

    func testBoundsComeFromTheMacAndTheDisksStillToBeWritten() throws {
        let r = HVFMachineResources.report(rigInputs())
        XCTAssertEqual(r.resources.map(\.kind), HVFMachineResources.Kind.allCases)
        let cpus = try XCTUnwrap(r[.cpus])
        XCTAssertEqual([cpus.min, cpus.max, cpus.configured, cpus.current], [1, 18, 16, 16])
        XCTAssertNil(cpus.pending)
        XCTAssertEqual(cpus.used, 3.2)
        XCTAssertEqual(cpus.applies, .restart)
        let memory = try XCTUnwrap(r[.memory])
        XCTAssertEqual(memory.min, 2 << 30)
        XCTAssertEqual(memory.max, 96 << 30, "128 GiB less a quarter kept for macOS")
        XCTAssertTrue(memory.bounds.contains("32 GiB kept for macOS"), memory.bounds)
        // 248 free − 92.9 kept (5% of the volume) − 74 the disks may still
        // write (2 + 72) = 81.1 GiB to grow into.
        XCTAssertEqual(r.disksUnwrittenBytes, 74 << 30)
        let os = try XCTUnwrap(r[.osDisk])
        XCTAssertEqual([os.min, os.configured, os.max], [96 << 30, 96 << 30, 177 << 30])
        XCTAssertEqual(os.used, Double(70 << 30))
        XCTAssertEqual(os.hostAllocatedBytes, 94 << 30)
        XCTAssertEqual(try XCTUnwrap(r[.cacheDisk]).max, 177 << 30)
        let budget = try XCTUnwrap(r[.cacheBudget])
        XCTAssertEqual([budget.configured, budget.min, budget.max], [28 << 30, 1 << 30, 96 << 30])
        XCTAssertEqual(budget.applies, .live)
        XCTAssertEqual(try XCTUnwrap(r[.cacheMinFree]).max, 48 << 30, "half the cache disk")
        XCTAssertEqual(r.containersRunning, 5)
        XCTAssertFalse(r.restartPending)

        // A recorded grow is spoken for: the other disk has less room.
        var record = HVFMachineResources.Record()
        record.disks["os"] = 128 << 30
        let grown = HVFMachineResources.report(rigInputs(record: record))
        let pending = try XCTUnwrap(grown[.osDisk])
        XCTAssertEqual([pending.min, pending.configured, pending.pending], [96 << 30, 128 << 30, 128 << 30])
        XCTAssertEqual(pending.max, 177 << 30, "its own target moves within the same room")
        XCTAssertEqual(try XCTUnwrap(grown[.cacheDisk]).max, 145 << 30)
        XCTAssertTrue(grown.restartPending)
    }

    func testEveryRefusalIsNamedAndTheDisksShareTheirRoom() {
        let r = HVFMachineResources.report(rigInputs())
        func problems(_ change: HVFMachineResources.Change) -> String {
            HVFMachineResources.validate(change, against: r).joined(separator: " | ")
        }
        XCTAssertTrue(problems(.init(osDiskBytes: 64 << 30)).contains("never shrunk"))
        XCTAssertTrue(problems(.init(cpus: 32)).contains("must be 1 to 18"), problems(.init(cpus: 32)))
        XCTAssertTrue(problems(.init(memoryBytes: 100 << 30)).contains("must be 2 GiB to 96 GiB"))
        XCTAssertTrue(problems(.init(memoryBytes: (4 << 30) + 1)).contains("whole number of MiB"))
        XCTAssertTrue(problems(.init(memoryBytes: 1 << 30)).contains("must be 2 GiB"))
        XCTAssertTrue(problems(.init(cacheBudgetBytes: 200 << 30)).contains("or 0 (off)"))
        let both = problems(.init(osDiskBytes: 170 << 30, cacheDiskBytes: 170 << 30))
        XCTAssertTrue(both.contains("together needs more than"), both)
        XCTAssertEqual(problems(.init(osDiskBytes: 170 << 30)), "", "one disk alone fits")
        XCTAssertEqual(problems(.init(cpus: 16, memoryBytes: 48 << 30)), "", "what the next start gets is no change")
        XCTAssertEqual(problems(.init(cacheBudgetBytes: 0, cacheMaxAgeDays: 0, cacheMinFreeBytes: 0)), "")
        XCTAssertEqual(problems(.init(cpus: 12, memoryBytes: 64 << 30, cacheBudgetBytes: 32 << 30)), "")
    }

    func testTheRunningSizeComesFromTheStateElseTheVMMArgv() {
        XCTAssertEqual(
            HVFMachineResources.size(arguments: ["--disk", "d", "--cpus", "16", "--memory-mib", "49152", "--quiet"]),
            .init(cpus: 16, memoryMiB: 49152))
        XCTAssertNil(HVFMachineResources.size(arguments: ["--cpus", "16"]))
        var state = HVFMachineState(phase: .running, supervisorPID: 1, vmmPID: 77, vmmStartSeconds: 100)
        let inspector = FakeInspector()
        inspector.add(
            HVFProcessFacts(
                pid: 77, executablePath: "/x/micropod-vmm", arguments: ["--cpus", "8", "--memory-mib", "8192"],
                startSeconds: 100))
        XCTAssertEqual(
            HVFMachineResources.runningSize(state: state, inspector: inspector), .init(cpus: 8, memoryMiB: 8192))
        state.vmmStartSeconds = 99
        XCTAssertNil(HVFMachineResources.runningSize(state: state, inspector: inspector), "a recycled pid")
        state.cpus = 6
        state.memoryMiB = 6144
        XCTAssertEqual(
            HVFMachineResources.runningSize(state: state, inspector: inspector), .init(cpus: 6, memoryMiB: 6144),
            "the supervisor's record first")
        state.phase = .stopped
        XCTAssertNil(HVFMachineResources.runningSize(state: state, inspector: inspector))
    }

    // MARK: Changing

    func testADryRunWritesNothingAndAChangeLandsWhereEachPartApplies() throws {
        try installGrowTools()
        try image(layout.disk, bytes: 32 << 30)
        try image(layout.cacheDisk, bytes: 16 << 30)
        let original = try Data(contentsOf: layout.config)
        let change = HVFMachineResources.Change(
            cpus: 8, memoryBytes: 8 << 30, osDiskBytes: 48 << 30, cacheBudgetBytes: 8 << 30)

        let dry = try apply(change, dryRun: true)
        XCTAssertTrue(dry.dryRun)
        XCTAssertEqual(dry.changes.count, 4, "\(dry.changes)")
        XCTAssertTrue(dry.changes.contains("vCPUs 4 → 8 at the next start"), "\(dry.changes)")
        XCTAssertEqual(try Data(contentsOf: layout.config), original, "a dry run writes nothing")
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.resourcesRecord.path))
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.configBeforeResize.path))
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.resourcesLock.path), "not even a lock file")

        let applied = try apply(change)
        XCTAssertFalse(applied.dryRun)
        let saved = try config()
        XCTAssertEqual([saved.cpus, saved.memoryMiB], [8, 8192])
        XCTAssertEqual(saved.cache?.maxBytes, 8 << 30)
        XCTAssertEqual(try Data(contentsOf: layout.configBeforeResize), original, "the file before is kept")
        let kept = try record()
        XCTAssertEqual(kept.disks, ["os": 48 << 30])
        XCTAssertEqual(kept.previous, .init(cpus: 4, memoryMiB: 4096))
        XCTAssertEqual(kept.target, .init(cpus: 8, memoryMiB: 8192))
        XCTAssertEqual(HVFMachineDisks.sizes(.os, layout: layout)?.imageBytes, 32 << 30, "grown only at a start")
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: layout.cachePolicyFile.path),
            "no supervisor runs: the next launch renders the policy")
        let r = applied.report
        XCTAssertEqual(r[.cpus]?.pending, 8, "stopped: the change waits for the next start")
        XCTAssertEqual(r[.osDisk]?.pending, 48 << 30)
        XCTAssertEqual(r[.osDisk]?.min, 32 << 30)
        XCTAssertNil(r[.cacheBudget]?.pending, "the budget applied")
        XCTAssertFalse(r.restartPending, "nothing runs to restart")

        // Back to the size that booted: nothing waits for vCPUs or memory.
        _ = try apply(.init(cpus: 4, memoryBytes: 4 << 30))
        XCTAssertNil(try record().target)
        XCTAssertNil(try record().previous)
        // The disk's own size drops its grow; an empty record is removed.
        _ = try apply(.init(osDiskBytes: 32 << 30))
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.resourcesRecord.path))

        // Refused as a whole: nothing changes.
        let before = try Data(contentsOf: layout.config)
        XCTAssertThrowsError(try apply(.init(cpus: 6, osDiskBytes: 16 << 30))) { error in
            XCTAssertTrue("\(error)".contains("never shrunk"), "\(error)")
            XCTAssertTrue("\(error)".contains("nothing was changed"), "\(error)")
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), before)
    }

    func testADiskCannotBeAskedToGrowWithoutThePayloadsResize2fs() throws {
        try image(layout.disk, bytes: 32 << 30)
        XCTAssertEqual(report()[.osDisk]?.applies, .unavailable)
        XCTAssertTrue(report()[.osDisk]?.unavailable?.contains("no e2fsprogs") == true)
        XCTAssertThrowsError(try apply(.init(osDiskBytes: 48 << 30))) { error in
            XCTAssertTrue("\(error)".contains("cannot be changed"), "\(error)")
        }
        XCTAssertEqual(try apply(.init(cpus: 2)).changes, ["vCPUs 4 → 2 at the next start"], "the rest still can")
    }

    func testABudgetChangeReachesARunningGuestAtOnce() throws {
        try image(layout.disk, bytes: 32 << 30)
        let held = try XCTUnwrap(try HVFFileLock.acquire(layout.supervisorLock, wait: .zero))
        defer { held.release() }
        try HVFMachineState(phase: .running, supervisorPID: getpid()).save(to: layout.state)
        let applied = try apply(.init(cacheBudgetBytes: 12 << 30, cacheMaxAgeDays: 7))
        XCTAssertEqual(applied.changes, ["cache budget off → 12 GiB now", "cache max age off → 7 days now"])
        let rendered = try String(contentsOf: layout.cachePolicyFile, encoding: .utf8)
        XCTAssertTrue(rendered.contains("\"maxBytes\" : \(12 << 30)"), rendered)
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.resourcesRecord.path), "nothing waits")
    }

    func testRevertDropsWhatWaitsBackToWhatRuns() throws {
        try installGrowTools()
        try image(layout.disk, bytes: 32 << 30)
        _ = try apply(.init(cpus: 8, osDiskBytes: 40 << 30))
        // Stopped: back to the size before the change that never booted.
        let reverted = try HVFMachineResources.revertPending(
            layout: layout, capacity: nil, inspector: FakeInspector(), host: host)
        XCTAssertEqual(
            reverted.changes, ["vCPUs 8 → 4 (what it had)", "OS disk: the grow to 40 GiB is dropped; it stays 32 GiB"])
        XCTAssertEqual(try config().cpus, 4)
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.resourcesRecord.path))

        // Running with 6: back to 6, whatever machine.json said.
        var edited = try config()
        edited.cpus = 10
        try edited.save(to: layout.config)
        let held = try XCTUnwrap(try HVFFileLock.acquire(layout.supervisorLock, wait: .zero))
        defer { held.release() }
        var state = HVFMachineState(phase: .running, supervisorPID: getpid())
        state.cpus = 6
        state.memoryMiB = 4096
        try state.save(to: layout.state)
        XCTAssertEqual(report()[.cpus]?.pending, 10)
        XCTAssertEqual(report()[.cpus]?.current, 6)
        _ = try HVFMachineResources.revertPending(layout: layout, capacity: nil, inspector: FakeInspector(), host: host)
        XCTAssertEqual(try config().cpus, 6)
        let nothing = try HVFMachineResources.revertPending(
            layout: layout, capacity: nil, inspector: FakeInspector(), host: host)
        XCTAssertEqual(nothing.warnings, ["nothing waits for a restart"])
    }

    // MARK: At the next start

    func testAGrowThatFailsIsRecordedAndDroppedAndOneThatCannotStartWaits() async throws {
        try installGrowTools()
        try image(layout.disk, bytes: 32 << 30)
        _ = try apply(.init(osDiskBytes: 48 << 30))
        // The payload changed to one without e2fsprogs: refused before
        // anything is cloned, and the grow waits for one that has it.
        try FileManager.default.removeItem(at: resize2fs)
        let waits = await HVFMachineResources.growPendingDisks(layout: layout)
        XCTAssertTrue(waits?.contains("waits for the next start") == true, waits ?? "nil")
        XCTAssertEqual(try record().disks, ["os": 48 << 30])
        XCTAssertEqual(try record().outcome?.failed, true)

        // A payload whose maintenance boot fails: the disk is unchanged and
        // the grow is dropped, so the next start does not repeat it.
        let fm = FileManager.default
        try fm.createDirectory(
            at: layout.tools.appendingPathComponent("e2fsprogs"), withIntermediateDirectories: true)
        for (url, body) in [
            (layout.vmm, "#!/bin/sh\nexit 3\n"), (layout.tools.appendingPathComponent("e2fsprogs/resize2fs"), "x"),
            (layout.kernel, "x"), (layout.initrd, "x"),
        ] {
            XCTAssertTrue(fm.createFile(atPath: url.path, contents: Data(body.utf8)))
            XCTAssertEqual(chmod(url.path, 0o755), 0)
        }
        let failed = await HVFMachineResources.growPendingDisks(layout: layout)
        XCTAssertTrue(failed?.contains("failed, the disks are unchanged") == true, failed ?? "nil")
        XCTAssertEqual(try record().disks, [:])
        XCTAssertEqual(try record().outcome?.failed, true)
        XCTAssertEqual(HVFMachineDisks.sizes(.os, layout: layout)?.imageBytes, 32 << 30)
        XCTAssertFalse(try fm.contentsOfDirectory(atPath: root.path).contains { $0.hasPrefix(".grow-") })
        let again = await HVFMachineResources.growPendingDisks(layout: layout)
        XCTAssertNil(again, "nothing waits now")
        XCTAssertEqual(report()[.osDisk]?.pending, nil)
        XCTAssertTrue(report().notes.contains { $0.contains("failed, the disks are unchanged") })
    }

    private func supervisor(_ launcher: FakeLauncher, log: LogRecorder) throws -> HVFMachineSupervisor {
        HVFMachineSupervisor(
            layout: layout, config: try config(), policy: .fast, launcher: launcher, inspector: FakeInspector(),
            readiness: { _ in launcher.currentIsReady }, log: { log.append($0) }, pid: 4242)
    }

    /// A failure bound: returns as soon as `condition` holds.
    private func waitFor(_ what: String, _ condition: () throws -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(60)
        while !(try condition()) {
            guard ContinuousClock.now < deadline else { return XCTFail("timed out waiting for \(what)") }
            try await Task.sleep(for: .milliseconds(5))
        }
    }

    func testAResizeWhoseFirstBootFailsGoesBackToTheSizeBeforeIt() async throws {
        _ = try apply(.init(cpus: 8, memoryBytes: 8 << 30))
        let launcher = FakeLauncher([.crashImmediately(code: 2), .healthy])
        let log = LogRecorder()
        let supervisor = try supervisor(launcher, log: log)
        let run = Task { try await supervisor.run() }
        try await waitFor("the fallback to answer") {
            launcher.launchCount == 2 && (try? HVFMachineState.load(from: layout.state))?.phase == .running
        }
        func flag(_ argv: [String], _ name: String) -> String? {
            argv.firstIndex(of: name).map { argv[$0 + 1] }
        }
        XCTAssertEqual(flag(launcher.arguments[0], "--cpus"), "8")
        XCTAssertEqual(flag(launcher.arguments[1], "--cpus"), "4")
        XCTAssertEqual(flag(launcher.arguments[1], "--memory-mib"), "4096")
        XCTAssertEqual([try config().cpus, try config().memoryMiB], [4, 4096], "machine.json went back too")
        let state = try XCTUnwrap(try HVFMachineState.load(from: layout.state))
        XCTAssertEqual([state.cpus, state.memoryMiB], [4, 4096])
        let outcome = try XCTUnwrap(try record().outcome)
        XCTAssertTrue(outcome.failed)
        XCTAssertTrue(
            outcome.detail.contains("To try again: `micropod machine resize --cpus 8 --memory 8192m`"), outcome.detail)
        XCTAssertNil(try record().target)
        XCTAssertTrue(log.lines.contains { $0.contains("relaunching with 4 vCPU") }, "\(log.lines)")
        supervisor.requestStop()
        _ = try await run.value
    }

    func testABootWithANewSizeProvesIt() async throws {
        _ = try apply(.init(cpus: 8))
        let launcher = FakeLauncher([.healthy])
        let supervisor = try supervisor(launcher, log: LogRecorder())
        let run = Task { try await supervisor.run() }
        try await waitFor("ready") { (try? self.record().target) == nil }
        XCTAssertEqual(try record().outcome?.detail, "booted with 8 vCPU and 4 GiB")
        XCTAssertEqual(try record().outcome?.failed, false)
        XCTAssertNil(HVFMachineResources.fallback(layout: layout, config: try config()), "nothing to go back to")
        XCTAssertEqual(try XCTUnwrap(try HVFMachineState.load(from: layout.state)).cpus, 8)
        supervisor.requestStop()
        _ = try await run.value
        // A crash after the boot answered is relaunched with the same size.
        XCTAssertEqual(try config().cpus, 8)
    }

    // MARK: Messages

    func testTheMessageCarriesEveryResourceInOrder() throws {
        var record = HVFMachineResources.Record()
        record.disks["cache"] = 128 << 30
        record.outcome = .init(at: Date(timeIntervalSince1970: 0), failed: true, detail: "it failed")
        let message = HVFMachineResources.report(rigInputs(record: record)).message
        XCTAssertEqual(
            message.resources.map(\.name),
            ["cpus", "memory", "os_disk", "cache_disk", "cache_budget", "cache_max_age", "cache_min_free"])
        XCTAssertEqual(message.resources.map(\.unit), ["vcpus", "bytes", "bytes", "bytes", "bytes", "days", "bytes"])
        let cache = try XCTUnwrap(message.resources.first { $0.name == "cache_disk" })
        XCTAssertEqual(cache.pending, 128 << 30)
        XCTAssertEqual(cache.applies, "restart")
        XCTAssertFalse(message.resources[0].hasPending)
        XCTAssertTrue(message.restartPending)
        XCTAssertEqual(message.phase, "running")
        XCTAssertEqual(message.host.memoryReserveBytes, 32 << 30)
        XCTAssertEqual(message.containersRunning, 5)
        XCTAssertEqual(message.lastOutcome, "it failed")
        XCTAssertTrue(message.lastOutcomeFailed)
        XCTAssertEqual(message.lastOutcomeAt, "1970-01-01T00:00:00Z")
    }

    func testGrowingCacheDiskWarnsAboutStaleCacheBudget() throws {
        let r = HVFMachineResources.report(rigInputs())
        // rigInputs has 28 GiB budget on a 96 GiB cache disk -> report notes it.
        XCTAssertTrue(
            r.notes.contains { $0.contains("cache budget (28 GiB)") && $0.contains("--cache-budget 72g") },
            "\(r.notes)")

        // Growing the cache disk without updating --cache-budget warns clearly.
        let warn = HVFMachineResources.warnings(.init(cacheDiskBytes: 128 << 30), before: r)
        XCTAssertTrue(
            warn.contains { $0.contains("cache budget is still 28 GiB") && $0.contains("--cache-budget 96g") },
            "\(warn)")

        // Passing --cache-budget alongside --cache-disk suppresses the stale-budget warning.
        let noWarn = HVFMachineResources.warnings(
            .init(cacheDiskBytes: 128 << 30, cacheBudgetBytes: 96 << 30), before: r)
        XCTAssertFalse(noWarn.contains { $0.contains("cache budget is still") }, "\(noWarn)")
    }
}
