import Foundation
import MicropodCore
import MicropodRuntime
import XCTest

@testable import MicropodCLI

/// `micropod setup` (routing, flags, the printed steps) and `micropod
/// runtime ls`'s fresh-install story. Throwaway roots only; nothing starts.
final class SetupCommandsTests: XCTestCase {
    private var base: URL!

    override func setUpWithError() throws {
        base = URL(fileURLWithPath: "/tmp").appendingPathComponent("mpsc-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: base, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: base)
    }

    func testSetupRoutesBeforeServicesWithGlobalFlagsAnywhere() {
        XCTAssertEqual(SetupCommands.route(["--json", "setup", "--dry-run"])?.args, ["--dry-run"])
        XCTAssertEqual(SetupCommands.route(["--json", "setup"])?.json, true)
        XCTAssertEqual(SetupCommands.route(["setup", "--no-color", "--no-start"])?.args, ["--no-start"])
        XCTAssertEqual(SetupCommands.route(["--cli", "/x/container", "setup"])?.args, [])
        XCTAssertNil(SetupCommands.route(["machine", "install"]))
        XCTAssertNil(DockerCommands.route(["setup"]))
        XCTAssertNil(MachineCommands.route(["setup"]))
        XCTAssertTrue(MicropodCLI.helpText.contains("setup [--payload <app|dir>]"))
        XCTAssertFalse(MicropodCLI.helpText.hasPrefix("micropod — CLI for the Apple container runtime"))
    }

    func testFlags() throws {
        let parsed = try SetupCommands.parse([
            "--payload", "/Applications/Micropod.app", "--disk-image", "default", "--disk-size", "16g",
            "--cache-disk-size", "8g", "--cpus", "2", "--memory-mib", "2048", "--no-start", "--use", "--autostart",
        ])
        XCTAssertEqual(parsed.options.payload?.path, "/Applications/Micropod.app")
        XCTAssertEqual(parsed.options.diskImage, HVFMachineInstaller.defaultDiskImage)
        XCTAssertEqual(parsed.options.diskBytes, 16 << 30)
        XCTAssertEqual(parsed.options.cacheDiskBytes, 8 << 30)
        XCTAssertEqual(parsed.options.cpus, 2)
        XCTAssertEqual(parsed.options.memoryMiB, 2048)
        XCTAssertFalse(parsed.options.start)
        XCTAssertNil(parsed.options.startedBy, "--no-start: nothing starts it")
        XCTAssertTrue(parsed.docker, "--use implies the docker context")
        XCTAssertTrue(parsed.use)
        XCTAssertTrue(parsed.autostart)

        let launchd = try SetupCommands.parse(["--autostart"])
        XCTAssertFalse(launchd.options.start, "launchd starts it once the LaunchAgent loads, not setup first")
        XCTAssertEqual(launchd.options.startedBy, "launchd starts it (--autostart, below)")

        let headless = try SetupCommands.parse(["--headless"])
        XCTAssertTrue(headless.headless)
        XCTAssertTrue(headless.autostart)
        XCTAssertTrue(headless.docker)
        XCTAssertTrue(headless.use)
        XCTAssertFalse(headless.options.start)

        let plain = try SetupCommands.parse([])
        XCTAssertNil(plain.options.diskImage, "nothing is downloaded unless asked")
        XCTAssertNil(plain.options.cacheDiskBytes)
        XCTAssertTrue(plain.options.start)
        XCTAssertFalse(plain.docker || plain.use || plain.autostart, "nothing is selected or loaded unasked")

        for bad in [
            ["--disk-from", "/a.ext4", "--disk-image", "default"], ["--no-cache-disk", "--cache-disk-size", "1g"],
            ["--cpus", "0"], ["extra"], ["--disk-size", "lots"],
        ] {
            XCTAssertThrowsError(try SetupCommands.parse(bad), "\(bad)") { XCTAssertTrue($0 is UsageError, "\(bad)") }
        }
        XCTAssertThrowsError(try SetupCommands.parse(["--help"])) { XCTAssertTrue($0 is SetupCommands.Help) }
    }

    /// A root whose machine is installed already (stand-in files), so every
    /// install step is kept and nothing is started.
    private func installedRoot() throws -> HVFMachineLayout {
        let layout = HVFMachineLayout(root: base.appendingPathComponent("hvf"))
        let fm = FileManager.default
        try fm.createDirectory(at: layout.tools.appendingPathComponent("runner"), withIntermediateDirectories: true)
        for url in [layout.vmm, layout.kernel, layout.initrd, layout.tools.appendingPathComponent("runner/start.sh")] {
            try Data("x".utf8).write(to: url)
        }
        chmod(layout.vmm.path, 0o755)
        var disk = Data(count: 4096)
        disk[1024 + 0x38] = 0x53
        disk[1024 + 0x39] = 0xEF
        try disk.write(to: layout.disk)
        return layout
    }

    private func run(_ args: [String], layout: HVFMachineLayout, json: Bool = false) async throws -> (
        code: Int32, out: [String], err: [String]
    ) {
        let parsed = try SetupCommands.parse(args)
        let bootstrap = HVFMachineBootstrap(
            layout: layout, options: parsed.options, environment: ["MICROPOD_HVF_ROOT": layout.root.path],
            packagedExecutable: nil,
            runtimes: .init(defaultName: { "hvf" }, origin: { .fresh }))
        let out = Lines()
        let err = Lines()
        let code = await SetupCommands.run(
            bootstrap, parsed: parsed,
            environment: [
                "MICROPOD_HVF_ROOT": layout.root.path, "DOCKER_CONFIG": base.appendingPathComponent("docker").path,
            ],
            json: json, out: { out.append($0) }, err: { err.append($0) })
        return (code, out.lines, err.lines)
    }

    /// The app's setup (`--allow-download --events`) may download the disk
    /// image; a plain setup never does. Only `--make-default` changes the
    /// default runtime: not `--use` (the docker context), not `--headless`.
    func testTheAppsFlagsAllowTheDownloadAndOnlyMakeDefaultSwitchesTheDefault() throws {
        let app = try SetupCommands.parse(["--autostart", "--docker", "--use", "--allow-download", "--events"])
        XCTAssertTrue(app.options.allowDownload)
        XCTAssertTrue(app.events)
        XCTAssertFalse(app.options.makeDefault, "--use selects only the docker context")
        XCTAssertFalse(try SetupCommands.parse(["--use"]).options.allowDownload, "nothing is downloaded unasked")
        XCTAssertFalse(
            try SetupCommands.parse(["--allow-download", "--disk-from", "/a.ext4"]).options.allowDownload,
            "a disk of one's own is never replaced by a download")
        let headless = try SetupCommands.parse(["--headless"])
        XCTAssertFalse(headless.options.makeDefault, "a rig's setup leaves the default to Cuttlefish")
        XCTAssertTrue(headless.options.allowDownload)
        XCTAssertTrue(try SetupCommands.parse(["--headless", "--make-default"]).options.makeDefault)
        let alone = try SetupCommands.parse(["--make-default"])
        XCTAssertTrue(alone.options.makeDefault)
        XCTAssertFalse(alone.headless)
        XCTAssertTrue(SetupCommands.helpText.contains("--make-default"), SetupCommands.helpText)
        XCTAssertTrue(SetupCommands.helpText.contains("micropod runtime use hvf"), SetupCommands.helpText)
    }

    /// Setup on an installed machine, with the extra steps stubbed (the
    /// real ones load LaunchAgents and link `~/.local/bin`): which ran, in
    /// order, and what setup printed. runtimes.json names `persisted`.
    private func runSetup(
        _ args: [String], layout: HVFMachineLayout, json: Bool = false, persisted: String = "apple",
        running: Bool = true,
        makeDefault: @escaping @Sendable (String) throws -> EngineRegistry.SetupDefault = { _ in
            XCTFail("the default is changed only with --make-default")
            return .already
        }
    ) async throws -> (code: Int32, out: [String], err: [String], ran: [String]) {
        let parsed = try SetupCommands.parse(args)
        var bootstrap = HVFMachineBootstrap(
            layout: layout, options: parsed.options, environment: ["MICROPOD_HVF_ROOT": layout.root.path],
            packagedExecutable: nil,
            runtimes: .init(
                defaultName: { persisted }, origin: { .existing }, persisted: { persisted },
                makeDefault: { try makeDefault($0) }))
        bootstrap.engineRunning = { running }
        bootstrap.engineWait = .milliseconds(50)
        bootstrap.engineRetry = .milliseconds(10)
        let out = Lines()
        let err = Lines()
        let ran = Lines()
        let code = await SetupCommands.run(
            bootstrap, parsed: parsed,
            environment: [
                "MICROPOD_HVF_ROOT": layout.root.path, "DOCKER_CONFIG": base.appendingPathComponent("docker").path,
            ],
            json: json, out: { out.append($0) }, err: { err.append($0) },
            stub: { id in
                ran.append(id)
                return SetupCommands.Extra(id: id, state: .done, detail: "\(id) (stub)", lines: [])
            })
        return (code, out.lines, err.lines, ran.lines)
    }

    private func report(_ lines: [String]) throws -> [String: Any] {
        try XCTUnwrap(
            try JSONSerialization.jsonObject(with: Data(lines.joined(separator: "\n").utf8)) as? [String: Any])
    }

    /// `--headless` (a rig's setup, install.sh's) never changes the default
    /// runtime: Cuttlefish switches a rig itself once it has drained. When
    /// the engine runs but is not the default, one line says so, and
    /// `engineIsDefault` in --json and --events says the same.
    func testHeadlessNeverChangesTheDefaultAndSaysSoInOneLine() async throws {
        let layout = try installedRoot()
        let text = try await runSetup(["--headless"], layout: layout)
        XCTAssertEqual(text.code, ExitCode.ok, "\(text)")
        XCTAssertEqual(text.ran, ["autostart", "api", "links", "sandbox-kernel", "docker"])
        XCTAssertTrue(
            text.out.contains { $0.hasPrefix("[5/10] default runtime apple (kept: an existing install keeps its") },
            "\(text.out)")
        XCTAssertEqual(text.out.filter { $0 == HVFMachineBootstrap.notDefaultNotice }.count, 1, "\(text.out)")
        XCTAssertFalse(text.out.contains { $0.contains("] default         ") }, "no default step: \(text.out)")

        let json = try await runSetup(["--headless"], layout: layout, json: true)
        let report = try report(json.out)
        XCTAssertEqual(report["engineIsDefault"] as? Bool, false)
        let steps = try XCTUnwrap(report["steps"] as? [[String: Any]])
        XCTAssertEqual(steps.last?["state"] as? String, "kept")
        let extra = try XCTUnwrap(report["extra"] as? [[String: Any]])
        XCTAssertFalse(extra.contains { $0["id"] as? String == "default" })

        let events = try await runSetup(["--headless", "--events"], layout: layout)
        let result = try XCTUnwrap(events.out.last.flatMap { HVFSetupEvent.parse(Substring($0)) })
        XCTAssertEqual(result.kind, .result)
        XCTAssertEqual(result.engineIsDefault, false)
        XCTAssertTrue(events.out.allSatisfy { HVFSetupEvent.parse(Substring($0)) != nil }, "only events")

        let down = try await runSetup(["--headless"], layout: layout, running: false)
        XCTAssertFalse(down.out.contains(HVFMachineBootstrap.notDefaultNotice), "said only of an engine that runs")
        let isDefault = try await runSetup(["--headless"], layout: layout, persisted: "hvf")
        XCTAssertFalse(isDefault.out.contains(HVFMachineBootstrap.notDefaultNotice))
        let isDefaultJSON = try await runSetup(["--headless"], layout: layout, json: true, persisted: "hvf")
        XCTAssertEqual(try self.report(isDefaultJSON.out)["engineIsDefault"] as? Bool, true)
    }

    /// `--make-default`: the engine becomes the default only as the last
    /// step, after every other one, a switch that fails stops none of them,
    /// and step 5 in --json says what came of it once the run is over.
    func testMakeDefaultSwitchesLastAndAFailureThereStopsNothing() async throws {
        let layout = try installedRoot()
        let args = ["--headless", "--make-default"]
        let failed = try await runSetup(args, layout: layout) { _ in
            throw MicropodError.message("failedPrecondition: runtime 'hvf' unavailable: x")
        }
        XCTAssertEqual(failed.ran, ["autostart", "api", "links", "sandbox-kernel", "docker"], "every other step ran")
        XCTAssertEqual(failed.code, ExitCode.failure)
        XCTAssertTrue(
            failed.out.contains(
                "[5/11] default runtime pending: apple until the engine runs: --make-default makes hvf the default as "
                    + "setup's last step"), "\(failed.out)")
        XCTAssertTrue(failed.out.last?.hasPrefix("[11/11] default         failed: apple is still the default") == true)
        XCTAssertTrue(failed.err.contains { $0.hasPrefix("error: setup stopped at default: apple is still") })
        XCTAssertFalse(failed.out.contains(HVFMachineBootstrap.notDefaultNotice), "the step says it")

        let done = try await runSetup(args, layout: layout, json: true) { _ in .selected(previous: "apple") }
        XCTAssertEqual(done.code, ExitCode.ok, "\(done)")
        let report = try report(done.out)
        let extra = try XCTUnwrap(report["extra"] as? [[String: Any]])
        XCTAssertEqual(
            extra.map { $0["id"] as? String }, ["autostart", "api", "links", "sandbox-kernel", "docker", "default"])
        XCTAssertEqual(extra.last?["state"] as? String, "done")
        XCTAssertEqual(extra.last?["previousDefault"] as? String, "apple", "the replaced default, for an undo")
        let switched = "hvf (was apple; `micropod runtime use apple` puts it back)"
        XCTAssertEqual(extra.last?["detail"] as? String, switched)
        XCTAssertNil(extra.first?["previousDefault"])
        let step5 = try XCTUnwrap((report["steps"] as? [[String: Any]])?.last)
        XCTAssertEqual(step5["state"] as? String, "done", "switched, not pending")
        XCTAssertEqual(step5["detail"] as? String, switched)

        let unchanged = try await runSetup(args, layout: layout, json: true, running: false)
        XCTAssertEqual(unchanged.code, ExitCode.failure)
        let left = try XCTUnwrap((try self.report(unchanged.out)["steps"] as? [[String: Any]])?.last)
        XCTAssertEqual(left["state"] as? String, "kept", "unchanged, not pending")
        XCTAssertTrue(
            (left["detail"] as? String)?.hasPrefix("apple is still the default: the engine did not answer within 50 ms")
                == true, "\(left)")
    }

    func testAMakeDefaultDryRunListsTheDefaultLast() async throws {
        let layout = try installedRoot()
        let plan = try await runSetup(["--headless", "--make-default", "--dry-run"], layout: layout)
        XCTAssertEqual(plan.code, ExitCode.ok, "\(plan)")
        XCTAssertEqual(plan.ran, [])
        XCTAssertTrue(
            plan.out.contains(
                "[5/11] default runtime pending: apple until the engine runs: --make-default makes hvf the default as "
                    + "setup's last step"), "\(plan.out)")
        XCTAssertEqual(plan.out.last, "[11/11] default         pending")
        XCTAssertTrue(SetupCommands.helpText.contains("last step"), SetupCommands.helpText)
    }

    func testANoZstdFailureNamesTheOneCommandThatGetsPastIt() {
        let failed = HVFMachineBootstrap.Step(
            .disk, .failed, HVFMachineBootstrap.noZstd(URL(fileURLWithPath: "/A/hvf-base-disk.ext4.zst")))
        XCTAssertTrue(failed.detail.contains("brew install zstd"), failed.detail)
        XCTAssertTrue(failed.detail.contains("docker:29.9.3-dind"), failed.detail)
        XCTAssertEqual(
            SetupCommands.retryCommand(["--autostart", "--docker", "--use", "--events"], failed: failed),
            "micropod setup --autostart --docker --use --allow-download")
        XCTAssertNil(SetupCommands.retryCommand(["--allow-download"], failed: failed), "already allowed")
        XCTAssertNil(SetupCommands.retryCommand([], failed: .init(.runtimeFiles, .failed, "x")))
        XCTAssertNil(SetupCommands.retryCommand([], failed: nil))
        XCTAssertEqual(SetupCommands.shellWord("/Volumes/My Disk/a.ext4"), "'/Volumes/My Disk/a.ext4'")
        XCTAssertEqual(SetupCommands.shellWord("--payload=/x"), "--payload=/x")
    }

    func testEventsAreOneJSONLinePerStepEndingWithTheResult() async throws {
        let layout = try installedRoot()
        let result = try await run(["--no-start", "--events"], layout: layout)
        XCTAssertEqual(result.code, ExitCode.ok, "\(result)")
        let events = result.out.compactMap { HVFSetupEvent.parse(Substring($0)) }
        XCTAssertEqual(events.count, result.out.count, "every line is an event: \(result.out)")
        let finished = events.filter { $0.kind == .finished }
        XCTAssertEqual(finished.map(\.step), ["runtime-files", "disk", "cache-disk", "start", "default-runtime"])
        XCTAssertEqual(finished.map(\.index), [1, 2, 3, 4, 5])
        XCTAssertEqual(finished.map(\.total), [5, 5, 5, 5, 5])
        XCTAssertEqual(events.last?.kind, .result)
        XCTAssertEqual(events.last?.ok, true)
        XCTAssertNil(events.last?.failure)
    }

    func testAnInstalledMachineKeepsEveryStepAndSuggestsTheNextCommands() async throws {
        let layout = try installedRoot()
        let result = try await run(["--no-start"], layout: layout)
        XCTAssertEqual(result.code, ExitCode.ok, "\(result)")
        XCTAssertEqual(
            Array(result.out.dropFirst()),
            [
                "[1/5] runtime files   present, kept",
                "[2/5] disk            present, kept",
                "[3/5] cache disk      none (the installed machine has none; --cache-disk-size 32g adds one)",
                "[4/5] start           not started (--no-start): `micropod machine start` boots it",
                "[5/5] default runtime hvf",
                "next: micropod machine start    micropod docker install --use    micropod machine autostart on",
            ])
    }

    func testADryRunCountsTheExtraStepsAndFailsWhenAStepWould() async throws {
        let layout = HVFMachineLayout(root: base.appendingPathComponent("empty"))
        let result = try await run(["--dry-run", "--use", "--autostart"], layout: layout)
        XCTAssertEqual(result.code, ExitCode.failure, "no package: the runtime files would fail")
        XCTAssertTrue(result.out.contains { $0.hasPrefix("[1/7] runtime files   failed: pass --payload") }, "\(result)")
        XCTAssertTrue(result.out.contains { $0.hasPrefix("[2/7] disk            failed: no base disk") }, "\(result)")
        XCTAssertTrue(result.out.contains("[6/7] autostart       pending"), "\(result.out)")
        XCTAssertTrue(result.out.contains("[7/7] docker          pending"), "\(result.out)")
        XCTAssertTrue(
            result.out.contains("[4/7] start           launchd starts it (--autostart, below)"), "\(result.out)")
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.root.path), "a dry run writes nothing")
    }

    func testAFailedSetupExitsNonZeroAndSaysWhere() async throws {
        let layout = HVFMachineLayout(root: base.appendingPathComponent("empty"))
        let result = try await run([], layout: layout)
        XCTAssertEqual(result.code, ExitCode.failure)
        XCTAssertEqual(result.err.first?.hasPrefix("error: setup stopped at runtime files: pass --payload"), true)
        let json = try await run([], layout: layout, json: true)
        let object = try XCTUnwrap(
            JSONSerialization.jsonObject(with: Data(json.out.joined().utf8)) as? [String: Any])
        XCTAssertEqual(object["ok"] as? Bool, false)
        XCTAssertEqual((object["steps"] as? [[String: Any]])?.count, 5)
    }

    func testAFailedExtraStepIsNamedAsSuch() async throws {
        let layout = try installedRoot()
        // No docker CLI at all: the docker step fails, the machine steps stand.
        let parsed = try SetupCommands.parse(["--no-start", "--docker"])
        let bootstrap = HVFMachineBootstrap(
            layout: layout, options: parsed.options, environment: ["MICROPOD_HVF_ROOT": layout.root.path],
            packagedExecutable: nil, runtimes: .init(defaultName: { "hvf" }, origin: { .fresh }))
        let out = Lines()
        let err = Lines()
        let code = await SetupCommands.run(
            bootstrap, parsed: parsed,
            environment: [
                "MICROPOD_HVF_ROOT": layout.root.path, "PATH": base.path,
                "MICROPOD_DOCKER_CLI": base.appendingPathComponent("no-docker").path,
                "DOCKER_CONFIG": base.appendingPathComponent("docker").path,
            ],
            json: false, out: { out.append($0) }, err: { err.append($0) })
        XCTAssertEqual(code, ExitCode.failure)
        XCTAssertTrue(out.lines.contains { $0.hasPrefix("[6/6] docker          failed: ") }, "\(out.lines)")
        XCTAssertEqual(err.lines.last?.hasPrefix("error: setup stopped at docker: "), true, "\(err.lines)")
        XCTAssertFalse(out.lines.contains { $0.hasPrefix("next:") }, "no suggestions after a failure")
    }

    // MARK: runtime ls

    private func runtime(
        _ name: String, default isDefault: Bool = false, enabled: Bool, available: Bool, reason: String = ""
    )
        -> Micropod_V1_RuntimeInfo
    {
        .with {
            $0.name = name
            $0.kind = "microvm"
            $0.default = isDefault
            $0.enabled = enabled
            $0.available = available
            $0.reason = reason
            $0.endpoint = "unix:///x.sock"
        }
    }

    func testRuntimeListingSaysAppleIsOptInAndHowToSetUpTheMachine() {
        let response = Micropod_V1_ListRuntimesResponse.with {
            $0.default = "hvf"
            $0.runtimes = [
                runtime("apple", enabled: false, available: true),
                runtime("sandbox", enabled: true, available: true),
                runtime(
                    "hvf", default: true, enabled: true, available: false,
                    reason: "HVF machine not installed under /r: missing disk.ext4 — run `micropod setup`"),
            ]
        }
        let fresh = RuntimeCommands.listing(response, origin: .fresh)
        let apple = fresh.split(separator: "\n").first { $0.contains(" apple ") }.map(String.init) ?? ""
        XCTAssertTrue(apple.contains("opt-in"), apple)
        XCTAssertTrue(apple.contains("`micropod runtime enable apple`"), apple)
        let hvf = fresh.split(separator: "\n").first { $0.hasPrefix("* hvf") }.map(String.init) ?? ""
        XCTAssertTrue(hvf.contains("not set up: `micropod setup`"), hvf)
        XCTAssertTrue(
            fresh.hasSuffix("default: hvf (chosen for a fresh install; `micropod runtime use <name>` changes it)"),
            fresh)

        // An existing install reads as before, plus where the default stands.
        let existing = RuntimeCommands.listing(response, origin: .existing)
        XCTAssertFalse(existing.contains("opt-in"))
        XCTAssertTrue(existing.hasSuffix("default: hvf (`micropod runtime use <name>` changes it)"), existing)
    }
}

private final class Lines: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: [String] = []
    func append(_ line: String) { lock.withLock { stored.append(line) } }
    var lines: [String] { lock.withLock { stored } }
}
