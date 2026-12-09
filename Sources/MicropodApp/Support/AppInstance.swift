import AppKit
import CryptoKit
import Darwin
import Foundation
import MicropodCore
import MicropodRuntime

/// One Micropod app per user on a Mac, whatever its bundle identifier, name
/// or path: a release, a rig monitor build and a renamed copy all take the
/// same per-user advisory lock (`flock` on
/// `~/Library/Application Support/micropod/app-instance.lock`), held by an
/// open descriptor for the process's life, so a crash releases it. A second
/// launch asks the running app to show its window and exits 0 before it
/// draws a menu-bar item.
///
/// The one bypass is verification mode, for a copy watching a throwaway
/// machine: `MICROPOD_APP_VERIFY=1` and a `MICROPOD_HVF_ROOT` other than
/// `~/.micropod/hvf`, in a bundle whose identifier is not a release's (so its
/// preferences are its own domain and the default one is never written).
/// Its lock is keyed by that machine root, so it runs beside the real app
/// but never beside a second copy watching the same machine, and its
/// menu-bar item and window title say TEST.
enum AppInstance {
    enum Mode: Equatable, Sendable {
        case normal
        /// A verification copy watching the machine at `root`.
        case verification(root: String)
    }

    static let verifyEnvironmentKey = "MICROPOD_APP_VERIFY"
    /// The identifiers whose preferences domains are the real apps'.
    static let releaseBundleIdentifiers: Set<String> = ["com.skunkworq.micropod", "com.skunkworq.micropod.rig"]
    /// Posted by a second launch for the running app with the same lock.
    static let activateNotification = Notification.Name("com.skunkworq.micropod.app.instance.activate")

    /// This process's mode, and why a verification request was refused.
    static func resolve(environment: [String: String], bundleIdentifier: String?, home: URL) -> (
        mode: Mode, refusal: String?
    ) {
        guard environment[verifyEnvironmentKey] == "1" else { return (.normal, nil) }
        guard let configured = environment["MICROPOD_HVF_ROOT"], !configured.isEmpty else {
            return (.normal, "\(verifyEnvironmentKey)=1 needs MICROPOD_HVF_ROOT naming a throwaway machine")
        }
        let root = URL(fileURLWithPath: NSString(string: configured).expandingTildeInPath)
        let layout = HVFMachineLayout(root: root)
        if layout.isStandardRoot(home: home) {
            return (.normal, "\(verifyEnvironmentKey)=1 refused: MICROPOD_HVF_ROOT is the standard machine")
        }
        guard let bundleIdentifier, !bundleIdentifier.isEmpty, !releaseBundleIdentifiers.contains(bundleIdentifier)
        else {
            return (
                .normal,
                "\(verifyEnvironmentKey)=1 refused: a verification copy needs its own CFBundleIdentifier (not \(bundleIdentifier ?? "none")), so the release preferences are never written"
            )
        }
        return (.verification(root: layout.root.resolvingSymlinksInPath().path), nil)
    }

    static let resolved = resolve(
        environment: ProcessInfo.processInfo.environment, bundleIdentifier: Bundle.main.bundleIdentifier,
        home: FileManager.default.homeDirectoryForCurrentUser)
    static var current: Mode { resolved.mode }
    static var isVerification: Bool { current != .normal }

    /// The marker the menu-bar item, the panel and the window title carry.
    static var marker: String? { isVerification ? "TEST" : nil }

    static var windowTitle: String {
        guard case .verification(let root) = current else { return "Micropod" }
        return "Micropod — TEST (\(root))"
    }

    /// The lock's directory: `~/Library/Application Support/micropod`. A rig
    /// upgrade reads the same lock before it launches the app
    /// (AppInstanceLock).
    static func lockDirectory(home: URL) -> URL { AppInstanceLock.directory(home: home) }

    /// The lock a mode takes: one per user, or one per verified machine.
    static func lockURL(for mode: Mode, home: URL) -> URL {
        let directory = lockDirectory(home: home)
        switch mode {
        case .normal: return AppInstanceLock.url(home: home)
        case .verification(let root):
            return directory.appendingPathComponent("app-instance-verify-\(key(root)).lock")
        }
    }

    /// What a second launch names when it asks the running app to show.
    static func notificationObject(for mode: Mode) -> String {
        switch mode {
        case .normal: "user"
        case .verification(let root): "verify-\(key(root))"
        }
    }

    private static func key(_ root: String) -> String {
        SHA256.hash(data: Data(root.utf8)).prefix(8).map { String(format: "%02x", $0) }.joined()
    }

    // MARK: The lock

    /// A held lock: the open descriptor is the lock. Production never
    /// releases it (the process's exit does); tests do.
    final class Lock: @unchecked Sendable {
        let url: URL
        private var fd: Int32

        fileprivate init(url: URL, fd: Int32) {
            self.url = url
            self.fd = fd
        }

        func release() {
            guard fd >= 0 else { return }
            flock(fd, LOCK_UN)
            close(fd)
            fd = -1
        }

        deinit { release() }
    }

    enum Claim {
        /// This process holds the lock.
        case held(Lock)
        /// Another process holds it; its PID when it wrote one.
        case taken(pid: Int32?)
        /// The lock could not be taken for another reason (a directory that
        /// cannot be made): the app runs rather than refuse to start.
        case unavailable(String)
    }

    /// Takes the lock at `url` without waiting.
    static func claim(at url: URL, pid: Int32 = getpid()) -> Claim {
        let directory = url.deletingLastPathComponent()
        do {
            try FileManager.default.createDirectory(
                at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        } catch {
            return .unavailable("cannot create \(directory.path): \(error.localizedDescription)")
        }
        let fd = open(url.path, O_RDWR | O_CREAT | O_CLOEXEC, 0o600)
        guard fd >= 0 else { return .unavailable("cannot open \(url.path): \(String(cString: strerror(errno)))") }
        guard flock(fd, LOCK_EX | LOCK_NB) == 0 else {
            let failure = errno
            let holder = readPID(fd)
            close(fd)
            return failure == EWOULDBLOCK
                ? .taken(pid: holder) : .unavailable("flock \(url.path): \(String(cString: strerror(failure)))")
        }
        // Who holds it, for a person looking at the file.
        let line = "\(pid)\n"
        _ = ftruncate(fd, 0)
        _ = line.withCString { pwrite(fd, $0, strlen($0), 0) }
        return .held(Lock(url: url, fd: fd))
    }

    private static func readPID(_ fd: Int32) -> Int32? {
        var buffer = [UInt8](repeating: 0, count: 32)
        let n = pread(fd, &buffer, buffer.count, 0)
        guard n > 0 else { return nil }
        return Int32(String(decoding: buffer[..<n], as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines))
    }

    /// The process's lock, held until it exits.
    @MainActor private static var held: Lock?

    /// At launch, before any scene: take this process's lock, or ask the
    /// app holding it to show itself and exit 0.
    @MainActor static func enforceSingleInstance() {
        let home = FileManager.default.homeDirectoryForCurrentUser
        if let refusal = resolved.refusal { FileHandle.standardError.write(Data("micropod: \(refusal)\n".utf8)) }
        let mode = current
        switch claim(at: lockURL(for: mode, home: home)) {
        case .held(let lock):
            held = lock
        case .taken(let pid):
            let who =
                mode == .normal
                ? "another Micropod app is running for this user" : "another test copy is watching this machine"
            FileHandle.standardError.write(
                Data("micropod: \(who)\(pid.map { " (pid \($0))" } ?? ""); showing it instead\n".utf8))
            DistributedNotificationCenter.default().postNotificationName(
                activateNotification, object: notificationObject(for: mode), userInfo: nil, deliverImmediately: true)
            exit(0)
        case .unavailable(let why):
            FileHandle.standardError.write(Data("micropod: running without the single-instance lock: \(why)\n".utf8))
        }
    }

    /// Shows this app when a second launch asks.
    @MainActor static func observeActivationRequests(show: @escaping @MainActor () -> Void) -> NSObjectProtocol {
        DistributedNotificationCenter.default().addObserver(
            forName: activateNotification, object: notificationObject(for: current), queue: .main
        ) { _ in
            MainActor.assumeIsolated { show() }
        }
    }
}
