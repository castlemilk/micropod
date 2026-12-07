import Foundation
import MicropodCore
import MicropodRuntime

/// `micropod setup`: the hvf machine's first run (`HVFMachineBootstrap`),
/// with `--docker`, `--use` and `--autostart` as optional extra steps (the
/// `micropod docker install` and `micropod machine autostart on` commands).
/// Dispatched before `Services`: none of it needs the Apple runtime.
enum SetupCommands {
    static let helpText = """
        micropod setup — set up the hvf Linux machine (first run)

        Usage:
          micropod setup [--payload <Micropod.app|dir>] [--disk-from <ext4|ext4.zst> | --disk-image <ref>|default]
                         [--disk-size 64g] [--cache-disk-size 32g | --no-cache-disk]
                         [--cpus N] [--memory-mib N] [--no-start] [--timeout S]
                         [--docker] [--use] [--autostart] [--headless] [--make-default]
                         [--allow-download] [--force] [--dry-run] [--json | --events]

        Steps, each reported done, kept, skipped or failed:
          1 runtime files   micropod-vmm, Image, mp-hvf-init.cpio and tools/ from the app bundle
                            or CLI package (or --payload: an app bundle, or a directory holding
                            micropod-vmm, vmlinux-hvf, mp-hvf-init.cpio and micropod-oci-tools)
          2 disk            cloned or decompressed from --disk-from, else from the package's base
                            disk (hvf-base-disk.ext4 or hvf-base-disk.ext4.zst); --disk-image
                            unpacks an OCI image instead, the only step that downloads anything
          3 cache disk      a sparse ext4 for dependency caches (32 GiB for a new machine)
          4 start           boots the machine and waits for its Docker API (--no-start skips it)
          5 default runtime hvf on a fresh install; an existing install keeps its default
                            (--make-default makes it hvf last; `micropod runtime use hvf` does it alone)
        --autostart starts the machine at login (`micropod machine autostart on`; launchd then
        starts it now too, instead of step 4), --docker adds the docker context `micropod`
        (`micropod docker install`; with no docker command on the Mac it uses Micropod's own from
        the app bundle) and links Micropod's docker as `docker` and `docker-compose` in
        ~/.local/bin (`micropod docker cli install`), unless another container engine is installed
        or `micropod docker cli uninstall` removed it, --use also selects that docker context (only
        the docker CLI's: it does not change the default runtime). --headless implies --autostart,
        --docker and --use, installs the `com.skunkworq.micropod.api` LaunchAgent, refreshes
        ~/.local/bin/{micropod,micropod-mcp} symlinks, and refreshes the sandbox kernel if
        available. Nothing is selected or loaded without them. Re-running keeps what is there.
        Setup never changes the default runtime unless asked: when the engine runs but is not
        the default it says so in one line (`engineIsDefault` in --json and --events).
        --make-default asks: as setup's last step, once the engine answers (it waits up to
        30 s, and never starts it), hvf becomes the default runtime whatever it was, and
        runtimes.json records the one it replaced as previousDefault
        (`micropod runtime use <it>` puts it back).
        --allow-download downloads the engine's disk image when the bundled one cannot be used
        here (it is zstd-compressed and this Mac has no zstd); --headless and --force imply it.
        --dry-run prints the steps without changing anything (exit 1 when one would fail).
        --events prints each step as a line of JSON as it happens (what the app reads).
        --cpus and --memory-mib size a new machine (`micropod machine install` resizes one).
        """

    /// The setup command in a whole `micropod` argv, if it is one, with the
    /// global flags removed wherever they sit.
    static func route(_ argv: [String]) -> (args: [String], json: Bool)? {
        var args = argv
        let json = args.contains("--json")
        args.removeAll { $0 == "--json" || $0 == "--no-color" }
        if let index = args.firstIndex(of: "--cli"), index + 1 < args.count {
            args.removeSubrange(index...index + 1)
        }
        guard args.first == "setup" else { return nil }
        return (Array(args.dropFirst()), json)
    }

    struct Parsed: Equatable {
        var options: HVFMachineBootstrap.Options
        var docker: Bool
        var use: Bool
        var autostart: Bool
        var headless: Bool = false
        var force: Bool = false
        var dryRun: Bool
        /// One JSON line per event (`HVFSetupEvent`) instead of the steps
        /// a person reads.
        var events: Bool = false
        /// The arguments as given, for the retry command a failure names.
        var arguments: [String] = []
    }

    static func parse(_ args: [String]) throws -> Parsed {
        let parsed = try parseArgs(
            args,
            boolFlags: [
                "--no-cache-disk", "--no-start", "--docker", "--use", "--autostart", "--headless", "--force",
                "--dry-run", "--help", HVFMachineBootstrap.allowDownloadFlag, "--events", "--make-default",
            ],
            valueFlags: [
                "--payload", "--disk-from", "--disk-image", "--disk-size", "--cache-disk-size", "--cpus",
                "--memory-mib", "--timeout",
            ],
            aliases: ["-h": "--help"], commandName: "setup")
        if parsed.has("--help") { throw Help() }
        guard parsed.positionals.isEmpty else { throw UsageError(message: "setup takes no positional arguments") }
        func url(_ flag: String) -> URL? {
            parsed.value(flag).map { URL(fileURLWithPath: NSString(string: $0).expandingTildeInPath) }
        }
        func int(_ flag: String) throws -> Int? {
            guard let raw = parsed.value(flag) else { return nil }
            guard let value = Int(raw), value > 0 else {
                throw UsageError(message: "setup: \(flag) wants a positive integer, got '\(raw)'")
            }
            return value
        }
        if parsed.value("--disk-from") != nil, parsed.value("--disk-image") != nil {
            throw UsageError(message: "setup: pass either --disk-from or --disk-image, not both")
        }
        if parsed.value("--cache-disk-size") != nil, parsed.has("--no-cache-disk") {
            throw UsageError(message: "setup: --no-cache-disk and --cache-disk-size contradict each other")
        }
        let image = parsed.value("--disk-image").map { $0 == "default" ? HVFMachineInstaller.defaultDiskImage : $0 }
        let headless = parsed.has("--headless")
        let force = parsed.has("--force")
        let autostart = parsed.has("--autostart") || headless
        let allowDownload = headless || force || parsed.has(HVFMachineBootstrap.allowDownloadFlag)
        var options = HVFMachineBootstrap.Options(
            payload: url("--payload"), diskFrom: url("--disk-from"), diskImage: image,
            allowDownload: allowDownload && parsed.value("--disk-from") == nil,
            force: force,
            diskBytes: try MachineCommands.diskBytes(parsed.value("--disk-size") ?? MachineCommands.defaultDiskSize),
            cacheDiskBytes: try parsed.value("--cache-disk-size").map { try MachineCommands.diskBytes($0) },
            noCacheDisk: parsed.has("--no-cache-disk"), cpus: try int("--cpus"), memoryMiB: try int("--memory-mib"),
            start: !parsed.has("--no-start"), startTimeout: .seconds(try int("--timeout") ?? 180))
        if autostart, options.start {
            // launchd starts it when the LaunchAgent loads (RunAtLoad): a
            // machine started here first would only be restarted under it.
            options.start = false
            options.startedBy = "launchd starts it (--autostart, below)"
        }
        // Only when asked: Cuttlefish switches a rig's default itself, once
        // the rig has drained, and undoes only the switches it made.
        options.makeDefault = parsed.has("--make-default")
        return Parsed(
            options: options,
            docker: parsed.has("--docker") || parsed.has("--use") || headless,
            use: parsed.has("--use") || headless,
            autostart: autostart,
            headless: headless,
            force: force,
            dryRun: parsed.has("--dry-run"),
            events: parsed.has("--events"),
            arguments: args)
    }

    /// The one command that gets past `failed`, when it is more than running
    /// setup again: the same command with --allow-download when the bundled
    /// disk needs a zstd this Mac does not have.
    static func retryCommand(_ arguments: [String], failed: HVFMachineBootstrap.Step?) -> String? {
        let flag = HVFMachineBootstrap.allowDownloadFlag
        guard let failed, failed.id == .disk, failed.detail.contains(flag), !arguments.contains(flag) else {
            return nil
        }
        let kept = arguments.filter { $0 != "--events" && $0 != "--json" && $0 != "--dry-run" }
        return (["micropod", "setup"] + kept + [flag]).map(shellWord).joined(separator: " ")
    }

    /// `word` as a shell reads it back: bare when it is plain, else quoted.
    static func shellWord(_ word: String) -> String {
        let plain = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "-_./=:@%+,"))
        if !word.isEmpty, word.unicodeScalars.allSatisfy(plain.contains) { return word }
        return "'" + word.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }

    /// `event` as the line `--events` prints.
    static func record(_ event: HVFMachineBootstrap.Event, total: Int) -> HVFSetupEvent {
        switch event {
        case .started(let id, let text): HVFSetupEvent(kind: .started, step: id.rawValue, detail: text)
        case .detail(let id, let text): HVFSetupEvent(kind: .detail, step: id.rawValue, detail: text)
        case .finished(let step):
            HVFSetupEvent(
                kind: .finished, step: step.id.rawValue, state: step.state.rawValue, detail: step.detail,
                index: (HVFMachineBootstrap.StepID.allCases.firstIndex(of: step.id) ?? 0) + 1, total: total)
        }
    }

    struct Help: Error {}

    /// What `--json` prints.
    struct Report: Encodable {
        var ok: Bool
        var root: String
        var steps: [HVFMachineBootstrap.Step]
        var extra: [Extra]
        var next: [String]
        /// runtimes.json's default is the engine (`micropod runtime use hvf`
        /// makes it so).
        var engineIsDefault: Bool
    }

    struct Extra: Encodable, Equatable {
        var id: String
        var state: HVFMachineBootstrap.StepState
        var detail: String
        var lines: [String]
        /// `default` only: the default runtime setup replaced (`micropod
        /// runtime use <it>` puts it back).
        var previousDefault: String? = nil
    }

    /// `--make-default`'s last extra step: the engine becomes the default
    /// runtime.
    static let defaultStepID = "default"

    static func main(_ args: [String], json: Bool) async -> Int32 {
        let environment = ProcessInfo.processInfo.environment
        let parsed: Parsed
        do {
            parsed = try parse(args)
        } catch is Help {
            print(helpText)
            return ExitCode.ok
        } catch let error as UsageError {
            FileHandle.standardError.write(Data("usage: \(error.message)\n".utf8))
            return ExitCode.usage
        } catch {
            FileHandle.standardError.write(Data("error: \(errorMessage(error))\n".utf8))
            return ExitCode.failure
        }
        let layout = HVFMachineLayout(environment: environment)
        let bootstrap = HVFMachineBootstrap(layout: layout, options: parsed.options, environment: environment)
        return await run(bootstrap, parsed: parsed, environment: environment, json: json)
    }

    /// `stub`: an extra step's result in place of running it (tests: the
    /// real ones load LaunchAgents and link `~/.local/bin`); nil runs it.
    static func run(
        _ bootstrap: HVFMachineBootstrap, parsed: Parsed, environment: [String: String], json: Bool,
        out: @escaping @Sendable (String) -> Void = { print($0) },
        err: @escaping @Sendable (String) -> Void = { FileHandle.standardError.write(Data(($0 + "\n").utf8)) },
        stub: @Sendable (String) -> Extra? = { _ in nil }
    ) async -> Int32 {
        // Autostart first: launchd starts the machine, and the docker
        // context's builder is chosen from the running engine. The default
        // runtime last: only once the engine runs, and never in the way of
        // the steps before it.
        var extras: [String] = []
        if parsed.autostart { extras.append("autostart") }
        if parsed.headless { extras.append(contentsOf: ["api", "links", "sandbox-kernel"]) }
        if parsed.docker { extras.append("docker") }
        let makesDefault = bootstrap.makesDefaultLast
        if makesDefault { extras.append(defaultStepID) }
        let total = HVFMachineBootstrap.StepID.allCases.count + extras.count
        if parsed.dryRun {
            let steps = bootstrap.plan()
            if json {
                emit(
                    Report(
                        ok: true, root: bootstrap.layout.root.path, steps: steps, extra: [], next: [],
                        engineIsDefault: bootstrap.engineIsDefault), out: out)
            } else {
                out("setup would, under \(bootstrap.layout.root.path):")
                for step in steps { out(line(step, total: total)) }
                for (offset, extra) in extras.enumerated() {
                    out(extraLine(index: steps.count + offset + 1, total: total, id: extra, state: .pending, ""))
                }
            }
            return steps.contains { $0.state == .failed } ? ExitCode.failure : ExitCode.ok
        }
        let quiet = json || parsed.events
        if !quiet { out("setting up the hvf machine under \(bootstrap.layout.root.path)") }
        var steps = await bootstrap.run { event in
            if parsed.events {
                out(record(event, total: total).line())
                return
            }
            guard !json else { return }
            switch event {
            case .started(_, let text): out("      \(text)…")
            case .detail(_, let text): out("      \(text)")
            case .finished(let step): out(line(step, total: total))
            }
        }
        if steps.contains(where: { $0.id == .start && $0.state == .done }) {
            // An explicit start, as `machine start`: the canonical socket
            // follows it under the same rules (a note says when it does not).
            MachineCommands.autoLink(HVFMachineClient(layout: bootstrap.layout, environment: environment))
        }
        let failedStep = steps.first { $0.state == .failed }
        var extra: [Extra] = []
        func announce(_ item: Extra) {
            extra.append(item)
            let index = steps.count + extra.count
            if parsed.events {
                for line in item.lines { out(HVFSetupEvent(kind: .detail, step: item.id, detail: line).line()) }
                out(
                    HVFSetupEvent(
                        kind: .finished, step: item.id, state: item.state.rawValue, detail: item.detail,
                        index: index, total: total
                    ).line())
            } else if !json {
                report(item, index: index, total: total, out: out, err: err)
            }
        }
        // A caller reading --events learns that a long extra step began (the
        // autostart's wait for launchd to boot the engine takes a while).
        func begin(_ id: String, _ text: String) {
            if parsed.events { out(HVFSetupEvent(kind: .started, step: id, detail: text).line()) }
        }
        func perform(_ id: String, _ live: () async -> Extra) async -> Extra {
            if let stubbed = stub(id) { return stubbed }
            return await live()
        }
        if failedStep == nil {
            if parsed.autostart {
                begin("autostart", "starting the engine at login and now (LaunchAgent)")
                announce(
                    await perform("autostart") {
                        await autostartStep(
                            bootstrap.layout, environment: environment, force: parsed.force,
                            waitFor: parsed.options.startedBy != nil ? parsed.options.startTimeout : nil)
                    })
            }
            if parsed.headless, extra.allSatisfy({ $0.state != .failed }) {
                announce(await perform("api") { await apiAutostartStep(environment: environment) })
            }
            if parsed.headless, extra.allSatisfy({ $0.state != .failed }) {
                announce(
                    await perform("links") { linksStep(payload: parsed.options.payload, environment: environment) })
            }
            if parsed.headless, extra.allSatisfy({ $0.state != .failed }) {
                announce(
                    await perform("sandbox-kernel") {
                        sandboxKernelStep(layout: bootstrap.layout, environment: environment)
                    })
            }
            if parsed.docker, extra.allSatisfy({ $0.state != .failed }) {
                begin("docker", "creating the docker context")
                announce(
                    await perform("docker") {
                        await dockerStep(
                            bootstrap.layout, use: parsed.use, force: parsed.force, environment: environment)
                    })
            }
            if makesDefault, let index = steps.firstIndex(where: { $0.id == .defaultRuntime }) {
                // Step 5 said "until the engine runs"; once the run is over it
                // says what came of it: switched, or unchanged and why.
                if extra.allSatisfy({ $0.state != .failed }) {
                    begin(defaultStepID, "making the engine the default runtime")
                    let selection = await bootstrap.makeDefaultLast()
                    announce(
                        Extra(
                            id: defaultStepID, state: selection.state, detail: selection.detail, lines: [],
                            previousDefault: selection.previous))
                    steps[index] = selection.step
                } else {
                    steps[index] = .init(
                        .defaultRuntime, .kept,
                        "\(bootstrap.persistedDefault) (unchanged: setup stopped before its last step)")
                }
            }
        }
        let stopped = steps.contains { $0.id == .start && $0.state == .skipped } && parsed.options.startedBy == nil
        // Where setup stopped, and why: a step, else an extra step.
        let failure =
            failedStep.map { "\($0.id.title): \($0.detail)" }
            ?? extra.first { $0.state == .failed }.map { "\($0.id): \($0.detail)" }
        let next =
            failure == nil
            ? nextSteps(bootstrap.layout, parsed: parsed, environment: environment, stopped: stopped) : []
        let retry = retryCommand(parsed.arguments, failed: failedStep)
        // Unasked, the default is never changed: one line says when the
        // engine runs but is not it.
        let notice =
            !quiet && failure == nil && !parsed.options.makeDefault ? await bootstrap.engineDefault().notice : nil
        let engineIsDefault = bootstrap.engineIsDefault
        if parsed.events {
            out(
                HVFSetupEvent(
                    kind: .result, detail: next.joined(separator: "    "), ok: failure == nil, failure: failure,
                    retry: retry, engineIsDefault: engineIsDefault
                ).line())
        } else if json {
            emit(
                Report(
                    ok: failure == nil, root: bootstrap.layout.root.path, steps: steps, extra: extra, next: next,
                    engineIsDefault: engineIsDefault), out: out)
        } else if let failure {
            err("error: setup stopped at \(failure)")
            if let retry { err("next: \(retry)") }
        } else {
            if let notice { out(notice) }
            if !next.isEmpty { out("next: " + next.joined(separator: "    ")) }
        }
        return failure == nil ? ExitCode.ok : ExitCode.failure
    }

    static func line(_ step: HVFMachineBootstrap.Step, total: Int) -> String {
        let index = (HVFMachineBootstrap.StepID.allCases.firstIndex(of: step.id) ?? 0) + 1
        return extraLine(index: index, total: total, id: step.id.title, state: step.state, step.detail)
    }

    static func extraLine(
        index: Int, total: Int, id: String, state: HVFMachineBootstrap.StepState, _ detail: String
    ) -> String {
        let title = id.padding(toLength: 16, withPad: " ", startingAt: 0)
        let prefix =
            switch state {
            case .failed: "failed: "
            case .pending: detail.isEmpty ? "pending" : "pending: "
            default: ""
            }
        return "[\(index)/\(total)] \(title)\(prefix)\(detail)"
    }

    static func report(
        _ item: Extra, index: Int, total: Int, out: @Sendable (String) -> Void, err: @Sendable (String) -> Void
    ) {
        out(extraLine(index: index, total: total, id: item.id, state: item.state, item.detail))
        for line in item.lines {
            if line.hasPrefix("note: ") { err(line) } else { out("      \(line)") }
        }
    }

    /// `micropod docker install [--use]` as a step. With no docker command
    /// on the Mac, the context is made through Micropod's own, by its path
    /// in the app bundle. Then Micropod's docker is linked as `micropod
    /// docker cli install` links it by default (`docker` in ~/.local/bin),
    /// once it serves run, build and compose
    /// (`DockerCommandInstall.defaultLinkCapabilities`), while no other
    /// container engine is installed (else one note says which, and how to
    /// link it anyway), and unless someone removed it on purpose (`micropod
    /// docker cli uninstall`).
    static func dockerStep(
        _ layout: HVFMachineLayout, use: Bool, force: Bool = false, environment: [String: String]
    ) async -> Extra {
        let wiring = HVFDockerWiring(layout: layout, environment: environment)
        let client = HVFMachineClient(layout: layout, environment: environment)
        do {
            let outcome = try wiring.install(
                use: use, builder: .auto, force: force, machine: await DockerCommands.machine(client))
            var actions = outcome.actions
            var notes = outcome.notes
            let command = DockerCommandInstall(environment: environment, engineSocket: layout.dockerSocket)
            do {
                if let linked = try command.linkByDefault() {
                    actions += linked.actions
                    notes += linked.notes
                } else if command.optedOut {
                    notes.append(
                        "Micropod's docker command stays unlinked: it was removed on purpose (`micropod docker cli "
                            + "install` links it again)")
                }
            } catch {
                notes.append("Micropod's docker command was not linked: \(HVFMachineBootstrap.errorText(error))")
            }
            return Extra(
                id: "docker", state: .done, detail: actions.first ?? "docker context micropod",
                lines: Array(actions.dropFirst()) + notes.map { "note: \($0)" })
        } catch {
            return Extra(id: "docker", state: .failed, detail: HVFMachineBootstrap.errorText(error), lines: [])
        }
    }

    /// `micropod machine autostart on` as a step; with `waitFor`, then waits
    /// for the machine launchd starts (a start kickstarts the job).
    static func autostartStep(
        _ layout: HVFMachineLayout, environment: [String: String], force: Bool = false, waitFor: Duration?
    ) async
        -> Extra
    {
        let agent = HVFMachineAutostartAgent(layout: layout, environment: environment)
        let program = HVFMachineAutostartAgent.resolveProgram(
            explicit: nil, environment: environment, current: CLIInstall.currentExecutable())
        do {
            var lines = try await agent.enable(load: true, program: program, force: force)
            let summary = await agent.status().summary
            if let waitFor {
                try await HVFMachineClient(layout: layout, environment: environment).ensureRunning(timeout: waitFor)
                lines.append("machine: running under launchd")
            }
            return Extra(
                id: "autostart", state: .done, detail: lines.first ?? summary, lines: Array(lines.dropFirst()))
        } catch {
            return Extra(id: "autostart", state: .failed, detail: HVFMachineBootstrap.errorText(error), lines: [])
        }
    }

    /// Installs and loads `com.skunkworq.micropod.api` LaunchAgent for headless setups.
    static func apiAutostartStep(environment: [String: String]) async -> Extra {
        let agent = MicropodAPIAutostartAgent(environment: environment)
        do {
            let lines = try await agent.enable(load: true)
            return Extra(
                id: "api", state: .done, detail: lines.last ?? "com.skunkworq.micropod.api enabled",
                lines: Array(lines.dropLast()))
        } catch {
            return Extra(id: "api", state: .failed, detail: HVFMachineBootstrap.errorText(error), lines: [])
        }
    }

    /// Refreshes `~/.local/bin/{micropod,micropod-mcp}` symlinks into the active app bundle.
    static func linksStep(payload: URL?, environment: [String: String]) -> Extra {
        let home = FileManager.default.homeDirectoryForCurrentUser
        let fm = FileManager.default
        let candidates: [URL] = [
            payload,
            CLIInstall.kind(of: CLIInstall.currentExecutable()).appBundle,
            home.appendingPathComponent(".micropod/current/Micropod.app"),
            URL(fileURLWithPath: "/Applications/Micropod.app"),
        ].compactMap { $0 }
        guard
            let bundle = candidates.first(where: {
                fm.isExecutableFile(atPath: $0.appendingPathComponent("Contents/MacOS/micropod-cli").path)
            })
        else {
            return Extra(
                id: "links", state: .skipped, detail: "no Micropod.app bundle found to link into ~/.local/bin",
                lines: [])
        }
        do {
            let changes = try CLIInstall.linkTools(from: bundle)
            let summary = changes.map { change -> String in
                switch change {
                case .unchanged(let name): return "\(name) (unchanged)"
                case .created(let name): return "\(name) (linked)"
                case .repointed(let name): return "\(name) (repointed)"
                case .replaced(let name, let backup): return "\(name) (replaced; backup \(backup))"
                }
            }.joined(separator: ", ")
            return Extra(id: "links", state: .done, detail: summary.isEmpty ? "up to date" : summary, lines: [])
        } catch {
            return Extra(id: "links", state: .failed, detail: HVFMachineBootstrap.errorText(error), lines: [])
        }
    }

    /// Refreshes `~/.micropod/sandbox/kernels/default.kernel-arm64` from Micropod's HVF kernel if available.
    static func sandboxKernelStep(layout: HVFMachineLayout, environment: [String: String]) -> Extra {
        do {
            let refreshed = try SandboxVM.refreshStandaloneKernelIfAvailable(
                environment: environment, hvfLayout: layout, packagedExecutable: CLIInstall.currentExecutable())
            return Extra(
                id: "sandbox-kernel", state: refreshed ? .done : .skipped,
                detail: refreshed ? "standalone sandbox kernel synced with HVF kernel" : "no HVF kernel available",
                lines: [])
        } catch {
            return Extra(
                id: "sandbox-kernel", state: .failed, detail: HVFMachineBootstrap.errorText(error), lines: [])
        }
    }

    /// The commands a finished setup suggests: the docker context and
    /// autostart, unless they are in place or were just done.
    static func nextSteps(_ layout: HVFMachineLayout, parsed: Parsed, environment: [String: String], stopped: Bool)
        -> [String]
    {
        var next: [String] = []
        let wiring = HVFDockerWiring(layout: layout, environment: environment)
        if !parsed.docker, (try? wiring.loadRecord()) == nil { next.append("micropod docker install --use") }
        let autostartRecord = layout.root.appendingPathComponent("autostart.json")
        if !parsed.autostart, !FileManager.default.fileExists(atPath: autostartRecord.path) {
            next.append("micropod machine autostart on")
        }
        if stopped { next.insert("micropod machine start", at: 0) }
        return next
    }

    static func emit(_ report: Report, out: @Sendable (String) -> Void) {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        out(String(decoding: (try? encoder.encode(report)) ?? Data(), as: UTF8.self))
    }
}
