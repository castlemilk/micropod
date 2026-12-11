import Darwin
import Foundation
import MicropodCore
import XCTest

@testable import MicropodApp

/// `EndpointOwners` replaces `lsof` for agent ownership checks — it must find
/// exactly the listener, in-process, and never a connected client.
///
/// Each endpoint is made here and handed to a `/bin/sleep` as its stdin, so
/// the other process holds it from the moment it exists: nothing waits for a
/// listener to start, and no port is released and taken again in between (a
/// loaded rig took longer than 5 s to start `python3 -m http.server`).
final class EndpointOwnersTests: XCTestCase {
    /// Starts `/bin/sleep` with `fd` as its stdin and no other descriptor of
    /// this process; it is ended at teardown. posix_spawn applies the file
    /// actions before it returns, so the child holds `fd` once it has a pid.
    private func holder(of fd: Int32) throws -> pid_t {
        var actions: posix_spawn_file_actions_t?
        posix_spawn_file_actions_init(&actions)
        defer { posix_spawn_file_actions_destroy(&actions) }
        posix_spawn_file_actions_adddup2(&actions, fd, 0)
        var attributes: posix_spawnattr_t?
        posix_spawnattr_init(&attributes)
        defer { posix_spawnattr_destroy(&attributes) }
        posix_spawnattr_setflags(&attributes, Int16(POSIX_SPAWN_CLOEXEC_DEFAULT))
        let argv: [UnsafeMutablePointer<CChar>?] = [strdup("/bin/sleep"), strdup("600"), nil]
        defer { argv.forEach { free($0) } }
        var pid: pid_t = 0
        let spawned = posix_spawn(&pid, "/bin/sleep", &actions, &attributes, argv, environ)
        guard spawned == 0 else { throw POSIXError(POSIXError.Code(rawValue: spawned) ?? .EIO) }
        let child = pid
        addTeardownBlock {
            kill(child, SIGKILL)
            waitpid(child, nil, 0)
        }
        return child
    }

    /// A failure bound only: each check returns as soon as it holds.
    private func eventually(_ timeout: TimeInterval = 60, _ condition: () -> Bool) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if condition() { return true }
            Thread.sleep(forTimeInterval: 0.05)
        }
        return condition()
    }

    private func unixAddress(_ path: String) -> sockaddr_un {
        var addr = sockaddr_un()
        addr.sun_len = UInt8(MemoryLayout<sockaddr_un>.size)
        addr.sun_family = sa_family_t(AF_UNIX)
        withUnsafeMutableBytes(of: &addr.sun_path) { raw in
            for (index, byte) in path.utf8.prefix(raw.count - 1).enumerated() { raw[index] = byte }
        }
        return addr
    }

    func testFindsUnixListenerButNotItsClient() throws {
        let path = "/tmp/mpowners-\(UUID().uuidString.prefix(8)).sock"
        defer { try? FileManager.default.removeItem(atPath: path) }
        var addr = unixAddress(path)
        let len = socklen_t(MemoryLayout<sockaddr_un>.size)

        let listening = socket(AF_UNIX, SOCK_STREAM, 0)
        XCTAssertGreaterThanOrEqual(listening, 0, "socket: \(String(cString: strerror(errno)))")
        let bound = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { Darwin.bind(listening, $0, len) }
        }
        XCTAssertEqual(bound, 0, "bind \(path): \(String(cString: strerror(errno)))")
        XCTAssertEqual(listen(listening, 4), 0, "listen: \(String(cString: strerror(errno)))")
        let listener = try holder(of: listening)
        close(listening)
        XCTAssertTrue(
            eventually { EndpointOwners.unixListeners(path: path)?.contains(listener) == true },
            "the listening process must be found")

        // A client connected before its process exists: it holds the
        // connected socket for the whole check, not only once it has started.
        let connected = socket(AF_UNIX, SOCK_STREAM, 0)
        XCTAssertGreaterThanOrEqual(connected, 0, "socket: \(String(cString: strerror(errno)))")
        let joined = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { Darwin.connect(connected, $0, len) }
        }
        XCTAssertEqual(joined, 0, "connect \(path): \(String(cString: strerror(errno)))")
        let client = try holder(of: connected)
        close(connected)

        let owners = try XCTUnwrap(EndpointOwners.unixListeners(path: path))
        XCTAssertTrue(owners.contains(listener))
        XCTAssertFalse(owners.contains(client), "a connected client is not an owner")
        XCTAssertFalse(owners.contains(getpid()), "this process closed its copies")
    }

    func testFindsTCPListenerOnItsPortOnly() throws {
        // An ephemeral port the kernel picks, kept bound from here on: the
        // listener is this socket, so no other process can take the port in
        // between. Each call is checked: an unchecked failure here gave port
        // 0 on a loaded rig.
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else { return XCTFail("socket: \(String(cString: strerror(errno)))") }
        var addr = sockaddr_in()
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_addr.s_addr = inet_addr("127.0.0.1")
        var len = socklen_t(MemoryLayout<sockaddr_in>.size)
        let bound = withUnsafeMutablePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { Darwin.bind(fd, $0, len) }
        }
        guard bound == 0, listen(fd, 4) == 0 else {
            let reason = String(cString: strerror(errno))
            close(fd)
            return XCTFail("bind and listen on 127.0.0.1:0: \(reason)")
        }
        let named = withUnsafeMutablePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(fd, $0, &len) }
        }
        let port = UInt16(bigEndian: addr.sin_port)
        guard named == 0, port != 0 else {
            close(fd)
            return XCTFail("getsockname gave no port (\(named == 0 ? "port 0" : String(cString: strerror(errno))))")
        }
        let listener = try holder(of: fd)
        close(fd)

        XCTAssertTrue(
            eventually { EndpointOwners.tcpListeners(port: port)?.contains(listener) == true },
            "the listener on \(port) must be found")
        XCTAssertFalse(
            try XCTUnwrap(EndpointOwners.tcpListeners(port: port)).contains(getpid()), "this process closed its copy")
        let other = try XCTUnwrap(EndpointOwners.tcpListeners(port: port == 1 ? 2 : 1))
        XCTAssertFalse(other.contains(listener), "a different port must not match")
    }

    func testNobodyOnAFreshPathIsEmptyNotUnknown() {
        let owners = EndpointOwners.unixListeners(path: "/tmp/mpowners-none-\(UUID().uuidString).sock")
        XCTAssertEqual(owners, [], "an unbound path has no owners — and the scan itself must succeed")
    }

    /// The point of the change: answering takes milliseconds, not an lsof
    /// fork that blew its 10s bound at load average 100+. The fastest of
    /// five scans is held to the bound, so one scan descheduled on a loaded
    /// rig does not fail it; an lsof fork at that load is slow every time.
    func testScanIsFast() {
        let fastest = (0..<5).map { _ -> TimeInterval in
            let start = Date()
            _ = EndpointOwners.tcpListeners(port: 1)
            return Date().timeIntervalSince(start)
        }.min()!
        XCTAssertLessThan(fastest, 2.0)
    }
}
