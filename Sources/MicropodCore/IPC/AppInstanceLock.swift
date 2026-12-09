import Darwin
import Foundation

/// The per-user lock a Micropod app holds for its life (MicropodApp's
/// `AppInstance`): `flock` on `~/Library/Application Support/micropod/
/// app-instance.lock`. An app launched while another process holds it shows
/// the running one and exits 0 at once, before its control socket opens. A
/// launcher reads it here to tell that apart from an app that started and
/// failed.
public enum AppInstanceLock {
    /// The lock's directory: `~/Library/Application Support/micropod`.
    public static func directory(home: URL) -> URL {
        home.appendingPathComponent("Library/Application Support/micropod", isDirectory: true)
    }

    /// The lock a release app (not a verification copy) takes.
    public static func url(home: URL) -> URL { directory(home: home).appendingPathComponent("app-instance.lock") }

    public enum State: Equatable, Sendable {
        case free
        /// A process holds it; the PID it wrote, when it wrote one.
        case held(pid: Int32?)
    }

    /// Whether a process holds the lock at `url`, without creating it and
    /// without keeping it: a shared lock taken and dropped at once.
    public static func state(at url: URL) -> State {
        let fd = open(url.path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW)
        guard fd >= 0 else { return .free }
        defer { close(fd) }
        guard flock(fd, LOCK_SH | LOCK_NB) != 0 else {
            flock(fd, LOCK_UN)
            return .free
        }
        guard errno == EWOULDBLOCK else { return .free }
        var buffer = [UInt8](repeating: 0, count: 32)
        let n = pread(fd, &buffer, buffer.count, 0)
        guard n > 0 else { return .held(pid: nil) }
        let text = String(decoding: buffer[..<n], as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
        return .held(pid: Int32(text))
    }
}
