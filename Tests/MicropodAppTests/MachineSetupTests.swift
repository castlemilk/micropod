import Foundation
import MicropodCore
import MicropodRuntime
import XCTest

@testable import MicropodApp

/// The app's first run on a fresh install, or after an update on a Mac that
/// never set the engine up: the card says the engine is not set up yet and
/// offers one action, "Set up Micropod engine", which runs the CLI's
/// `micropod setup --autostart --docker --use` and shows its progress.
/// Onboarding leads with it, and the Apple runtime's Docker shim agent is
/// not started by default.
final class SetupMachineControl: MachineControlling, @unchecked Sendable {
    private let lock = NSLock()
    private var isInstalled = false

    var installed: Bool {
        get { lock.withLock { isInstalled } }
        set { lock.withLock { isInstalled = newValue } }
    }

    func status() async throws -> Micropod_V1_HVFMachineStatus {
        let installed = installed
        return .with {
            $0.installed = installed
            $0.readiness = installed ? "running" : "not-installed"
            if !installed {
                $0.missing = ["micropod-vmm", "Image", "disk.ext4"]
                $0.failureReason = "missing micropod-vmm, Image, disk.ext4"
            }
        }
    }
    func control(_ action: String, force: Bool) async throws -> Micropod_V1_HVFMachineStatus { try await status() }
    func setAutostart(_ enabled: Bool, force: Bool) async throws -> Micropod_V1_HVFMachineStatus {
        try await status()
    }
    func defaultRuntime() async throws -> String { "hvf" }
}

/// Setup as the CLI reports it: the `--events` lines it would print.
struct ScriptedSetup: MachineSetupRunning {
    var script: [HVFSetupEvent]
    var error: Error?
    /// What setup leaves behind once it ran (an installed engine).
    var whenDone: @Sendable () -> Void = {}

    func events() -> AsyncThrowingStream<HVFSetupEvent, Error> {
        AsyncThrowingStream { continuation in
            for event in script { continuation.yield(event) }
            whenDone()
            if let error {
                continuation.finish(throwing: error)
            } else {
                continuation.finish()
            }
        }
    }
}

@MainActor
final class MachineSetupTests: XCTestCase {
    private func finished(_ id: String, _ state: String, _ index: Int, _ detail: String = "") -> HVFSetupEvent {
        HVFSetupEvent(kind: .finished, step: id, state: state, detail: detail, index: index, total: 7)
    }

    func testAnEngineNeverSetUpSaysSoAndOffersSetupNotWhatIsMissing() async {
        let model = MachineModel(client: SetupMachineControl(), setupRunner: ScriptedSetup(script: []))
        await model.refresh()
        XCTAssertEqual(model.phase, .notInstalled)
        XCTAssertEqual(model.headline, "The engine is not set up yet")
        XCTAssertNil(model.reason, "no red list of missing files: setup fills them in")
        XCTAssertTrue(model.needsSetup)
        XCTAssertEqual(model.color, Tokens.Palette.tertiary, "not set up is not a failure")
    }

    func testSetupRunsTheCLISetupShowsItsStepsAndThenTheRunningEngine() async {
        let client = SetupMachineControl()
        let script = [
            HVFSetupEvent(kind: .started, step: "runtime-files", detail: "copying runtime files"),
            finished("runtime-files", "done", 1, "micropod-vmm, Image from /Applications/Micropod.app"),
            HVFSetupEvent(kind: .started, step: "disk", detail: "pulling docker.io/library/docker:29.9.3-dind"),
            HVFSetupEvent(
                kind: .detail, step: "disk",
                detail: HVFDownloadProgress.line(reference: "docker:29.9.3-dind", done: 64 << 20, total: 128 << 20)),
            finished("disk", "done", 2, "created from docker:29.9.3-dind"),
            finished("cache-disk", "done", 3),
            finished("start", "skipped", 4, "launchd starts it (--autostart, below)"),
            finished("default-runtime", "done", 5, "hvf"),
            HVFSetupEvent(kind: .started, step: "autostart", detail: "starting the engine at login and now"),
            finished("autostart", "done", 6),
            finished("docker", "done", 7, "docker context micropod (selected)"),
            HVFSetupEvent(kind: .result, ok: true),
        ]
        let model = MachineModel(
            client: client, setupRunner: ScriptedSetup(script: script, whenDone: { client.installed = true }))
        await model.refresh()
        await model.setUp()
        XCTAssertEqual(
            model.setupSteps.map(\.id),
            ["runtime-files", "disk", "cache-disk", "start", "default-runtime", "autostart", "docker"])
        XCTAssertFalse(model.setupSteps.contains { $0.state == "running" }, "every started step finished")
        XCTAssertNil(model.setupError)
        XCTAssertFalse(model.settingUp)
        XCTAssertEqual(model.phase, .running, "status is read again once setup ends")
        XCTAssertFalse(model.needsSetup)
    }

    func testProgressFollowsTheDownloadThenTheSteps() {
        let model = MachineModel(client: SetupMachineControl(), setupRunner: ScriptedSetup(script: []))
        model.apply(finished("runtime-files", "done", 1))
        XCTAssertEqual(model.setupFraction ?? -1, 1.0 / 7.0, accuracy: 0.001)
        model.apply(HVFSetupEvent(kind: .started, step: "disk", detail: "pulling docker:29.9.3-dind"))
        XCTAssertEqual(model.setupSteps.last, .init(id: "disk", state: "running", detail: "pulling docker:29.9.3-dind"))
        let line = HVFDownloadProgress.line(reference: "docker:29.9.3-dind", done: 45 << 20, total: 128 << 20)
        model.apply(HVFSetupEvent(kind: .detail, step: "disk", detail: line))
        XCTAssertEqual(model.setupActivity, "downloading docker:29.9.3-dind: 45 MiB of 128 MiB (35%)")
        XCTAssertEqual(model.setupFraction ?? -1, 45.0 / 128.0, accuracy: 0.001, "the download drives the bar")
        model.apply(finished("disk", "done", 2))
        XCTAssertNil(model.setupDownload)
        XCTAssertEqual(model.setupFraction ?? -1, 2.0 / 7.0, accuracy: 0.001)
        XCTAssertEqual(model.setupSteps.map(\.state), ["done", "done"])
    }

    func testAFailureSaysWhereItStoppedAndKeepsRetryAndTheCommand() async {
        let retry = "micropod setup --autostart --docker --use --allow-download"
        let script = [
            finished("runtime-files", "done", 1),
            finished("disk", "failed", 2, "Image.zst needs zstd to unpack"),
            HVFSetupEvent(kind: .result, ok: false, failure: "OS disk: Image.zst needs zstd to unpack", retry: retry),
        ]
        let model = MachineModel(client: SetupMachineControl(), setupRunner: ScriptedSetup(script: script))
        await model.refresh()
        await model.setUp()
        XCTAssertEqual(model.setupError, "OS disk: Image.zst needs zstd to unpack")
        XCTAssertEqual(model.setupFailure?.id, "disk")
        XCTAssertEqual(model.setupCommand, retry)
        XCTAssertTrue(model.needsSetup, "the button stays, as Try again")
        XCTAssertFalse(model.settingUp)
    }

    func testSetupThatCannotRunSaysWhyAndTheTerminalCommand() async {
        let model = MachineModel(
            client: SetupMachineControl(),
            setupRunner: ScriptedSetup(script: [], error: MicropodError.message("The Micropod CLI is not at /x")))
        await model.refresh()
        await model.setUp()
        XCTAssertEqual(model.setupError, "The Micropod CLI is not at /x")
        XCTAssertEqual(model.setupCommand, "micropod setup --autostart --docker --use")
        XCTAssertTrue(model.needsSetup)
    }

    func testTheAppRunsTheSameSetupAsTheTerminalFromItsOwnCLI() throws {
        XCTAssertEqual(
            CLIMachineSetup.arguments,
            ["setup", "--autostart", "--docker", "--use", "--allow-download", "--events"])
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("mp-app-setup-" + UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let app = root.appendingPathComponent("Micropod.app")
        let bin = root.appendingPathComponent("bin")
        XCTAssertEqual(
            CLIMachineSetup.live(bundle: app, binDirectory: bin, environment: [:]).executable.path,
            bin.appendingPathComponent("micropod").path, "no bundled CLI: the linked one")
        let cli = app.appendingPathComponent("Contents/MacOS/micropod-cli")
        try FileManager.default.createDirectory(at: cli.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data("#!/bin/sh\n".utf8).write(to: cli)
        chmod(cli.path, 0o755)
        let setup = CLIMachineSetup.live(bundle: app, binDirectory: bin, environment: ["HOME": "/Users/x"])
        XCTAssertEqual(setup.executable.path, cli.path)
        XCTAssertEqual(setup.environment["MICROPOD_NO_UPDATE_NOTIFIER"], "1")
        XCTAssertEqual(setup.environment["HOME"], "/Users/x")
    }

    func testTheCLIRunnerReadsEventLinesAndSaysWhyWhenThereIsNoResult() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("mp-app-setup-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        func script(_ name: String, _ body: String) throws -> URL {
            let url = root.appendingPathComponent(name)
            try Data(("#!/bin/sh\n" + body).utf8).write(to: url)
            chmod(url.path, 0o755)
            return url
        }
        let done = HVFSetupEvent(kind: .finished, step: "disk", state: "done", detail: "created", index: 2, total: 7)
        let result = HVFSetupEvent(kind: .result, ok: true)
        let good = try script(
            "good", "echo 'a stray log line'\necho '\(done.line())'\necho '\(result.line())'\n")
        var seen: [HVFSetupEvent] = []
        for try await event in CLIMachineSetup(executable: good, environment: [:]).events() { seen.append(event) }
        XCTAssertEqual(seen, [done, result])

        let crashed = try script("crashed", "echo 'error: the engine directory is not writable' >&2\nexit 1\n")
        do {
            for try await _ in CLIMachineSetup(executable: crashed, environment: [:]).events() {}
            XCTFail("no result line is a failure")
        } catch {
            XCTAssertEqual(MachineModel.describe(error), "the engine directory is not writable")
        }
    }

    func testOnboardingLeadsWithTheMachineOnAFreshInstall() {
        XCTAssertTrue(OnboardingTourView.showsMachineSetup(appleRuntimeEnabled: false, needsSetup: false))
        XCTAssertTrue(OnboardingTourView.showsMachineSetup(appleRuntimeEnabled: true, needsSetup: true))
        XCTAssertFalse(
            OnboardingTourView.showsMachineSetup(appleRuntimeEnabled: true, needsSetup: false),
            "an existing install keeps the Apple runtime's tour")
    }

    func testTheDockerShimAgentDefaultsOffWhileAppleIsOptIn() {
        XCTAssertFalse(AppStore.agentEnabledByDefault("docker-shim", appleRuntimeEnabled: false))
        XCTAssertTrue(AppStore.agentEnabledByDefault("docker-shim", appleRuntimeEnabled: true))
        XCTAssertTrue(AppStore.agentEnabledByDefault("api-server", appleRuntimeEnabled: false))
        XCTAssertTrue(AppStore.agentEnabledByDefault("shared-fs", appleRuntimeEnabled: false))
        XCTAssertTrue(AppStore.appleRuntimeEnabledAtLaunch(), "unit tests keep the Apple runtime unless told")
    }

    /// With Apple not enabled, a status refresh never asks Apple's runtime
    /// (no `container system status`) and leaves it unknown.
    func testAStoreWithAppleOptInNeverPollsAppleStatus() async throws {
        let fixture = try AppTestCLI.makeMock()
        defer { AppTestCLI.cleanUp(fixture) }
        let store = AppStore(
            dependencies: AppDependencies(client: fixture.client), machineClient: SetupMachineControl(),
            appleRuntimeEnabled: false)
        await store.refreshSystemStatus(force: true)
        XCTAssertNil(store.systemStatus)
        XCTAssertFalse(store.isRuntimeRunning)
        await store.refreshMachines(force: true)
        let trace = (try? String(contentsOf: fixture.traceURL, encoding: .utf8)) ?? ""
        XCTAssertEqual(trace, "", "the container CLI was never run")

        // The same store with Apple enabled asks it, as before.
        let enabled = AppStore(
            dependencies: AppDependencies(client: fixture.client), machineClient: SetupMachineControl(),
            appleRuntimeEnabled: true)
        await enabled.refreshSystemStatus(force: true)
        let asked = (try? String(contentsOf: fixture.traceURL, encoding: .utf8)) ?? ""
        XCTAssertTrue(asked.contains("system status"), asked)
    }
}
