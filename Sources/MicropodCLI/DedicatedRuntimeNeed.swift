import Darwin
import Foundation
import MicropodCore
import MicropodRuntime

/// Whether this Mac needs the dedicated Apple runtime's root steps
/// (`sudo micropod runtime install-authority`, `micropod runtime update`):
/// only where the dedicated runtime is set up and the Apple runtime is on.
/// A Mac whose default runtime is the Micropod engine, with the Apple
/// runtime off, is told they are optional and why, never that it must run
/// them.
enum DedicatedRuntimeNeed: Equatable, Sendable {
    /// The dedicated runtime was never set up here.
    case absent
    /// It is set up, but the engine is the default and the Apple runtime is off.
    case unused
    /// It is set up and the Apple runtime is on (or the default).
    case inUse

    /// `owner`'s answer. Under sudo the configuration read is the owner's
    /// (`~owner/.micropod/runtimes.json`), not root's.
    static func current(
        owner: uid_t, environment: [String: String] = ProcessInfo.processInfo.environment,
        present: (uid_t) -> Bool = { DedicatedRuntimeUse.present(owner: $0) },
        appleEnabled: ([String: String]) -> Bool = { EngineRegistry.appleEnabled(environment: $0) }
    ) -> DedicatedRuntimeNeed {
        guard present(owner) else { return .absent }
        var environment = environment
        if environment["MICROPOD_RUNTIMES_CONFIG"] == nil, owner != getuid(), let home = homeDirectory(owner) {
            environment["MICROPOD_RUNTIMES_CONFIG"] = home + "/.micropod/runtimes.json"
        }
        return appleEnabled(environment) ? .inUse : .unused
    }

    static func homeDirectory(_ uid: uid_t) -> String? {
        guard let entry = getpwuid(uid), let directory = entry.pointee.pw_dir else { return nil }
        return String(cString: directory)
    }
}
