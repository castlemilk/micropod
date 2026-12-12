import CryptoKit
import Darwin
import Foundation

/// What keeps a move of the runtime data safe while it runs, and lets an
/// interrupted one finish: the locks held for the whole move, the check of a
/// copy before anything points at it, and the journal of each tree's step.
extension StorageLocation {
    // MARK: - Locks

    /// Locks held from before the first copy until the last link is in place.
    /// Closing a descriptor releases its `flock`, so releasing is closing.
    public final class RelocationHold: @unchecked Sendable {
        private var descriptors: [Int32] = []
        private var notes: [String] = []
        private let lock = NSLock()

        init() {}
        deinit { release() }

        /// Takes a lock on `path`, exclusive unless `shared`, creating the file
        /// (mode 0600) and its directory when missing. False when another
        /// process holds a lock that conflicts.
        func take(_ path: String, shared: Bool = false) throws -> Bool {
            try FileManager.default.createDirectory(
                atPath: (path as NSString).deletingLastPathComponent, withIntermediateDirectories: true)
            let fd = open(path, O_RDWR | O_CREAT | O_CLOEXEC, 0o600)
            guard fd >= 0 else {
                throw MicropodError.message("opening \(path): \(String(cString: strerror(errno)))")
            }
            while flock(fd, (shared ? LOCK_SH : LOCK_EX) | LOCK_NB) != 0 {
                if errno == EINTR { continue }
                close(fd)
                return false
            }
            lock.withLock { descriptors.append(fd) }
            return true
        }

        /// Records what holds the lock, for a refused move to name. Removed on release.
        func note(_ purpose: String, in directory: URL) {
            try? FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            let file = directory.appendingPathComponent("\(getpid())-\(UUID().uuidString)").path
            if FileManager.default.createFile(atPath: file, contents: Data(purpose.utf8)) {
                lock.withLock { notes.append(file) }
            }
        }

        public func release() {
            lock.withLock {
                for file in notes { _ = unlink(file) }
                notes = []
                for fd in descriptors.reversed() { close(fd) }
                descriptors = []
            }
        }
    }

    /// Where writers record what they are doing while they hold the
    /// relocation lock shared.
    static func writersDirectory(_ paths: Paths) -> URL {
        paths.micropodHome.appendingPathComponent("storage-writers")
    }

    /// Held by a writer of the machine's tree (install, disk grow, a payload
    /// update or activation, a machine.json change) for its whole run: the
    /// relocation lock, shared. A move takes that lock exclusively, so a move
    /// refuses while any writer runs, and a writer refuses while a move runs.
    /// `purpose` names the writer in a refused move's message.
    public static func holdForWriting(_ paths: Paths, purpose: String) throws -> RelocationHold {
        let hold = RelocationHold()
        guard try hold.take(relocationLock(paths).path, shared: true) else {
            throw MicropodError.message(relocationInProgressMessage)
        }
        hold.note(purpose, in: writersDirectory(paths))
        return hold
    }

    /// What live writers recorded they are doing: the purposes of processes
    /// still running.
    static func runningWriters(_ paths: Paths) -> [String] {
        let directory = writersDirectory(paths)
        let names = (try? FileManager.default.contentsOfDirectory(atPath: directory.path)) ?? []
        var purposes: [String] = []
        for name in names {
            guard let pid = Int32(name.split(separator: "-").first ?? ""), pid > 0,
                kill(pid, 0) == 0 || errno == EPERM,
                let data = FileManager.default.contents(atPath: directory.appendingPathComponent(name).path)
            else { continue }
            purposes.append(String(decoding: data, as: UTF8.self))
        }
        return Array(Set(purposes)).sorted()
    }

    /// The lock a move holds for its whole run. Clients that would start the
    /// hvf machine check it and refuse with a clear message.
    public static func relocationLock(_ paths: Paths) -> URL {
        paths.micropodHome.appendingPathComponent("storage-relocation.lock")
    }

    /// True while `storage set`, `reset` or `relink` is moving the data.
    public static func relocationInProgress(paths: Paths = Paths()) -> Bool {
        lockHeld(relocationLock(paths).path)
    }

    public static let relocationInProgressMessage =
        "unavailable: Micropod's runtime data is being moved (`micropod storage set` or `reset`); "
        + "the hvf machine can start when the move finishes"

    static func lockHeld(_ path: String) -> Bool {
        let fd = open(path, O_RDONLY | O_CLOEXEC)
        guard fd >= 0 else { return false }
        defer { close(fd) }
        while true {
            if flock(fd, LOCK_SH | LOCK_NB) == 0 {
                flock(fd, LOCK_UN)
                return false
            }
            if errno == EINTR { continue }
            return errno == EWOULDBLOCK
        }
    }

    static func supervisorLock(_ hvf: URL) -> String {
        hvf.appendingPathComponent("run/supervisor.lock").path
    }

    /// Takes the relocation lock, then the hvf machine's supervisor lock
    /// (`machine serve` runs only while it holds that lock, so no supervisor
    /// can start until the hold is released). The supervisor lock is taken
    /// through a moved `hvf` link. Throws when the machine runs or another
    /// move runs.
    public static func holdForRelocation(_ paths: Paths) throws -> RelocationHold {
        let hold = RelocationHold()
        guard try hold.take(relocationLock(paths).path) else {
            // Exclusive: another move. Shared: writers of the machine's tree.
            if relocationInProgress(paths: paths) {
                throw MicropodError.message("another `micropod storage` move is running; retry when it finishes")
            }
            let writers = runningWriters(paths)
            let what = writers.isEmpty ? "a change to Micropod's runtime data" : writers.joined(separator: ", ")
            throw MicropodError.message(
                "\(what) is running and writes Micropod's runtime data: retry the move when it finishes")
        }
        // A tree without `run` has never hosted a machine: no supervisor can
        // start on it (its assets are missing), and the relocation lock
        // refuses clients. Taking the lock there would create `run`.
        let hvf = paths.micropodHome.appendingPathComponent("hvf")
        if FileManager.default.fileExists(atPath: hvf.appendingPathComponent("run").path) {
            guard try hold.take(supervisorLock(hvf)) else {
                hold.release()
                throw MicropodError.message(hvfRunningMessage)
            }
        }
        return hold
    }

    static let hvfRunningMessage =
        "the hvf machine is running and holds its disk images open: stop it first with "
        + "`micropod machine stop` (running containers stop), then retry"

    // MARK: - Checking a copy

    /// Checks that `copy` holds what `source` holds: the same entries with
    /// the same type, permission bits, file flags, size, modification time
    /// (files and directories), link target and extended attributes, and
    /// for each regular file the same SHA-256 of its contents (holes read
    /// as zeros). Entries `TreeCopy` skips (sockets, FIFOs, devices) are
    /// left out. Throws at the first difference.
    public static func verifyCopy(
        of source: URL, at copy: URL, progress: ((_ hashed: Int64) -> Void)? = nil
    ) throws {
        var meter = HashMeter(report: progress)
        try verifyEntry(source.path, copy.path, &meter)
    }

    /// The bytes a check hashes: every regular file's length on both sides.
    /// Holes count, because they are read (as zeros): the HVF machine's 128
    /// and 96 GiB disk images cost their full length whatever they hold.
    public static func bytesToVerify(_ source: URL) -> Int64 {
        var total: Int64 = 0
        var pending = [source.path]
        while let path = pending.popLast() {
            var info = stat()
            guard lstat(path, &info) == 0 else { continue }
            switch info.st_mode & S_IFMT {
            case S_IFREG: total += Int64(info.st_size)
            case S_IFDIR:
                for name in (try? FileManager.default.contentsOfDirectory(atPath: path)) ?? [] {
                    pending.append(path + "/" + name)
                }
            default: break
            }
        }
        return total * 2
    }

    /// Counts hashed bytes and reports every `step` of them.
    struct HashMeter {
        static let step: Int64 = 8 << 30
        var report: ((Int64) -> Void)?
        var hashed: Int64 = 0
        var next: Int64 = HashMeter.step

        mutating func add(_ bytes: Int) {
            hashed += Int64(bytes)
            if hashed >= next {
                report?(hashed)
                next = hashed + Self.step
            }
        }
    }

    private static func verifyEntry(_ source: String, _ copy: String, _ meter: inout HashMeter) throws {
        var a = stat()
        var b = stat()
        guard lstat(source, &a) == 0 else { throw mismatch(source, "cannot be read") }
        guard lstat(copy, &b) == 0 else { throw mismatch(source, "is missing from the copy") }
        let type = a.st_mode & S_IFMT
        guard type == b.st_mode & S_IFMT else { throw mismatch(source, "has another type in the copy") }
        guard a.st_mode & 0o7777 == b.st_mode & 0o7777, a.st_flags == b.st_flags else {
            throw mismatch(source, "has other permissions or flags in the copy")
        }
        guard try extendedAttributes(source) == extendedAttributes(copy) else {
            throw mismatch(source, "has other extended attributes in the copy")
        }
        switch type {
        case S_IFDIR:
            let fm = FileManager.default
            let names = try fm.contentsOfDirectory(atPath: source).filter { copied(source + "/" + $0) }.sorted()
            let copiedNames = try fm.contentsOfDirectory(atPath: copy).sorted()
            guard names == copiedNames else { throw mismatch(source, "lists other entries in the copy") }
            for name in names { try verifyEntry(source + "/" + name, copy + "/" + name, &meter) }
            guard a.st_mtimespec.tv_sec == b.st_mtimespec.tv_sec else {
                throw mismatch(source, "has another modification time in the copy")
            }
        case S_IFREG:
            guard a.st_size == b.st_size, a.st_mtimespec.tv_sec == b.st_mtimespec.tv_sec else {
                throw mismatch(source, "has another size or modification time in the copy")
            }
            guard try digest(source, &meter) == digest(copy, &meter) else {
                throw mismatch(source, "has other contents in the copy")
            }
        case S_IFLNK:
            let fm = FileManager.default
            guard try fm.destinationOfSymbolicLink(atPath: source) == fm.destinationOfSymbolicLink(atPath: copy) else {
                throw mismatch(source, "links elsewhere in the copy")
            }
        default:
            break
        }
    }

    /// Whether `TreeCopy` copies the entry at `path`: directories, regular
    /// files and symbolic links.
    private static func copied(_ path: String) -> Bool {
        var info = stat()
        guard lstat(path, &info) == 0 else { return true }
        let type = info.st_mode & S_IFMT
        return type == S_IFDIR || type == S_IFREG || type == S_IFLNK
    }

    private static let zeroChunkSize = 256 << 10
    private static let zeroBuf = Data(count: zeroChunkSize)

    /// Computes the SHA-256 of `path` using `SEEK_DATA`/`SEEK_HOLE` so sparse
    /// disk images (e.g. 100 GiB `caches.ext4` with 2 GiB allocated) stream
    /// zero buffers in memory across APFS holes instead of reading gigabytes of
    /// zeroes from disk. Produces the exact same SHA-256 as reading sequentially.
    private static func digest(_ path: String, _ meter: inout HashMeter) throws -> Data {
        let fd = Darwin.open(path, O_RDONLY | O_CLOEXEC)
        guard fd >= 0 else {
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
        }
        defer { Darwin.close(fd) }
        var st = stat()
        guard fstat(fd, &st) == 0 else {
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
        }
        let fileSize = st.st_size
        var hash = SHA256()
        if fileSize == 0 {
            return Data(hash.finalize())
        }
        let chunkSize = Int(min(Int64(4 << 20), max(1, fileSize)))
        let buf = UnsafeMutableRawBufferPointer.allocate(byteCount: chunkSize, alignment: 64)
        defer { buf.deallocate() }
        let zeroChunkSize = Self.zeroChunkSize
        let zeroBuf = Self.zeroBuf
        var offset: off_t = 0
        while offset < fileSize {
            let dataStart = lseek(fd, offset, SEEK_DATA)
            if dataStart < 0 {
                if errno == ENXIO {
                    // Remainder of file is a sparse hole.
                    var holeRem = fileSize - offset
                    while holeRem > 0 {
                        let n = Int(min(holeRem, off_t(zeroChunkSize)))
                        zeroBuf.withUnsafeBytes {
                            hash.update(bufferPointer: UnsafeRawBufferPointer(rebasing: $0[0..<n]))
                        }
                        meter.add(n)
                        holeRem -= off_t(n)
                    }
                    break
                }
                // Filesystem does not support SEEK_DATA; fall back to sequential read.
                if lseek(fd, offset, SEEK_SET) < 0 {
                    throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
                }
                while offset < fileSize {
                    let n = Darwin.read(fd, buf.baseAddress!, chunkSize)
                    if n < 0 {
                        if errno == EINTR { continue }
                        throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
                    }
                    if n == 0 { break }
                    hash.update(bufferPointer: UnsafeRawBufferPointer(start: buf.baseAddress!, count: n))
                    meter.add(n)
                    offset += off_t(n)
                }
                break
            }
            if dataStart > offset {
                var holeRem = dataStart - offset
                while holeRem > 0 {
                    let n = Int(min(holeRem, off_t(zeroChunkSize)))
                    zeroBuf.withUnsafeBytes { hash.update(bufferPointer: UnsafeRawBufferPointer(rebasing: $0[0..<n])) }
                    meter.add(n)
                    holeRem -= off_t(n)
                }
                offset = dataStart
            }
            let holeStart = lseek(fd, offset, SEEK_HOLE)
            let dataEnd = (holeStart > offset) ? min(holeStart, fileSize) : fileSize
            if lseek(fd, offset, SEEK_SET) < 0 {
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
            }
            while offset < dataEnd {
                let want = Int(min(dataEnd - offset, off_t(chunkSize)))
                let n = Darwin.read(fd, buf.baseAddress!, want)
                if n < 0 {
                    if errno == EINTR { continue }
                    throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
                }
                if n == 0 { break }
                hash.update(bufferPointer: UnsafeRawBufferPointer(start: buf.baseAddress!, count: n))
                meter.add(n)
                offset += off_t(n)
            }
        }
        return Data(hash.finalize())
    }

    // MARK: - Removing a staging tree

    /// A tree a move made, which it may delete. Each names its tree and,
    /// where it applies, the move's root: the path is derived from the
    /// layout (`Paths.trees(under:)`), never passed in.
    public enum MoveScratch: Sendable, Equatable {
        /// `<target parent>/.<tree>.copying`, a copy being made for `set`.
        case copyStaging(tree: String, root: URL)
        /// `<default parent>/.<tree>.reset-staging`, a copy being made for `reset`.
        case resetStaging(tree: String)
        /// `<root>/…/<tree>`, a placed copy that no longer matches its source.
        case placedCopy(tree: String, root: URL)
        /// `<default>.pre-relocate`, the original a finished move kept aside.
        /// Removed only under `removeOldData`'s rule (`asideRemovalRefusal`).
        case movedAside(tree: String)
    }

    /// Where `scratch` lives, from the layout.
    static func location(of scratch: MoveScratch, paths: Paths) throws -> URL {
        func tree(_ name: String, under root: URL) throws -> (source: URL, target: URL) {
            guard let entry = paths.trees(under: root).first(where: { $0.name == name }) else {
                throw MicropodError.message("no data tree named \(name)")
            }
            return (entry.source, entry.target)
        }
        switch scratch {
        case .copyStaging(let name, let root):
            let target = try tree(name, under: root.standardizedFileURL).target
            return target.deletingLastPathComponent().appendingPathComponent(".\(target.lastPathComponent).copying")
        case .resetStaging(let name):
            let source = try tree(name, under: paths.home).source
            return source.deletingLastPathComponent().appendingPathComponent(
                ".\(source.lastPathComponent).reset-staging")
        case .placedCopy(let name, let root):
            return try tree(name, under: root.standardizedFileURL).target
        case .movedAside(let name):
            return URL(fileURLWithPath: try tree(name, under: paths.home).source.path + oldDataSuffix)
        }
    }

    /// Deletes `scratch`, at the path the layout gives it. Refused, on top
    /// of that: `/`, the home directory and its parents, `~/.micropod`, a
    /// default path of the data (the live tree) and its `.pre-relocate`,
    /// anything a default path links to, and a root that is a link.
    ///
    /// `TreeCopy` gives each copied directory its source's mode, and the HVF
    /// machine's tree has read-only ones (`versions/<v>`, `tools`: 0555),
    /// which `FileManager.removeItem` cannot empty. The walk works on
    /// descriptors: each directory is opened with `O_NOFOLLOW|O_DIRECTORY`,
    /// made writable with `fchmod`, and emptied with `unlinkat`, so a
    /// directory swapped for a link during the walk is removed as a link and
    /// never followed, and a directory on another device (a mount inside the
    /// tree) is refused rather than entered. User immutable and append flags
    /// a copied file carries are cleared. A missing tree is already removed.
    public static func removeTree(_ scratch: MoveScratch, paths: Paths) throws {
        let path = try location(of: scratch, paths: paths).standardizedFileURL.path
        if case .movedAside(let name) = scratch {
            // Its own rule: a finished move whose data is in place.
            if let refusal = asideRemovalRefusal(name, paths: paths) { throw MicropodError.message(refusal) }
            if let refusal = liveDataRefusal(path, paths: paths, allowingAside: true) {
                throw MicropodError.message(refusal)
            }
        } else if let refusal = liveDataRefusal(path, paths: paths) {
            throw MicropodError.message(refusal)
        }
        try removeTree(at: path)
    }

    /// Why `path` must not be removed, or nil.
    static func liveDataRefusal(_ path: String, paths: Paths, allowingAside: Bool = false) -> String? {
        let home = paths.home.standardizedFileURL.path
        var protected = ["/", paths.micropodHome.standardizedFileURL.path]
        protected += paths.trees(under: paths.home).flatMap { _, source, _ in
            [source.standardizedFileURL.path] + (allowingAside ? [] : [source.path + oldDataSuffix])
        }
        let linked = paths.trees(under: paths.home).compactMap { _, source, _ in
            (try? FileManager.default.destinationOfSymbolicLink(atPath: source.path)).map {
                URL(fileURLWithPath: $0, relativeTo: source.deletingLastPathComponent()).standardizedFileURL.path
            }
        }
        if protected.contains(path) || linked.contains(path) || path == home || home.hasPrefix(path + "/") {
            return "refusing to remove \(path): it holds live data"
        }
        return nil
    }

    /// The walk, for a root the caller has vetted. `beforeEntering` runs just
    /// before each directory below the root is opened (tests swap it for a
    /// link); `device` reports a directory's device (tests fake a mount).
    static func removeTree(
        at path: String, beforeEntering: ((String) -> Void)? = nil,
        device: ((String, dev_t) -> dev_t)? = nil
    ) throws {
        let parent = (path as NSString).deletingLastPathComponent
        let name = (path as NSString).lastPathComponent
        let parentFD = open(parent, O_RDONLY | O_DIRECTORY | O_CLOEXEC)
        guard parentFD >= 0 else {
            if errno == ENOENT { return }
            throw removal(path)
        }
        defer { close(parentFD) }
        var info = stat()
        guard fstatat(parentFD, name, &info, AT_SYMLINK_NOFOLLOW) == 0 else {
            if errno == ENOENT { return }
            throw removal(path)
        }
        guard info.st_mode & S_IFMT == S_IFDIR else {
            throw MicropodError.message("refusing to remove \(path): it is not a directory")
        }
        let walk = Walk(rootDevice: info.st_dev, beforeEntering: beforeEntering, device: device)
        try removeDirectory(name, in: parentFD, path: path, walk)
    }

    private struct Walk {
        let rootDevice: dev_t
        let beforeEntering: ((String) -> Void)?
        let device: ((String, dev_t) -> dev_t)?
    }

    private static func removeDirectory(_ name: String, in parentFD: Int32, path: String, _ walk: Walk) throws {
        let fd = openat(parentFD, name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
        guard fd >= 0 else {
            // Swapped for a link (ELOOP) or a file (ENOTDIR): remove that, never follow it.
            if errno == ELOOP || errno == ENOTDIR {
                guard unlinkat(parentFD, name, 0) == 0 || errno == ENOENT else { throw removal(path) }
                return
            }
            if errno == ENOENT { return }
            throw removal(path)
        }
        defer { close(fd) }
        var info = stat()
        guard fstat(fd, &info) == 0 else { throw removal(path) }
        // A mount inside the tree is someone else's data: never empty it.
        guard (walk.device?(path, info.st_dev) ?? info.st_dev) == walk.rootDevice else {
            throw MicropodError.message("refusing to remove \(path): it is on another volume")
        }
        if info.st_flags & UInt32(UF_IMMUTABLE | UF_APPEND) != 0 {
            _ = fchflags(fd, info.st_flags & ~UInt32(UF_IMMUTABLE | UF_APPEND))
        }
        if info.st_mode & 0o700 != 0o700, fchmod(fd, (info.st_mode & 0o7777) | 0o700) != 0 {
            throw removal(path)
        }
        for child in try entries(of: fd, path: path) {
            let childPath = path + "/" + child
            var entry = stat()
            guard fstatat(fd, child, &entry, AT_SYMLINK_NOFOLLOW) == 0 else {
                if errno == ENOENT { continue }
                throw removal(childPath)
            }
            if entry.st_mode & S_IFMT == S_IFDIR {
                walk.beforeEntering?(childPath)
                try removeDirectory(child, in: fd, path: childPath, walk)
            } else {
                try removeFile(child, in: fd, path: childPath, flags: entry.st_flags, mode: entry.st_mode)
            }
        }
        guard unlinkat(parentFD, name, AT_REMOVEDIR) == 0 || errno == ENOENT else { throw removal(path) }
    }

    private static func removeFile(_ name: String, in fd: Int32, path: String, flags: UInt32, mode: mode_t) throws {
        if unlinkat(fd, name, 0) == 0 || errno == ENOENT { return }
        let failure = errno
        // A copied file may carry the user immutable or append flag.
        guard failure == EPERM, flags & UInt32(UF_IMMUTABLE | UF_APPEND) != 0, mode & S_IFMT == S_IFREG else {
            errno = failure
            throw removal(path)
        }
        let file = openat(fd, name, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC)
        guard file >= 0 else { throw removal(path) }
        _ = fchflags(file, flags & ~UInt32(UF_IMMUTABLE | UF_APPEND))
        close(file)
        guard unlinkat(fd, name, 0) == 0 || errno == ENOENT else { throw removal(path) }
    }

    /// The names in the directory open at `fd`, read through a duplicate.
    private static func entries(of fd: Int32, path: String) throws -> [String] {
        let copy = dup(fd)
        guard copy >= 0, let directory = fdopendir(copy) else {
            if copy >= 0 { close(copy) }
            throw removal(path)
        }
        defer { closedir(directory) }
        var names: [String] = []
        while let entry = readdir(directory) {
            let name = withUnsafePointer(to: entry.pointee.d_name) {
                String(cString: UnsafeRawPointer($0).assumingMemoryBound(to: CChar.self))
            }
            if name != "." && name != ".." { names.append(name) }
        }
        return names
    }

    private static func removal(_ path: String) -> MicropodError {
        .message("removing \(path): \(String(cString: strerror(errno)))")
    }

    private static func extendedAttributes(_ path: String) throws -> [String: Data] {
        let size = listxattr(path, nil, 0, XATTR_NOFOLLOW)
        guard size > 0 else { return [:] }
        var names = [CChar](repeating: 0, count: size)
        guard listxattr(path, &names, size, XATTR_NOFOLLOW) == size else { return [:] }
        var result: [String: Data] = [:]
        for part in names.split(separator: 0) {
            let name = String(decoding: part.map { UInt8(bitPattern: $0) }, as: UTF8.self)
            let length = getxattr(path, name, nil, 0, 0, XATTR_NOFOLLOW)
            guard length >= 0 else { continue }
            var value = Data(count: length)
            _ = value.withUnsafeMutableBytes { getxattr(path, name, $0.baseAddress, length, 0, XATTR_NOFOLLOW) }
            result[name] = value
        }
        return result
    }

    private static func mismatch(_ path: String, _ what: String) -> MicropodError {
        .message("the copy does not match: \(path) \(what)")
    }

    // MARK: - Journal

    /// What a move has done to each tree, so a move cut short (a crash, a
    /// kill, a full disk) can finish where it stopped. Removed when the move
    /// completes.
    struct MoveJournal: Codable, Equatable {
        enum Phase: String, Codable {
            /// A verified copy is being renamed into place as the target. A
            /// run cut short here checks the target again: it is kept when it
            /// verifies, and removed and copied again when it does not.
            case placing
            /// The target holds a verified copy, or was created empty.
            case copied
            /// The source was moved aside to `<default>.pre-relocate`.
            case aside
            /// A link to an earlier location was removed.
            case unlinked
            /// The default path links to the target.
            case linked
        }

        var root: String
        var migrate: Bool
        var phases: [String: Phase] = [:]
        /// For a tree moved from an earlier location: that location, recorded
        /// before the link to it is dropped. A run cut short right after the
        /// drop still knows where the complete data is.
        var unlinking: [String: String]?
        /// Every tree reached its link. A finished journal is kept as the
        /// record `removeOldData` needs; a new move starts a fresh one.
        var finished: Bool?
        /// `storage reset` ran while this move was unfinished: it is over and
        /// is never resumed.
        var abandoned: Bool?
    }

    static func journalURL(_ paths: Paths) -> URL {
        paths.micropodHome.appendingPathComponent("storage-move.json")
    }

    static func loadJournal(_ paths: Paths) -> MoveJournal? {
        guard let data = try? Data(contentsOf: journalURL(paths)) else { return nil }
        return try? JSONDecoder().decode(MoveJournal.self, from: data)
    }

    static func saveJournal(_ journal: MoveJournal, _ paths: Paths) throws {
        try FileManager.default.createDirectory(at: paths.micropodHome, withIntermediateDirectories: true)
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        try encoder.encode(journal).write(to: journalURL(paths), options: .atomic)
    }

    static func isMissingOrEmptyDirectory(_ url: URL) -> Bool {
        var info = stat()
        guard lstat(url.path, &info) == 0 else { return errno == ENOENT }
        guard info.st_mode & S_IFMT == S_IFDIR else { return false }
        return (try? FileManager.default.contentsOfDirectory(atPath: url.path))?.isEmpty ?? false
    }
}
