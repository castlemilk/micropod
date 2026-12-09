import Darwin
import Foundation
import MicropodBuildInfo
import MicropodCore
import MicropodRuntime

/// Simple, direct hard replacement of a Micropod installation (app bundle or
/// headless `~/.micropod/current`), its `~/.local/bin/{micropod,micropod-mcp}`
/// symlinks, its HVF runtime payload, and its user LaunchAgents.
///
/// No mandatory Cuttlefish drain, no launchd rig-upgrade helper, no Sparkle
/// socket handshake, no `alpine` smoke container pull, no checking the OLD
/// bundle's signature, and no cross-volume `renamex_np` refusal. Callers that
/// want graceful draining first call the standalone Rig Drain API
/// (`POST /v1/rig/drain` or `micropod machine drain start`).
enum HardReplaceUpgrade {
    struct Options: Equatable {
        var fromPath: URL?
        var version: String?
        var channel: String?
        var manifestURL: URL?
        var feedURL: URL?
        var appPath: URL?
        var headless: Bool = false
        var noVerify: Bool = false
        var noHVF: Bool = false
        var noRestart: Bool = false
    }

    struct Result: Codable, Equatable {
        var ok: Bool
        var previousVersion: String?
        var targetVersion: String
        var targetRevision: String?
        var mode: String
        var installedPath: String
        var hvfUpdated: Bool
        var hvfDetail: String?
        var restartedServices: [String]
    }

    static let boolFlags: Set<String> = [
        "--force", "--replace", "--hard", "--disruptive", "--headless", "--no-verify", "--no-hvf", "--no-restart",
        "--foreground", "--already-drained", "--force-undrained", "--no-smoke",
    ]
    static let valueFlags: Set<String> = [
        "--from", "--version", "--channel", "--manifest", "--feed", "--app",
    ]

    static func parse(_ args: [String]) throws -> Options {
        let parsed = try parseArgs(
            args, boolFlags: boolFlags, valueFlags: valueFlags, commandName: "update replace")
        guard parsed.positionals.isEmpty else {
            throw UsageError(message: "update replace takes no positional arguments")
        }
        var opts = Options()
        if let rawFrom = parsed.value("--from") {
            opts.fromPath = URL(fileURLWithPath: NSString(string: rawFrom).expandingTildeInPath)
        }
        if let ver = parsed.value("--version") {
            guard ReleaseVersion(ver) != nil else {
                throw UsageError(message: "invalid --version '\(ver)' (expected X.Y.Z)")
            }
            opts.version = ver
        }
        opts.channel = parsed.value("--channel")
        opts.manifestURL = try RigUpgradeCommands.parseManifestURL(parsed.value("--manifest"))
        if let rawFeed = parsed.value("--feed") {
            opts.feedURL = try RigUpgradeCommands.feedURL(feed: rawFeed, channel: nil, environment: [:], saved: { nil })
        }
        if let rawApp = parsed.value("--app") {
            opts.appPath = URL(fileURLWithPath: NSString(string: rawApp).expandingTildeInPath)
        }
        opts.headless = parsed.has("--headless")
        opts.noVerify = parsed.has("--no-verify")
        opts.noHVF = parsed.has("--no-hvf")
        opts.noRestart = parsed.has("--no-restart")
        return opts
    }

    static func run(_ args: [String], json: Bool) async throws -> Int32 {
        let opts = try parse(args)
        let progress: @Sendable (String) -> Void = { line in
            if !json { FileHandle.standardError.write(Data("\(line)\n".utf8)) }
        }
        let result = try await execute(
            opts,
            home: FileManager.default.homeDirectoryForCurrentUser,
            hvfLayout: HVFMachineLayout(),
            progress: progress)
        if json {
            let enc = JSONEncoder()
            enc.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
            print(String(decoding: try enc.encode(result), as: UTF8.self))
        } else {
            let from = result.previousVersion.map { "\($0) → " } ?? ""
            print("replaced Micropod \(from)\(result.targetVersion) (\(result.mode) at \(result.installedPath))")
            if let hvfDetail = result.hvfDetail {
                print("  hvf: \(hvfDetail)")
            }
            if !result.restartedServices.isEmpty {
                print("  restarted: \(result.restartedServices.joined(separator: ", "))")
            }
        }
        return ExitCode.ok
    }

    /// Executes a direct hard replacement against `home` and `hvfLayout`.
    /// Fully isolated when passed a temporary `home` and `hvfLayout` in tests.
    static func execute(
        _ opts: Options,
        home: URL,
        hvfLayout: HVFMachineLayout,
        binDirectory: URL? = nil,
        launch: (any RigLaunchControlling)? = nil,
        stopDesktopApp: (@Sendable (URL) -> Bool)? = nil,
        launchDesktopApp: (@Sendable (URL) -> Void)? = nil,
        hvfEnvironment: HVFUpdateEnvironment? = nil,
        progress: @escaping @Sendable (String) -> Void = { _ in }
    ) async throws -> Result {
        let fm = FileManager.default
        let work = fm.temporaryDirectory.appendingPathComponent("micropod-replace-\(UUID().uuidString)")
        try fm.createDirectory(at: work, withIntermediateDirectories: true)
        defer { try? fm.removeItem(at: work) }

        // 1. Obtain and unpack the target Micropod.app bundle.
        let extractedApp = work.appendingPathComponent("Micropod.app")
        var releaseVersionHint: String?
        var releaseRevisionHint: String?

        if let local = opts.fromPath {
            try unpackLocalSource(local, to: extractedApp, progress: progress)
        } else {
            let release = try await SelfUpdate.resolveRelease(
                feed: opts.feedURL,
                manifestURL: opts.manifestURL,
                version: opts.version,
                channel: opts.channel,
                preferTarball: true)
            releaseVersionHint = release.version.description
            releaseRevisionHint = release.sourceRevision
            let artifactName = release.isTarball ? "Micropod.tgz" : "Micropod.dmg"
            let download = work.appendingPathComponent(artifactName)
            progress("downloading Micropod \(release.version) (\(ByteFormat.string(Int64(release.length))))…")
            if release.url.isFileURL {
                try fm.copyItem(at: release.url, to: download)
            } else {
                let (tempFile, response) = try await URLSession.shared.download(from: release.url)
                defer { try? fm.removeItem(at: tempFile) }
                guard (response as? HTTPURLResponse)?.statusCode == 200 else {
                    throw MicropodError.message(
                        "download failed: HTTP \((response as? HTTPURLResponse)?.statusCode ?? 0)")
                }
                try fm.moveItem(at: tempFile, to: download)
            }
            if !opts.noVerify {
                let data = try Data(contentsOf: download, options: .alwaysMapped)
                _ = try SelfUpdate.verifyDownloadedArtifact(data, for: release)
                progress("signature verified; unpacking")
            }
            try SelfUpdate.extractApp(from: download, isTarball: release.isTarball, to: extractedApp)
        }

        let cliInBundle = extractedApp.appendingPathComponent("Contents/MacOS/micropod-cli")
        guard fm.isExecutableFile(atPath: cliInBundle.path) else {
            throw MicropodError.message(
                "target bundle at \(extractedApp.path) does not contain Contents/MacOS/micropod-cli")
        }
        let info = readBundleInfo(extractedApp)
        let targetVersion = info.version ?? releaseVersionHint ?? "unknown"
        let targetRevision = info.revision ?? releaseRevisionHint

        // Determine install mode: explicit --app wins, else --headless, else auto-detect
        // headless when ~/.micropod/current exists and /Applications/Micropod.app does not.
        let headlessCurrent = home.appendingPathComponent(".micropod/current")
        let defaultApp = URL(fileURLWithPath: "/Applications/Micropod.app")
        let useHeadless: Bool
        let targetPath: URL
        if let explicitApp = opts.appPath {
            useHeadless = false
            targetPath = explicitApp
        } else if opts.headless {
            useHeadless = true
            targetPath = headlessCurrent
        } else if !fm.fileExists(atPath: defaultApp.path) && fm.fileExists(atPath: headlessCurrent.path) {
            useHeadless = true
            targetPath = headlessCurrent
        } else {
            useHeadless = false
            targetPath = defaultApp
        }

        let previousVersion = readBundleInfo(targetPath).version

        // 2. Best-effort stop running processes & LaunchAgents (never requires draining).
        let isRealHome =
            HVFMachineLayout.canonicalPath(home.path)
            == HVFMachineLayout.canonicalPath(FileManager.default.homeDirectoryForCurrentUser.path)
        let launchAgentsDir = home.appendingPathComponent("Library/LaunchAgents")
        let launchCtl: any RigLaunchControlling = launch ?? RigLaunchctl()
        let apiPlist = launchAgentsDir.appendingPathComponent("\(MicropodAPIAutostartAgent.standardLabel).plist")
        let machineLabel = HVFMachineAutostartAgent.label(for: hvfLayout, home: home)
        let machinePlist = launchAgentsDir.appendingPathComponent("\(machineLabel).plist")

        var desktopWasRunning = false
        if !useHeadless {
            if let stopDesktopApp {
                desktopWasRunning = stopDesktopApp(targetPath)
            } else if isRealHome, targetPath.path == defaultApp.path {
                desktopWasRunning = await RigAppProcesses().isRunning(targetPath)
                if desktopWasRunning {
                    progress("stopping Micropod.app…")
                    try? await RigAppProcesses().stop(targetPath, timeout: .seconds(10))
                }
            }
        }
        let apiWasPresent = fm.fileExists(atPath: apiPlist.path)
        let machineWasPresent = fm.fileExists(atPath: machinePlist.path)
        if isRealHome || launch != nil {
            if apiWasPresent {
                try? await launchCtl.bootout(MicropodAPIAutostartAgent.standardLabel)
            }
        }

        // 3. Hard-replace the bundle cleanly (works across volumes and over any previous state).
        let installedBundle: URL
        if useHeadless {
            let shortRev = targetRevision.map { "-" + String($0.prefix(12)) } ?? ""
            let releaseDir = home.appendingPathComponent(".micropod/releases/\(targetVersion)\(shortRev)")
            let destApp = releaseDir.appendingPathComponent("Micropod.app")
            progress("installing headless bundle to \(destApp.path)…")
            try replaceBundleAtomically(from: extractedApp, to: destApp)
            try RigUpgradeEngine.atomicSymlinkSwap(target: destApp.path, at: headlessCurrent)
            installedBundle = headlessCurrent
        } else {
            progress("replacing \(targetPath.path)…")
            try replaceBundleAtomically(from: extractedApp, to: targetPath)
            installedBundle = targetPath
        }

        // Refresh ~/.local/bin/{micropod,micropod-mcp} symlinks.
        let targetBin = binDirectory ?? home.appendingPathComponent(".local/bin")
        _ = try? CLIInstall.linkTools(from: installedBundle, into: targetBin)
        // Micropod's docker links follow the bundle when it moved; where
        // docker is wired to the engine (the `micropod` context), `docker`
        // on PATH is Micropod's by default while no other container engine
        // is installed, unless someone removed it on purpose (`micropod
        // docker cli uninstall`).
        var dockerEnvironment = ProcessInfo.processInfo.environment
        dockerEnvironment["HOME"] = home.path
        if binDirectory != nil || !isRealHome { dockerEnvironment["MICROPOD_DOCKER_LINK_DIR"] = targetBin.path }
        let dockerCommand = DockerCommandInstall(
            environment: dockerEnvironment, engineSocket: hvfLayout.dockerSocket,
            current: installedBundle.appendingPathComponent("Contents/MacOS/micropod-cli"))
        _ = try? dockerCommand.refreshLinks()
        if (try? HVFDockerWiring(layout: hvfLayout, docker: nil, environment: dockerEnvironment).loadRecord()) != nil,
            let linked = try? dockerCommand.linkByDefault()
        {
            for line in linked.actions where !line.hasSuffix("(unchanged)") { progress(line) }
        }

        // 4. Stage and hard-activate HVF payload in lockstep if an HVF machine exists.
        var hvfUpdated = false
        var hvfDetail: String?
        if !opts.noHVF, SelfUpdate.hvfInstalled(hvfLayout) {
            if (try? HVFPayloadStore.resolveAssets(from: .directory(installedBundle))) != nil {
                progress("staging and activating HVF payload \(targetVersion)…")
                _ = try HVFPayloadStore.stage(
                    from: .directory(installedBundle),
                    version: targetVersion,
                    revision: targetRevision ?? "unknown",
                    layout: hvfLayout,
                    verifySignature: !opts.noVerify,
                    progress: progress)
                let activation = try await HVFPayloadStore.activate(
                    layout: hvfLayout,
                    force: true,
                    drainTimeout: .zero,
                    environment: hvfEnvironment,
                    progress: progress)
                hvfUpdated = [.activated, .noop].contains(activation.action)
                hvfDetail = "\(activation.action.rawValue): \(activation.detail)"
                guard hvfUpdated else {
                    throw MicropodError.message("HVF payload activation failed: \(activation.detail)")
                }
                _ = try? HVFPayloadStore.pruneVersions(layout: hvfLayout, keep: 2)
            } else {
                hvfDetail = "skipped (bundle carries no HVF payload)"
            }
        }
        if isRealHome {
            _ = try? SandboxVM.refreshStandaloneKernelIfAvailable(hvfLayout: hvfLayout)
        }

        // 5. Restart user LaunchAgents / desktop app if requested.
        var restarted: [String] = []
        if !opts.noRestart {
            if isRealHome || launch != nil {
                if apiWasPresent {
                    try? await launchCtl.bootstrap(apiPlist, label: MicropodAPIAutostartAgent.standardLabel)
                    restarted.append(MicropodAPIAutostartAgent.standardLabel)
                }
                if machineWasPresent, !(await launchCtl.isLoaded(machineLabel)) {
                    try? await launchCtl.bootstrap(machinePlist, label: machineLabel)
                    restarted.append(machineLabel)
                }
            }
            if desktopWasRunning, !useHeadless {
                if let launchDesktopApp {
                    launchDesktopApp(installedBundle)
                    restarted.append("Micropod.app")
                } else if isRealHome {
                    _ = try? await RigAppProcesses().launch(
                        installedBundle, controlSocket: AppControlClient.defaultSocketPath, budget: .seconds(120))
                    restarted.append("Micropod.app")
                }
            }
        }

        return Result(
            ok: true,
            previousVersion: previousVersion,
            targetVersion: targetVersion,
            targetRevision: targetRevision,
            mode: useHeadless ? "headless" : "app",
            installedPath: installedBundle.path,
            hvfUpdated: hvfUpdated,
            hvfDetail: hvfDetail,
            restartedServices: restarted)
    }

    static func unpackLocalSource(_ source: URL, to destination: URL, progress: @Sendable (String) -> Void) throws {
        let fm = FileManager.default
        var isDir: ObjCBool = false
        guard fm.fileExists(atPath: source.path, isDirectory: &isDir) else {
            throw MicropodError.message("--from path does not exist: \(source.path)")
        }
        if isDir.boolValue {
            let directApp =
                fm.fileExists(atPath: source.appendingPathComponent("Contents/MacOS/micropod-cli").path)
                ? source
                : source.appendingPathComponent("Micropod.app")
            guard fm.fileExists(atPath: directApp.appendingPathComponent("Contents/MacOS/micropod-cli").path) else {
                throw MicropodError.message(
                    "\(source.path) does not contain Micropod.app with Contents/MacOS/micropod-cli")
            }
            progress("copying \(directApp.path)…")
            try SelfUpdate.run("/usr/bin/ditto", [directApp.path, destination.path])
            return
        }
        let lower = source.lastPathComponent.lowercased()
        let isTarball = lower.hasSuffix(".tgz") || lower.hasSuffix(".tar.gz")
        let isDMG = lower.hasSuffix(".dmg")
        guard isTarball || isDMG else {
            throw MicropodError.message("--from expects a Micropod.app directory, .tgz/.tar.gz tarball, or .dmg")
        }
        progress("unpacking \(source.lastPathComponent)…")
        try SelfUpdate.extractApp(from: source, isTarball: isTarball, to: destination)
    }

    /// Stages `source` into a sibling temp directory beside `destination` (guaranteed same volume),
    /// swaps atomically via rename, and cleans up the old bundle on success (restoring on failure).
    static func replaceBundleAtomically(from source: URL, to destination: URL) throws {
        let fm = FileManager.default
        let parent = destination.deletingLastPathComponent()
        try fm.createDirectory(at: parent, withIntermediateDirectories: true)
        let staged = parent.appendingPathComponent(".\(destination.lastPathComponent).stage-\(UUID().uuidString)")
        defer { try? fm.removeItem(at: staged) }
        try SelfUpdate.run("/usr/bin/ditto", [source.path, staged.path])

        var backup: URL?
        var st = stat()
        if lstat(destination.path, &st) == 0 {
            let prev = parent.appendingPathComponent(".\(destination.lastPathComponent).prev-\(UUID().uuidString)")
            guard rename(destination.path, prev.path) == 0 else {
                throw MicropodError.message(
                    "could not move existing \(destination.path) aside: \(String(cString: strerror(errno)))")
            }
            backup = prev
        }
        guard rename(staged.path, destination.path) == 0 else {
            let err = String(cString: strerror(errno))
            if let backup { _ = rename(backup.path, destination.path) }
            throw MicropodError.message("could not install \(destination.path): \(err)")
        }
        if let backup { try? fm.removeItem(at: backup) }
    }

    static func readBundleInfo(_ bundle: URL) -> (version: String?, revision: String?) {
        let candidates = [
            bundle.appendingPathComponent("Contents/Info.plist"),
            bundle.appendingPathComponent("Micropod.app/Contents/Info.plist"),
        ]
        for plist in candidates {
            guard let data = FileManager.default.contents(atPath: plist.path),
                let dict = try? PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any]
            else { continue }
            let version = dict["CFBundleShortVersionString"] as? String
            let revision = dict["MicropodSourceRevision"] as? String
            if version != nil || revision != nil { return (version, revision) }
        }
        return (nil, nil)
    }
}
