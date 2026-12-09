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
/// The report says, per setting, what the profile asked (`desired`), what
/// machine.json holds (`configured`), what the running machine does
/// (`applied`), whether this call wrote it (`changed`), and whether the
/// running machine waits for a restart to do it (`restartNeeded`). With
/// `restartIfNeeded` the machine restarts when one is needed, and with
/// `ifIdle` only while it runs nothing, by its own drain status.
public enum HVFMachineProfile {
    /// The schema of the report and of a profile document.
    public static let schemaVersion = 1

    /// A profile: what each setting should be; nil leaves it as it is.
    public struct Spec: Codable, Sendable, Equatable {
        public var imageNames: String?
        public var requiredHostPorts: [UInt16]?
        public var hostReach: String?
        public var dockerSocket: String?

        public init(
            imageNames: String? = nil, requiredHostPorts: [UInt16]? = nil, hostReach: String? = nil,
            dockerSocket: String? = nil
        ) {
            self.imageNames = imageNames
            self.requiredHostPorts = requiredHostPorts
            self.hostReach = hostReach
            self.dockerSocket = dockerSocket
        }

        public var isEmpty: Bool { self == Spec() }

        static let keys: Set<String> = [
            "schemaVersion", "imageNames", "requiredHostPorts", "hostReach", "dockerSocket",
        ]

        /// A profile document: a JSON object with these keys and no others,
        /// `schemaVersion` 1 when present.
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
        }
    }

    /// One setting with a word for a value.
    public struct Setting: Codable, Sendable, Equatable {
        /// What the profile asked; nil when it did not name the setting.
        public var desired: String?
        /// What machine.json holds (its default when absent).
        public var configured: String
        /// What the running machine does; nil while it is not running.
        public var applied: String?
        /// This call wrote it.
        public var changed: Bool
        /// The running machine does otherwise until it restarts.
        public var restartNeeded: Bool
        /// When and how it applies, in one line.
        public var applies: String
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
        /// Why it was not, though one was needed (the machine runs work).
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
        /// What the change opened, in plain words.
        public var warnings: [String]
    }

    // MARK: Read

    /// The profile as machine.json and the running machine hold it, `spec`
    /// as desired. `changed` names what this call wrote.
    public static func report(
        layout: HVFMachineLayout, config: HVFMachineConfig, status: HVFMachineStatus, spec: Spec = Spec(),
        changed: Set<String> = [], added: [UInt16] = [], warnings: [String] = [],
        hostReachSupport: (URL) -> HVFVMMFlagSupport = { HVFVMMFeatures.hostReach(vmm: $0) }
    ) -> Report {
        let alive = status.supervisorAlive
        let running = alive && status.state?.vmmPID != nil
        let policy = config.effectiveCachePolicy
        let atOnce =
            running
            ? "applied at once: the running engine reads the policy as it changes"
            : "the machine is not running: its next start applies it"

        let imageApplied = HVFMachineCachePolicy.appliedImageNames(layout: layout)
        let images = Setting(
            desired: spec.imageNames, configured: policy.effectiveImageNames.rawValue,
            applied: running ? imageApplied?.rawValue : nil, changed: changed.contains("imageNames"),
            restartNeeded: false, applies: atOnce)

        let socketApplied = HVFMachineCachePolicy.appliedDockerSocket(layout: layout)
        let socket = Setting(
            desired: spec.dockerSocket, configured: policy.effectiveDockerSocket.rawValue,
            applied: running ? socketApplied?.rawValue : nil, changed: changed.contains("dockerSocket"),
            restartNeeded: false, applies: atOnce)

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
        let reach = Setting(
            desired: spec.hostReach, configured: reachReport.setting, applied: reachReport.now.map(Self.reachWord),
            changed: changed.contains("hostReach"), restartNeeded: reachReport.restartPending,
            applies: reachReport.applies)

        return Report(
            schemaVersion: schemaVersion, running: running, imageNames: images, requiredHostPorts: ports,
            hostReach: reach, dockerSocket: socket, changed: !changed.isEmpty,
            restartNeeded: ports.restartNeeded || reach.restartNeeded, restart: nil, warnings: warnings)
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
    /// writer lock, and returns the report. The cache policy's guest copy is
    /// rendered first when a supervisor holds the machine (the running
    /// engine reads it at once), and put back if machine.json cannot be
    /// saved. Nothing is restarted here (`restartIfNeeded`).
    public static func apply(
        _ spec: Spec, layout: HVFMachineLayout, status: @escaping () -> HVFMachineStatus,
        hostReachSupport: @escaping (URL) -> HVFVMMFlagSupport = { HVFVMMFeatures.hostReach(vmm: $0) }
    ) throws -> Report {
        try spec.validate()
        if layout.installInProgress { throw layout.installInProgressError() }
        let alive = status().supervisorAlive
        var changed: Set<String> = []
        var added: [UInt16] = []
        var warnings: [String] = []
        let config: HVFMachineConfig = try HVFMachineConfig.withConfigLock(layout) {
            let before = try HVFMachineConfig.load(from: layout.config)
            var config = before
            if let ports = spec.requiredHostPorts, !ports.isEmpty {
                (config, added) = try HVFMachineHostAccess.allowing(ports, in: config)
                if !added.isEmpty {
                    changed.insert("requiredHostPorts")
                    warnings += added.map(HVFMachineHostAccess.portExposure)
                }
            }
            if let reach = spec.hostReach, reach != (config.hostReach ?? "refuse") || config.hostReach == nil {
                let loosened = reach == "allow" && config.hostReach != "allow"
                config = try HVFMachineHostAccess.settingHostReach(reach, in: config)
                if config.hostReach != before.hostReach { changed.insert("hostReach") }
                if loosened { warnings.append(HVFMachineHostAccess.hostReachAllowExposure) }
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
            return config
        }
        return report(
            layout: layout, config: config, status: status(), spec: spec, changed: changed, added: added,
            warnings: warnings, hostReachSupport: hostReachSupport)
    }

    /// With `report` needing a restart, restarts the machine (`restart`);
    /// with `ifIdle`, only when `busy` (the machine's own drain status: the
    /// containers and exec sessions it runs) says nothing runs. Returns the
    /// report the machine gives after, with `restart` filled in.
    public static func restartIfNeeded(
        _ report: Report, ifIdle: Bool, busy: () async -> String?, restart: () async throws -> Void,
        reread: () -> Report
    ) async throws -> Report {
        var result = report
        guard report.running, report.restartNeeded else {
            result.restart = Restart(requested: true, ifIdle: ifIdle, performed: false, deferred: nil)
            return result
        }
        if ifIdle, let busy = await busy() {
            result.restart = Restart(
                requested: true, ifIdle: true, performed: false,
                deferred: "the machine is not idle (\(busy)); the change waits for its next restart")
            return result
        }
        try await restart()
        result = reread()
        result.changed = report.changed
        result.requiredHostPorts.changed = report.requiredHostPorts.changed
        result.requiredHostPorts.added = report.requiredHostPorts.added
        result.requiredHostPorts.desired = report.requiredHostPorts.desired
        for keyPath in [\Report.imageNames, \.hostReach, \.dockerSocket] {
            result[keyPath: keyPath].changed = report[keyPath: keyPath].changed
            result[keyPath: keyPath].desired = report[keyPath: keyPath].desired
        }
        result.warnings = report.warnings
        result.restart = Restart(requested: true, ifIdle: ifIdle, performed: true, deferred: nil)
        return result
    }

    /// Whether the machine runs anything, by its own drain status: nil when
    /// idle (or stopped), what runs otherwise.
    public static func busy(layout: HVFMachineLayout, client: HVFMachineClient, hook: HVFMachineDrain.WorkloadsHook?)
        async -> String?
    {
        let status = await HVFMachineDrain.status(layout: layout, client: client, hook: hook)
        guard status.machineRunning, !status.drained else { return nil }
        return status.summary
    }
}

extension HVFMachineCachePolicy {
    /// The Docker socket policy the running machine's guest applies, read
    /// from the policy file it reads as the guest reads it: absent means
    /// `trusted`, and so does a file it cannot read (it fails closed). nil
    /// while no supervisor holds the machine.
    public static func appliedDockerSocket(layout: HVFMachineLayout) -> DockerSocket? {
        guard HVFFileLock.isHeld(layout.supervisorLock) else { return nil }
        guard let data = try? Data(contentsOf: layout.cachePolicyFile),
            let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
            let raw = object["dockerSocket"] as? String
        else { return .trusted }
        return DockerSocket(rawValue: raw) ?? .trusted
    }
}

// MARK: - RigService messages

extension HVFMachineProfile.Spec {
    /// A profile as `ApplyMachineProfile` names it.
    public init(_ message: Micropod_V1_MachineProfileSpec) {
        self.init(
            imageNames: message.hasImageNames ? message.imageNames : nil,
            requiredHostPorts: message.requiredHostPorts.isEmpty
                ? nil : message.requiredHostPorts.map { UInt16(clamping: $0) },
            hostReach: message.hasHostReach ? message.hostReach : nil,
            dockerSocket: message.hasDockerSocket ? message.dockerSocket : nil)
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
            $0.warnings = warnings
        }
    }
}
