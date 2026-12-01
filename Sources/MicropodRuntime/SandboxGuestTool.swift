import Crypto
import Darwin
import Foundation

/// `micropod-guest` (guest/, a static linux/arm64 binary): the sandbox
/// VMs' helper for file operations, watches and the idle main process. It
/// needs nothing from the image, so distroless images get the whole
/// SandboxService API, and watches always use inotify.
///
/// The engine shares a directory holding just the helper read-only into
/// each sandbox at ``guestDirectory``. Found next to the running executable,
/// in the app bundle's Resources, in /Applications/Micropod.app, via
/// `MICROPOD_GUEST_TOOL`, or as an earlier install, and copied to
/// `~/.micropod/sandbox/guest/<digest>/`. With none (a dev build without
/// Go), the engine falls back to the image's shell tools.
public enum SandboxGuestTool {
    public static let guestDirectory = "/.micropod"
    public static let guestPath = guestDirectory + "/" + binaryName
    static let binaryName = "micropod-guest"
    static var cacheRoot: URL { SandboxVM.root.appendingPathComponent("guest") }

    private struct FileIdentity: Equatable {
        let path: String
        let device: Int32
        let inode: UInt64
        let size: Int64
        let modified: Int
        let modifiedNanoseconds: Int
    }

    private final class ResolutionCache: @unchecked Sendable {
        private let lock = NSLock()
        private var lastIdentity: FileIdentity?
        private var lastDirectory: URL?

        func cached(for identity: FileIdentity) -> URL? {
            lock.withLock {
                guard lastIdentity == identity, let dir = lastDirectory,
                    FileManager.default.isExecutableFile(atPath: dir.appendingPathComponent(binaryName).path)
                else { return nil }
                return dir
            }
        }

        func store(identity: FileIdentity, directory: URL) {
            lock.withLock {
                lastIdentity = identity
                lastDirectory = directory
            }
        }
    }

    private static let resolutionCache = ResolutionCache()

    private static func fileIdentity(of url: URL) -> FileIdentity? {
        var info = stat()
        guard stat(url.path, &info) == 0, info.st_mode & S_IFMT == S_IFREG else { return nil }
        return FileIdentity(
            path: url.path, device: info.st_dev, inode: info.st_ino, size: info.st_size,
            modified: info.st_mtimespec.tv_sec, modifiedNanoseconds: info.st_mtimespec.tv_nsec)
    }

    /// The host directory to share, resolved dynamically so long-running daemons
    /// pick up updated bundled `micropod-guest` binaries after upgrades (while
    /// caching unchanged files by device/inode/size/mtime); nil when no helper
    /// can be found.
    public static var hostDirectory: URL? {
        do {
            return try install(from: candidates())
        } catch {
            SecretSource.stderrLog("sandbox guest helper unavailable: \(error)")
            return nil
        }
    }

    /// Where to look, in order.
    static func candidates(environment: [String: String] = ProcessInfo.processInfo.environment) -> [URL] {
        var urls: [URL] = []
        if let path = environment["MICROPOD_GUEST_TOOL"], !path.isEmpty {
            urls.append(URL(fileURLWithPath: path))
        }
        if let exe = Bundle.main.executableURL?.resolvingSymlinksInPath() {
            let dir = exe.deletingLastPathComponent()
            urls.append(dir.appendingPathComponent(binaryName))
            urls.append(dir.deletingLastPathComponent().appendingPathComponent("Resources/\(binaryName)"))
        }
        urls.append(URL(fileURLWithPath: "/Applications/Micropod.app/Contents/Resources/\(binaryName)"))
        return urls
    }

    /// The first candidate that is an ELF binary, copied into a
    /// content-addressed cache directory; else the newest cached copy.
    static func install(from candidates: [URL], cache: URL = cacheRoot) throws -> URL? {
        let fm = FileManager.default
        let useCache = cache.standardizedFileURL == cacheRoot.standardizedFileURL
        for source in candidates {
            let identity = useCache ? fileIdentity(of: source) : nil
            if let identity, let cachedDir = resolutionCache.cached(for: identity) {
                return cachedDir
            }
            guard let data = try? Data(contentsOf: source), data.starts(with: [0x7F, 0x45, 0x4C, 0x46]) else {
                continue
            }
            let digest = SHA256.hash(data: data).prefix(8).map { String(format: "%02x", $0) }.joined()
            let dir = cache.appendingPathComponent(digest)
            if fm.isExecutableFile(atPath: dir.appendingPathComponent(binaryName).path) {
                if let identity { resolutionCache.store(identity: identity, directory: dir) }
                return dir
            }
            // Staged, then renamed into place: concurrent installers race
            // harmlessly (the loser's rename fails and the winner's copy stays).
            try fm.createDirectory(at: cache, withIntermediateDirectories: true)
            let staging = cache.appendingPathComponent(".staging-\(getpid())-\(UUID().uuidString)")
            try fm.createDirectory(at: staging, withIntermediateDirectories: false)
            let staged = staging.appendingPathComponent(binaryName)
            guard fm.createFile(atPath: staged.path, contents: data, attributes: [.posixPermissions: 0o755]) else {
                try? fm.removeItem(at: staging)
                continue
            }
            if Darwin.rename(staging.path, dir.path) != 0 { try? fm.removeItem(at: staging) }
            if fm.isExecutableFile(atPath: dir.appendingPathComponent(binaryName).path) {
                if let identity { resolutionCache.store(identity: identity, directory: dir) }
                return dir
            }
        }
        let cached =
            (try? fm.contentsOfDirectory(at: cache, includingPropertiesForKeys: [.contentModificationDateKey]))?
            .filter {
                !$0.lastPathComponent.hasPrefix(".")
                    && fm.isExecutableFile(atPath: $0.appendingPathComponent(binaryName).path)
            }
            .sorted {
                let a =
                    (try? $0.resourceValues(forKeys: [.contentModificationDateKey]).contentModificationDate)
                    ?? .distantPast
                let b =
                    (try? $1.resourceValues(forKeys: [.contentModificationDateKey]).contentModificationDate)
                    ?? .distantPast
                return a > b
            }
        return cached?.first
    }
}
