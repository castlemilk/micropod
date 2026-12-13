import Darwin
import Foundation

/// Narrow injectable seam for per-file APFS cloning and bounded metadata-preserving
/// fallback copying, allowing deterministic tests to verify zero fallback I/O on
/// clone success and exact fallback behavior on forced clone failure.
public struct SharedFileCopyDriver: Sendable {
    public let cloneFile: @Sendable (URL, URL) -> Bool
    public let fallbackCopy: @Sendable (URL, URL) throws -> Void

    public init(
        cloneFile: @escaping @Sendable (URL, URL) -> Bool,
        fallbackCopy: @escaping @Sendable (URL, URL) throws -> Void
    ) {
        self.cloneFile = cloneFile
        self.fallbackCopy = fallbackCopy
    }

    public static let system = SharedFileCopyDriver(
        cloneFile: { src, dst in
            var ok = false
            src.withUnsafeFileSystemRepresentation { srcPath in
                dst.withUnsafeFileSystemRepresentation { dstPath in
                    guard let srcPath, let dstPath else { return }
                    ok = clonefile(srcPath, dstPath, 0) == 0
                }
            }
            return ok
        },
        fallbackCopy: { src, dst in
            try boundedMetadataPreservingCopy(from: src, to: dst)
        }
    )
}

/// A single per-container clone of a shared source tree, built on APFS
/// `clonefile` for cheap CoW copies of regular files. The container
/// sees a normal directory that the runtime binds into it; writes from
/// inside the container land in the view and can be synced back to the
/// source on demand.
public final class SharedView: @unchecked Sendable {
    public let id: ViewID
    public let source: URL
    public let root: URL
    public let createdAt: Date

    public init(id: ViewID, source: URL, root: URL, createdAt: Date = Date()) {
        self.id = id
        self.source = source
        self.root = root
        self.createdAt = createdAt
    }

    /// Build a new view: try APFS directory clone first (one syscall, CoW
    /// entire tree), falling back to per-file clonefile. Respects
    /// `.dockerignore` / `.syncignore` in the source root.
    public static func build(source: URL, root: URL) throws {
        try build(source: source, root: root, driver: .system)
    }

    public static func build(source: URL, root: URL, driver: SharedFileCopyDriver) throws {
        let ignores = loadIgnorePatterns(from: source)
        // Fast path: whole-directory clone (APFS, same volume) — O(1).
        if tryCloneDirectory(from: source, to: root, ignores: ignores) {
            return
        }
        let parent = root.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true)
        let staging = parent.appendingPathComponent(".sharedview-staging-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: staging, withIntermediateDirectories: true)
        var promoted = false
        defer {
            if !promoted {
                try? FileManager.default.removeItem(at: staging)
            }
        }
        guard
            let enumerator = FileManager.default.enumerator(
                at: source,
                includingPropertiesForKeys: [.isRegularFileKey, .isDirectoryKey, .isSymbolicLinkKey],
                options: [],
                errorHandler: { _, _ in true })
        else {
            throw SharedFSError.sourceUnreadable(source)
        }
        for case let url as URL in enumerator {
            let values = try url.resourceValues(forKeys: [
                .isRegularFileKey, .isDirectoryKey, .isSymbolicLinkKey,
            ])
            let relative = relativePath(from: source, to: url)
            if isIgnored(relative, patterns: ignores) { continue }
            let target = staging.appendingPathComponent(relative)
            if values.isSymbolicLink == true {
                try FileManager.default.createDirectory(
                    at: target.deletingLastPathComponent(), withIntermediateDirectories: true)
                let linkDest = try FileManager.default.destinationOfSymbolicLink(atPath: url.path)
                try FileManager.default.createSymbolicLink(atPath: target.path, withDestinationPath: linkDest)
            } else if values.isDirectory == true {
                try FileManager.default.createDirectory(
                    at: target, withIntermediateDirectories: true)
            } else if values.isRegularFile == true {
                try cloneOrCopy(from: url, to: target, driver: driver)
            }
        }
        if FileManager.default.fileExists(atPath: root.path) {
            try FileManager.default.removeItem(at: root)
        }
        try FileManager.default.moveItem(at: staging, to: root)
        promoted = true
    }

    private static func tryCloneDirectory(from src: URL, to dst: URL, ignores: [String]) -> Bool {
        // Ignore handling requires per-file filtering, so skip fast path when
        // ignores are present. Also skip if src and dst are on different volumes.
        guard ignores.isEmpty else { return false }
        // Ensure parent exists and dst does not.
        try? FileManager.default.createDirectory(
            at: dst.deletingLastPathComponent(), withIntermediateDirectories: true)
        if FileManager.default.fileExists(atPath: dst.path) {
            try? FileManager.default.removeItem(at: dst)
        }
        var success = false
        src.withUnsafeFileSystemRepresentation { srcPtr in
            dst.withUnsafeFileSystemRepresentation { dstPtr in
                guard let s = srcPtr, let d = dstPtr else { return }
                success = clonefile(s, d, 0) == 0
            }
        }
        return success
    }

    private static func loadIgnorePatterns(from root: URL) -> [String] {
        for name in [".dockerignore", ".syncignore"] {
            let url = root.appendingPathComponent(name)
            if let data = try? Data(contentsOf: url),
                let text = String(data: data, encoding: .utf8)
            {
                return
                    text.components(separatedBy: .newlines)
                    .map { $0.trimmingCharacters(in: .whitespaces) }
                    .filter { !$0.isEmpty && !$0.hasPrefix("#") }
            }
        }
        return []
    }

    private static func isIgnored(_ relative: String, patterns: [String]) -> Bool {
        for pattern in patterns {
            // Simple glob via fnmatch(3) — handles *, ?, [abc], ** via FNM_PATHNAME.
            if fnmatch(pattern, relative, FNM_PATHNAME) == 0 { return true }
            // Also match basename for patterns without slash (like .git).
            if !pattern.contains("/"),
                fnmatch(pattern, (relative as NSString).lastPathComponent, 0) == 0
            {
                return true
            }
        }
        return false
    }

    /// Reverse `build` — copy every changed/new file in the view back into
    /// the source. Returns the list of files that were written (caller can
    /// decide on conflict policy).
    public static func syncToSource(view root: URL, source: URL) throws -> [URL] {
        var changed: [URL] = []
        guard
            let enumerator = FileManager.default.enumerator(
                at: root,
                includingPropertiesForKeys: [.isRegularFileKey, .isDirectoryKey],
                options: [],
                errorHandler: { _, _ in true })
        else { return [] }
        for case let url as URL in enumerator {
            let values = try url.resourceValues(forKeys: [.isRegularFileKey])
            guard values.isRegularFile == true else { continue }
            let relative = relativePath(from: root, to: url)
            let target = source.appendingPathComponent(relative)
            if !FileManager.default.fileExists(atPath: target.path) {
                try cloneOrCopy(from: url, to: target, driver: .system)
                changed.append(target)
                continue
            }
            if try !filesEqual(url, target) {
                try cloneOrCopy(from: url, to: target, driver: .system)
                changed.append(target)
            }
        }
        return changed
    }

    /// Recursively delete the view (cheap — no per-chunk unlinking).
    public func destroy() throws {
        if FileManager.default.fileExists(atPath: root.path) {
            try FileManager.default.removeItem(at: root)
        }
    }

    /// Total bytes of all regular files in the view (no symlink following).
    public func size() -> UInt64 {
        var total: UInt64 = 0
        guard
            let enumerator = FileManager.default.enumerator(
                at: root, includingPropertiesForKeys: [.fileSizeKey, .isRegularFileKey],
                options: .skipsHiddenFiles)
        else { return 0 }
        for case let url as URL in enumerator {
            if let size = (try? url.resourceValues(forKeys: [.fileSizeKey]))?.fileSize {
                total += UInt64(size)
            }
        }
        return total
    }
}

/// Stable identifier for a view (used as the JSON `id`).
public struct ViewID: Hashable, Codable, Sendable, CustomStringConvertible {
    public let value: String

    public init(_ raw: String) { self.value = raw }

    public static func generate() -> ViewID {
        ViewID(String(UUID().uuidString.prefix(12)))
    }

    public var description: String { value }
}

func relativePath(from root: URL, to file: URL) -> String {
    let rootComponents = root.standardizedFileURL.pathComponents
    let fileComponents = file.standardizedFileURL.pathComponents
    if fileComponents.count >= rootComponents.count,
        Array(fileComponents.prefix(rootComponents.count)) == rootComponents
    {
        return fileComponents[rootComponents.count...].joined(separator: "/")
    }
    return file.lastPathComponent
}

func cloneOrCopy(
    from src: URL, to dst: URL, driver: SharedFileCopyDriver = .system, durable: Bool = false
) throws {
    let parent = dst.deletingLastPathComponent()
    try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true)
    // Prefer clonefile (APFS CoW) when available — O(1), preserves permissions,
    // timestamps, and extended attributes without reading file bytes.
    if !FileManager.default.fileExists(atPath: dst.path) {
        if driver.cloneFile(src, dst) {
            if durable { syncFileOrDirectory(parent) }
            return
        }
    } else {
        // When replacing an existing file, stage the clone beside dst so an
        // error never leaves dst missing or partially overwritten.
        let staged = parent.appendingPathComponent(".\(dst.lastPathComponent).clone-\(UUID().uuidString)")
        if driver.cloneFile(src, staged) {
            if rename(staged.path, dst.path) == 0 {
                if durable { syncFileOrDirectory(parent) }
                return
            }
            let err = errno
            try? FileManager.default.removeItem(at: staged)
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(err))
        }
        try? FileManager.default.removeItem(at: staged)
    }
    // Actual clone failure (e.g. cross-volume or non-APFS): bounded copy
    // preserving POSIX mode, timestamps, and xattrs, promoted atomically.
    if durable {
        try boundedMetadataPreservingCopy(from: src, to: dst, durable: true)
    } else {
        try driver.fallbackCopy(src, dst)
    }
}

/// Bounded streaming file copy into a sibling temporary file with atomic
/// rename, preserving POSIX permissions, modification/access timestamps, and
/// extended attributes without loading the entire file into memory.
func boundedMetadataPreservingCopy(from src: URL, to dst: URL, durable: Bool = false) throws {
    let parent = dst.deletingLastPathComponent()
    try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true)
    let srcFD = Darwin.open(src.path, O_RDONLY | O_CLOEXEC)
    guard srcFD >= 0 else {
        throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
    }
    defer { Darwin.close(srcFD) }
    var st = stat()
    guard fstat(srcFD, &st) == 0 else {
        throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
    }
    let staged = parent.appendingPathComponent(".\(dst.lastPathComponent).copy-\(UUID().uuidString)")
    let mode = st.st_mode & 0o7777
    let dstFD = Darwin.open(staged.path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, mode | 0o600)
    guard dstFD >= 0 else {
        throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
    }
    var promoted = false
    defer {
        Darwin.close(dstFD)
        if !promoted {
            _ = unlink(staged.path)
        }
    }

    let chunkSize = min(256 << 10, max(1, Int(st.st_size)))
    let buffer = UnsafeMutableRawBufferPointer.allocate(byteCount: chunkSize, alignment: 64)
    defer { buffer.deallocate() }
    while true {
        let n = Darwin.read(srcFD, buffer.baseAddress!, chunkSize)
        if n < 0 {
            if errno == EINTR { continue }
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
        }
        if n == 0 { break }
        var written = 0
        while written < n {
            let w = Darwin.write(dstFD, buffer.baseAddress!.advanced(by: written), n - written)
            if w < 0 {
                if errno == EINTR { continue }
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
            }
            written += w
        }
    }

    copyExtendedAttributes(from: srcFD, to: dstFD)
    _ = fchmod(dstFD, mode)
    let times = [st.st_atimespec, st.st_mtimespec]
    _ = times.withUnsafeBufferPointer { futimens(dstFD, $0.baseAddress) }
    if durable {
        guard fcntl(dstFD, F_FULLFSYNC) == 0 || fsync(dstFD) == 0 else {
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
        }
    }

    guard rename(staged.path, dst.path) == 0 else {
        throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
    }
    if durable {
        syncFileOrDirectory(parent)
    }
    promoted = true
}

func syncFileOrDirectory(_ url: URL) {
    let fd = Darwin.open(url.path, O_RDONLY | O_CLOEXEC)
    guard fd >= 0 else { return }
    defer { Darwin.close(fd) }
    if fcntl(fd, F_FULLFSYNC) != 0 {
        _ = fsync(fd)
    }
}

private func copyExtendedAttributes(from srcFD: Int32, to dstFD: Int32) {
    let listSize = flistxattr(srcFD, nil, 0, 0)
    guard listSize > 0 else { return }
    var nameBuf = [CChar](repeating: 0, count: listSize)
    let actual = flistxattr(srcFD, &nameBuf, listSize, 0)
    guard actual > 0 else { return }
    var index = 0
    while index < actual {
        let end = nameBuf[index..<actual].firstIndex(of: 0) ?? actual
        if end > index {
            let attrName = String(decoding: nameBuf[index..<end].map { UInt8(bitPattern: $0) }, as: UTF8.self)
            let valSize = fgetxattr(srcFD, attrName, nil, 0, 0, 0)
            if valSize >= 0 {
                var valBuf = [UInt8](repeating: 0, count: valSize)
                let readSize = valBuf.withUnsafeMutableBytes { ptr in
                    fgetxattr(srcFD, attrName, ptr.baseAddress, valSize, 0, 0)
                }
                if readSize >= 0 {
                    _ = valBuf.withUnsafeBytes { ptr in
                        fsetxattr(dstFD, attrName, ptr.baseAddress, readSize, 0, 0)
                    }
                }
            }
        }
        index = end + 1
    }
}

private func filesEqual(_ a: URL, _ b: URL) throws -> Bool {
    let fdA = Darwin.open(a.path, O_RDONLY | O_CLOEXEC)
    guard fdA >= 0 else { throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno)) }
    defer { Darwin.close(fdA) }
    let fdB = Darwin.open(b.path, O_RDONLY | O_CLOEXEC)
    guard fdB >= 0 else { throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno)) }
    defer { Darwin.close(fdB) }
    var stA = stat()
    var stB = stat()
    guard fstat(fdA, &stA) == 0, fstat(fdB, &stB) == 0 else {
        throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
    }
    if stA.st_size != stB.st_size { return false }
    if stA.st_size == 0 { return true }
    let chunkSize = min(256 << 10, Int(stA.st_size))
    let bufA = UnsafeMutableRawBufferPointer.allocate(byteCount: chunkSize, alignment: 64)
    let bufB = UnsafeMutableRawBufferPointer.allocate(byteCount: chunkSize, alignment: 64)
    defer {
        bufA.deallocate()
        bufB.deallocate()
    }
    var remaining = stA.st_size
    while remaining > 0 {
        let want = Int(min(remaining, off_t(chunkSize)))
        let nA = readFull(fd: fdA, dst: bufA.baseAddress!, count: want)
        let nB = readFull(fd: fdB, dst: bufB.baseAddress!, count: want)
        if nA != nB { return false }
        if nA == 0 { break }
        if memcmp(bufA.baseAddress!, bufB.baseAddress!, nA) != 0 { return false }
        remaining -= off_t(nA)
    }
    return true
}

private func readFull(fd: Int32, dst: UnsafeMutableRawPointer, count: Int) -> Int {
    var total = 0
    while total < count {
        let n = Darwin.read(fd, dst.advanced(by: total), count - total)
        if n < 0 {
            if errno == EINTR { continue }
            return -1
        }
        if n == 0 { break }
        total += n
    }
    return total
}

/// `clonefile(2)` is a libc syscall on macOS. The Swift import is missing,
/// so we dlopen/dlsym it from `libc`. Marked `nonisolated(unsafe)` since the
/// underlying libc function is reentrant and thread-safe by contract. The
/// fallback returns `-1` so callers can always invoke it and fall back to
/// copying the file contents on error.
private nonisolated(unsafe) let clonefile:
    @convention(c) (UnsafePointer<CChar>?, UnsafePointer<CChar>?, UInt32) -> Int32 = {
        typealias CloneFn =
            @convention(c) (
                UnsafePointer<CChar>?, UnsafePointer<CChar>?, UInt32
            ) -> Int32
        guard let handle = dlopen(nil, RTLD_NOW),
            let sym = dlsym(handle, "clonefile")
        else {
            let fallback: CloneFn = { _, _, _ in -1 }
            return fallback
        }
        return unsafeBitCast(sym, to: CloneFn.self)
    }()

public enum SharedFSError: Error, Sendable {
    case sourceUnreadable(URL)
    case clonefileUnavailable
    case daemonUnavailable
    case invalidResponse(String)
}
