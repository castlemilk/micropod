import Darwin
import Foundation
import XCTest

@testable import MicropodCore

final class TreeCopyTests: XCTestCase {
    private var root: URL!

    override func setUpWithError() throws {
        // A short root: a Unix socket path must fit in 104 bytes.
        var template = Array("/tmp/treecopy-XXXXXX".utf8CString)
        let made = template.withUnsafeMutableBufferPointer { mkdtemp($0.baseAddress!) }
        XCTAssertNotNil(made)
        root = URL(fileURLWithPath: String(cString: template))
    }

    override func tearDownWithError() throws {
        // Read-only directories must be writable again to be removed.
        if let walker = FileManager.default.enumerator(atPath: root.path) {
            for case let relative as String in walker { _ = chmod(root.path + "/" + relative, 0o755) }
        }
        try? FileManager.default.removeItem(at: root)
    }

    private func allocated(_ path: String) -> Int64 {
        var info = stat()
        XCTAssertEqual(lstat(path, &info), 0, path)
        return Int64(info.st_blocks) * 512
    }

    func testCopyKeepsHolesLinksAndModesAndSkipsSockets() throws {
        let source = root.appendingPathComponent("src")
        let sub = source.appendingPathComponent("sub")
        try FileManager.default.createDirectory(at: sub, withIntermediateDirectories: true)

        // A 64 MiB sparse image with 64 KiB of data in the middle.
        let image = source.appendingPathComponent("disk.ext4").path
        XCTAssertTrue(FileManager.default.createFile(atPath: image, contents: nil))
        let handle = try FileHandle(forWritingTo: URL(fileURLWithPath: image))
        try handle.truncate(atOffset: 64 << 20)
        try handle.seek(toOffset: 32 << 20)
        try handle.write(contentsOf: Data(repeating: 1, count: 64 << 10))
        try handle.close()
        XCTAssertLessThan(allocated(image), 8 << 20, "precondition: the source is sparse")

        try Data("hello".utf8).write(to: sub.appendingPathComponent("a.txt"))
        XCTAssertEqual(link(sub.appendingPathComponent("a.txt").path, sub.appendingPathComponent("b.txt").path), 0)
        XCTAssertEqual(symlink("sub/a.txt", source.appendingPathComponent("current").path), 0)
        XCTAssertEqual(chmod(sub.path, 0o750), 0)

        // A listening socket left behind by a stopped service.
        let socketPath = sub.appendingPathComponent("docker.sock").path
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        XCTAssertGreaterThanOrEqual(fd, 0)
        var address = sockaddr_un()
        address.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(socketPath.utf8)
        withUnsafeMutableBytes(of: &address.sun_path) { raw in
            for (index, byte) in bytes.prefix(raw.count - 1).enumerated() { raw[index] = byte }
        }
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        close(fd)
        XCTAssertEqual(bound, 0)

        let target = root.appendingPathComponent("dst")
        let report = try TreeCopy.copy(from: source, to: target)

        let copiedImage = target.appendingPathComponent("disk.ext4").path
        var info = stat()
        XCTAssertEqual(lstat(copiedImage, &info), 0)
        XCTAssertEqual(info.st_size, 64 << 20)
        XCTAssertLessThan(allocated(copiedImage), 8 << 20, "holes survive the copy")
        XCTAssertTrue(FileManager.default.contentsEqual(atPath: image, andPath: copiedImage))

        var a = stat(), b = stat()
        XCTAssertEqual(lstat(target.appendingPathComponent("sub/a.txt").path, &a), 0)
        XCTAssertEqual(lstat(target.appendingPathComponent("sub/b.txt").path, &b), 0)
        XCTAssertEqual(a.st_ino, b.st_ino, "a hard link stays one inode")
        XCTAssertEqual(report.hardLinks, 1)
        XCTAssertEqual(
            try FileManager.default.destinationOfSymbolicLink(atPath: target.appendingPathComponent("current").path),
            "sub/a.txt")
        var mode = stat()
        XCTAssertEqual(lstat(target.appendingPathComponent("sub").path, &mode), 0)
        XCTAssertEqual(mode.st_mode & 0o777, 0o750)
        XCTAssertEqual(report.skipped, [socketPath])
        XCTAssertFalse(FileManager.default.fileExists(atPath: target.appendingPathComponent("sub/docker.sock").path))
    }

    func testCopyRefusesADestinationThatHoldsData() throws {
        let source = root.appendingPathComponent("src")
        try FileManager.default.createDirectory(at: source, withIntermediateDirectories: true)
        try Data("new".utf8).write(to: source.appendingPathComponent("f"))
        let target = root.appendingPathComponent("dst")
        try FileManager.default.createDirectory(at: target, withIntermediateDirectories: true)
        try TreeCopy.copy(from: source, to: target)
        XCTAssertEqual(try String(contentsOf: target.appendingPathComponent("f"), encoding: .utf8), "new")
        XCTAssertThrowsError(try TreeCopy.copy(from: source, to: target), "a copy never merges into data") { error in
            XCTAssertTrue("\(error)".contains("is not empty"), "\(error)")
        }
    }

    func testCopyKeepsReadOnlyTreesAttributesAndFlags() throws {
        let source = root.appendingPathComponent("src")
        let sealed = source.appendingPathComponent("sealed")
        try FileManager.default.createDirectory(at: sealed, withIntermediateDirectories: true)
        let file = sealed.appendingPathComponent("blob")
        try Data("payload".utf8).write(to: file)
        let value = Array("v1".utf8)
        XCTAssertEqual(setxattr(file.path, "com.micropod.test", value, value.count, 0, XATTR_NOFOLLOW), 0)
        XCTAssertEqual(setxattr(sealed.path, "com.micropod.dir", value, value.count, 0, XATTR_NOFOLLOW), 0)
        XCTAssertEqual(chflags(file.path, UInt32(UF_HIDDEN)), 0)
        XCTAssertEqual(chmod(file.path, 0o444), 0)
        XCTAssertEqual(chmod(sealed.path, 0o555), 0)

        let target = root.appendingPathComponent("dst")
        try TreeCopy.copy(from: source, to: target)
        try StorageLocation.verifyCopy(of: source, at: target)

        var info = stat()
        XCTAssertEqual(lstat(target.appendingPathComponent("sealed/blob").path, &info), 0)
        XCTAssertEqual(info.st_mode & 0o777, 0o444)
        XCTAssertEqual(info.st_flags & UInt32(UF_HIDDEN), UInt32(UF_HIDDEN))
        XCTAssertEqual(lstat(target.appendingPathComponent("sealed").path, &info), 0)
        XCTAssertEqual(info.st_mode & 0o777, 0o555)
        var read = [UInt8](repeating: 0, count: 8)
        let length = getxattr(
            target.appendingPathComponent("sealed/blob").path, "com.micropod.test", &read, read.count, 0,
            XATTR_NOFOLLOW)
        XCTAssertEqual(Array(read.prefix(max(length, 0))), value)
    }

    func testVerifyCatchesChangedMissingAndExtraEntries() throws {
        let source = root.appendingPathComponent("src")
        try FileManager.default.createDirectory(at: source, withIntermediateDirectories: true)
        try Data("abc".utf8).write(to: source.appendingPathComponent("f"))
        let target = root.appendingPathComponent("dst")
        try TreeCopy.copy(from: source, to: target)
        try StorageLocation.verifyCopy(of: source, at: target)

        // Same length and modification time, other bytes.
        let copied = target.appendingPathComponent("f")
        var before = stat()
        XCTAssertEqual(lstat(copied.path, &before), 0)
        try Data("abd".utf8).write(to: copied)
        XCTAssertEqual(utimensat(AT_FDCWD, copied.path, [before.st_atimespec, before.st_mtimespec], 0), 0)
        XCTAssertThrowsError(try StorageLocation.verifyCopy(of: source, at: target)) { error in
            XCTAssertTrue("\(error)".contains("other contents"), "\(error)")
        }
        try FileManager.default.removeItem(at: copied)
        XCTAssertThrowsError(try StorageLocation.verifyCopy(of: source, at: target))
        try Data("abc".utf8).write(to: target.appendingPathComponent("extra"))
        XCTAssertThrowsError(try StorageLocation.verifyCopy(of: source, at: target))
    }

    func testNamesThatDifferOnlyByCaseAreFound() {
        XCTAssertEqual(TreeCopy.caseCollisions(["Foo", "foo", "bar"]), ["Foo", "foo"])
        XCTAssertEqual(TreeCopy.caseCollisions(["caf\u{E9}", "CAFE\u{301}", "x"]), ["CAFE\u{301}", "caf\u{E9}"])
        XCTAssertEqual(TreeCopy.caseCollisions(["a", "b"]), [])
    }

    func testCaseSensitivityIsReadFromTheNearestExistingDirectory() throws {
        // The temporary directory is on the startup volume: case-insensitive APFS.
        let missing = root.appendingPathComponent("not/yet/here")
        XCTAssertEqual(
            TreeCopy.caseSensitive(missing),
            try root.resourceValues(forKeys: [.volumeSupportsCaseSensitiveNamesKey]).volumeSupportsCaseSensitiveNames)
    }
}
