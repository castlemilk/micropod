import Darwin
import Foundation
import MicropodCore

/// A rig's profile: the machine settings a CI coordinator keeps on a rig,
/// read and applied in one call (`micropod machine profile`, RigService
/// `GetMachineProfile` and `ApplyMachineProfile`), in place of three commands
/// whose text it parsed.
///
/// - `imageNames` (`shared` | `family`): the cache policy's image names
///   (`micropod machine cache policy --image-names`). Applied at once.
/// - `requiredHostPorts`: host ports the rig's jobs need, added to
///   machine.json `allowHostPorts` (`micropod machine host-ports allow`).
///   Add-only: a port the profile does not name is never removed. Applies at
///   the next start.
/// - `hostReach` (`refuse` | `allow`): `micropod machine host-reach`. Applies
///   at the next start.
/// - `dockerSocket` (`trusted` | `any`): the cache policy's Docker socket
///   policy (`--docker-socket`). Applied at once.
///
/// Each setting is set as its own command sets it, all in one machine.json
/// write, and only when it differs: applying a profile again changes nothing.
/// A change that loosens what containers reach (a new host port, host reach
/// `allow`, Docker socket `any`) is made only when the profile names that
/// setting in `allowLoosen`, and is logged. The report says, per setting,
/// what the profile asked (`desired`), what machine.json holds
/// (`configured`), what the running machine does (`applied`, from the
/// engine, or unknown), whether this call wrote it (`changed`), and whether
/// the running machine waits for a restart to do it (`restartNeeded`). With
/// `restartIfNeeded` the machine restarts when one is needed, and with
/// `ifIdle` only while nothing runs: a drain closes admission, the engine is
/// asked what runs (no answer counts as busy), then it restarts and the drain
/// is released.
public enum HVFMachineProfile {
    /// The schema of the report and of a profile document.
    public static let schemaVersion = 1
    /// The settings a profile can loosen, which it must name in `allowLoosen`
    /// to do so.
    public static let loosenable = ["requiredHostPorts", "hostReach", "dockerSocket"]

    /// A profile: what each setting should be; nil leaves it as it is.
    public struct Spec: Codable, Sendable, Equatable {
        public var imageNames: String?
        public var requiredHostPorts: [UInt16]?
        public var hostReach: String?
        public var dockerSocket: String?
        /// The settings this profile may loosen (`loosenable`).
        public var allowLoosen: [String]?

        public init(
            imageNames: String? = nil, requiredHostPorts: [UInt16]? = nil, hostReach: String? = nil,
            dockerSocket: String? = nil, allowLoosen: [String]? = nil
        ) {
            self.imageNames = imageNames
            self.requiredHostPorts = requiredHostPorts
            self.hostReach = hostReach
            self.dockerSocket = dockerSocket
            self.allowLoosen = allowLoosen
        }

        /// It names no setting (`allowLoosen` alone sets nothing).
        public var isEmpty: Bool {
            imageNames == nil && requiredHostPorts == nil && hostReach == nil && dockerSocket == nil
        }

        static let keys: Set<String> = [
            "schemaVersion", "imageNames", "requiredHostPorts", "hostReach", "dockerSocket", "allowLoosen",
        ]

        /// A profile document: a JSON object with these keys and no others,
        /// `schemaVersion` 1 when present, every port in 1…65535.
        public static func decode(_ data: Data) throws -> Spec {
            guard let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
                throw MicropodError.message("invalidArgument: a machine profile is a JSON object")
            }
            let unknown = Set(object.keys).subtracting(keys).sorted()
            guard unknown.isEmpty else {
                throw MicropodError.message(
                    "invalidArgument: a machine profile has no \(unknown.joined(separator: ", ")) (it takes "
                        + "\(keys.subtracting(["schemaVersion"]).sorted().joined(separator: ", ")))")
            }
            if let version = object["schemaVersion"], (version as? Int) != schemaVersion {
                throw MicropodError.message(
                    "invalidArgument: this Micropod reads machine profile schemaVersion \(schemaVersion), not \(version)"
                )
            }
            if let ports = object["requiredHostPorts"] as? [Any] {
                _ = try HVFMachineProfile.ports(ports.map { ($0 as? NSNumber)?.int64Value ?? -1 })
            }
            do {
                return try JSONDecoder().decode(Spec.self, from: data)
            } catch {
                throw MicropodError.message("invalidArgument: the machine profile does not read: \(error)")
            }
        }

        /// Refuses a value no setting takes, before anything is written.
        public func validate() throws {
            func check(_ value: String?, _ name: String, _ allowed: [String]) throws {
                guard let value, !allowed.contains(value) else { return }
                throw MicropodError.message(
                    "invalidArgument: \(name) is \(allowed.joined(separator: " or ")), not '\(value)'; nothing was written"
                )
            }
            try check(imageNames, "imageNames", HVFMachineCachePolicy.ImageNames.allCases.map(\.rawValue))
            try check(hostReach, "hostReach", HVFHostReachPlan.settings)
            try check(dockerSocket, "dockerSocket", HVFMachineCachePolicy.DockerSocket.allCases.map(\.rawValue))
            for name in allowLoosen ?? [] where !loosenable.contains(name) {
                throw MicropodError.message(
                    "invalidArgument: allowLoosen names \(loosenable.joined(separator: ", ")), not '\(name)'; "
                        + "nothing was written")
            }
            if let ports = requiredHostPorts, ports.contains(0) {
                throw MicropodError.message(
                    "invalidArgument: requiredHostPorts: 0 is not a TCP port; nothing was written")
            }
        }
    }

    /// Ports as TCP ports: each in 1…65535, refused otherwise (never clamped:
    /// 70000 is not 65535).
    public static func ports(_ values: [Int64]) throws -> [UInt16] {
        try values.map { value in
            guard value >= 1, value <= 65535 else {
                throw MicropodError.message(
                    "invalidArgument: requiredHostPorts: \(value) is not a TCP port (1-65535); nothing was written")
            }
            return UInt16(value)
        }
    }

    /// One setting with a word for a value.
    public struct Setting: Codable, Sendable, Equatable {
        /// What the profile asked; nil when it did not name the setting.
        public var desired: String?
        /// What machine.json holds (its default when absent).
        public var configured: String
        /// What the running machine does, as the engine (or the VMM's
        /// supervisor) reports it; nil while it is not running or when it
        /// did not say.
        public var applied: String?
        /// The running machine reported `applied`.
        public var appliedKnown: Bool
        /// This call wrote it.
        public var changed: Bool
        /// The running machine does otherwise until it restarts.
        public var restartNeeded: Bool
        /// When and how it applies, in one line.
        public var applies: String
        /// Why the change the profile asked was not made now; nothing was
        /// written for it.
        public var deferred: String? = nil
    }

    /// The host ports: machine.json `allowHostPorts` and what the VMM opened.
    public struct Ports: Codable, Sendable, Equatable {
        /// The ports the profile requires; nil when it named none.
        public var desired: [UInt16]?
        /// machine.json `allowHostPorts`.
        public var configured: [UInt16]
        /// The ports the running VMM opened (the cache policy's proxy ports
        /// among them); nil while it is not running, or when its supervisor
        /// did not record them.
        public var applied: [UInt16]?
        /// The ports this call added.
        public var added: [UInt16]
        public var changed: Bool
        public var restartNeeded: Bool
        public var applies: String
    }

    /// What a requested restart came to.
    public struct Restart: Codable, Sendable, Equatable {
        /// `restartIfNeeded` was asked, and with it `ifIdle`.
        public var requested: Bool
        public var ifIdle: Bool
        /// The machine was restarted.
        public var performed: Bool
        /// Why it was not, though one was needed (the machine runs work, or
        /// the engine could not say what runs).
        public var deferred: String?
    }

    public struct Report: Codable, Sendable, Equatable {
        public var schemaVersion: Int
        /// A VMM runs.
        public var running: Bool
        public var imageNames: Setting
        public var requiredHostPorts: Ports
        public var hostReach: Setting
        public var dockerSocket: Setting
        /// This call wrote machine.json.
        public var changed: Bool
        /// The running machine waits for a restart to do what machine.json says.
        public var restartNeeded: Bool
        public var restart: Restart?
        /// What this call loosened (each named in `allowLoosen`).
        public var loosened: [String]
        /// What this call tightened (`dockerSocket` to trusted, `hostReach`
        /// to refuse).
        public var tightened: [String] = []
        /// What the change opened, in plain words.
        public var warnings: [String]
    }

    // MARK: Read

    /// The profile as machine.json and the running machine hold it, `spec`
    /// as desired. `enginePolicy`: the cache policy the running engine
    /// reports it applies (`enginePolicy(client:)`); without it the image
    /// names and Docker socket the machine applies are unknown.
    public static func report(
        layout: HVFMachineLayout, config: HVFMachineConfig, status: HVFMachineStatus, spec: Spec = Spec(),
        changed: Set<String> = [], added: [UInt16] = [], loosened: [String] = [], tightened: [String] = [],
        warnings: [String] = [], enginePolicy: HVFMachineCachePolicy? = nil,
        hostReachSupport: (URL) -> HVFVMMFlagSupport = { HVFVMMFeatures.hostReach(vmm: $0) }
    ) -> Report {
        let alive = status.supervisorAlive
        let running = alive && status.state?.vmmPID != nil
        let policy = config.effectiveCachePolicy
        let atOnce =
            running
            ? "applied at once: the running engine reads the policy as it changes"
            : "the machine is not running: its next start applies it"
        let engine = running ? enginePolicy : nil

        let images = Setting(
            desired: spec.imageNames, configured: policy.effectiveImageNames.rawValue,
            applied: engine?.effectiveImageNames.rawValue, appliedKnown: engine != nil,
            changed: changed.contains("imageNames"), restartNeeded: false, applies: atOnce)

        let socket = Setting(
            desired: spec.dockerSocket, configured: policy.effectiveDockerSocket.rawValue,
            applied: engine?.effectiveDockerSocket.rawValue, appliedKnown: engine != nil,
            changed: changed.contains("dockerSocket"), restartNeeded: false, applies: atOnce)

        let portsReport = HVFHostPortsReport(
            config: config, state: status.state, supervisorAlive: alive, file: layout.config, added: added,
            changed: changed.contains("requiredHostPorts"))
        let ports = Ports(
            desired: spec.requiredHostPorts.map { Array(Set($0)).sorted() }, configured: portsReport.allowHostPorts,
            applied: portsReport.hostPorts.open, added: added, changed: changed.contains("requiredHostPorts"),
            restartNeeded: portsReport.restartPending, applies: portsReport.applies)

        let reachReport = HVFHostReachReport(
            layout: layout, config: config, state: status.state, supervisorAlive: alive,
            changed: changed.contains("hostReach"), support: hostReachSupport)
        let reachApplied = reachReport.now.map(Self.reachWord)
        let reach = Setting(
            desired: spec.hostReach, configured: reachReport.setting, applied: reachApplied,
            appliedKnown: reachApplied != nil && reachApplied != "unknown", changed: changed.contains("hostReach"),
            restartNeeded: reachReport.restartPending, applies: reachReport.applies)

        return Report(
            schemaVersion: schemaVersion, running: running, imageNames: images, requiredHostPorts: ports,
            hostReach: reach, dockerSocket: socket, changed: !changed.isEmpty,
            restartNeeded: ports.restartNeeded || reach.restartNeeded, restart: nil, loosened: loosened,
            tightened: tightened, warnings: warnings)
    }

    /// `report` with what the running engine says it applies.
    public static func withEngine(_ report: Report, policy: HVFMachineCachePolicy?) -> Report {
        var result = report
        guard report.running, let policy else { return result }
        result.imageNames.applied = policy.effectiveImageNames.rawValue
        result.imageNames.appliedKnown = true
        result.dockerSocket.applied = policy.effectiveDockerSocket.rawValue
        result.dockerSocket.appliedKnown = true
        return result
    }

    /// The cache policy the running engine reports it applies (its
    /// `/micropod/caches`), nil when it does not answer.
    public static func enginePolicy(client: HVFMachineClient) async -> HVFMachineCachePolicy? {
        guard HVFFileLock.isHeld(client.layout.supervisorLock) else { return nil }
        return try? await client.cacheInspection(includeStats: false, timeout: .seconds(3)).policy
    }

    /// `refuse`, `allow` or `unknown`, from the `host reach:` line the
    /// running VMM's supervisor recorded.
    static func reachWord(_ summary: String) -> String {
        if summary.hasPrefix("refused") { return "refuse" }
        if summary.hasPrefix("allowed") { return "allow" }
        return "unknown"
    }

    // MARK: Apply

    /// Writes what `spec` changes, in one machine.json write under its
    /// writer lock, and returns the report. A change that loosens a setting
    /// the profile does not name in `allowLoosen` is refused, naming what
    /// would loosen, and nothing is written; each loosening made is logged
    /// (`<root>/logs/machine-profile.log`, with `origin`). The cache policy's
    /// guest copy is rendered first when a supervisor holds the machine (the
    /// running engine reads it at once), and put back if machine.json cannot
    /// be saved. Nothing is restarted here (`restartIfNeeded`).
    public static func apply(
        _ spec: Spec, layout: HVFMachineLayout, status: @escaping () -> HVFMachineStatus,
        origin: String = "machine profile",
        hostReachSupport: @escaping (URL) -> HVFVMMFlagSupport = { HVFVMMFeatures.hostReach(vmm: $0) }
    ) throws -> Report {
        try spec.validate()
        if layout.installInProgress { throw layout.installInProgressError() }
        let alive = status().supervisorAlive
        let permitted = Set(spec.allowLoosen ?? [])
        var changed: Set<String> = []
        var added: [UInt16] = []
        var loosened: [String] = []
        var tightened: [String] = []
        var warnings: [String] = []
        let config: HVFMachineConfig = try HVFMachineConfig.withConfigLock(layout) {
            let before = try HVFMachineConfig.load(from: layout.config)
            var config = before
            var loosening: [(setting: String, what: String)] = []
            var tightening: [(setting: String, what: String)] = []
            if let ports = spec.requiredHostPorts, !ports.isEmpty {
                (config, added) = try HVFMachineHostAccess.allowing(ports, in: config)
                if !added.isEmpty {
                    changed.insert("requiredHostPorts")
                    warnings += added.map(HVFMachineHostAccess.portExposure)
                    loosening.append(
                        (
                            "requiredHostPorts",
                            "host ports " + added.map(String.init).joined(separator: ", ") + " opened"
                        ))
                }
            }
            if let reach = spec.hostReach, reach != (config.hostReach ?? "refuse") || config.hostReach == nil {
                let loosens = reach == "allow" && config.hostReach != "allow"
                config = try HVFMachineHostAccess.settingHostReach(reach, in: config)
                if config.hostReach != before.hostReach { changed.insert("hostReach") }
                if loosens {
                    warnings.append(HVFMachineHostAccess.hostReachAllowExposure)
                    loosening.append(("hostReach", "host reach \(before.hostReach ?? "refuse") → allow"))
                } else if reach == "refuse", before.hostReach == "allow" {
                    tightening.append(("hostReach", "host reach allow → refuse"))
                }
            }
            let policyBefore = config.effectiveCachePolicy
            var policy = policyBefore
            if let raw = spec.imageNames, let names = HVFMachineCachePolicy.ImageNames(rawValue: raw),
                names != policy.effectiveImageNames
            {
                policy.imageNames = names
                changed.insert("imageNames")
            }
            if let raw = spec.dockerSocket, let socket = HVFMachineCachePolicy.DockerSocket(rawValue: raw),
                socket != policy.effectiveDockerSocket
            {
                policy.dockerSocket = socket
                changed.insert("dockerSocket")
                if socket == .any {
                    loosening.append(
                        ("dockerSocket", "Docker socket \(policyBefore.effectiveDockerSocket.rawValue) → any"))
                } else {
                    let from = policyBefore.effectiveDockerSocket.rawValue
                    tightening.append(("dockerSocket", "Docker socket \(from) → \(socket.rawValue)"))
                }
            }
            let refused = loosening.filter { !permitted.contains($0.setting) }
            guard refused.isEmpty else {
                throw MicropodError.message(
                    "failedPrecondition: the profile would loosen what containers reach ("
                        + refused.map(\.what).joined(separator: ", ") + "): name "
                        + Array(Set(refused.map(\.setting))).sorted().joined(separator: ", ")
                        + " in allowLoosen to allow it; nothing was written")
            }
            let policyChanged = policy != policyBefore
            if policyChanged {
                config.cache = policy
                warnings += HVFMachineCachePolicy.changeNotices(from: policyBefore, to: policy).warnings
            }
            guard config != before else { return before }
            try config.validate()
            try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
            if policyChanged, alive { try HVFMachineCachePolicy.write(policy, layout: layout) }
            do {
                try config.save(to: layout.config)
            } catch {
                if policyChanged, alive { try? HVFMachineCachePolicy.write(policyBefore, layout: layout) }
                throw error
            }
            loosened = loosening.map(\.setting)
            tightened = tightening.map(\.setting)
            for change in loosening { log("\(origin): loosened \(change.what)", layout: layout) }
            for change in tightening { log("\(origin): tightened \(change.what)", layout: layout) }
            return config
        }
        return report(
            layout: layout, config: config, status: status(), spec: spec, changed: changed, added: added,
            loosened: loosened, tightened: tightened, warnings: warnings, hostReachSupport: hostReachSupport)
    }

    /// Whether `spec` takes the Docker socket from `any` to `trusted`: jobs
    /// on the shared engine that use the family-scoped Docker API lose it at
    /// once.
    public static func tightensDockerSocket(_ spec: Spec, layout: HVFMachineLayout) -> Bool {
        guard spec.dockerSocket == HVFMachineCachePolicy.DockerSocket.trusted.rawValue,
            let config = try? HVFMachineConfig.load(from: layout.config)
        else { return false }
        return config.effectiveCachePolicy.effectiveDockerSocket == .any
    }

    /// The whole of `ApplyMachineProfile` and `machine profile apply`:
    ///
    /// - a Docker socket tightening on a running machine is made only while
    ///   nothing runs. With `ifIdle`, admission is closed first (the drain,
    ///   set only when none is in place) and stays closed through the restart;
    ///   without it, the engine is asked what runs and a busy (or silent)
    ///   machine defers it: `dockerSocket.deferred` says why, and nothing is
    ///   written for it;
    /// - the rest is applied (`apply`), and `applied` read back from the
    ///   engine (`enginePolicy`);
    /// - with `restartIfNeeded`, the machine restarts (`restartIfNeeded`).
    public static func apply(
        _ spec: Spec, layout: HVFMachineLayout, status: @escaping () -> HVFMachineStatus, origin: String,
        ifIdle: Bool, restartIfNeeded: Bool, admission: Admission,
        enginePolicy: () async -> HVFMachineCachePolicy?, restart: () async throws -> Void,
        reread: () async -> Report,
        hostReachSupport: @escaping (URL) -> HVFVMMFlagSupport = { HVFVMMFeatures.hostReach(vmm: $0) }
    ) async throws -> Report {
        try spec.validate()
        var applying = spec
        var socketDeferred: String?
        var closed = false
        let now = status()
        let running = now.supervisorAlive && now.state?.vmmPID != nil
        if running, tightensDockerSocket(spec, layout: layout) {
            if ifIdle {
                try await admission.close()
                closed = true
            }
            if let busy = await admission.busy() {
                applying.dockerSocket = nil
                socketDeferred =
                    "the machine is not idle (\(busy)): its jobs would lose the family-scoped Docker API mid-job; "
                    + (ifIdle ? "apply it again once nothing runs" : "apply it again with ifIdle, or once nothing runs")
            }
        }
        do {
            var report = try apply(
                applying, layout: layout, status: status, origin: origin, hostReachSupport: hostReachSupport)
            report = withEngine(report, policy: await enginePolicy())
            if let socketDeferred {
                report.dockerSocket.desired = spec.dockerSocket
                report.dockerSocket.deferred = socketDeferred
            }
            if restartIfNeeded {
                // Admission already closed stays closed through the restart,
                // and is released once, below.
                let restartAdmission =
                    closed ? Admission(close: {}, busy: admission.busy, release: {}) : admission
                report = try await Self.restartIfNeeded(
                    report, ifIdle: ifIdle, admission: restartAdmission, restart: restart, reread: reread)
            }
            if closed { await admission.release() }
            return report
        } catch {
            if closed { await admission.release() }
            throw error
        }
    }

    /// Where loosenings are logged.
    public static func logURL(_ layout: HVFMachineLayout) -> URL {
        layout.logsDirectory.appendingPathComponent("machine-profile.log")
    }

    static func log(_ line: String, layout: HVFMachineLayout) {
        let url = logURL(layout)
        try? FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let fd = Darwin.open(url.path, O_WRONLY | O_APPEND | O_CREAT | O_CLOEXEC, 0o644)
        guard fd >= 0 else { return }
        defer { close(fd) }
        HVFFiles.writeBestEffort(Data("\(ISO8601DateFormatter().string(from: Date())) \(line)\n".utf8), to: fd)
    }

    // MARK: Restart

    /// How a restart that waits for an idle machine keeps it idle: `close`
    /// closes admission (a drain), `busy` says what runs (nil when nothing
    /// does; any failure to tell is busy), `release` opens admission again.
    public struct Admission: Sendable {
        public var close: @Sendable () async throws -> Void
        public var busy: @Sendable () async -> String?
        public var release: @Sendable () async -> Void

        public init(
            close: @escaping @Sendable () async throws -> Void, busy: @escaping @Sendable () async -> String?,
            release: @escaping @Sendable () async -> Void
        ) {
            self.close = close
            self.busy = busy
            self.release = release
        }

        /// Through the machine's own drain: one this call sets is released
        /// after, and only it; a drain already in place is left as it is.
        /// What runs is asked of the engine directly, and an engine that does
        /// not answer is busy.
        public static func drain(client: HVFMachineClient) -> Admission {
            let layout = client.layout
            let operation = "machine-profile-" + UUID().uuidString.prefix(8).lowercased()
            let owned = LockedFlag()
            return Admission(
                close: {
                    // Set only when no drain is in place, atomically: a
                    // coordinator's drain is never replaced, and so never
                    // released here.
                    if try HVFMachineDrain.setIfAbsent(
                        layout: layout, reason: "machine profile: applying a change while the machine is idle",
                        operationID: operation, ttl: .seconds(600))
                    {
                        owned.set()
                    }
                },
                busy: { await HVFMachineProfile.busy(client: client) },
                release: {
                    if owned.value { HVFMachineDrain.releaseIfOwned(layout: layout, operationID: operation) }
                })
        }
    }

    /// With `report` needing a restart, restarts the machine (`restart`).
    /// With `ifIdle`, admission is closed first, then the machine is asked
    /// what runs: anything (containers, exec sessions, image pulls, loads and
    /// creates in flight, builds), or no answer, defers the restart; admission
    /// is opened again after. Returns the report the machine gives after,
    /// with `restart` filled in.
    public static func restartIfNeeded(
        _ report: Report, ifIdle: Bool, admission: Admission, restart: () async throws -> Void,
        reread: () async -> Report
    ) async throws -> Report {
        var result = report
        guard report.running, report.restartNeeded else {
            result.restart = Restart(requested: true, ifIdle: ifIdle, performed: false, deferred: nil)
            return result
        }
        if ifIdle {
            try await admission.close()
            if let busy = await admission.busy() {
                await admission.release()
                result.restart = Restart(
                    requested: true, ifIdle: true, performed: false,
                    deferred: "the machine is not idle (\(busy)); the change waits for its next restart")
                return result
            }
            do {
                try await restart()
            } catch {
                await admission.release()
                throw error
            }
            await admission.release()
        } else {
            try await restart()
        }
        result = await reread()
        result.changed = report.changed
        result.loosened = report.loosened
        result.tightened = report.tightened
        result.requiredHostPorts.changed = report.requiredHostPorts.changed
        result.requiredHostPorts.added = report.requiredHostPorts.added
        result.requiredHostPorts.desired = report.requiredHostPorts.desired
        for keyPath in [\Report.imageNames, \.hostReach, \.dockerSocket] {
            result[keyPath: keyPath].changed = report[keyPath: keyPath].changed
            result[keyPath: keyPath].desired = report[keyPath: keyPath].desired
            result[keyPath: keyPath].deferred = report[keyPath: keyPath].deferred
        }
        result.warnings = report.warnings
        result.restart = Restart(requested: true, ifIdle: ifIdle, performed: true, deferred: nil)
        return result
    }

    /// What the running machine runs, asked of its engine (`HVFGuestWorkloadDrain`):
    /// nil when it runs nothing or is not running; what runs otherwise, and
    /// "could not tell" when the engine does not answer (a busy or stalled
    /// engine answers late, and is not idle).
    public static func busy(client: HVFMachineClient, probe: (any HVFDrainCoordinating)? = nil) async -> String? {
        guard HVFFileLock.isHeld(client.layout.supervisorLock) else { return nil }
        do {
            let workloads = try await (probe ?? HVFGuestWorkloadDrain(client: client)).activeWorkloads()
            return workloads.total > 0 ? workloads.summary : nil
        } catch {
            return "could not tell what runs: \(error.localizedDescription)"
        }
    }
}

private final class LockedFlag: @unchecked Sendable {
    private let lock = NSLock()
    private var flag = false
    func set() { lock.withLock { flag = true } }
    var value: Bool { lock.withLock { flag } }
}

// MARK: - RigService messages

extension HVFMachineProfile.Spec {
    /// A profile as `ApplyMachineProfile` names it; a port out of range is
    /// refused, never clamped.
    public init(_ message: Micropod_V1_MachineProfileSpec) throws {
        self.init(
            imageNames: message.hasImageNames ? message.imageNames : nil,
            requiredHostPorts: message.requiredHostPorts.isEmpty
                ? nil : try HVFMachineProfile.ports(message.requiredHostPorts.map { Int64($0) }),
            hostReach: message.hasHostReach ? message.hostReach : nil,
            dockerSocket: message.hasDockerSocket ? message.dockerSocket : nil,
            allowLoosen: message.allowLoosen.isEmpty ? nil : message.allowLoosen)
    }
}

extension HVFMachineProfile.Report {
    /// The report as RigService answers it, and as `micropod machine profile
    /// --json` prints it: one schema for both.
    public var message: Micropod_V1_MachineProfile {
        func setting(_ s: HVFMachineProfile.Setting) -> Micropod_V1_MachineProfileSetting {
            .with {
                if let desired = s.desired { $0.desired = desired }
                $0.configured = s.configured
                if let applied = s.applied { $0.applied = applied }
                $0.appliedKnown = s.appliedKnown
                if let deferred = s.deferred { $0.deferred = deferred }
                $0.changed = s.changed
                $0.restartNeeded = s.restartNeeded
                $0.applies = s.applies
            }
        }
        return .with {
            $0.schemaVersion = Int32(schemaVersion)
            $0.running = running
            $0.imageNames = setting(imageNames)
            $0.requiredHostPorts = .with {
                $0.desired = requiredHostPorts.desired?.map(UInt32.init) ?? []
                $0.configured = requiredHostPorts.configured.map(UInt32.init)
                $0.applied = requiredHostPorts.applied?.map(UInt32.init) ?? []
                $0.appliedKnown = requiredHostPorts.applied != nil
                $0.added = requiredHostPorts.added.map(UInt32.init)
                $0.changed = requiredHostPorts.changed
                $0.restartNeeded = requiredHostPorts.restartNeeded
                $0.applies = requiredHostPorts.applies
            }
            $0.hostReach = setting(hostReach)
            $0.dockerSocket = setting(dockerSocket)
            $0.changed = changed
            $0.restartNeeded = restartNeeded
            if let restart {
                $0.restart = .with {
                    $0.requested = restart.requested
                    $0.ifIdle = restart.ifIdle
                    $0.performed = restart.performed
                    if let deferred = restart.deferred { $0.deferred = deferred }
                }
            }
            $0.loosened = loosened
            $0.tightened = tightened
            $0.warnings = warnings
        }
    }
}
