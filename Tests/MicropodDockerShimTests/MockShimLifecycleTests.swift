import Foundation
import XCTest
import os

@testable import MicropodDockerShim

/// Lifecycle and ownership regressions for `ShimTestSupport.MockShim` (#122):
/// bounded teardown closes the listening port and active connections, awaits
/// the events task, restores process environment variables, deletes its state
/// directory, and flags abandoned fixtures that deallocate without `stop()`.
final class MockShimLifecycleTests: XCTestCase {
    private func canConnect(port: UInt16) -> Bool {
        let fd = Darwin.socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else { return false }
        defer { Darwin.close(fd) }
        var addr = sockaddr_in()
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = port.bigEndian
        _ = Darwin.inet_pton(AF_INET, "127.0.0.1", &addr.sin_addr)
        let rc = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
            }
        }
        return rc == 0
    }

    func testStopClosesPortDrainsActiveConnectionsRestoresEnvAndRemovesStateDir() async throws {
        let priorClone = ProcessInfo.processInfo.environment["MICROPOD_VOLUME_CLONE_ROOT"]
        let priorPolicy = ProcessInfo.processInfo.environment["MICROPOD_VOLUME_POLICY"]

        let shim = try ShimTestSupport.makeMockShim()
        let port = shim.port
        let stateDir = shim.stateDir

        // Open a live keep-alive connection and hold it across stop().
        let keepAlive = shim.raw()
        defer { keepAlive.close() }
        try keepAlive.connectForHijack()
        try keepAlive.writeRaw(Data("GET /_ping HTTP/1.1\r\nHost: localhost\r\n\r\n".utf8))
        let ping = try keepAlive.readUntil { $0.range(of: Data("OK".utf8)) != nil }
        XCTAssertTrue(String(decoding: ping, as: UTF8.self).contains("200"))

        XCTAssertTrue(canConnect(port: port), "listener must accept before stop()")
        XCTAssertTrue(FileManager.default.fileExists(atPath: stateDir.path))
        XCTAssertEqual(
            ProcessInfo.processInfo.environment["MICROPOD_VOLUME_CLONE_ROOT"],
            shim.cloneRoot.path)

        let started = ContinuousClock.now
        await shim.stop()
        let elapsed = started.duration(to: ContinuousClock.now)

        XCTAssertLessThan(elapsed, .seconds(3), "teardown must be bounded, took \(elapsed)")
        XCTAssertTrue(shim.isStopped)
        XCTAssertFalse(canConnect(port: port), "listening port \(port) must be closed after stop()")
        XCTAssertEqual(shim.server.activeConnectionCount, 0, "active connections must drain on stop()")
        XCTAssertFalse(FileManager.default.fileExists(atPath: stateDir.path), "stateDir must be removed")
        XCTAssertEqual(ProcessInfo.processInfo.environment["MICROPOD_VOLUME_CLONE_ROOT"], priorClone)
        XCTAssertEqual(ProcessInfo.processInfo.environment["MICROPOD_VOLUME_POLICY"], priorPolicy)

        // Idempotent second stop.
        await shim.stop()
    }

    func testRepeatedSerialShimsStayBoundedWithoutLeakingConnectionsOrDirectories() async throws {
        for _ in 0..<5 {
            let shim = try ShimTestSupport.makeMockShim()
            let stateDir = shim.stateDir
            let port = shim.port
            let response = try shim.raw().request("GET", "/_ping")
            XCTAssertEqual(response.status, 200)
            await shim.stop()
            XCTAssertEqual(shim.server.activeConnectionCount, 0)
            XCTAssertFalse(canConnect(port: port))
            XCTAssertFalse(FileManager.default.fileExists(atPath: stateDir.path))
        }
    }

    func testAbandonedFixtureWithoutExplicitStopIsDetectedAndCleanedUp() throws {
        let abandoned = OSAllocatedUnfairLock<[URL]>(initialState: [])
        ShimTestSupport.MockShim.onAbandonedFixture = { dir in
            abandoned.withLock { $0.append(dir) }
        }
        defer { ShimTestSupport.MockShim.onAbandonedFixture = nil }

        let leakedDir: URL = try {
            let fixture = try ShimTestSupport.makeMockShim()
            XCTAssertEqual(try fixture.raw().request("GET", "/_ping").status, 200)
            return fixture.stateDir
        }()

        let seen = abandoned.withLock { $0 }
        XCTAssertEqual(seen, [leakedDir], "deallocating MockShim without stop() must notify abandonment hook")
        XCTAssertFalse(FileManager.default.fileExists(atPath: leakedDir.path))
    }
}
