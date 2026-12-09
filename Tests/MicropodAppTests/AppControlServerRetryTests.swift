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
    func testASocketThatFailsToOpenSaysWhyAndIsOpenedAgain() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(
            "mp-control-" + UUID().uuidString.prefix(8))
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        // A file where the socket's directory belongs: nothing can bind there.
        let blocker = root.appendingPathComponent("run")
        XCTAssertTrue(FileManager.default.createFile(atPath: blocker.path, contents: Data()))
        let socket = blocker.appendingPathComponent("control.sock").path
        let server = AppControlServer(socketPath: socket)
        server.retryDelay = { _ in 0.2 }
        server.start()
        defer { server.stop() }
        try await waitUntil { server.lastFailure != nil }
        XCTAssertTrue(server.lastFailure?.contains(socket) == true, server.lastFailure ?? "")

        try FileManager.default.removeItem(at: blocker)
        try await waitUntil(timeout: .seconds(5)) {
            ComponentProbe.observeSocket(socket) == .accepting
        }
        try await waitUntil { server.lastFailure == nil }
        let reply = try await AppControlClient(socketPath: socket, requestTimeout: 2).call("ping")
        XCTAssertEqual(reply["pong"] as? Bool, true)
    }
}
