import Foundation

/// Whether containers in the machine reach this Mac's own addresses
/// (machine.json `hostReach`).
///
/// A container's connection leaves through micropod-vmm's sockets on the
/// Mac. Since the VMM refuses guest TCP, UDP and ICMP to every address of
/// the Mac's interfaces, and to every network only the Mac reaches (a route
/// out of an interface other than the default route's: a vmnet bridge with
/// other VMs on it, a VPN tunnel; vmm-net `host_addrs.rs`), the only way to
/// the Mac is the host gateway `10.42.0.1`, which forwards DNS and the
/// `allowHostPorts` list. `refuse` (also when the key is absent) keeps that; `allow` is the
/// old behaviour, for a development machine whose containers must reach the
/// Mac's services by its LAN address. A payload whose micropod-vmm predates
/// the refusal reaches the Mac whatever machine.json says, and the
/// supervisor and `machine status` say so.
public struct HVFHostReachPlan: Sendable, Equatable {
    /// The values machine.json `hostReach` takes.
    public static let settings = ["refuse", "allow"]
    /// The VMM's flag (`micropod-vmm --host-reach refuse|allow`).
    public static let flag = "--host-reach"

    /// Whether the command line carries `--host-reach allow`.
    public var passesAllow: Bool
    /// Whether the launched VMM refuses the Mac's addresses.
    public var refused: Bool
    /// Whether the supervisor logs the line as a warning: the VMM is known
    /// to let containers reach the Mac.
    public var warns: Bool
    /// The `host reach:` line: what the VMM does, and why when it does not
    /// refuse.
    public var summary: String

    /// `support`: whether the payload's micropod-vmm takes `--host-reach`
    /// (`HVFVMMFeatures`); `payload` names it.
    public init(config: HVFMachineConfig, support: HVFVMMFlagSupport, payload: String) {
        let allow = config.hostReach == "allow"
        switch support {
        case .supported:
            passesAllow = allow
            refused = !allow
            warns = allow
            summary =
                allow
                ? "allowed (machine.json hostReach \"allow\"): containers reach every service this Mac serves "
                    + "on its own addresses, and every network only it reaches (VM bridges, VPNs)"
                : "refused: containers reach no address of this Mac and no network only it reaches (VM bridges, "
                    + "VPNs), only the default route's LAN and the internet; the host gateway forwards only DNS and "
                    + "the host ports"
        case .unsupported:
            passesAllow = false
            refused = false
            warns = true
            summary =
                "allowed: the micropod-vmm of payload \(payload) predates the refusal, so containers reach every "
                + "service this Mac serves on its own addresses, and every network only it reaches (VM bridges, "
                + "VPNs); activate a payload that has it (`micropod update hvf`)"
        case .unknown(let reason):
            passesAllow = false
            refused = false
            warns = false
            summary =
                "unknown: the micropod-vmm of payload \(payload) did not say whether it refuses this Mac's "
                + "addresses (\(reason))"
        }
    }

    /// The `host reach:` line of `machine status`: the running VMM's, as
    /// its supervisor recorded it, else what the next start does.
    public static func statusLine(
        layout: HVFMachineLayout, config: HVFMachineConfig, state: HVFMachineState?, supervisorAlive: Bool,
        support: (URL) -> HVFVMMFlagSupport = { HVFVMMFeatures.hostReach(vmm: $0) }
    ) -> String {
        if supervisorAlive, state?.vmmPID != nil {
            return state?.hostReach ?? "unknown (an older supervisor launched the VMM)"
        }
        let payload = layout.resolvePayload()
        return HVFHostReachPlan(config: config, support: support(payload.vmm), payload: payload.id).summary
            + " (at the next start)"
    }
}
