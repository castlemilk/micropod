import Foundation

/// How this host takes Micropod releases, read from the app's `update.status`
/// report and the host's rig upgrade policy: whether the app's guarded
/// (Sparkle) installation can run here at all, whether it runs by itself,
/// and the one command that updates the host. The automatic-installation
/// preference alone says nothing on a host where installation is impossible.
public struct UpdateInstallationPath: Equatable, Sendable {
    public enum HostKind: String, Sendable {
        /// The desktop app on the Apple `container` runtime, without
        /// Micropod's dedicated runtime (`runtimeOwnership` "existing").
        case desktopAppleRuntime = "desktop-apple-runtime"
        /// Micropod's root-managed dedicated runtime ("managed").
        case dedicatedRuntime = "dedicated-runtime"
        /// A rootless HVF machine is the default runtime ("hvf").
        case hvfMachine = "hvf-machine"
        /// The rootless sandbox is the default runtime ("sandbox").
        case sandbox
        /// A development build: no update feed ("unavailable").
        case development
        /// An app that does not report its runtime ownership.
        case unknown
    }

    public let hostKind: HostKind
    /// The app's guarded installation can run on this host.
    public let guardedAvailable: Bool
    /// The app installs updates by itself (preference, availability and policy).
    public let automatic: Bool
    /// The one command that updates this host.
    public let command: String
    /// Why automatic installation does not apply, when it does not.
    public let reason: String?
    /// The host's update policy is disruptive.
    public let disruptivePolicy: Bool
    /// The preference alone decides: guarded installation runs here and the
    /// host's policy lets the app install by itself.
    public var preferenceDecides: Bool { guardedAvailable && !disruptivePolicy && hostKind != .development }

    public init(
        hostKind: HostKind, guardedAvailable: Bool, automatic: Bool, command: String, reason: String?,
        disruptivePolicy: Bool = false
    ) {
        self.hostKind = hostKind
        self.guardedAvailable = guardedAvailable
        self.automatic = automatic
        self.command = command
        self.reason = reason
        self.disruptivePolicy = disruptivePolicy
    }

    public static let guardedCommand = "micropod update apply"
    public static let disruptiveCommand = "micropod update apply --disruptive"

    public static func hostKind(runtimeOwnership: String?) -> HostKind {
        switch runtimeOwnership {
        case "existing": return .desktopAppleRuntime
        case "managed": return .dedicatedRuntime
        case "hvf": return .hvfMachine
        case "sandbox": return .sandbox
        case "unavailable": return .development
        default: return .unknown
        }
    }

    /// `report` is the app's `update.status`. Apps before 0.14.2 do not
    /// report `installationAvailable`; a restart guard that is `unavailable`
    /// says the same (it is set when the admission coordinator is missing).
    public static func resolve(report: [String: Any], policy: RigUpgradePolicy) -> Self {
        let kind = hostKind(runtimeOwnership: report["runtimeOwnership"] as? String)
        let preference = report["automaticInstallation"] as? Bool ?? true
        if report["feedConfigured"] as? Bool == false || kind == .development {
            return Self(
                hostKind: .development, guardedAvailable: false, automatic: false,
                command: "rebuild and reinstall it", reason: "this is a development build with no update feed")
        }
        let available =
            report["installationAvailable"] as? Bool ?? (report["restartGuard"] as? String != "unavailable")
        if policy == .disruptive {
            return Self(
                hostKind: kind, guardedAvailable: available, automatic: false, command: guardedCommand,
                reason: "this host's update policy is disruptive, so the app never installs updates by itself",
                disruptivePolicy: true)
        }
        guard available else {
            let why: String
            switch kind {
            case .desktopAppleRuntime:
                why =
                    "the app runs on the Apple runtime without Micropod's dedicated runtime, so it cannot keep "
                    + "workloads running while it replaces itself"
            default:
                why =
                    (report["restartBlockedReason"] as? String).map { $0.hasSuffix(".") ? String($0.dropLast()) : $0 }
                    ?? "the app's guarded installation is unavailable on this host"
            }
            return Self(
                hostKind: kind, guardedAvailable: false, automatic: false, command: disruptiveCommand, reason: why)
        }
        return Self(
            hostKind: kind, guardedAvailable: true, automatic: preference, command: guardedCommand,
            reason: preference ? nil : "automatic installation is turned off (`micropod update auto on`)")
    }

    /// `micropod update status`'s installation lines.
    public func lines(channel: String) -> [String] {
        if preferenceDecides {
            return ["Automatic installation: \(automatic ? "on" : "off"); channel: \(channel)"]
        }
        var lines = ["Automatic installation: not on this host — \(reason ?? "unavailable"); channel: \(channel)"]
        switch command {
        case Self.disruptiveCommand:
            lines.append(
                "Update this host with: \(command) (replaces the app and its services at once; running jobs are "
                    + "interrupted. On a Cuttlefish rig: cuttle micropod upgrade)")
        case Self.guardedCommand:
            lines.append("Update this host with: \(command) (policy: disruptive; running jobs are interrupted)")
        default:
            lines.append("Update this host: \(command)")
        }
        return lines
    }

    /// The machine-readable summary `update status --json` and the app report carry.
    public var dictionary: [String: Any] {
        var value: [String: Any] = [
            "hostKind": hostKind.rawValue, "guardedAvailable": guardedAvailable, "automatic": automatic,
            "command": command,
        ]
        if let reason { value["reason"] = reason }
        return value
    }
}
