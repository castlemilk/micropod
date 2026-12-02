import Foundation

/// What this copy of the app may do on its Mac.
///
/// `desktop` is a release: it links `~/.local/bin/micropod` into its bundle,
/// supervises its helper agents, keeps metrics history under `~/.micropod`,
/// observes Apple's runtime and updates itself.
///
/// `rigMonitor` is a local build for a CI rig whose workloads run in the hvf
/// machine (`MicropodAppRole` = `rig-monitor` in Info.plist, or
/// `MICROPOD_APP_ROLE=rig-monitor`). It reads the machine through the API
/// socket, the engine socket and the machine's own state file (and, while
/// shown, the local Cuttlefish agent's per-job cache records), and writes
/// nothing outside its own preferences: no CLI links, no agents, no
/// `~/.micropod` files, no Apple runtime, no updates, no login item (it takes
/// the per-user single-instance lock every build takes, AppInstance). The only
/// requests that change the rig are the controls an operator confirms (a
/// machine start, stop or restart, a cache scope prune, and a change of the
/// engine's resources, which the API validates and writes).
///
/// Either source naming `rig-monitor` wins: an environment variable cannot
/// turn a rig build back into one that relinks the CLI.
enum AppRole: String, Sendable, Equatable {
    case desktop
    case rigMonitor = "rig-monitor"

    static let infoKey = "MicropodAppRole"
    static let environmentKey = "MICROPOD_APP_ROLE"

    static func resolve(info: [String: Any]?, environment: [String: String]) -> AppRole {
        let named = [environment[environmentKey], info?[infoKey] as? String].compactMap { $0 }
        return named.contains(AppRole.rigMonitor.rawValue) ? .rigMonitor : .desktop
    }

    static let current = resolve(info: Bundle.main.infoDictionary, environment: ProcessInfo.processInfo.environment)

    var isRigMonitor: Bool { self == .rigMonitor }

    /// Whether this process may run the desktop's side effects: CLI links,
    /// the app-control socket, agents, metrics history, update checks.
    var managesDesktop: Bool { self == .desktop }
}
