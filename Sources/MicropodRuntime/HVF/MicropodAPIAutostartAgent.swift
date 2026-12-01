import Darwin
import Foundation
import MicropodCore

/// Per-user LaunchAgent `com.skunkworq.micropod.api` launching `MicropodAPI`
/// in headless/CLI setups (`RunAtLoad` + `KeepAlive: { Crashed: true }`).
///
/// Mirrors `HVFMachineAutostartAgent`: testable with `MICROPOD_LAUNCHCTL` and
/// `MICROPOD_LAUNCH_AGENTS_DIR` or injected `RigLaunchControlling`.
public struct MicropodAPIAutostartAgent: Sendable {
    public static let standardLabel = "com.skunkworq.micropod.api"
    public static let legacyLabel = RigUpgradeLayout.connectLabel  // "dev.micropod.api"
    public static let defaultPath = "/usr/bin:/bin:/usr/sbin:/sbin"

    public let label: String
    public let home: URL
    public let launchAgentsDirectory: URL
    public let environment: [String: String]
    let launch: any RigLaunchControlling

    public init(
        environment: [String: String] = ProcessInfo.processInfo.environment,
        home: URL = FileManager.default.homeDirectoryForCurrentUser,
        label: String = Self.standardLabel,
        launch: (any RigLaunchControlling)? = nil,
        launchAgentsDirectory: URL? = nil
    ) {
        self.label = label
        self.home = home
        self.environment = environment
        self.launchAgentsDirectory =
            launchAgentsDirectory
            ?? HVFMachineAutostartAgent.launchAgentsDirectory(environment: environment, home: home)
        self.launch = launch ?? HVFMachineAutostartAgent.launchControl(environment: environment)
    }

    public var plistURL: URL { launchAgentsDirectory.appendingPathComponent(label + ".plist") }
    public var logURL: URL { home.appendingPathComponent(".micropod/logs/api.log") }

    /// Resolves the `MicropodAPI` binary to launch: explicit path, `MICROPOD_API_BIN`,
    /// sibling of `current` (including app bundle `Contents/MacOS/MicropodAPI`),
    /// headless `~/.micropod/current/Micropod.app`, `/Applications/Micropod.app`,
    /// legacy `~/.micropod/connect/bin/MicropodAPI`, or `~/.local/bin/micropod-api-bin`.
    public static func resolveProgram(
        explicit: String? = nil,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        current: URL = CLIInstall.currentExecutable(),
        home: URL = FileManager.default.homeDirectoryForCurrentUser
    ) -> URL? {
        let fm = FileManager.default
        func expand(_ path: String) -> URL {
            URL(fileURLWithPath: NSString(string: path).expandingTildeInPath)
        }
        if let explicit, !explicit.isEmpty {
            return expand(explicit)
        }
        if let configured = environment["MICROPOD_API_BIN"], !configured.isEmpty {
            return expand(configured)
        }
        let resolvedCurrent = current.resolvingSymlinksInPath()
        var candidates: [URL] = []
        if case .appManaged(let app) = CLIInstall.kind(of: resolvedCurrent) {
            candidates.append(app.appendingPathComponent("Contents/MacOS/MicropodAPI"))
        }
        let siblingDir = resolvedCurrent.deletingLastPathComponent()
        candidates.append(siblingDir.appendingPathComponent("MicropodAPI"))
        candidates.append(siblingDir.appendingPathComponent("micropod-api-bin"))
        // Stable symlink paths for headless installs survive version swaps.
        let headlessCurrentAPI = home.appendingPathComponent(".micropod/current/Contents/MacOS/MicropodAPI")
        let headlessAppAPI = home.appendingPathComponent(".micropod/current/Micropod.app/Contents/MacOS/MicropodAPI")
        candidates.append(headlessCurrentAPI)
        candidates.append(headlessAppAPI)
        candidates.append(URL(fileURLWithPath: "/Applications/Micropod.app/Contents/MacOS/MicropodAPI"))
        candidates.append(home.appendingPathComponent(".micropod/connect/bin/MicropodAPI"))
        candidates.append(home.appendingPathComponent(".local/bin/micropod-api-bin"))
        candidates.append(home.appendingPathComponent(".local/bin/MicropodAPI"))
        for candidate in candidates where fm.isExecutableFile(atPath: candidate.path) {
            // Prefer the stable `~/.micropod/current/...` or `/Applications/Micropod.app/...`
            // path when it points to the same binary, so upgrades don't stale the plist.
            if candidate == headlessCurrentAPI || candidate == headlessAppAPI { return candidate }
            return candidate
        }
        return nil
    }

    public static func plist(
        label: String = Self.standardLabel,
        program: URL,
        logURL: URL,
        environment: [String: String]
    ) -> [String: Any] {
        var variables: [String: String] = [
            "PATH": environment["PATH"].flatMap { $0.isEmpty ? nil : $0 } ?? defaultPath
        ]
        for key in ["MICROPOD_API_PORT", "MICROPOD_API_SOCK", "MICROPOD_HVF_ROOT", "MICROPOD_RUNTIMES_CONFIG"] {
            if let value = environment[key], !value.isEmpty { variables[key] = value }
        }
        return [
            "Label": label,
            "ProgramArguments": [program.path],
            "RunAtLoad": true,
            "KeepAlive": ["Crashed": true],
            "ProcessType": "Interactive",
            "Umask": 0o022,
            "StandardOutPath": logURL.path,
            "StandardErrorPath": logURL.path,
            "EnvironmentVariables": variables,
        ]
    }

    static func plistData(_ plist: [String: Any]) throws -> Data {
        try PropertyListSerialization.data(fromPropertyList: plist, format: .xml, options: 0)
    }

    public struct Status: Codable, Sendable, Equatable {
        public var label: String
        public var plist: String
        public var plistPresent: Bool
        public var loaded: Bool
        public var program: String?
        public var summary: String
    }

    public func status() async -> Status {
        let plistPresent = FileManager.default.fileExists(atPath: plistURL.path)
        let loaded = plistPresent ? await launch.isLoaded(label) : false
        let program = loaded ? await launch.loadedProgram(label) : Self.programFromPlist(plistURL)
        let summary: String
        if loaded {
            summary = "on (launchd \(label), loaded, program \(program ?? "unknown"))"
        } else if plistPresent {
            summary = "installed (launchd \(label), not loaded; loads at next login)"
        } else {
            summary = "off (\(label) not installed)"
        }
        return Status(
            label: label, plist: plistURL.path, plistPresent: plistPresent, loaded: loaded, program: program,
            summary: summary)
    }

    private static func programFromPlist(_ url: URL) -> String? {
        guard let data = try? Data(contentsOf: url),
            let dict = try? PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any]
        else { return nil }
        return (dict["ProgramArguments"] as? [String])?.first ?? dict["Program"] as? String
    }

    /// Writes `com.skunkworq.micropod.api.plist` and (when `load`) boots out any
    /// legacy `dev.micropod.api` agent and loads the new agent.
    @discardableResult
    public func enable(load: Bool = true, program explicit: URL? = nil) async throws -> [String] {
        guard let program = explicit ?? Self.resolveProgram(environment: environment, home: home) else {
            throw MicropodError.message(
                "failedPrecondition: MicropodAPI binary not found (install Micropod.app or set MICROPOD_API_BIN)")
        }
        guard FileManager.default.isExecutableFile(atPath: program.path) else {
            throw MicropodError.message("failedPrecondition: \(program.path) is not executable")
        }
        try FileManager.default.createDirectory(
            at: logURL.deletingLastPathComponent(), withIntermediateDirectories: true)
        let data = try Self.plistData(
            Self.plist(label: label, program: program, logURL: logURL, environment: environment))
        let where_ = "\(label), \(plistURL.path)"
        guard load else {
            try HVFFiles.writeAtomically(data, to: plistURL)
            return ["api autostart: on at next login (\(where_))"]
        }
        var lines: [String] = []
        if await launch.isLoaded(Self.legacyLabel) {
            try? await launch.bootout(Self.legacyLabel)
            lines.append("unloaded legacy \(Self.legacyLabel)")
        }
        let loaded = await launch.isLoaded(label)
        if loaded, (try? Data(contentsOf: plistURL)) == data {
            return ["api autostart: on (\(where_); already loaded)"]
        }
        try HVFFiles.writeAtomically(data, to: plistURL)
        if loaded {
            try await launch.bootout(label)
            lines.append("reloaded \(label)")
        }
        try await launch.bootstrap(plistURL, label: label)
        lines.append("api autostart: on (\(where_); loaded: MicropodAPI runs now and at every login)")
        return lines
    }

    /// Unloads and removes the `com.skunkworq.micropod.api` LaunchAgent.
    @discardableResult
    public func disable() async throws -> [String] {
        var lines: [String] = []
        if await launch.isLoaded(label) {
            try await launch.bootout(label)
            lines.append("unloaded \(label)")
        }
        if FileManager.default.fileExists(atPath: plistURL.path) {
            try FileManager.default.removeItem(at: plistURL)
            lines.append("removed \(plistURL.path)")
        }
        lines.append("api autostart: off")
        return lines
    }

    /// Restarts `com.skunkworq.micropod.api` if currently loaded so it picks up
    /// replaced binaries after an update. Returns true when restarted.
    @discardableResult
    public func restartIfLoaded() async throws -> Bool {
        guard await launch.isLoaded(label) else { return false }
        try await launch.bootout(label)
        if FileManager.default.fileExists(atPath: plistURL.path) {
            try await launch.bootstrap(plistURL, label: label)
            return true
        }
        return false
    }
}
