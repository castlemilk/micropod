import Foundation
import MicropodCore

/// What containers in the machine reach on this Mac, as machine.json sets it:
/// `allowHostPorts` (`HVFHostPortAllowlist`) and `hostReach`
/// (`HVFHostReachPlan`), changed by `micropod machine host-ports` and
/// `micropod machine host-reach`.
///
/// Both are the machine owner's alone. A port opened here is reached by every
/// container in the machine, whatever its trust tier, as a local client of
/// whatever listens there, so they change only from the owner's shell or the
/// owner's private API socket (`ApplyMachineProfile`, HVFMachineProfile), never
/// over loopback TCP. Both apply when a supervisor launches the VMM
/// (`micropod machine restart`); nothing here restarts the machine, and every
/// report says whether the running machine differs from its next start.
public enum HVFMachineHostAccess {
    /// What allowing `port` exposes, in one line.
    public static func portExposure(_ port: UInt16) -> String {
        "host port \(port): every container in the machine, of any trust tier, reaches whatever listens on this "
            + "Mac's 127.0.0.1:\(port), as a local client (at 10.42.0.1:\(port), host.micropod.internal:\(port))"
    }

    /// What `hostReach: allow` exposes, in one line.
    public static let hostReachAllowExposure =
        "host reach allow: containers reach every service this Mac serves on its own addresses, and every "
        + "network only it reaches (VM bridges, VPNs), not only the host ports; for a development machine only"

    /// The restart that applies a pending change. The CLI's restart does not
    /// check for running containers, so whoever runs it must.
    public static let restartHint =
        "`micropod machine restart` applies it, and stops every running container: run it only while nothing runs"

    // MARK: Host ports

    /// `config` with `ports` added to `allowHostPorts` (sorted, without
    /// repeats), validated as a save validates it: a port below 1024 or one
    /// of Micropod's control ports is refused with the reason. `added` is
    /// what was not listed yet; when it is empty, `config` comes back as it
    /// was.
    public static func allowing(_ ports: [UInt16], in config: HVFMachineConfig) throws -> (
        config: HVFMachineConfig, added: [UInt16]
    ) {
        let listed = Set(config.allowHostPorts)
        var updated = config
        updated.allowHostPorts = Array(listed.union(ports)).sorted()
        try updated.validate()
        let added = Array(Set(ports).subtracting(listed)).sorted()
        return (added.isEmpty ? config : updated, added)
    }

    /// `config` with `ports` taken out of `allowHostPorts`. `removed` is
    /// what was listed; a port that was not changes nothing.
    public static func denying(_ ports: [UInt16], in config: HVFMachineConfig) -> (
        config: HVFMachineConfig, removed: [UInt16]
    ) {
        let removed = Array(Set(config.allowHostPorts).intersection(ports)).sorted()
        guard !removed.isEmpty else { return (config, []) }
        var updated = config
        updated.allowHostPorts = config.allowHostPorts.filter { !removed.contains($0) }
        return (updated, removed)
    }

    /// Why a port `deny` named stays open at the next start anyway, or is
    /// not machine.json's to close: one note each.
    public static func denyNotes(_ ports: [UInt16], after config: HVFMachineConfig, removed: [UInt16]) -> [String] {
        let next = HVFHostPortAllowlist(config: config)
        return Set(ports).sorted().compactMap { port in
            if next.fromPolicy.contains(port) {
                return "host port \(port) stays open: the cache policy's goProxy or npmRegistry names it at the "
                    + "gateway (it is the depproxy port); change the policy to close it"
            }
            return removed.contains(port) ? nil : "host port \(port) was not in allowHostPorts: nothing to remove"
        }
    }

    // MARK: Host reach

    /// `config` with `hostReach` set to `setting` (`refuse` or `allow`),
    /// validated. `refuse` is written out even over an absent key, which
    /// means the same, so machine.json records the owner's choice.
    public static func settingHostReach(_ setting: String, in config: HVFMachineConfig) throws -> HVFMachineConfig {
        var updated = config
        updated.hostReach = setting
        try updated.validate()
        return updated
    }
}

// MARK: - Reports

/// `micropod machine host-ports [show|allow|deny] --json`.
public struct HVFHostPortsReport: Encodable, Sendable, Equatable {
    /// machine.json `allowHostPorts` as it is now (after any change).
    public var allowHostPorts: [UInt16]
    /// The ports this command added to or removed from it.
    public var added: [UInt16]
    public var removed: [UInt16]
    /// Whether machine.json was written.
    public var changed: Bool
    /// Whether a VMM runs now.
    public var running: Bool
    /// The ports the running VMM opened, the next start's, and the policy
    /// URLs that open nothing, as `machine status` reports them.
    public var hostPorts: HVFHostPortStatus
    /// A VMM runs and the next start opens a different set (or the running
    /// one's supervisor did not record what it opened).
    public var restartPending: Bool
    /// When the next-start set applies, in one line.
    public var applies: String
    /// What this change opened, in plain words.
    public var warnings: [String]
    /// What it did not do (a port the cache policy keeps open, one that was
    /// not listed).
    public var notes: [String]
    public var file: String

    public init(
        config: HVFMachineConfig, state: HVFMachineState?, supervisorAlive: Bool, file: URL, added: [UInt16] = [],
        removed: [UInt16] = [], changed: Bool = false, notes: [String] = []
    ) {
        allowHostPorts = config.allowHostPorts.sorted()
        self.added = added
        self.removed = removed
        self.changed = changed
        running = supervisorAlive && state?.vmmPID != nil
        hostPorts = HVFHostPortStatus(config: config, state: state, supervisorAlive: supervisorAlive)
        restartPending = hostPorts.restartPending
        func list(_ ports: [UInt16]) -> String {
            ports.isEmpty ? "none" : ports.map(String.init).joined(separator: ", ")
        }
        let next = list(hostPorts.nextStart)
        if !running {
            applies = "the machine is not running: its next start opens \(next)"
        } else if !restartPending {
            applies = "no restart needed: the running machine has \(next) open, as machine.json says"
        } else {
            let open = hostPorts.open.map(list) ?? "a set its supervisor did not record"
            applies =
                "restart pending: the running machine has \(open) open, its next start opens \(next); "
                + HVFMachineHostAccess.restartHint
        }
        warnings = added.map(HVFMachineHostAccess.portExposure)
        self.notes = notes
        self.file = file.path
    }
}

/// `micropod machine host-reach [show|refuse|allow] --json`.
public struct HVFHostReachReport: Encodable, Sendable, Equatable {
    /// machine.json `hostReach` as written; nil when absent, which refuses.
    public var configured: String?
    /// What machine.json asks for: `refuse` or `allow`.
    public var setting: String
    /// Whether machine.json was written.
    public var changed: Bool
    /// Whether a VMM runs now.
    public var running: Bool
    /// What the running VMM does, as its supervisor recorded it (the
    /// `host reach:` line of `machine status`); nil while no VMM runs.
    public var now: String?
    /// What the next start does, from machine.json and the payload it boots.
    public var nextStart: String
    /// A VMM runs and its next start does otherwise (or the running one's
    /// supervisor did not record what it does).
    public var restartPending: Bool
    /// When the setting applies, in one line.
    public var applies: String
    /// What this change opened, in plain words.
    public var warnings: [String]
    public var file: String

    /// `loosened`: the change turned the refusal off. `support`: whether a
    /// payload's micropod-vmm takes `--host-reach` (`HVFVMMFeatures`).
    public init(
        layout: HVFMachineLayout, config: HVFMachineConfig, state: HVFMachineState?, supervisorAlive: Bool,
        changed: Bool = false, loosened: Bool = false,
        support: (URL) -> HVFVMMFlagSupport = { HVFVMMFeatures.hostReach(vmm: $0) }
    ) {
        configured = config.hostReach
        setting = config.hostReach ?? "refuse"
        self.changed = changed
        running = supervisorAlive && state?.vmmPID != nil
        now = running ? (state?.hostReach ?? "unknown (an older supervisor launched the VMM)") : nil
        let payload = layout.resolvePayload()
        nextStart = HVFHostReachPlan(config: config, support: support(payload.vmm), payload: payload.id).summary
        restartPending = running && state?.hostReach != nextStart
        if !running {
            applies = "the machine is not running: its next start applies it"
        } else if !restartPending {
            applies = "no restart needed: the running machine already does what machine.json says"
        } else {
            applies = "restart pending: the running machine does otherwise; \(HVFMachineHostAccess.restartHint)"
        }
        warnings = loosened ? [HVFMachineHostAccess.hostReachAllowExposure] : []
        file = layout.config.path
    }
}
