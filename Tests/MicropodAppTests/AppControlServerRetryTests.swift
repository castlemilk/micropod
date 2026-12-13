import Foundation
import MicropodCore
import XCTest

@testable import MicropodApp

/// The app's control socket is what `micropod update` and a rig upgrade's
/// health gate reach the app by. A listener that cannot bind its path waits
/// (NWListener reports `.waiting`, not `.failed`); before, the app went on
/// without the socket and said nothing. Now it says why and opens it again.
@MainActor
final class AppControlServerRetryTests: XCTestCase {
    func testASocketThatFailsToOpenSaysWhyAndIsOpenedAgainForAsLongAsItTakes() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(
            "mp-control-" + UUID().uuidString.prefix(8))
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        // A directory where the socket belongs, which the server cannot
        // remove (a file in a read-only directory inside it): nothing can
        // bind there, while the failure record beside it can be written.
        let socket = root.appendingPathComponent("control.sock").path
        let locked = URL(fileURLWithPath: socket).appendingPathComponent("locked")
        try FileManager.default.createDirectory(at: locked, withIntermediateDirectories: true)
        XCTAssertTrue(FileManager.default.createFile(atPath: locked.appendingPathComponent("f").path, contents: Data()))
        XCTAssertEqual(chmod(locked.path, 0o555), 0)
        defer { chmod(locked.path, 0o755) }
        let server = AppControlServer(socketPath: socket)
        server.retryDelay = { _ in 0.02 }
        let ready = LockedCounter()
        server.onFirstReady = { ready.increment() }
        server.start()
        defer { server.stop() }
        // Past the five attempts it once gave up after.
        do {
            try await waitUntil {
                (AppControlFailure.read(socketPath: socket)?.attempts ?? 0) >= 8
            }
        } catch {
            let recorded = AppControlFailure.read(socketPath: socket).map { "\($0.attempts) attempt(s) recorded" }
            XCTFail("not opened again past its fifth attempt: \(recorded ?? "no failure recorded")")
            return
        }
        let recorded = try XCTUnwrap(AppControlFailure.read(socketPath: socket))
        XCTAssertTrue(recorded.failure.contains(socket), recorded.failure)
        XCTAssertLessThanOrEqual(recorded.since, recorded.at)
        XCTAssertTrue(server.lastFailure?.contains(socket) == true, server.lastFailure ?? "")

        XCTAssertEqual(chmod(locked.path, 0o755), 0)
        try FileManager.default.removeItem(atPath: socket)
        try await waitUntil {
            ComponentProbe.observeSocket(socket) == .accepting
        }
        try await waitUntil { server.lastFailure == nil && AppControlFailure.read(socketPath: socket) == nil }
        // Failure cleanup happens before the callback, on the listener queue.
        // Observe callback delivery separately without relaxing the exactly-once check.
        try await waitUntil { ready.value > 0 }
        XCTAssertEqual(ready.value, 1, "the launch log is let go of once, at the first time the socket is up")
        let reply = try await AppControlClient(socketPath: socket).call("ping")
        XCTAssertEqual(reply["pong"] as? Bool, true)
    }

    /// The backoff grows to a minute and stays there.
    func testTheBackoffIsCapped() {
        let server = AppControlServer(socketPath: "/nonexistent/control.sock")
        XCTAssertEqual((1...9).map(server.retryDelay), [1, 2, 4, 8, 16, 32, 60, 60, 60])
    }
}

private final class LockedCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    func increment() { lock.withLock { count += 1 } }
    var value: Int { lock.withLock { count } }
}
