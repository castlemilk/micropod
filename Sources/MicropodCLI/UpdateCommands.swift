import Foundation
import MicropodBuildInfo
import MicropodCore
import MicropodRuntime

/// `micropod update` — keeping Micropod current: the app (Sparkle, over the
/// app-control socket) and this CLI. A CLI linked into the app bundle
/// updates with the app; a standalone one updates itself (`update cli`).
/// Dispatched before `Services` resolution: no container runtime needed.
enum UpdateCommands {
    static let helpText = """
        micropod update — keep Micropod and this CLI current

        Usage:
          micropod update [status]     the app's and this CLI's versions and updates
          micropod update check        look for a newer version now
          micropod update replace [--from <app|tgz|dmg>] [--version V] [--channel C]
                [--manifest URL] [--feed URL] [--app PATH] [--headless]
                [--no-verify] [--no-hvf] [--no-restart]
                                       hard-replace the installed Micropod bundle, CLI/MCP links,
                                       HVF runtime payload and services directly — no drain required
                                       (call `micropod machine drain` or POST /v1/rig/drain first if
                                       you want graceful draining)
          micropod update apply [--force] [--from <app|tgz|dmg>] [...]
                                       install the update; --force / --from (or headless hosts)
                                       performs a direct hard replacement without draining
          micropod update apply --disruptive [--drain] [--drain-timeout S] [--health-timeout S]
                [--smoke-image IMAGE | --no-smoke] [--force-undrained] [--already-drained]
                [--drain-socket PATH] [--foreground] [--detach] [--channel C]
                [--feed URL] [--manifest URL] [--version V] [--app PATH]
                                       rig upgrade: replace the app (or headless symlink root),
                                       CLI/MCP, docker-shim, shared-fs, Connect API, and HVF
                                       payload at once; draining is opt-in (--drain) and smoke
                                       containers are opt-in (--smoke-image)
          micropod update apply --abandon
                                       drop a rig upgrade that has not stopped anything
          micropod update stage [--channel C] [--feed URL] [--manifest URL] [--version V]
                                       download and verify the target release (and pre-stage its
                                       HVF payload) now, so a later disruptive apply starts offline
          micropod update policy [guarded|disruptive]
                                       how this host takes releases (rigs: disruptive)
          micropod update auto [on|off|status] [--idle-after SECONDS]
          micropod update channel [stable|qualification]  choose the release channel
          micropod update recover      reconcile a retained update transaction
          micropod update recover --rig
                                       resume or roll back an interrupted rig upgrade,
                                       retry a rollback that gave up, release its drain
          micropod update verify [--automatic] [--image IMAGE]
                                       verify live workloads through an update
          micropod update cli [--force] [--channel C] [--feed URL] [--manifest URL]
                [--version V] [--no-activate-hvf] [--rollback]
                                       update a standalone CLI install from the release channel
                                       or signed manifest (signature-verified): the CLI, MCP, API
                                       binaries and HVF payload, or roll back to the previous set
          micropod update hvf [status]   show the running, current, staged and known-good
                                       HVF payloads
          micropod update hvf stage --from <app-or-dir> [--version V] [--revision R]
                                       stage an immutable HVF payload; nothing boots it
                                       until `apply` has verified it
          micropod update hvf apply [--force] [--drain-timeout S]
                                       boot the staged payload, probe it and make it current;
                                       returns to known-good on any failure. Deferred
                                       (exit 75) while containers run, unless --force
          micropod update hvf rollback [--force] [--previous]
                                       return to the last known-good HVF payload; deferred
                                       (exit 75) while containers run, unless --force.
                                       A successful apply made its payload known-good, so
                                       this alone changes nothing then: --previous boots,
                                       probes and activates the payload before the current
                                       one, as `apply` would (the revert of an apply)
          micropod update hvf prune [--keep N]
                                       remove old HVF payload versions (never current,
                                       staged, known-good or the running one)

        App installation requires coordinated workload admission; status explains
        when it is blocked. It links ~/.local/bin/micropod and micropod-mcp into
        its bundle, so they update with it. A CLI installed on its own says so
        after commands once a newer release is out.

        A disruptive rig upgrade asks Cuttlefish to drain (bounded; it goes ahead
        when the wait ends), runs as a launchd helper outside the app it replaces,
        and resumes from its journal after a crash or reboot. The dedicated
        runtime (setup helper, dedicated API, Apple engine) then follows the new
        app in its own coordinated update (`micropod runtime update`). It exits
        0 when the upgrade completed or there was nothing to do, 3 when it was
        refused and nothing changed, and 1 otherwise; every outcome, a refusal
        before staging included, is in ~/.micropod/rig-upgrade/journal.json.
        """

    static func main(_ args: [String], json: Bool) async -> Int32 {
        do {
            switch args.first ?? "status" {
            case "status":
                try await status(json: json, check: false)
            case "check":
                try await status(json: json, check: true)
            case "replace":
                return try await HardReplaceUpgrade.run(Array(args.dropFirst()), json: json)
            case "apply":
                let applyArgs = Array(args.dropFirst())
                if applyArgs.contains("--force") || applyArgs.contains("--replace") || applyArgs.contains("--hard")
                    || applyArgs.contains("--from")
                {
                    return try await HardReplaceUpgrade.run(applyArgs, json: json)
                }
                let request = try RigUpgradeCommands.parseApply(applyArgs, policy: RigUpgradePolicy.read())
                guard request.disruptive else {
                    if !AppControlClient().isReachable {
                        return try await HardReplaceUpgrade.run(applyArgs, json: json)
                    }
                    return try await applyApp(json: json)
                }
                return try await RigUpgradeCommands.apply(request, json: json)
            case "stage":
                return try await RigUpgradeCommands.stage(Array(args.dropFirst()), json: json)
            case "policy":
                return try RigUpgradeCommands.policy(Array(args.dropFirst()), json: json)
            case "rig-helper":
                return await RigUpgradeCommands.helper(Array(args.dropFirst()))
            case "cli":
                return try await updateCLI(Array(args.dropFirst()))
            case "hvf":
                return try await updateHVF(Array(args.dropFirst()), json: json)
            case "auto":
                let value = args.dropFirst().first ?? "status"
                guard ["on", "off", "status"].contains(value) else {
                    throw UsageError(message: "use update auto on, off or status")
                }
                let client = AppControlClient()
                var settings: [String: Any] = ["automaticInstallation": value == "on"]
                if value == "on" { settings["automaticChecks"] = true }
                if let index = args.firstIndex(of: "--idle-after") {
                    guard value != "status", index + 1 < args.count, let seconds = Double(args[index + 1]),
                        seconds.isFinite, (0...3600).contains(seconds)
                    else {
                        throw UsageError(message: "--idle-after requires 0 to 3600 seconds with on or off")
                    }
                    settings["idleSeconds"] = seconds
                }
                if value != "status" {
                    _ = try await client.call("update.configure", params: settings)
                }
                try await status(json: json, check: false)
            case "channel":
                if let value = args.dropFirst().first {
                    guard ["stable", "qualification"].contains(value) else {
                        throw UsageError(message: "choose stable or qualification")
                    }
                    _ = try await AppControlClient().call("update.configure", params: ["channel": value])
                }
                try await status(json: json, check: false)
            case "recover":
                if args.contains("--rig") {
                    return try await RigUpgradeCommands.recover(Array(args.dropFirst()), json: json)
                }
                _ = try await AppControlClient().call("update.recover")
                try await status(json: json, check: false)
            case "verify":
                return try await UpdateVerification.run(Array(args.dropFirst()), json: json)
            case "--refresh":
                await UpdateNotice.refresh()
            case "help", "--help", "-h":
                print(helpText)
            default:
                throw UsageError(message: "unknown update command '\(args[0])'")
            }
            return ExitCode.ok
        } catch let error as UsageError {
            FileHandle.standardError.write(Data("usage: \(error.message)\n".utf8))
            return ExitCode.usage
        } catch {
            FileHandle.standardError.write(Data("error: \(errorMessage(error))\n".utf8))
            return ExitCode.failure
        }
    }

    // MARK: Status

    private static func status(json: Bool, check: Bool) async throws {
        let client = AppControlClient()
        var app: [String: Any]?
        if client.isReachable {
            if check {
                _ = try await client.checkForUpdates()
                var report = try await client.updateStatus()
                for _ in 0..<30 where report["state"] as? String == "checking" {
                    try await Task.sleep(for: .seconds(1))
                    report = try await client.updateStatus()
                }
                app = report
            } else {
                app = try await client.updateStatus()
            }
        }
        let exe = CLIInstall.currentExecutable()
        let kind = CLIInstall.kind(of: exe)
        // The app's check already told us the newest version; ask the feed
        // only for a CLI that updates on its own.
        var latest: String?
        if case .standalone = kind {
            latest = (try? await SelfUpdate.latest())?.version.description
            if let latest { UpdateNotice.save(.init(checkedAt: Date(), latest: latest)) }
        }
        var rigLayout = RigUpgradeLayout()
        if case .appManaged(let bundle) = kind { rigLayout.appPath = bundle }
        let rig = UpdateStateResolver.rig(layout: rigLayout)
        let policy = RigUpgradePolicy.read(layout: rigLayout)
        let hvfStatus = HVFPayloadStore.status(layout: HVFMachineLayout())
        // Micropod's docker command updates with the bundle it links into.
        let dockerCommand = DockerCommandInstall(
            environment: ProcessInfo.processInfo.environment, engineSocket: HVFMachineLayout().dockerSocket
        ).status()
        if json {
            var cli: [String: Any] = ["version": MicropodBuildInfo.version, "path": exe.path]
            switch kind {
            case .appManaged(let bundle):
                cli["install"] = "app"
                cli["app"] = bundle.path
            case .standalone: cli["install"] = "standalone"
            case .development: cli["install"] = "development"
            }
            if let latest { cli["latestVersion"] = latest }
            var out: [String: Any] = ["cli": cli, "policy": policy.rawValue]
            if let app {
                out["app"] = app
                out["installation"] = UpdateInstallationPath.resolve(report: app, policy: policy).dictionary
            }
            if let hvfObj = try? JSONSerialization.jsonObject(with: JSONEncoder().encode(hvfStatus)) {
                out["hvf"] = hvfObj
            }
            if let docker = try? JSONSerialization.jsonObject(with: JSONEncoder().encode(dockerCommand)) {
                out["dockerCommand"] = docker
            }
            if let rig {
                var report: [String: Any] = [
                    "kind": "\(rig.kind)", "phase": rig.phase, "operation": rig.operationID,
                    "currentVersion": rig.currentVersion, "targetVersion": rig.targetVersion, "reason": rig.reason,
                ]
                if let launch = rigAppLaunch(rig, layout: rigLayout) { report["appLaunch"] = launch }
                out["rig"] = report
            }
            let data = try JSONSerialization.data(withJSONObject: out, options: [.prettyPrinted, .sortedKeys])
            print(String(decoding: data, as: UTF8.self))
            return
        }
        if let app {
            for line in statusLines(app: app, policy: policy) { print(line) }
        } else {
            print("Micropod app — not running")
        }
        print(cliLine(kind: kind, path: exe, latest: latest))
        if let hvfLine = hvfStatusLine(hvfStatus) { print(hvfLine) }
        print(dockerCommandLine(dockerCommand))
        if let line = RigUpgradeCommands.statusLine(rig, policy: policy) { print(line) }
        if let rig, let launch = rigAppLaunch(rig, layout: rigLayout) { print("  app launch: " + launch) }
    }

    /// The reported upgrade's latest app launch (RigUpgradeJournal.appLaunch):
    /// when, which release, and what it came to, as a rig reports text.
    static func rigAppLaunch(_ rig: Micropod_V1_UpdateState, layout: RigUpgradeLayout) -> String? {
        guard let journal = try? RigUpgradeStore(layout: layout).read(),
            journal.operation.uuidString == rig.operationID, let launch = journal.appLaunch
        else { return nil }
        return RigReportText.report(launch, home: layout.home.path)
    }

    /// `Docker command — …`: Micropod's docker command and its version,
    /// which is the bundle's.
    static func dockerCommandLine(_ s: DockerCommandInstall.Status) -> String {
        guard s.installed else {
            if s.binary == nil { return "Docker command — none in this Micropod" }
            return s.optedOut == true
                ? "Docker command — removed on purpose (`micropod docker cli install` links it again)"
                : "Docker command — not installed (`micropod docker cli install`)"
        }
        var line = "Docker command — Micropod's \(s.version ?? "?") at \(s.path ?? "?")"
        if let other = s.otherDocker { line += "; \(other) comes first on PATH" }
        if s.modified { line += "; modified: `micropod docker cli status`" }
        return line
    }

    static func appLine(_ status: [String: Any]) -> String {
        let line = appStateLine(status)
        guard let reason = status["restartBlockedReason"] as? String else { return line }
        return line + " — installation blocked: " + reason
    }

    /// The app's lines in `update status`: its state, then whether it installs
    /// by itself on this host and the command that updates the host. Where
    /// guarded installation can never run, that is said once, in words that
    /// name the host, not as a block on every check.
    static func statusLines(app: [String: Any], policy: RigUpgradePolicy) -> [String] {
        let path = UpdateInstallationPath.resolve(report: app, policy: policy)
        let first = path.guardedAvailable || path.hostKind == .development ? appLine(app) : appStateLine(app)
        return [first] + path.lines(channel: app["channel"] as? String ?? "stable")
    }

    private static func appStateLine(_ status: [String: Any]) -> String {
        let current = status["currentVersion"] as? String ?? "?"
        switch status["state"] as? String {
        case "unavailable":
            return "Micropod app \(current) — updates aren't available in development builds"
        case "readyToInstall":
            let staged = status["downloadedVersion"] as? String ?? status["availableVersion"] as? String ?? "?"
            if status["restartBlockedReason"] != nil { return "Micropod app \(current) — \(staged) is downloaded" }
            return
                "Micropod app \(current) — \(staged) is downloaded: `micropod update apply` requests guarded installation"
        case "updateAvailable":
            return
                "Micropod app \(current) — \(status["availableVersion"] as? String ?? "a newer version") is available"
        case "checking":
            return "Micropod app \(current) — checking…"
        case "error":
            if status["restartGuard"] as? String == "recoveryRequired" {
                return "Micropod app \(current) — update recovery required"
            }
            return "Micropod app \(current) — the last check failed: \(status["error"] as? String ?? "unknown error")"
        default:
            let checked = (status["checkedAt"] as? String).map { " (checked \($0))" } ?? ""
            return "Micropod app \(current) — up to date\(checked)"
        }
    }

    static func cliLine(kind: CLIInstall.Kind, path: URL, latest: String?) -> String {
        let version = MicropodBuildInfo.version
        switch kind {
        case .appManaged(let app):
            return "micropod CLI \(version) — part of \(app.path); updates with the app"
        case .development:
            return "micropod CLI \(version) — a development build (\(path.path)); rebuild to update"
        case .standalone:
            if let latest, let newer = ReleaseVersion(latest), let running = ReleaseVersion(version), running < newer {
                return "micropod CLI \(version) — \(latest) is out: `micropod update cli` installs it (\(path.path))"
            }
            return "micropod CLI \(version) — standalone at \(path.path)\(latest.map { ", latest is \($0)" } ?? "")"
        }
    }

    // MARK: Apply

    static func applyApp(json: Bool, quiet: Bool = false) async throws -> Int32 {
        let client = AppControlClient()
        guard client.isReachable else {
            FileHandle.standardError.write(Data("error: Micropod isn't running (no \(client.socketPath))\n".utf8))
            return ExitCode.failure
        }
        var report = try await client.updateStatus()
        if !["updateAvailable", "readyToInstall"].contains(report["state"] as? String ?? "") {
            _ = try await client.checkForUpdates()
            for _ in 0..<60 {
                try await Task.sleep(for: .seconds(1))
                report = try await client.updateStatus()
                if report["state"] as? String != "checking" { break }
            }
        }
        if report["state"] as? String == "upToDate" {
            if !quiet { try await status(json: json, check: false) }
            return ExitCode.ok
        }
        guard let target = report["downloadedVersion"] as? String ?? report["availableVersion"] as? String else {
            throw MicropodError.message(appLine(report))
        }
        // Where the app can never install (no workload admission on this
        // host kind), say what does, instead of failing on its guard.
        let path = UpdateInstallationPath.resolve(report: report, policy: RigUpgradePolicy.read())
        if !path.guardedAvailable, path.command == UpdateInstallationPath.disruptiveCommand {
            throw MicropodError.message(
                "Micropod \(target) is available, but the app cannot install it on this host: \(path.reason ?? "")."
                    + " `\(path.command)` installs it (running jobs are interrupted).")
        }
        for _ in 0..<10 where report["canCheckForUpdates"] as? Bool == false {
            try await Task.sleep(for: .milliseconds(200))
            report = try await client.updateStatus()
        }
        _ = try await client.applyUpdate()
        if !json && !quiet { print("Installing Micropod \(target). Workload services remain running…") }
        // The CLI process and durable operation survive the GUI replacement.
        // Lost replies are observations, never permission to replay an apply.
        for _ in 0..<600 {
            try await Task.sleep(for: .seconds(1))
            if let receipt = try UpdateContinuityStore.standard.read(), receipt.isTerminal {
                guard receipt.phase == .succeeded, receipt.targetVersion == target else {
                    throw MicropodError.message(receipt.detail ?? "The update did not install; its receipt is retained")
                }
                guard let current = try? await client.updateStatus(), current["currentVersion"] as? String == target,
                    current["desktopAdmission"] as? String == "open", current["restartGuard"] as? String == "idle"
                else { continue }
                if !quiet { try await status(json: json, check: false) }
                if !json && !quiet { print("Verified the signed replacement and unchanged workload owners.") }
                return ExitCode.ok
            }
        }
        throw MicropodError.message(
            "Update completion is unconfirmed. Its receipt and workload services are retained; inspect update status before retrying."
        )
    }

    // MARK: CLI self-update

    private static func updateCLI(_ args: [String]) async throws -> Int32 {
        let parsed = try parseArgs(
            args,
            boolFlags: ["--force", "--rollback", "--no-activate-hvf", "--wait-idle"],
            valueFlags: ["--channel", "--feed", "--manifest", "--version", "--from"],
            commandName: "update cli")
        let force = parsed.has("--force")
        let progress: @Sendable (String) -> Void = { FileHandle.standardError.write(Data("\($0)\n".utf8)) }

        if parsed.has("--rollback") {
            let result = try await SelfUpdate.rollback(forceHVF: force, progress: progress)
            if (try? await MicropodAPIAutostartAgent().restartIfLoaded()) == true {
                progress("restarted \(MicropodAPIAutostartAgent.standardLabel)")
            }
            _ = try? SandboxVM.refreshStandaloneKernelIfAvailable()
            let suffix = result.hvfDetail.map { "; \($0)" } ?? ""
            print(
                "rolled back \(result.restoredFiles.joined(separator: " + ")) "
                    + "\(result.fromVersion) → \(result.restoredVersion)\(suffix)")
            return ExitCode.ok
        }

        let exe = CLIInstall.currentExecutable()
        switch CLIInstall.kind(of: exe) {
        case .appManaged(let app):
            // Allow direct hard replacement of an app-managed or headless bundle
            // when --force, --from, --version, or --manifest is specified.
            if force || parsed.value("--from") != nil || parsed.value("--version") != nil
                || parsed.value("--manifest") != nil
            {
                return try await HardReplaceUpgrade.run(args, json: false)
            }
            print("This micropod is part of \(app.path) (`micropod update replace` hard-replaces it).")
            if AppControlClient().isReachable {
                print(appLine(try await AppControlClient().updateStatus()))
            }
            return ExitCode.ok
        case .development:
            if parsed.value("--from") != nil || force {
                return try await HardReplaceUpgrade.run(args, json: false)
            }
            throw MicropodError.message("\(exe.path) is a development build — pass --from <app|tgz> or rebuild it")
        case .standalone:
            break
        }

        let manifestURL = try RigUpgradeCommands.parseManifestURL(parsed.value("--manifest"))
        let explicitFeed: URL?
        if let rawFeed = parsed.value("--feed") {
            explicitFeed = try RigUpgradeCommands.feedURL(feed: rawFeed, channel: nil, environment: [:], saved: { nil })
        } else {
            explicitFeed = nil
        }
        let release = try await SelfUpdate.resolveRelease(
            feed: explicitFeed,
            manifestURL: manifestURL,
            version: parsed.value("--version"),
            channel: parsed.value("--channel"),
            preferTarball: true)
        UpdateNotice.save(.init(checkedAt: Date(), latest: release.version.description))
        if parsed.value("--version") == nil, parsed.value("--manifest") == nil,
            let running = ReleaseVersion(MicropodBuildInfo.version), release.version <= running, !force
        {
            print("micropod \(MicropodBuildInfo.version) is the latest (\(exe.path))")
            return ExitCode.ok
        }
        try await SelfUpdate.install(release, cli: exe, progress: progress)
        if (try? await MicropodAPIAutostartAgent().restartIfLoaded()) == true {
            progress("restarted \(MicropodAPIAutostartAgent.standardLabel)")
        }
        _ = try? SandboxVM.refreshStandaloneKernelIfAvailable()
        let files = SelfUpdate.installedFiles(cli: exe).map(\.path.lastPathComponent).joined(separator: " + ")
        print("updated \(files) \(MicropodBuildInfo.version) → \(release.version)")

        let hvfLayout = HVFMachineLayout()
        if !parsed.has("--no-activate-hvf"), SelfUpdate.hvfInstalled(hvfLayout),
            HVFPayloadStore.status(layout: hvfLayout).staged != nil
        {
            // Hard-replace the HVF payload by default; pass --wait-idle to defer when busy.
            let activateForce = !parsed.has("--wait-idle")
            let (result, signal) = try await withSignalsDeferred(notice: Self.transactionNotice) {
                try await HVFPayloadStore.activate(layout: hvfLayout, force: activateForce, progress: progress)
            }
            print("HVF payload \(result.action.rawValue): \(result.detail)")
            return signal.map { 128 + $0 } ?? hvfExitCode(result.action)
        }
        return ExitCode.ok
    }

    // MARK: Rootless HVF payload lifecycle

    /// `update hvf apply` and `rollback` when nothing was stopped because
    /// workloads run: EX_TEMPFAIL, so a script can retry once idle.
    static let deferredExitCode: Int32 = 75

    /// `update hvf apply`: a rollback means the staged payload failed.
    static func hvfExitCode(_ action: HVFActivationResult.Action) -> Int32 {
        switch action {
        case .noop, .activated: return ExitCode.ok
        case .deferred: return deferredExitCode
        case .rolledBack, .failedRollback, .failed: return ExitCode.failure
        }
    }

    /// `update hvf rollback`: reaching known-good is what it is for.
    static func hvfRollbackExitCode(_ action: HVFActivationResult.Action) -> Int32 {
        switch action {
        case .noop, .rolledBack, .activated: return ExitCode.ok
        case .deferred: return deferredExitCode
        case .failedRollback, .failed: return ExitCode.failure
        }
    }

    static let transactionNotice =
        "micropod: finishing the HVF payload transaction first (stopping half way could leave an unverified "
        + "payload running); exiting when it is done"

    static func hvfStatusLine(_ status: HVFPayloadStatus) -> String? {
        guard
            status.current != nil || status.staged != nil || status.runningVersion != nil
                || !status.availableVersions.isEmpty
        else {
            return nil
        }
        let active = status.current?.version ?? "flat"
        let running = status.runningVersion ?? (status.runningPath != nil ? "flat" : "stopped")
        if status.updatePending {
            let target = status.staged?.version ?? active
            let failed = status.lastActivationFailure.map { "; its last apply failed: \($0)" } ?? ""
            return
                "HVF runtime — running \(running), \(target) staged (update pending: `micropod update hvf apply`\(failed))"
        }
        return "HVF runtime — \(active) (\(running == "stopped" ? "stopped" : "running \(running)"))"
    }

    static func printHVFResult(_ result: HVFActivationResult, json: Bool) throws {
        if json {
            let enc = JSONEncoder()
            enc.outputFormatting = [.prettyPrinted, .sortedKeys]
            print(String(decoding: try enc.encode(result), as: UTF8.self))
        } else {
            print("\(result.action.rawValue): \(result.detail)")
        }
    }

    private static func updateHVF(_ args: [String], json: Bool) async throws -> Int32 {
        let layout = HVFMachineLayout()
        let sub = args.first ?? "status"
        let rest = Array(args.dropFirst())
        switch sub {
        case "status":
            let st = HVFPayloadStore.status(layout: layout)
            if json {
                let enc = JSONEncoder()
                enc.outputFormatting = [.prettyPrinted, .sortedKeys]
                enc.dateEncodingStrategy = .iso8601
                print(String(decoding: try enc.encode(st), as: UTF8.self))
                return ExitCode.ok
            }
            func describe(_ manifest: HVFPayloadManifest?, _ path: String?) -> String? {
                guard let manifest else { return nil }
                return "\(manifest.version) (\(manifest.revision))"
                    + (path.map { " — \(URL(fileURLWithPath: $0).lastPathComponent)" } ?? "")
            }
            print("HVF root:         \(layout.root.path)")
            print("Current (boots):  \(describe(st.current, st.currentPath) ?? "none (legacy flat layout)")")
            print("Staged:           \(describe(st.staged, st.stagedPath) ?? "none")")
            print("Known-good:       \(describe(st.knownGood, st.knownGoodPath) ?? "none")")
            print("Previous:         \(describe(st.previous, st.previousPath) ?? "none")")
            print(
                "Running VM:       \(st.runningVersion ?? (st.runningPath != nil ? "running (legacy flat)" : "stopped"))"
            )
            print("Update pending:   \(st.updatePending ? "yes — run `micropod update hvf apply`" : "no")")
            if let failure = st.lastActivationFailure {
                print("Last apply:       failed — \(failure)")
            }
            if !st.availableVersions.isEmpty {
                print("Versions on disk: \(st.availableVersions.joined(separator: ", "))")
            }
            return ExitCode.ok

        case "stage":
            let parsed = try parseArgs(
                rest, boolFlags: ["--no-verify"], valueFlags: ["--from", "--version", "--revision"],
                commandName: "update hvf stage")
            guard let fromPath = parsed.value("--from") ?? parsed.positionals.first else {
                throw UsageError(message: "update hvf stage --from <Micropod.app-or-dir> [--version V] [--revision R]")
            }
            let version = parsed.value("--version") ?? MicropodBuildInfo.version
            let revision = parsed.value("--revision") ?? MicropodBuildInfo.sourceRevision
            let manifest = try HVFPayloadStore.stage(
                from: .directory(URL(fileURLWithPath: (fromPath as NSString).expandingTildeInPath)),
                version: version,
                revision: revision,
                layout: layout,
                verifySignature: !parsed.has("--no-verify"),
                progress: { if !json { FileHandle.standardError.write(Data("\($0)\n".utf8)) } })
            if json {
                let enc = JSONEncoder()
                enc.outputFormatting = [.prettyPrinted, .sortedKeys]
                enc.dateEncodingStrategy = .iso8601
                print(String(decoding: try enc.encode(manifest), as: UTF8.self))
            } else {
                print(
                    "staged HVF payload \(manifest.version) (\(manifest.revision)); "
                        + "`micropod update hvf apply` boots, verifies and activates it")
            }
            return ExitCode.ok

        case "apply":
            let parsed = try parseArgs(
                rest, boolFlags: ["--force", "--hard"], valueFlags: ["--drain-timeout"], commandName: "update hvf apply"
            )
            let drainSeconds = try parsed.value("--drain-timeout").map { raw -> Int in
                guard let seconds = Int(raw), seconds >= 0 else {
                    throw UsageError(message: "--drain-timeout wants whole seconds, got '\(raw)'")
                }
                return seconds
            }
            let (result, signal) = try await withSignalsDeferred(notice: Self.transactionNotice) {
                try await HVFPayloadStore.activate(
                    layout: layout,
                    force: parsed.has("--force") || parsed.has("--hard"),
                    drainTimeout: .seconds(drainSeconds ?? 0),
                    progress: { if !json { FileHandle.standardError.write(Data("\($0)\n".utf8)) } })
            }
            try printHVFResult(result, json: json)
            return signal.map { 128 + $0 } ?? hvfExitCode(result.action)

        case "rollback":
            let parsed = try parseArgs(
                rest, boolFlags: ["--force", "--previous"], valueFlags: [], commandName: "update hvf rollback")
            let progress: @Sendable (String) -> Void = {
                if !json { FileHandle.standardError.write(Data("\($0)\n".utf8)) }
            }
            if parsed.has("--previous") {
                // Back past known-good, through the same probed activation.
                let manifest = try HVFPayloadStore.restagePrevious(layout: layout)
                progress("staged the previous payload \(manifest.version) (\(manifest.revision)); activating it…")
                let (result, signal) = try await withSignalsDeferred(notice: Self.transactionNotice) {
                    try await HVFPayloadStore.activate(layout: layout, force: parsed.has("--force"), progress: progress)
                }
                try printHVFResult(result, json: json)
                return signal.map { 128 + $0 } ?? hvfExitCode(result.action)
            }
            let (result, signal) = try await withSignalsDeferred(notice: Self.transactionNotice) {
                try await HVFPayloadStore.rollback(layout: layout, force: parsed.has("--force"), progress: progress)
            }
            try printHVFResult(result, json: json)
            return signal.map { 128 + $0 } ?? hvfRollbackExitCode(result.action)

        case "prune":
            let parsed = try parseArgs(rest, boolFlags: [], valueFlags: ["--keep"], commandName: "update hvf prune")
            let keep = parsed.value("--keep").flatMap(Int.init) ?? 2
            let removed = try HVFPayloadStore.pruneVersions(layout: layout, keep: keep)
            if json {
                let data = try JSONSerialization.data(withJSONObject: ["removed": removed], options: [.prettyPrinted])
                print(String(decoding: data, as: UTF8.self))
            } else if removed.isEmpty {
                print("no old HVF payload versions to prune")
            } else {
                print("pruned \(removed.count) HVF payload version(s): \(removed.joined(separator: ", "))")
            }
            return ExitCode.ok

        default:
            throw UsageError(
                message: "unknown update hvf command '\(sub)' (want status, stage, apply, rollback, prune)")
        }
    }
}
