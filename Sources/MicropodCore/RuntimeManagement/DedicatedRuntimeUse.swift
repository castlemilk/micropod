import Darwin
import Foundation

/// Whether Micropod's dedicated Apple runtime is on this Mac at all, which
/// is the only thing its root steps (`sudo micropod runtime install-authority`,
/// `micropod runtime update`) are for. A Mac whose containers run on the
/// Micropod engine (hvf) and that never set the dedicated runtime up needs
/// neither, so nothing may present them as required there.
public enum DedicatedRuntimeUse {
    /// The dedicated runtime is set up for `owner` (its root-owned identity
    /// names that account), its runtime authority's LaunchDaemon is
    /// installed, or a root runtime helper runs (the legacy SMAppService
    /// job). Any of them means its root steps can matter here.
    public static func present(
        owner: uid_t, identity: URL = IsolatedRuntimePolicy.identityURL,
        authorityPlist: URL = IsolatedRuntimePolicy.authorityPlist,
        helperRunning: () -> Bool = { (try? RuntimeSetupInstallation.helperIsRunning()) == true }
    ) -> Bool {
        if (try? IsolatedRuntimeIdentity.readRootOwned(at: identity))?.ownerUID == owner { return true }
        var info = stat()
        if lstat(authorityPlist.path, &info) == 0 { return true }
        return helperRunning()
    }

    /// The account a root command acts for: `SUDO_UID` under sudo, else the
    /// real user; nil for root itself (a root login), which no one owns.
    public static func invokingUser(environment: [String: String] = ProcessInfo.processInfo.environment) -> uid_t? {
        if let raw = environment["SUDO_UID"], let uid = uid_t(raw) { return uid }
        let uid = getuid()
        return uid == 0 ? nil : uid
    }

    /// Why the dedicated runtime's root steps are optional on a Mac where it
    /// is set up but nothing uses it.
    public static let unusedReason =
        "the Micropod engine is the default runtime and the Apple runtime is turned off, so nothing on this Mac "
        + "uses the dedicated Apple runtime"

    /// What the dedicated runtime's root steps say on a Mac that never set
    /// it up.
    public static let notNeeded =
        "You do not need this on this Mac. It is only for Micropod's dedicated Apple runtime, and nothing here "
        + "uses that runtime. The Micropod engine needs no administrator step: `micropod setup` sets it up."

    /// What they say where it is set up but unused.
    public static let optionalHere =
        "This is optional on this Mac: " + unusedReason + ". It is only for that runtime; the Micropod engine "
        + "needs no administrator step."
}
