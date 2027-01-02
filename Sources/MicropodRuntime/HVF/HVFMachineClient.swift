import Darwin
import Foundation
import MicropodCore

/// The machine as every non-supervisor process sees it: assets on disk,
/// whether a supervisor holds the lock, and what it last published.
public struct HVFMachineStatus: Sendable, Equatable {
    public var root: String
    public var socket: String
    /// Missing assets by layout name; empty once installed.
    public var missing: [String]
    /// Why an installed layout still cannot host the machine.
    public var problem: String?
    public var supervisorAlive: Bool
    /// The effective phase: `stopped` (or `failed`) whenever no supervisor
    /// holds the lock, whatever a stale state file says.
    public var phase: HVFMachinePhase
    public var state: HVFMachineState?
    /// state.json exists but could not be read.
    public var stateError: String?
    /// True when a newer versioned payload is staged at `<root>/current` than the running VMM loaded.
    public var updatePending: Bool = false
    /// Staged vs running versioned payload summary.
    public var payload: HVFPayloadStatus?

    public var installed: Bool { missing.isEmpty }

    /// One line for `machine status` and engine probes.
    public var summary: String {
        // A locked or disconnected data volume also leaves the assets missing:
        // name the volume, not a missing install.
        if !installed { return problem ?? "not installed: missing \(missing.joined(separator: ", "))" }
        if let problem { return problem }
        if let stateError { return "\(phase.rawValue) (\(stateError))" }
        // Staging never moves `current`: the pending target is what is staged.
        let target = payload?.staged?.version ?? payload?.current?.version
        let pending = updatePending ? ", update pending -> \(target ?? "staged")" : ""
        switch phase {
        case .running:
            return
                "running (vmm pid \(state?.vmmPID.map(String.init) ?? "?"), restarts \(state?.restartCount ?? 0)\(pending))"
        case .starting:
            let restarts = state?.restartCount ?? 0
            return restarts > 0
                ? "starting (restart \(restarts) after: \(state?.lastExitReason ?? "unexpected exit"))" : "starting"
        case .stopping: return "stopping"
        case .failed: return "failed: \(state?.lastExitReason ?? "unknown reason")"
        case .stopped:
            if let state, !supervisorAlive, [.running, .starting, .stopping].contains(state.phase) {
                return "stopped (supervisor pid \(state.supervisorPID) exited without stopping the machine)"
            }
            return "stopped"
        }
    }
}

/// Status, start-on-demand and stop for the shared hvf machine. Safe to use
/// from any number of processes at once: the supervisor lock admits one
/// supervisor, `run/start.lock` keeps concurrent starters from racing to
/// launch, and every caller waits on the same Docker `_ping`.
public struct HVFMachineClient: Sendable {
    /// The guest engine serves Docker API 1.44 through 1.47.
    public static let apiVersion = "v1.44"

    public let layout: HVFMachineLayout
    public let environment: [String: String]
    let inspector: any HVFProcessInspecting
    /// launchd, for a machine whose autostart LaunchAgent is on
    /// (`HVFMachineAutostartAgent`); nil: `MICROPOD_LAUNCHCTL` or
    /// `/bin/launchctl`, asked only when `<root>/autostart.json` says on.
    let launch: (any RigLaunchControlling)?
    /// How `stop` waits between two looks at the supervisor's lock
    /// (`stopPollInterval`); tests replace it.
    var stopPollSleep: @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) }
    /// How long a `launchctl kickstart` has to produce a supervisor before
    /// the start falls back to a detached one; tests shorten it.
    var kickstartHandoverWait: Duration = .seconds(10)

    public init(
        layout: HVFMachineLayout? = nil, environment: [String: String] = ProcessInfo.processInfo.environment,
        inspector: any HVFProcessInspecting = HVFDarwinProcessInspector(), launch: (any RigLaunchControlling)? = nil
    ) {
        self.layout = layout ?? HVFMachineLayout(environment: environment)
        self.environment = environment
        self.inspector = inspector
        self.launch = launch
    }

    public var docker: DockerClient {
        DockerClient(endpoint: .unix(layout.dockerSocket.path), apiVersion: Self.apiVersion)
    }

    /// Whether `machine start` and `machine restart` point the canonical
    /// Docker socket at this machine by themselves. The standard machine
    /// (`~/.micropod/hvf`) does; a throwaway root (`MICROPOD_HVF_ROOT`
    /// elsewhere: the e2e scripts, an agent's scratch machine) does only when
    /// its caller asks, by naming the link in `MICROPOD_DOCKER_SOCK` or with
    /// `MICROPOD_LINK_DOCKER_SOCK=1`, so it never takes `~/.micropod/docker.sock`
    /// even while the rig's own machine is down. `MICROPOD_LINK_DOCKER_SOCK=0`
    /// turns it off for any root. Install, payload activation, rollback and
    /// on-demand starts never link; `machine link-socket` (or the API's
    /// link-socket) always tries, with the same refusal of a live link.
    public static func autoLinksCanonicalDockerSocket(
        layout: HVFMachineLayout, environment: [String: String],
        home: URL = FileManager.default.homeDirectoryForCurrentUser
    ) -> Bool {
        autoLinkRefusal(layout: layout, environment: environment, home: home) == nil
    }

    /// Why `autoLinksCanonicalDockerSocket` is false, or nil when it is true.
    static func autoLinkRefusal(
        layout: HVFMachineLayout, environment: [String: String],
        home: URL = FileManager.default.homeDirectoryForCurrentUser
    ) -> String? {
        switch environment["MICROPOD_LINK_DOCKER_SOCK"]?.lowercased() {
        case "0", "off", "false", "no": return "MICROPOD_LINK_DOCKER_SOCK turns the link off"
        case "1", "on", "true", "yes": return nil
        default: break
        }
        if let explicit = environment["MICROPOD_DOCKER_SOCK"], !explicit.isEmpty { return nil }
        return layout.isStandardRoot(home: home) ? nil : "\(layout.root.path) is not the standard machine root"
    }

    /// What `autoLinkCanonicalDockerSocket` did.
    public enum CanonicalLinkOutcome: Sendable, Equatable {
        /// The canonical link points at this machine.
        case linked(URL)
        /// Not attempted: a throwaway root nobody asked to link, or linking
        /// turned off.
        case skipped(String)
        /// Attempted and refused (another live daemon holds the link) or failed.
        case refused(String)
    }

    /// The link `machine start` and `machine restart` make, under
    /// `autoLinksCanonicalDockerSocket`. Never throws: the machine runs
    /// either way.
    public func autoLinkCanonicalDockerSocket() -> CanonicalLinkOutcome {
        let canonical = HVFMachineLayout.canonicalDockerSocket(environment: environment)
        if let why = Self.autoLinkRefusal(layout: layout, environment: environment) {
            return .skipped(
                "left \(canonical.path) alone: \(why); `micropod machine link-socket` points it here")
        }
        do {
            return .linked(try linkCanonicalDockerSocket())
        } catch {
            return .refused("did not link \(canonical.path): \(error.localizedDescription)")
        }
    }

    /// Atomically links `canonical` (default `~/.micropod/docker.sock`) to this
    /// machine's `run/docker.sock`, replacing a stale socket or a link to one.
    /// Refuses, unless `force`, while another daemon answers on `canonical`:
    /// a socket there, or a link to another machine's live socket (a
    /// throwaway root started with `machine start` must not take over the
    /// rig's Docker endpoint).
    @discardableResult
    public func linkCanonicalDockerSocket(canonical: URL? = nil, force: Bool = false) throws -> URL {
        let linkURL = (canonical ?? HVFMachineLayout.canonicalDockerSocket(environment: environment))
            .standardizedFileURL
        let targetPath = layout.dockerSocket.path
        if linkURL.path == targetPath { return linkURL }
        let fm = FileManager.default
        try fm.createDirectory(at: linkURL.deletingLastPathComponent(), withIntermediateDirectories: true)

        var st = stat()
        if lstat(linkURL.path, &st) == 0 {
            let mode = st.st_mode & S_IFMT
            if mode == S_IFLNK {
                let dest = try? fm.destinationOfSymbolicLink(atPath: linkURL.path)
                if dest == targetPath { return linkURL }
                if let dest, !force, Self.isUnixSocketListening(dest) {
                    throw MicropodError.message(
                        "failedPrecondition: \(linkURL.path) already points at \(dest), where another daemon is "
                            + "listening; stop it or pass --force to point it at this machine")
                }
            } else if mode == S_IFSOCK, !force, Self.isUnixSocketListening(linkURL.path) {
                throw MicropodError.message(
                    "failedPrecondition: another daemon is actively listening on \(linkURL.path); "
                        + "stop it or pass --force to replace it with the HVF socket")
            }
        }

        let staging = linkURL.deletingLastPathComponent()
            .appendingPathComponent(".docker.sock.link.\(UUID().uuidString.prefix(8))")
        try? fm.removeItem(at: staging)
        try fm.createSymbolicLink(atPath: staging.path, withDestinationPath: targetPath)
        guard rename(staging.path, linkURL.path) == 0 else {
            let code = errno
            try? fm.removeItem(at: staging)
            throw MicropodError.message(
                "failed to link \(linkURL.path) -> \(targetPath): \(String(cString: strerror(code)))")
        }
        return linkURL
    }

    private static func isUnixSocketListening(_ path: String) -> Bool {
        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { return false }
        defer { Darwin.close(fd) }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let bytes = path.utf8CString
        guard bytes.count <= MemoryLayout.size(ofValue: addr.sun_path) else { return false }
        withUnsafeMutablePointer(to: &addr.sun_path) { ptr in
            ptr.withMemoryRebound(to: CChar.self, capacity: bytes.count) { dst in
                for i in 0..<bytes.count { dst[i] = bytes[i] }
            }
        }
        return withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sockPtr in
                Darwin.connect(fd, sockPtr, socklen_t(MemoryLayout<sockaddr_un>.size)) == 0
            }
        }
    }

    // MARK: Status

    /// Names the machine's data when its root is a link (`micropod storage
    /// set`, a development volume) to a directory that is not there: its
    /// volume is locked or disconnected. Nil otherwise.
    static func unavailableData(_ root: URL) -> String? {
        guard let target = try? FileManager.default.destinationOfSymbolicLink(atPath: root.path) else { return nil }
        let resolved = URL(fileURLWithPath: target, relativeTo: root.deletingLastPathComponent()).standardizedFileURL
        guard !FileManager.default.fileExists(atPath: resolved.path) else { return nil }
        return "the hvf machine's data is at \(resolved.path), which is not mounted (a locked or disconnected "
            + "volume): unlock or connect it (`micropod storage dev-volume mount` unlocks a development volume)"
    }

    /// Never boots anything and never talks to the guest.
    public func status() -> HVFMachineStatus {
        let alive = HVFFileLock.isHeld(layout.supervisorLock)
        var state: HVFMachineState?
        var stateError: String?
        do {
            state = try HVFMachineState.load(from: layout.state)
        } catch {
            stateError = error.localizedDescription
        }
        let phase: HVFMachinePhase =
            if alive { state?.phase ?? .starting } else if state?.phase == .failed { .failed } else { .stopped }
        let missing = layout.missingAssets()
        let payload = HVFPayloadStore.status(layout: layout, supervisorAlive: alive, state: alive ? state : nil)
        return HVFMachineStatus(
            root: layout.root.path, socket: layout.dockerSocket.path, missing: missing,
            problem: Self.unavailableData(layout.root) ?? (missing.isEmpty ? layout.configurationProblem() : nil),
            supervisorAlive: alive, phase: phase,
            state: state, stateError: stateError, updatePending: payload.updatePending, payload: payload)
    }

    /// Cheap "is there a guest engine to talk to": a live supervisor that
    /// published `running` and a socket on disk. No guest round trip.
    public var isServing: Bool {
        guard FileManager.default.fileExists(atPath: layout.dockerSocket.path),
            HVFFileLock.isHeld(layout.supervisorLock),
            let state = try? HVFMachineState.load(from: layout.state)
        else { return false }
        return state.phase == .running
    }

    /// Result of probing Docker `/_ping` on the guest socket.
    public enum PingOutcome: Sendable, Equatable {
        /// Guest answered HTTP 200.
        case ok
        /// Guest HTTP server answered HTTP 503 reporting a stalled core engine lock.
        case stalled(String)
        /// Unreachable, timed out, or unexpected status.
        case failed
    }

    /// Docker `_ping` on `socket`, distinguishing a guest-reported engine lock
    /// stall (HTTP 503 `"engine state lock stalled"`) from transport/timeout failures.
    public static func pingOutcome(_ socket: URL, timeout: Duration = .seconds(2)) async -> PingOutcome {
        let client = DockerClient(endpoint: .unix(socket.path), apiVersion: apiVersion)
        guard client.reachable else { return .failed }
        do {
            let response = try await client.request("GET", "/_ping", timeout: timeout)
            if response.status == 200 { return .ok }
            if response.status == 503 {
                let msg = response.message.trimmingCharacters(in: .whitespacesAndNewlines)
                if msg.localizedCaseInsensitiveContains("engine state lock stalled") {
                    return .stalled(msg)
                }
            }
            return .failed
        } catch {
            return .failed
        }
    }

    /// Docker `_ping` on `socket`. A failure is the expected answer while
    /// the guest boots, so it is a value, not an error.
    public static func ping(_ socket: URL, timeout: Duration = .seconds(2)) async -> Bool {
        await pingOutcome(socket, timeout: timeout) == .ok
    }

    // MARK: Start

    /// Returns once the guest Docker API answers, starting a detached
    /// supervisor first when none is running. Fails at once while
    /// `machine install`, an HVF payload update/maintenance lock, or an active
    /// rig drain is in effect (unless `allowDuringMaintenance` is set by an
    /// update/rollback step), and when the supervisor it started is stopped
    /// (`machine stop`) before the machine became ready.
    public func ensureRunning(timeout: Duration = .seconds(180), allowDuringMaintenance: Bool = false) async throws {
        // A move of the runtime data holds the supervisor lock: without this
        // a request would wait the whole timeout for a supervisor that never
        // comes. Say what is happening instead.
        try layout.refuseWhileRelocating()
        if let problem = Self.unavailableData(layout.root) { throw MicropodError.message("unavailable: \(problem)") }
        if layout.installInProgress { throw layout.installInProgressError() }
        let missing = layout.missingAssets()
        guard missing.isEmpty else {
            throw MicropodError.message(
                "failedPrecondition: hvf machine not installed under \(layout.root.path): missing "
                    + "\(missing.joined(separator: ", ")); run `micropod setup` (or `micropod machine install`)")
        }
        if let problem = layout.configurationProblem() { throw MicropodError.message("failedPrecondition: \(problem)") }
        if isServing, await Self.ping(layout.dockerSocket) { return }
        if !allowDuringMaintenance {
            if HVFFileLock.isHeld(layout.updateLock) {
                throw MicropodError.message(
                    "failedPrecondition: an HVF payload update or maintenance operation is running on "
                        + "\(layout.root.path); retry when it finishes")
            }
            if let drain = try? HVFMachineDrainState.load(from: layout.drainState),
                drain.draining, !drain.isExpired(at: Date())
            {
                throw MicropodError.message(
                    "failedPrecondition: the hvf machine under \(layout.root.path) is draining (\(drain.reason)); "
                        + "release the drain (`micropod machine drain release`) before starting new workloads")
            }
        }
        // A larger disk `machine resize` recorded is grown offline before the
        // boot, while no supervisor runs (the grow checks again under the
        // install lock). One look at resources.json when nothing waits.
        if !HVFFileLock.isHeld(layout.supervisorLock) {
            let log = layout.supervisorLog
            await HVFMachineResources.growPendingDisks(layout: layout) { line in
                Self.appendLog("resources: \(line)", to: log)
            }
        }

        let deadline = ContinuousClock.now + timeout
        var launched: Set<Int32> = []
        var launches = 0
        while true {
            if HVFFileLock.isHeld(layout.supervisorLock) {
                if (try? HVFMachineState.load(from: layout.state))?.phase == .running,
                    await Self.ping(layout.dockerSocket)
                {
                    return
                }
            } else {
                // No supervisor. Either none was running, or the one this
                // call waited on has finished — report how, or start one.
                let state = try? HVFMachineState.load(from: layout.state)
                switch Self.stepWithoutSupervisor(state: state, launched: launched, launches: launches) {
                case .launch:
                    // Before the first supervisor resolves its payload: a store
                    // the earlier updater left pending boots only once probed.
                    if launches == 0 {
                        HVFPayloadStore.migrateLegacyStoreBeforeBoot(layout: layout)
                    }
                    launches += 1
                    if let pid = try await launchSupervisor(until: deadline) { launched.insert(pid) }
                    continue
                case .failedToStart(let reason):
                    throw MicropodError.message(
                        "unavailable: hvf machine failed to start: \(reason) (see \(layout.consoleLog.path))")
                case .stoppedWhileStarting:
                    throw MicropodError.message(
                        "unavailable: the hvf machine was stopped (`micropod machine stop`) before it became ready")
                case .gaveUp:
                    throw MicropodError.message(
                        "unavailable: hvf machine supervisor exited before the machine became ready"
                            + (state.map { " (phase \($0.phase.rawValue): \($0.lastExitReason ?? "no reason"))" } ?? "")
                            + supervisorLogTail())
                }
            }
            guard ContinuousClock.now < deadline else {
                let status = status()
                throw MicropodError.message(
                    "deadlineExceeded: hvf machine not ready after \(timeout) (\(status.summary)); "
                        + "see \(layout.consoleLog.path)")
            }
            try await Task.sleep(for: .milliseconds(100))
        }
    }

    enum StepWithoutSupervisor: Equatable {
        case launch
        /// A supervisor this call launched gave up (`failed`).
        case failedToStart(String)
        /// A supervisor this call launched was asked to stop: an explicit
        /// stop wins over the start that was waiting for it.
        case stoppedWhileStarting
        /// Launched twice and still nothing holds the lock.
        case gaveUp
    }

    /// What `ensureRunning` does when no supervisor holds the lock, from
    /// the last published state and the supervisors this call launched.
    static func stepWithoutSupervisor(state: HVFMachineState?, launched: Set<Int32>, launches: Int)
        -> StepWithoutSupervisor
    {
        if let state, launched.contains(state.supervisorPID) {
            switch state.phase {
            case .failed: return .failedToStart(state.lastExitReason ?? "unknown reason")
            case .stopped: return .stoppedWhileStarting
            default: break
            }
        }
        return launches < 2 ? .launch : .gaveUp
    }

    /// Launches `micropod machine serve` in its own session (so it outlives
    /// this process and its terminal) and waits for it to take the
    /// supervisor lock. nil when another starter's supervisor got there
    /// first.
    private func launchSupervisor(until deadline: ContinuousClock.Instant) async throws -> Int32? {
        // `machine install` holds install.lock (and start.lock) for its whole
        // run: refuse at once rather than queue behind minutes of unpacking.
        var acquired: HVFFileLock?
        while acquired == nil {
            if layout.installInProgress { throw layout.installInProgressError() }
            acquired = try HVFFileLock.acquire(layout.startLock, wait: .zero)
            guard acquired == nil else { break }
            guard ContinuousClock.now < deadline else {
                throw MicropodError.message("deadlineExceeded: timed out waiting for \(layout.startLock.path)")
            }
            try await Task.sleep(for: .milliseconds(25))
        }
        guard let start = acquired else { return nil }
        defer { start.release() }
        if HVFFileLock.isHeld(layout.supervisorLock) { return nil }
        if layout.installInProgress { throw layout.installInProgressError() }
        if let pid = await kickstartAutostartJob(until: deadline) { return pid }
        guard let executable = Self.supervisorExecutable(environment: environment) else {
            throw MicropodError.message(
                "failedPrecondition: cannot find the micropod CLI that runs the hvf machine supervisor "
                    + "(set MICROPOD_CLI to its path)")
        }
        try FileManager.default.createDirectory(at: layout.logsDirectory, withIntermediateDirectories: true)
        try HVFRotatingLog.rotateIfLarger(layout.supervisorLog, than: HVFMachineSupervisor.supervisorLogMaxBytes)
        let output = open(layout.supervisorLog.path, O_WRONLY | O_APPEND | O_CREAT | O_CLOEXEC, 0o644)
        guard output >= 0 else { throw HVFFiles.posixError("open \(layout.supervisorLog.path)") }
        defer { close(output) }
        var childEnvironment = environment
        childEnvironment["MICROPOD_HVF_ROOT"] = layout.root.path
        childEnvironment[ParentDeathWatch.parentPIDEnv] = nil
        let pid = try HVFSpawn.spawn(
            executable: executable.path, arguments: ["machine", "serve"], environment: childEnvironment,
            output: output, newSession: true)
        let child = HVFReapedChild(pid: pid)
        while ContinuousClock.now < deadline {
            if HVFFileLock.isHeld(layout.supervisorLock) { return pid }
            if let outcome = child.outcome {
                if HVFFileLock.isHeld(layout.supervisorLock) { return pid }
                throw MicropodError.message(
                    "unavailable: hvf machine supervisor (\(executable.path) machine serve) \(outcome) "
                        + "before taking \(layout.supervisorLock.path)" + supervisorLogTail())
            }
            try await Task.sleep(for: .milliseconds(20))
        }
        throw MicropodError.message("deadlineExceeded: hvf machine supervisor pid \(pid) never took its lock")
    }

    /// With autostart on (`<root>/autostart.json`) and its job loaded,
    /// launchd starts the supervisor (`launchctl kickstart`), so the machine
    /// it runs is the one launchd stops at logout. The supervisor's pid once
    /// it holds its lock; nil when autostart is off (launchd is not asked),
    /// the job is not loaded, the kickstart fails, or no supervisor appears
    /// within `kickstartHandoverWait`: the caller then launches a detached
    /// one.
    func kickstartAutostartJob(until deadline: ContinuousClock.Instant) async -> Int32? {
        guard let record = HVFMachineAutostartAgent.loadRecord(layout: layout), record.enabled else { return nil }
        let launch = self.launch ?? HVFMachineAutostartAgent.launchControl(environment: environment)
        guard await launch.isLoaded(record.label) else { return nil }
        try? FileManager.default.createDirectory(at: layout.logsDirectory, withIntermediateDirectories: true)
        try? HVFRotatingLog.rotateIfLarger(layout.supervisorLog, than: HVFMachineSupervisor.supervisorLogMaxBytes)
        do {
            try await launch.kickstart(record.label)
        } catch {
            return nil
        }
        let wait = min(deadline, ContinuousClock.now + kickstartHandoverWait)
        while ContinuousClock.now < wait {
            if HVFFileLock.isHeld(layout.supervisorLock) {
                // The pid lands in the lock file just after the lock is taken.
                let recorded = ContinuousClock.now + .seconds(1)
                while ContinuousClock.now < recorded {
                    if let pid = HVFFileLock.recordedPID(layout.supervisorLock), pid > 1 { return pid }
                    try? await Task.sleep(for: .milliseconds(10))
                }
                return nil
            }
            try? await Task.sleep(for: .milliseconds(20))
        }
        return nil
    }

    static func lock(_ url: URL, until deadline: ContinuousClock.Instant) async throws -> HVFFileLock? {
        while true {
            if let lock = try HVFFileLock.acquire(url, wait: .zero) { return lock }
            guard ContinuousClock.now < deadline else { return nil }
            try await Task.sleep(for: .milliseconds(25))
        }
    }

    /// The executable with the `machine serve` entry point, found the way
    /// the MCP server finds the CLI: `MICROPOD_CLI`, then this executable
    /// or its siblings (`micropod-cli` in the app bundle, `micropod` in a
    /// SwiftPM build directory), then the installed links.
    public static func supervisorExecutable(environment: [String: String]) -> URL? {
        var candidates: [URL] = []
        if let configured = environment["MICROPOD_CLI"], !configured.isEmpty {
            candidates.append(URL(fileURLWithPath: configured))
        }
        let current = CLIInstall.currentExecutable()
        if ["micropod", "micropod-cli"].contains(current.lastPathComponent) { candidates.append(current) }
        let directory = current.deletingLastPathComponent()
        candidates += [directory.appendingPathComponent("micropod-cli"), directory.appendingPathComponent("micropod")]
        candidates += [
            URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent(".local/bin/micropod"),
            URL(fileURLWithPath: "/usr/local/bin/micropod"),
        ]
        return candidates.first { FileManager.default.isExecutableFile(atPath: $0.path) }
    }

    // MARK: Stop

    /// How long `stop` waits for an in-flight start to hand over to its
    /// supervisor (spawn + lock, normally well under a second).
    static let startHandoverWait: Duration = .seconds(10)

    /// Asks the supervisor to power the guest off and waits for it to exit.
    /// False when no supervisor was running. A machine another process is
    /// starting right now is waited for and stopped, not reported as not
    /// running. The default `timeout` outlasts the configured guest
    /// poweroff budget plus the supervisor's SIGKILL escalation, and does
    /// not depend on machine.json still being valid: the running
    /// supervisor loaded its configuration when it started.
    ///
    /// With no supervisor, a machine whose last one gave up (`failed`) or
    /// died without stopping it is recorded as stopped on request, so a
    /// status read does not start it again (`stoppedOnRequest`); only
    /// `machine start` or a container call boots it.
    @discardableResult
    public func stop(timeout: Duration? = nil) async throws -> Bool {
        // Nothing under this root has ever started (and nothing is created).
        guard FileManager.default.fileExists(atPath: layout.runDirectory.path) else { return false }
        // A starter holds start.lock until its supervisor holds the
        // supervisor lock, so once start.lock is ours that supervisor is
        // visible. Proceed regardless if a starter is wedged.
        var start = try await Self.lock(layout.startLock, until: ContinuousClock.now + Self.startHandoverWait)
        defer { start?.release() }
        guard HVFFileLock.isHeld(layout.supervisorLock) else {
            // start.lock held: no starter can publish a state meanwhile.
            if start != nil { try recordStopWithoutSupervisor() }
            return false
        }
        let grace =
            (try? HVFMachineConfig.load(from: layout.config))?.stopGrace
            ?? HVFMachineConfig(shutdownTimeoutSeconds: 600).stopGrace
        let timeout = timeout ?? grace + .seconds(30)
        let pid = try await supervisorPID()
        if let failure = inspector.signal(pid, SIGTERM), inspector.isAlive(pid) {
            throw MicropodError.message("internal: hvf: cannot signal supervisor pid \(pid): \(failure)")
        }
        // Signalled: other starters may queue behind the stop now.
        start?.release()
        start = nil
        let deadline = ContinuousClock.now + timeout
        while HVFFileLock.isHeld(layout.supervisorLock) {
            guard ContinuousClock.now < deadline else {
                throw MicropodError.message(
                    "deadlineExceeded: hvf supervisor pid \(pid) still running \(timeout) after SIGTERM")
            }
            try await stopPollSleep(Self.stopPollInterval)
        }
        return true
    }

    /// The stop asked for while no supervisor runs: the state the last
    /// supervisor left (`failed`, or a phase it died in) becomes `stopped`,
    /// keeping why it was down. A state that already says stopped, or none,
    /// is left alone.
    private func recordStopWithoutSupervisor() throws {
        guard var state = try? HVFMachineState.load(from: layout.state), state.phase != .stopped else { return }
        let before =
            state.phase == .failed
            ? "failed: \(state.lastExitReason ?? "unknown reason")"
            : "\(state.phase.rawValue) (supervisor pid \(state.supervisorPID) exited without stopping the machine)"
        state.phase = .stopped
        state.lastExitReason = "stopped on request after: \(before)"
        state.updatedAt = Date()
        try state.save(to: layout.state)
    }

    /// How often `stop` looks for the supervisor's lock to be released. A
    /// restart (and an update's switchover) waits on it; a probe is one
    /// open and flock.
    static let stopPollInterval: Duration = .milliseconds(5)

    public func restart(timeout: Duration = .seconds(180)) async throws {
        try await stop()
        try await ensureRunning(timeout: timeout)
    }

    /// The live supervisor's pid, proven by its lock record and, when the
    /// state file names the same pid, its recorded start time.
    private func supervisorPID() async throws -> Int32 {
        let deadline = ContinuousClock.now + .seconds(2)
        while true {
            if let pid = HVFFileLock.recordedPID(layout.supervisorLock), pid > 1 {
                // An unreadable state file only skips the recycled-pid check.
                let state = try? HVFMachineState.load(from: layout.state)
                if let state, state.supervisorPID == pid, let recorded = state.supervisorStartSeconds,
                    let actual = inspector.facts(pid)?.startSeconds, recorded != actual
                {
                    throw MicropodError.message(
                        "internal: hvf: supervisor pid \(pid) was recycled by another process; refusing to signal it")
                }
                return pid
            }
            guard ContinuousClock.now < deadline else {
                throw MicropodError.message(
                    "internal: hvf: the supervisor holds \(layout.supervisorLock.path) but recorded no pid")
            }
            try await Task.sleep(for: .milliseconds(20))
        }
    }

    /// What a stop or restart would interrupt, as the payload activation's
    /// drain check sees it: running containers or live reaper sessions, or a
    /// serving guest that cannot say. nil for a machine that is not serving
    /// (stopped, failed, booting): nothing runs on it.
    public func activeWorkloadSummary(drain: (any HVFDrainCoordinating)? = nil) async -> String? {
        guard isServing else { return nil }
        do {
            let workloads = try await (drain ?? HVFGuestWorkloadDrain(client: self)).activeWorkloads()
            return workloads.total > 0 ? "\(workloads.summary) on the machine" : nil
        } catch {
            return "could not confirm the machine is idle (\(error.localizedDescription))"
        }
    }

    // MARK: Logs

    /// One timestamped line appended to `url` (the supervisor log), best
    /// effort: a start never fails for its log.
    static func appendLog(_ line: String, to url: URL) {
        try? FileManager.default.createDirectory(
            at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let fd = open(url.path, O_WRONLY | O_APPEND | O_CREAT | O_CLOEXEC, 0o644)
        guard fd >= 0 else { return }
        defer { close(fd) }
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        HVFFiles.writeBestEffort(Data("\(formatter.string(from: Date())) machine-start: \(line)\n".utf8), to: fd)
    }

    /// The last lines of `logs/supervisor.log`, for error messages.
    func supervisorLogTail(lines: Int = 6) -> String {
        guard let data = try? Data(contentsOf: layout.supervisorLog), !data.isEmpty else { return "" }
        let text = String(decoding: data.suffix(4096), as: UTF8.self)
        let tail = text.split(separator: "\n").suffix(lines).joined(separator: "\n")
        return tail.isEmpty ? "" : "\n\(layout.supervisorLog.path):\n\(tail)"
    }
}

/// A spawned child reaped on a parked thread, so a long-lived caller (the
/// API server) never accumulates zombie supervisors.
final class HVFReapedChild: @unchecked Sendable {
    let pid: pid_t
    private let lock = NSLock()
    private var ended: String?

    init(pid: pid_t) {
        self.pid = pid
        Thread.detachNewThread { [self] in
            var status: Int32 = 0
            var reaped: pid_t
            repeat { reaped = waitpid(pid, &status, 0) } while reaped < 0 && errno == EINTR
            let outcome: String
            if reaped == pid {
                let (code, signal) = HVFSpawn.describe(status: status)
                outcome = code.map { "exited with status \($0)" } ?? "was killed by signal \(signal ?? 0)"
            } else {
                outcome = "could not be waited for: \(String(cString: strerror(errno)))"
            }
            lock.withLock { ended = outcome }
        }
    }

    /// How the child ended; nil while it runs.
    var outcome: String? { lock.withLock { ended } }
}
