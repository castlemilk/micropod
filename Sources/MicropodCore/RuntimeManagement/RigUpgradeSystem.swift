import Darwin
import Foundation
import Security
import SwiftProtobuf

// The live implementations of what RigUpgradeEngine drives. Tests replace
// every one of them; nothing here runs during `swift test`.

/// Runs a short-lived tool and collects its output.
enum RigProcess {
    static func run(_ path: String, _ arguments: [String], timeout: Duration = .seconds(30)) async -> (
        status: Int32, output: String
    ) {
        await withCheckedContinuation { continuation in
            DispatchQueue.global(qos: .userInitiated).async {
                let process = Process()
                process.executableURL = URL(fileURLWithPath: path)
                process.arguments = arguments
                let pipe = Pipe()
                process.standardOutput = pipe
                process.standardError = pipe
                process.standardInput = FileHandle.nullDevice
                do { try process.run() } catch {
                    continuation.resume(returning: (-1, error.localizedDescription))
                    return
                }
                let seconds = Double(timeout.components.seconds)
                let timer = DispatchWorkItem { if process.isRunning { process.terminate() } }
                DispatchQueue.global().asyncAfter(deadline: .now() + seconds, execute: timer)
                let data = pipe.fileHandleForReading.readDataToEndOfFile()
                process.waitUntilExit()
                timer.cancel()
                continuation.resume(
                    returning: (
                        process.terminationStatus,
                        String(decoding: data, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
                    ))
            }
        }
    }
}

/// The user's launchd domain through `/bin/launchctl` (or `executable`:
/// tests and throwaway machines name a stand-in that records its calls).
public struct RigLaunchctl: RigLaunchControlling {
    public static let defaultExecutable = "/bin/launchctl"
    public let domain: String
    public let executable: String
    public init(domain: String = "gui/\(getuid())", executable: String = Self.defaultExecutable) {
        self.domain = domain
        self.executable = executable
    }

    public func isLoaded(_ label: String) async -> Bool {
        await RigProcess.run(executable, ["print", domain + "/" + label]).status == 0
    }

    /// `program = …` from `launchctl print`, else the first argument.
    static func program(fromPrint output: String) -> String? {
        let lines = output.split(separator: "\n").map { $0.trimmingCharacters(in: .whitespaces) }
        if let line = lines.first(where: { $0.hasPrefix("program = ") }) {
            return String(line.dropFirst("program = ".count))
        }
        if let start = lines.firstIndex(of: "arguments = {"), start + 1 < lines.count, lines[start + 1] != "}" {
            return lines[start + 1]
        }
        return nil
    }

    /// `loadedProgram` for the caller's GUI domain, synchronously and bounded
    /// (two seconds); used only for a journal that has not disrupted anything.
    public static func loadedProgramNow(_ label: String) -> String? {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/bin/launchctl")
        process.arguments = ["print", "gui/\(getuid())/" + label]
        let pipe = Pipe()
        process.standardOutput = pipe
        process.standardError = FileHandle.nullDevice
        process.standardInput = FileHandle.nullDevice
        guard (try? process.run()) != nil else { return nil }
        let timer = DispatchWorkItem { if process.isRunning { process.terminate() } }
        DispatchQueue.global().asyncAfter(deadline: .now() + 2, execute: timer)
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        timer.cancel()
        guard process.terminationStatus == 0 else { return nil }
        return program(fromPrint: String(decoding: data, as: UTF8.self)) ?? ""
    }

    public func loadedProgram(_ label: String) async -> String? {
        let result = await RigProcess.run(executable, ["print", domain + "/" + label])
        guard result.status == 0 else { return nil }
        return Self.program(fromPrint: result.output) ?? ""
    }

    public func bootout(_ label: String) async throws {
        let result = await RigProcess.run(executable, ["bootout", domain + "/" + label], timeout: .seconds(60))
        guard result.status != 0, await isLoaded(label) else { return }
        throw MicropodError.message("launchctl bootout \(label) failed (\(result.status)): \(result.output)")
    }

    public func bootstrap(_ plist: URL, label: String) async throws {
        if let loaded = await loadedProgram(label) {
            if loaded == RigUpgradeEngine.programPath(plist) { return }
            try await bootout(label)
        }
        let result = await RigProcess.run(executable, ["bootstrap", domain, plist.path])
        guard result.status != 0, !(await isLoaded(label)) else { return }
        throw MicropodError.message("launchctl bootstrap \(label) failed (\(result.status)): \(result.output)")
    }

    public func kickstart(_ label: String) async throws {
        let result = await RigProcess.run(executable, ["kickstart", domain + "/" + label])
        guard result.status == 0 else {
            throw MicropodError.message("launchctl kickstart \(label) failed (\(result.status)): \(result.output)")
        }
    }
}

/// Every running process's executable path.
public enum RigProcessTable {
    public static func processes() -> [(pid: Int32, path: String)] {
        let count = proc_listallpids(nil, 0)
        guard count > 0 else { return [] }
        var pids = [Int32](repeating: 0, count: Int(count) + 128)
        let actual = proc_listallpids(&pids, Int32(pids.count * MemoryLayout<Int32>.size))
        guard actual > 0, actual <= pids.count else { return [] }
        return pids.prefix(Int(actual)).compactMap { pid in
            UpdateServiceWitness.processPath(pid).map { (pid, $0) }
        }
    }

    @Sendable public static func executables() -> [String] { processes().map(\.path) }

    /// A process's argv from `KERN_PROCARGS2` (argc, the exec path, padding,
    /// then argv); nil when it cannot be read, as for another user's process.
    public static func arguments(_ pid: Int32) -> [String]? {
        var argmax: Int32 = 0
        var size = MemoryLayout<Int32>.size
        var mib: [Int32] = [CTL_KERN, KERN_ARGMAX]
        guard sysctl(&mib, 2, &argmax, &size, nil, 0) == 0, argmax > 0 else { return nil }
        var buffer = [UInt8](repeating: 0, count: Int(argmax))
        size = buffer.count
        mib = [CTL_KERN, KERN_PROCARGS2, pid]
        guard sysctl(&mib, 3, &buffer, &size, nil, 0) == 0, size > 4 else { return nil }
        let argc = buffer.withUnsafeBytes { $0.load(as: Int32.self) }
        var index = 4
        while index < size, buffer[index] != 0 { index += 1 }  // exec path
        while index < size, buffer[index] == 0 { index += 1 }  // padding
        var out: [String] = []
        while out.count < Int(argc), index < size {
            let start = index
            while index < size, buffer[index] != 0 { index += 1 }
            out.append(String(decoding: buffer[start..<index], as: UTF8.self))
            index += 1
        }
        return out
    }

    /// The executable of a TCP port's single listener.
    @Sendable public static func portOwner(_ port: UInt16) -> String? {
        guard let owners = EndpointOwners.tcpListeners(port: port), owners.count == 1, let pid = owners.first else {
            return nil
        }
        return UpdateServiceWitness.processPath(pid)
    }
}

/// The desktop app and the agents it spawns from its own bundle.
public struct RigAppProcesses: RigAppControlling {
    /// Agents an app outside the dedicated runtime runs as its children.
    static let agents = ["MicropodAPI", "micropod-docker-shim", "micropod-sharedfs"]
    public init() {}

    /// The path as the process table reports it. realpath(3), not
    /// `resolvingSymlinksInPath`, which strips /private and so never matches
    /// proc_pidpath for anything under /var or /tmp.
    static func real(_ app: URL) -> URL {
        var buffer = [CChar](repeating: 0, count: Int(PATH_MAX) + 1)
        guard let resolved = realpath(app.path, &buffer) else { return app }
        return URL(fileURLWithPath: String(cString: resolved))
    }

    static func mainExecutable(_ app: URL) -> String {
        let app = real(app)
        let plist = app.appendingPathComponent("Contents/Info.plist")
        let info =
            FileManager.default.contents(atPath: plist.path).flatMap {
                try? PropertyListSerialization.propertyList(from: $0, format: nil) as? [String: Any]
            }
        let name = info?["CFBundleExecutable"] as? String ?? "Micropod"
        return app.appendingPathComponent("Contents/MacOS/" + name).path
    }

    private func pids(_ paths: Set<String>) -> [Int32] {
        RigProcessTable.processes().filter { paths.contains($0.path) }.map(\.pid)
    }

    public func isRunning(_ app: URL) async -> Bool { !pids([Self.mainExecutable(app)]).isEmpty }

    /// Freezes the app (SIGSTOP), so it neither respawns its agents nor runs
    /// its quit path; ends the agents it spawned from its bundle gracefully
    /// (SIGTERM, then SIGKILL after 10 s), so the API's in-process VMs,
    /// docker-shim and shared-fs tear down; then SIGKILLs the app. Its quit
    /// path never runs: that is where Sparkle installs an update staged for
    /// quit, which would replace the bundle under this upgrade.
    public func stop(_ app: URL, timeout: Duration) async throws {
        let main = Self.mainExecutable(app)
        let agents = Set(Self.agents.map { Self.real(app).appendingPathComponent("Contents/MacOS/" + $0).path })
        for pid in pids([main]) { kill(pid, SIGSTOP) }
        var agentFailure: Error?
        do {
            try await terminate(agents, signal: SIGTERM, timeout: .seconds(10))
        } catch {
            agentFailure = error
        }
        try await terminate([main], signal: SIGKILL, timeout: timeout)
        if let agentFailure { throw agentFailure }
    }

    private func terminate(_ paths: Set<String>, signal: Int32, timeout: Duration) async throws {
        var running = pids(paths)
        guard !running.isEmpty else { return }
        for pid in running { kill(pid, signal) }
        let deadline = ContinuousClock.now + timeout
        while !running.isEmpty, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(200))
            running = pids(paths)
        }
        for pid in running { kill(pid, SIGKILL) }
        for _ in 0..<25 where !pids(paths).isEmpty { try await Task.sleep(for: .milliseconds(200)) }
        guard pids(paths).isEmpty else {
            throw MicropodError.message("\(paths.sorted().joined(separator: ", ")) did not exit")
        }
    }

    public func launch(_ app: URL) async throws {
        if await isRunning(app) { return }
        let result = await RigProcess.run("/usr/bin/open", ["-g", app.path])
        guard result.status == 0 else {
            throw MicropodError.message("Could not launch \(app.path): \(result.output)")
        }
        for _ in 0..<150 {
            if await isRunning(app) { return }
            try await Task.sleep(for: .milliseconds(200))
        }
        throw MicropodError.message("\(app.lastPathComponent) did not start")
    }
}

/// Health gate probes: sockets accept, the Connect API answers Ping with the
/// expected release and components, the app reports itself, and a smoke
/// container runs and is removed through the same API.
public struct RigHealthProbe: RigHealthProbing {
    public init() {}

    private func call<Response: Message>(
        port: UInt16, _ service: String, _ method: String, _ body: some Message, timeout: TimeInterval = 5
    ) async throws -> Response {
        var request = URLRequest(url: URL(string: "http://127.0.0.1:\(port)/api/micropod.v1.\(service)/\(method)")!)
        request.httpMethod = "POST"
        request.timeoutInterval = timeout
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.httpBody = try body.jsonUTF8Data()
        let configuration = URLSessionConfiguration.ephemeral
        configuration.timeoutIntervalForResource = timeout + 5
        let session = URLSession(configuration: configuration)
        defer { session.finishTasksAndInvalidate() }
        let (data, response) = try await session.data(for: request)
        guard (response as? HTTPURLResponse)?.statusCode == 200 else {
            throw MicropodError.message(
                "\(method) answered \((response as? HTTPURLResponse)?.statusCode ?? 0): "
                    + String(decoding: data.prefix(300), as: UTF8.self))
        }
        var options = JSONDecodingOptions()
        options.ignoreUnknownFields = true
        return try Response(jsonUTF8Data: data, options: options)
    }

    private func ping(_ port: UInt16) async throws -> Micropod_V1_PingResponse {
        try await call(port: port, "SystemService", "Ping", Micropod_V1_Empty())
    }

    public func connectAnswers(port: UInt16) async -> Bool { (try? await ping(port)) != nil }

    public func components(port: UInt16) async -> [RigObservedComponent]? {
        guard let ping = try? await ping(port) else { return nil }
        return Self.observed(ping)
    }

    static func observed(_ ping: Micropod_V1_PingResponse) -> [RigObservedComponent] {
        ping.components.map { RigObservedComponent(name: $0.name, version: $0.version, state: $0.state) }
    }

    /// Each required component Ping does not report running at its release.
    public static func componentFailures(
        _ required: [RigComponentExpectation], reported: [RigObservedComponent]
    ) -> [String] {
        required.compactMap { want in
            let seen = reported.first { $0.name == want.name }
            guard seen?.version != want.version || seen?.state != "running" else { return nil }
            return "\(want.name) is \(seen?.state ?? "unreported") at \(seen?.version ?? "no release"), "
                + "not running \(want.version): \(want.remedy)"
        }
    }

    /// A socket that accepted before the upgrade and does not now; a link
    /// (`~/.micropod/docker.sock` to the engine's socket) names its target.
    public static func socketFailure(_ path: String) -> String? {
        guard ComponentProbe.observeSocket(path, followingLinks: true) != .accepting else { return nil }
        guard let target = try? FileManager.default.destinationOfSymbolicLink(atPath: path) else {
            return "\(path) does not accept connections, though it did before the upgrade"
        }
        return "\(path) links to \(target), which does not accept connections, though it did before the upgrade: "
            + "whatever serves \(target) is down (for the hvf engine, `micropod machine status` says why)"
    }

    public func check(_ expectation: RigHealthExpectation) async -> RigHealthReport {
        var report = RigHealthReport()
        report.failures += expectation.sockets.compactMap(Self.socketFailure)
        if expectation.connectRequired {
            do {
                let ping = try await ping(expectation.connectPort)
                report.runtimeAvailable = ping.status == "running"
                if expectation.connectVersionGated, ping.micropodVersion != expectation.version {
                    report.failures.append(
                        "The Connect API reports \(ping.micropodVersion.isEmpty ? "no release" : ping.micropodVersion), "
                            + "not \(expectation.version)")
                }
                report.failures += Self.componentFailures(expectation.components, reported: Self.observed(ping))
            } catch {
                report.failures.append(
                    "The Connect API on :\(expectation.connectPort) did not answer Ping: \(error.localizedDescription)")
            }
        }
        if expectation.appRunning {
            do {
                let status = try await AppControlClient(socketPath: expectation.appControlSocket, requestTimeout: 3)
                    .updateStatus()
                let version = status["currentVersion"] as? String ?? ""
                let revision = status["currentSourceRevision"] as? String ?? ComponentProbe.unknown
                if version != expectation.version
                    || (revision != ComponentProbe.unknown && revision != expectation.revision)
                {
                    report.failures.append(
                        "The app reports \(version) (\(revision.prefix(12))), not \(expectation.version)")
                }
            } catch {
                report.failures.append("The app does not answer on its control socket: \(error.localizedDescription)")
            }
        }
        return report
    }

    /// Statuses a runtime passes through on its way to `running` (an hvf
    /// machine started on demand, a guest still booting): waited out.
    static let transientRuntimeStatuses: Set<String> = ["starting", "not-ready"]

    public func smoke(_ expectation: RigHealthExpectation, image: String) async throws {
        let port = expectation.connectPort
        // An upgrade that restarted the API (or swapped the hvf payload)
        // may find the default runtime still coming up: wait for it.
        let deadline = ContinuousClock.now + .seconds(180)
        var status = try await ping(port).status
        while Self.transientRuntimeStatuses.contains(status), ContinuousClock.now < deadline {
            try await Task.sleep(for: .seconds(1))
            status = try await ping(port).status
        }
        guard status == "running" else {
            throw MicropodError.message(
                "The default runtime is not running (status \(status.isEmpty ? "unknown" : status))")
        }
        var run = Micropod_V1_RunContainerRequest()
        run.image = image
        run.name =
            "mp-rig-smoke-" + expectation.operation.uuidString.prefix(8).lowercased() + "-"
            + UUID().uuidString.prefix(4).lowercased()
        run.detach = true
        run.entrypoint = "/bin/sh"
        run.arguments = ["-c", "exit 0"]
        run.labels = ["micropod.rig-upgrade": expectation.operation.uuidString]
        let created: Micropod_V1_ContainerRef = try await call(
            port: port, "ContainerService", "RunContainer", run, timeout: 300)
        let id = created.id.isEmpty ? run.name : created.id
        var delete = Micropod_V1_DeleteContainerRequest()
        delete.id = id
        delete.force = true
        do {
            var wait = Micropod_V1_WaitContainerRequest()
            wait.id = id
            wait.timeoutSeconds = 60
            let result: Micropod_V1_WaitContainerResponse = try await call(
                port: port, "ContainerService", "WaitContainer", wait, timeout: 75)
            guard result.exited, result.exitCode == 0 else {
                throw MicropodError.message("The smoke container ended \(result.state) with exit \(result.exitCode)")
            }
        } catch {
            let _: Micropod_V1_Empty? = try? await call(port: port, "ContainerService", "DeleteContainer", delete)
            throw error
        }
        let _: Micropod_V1_Empty = try await call(port: port, "ContainerService", "DeleteContainer", delete)
    }
}

/// Micropod's Developer ID signature on a whole bundle or one executable.
public struct RigCodeSignatureVerifier: RigBundleVerifying {
    public init() {}

    public func verifyApp(_ bundle: URL) throws {
        var code: SecStaticCode?
        var requirement: SecRequirement?
        let rule =
            "anchor apple generic and certificate leaf[subject.OU] = \"" + IsolatedRuntimePolicy.teamIdentifier
            + "\" and identifier \"" + RigUpgradeLayout.appBundleIdentifier + "\""
        let flags = SecCSFlags(
            rawValue: UInt32(kSecCSStrictValidate | kSecCSCheckAllArchitectures | kSecCSCheckNestedCode))
        guard SecStaticCodeCreateWithPath(bundle as CFURL, [], &code) == errSecSuccess, let code,
            SecRequirementCreateWithString(rule as CFString, [], &requirement) == errSecSuccess,
            SecStaticCodeCheckValidity(code, flags, requirement) == errSecSuccess
        else {
            throw MicropodError.message("\(bundle.path) does not carry Micropod's sealed Developer ID signature")
        }
    }

    public func verifyExecutable(_ url: URL, identifier: String) throws {
        try RuntimeCodeIdentity.verifyExecutable(url, identifier: identifier)
    }
}

extension RigCodeSignatureVerifier {
    /// This process carries Micropod's Developer ID signature, which App
    /// Management requires of a process that replaces Micropod's app.
    @Sendable public static func verifySelf() throws {
        var code: SecCode?
        var requirement: SecRequirement?
        let rule =
            "anchor apple generic and certificate leaf[subject.OU] = \"" + IsolatedRuntimePolicy.teamIdentifier + "\""
        guard SecCodeCopySelf([], &code) == errSecSuccess, let code,
            SecRequirementCreateWithString(rule as CFString, [], &requirement) == errSecSuccess,
            SecCodeCheckValidity(code, [], requirement) == errSecSuccess
        else {
            throw MicropodError.message(
                "This micropod is not signed by Micropod's Developer ID, so macOS would not let it replace the app; "
                    + "run the release's own CLI")
        }
    }
}

/// Which running Sparkle helpers are installing Micropod. A helper carries
/// the signature of whoever ships its host app, so another app from the
/// same developer runs helpers signed by Micropod's team with Sparkle's
/// identifiers: the signature says a process is Sparkle's, never whose.
/// Sparkle ties each helper to its host: `Autoupdate` takes the host's
/// bundle identifier as its first argument and `Updater.app` the host app's
/// path, and they run from the host's Sparkle framework or from Sparkle's
/// cache for the host, `~/Library/Caches/<bundle identifier>/org.sparkle-project.Sparkle/`.
struct RigSparkleInstallerMatcher: Sendable, Equatable {
    /// Micropod's app, as installed and as the process table reports it.
    var appPaths: [String]
    /// The installed app's bundle identifier and the release's.
    var bundleIdentifiers: [String]
    /// Sparkle's cache for each of those identifiers, ending in `/`.
    var cacheRoots: [String]

    init(appPaths: [String], bundleIdentifiers: [String], homes: [String]) {
        let identifiers = Self.unique(bundleIdentifiers)
        self.appPaths = Self.unique(appPaths.map(Self.normalized))
        self.bundleIdentifiers = identifiers
        cacheRoots = Self.unique(homes.map(Self.normalized)).flatMap { home in
            identifiers.map { home + "/Library/Caches/" + $0 + "/org.sparkle-project.Sparkle/" }
        }
    }

    /// The app `layout` installs; its bundle identifier from its Info.plist.
    init(layout: RigUpgradeLayout) {
        let app = RigAppProcesses.real(layout.appPath)
        let info = FileManager.default.contents(atPath: app.appendingPathComponent("Contents/Info.plist").path)
            .flatMap { try? PropertyListSerialization.propertyList(from: $0, format: nil) as? [String: Any] }
        let installed = (info?["CFBundleIdentifier"] as? String).map { [$0] } ?? []
        self.init(
            appPaths: [layout.appPath.path, app.path],
            bundleIdentifiers: installed + [RigUpgradeLayout.appBundleIdentifier],
            homes: [layout.home.path, RigAppProcesses.real(layout.home).path])
    }

    /// A path one of Sparkle's helpers may run from: worth a closer look.
    static func isCandidate(_ path: String) -> Bool {
        path.contains("Sparkle") || ["Autoupdate", "Updater", "Installer"].contains(where: path.contains)
    }

    /// Sparkle's helpers sign as `Autoupdate` (the installer) or
    /// `org.sparkle-project.*` (Updater.app and the XPC services).
    static func isSparkleIdentifier(_ identifier: String) -> Bool {
        identifier == "Autoupdate" || identifier.hasPrefix("org.sparkle-project.")
    }

    /// Whether the process at `path` with `arguments` (argv, from argv[0])
    /// is a Sparkle helper for Micropod. `signingIdentifier` is its signing
    /// identifier when Micropod's team signed it; nil when another team did
    /// or its signature cannot be read, and then only its path can tie it to
    /// Micropod.
    func matches(path: String, arguments: [String], signingIdentifier: String?) -> Bool {
        guard Self.isCandidate(path) else { return false }
        let inApp = path.contains("Sparkle") && appPaths.contains { path.hasPrefix($0 + "/") }
        let inCache = cacheRoots.contains { path.hasPrefix($0) }
        guard let signingIdentifier else { return inApp || inCache }
        guard Self.isSparkleIdentifier(signingIdentifier) else { return false }
        let namesMicropod = arguments.dropFirst().contains { argument in
            bundleIdentifiers.contains(argument)
                || (argument.hasPrefix("/") && appPaths.contains(Self.normalized(argument)))
        }
        return inApp || inCache || namesMicropod
    }

    /// Without trailing slashes. Not `standardizedFileURL`, which strips
    /// /private, so never matches proc_pidpath for anything under /var or /tmp.
    private static func normalized(_ path: String) -> String {
        var path = path
        while path.count > 1, path.hasSuffix("/") { path.removeLast() }
        return path
    }

    private static func unique(_ values: [String]) -> [String] {
        var seen = Set<String>()
        return values.filter { seen.insert($0).inserted }
    }
}

extension RigUpgradeEnvironment {
    /// The Sparkle installers running for Micropod (``RigSparkleInstallerMatcher``),
    /// each as its pid and path; nil when none is.
    static func sparkleInstaller(_ layout: RigUpgradeLayout) -> String? {
        let matcher = RigSparkleInstallerMatcher(layout: layout)
        let found = RigProcessTable.processes().filter { process in
            RigSparkleInstallerMatcher.isCandidate(process.path)
                && matcher.matches(
                    path: process.path, arguments: RigProcessTable.arguments(process.pid) ?? [],
                    signingIdentifier: signingIdentifier(process.pid, team: IsolatedRuntimePolicy.teamIdentifier))
        }
        guard !found.isEmpty else { return nil }
        return found.map { "pid \($0.pid) at \($0.path)" }.joined(separator: ", ")
    }

    /// The signing identifier of a process signed by `team`; nil when it is
    /// not, or its signature cannot be read.
    static func signingIdentifier(_ pid: Int32, team: String) -> String? {
        var code: SecCode?
        var requirement: SecRequirement?
        var staticCode: SecStaticCode?
        var information: CFDictionary?
        let rule = "anchor apple generic and certificate leaf[subject.OU] = \"" + team + "\""
        guard
            SecCodeCopyGuestWithAttributes(
                nil, [kSecGuestAttributePid as String: NSNumber(value: pid)] as CFDictionary, [], &code)
                == errSecSuccess, let code,
            SecRequirementCreateWithString(rule as CFString, [], &requirement) == errSecSuccess,
            SecCodeCheckValidity(code, [], requirement) == errSecSuccess,
            SecCodeCopyStaticCode(code, [], &staticCode) == errSecSuccess, let staticCode,
            SecCodeCopySigningInformation(staticCode, [], &information) == errSecSuccess
        else { return nil }
        return (information as? [String: Any])?[kSecCodeInfoIdentifier as String] as? String
    }

    /// Maintenance sockets of Cuttlefish agents in other accounts' homes.
    static func otherCoordinators(_ layout: RigUpgradeLayout) -> [String] {
        let own = layout.home.resolvingSymlinksInPath().path
        let homes = (try? FileManager.default.contentsOfDirectory(atPath: "/Users")) ?? []
        return homes.map { "/Users/" + $0 }.filter { URL(fileURLWithPath: $0).resolvingSymlinksInPath().path != own }
            .map { $0 + "/.cuttlefish/runner-state/micropod-maintenance.sock" }
            .filter { FileManager.default.fileExists(atPath: $0) }
    }

    /// The host's real launchd, processes, rig coordinator and probes.
    public static func live(
        layout: RigUpgradeLayout,
        drainSocket: String? = nil,
        hvf: any RigHVFControlling = RigNoOpHVFController(),
        log: @escaping @Sendable (String) -> Void = { _ in }
    ) -> Self {
        Self(
            launch: RigLaunchctl(), app: RigAppProcesses(),
            drain: RigCuttlefishDrain(home: layout.home, socketPath: drainSocket),
            health: RigHealthProbe(), verifier: RigCodeSignatureVerifier(), hvf: hvf,
            dedicatedRuntime: { (try? IsolatedRuntimeIdentity.readRootOwned())?.ownerUID == getuid() },
            runtimeMaintenance: {
                RuntimeAdmission(root: ManagedRuntimeLocation.root.appendingPathComponent("admission")).isClosed
                    || RuntimeAdmission(root: IsolatedRuntimePolicy.admissionRoot).isClosed
            },
            desktopInstaller: { sparkleInstaller(layout) },
            otherCoordinators: { otherCoordinators(layout) },
            verifySwapper: RigCodeSignatureVerifier.verifySelf,
            runningExecutables: RigProcessTable.executables, portOwner: RigProcessTable.portOwner, log: log)
    }
}
