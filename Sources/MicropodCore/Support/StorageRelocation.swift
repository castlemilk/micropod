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
        private let lock = NSLock()

        init() {}
        deinit { release() }

        /// Takes an exclusive lock on `path`, creating the file (mode 0600)
        /// and its directory when missing. False when another process holds it.
        func take(_ path: String) throws -> Bool {
            try FileManager.default.createDirectory(
                atPath: (path as NSString).deletingLastPathComponent, withIntermediateDirectories: true)
            let fd = open(path, O_RDWR | O_CREAT | O_CLOEXEC, 0o600)
            guard fd >= 0 else {
                throw MicropodError.message("opening \(path): \(String(cString: strerror(errno)))")
            }
            while flock(fd, LOCK_EX | LOCK_NB) != 0 {
                if errno == EINTR { continue }
                close(fd)
                return false
            }
            lock.withLock { descriptors.append(fd) }
            return true
        }

        public func release() {
            lock.withLock {
                for fd in descriptors.reversed() { close(fd) }
                descriptors = []
            }
        }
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
            throw MicropodError.message("another `micropod storage` move is running; retry when it finishes")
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

    private static func digest(_ path: String, _ meter: inout HashMeter) throws -> Data {
        let file = try FileHandle(forReadingFrom: URL(fileURLWithPath: path))
        defer { try? file.close() }
        var hash = SHA256()
        while let chunk = try file.read(upToCount: 4 << 20), !chunk.isEmpty {
            hash.update(data: chunk)
            meter.add(chunk.count)
        }
        return Data(hash.finalize())
    }

    // MARK: - Removing a staging tree

    /// Deletes a tree a move made (a staging copy, or a placed copy that does
    /// not verify). `TreeCopy` gives each copied directory its source's mode,
    /// and the HVF machine's tree has read-only ones (`versions/<v>`,
    /// `tools`: 0555), which `FileManager.removeItem` cannot empty. This walks
    /// with `lstat`, never follows a link, makes directories (only) writable
    /// and searchable before emptying them, clears the user immutable and
    /// append flags a copied file may carry, and removes everything. A
    /// missing path is already removed.
    public static func removeTree(_ url: URL) throws {
        try removeEntry(url.path)
    }

    private static func removeEntry(_ path: String) throws {
        var info = stat()
        guard lstat(path, &info) == 0 else {
            if errno == ENOENT { return }
            throw MicropodError.message("removing \(path): \(String(cString: strerror(errno)))")
        }
        if info.st_flags & UInt32(UF_IMMUTABLE | UF_APPEND) != 0 {
            _ = lchflags(path, info.st_flags & ~UInt32(UF_IMMUTABLE | UF_APPEND))
        }
        if info.st_mode & S_IFMT == S_IFDIR {
            if info.st_mode & 0o700 != 0o700, chmod(path, (info.st_mode & 0o7777) | 0o700) != 0 {
                throw MicropodError.message("removing \(path): \(String(cString: strerror(errno)))")
            }
            for name in try FileManager.default.contentsOfDirectory(atPath: path) {
                try removeEntry(path + "/" + name)
            }
            guard rmdir(path) == 0 else {
                throw MicropodError.message("removing \(path): \(String(cString: strerror(errno)))")
            }
        } else if unlink(path) != 0 {
            throw MicropodError.message("removing \(path): \(String(cString: strerror(errno)))")
        }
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
