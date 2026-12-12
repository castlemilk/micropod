import Foundation
import XCTest

@testable import MicropodCore

/// Client-side contract for the app control socket: missing socket,
/// dead listener, and a real newline-JSON round-trip against a POSIX
/// stub listener that mimics the app's server.
final class AppControlTests: XCTestCase {

    private var socketPath: String!

    override func setUp() {
        super.setUp()
        socketPath =
            NSTemporaryDirectory()
            + "appctl-\(UUID().uuidString.prefix(8)).sock"
    }

    override func tearDown() {
        try? FileManager.default.removeItem(atPath: socketPath)
        super.tearDown()
    }

    func testMissingSocketReportsUnreachable() async {
        let client = AppControlClient(socketPath: socketPath)
        XCTAssertFalse(client.isReachable)
        await XCTAssertThrowsErrorAsync(try await client.updateStatus()) { error in
            guard case AppControlError.unavailable = error else {
                XCTFail("expected unavailable, got \(error)")
                return
            }
        }
    }

    func testStaleSocketFileFailsFast() async {
        // A leftover file at the socket path with no listener must fail
        // quickly, not hang in NWConnection's retry loop.
        FileManager.default.createFile(atPath: socketPath, contents: nil)
        let client = AppControlClient(socketPath: socketPath)
        XCTAssertTrue(client.isReachable)
        let start = Date()
        await XCTAssertThrowsErrorAsync(try await client.updateStatus())
        XCTAssertLessThan(Date().timeIntervalSince(start), 10)
    }

    func testRoundTripAgainstStubServer() async throws {
        let stub = StubControlServer(path: socketPath) { request in
            [
                "id": request["id"] as? String ?? "",
                "ok": true,
                "result": ["state": "upToDate"],
            ]
        }
        try stub.start()
        defer { stub.stop() }

        let client = AppControlClient(socketPath: socketPath)
        let report = try await client.updateStatus()
        XCTAssertEqual(report["state"] as? String, "upToDate")
    }

    func testServerErrorSurfacesAsCallFailed() async throws {
        let stub = StubControlServer(path: socketPath) { _ in
            ["id": "x", "ok": false, "error": "unknown method: bogus"]
        }
        try stub.start()
        defer { stub.stop() }

        let client = AppControlClient(socketPath: socketPath)
        await XCTAssertThrowsErrorAsync(try await client.call("bogus")) { error in
            guard case AppControlError.callFailed(let message) = error else {
                XCTFail("expected callFailed, got \(error)")
                return
            }
            XCTAssertTrue(message.contains("unknown method"))
        }
    }

    func testUnresponsiveListenerHitsTimeout() async throws {
        // A listener that accepts but never answers — the call must fail
        // within the client's timeout instead of hanging forever.
        let stub = StubControlServer(path: socketPath) { _ in nil }
        try stub.start()
        defer { stub.stop() }

        let client = AppControlClient(socketPath: socketPath, requestTimeout: 0.25)
        let start = Date()
        await XCTAssertThrowsErrorAsync(try await client.updateStatus()) { error in
            guard case AppControlError.unavailable(let message) = error else {
                XCTFail("expected unavailable, got \(error)")
                return
            }
            XCTAssertTrue(message.contains("timed out"))
        }
        XCTAssertLessThan(Date().timeIntervalSince(start), 10)
    }

    func testPreCancelledCallNeverSendsAnApplyRequest() async throws {
        let received = expectation(description: "no request after cancellation")
        received.isInverted = true
        let stub = StubControlServer(path: socketPath) { _ in
            received.fulfill()
            return ["ok": true, "result": [:]]
        }
        try stub.start()
        defer { stub.stop() }
        let client = AppControlClient(socketPath: socketPath)
        let request = Task {
            withUnsafeCurrentTask { $0?.cancel() }
            _ = try await client.call("update.apply")
        }
        await XCTAssertThrowsErrorAsync(try await request.value) { error in
            XCTAssertTrue(error is CancellationError)
        }
        await fulfillment(of: [received], timeout: 0.1)
    }

    func testCancellationEndsAnAcceptedUnresponsiveRequest() async throws {
        let received = expectation(description: "request accepted")
        let stub = StubControlServer(path: socketPath) { _ in
            received.fulfill()
            return nil
        }
        try stub.start()
        defer { stub.stop() }
        let client = AppControlClient(socketPath: socketPath)
        let request = Task { _ = try await client.updateStatus() }
        await fulfillment(of: [received], timeout: 30)
        request.cancel()
        await XCTAssertThrowsErrorAsync(try await request.value) { error in
            XCTAssertTrue(error is CancellationError)
        }
    }

    func testOversizedResponseIsRejected() async throws {
        let stub = StubControlServer(path: socketPath) { _ in
            ["ok": true, "result": ["payload": String(repeating: "x", count: 128 * 1024)]]
        }
        try stub.start()
        defer { stub.stop() }
        let client = AppControlClient(socketPath: socketPath)
        await XCTAssertThrowsErrorAsync(try await client.updateStatus()) { error in
            guard case AppControlError.malformedResponse = error else {
                XCTFail("expected bounded response rejection, got \(error)")
                return
            }
        }
    }
}

/// Minimal unix-socket server speaking the app's wire protocol: one
/// JSON request line in, one JSON response line out. POSIX sockets —
/// deterministic in test hosts where NWListener state callbacks can lag.
private final class StubControlServer: @unchecked Sendable {
    private let path: String
    private let handler: ([String: Any]) -> [String: Any]?
    private var listenFD: Int32 = -1
    private var thread: Thread?
    private let release = DispatchSemaphore(value: 0)

    /// `handler` returning nil leaves the connection open with no reply —
    /// the "wedged listener" shape.
    init(path: String, handler: @escaping ([String: Any]) -> [String: Any]?) {
        self.path = path
        self.handler = handler
    }

    func start() throws {
        listenFD = socket(AF_UNIX, SOCK_STREAM, 0)
        guard listenFD >= 0 else { throw POSIXError(.EIO) }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        _ = withUnsafeMutablePointer(to: &addr.sun_path) { ptr in
            path.withCString { strncpy(UnsafeMutableRawPointer(ptr).assumingMemoryBound(to: CChar.self), $0, 104) }
        }
        let len = socklen_t(MemoryLayout<sockaddr_un>.size)
        guard
            withUnsafePointer(
                to: &addr,
                {
                    $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                        bind(listenFD, $0, len)
                    }
                }) == 0, listen(listenFD, 4) == 0
        else {
            throw POSIXError(.EIO)
        }
        let server = self
        thread = Thread {
            while true {
                let conn = accept(server.listenFD, nil, nil)
                if conn < 0 { return }
                server.serve(conn)
            }
        }
        thread?.start()
    }

    func stop() {
        release.signal()
        if listenFD >= 0 {
            close(listenFD)
            listenFD = -1
        }
        try? FileManager.default.removeItem(atPath: path)
    }

    private func serve(_ conn: Int32) {
        defer { close(conn) }
        var noSignal: Int32 = 1
        setsockopt(conn, SOL_SOCKET, SO_NOSIGPIPE, &noSignal, socklen_t(MemoryLayout<Int32>.size))
        var buffer = Data()
        var chunk = [UInt8](repeating: 0, count: 4096)
        while true {
            let n = recv(conn, &chunk, chunk.count, 0)
            if n <= 0 { return }
            buffer.append(contentsOf: chunk[0..<n])
            if buffer.contains(0x0A) { break }
        }
        guard
            let request = try? JSONSerialization.jsonObject(with: buffer) as? [String: Any]
        else { return }
        guard let response = handler(request) else {
            // Wedged-listener shape: hold the connection open until stop() so the
            // client's own timeout is what ends the exchange.
            _ = release.wait(timeout: .now() + 30)
            return
        }
        guard let body = try? JSONSerialization.data(withJSONObject: response)
        else { return }
        let line = body + Data("\n".utf8)
        line.withUnsafeBytes { ptr in
            var offset = 0
            while offset < ptr.count {
                let count = send(conn, ptr.baseAddress!.advanced(by: offset), ptr.count - offset, 0)
                if count < 0, errno == EINTR { continue }
                guard count > 0 else { return }
                offset += count
            }
        }
    }
}

private func XCTAssertThrowsErrorAsync(
    _ expression: @autoclosure () async throws -> Any,
    _ verify: (Error) -> Void = { _ in },
    file: StaticString = #filePath, line: UInt = #line
) async {
    do {
        _ = try await expression()
        XCTFail("expected throw", file: file, line: line)
    } catch {
        verify(error)
    }
}
