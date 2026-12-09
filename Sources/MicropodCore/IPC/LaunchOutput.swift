import Darwin
import Foundation

/// What a launcher keeps of what an app writes: only what it writes before
/// its control socket is up. A rig upgrade opens the app with its stdout and
/// stderr appended to a log, so that an app that exits at launch says why
/// (`RigAppProcesses`). Left so, that log would grow for as long as the app
/// runs. A bundle that declares `infoKey` in its Info.plist is opened with
/// `environmentKey` set, and points both at /dev/null once its control socket
/// is up (`release`); a bundle that does not is opened without the log.
public enum LaunchOutput {
    /// The app's Info.plist declares it releases a launch log once up.
    public static let infoKey = "MicropodLaunchOutputUntilReady"
    /// Set by the launcher that appends the app's output to a log.
    public static let environmentKey = "MICROPOD_APP_OUTPUT"
    public static let untilControlSocket = "until-control-socket"

    /// Once the app's control socket is up: when a launcher asked
    /// (`environment`), the descriptors (stdout and stderr) write to
    /// /dev/null from now on. Returns whether it did.
    @discardableResult
    public static func release(
        environment: [String: String] = ProcessInfo.processInfo.environment,
        descriptors: [Int32] = [STDOUT_FILENO, STDERR_FILENO]
    ) -> Bool {
        guard environment[environmentKey] == untilControlSocket else { return false }
        let null = open("/dev/null", O_WRONLY | O_CLOEXEC)
        guard null >= 0 else { return false }
        defer { close(null) }
        for fd in descriptors { _ = dup2(null, fd) }
        return true
    }
}
