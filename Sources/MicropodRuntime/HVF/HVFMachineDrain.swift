import Foundation
import MicropodCore

/// Persistent state stored at `<hvf-root>/drain.json` while a rig is draining.
///
/// Draining is exposed as a standalone, opt-in API (`GetRigDrain`, `DrainRig`,
/// `ReleaseRigDrain` / `/v1/rig/drain` / `micropod machine drain`) so callers
/// and orchestrators (such as Cuttlefish) can gracefully drain workloads before
/// maintenance, without making draining a mandatory blocker for upgrades or
/// hard replacements.
public struct HVFMachineDrainState: Codable, Sendable, Equatable {
    public var draining: Bool
    public var reason: String?
    public var operationID: String?
    public var startedAt: Date
    public var expiresAt: Date?

    public init(
        draining: Bool = true, reason: String? = nil, operationID: String? = nil, startedAt: Date = Date(),
        expiresAt: Date? = nil
    ) {
        self.draining = draining
        self.reason = reason
        self.operationID = operationID
        self.startedAt = startedAt
        self.expiresAt = expiresAt
    }

    public func isExpired(at now: Date) -> Bool {
        guard let expiresAt else { return false }
        return now >= expiresAt
    }

    static let encoder: JSONEncoder = {
        let enc = JSONEncoder()
        enc.outputFormatting = [.prettyPrinted, .sortedKeys]
        enc.dateEncodingStrategy = .iso8601
        return enc
    }()

    static let decoder: JSONDecoder = {
        let dec = JSONDecoder()
        dec.dateDecodingStrategy = .iso8601
        return dec
    }()

    public static func load(from url: URL) -> HVFMachineDrainState? {
        guard let data = try? Data(contentsOf: url) else { return nil }
        return try? decoder.decode(HVFMachineDrainState.self, from: data)
    }

    public func save(to url: URL) throws {
        try FileManager.default.createDirectory(
            at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        try HVFFiles.writeAtomically(try Self.encoder.encode(self), to: url, mode: 0o600)
    }
}

/// Live snapshot returned by the standalone Rig Drain API.
public struct HVFMachineDrainStatus: Codable, Sendable, Equatable {
    public var draining: Bool
    public var drained: Bool
    public var reason: String?
    public var operationID: String?
    public var startedAt: Date?
    public var expiresAt: Date?
    public var activeContainers: Int
    public var activeSessions: Int
    public var machineRunning: Bool
    public var summary: String
    /// Why the engine could not say what runs; never `drained` then.
    public var probeError: String?
    /// Image pulls, loads and creates in flight or waiting, and builds
    /// running: work with no container to show for it.
    public var activeImageOperations: Int
    public var activeBuilds: Int

    public init(
        draining: Bool, drained: Bool, reason: String? = nil, operationID: String? = nil,
        startedAt: Date? = nil, expiresAt: Date? = nil, activeContainers: Int = 0, activeSessions: Int = 0,
        machineRunning: Bool = false, summary: String = "", probeError: String? = nil,
        activeImageOperations: Int = 0, activeBuilds: Int = 0
    ) {
        self.probeError = probeError
        self.activeImageOperations = activeImageOperations
        self.activeBuilds = activeBuilds
        self.draining = draining
        self.drained = drained
        self.reason = reason
        self.operationID = operationID
        self.startedAt = startedAt
        self.expiresAt = expiresAt
        self.activeContainers = activeContainers
        self.activeSessions = activeSessions
        self.machineRunning = machineRunning
        self.summary = summary
    }
}

/// Manages `<hvf-root>/drain.json` and live workload inspection for the
/// standalone Rig Drain API.
public enum HVFMachineDrain {
    /// Seam for inspecting and optionally stopping active workloads (replaced in unit tests).
    public struct WorkloadsHook: Sendable {
        public var isRunning: @Sendable () -> Bool
        /// What runs; throws when the engine cannot say (it did not answer
        /// in time, it answered an error). A drain never reads that as idle.
        public var activeWorkloads: @Sendable () async throws -> HVFWorkloads
        public var stopAllContainers: @Sendable () async -> Void
        public var now: @Sendable () -> Date
        public var sleep: @Sendable (Duration) async throws -> Void

        public init(
            isRunning: @escaping @Sendable () -> Bool,
            activeWorkloads: @escaping @Sendable () async throws -> HVFWorkloads,
            stopAllContainers: @escaping @Sendable () async -> Void = {},
            now: @escaping @Sendable () -> Date = { Date() },
            sleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) }
        ) {
            self.isRunning = isRunning
            self.activeWorkloads = activeWorkloads
            self.stopAllContainers = stopAllContainers
            self.now = now
            self.sleep = sleep
        }

        public static func live(client: HVFMachineClient) -> WorkloadsHook {
            let drainProbe = HVFGuestWorkloadDrain(client: client, timeout: .seconds(2))
            return WorkloadsHook(
                isRunning: { HVFFileLock.isHeld(client.layout.supervisorLock) },
                activeWorkloads: { try await drainProbe.activeWorkloads() },
                stopAllContainers: {
                    guard
                        let listed = try? await client.docker.request("GET", "/containers/json", timeout: .seconds(3)),
                        listed.status == 200,
                        let containers = (try? listed.json()) as? [[String: Any]]
                    else { return }
                    for container in containers {
                        guard let id = container["Id"] as? String, !id.isEmpty else { continue }
                        _ = try? await client.docker.request(
                            "POST", "/containers/\(id)/stop?t=5", timeout: .seconds(10))
                    }
                })
        }
    }

    /// Reads whether a non-expired drain is currently active on `layout`.
    public static func isDraining(layout: HVFMachineLayout, now: Date = Date()) -> Bool {
        guard let state = HVFMachineDrainState.load(from: layout.drainState) else { return false }
        if state.isExpired(at: now) {
            clearIfExpired(layout: layout, now: now)
            return false
        }
        return state.draining
    }

    /// `body`, a read and write of drain.json, under its lock: another
    /// caller's change lands before or after it, never between its read and
    /// its write.
    static func withDrainLock<T>(_ layout: HVFMachineLayout, _ body: () throws -> T) throws -> T {
        try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
        guard let lock = try HVFFileLock.acquire(layout.drainLock, wait: .seconds(5)) else {
            throw MicropodError.message("unavailable: another change of the rig's drain is being saved; retry")
        }
        defer { lock.release() }
        return try body()
    }

    /// Removes drain.json when it is still the expired drain it was.
    static func clearIfExpired(layout: HVFMachineLayout, now: Date) {
        try? withDrainLock(layout) {
            guard let state = HVFMachineDrainState.load(from: layout.drainState), state.isExpired(at: now) else {
                return
            }
            try? FileManager.default.removeItem(at: layout.drainState)
        }
    }

    /// Sets a drain as `operationID`, only when none is in place (an expired
    /// one does not count), atomically under the drain lock: a drain another
    /// caller sets is never replaced. Returns whether it set it. `checked`
    /// runs between the check and the write (a test's seam).
    public static func setIfAbsent(
        layout: HVFMachineLayout, reason: String, operationID: String, ttl: Duration, now: Date = Date(),
        checked: () -> Void = {}
    ) throws -> Bool {
        try withDrainLock(layout) {
            if let current = HVFMachineDrainState.load(from: layout.drainState), current.draining,
                !current.isExpired(at: now)
            {
                return false
            }
            checked()
            try HVFMachineDrainState(
                draining: true, reason: reason, operationID: operationID, startedAt: now,
                expiresAt: ttl > .zero ? now.addingTimeInterval(seconds(of: ttl)) : nil
            ).save(to: layout.drainState)
            return true
        }
    }

    /// Returns the live drain status without changing anything (auto-clears an expired drain).
    public static func status(
        layout: HVFMachineLayout, client: HVFMachineClient? = nil, hook: WorkloadsHook? = nil
    ) async -> HVFMachineDrainStatus {
        let resolvedHook = hook ?? .live(client: client ?? HVFMachineClient(layout: layout))
        let now = resolvedHook.now()
        var state = HVFMachineDrainState.load(from: layout.drainState)
        if let current = state, current.isExpired(at: now) {
            clearIfExpired(layout: layout, now: now)
            state = nil
        }
        let running = resolvedHook.isRunning()
        let observed = await observe(resolvedHook, running: running)
        return buildStatus(state: state, running: running, observed: observed)
    }

    /// Marks the rig as draining, optionally waits up to `timeout` for active workloads
    /// to finish, and optionally stops any remaining running containers once the timeout elapses.
    public static func drain(
        layout: HVFMachineLayout,
        reason: String? = nil,
        operationID: String? = nil,
        timeout: Duration = .zero,
        stopContainers: Bool = false,
        ttl: Duration = .zero,
        client: HVFMachineClient? = nil,
        hook: WorkloadsHook? = nil
    ) async throws -> HVFMachineDrainStatus {
        let resolvedHook = hook ?? .live(client: client ?? HVFMachineClient(layout: layout))
        let now = resolvedHook.now()
        let trimmedReason = reason?.trimmingCharacters(in: .whitespacesAndNewlines)
        let trimmedOp = operationID?.trimmingCharacters(in: .whitespacesAndNewlines)
        let expiresAt: Date? = ttl > .zero ? now.addingTimeInterval(seconds(of: ttl)) : nil
        let state = HVFMachineDrainState(
            draining: true,
            reason: (trimmedReason?.isEmpty == false) ? trimmedReason : nil,
            operationID: (trimmedOp?.isEmpty == false) ? trimmedOp : nil,
            startedAt: now,
            expiresAt: expiresAt)
        try withDrainLock(layout) { try state.save(to: layout.drainState) }

        var running = resolvedHook.isRunning()
        var observed = await observe(resolvedHook, running: running)
        // Work that may still run: counted, or not countable (the engine did
        // not answer), which is never idle.
        func busy(_ observed: Observed) -> Bool {
            switch observed {
            case .counted(let workloads): workloads.total > 0
            case .unknown: true
            }
        }
        if running, busy(observed), timeout > .zero {
            let deadline = now.addingTimeInterval(seconds(of: timeout))
            while running, busy(observed), resolvedHook.now() < deadline {
                try? await resolvedHook.sleep(.milliseconds(500))
                running = resolvedHook.isRunning()
                observed = await observe(resolvedHook, running: running)
            }
        }
        if running, stopContainers {
            let containers: Bool
            switch observed {
            case .counted(let workloads): containers = workloads.containers > 0
            case .unknown: containers = true
            }
            if containers {
                await resolvedHook.stopAllContainers()
                running = resolvedHook.isRunning()
                observed = await observe(resolvedHook, running: running)
            }
        }
        return buildStatus(state: state, running: running, observed: observed)
    }

    /// Releases the drain `operationID` set, and only it: a drain another
    /// caller set since (or before) stays.
    /// Compare-and-delete under the drain lock. `checked` runs between the
    /// compare and the delete (a test's seam).
    public static func releaseIfOwned(layout: HVFMachineLayout, operationID: String, checked: () -> Void = {}) {
        try? withDrainLock(layout) {
            guard let state = HVFMachineDrainState.load(from: layout.drainState), state.operationID == operationID
            else {
                return
            }
            checked()
            try? FileManager.default.removeItem(at: layout.drainState)
        }
    }

    /// Releases the drain flag so schedulers may resume admitting work.
    public static func release(
        layout: HVFMachineLayout, client: HVFMachineClient? = nil, hook: WorkloadsHook? = nil
    ) async throws -> HVFMachineDrainStatus {
        try withDrainLock(layout) {
            let fm = FileManager.default
            if fm.fileExists(atPath: layout.drainState.path) {
                try fm.removeItem(at: layout.drainState)
            }
        }
        return await status(layout: layout, client: client, hook: hook)
    }

    private static func seconds(of duration: Duration) -> TimeInterval {
        let (sec, atto) = duration.components
        return TimeInterval(sec) + TimeInterval(atto) / 1e18
    }

    /// What a probe of the running machine found: counted workloads, or
    /// that the engine could not say what runs.
    enum Observed {
        case counted(HVFWorkloads)
        case unknown(String)
    }

    static func observe(_ hook: WorkloadsHook, running: Bool) async -> Observed {
        guard running else { return .counted(HVFWorkloads(containers: 0, sessions: 0)) }
        do {
            return .counted(try await hook.activeWorkloads())
        } catch {
            return .unknown(error.localizedDescription)
        }
    }

    private static func buildStatus(
        state: HVFMachineDrainState?, running: Bool, observed: Observed
    ) -> HVFMachineDrainStatus {
        let draining = state?.draining ?? false
        let workloads: HVFWorkloads
        let what: String
        let probeError: String?
        switch observed {
        case .counted(let counted):
            workloads = counted
            what = counted.summary
            probeError = nil
        case .unknown(let error):
            // Not drained: a machine whose engine does not answer in time is
            // as likely busy (a lock-stalled engine) as idle.
            workloads = HVFWorkloads(containers: 0, sessions: 0)
            what = "could not tell what runs: \(error)"
            probeError = error
        }
        let drained = !running || (probeError == nil && workloads.total == 0)
        let summary: String
        if !draining {
            summary = running ? "active (\(what))" : "active (machine stopped)"
        } else if drained {
            summary = "drained (0 active workloads)" + (state?.reason.map { " — \($0)" } ?? "")
        } else {
            summary = "draining (\(what))" + (state?.reason.map { " — \($0)" } ?? "")
        }
        return HVFMachineDrainStatus(
            draining: draining,
            drained: drained,
            reason: state?.reason,
            operationID: state?.operationID,
            startedAt: state?.startedAt,
            expiresAt: state?.expiresAt,
            activeContainers: workloads.containers,
            activeSessions: workloads.sessions,
            machineRunning: running,
            summary: summary,
            probeError: probeError,
            activeImageOperations: workloads.imageOperations,
            activeBuilds: workloads.builds)
    }
}
