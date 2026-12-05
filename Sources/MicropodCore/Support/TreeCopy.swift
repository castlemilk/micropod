import Darwin
import Foundation

/// Copies a directory tree and keeps the holes in sparse files.
///
/// The HVF machine's disks are sparse files: `disk.ext4` and `caches.ext4`
/// are 64–128 GiB long but hold far less data. `ditto` writes their holes
/// out as zeros. Measured on macOS 26: a 1 GiB file holding 64 KiB of data
/// came out of `ditto` with 1 GiB allocated. Through this copy, which uses
/// `copyfile(COPYFILE_DATA_SPARSE)`, it came out with 64 KiB. A move that
/// fills the holes can need tens of GiB more than `du` reported, and run a
/// nearly full disk out of space partway through.
///
/// The copy keeps:
/// - each directory's mode, ACL, extended attributes and times;
/// - symbolic links as links;
/// - hard links inside the tree as hard links;
/// - each file's data, mode, flags, ACL, extended attributes and times.
///
/// It skips sockets, FIFOs and device nodes and reports their paths. These
/// are runtime endpoints such as `hvf/run/docker.sock`, which the service
/// recreates when it starts. No file copy can carry them.
public enum TreeCopy {
    public struct Report: Sendable, Equatable {
        public var files = 0
        public var hardLinks = 0
        public var skipped: [String] = []
    }

    private struct Inode: Hashable {
        let device: dev_t
        let inode: ino_t
    }

    /// Copies the contents of `source` into `target`. `target` is created when
    /// missing. An existing `target` must be a directory, and entries already
    /// in it are never overwritten.
    @discardableResult
    public static func copy(from source: URL, to target: URL) throws -> Report {
        var report = Report()
        var links: [Inode: String] = [:]
        try copyEntry(source.path, target.path, links: &links, report: &report)
        return report
    }

    private static func copyEntry(
        _ source: String, _ target: String, links: inout [Inode: String], report: inout Report
    ) throws {
        var info = stat()
        guard lstat(source, &info) == 0 else { throw failure("reading", source) }
        switch info.st_mode & S_IFMT {
        case S_IFDIR:
            var existing = stat()
            if lstat(target, &existing) == 0 {
                guard existing.st_mode & S_IFMT == S_IFDIR else {
                    throw MicropodError.message("copying \(source): \(target) exists and is not a directory")
                }
            } else if mkdir(target, 0o700) != 0 {
                throw failure("creating", target)
            }
            for name in try FileManager.default.contentsOfDirectory(atPath: source) {
                try copyEntry(source + "/" + name, target + "/" + name, links: &links, report: &report)
            }
            // Copy the directory's own attributes after its children: a read-only
            // directory still has to accept them, and adding them changes its times.
            try copyAttributes(source, target)
        case S_IFREG:
            let key = Inode(device: info.st_dev, inode: info.st_ino)
            if info.st_nlink > 1, let first = links[key] {
                guard link(first, target) == 0 else { throw failure("linking", target) }
                report.hardLinks += 1
                return
            }
            // COPYFILE_ALL includes COPYFILE_DATA, so a file without holes falls
            // back to an ordinary data copy.
            let flags = copyfile_flags_t(COPYFILE_ALL | COPYFILE_DATA_SPARSE | COPYFILE_NOFOLLOW | COPYFILE_EXCL)
            guard copyfile(source, target, nil, flags) == 0 else { throw failure("copying", source) }
            if info.st_nlink > 1 { links[key] = target }
            report.files += 1
        case S_IFLNK:
            let destination = try FileManager.default.destinationOfSymbolicLink(atPath: source)
            guard symlink(destination, target) == 0 else { throw failure("linking", target) }
            try copyAttributes(source, target)
        default:
            report.skipped.append(source)
        }
    }

    private static func copyAttributes(_ source: String, _ target: String) throws {
        let flags = copyfile_flags_t(COPYFILE_METADATA | COPYFILE_NOFOLLOW)
        guard copyfile(source, target, nil, flags) == 0 else { throw failure("copying the attributes of", source) }
    }

    private static func failure(_ verb: String, _ path: String) -> MicropodError {
        .message("\(verb) \(path): \(String(cString: strerror(errno)))")
    }
}
