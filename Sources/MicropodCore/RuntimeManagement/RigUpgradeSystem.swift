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

    /// Where a launched app's stdout and stderr go until its control socket
    /// is up, so that what it says before it exits is kept (`open` discards
    /// both by default); nil discards them. Only for a bundle that stops
    /// writing there once it is up (`boundsItsOutput`).
    public var outputLog: URL?
    /// The account whose app this is: its single-instance lock, and the
    /// directory reports name as `~`.
    public var home: URL
    /// How long one launch of the app has to open its control socket; a
    /// launch as a whole has the budget it is given.
    public var readyTimeout: Duration = .seconds(90)
    /// How long a launch waits for the single-instance lock the stopped app
    /// held, before it launches anything.
    public var lockTimeout: Duration = .seconds(30)
    /// How long a launched app has to appear in the process table.
    public var appearTimeout: Duration = .seconds(15)
    var poll: Duration = .milliseconds(250)
    /// `open` (openInBackground); the process table; whether a socket
    /// accepts; the single-instance lock. Variables for tests.
    var open: @Sendable (_ app: URL, _ log: URL?) async -> (status: Int32, output: String) = Self.openInBackground
    var processTable: @Sendable () -> [(pid: Int32, path: String)] = RigProcessTable.processes
    var socketAccepts: @Sendable (String) -> Bool = {
        ComponentProbe.observeSocket($0, followingLinks: true) == .accepting
    }
    var instanceLock: @Sendable (URL) -> AppInstanceLock.State = {
        AppInstanceLock.state(at: AppInstanceLock.url(home: $0))
    }
    /// Whether the bundle carries `com.apple.quarantine`: LaunchServices
    /// then holds its first launch until someone confirms it, which nobody
    /// does on a rig.
    var quarantined: @Sendable (URL) -> Bool = {
        getxattr($0.path, "com.apple.quarantine", nil, 0, 0, XATTR_NOFOLLOW) >= 0
    }
    /// The clock every wait, timeout and reported time reads, and the sleep
    /// between polls. Variables for tests: a scripted app's timeline runs on
    /// a clock that only these sleeps advance, so what a launch reports does
    /// not depend on how busy the machine running the test is.
    var now: @Sendable () -> ContinuousClock.Instant = { .now }
    var sleep: @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) }

    public init(outputLog: URL? = nil, home: URL = URL(fileURLWithPath: NSHomeDirectory())) {
        self.outputLog = outputLog
        self.home = home
    }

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
        processTable().filter { paths.contains($0.path) }.map(\.pid)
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
        let deadline = now() + timeout
        while !running.isEmpty, now() < deadline {
            try await sleep(.milliseconds(200))
            running = pids(paths)
        }
        for pid in running { kill(pid, SIGKILL) }
        for _ in 0..<25 where !pids(paths).isEmpty { try await sleep(.milliseconds(200)) }
        guard pids(paths).isEmpty else {
            throw MicropodError.message("\(paths.sorted().joined(separator: ", ")) did not exit")
        }
    }

    /// The bundle stops writing to a launch log once its control socket is
    /// up (`MicropodLaunchOutputUntilReady` in its Info.plist, read with
    /// `LaunchOutput`). Only such an app's output is kept: an older release
    /// would write to the log for as long as it runs.
    static func boundsItsOutput(_ app: URL) -> Bool {
        let plist = real(app).appendingPathComponent("Contents/Info.plist")
        guard let data = FileManager.default.contents(atPath: plist.path),
            let info = try? PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any]
        else { return false }
        return info[LaunchOutput.infoKey] as? Bool == true
    }

    /// `open -g -n`. With `log`: the app's stdout and stderr appended to it,
    /// and `LaunchOutput`'s variable in its environment, so that it stops
    /// writing there once its control socket is up. `-n` starts an instance
    /// even while LaunchServices still counts the one just stopped as
    /// running (it would only activate that one).
    static func openArguments(_ app: URL, log: URL?) -> [String] {
        var arguments = ["-g", "-n"]
        if let log {
            arguments += [
                "--stdout", log.path, "--stderr", log.path,
                "--env", LaunchOutput.environmentKey + "=" + LaunchOutput.untilControlSocket,
            ]
        }
        return arguments + [app.path]
    }

    @Sendable static func openInBackground(_ app: URL, log: URL?) async -> (status: Int32, output: String) {
        await RigProcess.run("/usr/bin/open", openArguments(app, log: log))
    }

    /// What one launch came to, and when.
    enum Outcome: Equatable {
        /// It answered on its control socket this long after its launch.
        case ready(Duration)
        /// It was seen running, then exited this long after its launch.
        case exited(Duration)
        /// It was never seen running within appearTimeout: it exited at once,
        /// or never started.
        case unseen(Duration)
        /// It ran this long without opening its control socket.
        case noSocket(Duration)

        /// In the closed words a rig reports beyond this Mac.
        var reported: String {
            switch self {
            case .ready(let after): "opened its control socket \(RigAppProcesses.seconds(after)) after its launch"
            case .exited(let after): "exited \(RigAppProcesses.seconds(after)) after its launch"
            case .unseen(let after): "was not seen running within \(RigAppProcesses.seconds(after)) of its launch"
            case .noSocket(let after):
                "ran \(RigAppProcesses.seconds(after)) without opening its control socket"
            }
        }

        /// A launch worth one more try: the process is gone.
        var gone: Bool {
            switch self {
            case .exited, .unseen: true
            case .ready, .noSocket: false
            }
        }
    }

    static func seconds(_ duration: Duration) -> String {
        let value = Double(duration.components.seconds) + Double(duration.components.attoseconds) / 1e18
        return String(format: "%.1f s", value)
    }

    /// Launches the app when it is not running, and waits until it accepts
    /// on its control socket: an app seen in the process table once may
    /// still exit (its single-instance lock taken) or hang before it opens
    /// the socket. Before it launches it waits for the single-instance lock
    /// the stopped app held. An app that exits is launched once more. All of
    /// it within `budget`.
    ///
    /// Returns what happened, for this Mac's journal. Throws
    /// `RigAppLaunchFailure`: its `reported` text, the error's description,
    /// is in closed words with times (it becomes the rollback's reason, which
    /// leaves the Mac); its `detail`, with what the app wrote and the paths
    /// involved, stays in the journal (`appLaunch`).
    public func launch(_ app: URL, controlSocket: String, budget: Duration) async throws -> String {
        let main = Self.mainExecutable(app)
        let name = RigReportText.homeRelative(app.path, home: home.path)
        if !pids([main]).isEmpty, socketAccepts(controlSocket) {
            return "\(name) was running and accepting on its control socket"
        }
        let deadline = now() + budget
        let log = outputLog.flatMap { Self.boundsItsOutput(app) ? $0 : nil }
        var local: [String] = []
        var reported: [String] = []
        for attempt in 1...2 {
            let again = attempt == 1 ? "" : "Launched again, it "
            var running: Int32?
            switch try await awaitInstanceLock(main: main, deadline: deadline) {
            case .free(let waited):
                if let waited {
                    local.append("waited \(Self.seconds(waited)) for the stopped app's single-instance lock")
                }
            case .running(let pid):
                // An instance of the bundle holds the lock: the first
                // launch's, slow to appear. Another would only show it and
                // exit: wait for that one.
                local.append("an instance of the app (pid \(pid)) holds its single-instance lock: waiting for it")
                running = pid
            case .held(let holder, let waited):
                local.append("the single-instance lock stayed held by \(holder) for \(Self.seconds(waited))")
                reported.append(
                    "\(again)found the app's single-instance lock held by another process for "
                        + Self.seconds(waited))
                throw failure(app, name: name, local: local, reported: reported)
            }
            let logStart = log.map(Self.size) ?? 0
            let outcome = try await launchOnce(
                app, main: main, controlSocket: controlSocket, log: log, deadline: deadline, waitingOn: running)
            local.append((attempt == 1 ? "" : "relaunched: ") + outcome.reported)
            if case .ready = outcome { return name + " " + local.joined(separator: "; ") }
            reported.append(again + outcome.reported)
            if let log, let said = Self.output(of: log, since: logStart, home: home.path) {
                local.append("it wrote: " + said)
            }
            guard outcome.gone, attempt == 1, now() < deadline else { break }
        }
        // An instance this launch did not see start may have come up after
        // all: the first launch's, slow to appear, which took the lock while
        // the second exited.
        if answeringInstance(main: main, controlSocket: controlSocket) {
            local.append("an instance of the app answers on its control socket after all")
            return name + " " + local.joined(separator: "; ")
        }
        throw failure(app, name: name, local: local, reported: reported)
    }

    private func failure(_ app: URL, name: String, local: [String], reported: [String]) -> RigAppLaunchFailure {
        var local = local
        var sentences = ["The app " + reported.joined(separator: ". ") + "."]
        if quarantined(app) {
            local.append(
                "the bundle carries com.apple.quarantine: LaunchServices may hold its first launch for someone to "
                    + "confirm it")
            sentences.append("Its bundle carries com.apple.quarantine.")
        }
        sentences.append("What it wrote is kept on the rig: micropod update status shows it.")
        return RigAppLaunchFailure(
            reported: sentences.joined(separator: " "), detail: name + " " + local.joined(separator: "; "))
    }

    /// Whether an instance of the bundle holds the single-instance lock and
    /// accepts on the control socket: the app is up, whichever launch
    /// started it.
    func answeringInstance(main: String, controlSocket: String) -> Bool {
        let running = pids([main])
        guard !running.isEmpty, socketAccepts(controlSocket) else { return false }
        if case .held(let pid?) = instanceLock(home) { return running.contains(pid) }
        return true
    }

    func launchOnce(
        _ app: URL, main: String, controlSocket: String, log: URL?, deadline: ContinuousClock.Instant,
        waitingOn running: Int32? = nil
    ) async throws -> Outcome {
        let before = Set(pids([main]))
        if before.isEmpty {
            let result = await open(app, log)
            guard result.status == 0 else {
                throw RigAppLaunchFailure(
                    reported: "The app could not be opened (open exited \(result.status)).",
                    detail: "Could not launch \(RigReportText.homeRelative(app.path, home: home.path)): "
                        + RigReportText.homeRelative(result.output, home: home.path))
            }
        }
        let start = now()
        let until = min(start + readyTimeout, deadline)
        var pid = running.flatMap { before.contains($0) ? $0 : nil } ?? before.first
        while now() < until {
            if socketAccepts(controlSocket) { return .ready(now() - start) }
            let running = pids([main])
            if let seen = pid {
                if !running.contains(seen) {
                    // Another instance of the bundle (an earlier launch's,
                    // slow to appear) holds the single-instance lock: this
                    // one only showed it and exited. That one is the app:
                    // wait for it.
                    if case .held(let holder?) = instanceLock(home), holder != seen, running.contains(holder) {
                        pid = holder
                        continue
                    }
                    return .exited(now() - start)
                }
            } else if let first = running.first {
                pid = first
            } else if now() - start >= appearTimeout {
                return .unseen(now() - start)
            }
            try await sleep(poll)
        }
        return pid == nil ? .unseen(now() - start) : .noSocket(now() - start)
    }

    enum LockWait {
        case free(waited: Duration?)
        /// A running instance of this bundle holds it.
        case running(pid: Int32)
        case held(holder: String, waited: Duration)
    }

    /// Waits for the single-instance lock: the app stopped last may not have
    /// let go of it yet, and an app launched meanwhile exits at once.
    /// A running instance of the bundle (`main`) that holds it ends the wait:
    /// the app runs, and launching another would only show it.
    func awaitInstanceLock(main: String, deadline: ContinuousClock.Instant) async throws -> LockWait {
        let start = now()
        var state = instanceLock(home)
        func ours() -> Int32? {
            guard case .held(let pid?) = state, pids([main]).contains(pid) else { return nil }
            return pid
        }
        if let pid = ours() { return .running(pid: pid) }
        guard state != .free else { return .free(waited: nil) }
        let until = min(start + lockTimeout, deadline)
        while state != .free, now() < until {
            try await sleep(poll)
            state = instanceLock(home)
            if let pid = ours() { return .running(pid: pid) }
        }
        guard case .held(let pid) = state else { return .free(waited: now() - start) }
        var holder = pid.map { "pid \($0)" } ?? "a process"
        if let pid, let path = UpdateServiceWitness.processPath(pid) {
            holder += " (" + RigReportText.homeRelative(path, home: home.path) + ")"
        }
        return .held(holder: holder, waited: now() - start)
    }

    static func size(_ log: URL) -> UInt64 {
        (try? FileManager.default.attributesOfItem(atPath: log.path))?[.size] as? UInt64 ?? 0
    }

    /// The last of what the app wrote to `log` since `offset`, on one line,
    /// home as `~`.
    static func output(of log: URL, since offset: UInt64, home: String) -> String? {
        guard let handle = try? FileHandle(forReadingFrom: log) else { return nil }
        defer { try? handle.close() }
        guard let end = try? handle.seekToEnd(), end > offset else { return nil }
        let start = max(offset, end > 600 ? end - 600 : 0)
        try? handle.seek(toOffset: start)
        guard let data = try? handle.readToEnd(), !data.isEmpty else { return nil }
        let text = RigReportText.oneLine(String(decoding: data, as: UTF8.self), home: home)
        return text.isEmpty ? nil : text
    }
}

/// A launch of the app that did not come up. Its description is `reported`:
/// closed words and times, which a rig reports beyond this Mac (the
/// rollback's reason). `detail` (what the app wrote, the paths, the lock's
/// holder) stays on this Mac, in the journal's `appLaunch`.
public struct RigAppLaunchFailure: LocalizedError, Sendable, Equatable {
    public let reported: String
    public let detail: String
    public var errorDescription: String? { reported }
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
            launch: RigLaunchctl(),
            app: RigAppProcesses(outputLog: layout.root.appendingPathComponent("app.log"), home: layout.home),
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
