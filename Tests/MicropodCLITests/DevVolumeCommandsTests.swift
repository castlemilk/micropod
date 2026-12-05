import Darwin
import Foundation
import XCTest

@testable import MicropodCLI

/// `micropod storage dev-volume` without a projects tree, with the engine's
/// runtime data, engine shares and dry runs. Nothing here provisions a volume:
/// the checks cover argument rules, the reports and the engine hand-off.
final class DevVolumeCommandsTests: XCTestCase {
    private var root: URL!

    override func setUpWithError() throws {
        let temp = DevVolumeMigration.physical(FileManager.default.temporaryDirectory.path)
        root = URL(fileURLWithPath: temp).appendingPathComponent("devvol-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: root)
    }

    private func directory(_ name: String) throws -> String {
        let url = root.appendingPathComponent(name)
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        return url.path
    }

    private func volume(engine: Bool?, trees: [DevVolume.Tree] = []) -> DevVolume {
        DevVolume(
            token: UUID(), containerID: UUID(), encrypted: false, caseSensitive: false, trees: trees, engine: engine)
    }

    func testProvisioningNeedsAnySelectionNotProjects() throws {
        XCTAssertThrowsError(
            try DevVolumeCommands.Arguments(["plan", "--unencrypted"], isRig: false), "an empty selection is refused")
        let engineOnly = try DevVolumeCommands.Arguments(["create", "--engine", "--unencrypted"], isRig: false)
        XCTAssertTrue(engineOnly.engine)
        XCTAssertTrue(engineOnly.unencrypted)
        XCTAssertNil(engineOnly.projects)

        let cache = try directory("go-build")
        let state = try directory("state")
        let cachesOnly = try DevVolumeCommands.Arguments(
            ["plan", "--go-build-cache", cache, "--state-dir", state], isRig: false)
        let trees = try cachesOnly.selectedTrees()
        XCTAssertEqual(trees.map(\.name), ["go-build-cache"])
        XCTAssertEqual(trees.map(\.source), [cache])
    }

    func testEngineDataOrARigNeedsAnExplicitEncryptionChoice() throws {
        for args in [["create", "--engine"], ["plan", "--engine"]] {
            XCTAssertThrowsError(try DevVolumeCommands.Arguments(args, isRig: false)) { error in
                XCTAssertTrue("\(error.localizedDescription)".contains("stays locked after every restart"))
            }
        }
        let cache = try directory("go-build")
        XCTAssertThrowsError(
            try DevVolumeCommands.Arguments(["create", "--go-build-cache", cache], isRig: true),
            "a rig chooses explicitly")
        XCTAssertNoThrow(try DevVolumeCommands.Arguments(["create", "--go-build-cache", cache], isRig: false))
        let encrypted = try DevVolumeCommands.Arguments(["create", "--engine", "--encrypted"], isRig: true)
        XCTAssertFalse(encrypted.unencrypted)
        XCTAssertTrue(encrypted.encryptionChosen)
        XCTAssertTrue(
            try DevVolumeCommands.Arguments(["create", "--engine", "--unencrypted"], isRig: true).unencrypted)
        XCTAssertThrowsError(
            try DevVolumeCommands.Arguments(["create", "--engine", "--encrypted", "--unencrypted"], isRig: false))
        XCTAssertThrowsError(try DevVolumeCommands.Arguments(["migrate", "--encrypted"], isRig: false))
    }

    func testAddingTheEngineToAnEncryptedVolumeNeedsAnExplicitChoice() throws {
        let encrypted = DevVolume(
            token: UUID(), containerID: UUID(), encrypted: true, caseSensitive: false, trees: [], engine: nil)
        let plain = DevVolume(
            token: UUID(), containerID: UUID(), encrypted: false, caseSensitive: false, trees: [], engine: nil)
        let add = try DevVolumeCommands.Arguments(["add", "--engine"])
        let refusal = try XCTUnwrap(DevVolumeCommands.engineRefusal(encrypted, add))
        XCTAssertTrue(refusal.contains("will not start unattended") && refusal.contains("--encrypted"), refusal)
        XCTAssertNil(DevVolumeCommands.engineRefusal(plain, add), "an unencrypted volume needs no choice")
        let accepted = try DevVolumeCommands.Arguments(["add", "--engine", "--encrypted"])
        XCTAssertNil(DevVolumeCommands.engineRefusal(encrypted, accepted))
        XCTAssertNil(
            DevVolumeCommands.engineRefusal(encrypted, try DevVolumeCommands.Arguments(["add", "--npm-cache", "/x"])),
            "only the engine's data needs it")
        XCTAssertThrowsError(try DevVolumeCommands.Arguments(["add", "--engine", "--unencrypted"]))
    }

    func testStatusNamesALockedEngineVolume() {
        let locked = DevVolumeEngine.unavailableNote(locked: true)
        XCTAssertTrue(locked.contains("which is locked") && locked.contains("dev-volume mount` unlocks it"), locked)
        XCTAssertTrue(DevVolumeEngine.unavailableNote(locked: false).contains("not mounted"))
    }

    func testAddCachesIsAnAliasOfAddAndTakesTheEngine() throws {
        let add = try DevVolumeCommands.Arguments(["add-caches", "--engine"])
        XCTAssertEqual(add.action, "add")
        XCTAssertTrue(add.engine)
        XCTAssertThrowsError(try DevVolumeCommands.Arguments(["add"]), "add needs a store or the engine")
        XCTAssertThrowsError(try DevVolumeCommands.Arguments(["add", "--projects", "/tmp/x"]))
    }

    func testDryRunAndTreeBelongToTheActionsThatUseThem() throws {
        XCTAssertTrue(try DevVolumeCommands.Arguments(["migrate", "--dry-run"]).dryRun)
        XCTAssertTrue(try DevVolumeCommands.Arguments(["restore", "--dry-run"]).dryRun)
        let share = try DevVolumeCommands.Arguments(["share", "--tree", "projects", "--dry-run"])
        XCTAssertEqual(share.tree, "projects")
        XCTAssertTrue(share.dryRun)
        XCTAssertThrowsError(try DevVolumeCommands.Arguments(["status", "--dry-run"]))
        XCTAssertThrowsError(try DevVolumeCommands.Arguments(["migrate", "--engine"]))
        XCTAssertThrowsError(try DevVolumeCommands.Arguments(["migrate", "--dry-run", "--dry-run"]))
    }

    func testPlanReportsTheEngineAndTheSpaceItNeeds() throws {
        let opt = try DevVolumeCommands.Arguments(["plan", "--engine", "--unencrypted"], isRig: false)
        let (body, lines) = DevVolumeCommands.planReport(opt, trees: [], state: "/state", free: 10_000_000_000)
        XCTAssertEqual(body["engine"] as? Bool, true)
        XCTAssertEqual(body["encrypted"] as? Bool, false)
        XCTAssertEqual(body["freeBytes"] as? Int64, 10_000_000_000)
        XCTAssertTrue(lines.contains { $0.contains("micropod storage set") }, "\(lines)")
        XCTAssertTrue(lines.contains { $0.contains("Its original stays") }, "\(lines)")
        XCTAssertNotNil(try JSONSerialization.data(withJSONObject: body), "the JSON form serialises")
    }

    func testDryRunListsEachStepAndTheEngineCommand() throws {
        let projects = DevVolume.Tree(name: "projects", source: "/Users/u/projects")
        let record = volume(engine: true, trees: [projects])
        let engine = DevVolumeEngine.step(record, migrating: true, home: root.path)
        XCTAssertEqual(engine, ["storage", "set", DevVolumeEngine.root(record), "--migrate"])

        let (body, lines) = DevVolumeCommands.dryRunReport(
            record, migrating: true, pending: record.trees, engine: engine)
        XCTAssertEqual(body["dryRun"] as? Bool, true)
        XCTAssertEqual((body["trees"] as? [[String: Any]])?.count, 1)
        XCTAssertEqual((body["engine"] as? [String: Any])?["machineMustBeStopped"] as? Bool, true)
        XCTAssertTrue(lines.contains { $0.hasPrefix("copy /Users/u/projects to \(record.payload)/projects-") })
        XCTAssertTrue(lines.contains { $0.contains(projects.backup) }, "the retained original is named")
        XCTAssertTrue(lines.contains { $0.contains("micropod machine stop") })
        XCTAssertNotNil(try JSONSerialization.data(withJSONObject: body))

        let (_, idle) = DevVolumeCommands.dryRunReport(record, migrating: false, pending: [], engine: nil)
        XCTAssertEqual(idle, ["Nothing to restore."])
    }

    func testEngineStepFollowsTheRecordedStorageRoot() throws {
        let record = volume(engine: true)
        XCTAssertNil(DevVolumeEngine.step(volume(engine: nil), migrating: true, home: root.path))
        XCTAssertNil(DevVolumeEngine.step(record, migrating: false, home: root.path), "nothing to bring back")

        let micropod = root.appendingPathComponent(".micropod")
        try FileManager.default.createDirectory(at: micropod, withIntermediateDirectories: true)
        let config = try JSONSerialization.data(withJSONObject: ["root": DevVolumeEngine.root(record)])
        try config.write(to: micropod.appendingPathComponent("storage.json"))
        XCTAssertTrue(DevVolumeEngine.relocated(record, home: root.path))
        XCTAssertNil(DevVolumeEngine.step(record, migrating: true, home: root.path), "already on the volume")
        XCTAssertEqual(
            DevVolumeEngine.step(record, migrating: false, home: root.path), ["storage", "reset", "--migrate"])
    }

    func testMachineRunningFollowsTheSupervisorLock() throws {
        XCTAssertFalse(DevVolumeEngine.machineRunning(home: root.path), "no machine directory: not running")
        let run = root.appendingPathComponent(".micropod/hvf/run")
        try FileManager.default.createDirectory(at: run, withIntermediateDirectories: true)
        let lock = run.appendingPathComponent("supervisor.lock").path
        XCTAssertTrue(FileManager.default.createFile(atPath: lock, contents: nil))
        XCTAssertFalse(DevVolumeEngine.machineRunning(home: root.path), "an unheld lock: stopped")
        let fd = open(lock, O_RDONLY | O_CLOEXEC)
        XCTAssertGreaterThanOrEqual(fd, 0)
        defer { close(fd) }
        XCTAssertEqual(flock(fd, LOCK_EX | LOCK_NB), 0)
        XCTAssertTrue(DevVolumeEngine.machineRunning(home: root.path))
    }

    func testShareNamesFitTheVirtioFSTagAndGrantHostSocketBinds() {
        XCTAssertEqual(DevVolumeEngine.shareName("projects"), "dev-projects")
        XCTAssertEqual(DevVolumeEngine.shareName("Go Build"), "dev-go-build")
        let long = DevVolumeEngine.shareName(String(repeating: "x", count: 60))
        XCTAssertEqual(long.count, 28, "mp-vol-<name> must fit the 36-byte tag")
        XCTAssertNotNil(long.range(of: #"^[a-z0-9][a-z0-9_-]{0,31}$"#, options: .regularExpression))

        let tree = DevVolume.Tree(name: "projects", source: "/Users/u/projects")
        let record = volume(engine: nil, trees: [tree])
        let arguments = DevVolumeEngine.shareArguments(tree, volume: record)
        XCTAssertEqual(arguments.first, "--json", "the global flag precedes the command")
        XCTAssertEqual(Array(arguments[1...5]), ["machine", "volume", "share", "add", "dev-projects"])
        XCTAssertEqual(arguments[6], record.destination(tree))
        XCTAssertEqual(Array(arguments.suffix(2)), ["--default-access", "rw"])
    }

    func testRecordsFromBeforeTheEngineFieldStillDecode() throws {
        let record = volume(engine: nil, trees: [DevVolume.Tree(name: "projects", source: "/Users/u/projects")])
        let data = try JSONEncoder().encode(record)
        var object = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
        XCTAssertNil(object["engine"], "an unset engine is not written")
        object.removeValue(forKey: "engine")
        let decoded = try JSONDecoder().decode(DevVolume.self, from: JSONSerialization.data(withJSONObject: object))
        XCTAssertNil(decoded.engine)
        XCTAssertEqual(decoded.trees.map(\.name), ["projects"])

        let engine = try JSONDecoder().decode(DevVolume.self, from: JSONEncoder().encode(volume(engine: true)))
        XCTAssertEqual(engine.engine, true)
    }
}
