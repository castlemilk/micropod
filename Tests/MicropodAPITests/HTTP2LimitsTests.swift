import Darwin
import Foundation
import MicropodCore
import NIOCore
import NIOHTTP2
import XCTest

@testable import MicropodAPI

/// The HTTP/2 transport's bounds, each driven past its limit with raw
/// frames (or the NIO client) on a real server.
final class HTTP2LimitsTests: HTTP2TestCase {
    private static let post = H2Raw.request("/echo", method: "POST") + [("content-type", "application/json")]

    /// `first`: the client's first frames, sent in the preface's own write.
    private static func raw(
        _ served: Served, settings: [(UInt16, UInt32)] = [], first: (H2Raw) -> Data = { _ in Data() }
    ) throws -> H2Raw {
        let raw = H2Raw(try GoldenWire.unix(served.socket))
        try raw.start(settings: settings, then: first(raw))
        return raw
    }

    /// MAX_CONCURRENT_STREAMS is 100: NIO ends a connection that opens a
    /// 101st with GOAWAY(PROTOCOL_ERROR) (RFC 9113 lets a stream error be
    /// treated as a connection error); the 100 already admitted ran.
    func testTheHundredAndFirstStreamEndsTheConnection() async throws {
        let fixture = H2Fixture()
        let served = try await serve(fixture)
        let raw = try await offPool { () -> H2Raw in
            let raw = try Self.raw(served)
            // The server's SETTINGS (and our ACK) land before exceeding them.
            try raw.awaitSettings()
            for index in 0..<100 { try raw.headers(stream: UInt32(2 * index + 1), H2Raw.request("/block")) }
            return raw
        }
        // Every admitted stream's handler runs before the 101st arrives.
        try await eventually { fixture.inFlight == 100 }
        let result = try await offPool { () -> (goAway: UInt32?, closed: Bool) in
            try raw.headers(stream: 201, H2Raw.request("/block"))
            let drained = raw.drain()
            return (drained.goAway, drained.closed)
        }
        XCTAssertEqual(result.goAway, 0x1, "GOAWAY(PROTOCOL_ERROR)")
        XCTAssertTrue(result.closed)
        XCTAssertEqual(fixture.maxRunning, 100, "the first 100 were admitted, the 101st never")
        fixture.open()
    }

    /// Rapid reset: HEADERS then RST_STREAM, over and over, against handlers
    /// that never finish. In-flight handlers stay at the per-connection bound,
    /// the reset rate ends the connection with GOAWAY, and HTTP/1.1 on
    /// another connection still answers throughout.
    func testRapidResetIsBounded() async throws {
        let fixture = H2Fixture()
        let served = try await serve(fixture)
        let socket = served.socket
        let peak = LockedBox(0)
        let outcome = try await offPool { () -> (goAway: UInt32?, closed: Bool) in
            let raw = try Self.raw(served)
            try raw.awaitSettings()
            var stream: UInt32 = 1
            for _ in 0..<1000 {
                guard (try? raw.headers(stream: stream, H2Raw.request("/block"))) != nil,
                    (try? raw.reset(stream: stream)) != nil
                else { break }
                stream += 2
            }
            let drained = raw.drain()
            peak.set(fixture.maxRunning)
            // HTTP/1.1 still answers on another connection.
            let wire = try GoldenWire.unix(socket)
            try wire.send("GET /health HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
            XCTAssertTrue(try wire.readToEOF().text.hasPrefix("HTTP/1.1 200 OK"))
            return (drained.goAway, drained.closed)
        }
        XCTAssertEqual(outcome.goAway, 0xB, "GOAWAY(ENHANCE_YOUR_CALM)")
        XCTAssertTrue(outcome.closed)
        XCTAssertLessThanOrEqual(peak.get(), 100, "never more than 100 handlers in flight")
        XCTAssertGreaterThan(peak.get(), 0)
        fixture.open()
        try await eventually { served.server.http2?.handlers(.owner) == 0 }
        XCTAssertEqual(served.server.http2?.handlers(.owner), 0, "every place came back once the handlers ended")
    }

    func testFloodsCloseTheConnection() async throws {
        var limits = HTTP2Limits(policy: Self.policy)
        limits.controlFrames.count = 100
        let served = try await serve(H2Fixture(), limits: limits)
        try await offPool {
            // CONTINUATION: a header block cut into more pieces than allowed.
            let continuation = try Self.raw(served)
            let block = continuation.block(H2Raw.request("/health") + [("x-pad", String(repeating: "p", count: 64))])
            let pieces = stride(from: 0, to: block.count, by: 8).map { block[$0..<min($0 + 8, block.count)] }
            try continuation.wire.send(H2Raw.frame(type: 0x1, flags: 0x1, stream: 1, Data(pieces[0])))
            for piece in pieces.dropFirst().dropLast() {
                try? continuation.wire.send(H2Raw.frame(type: 0x9, stream: 1, Data(piece)))
            }
            XCTAssertTrue(continuation.drain().closed, "CONTINUATION flood")

            // PING: over the control-frame bound.
            let ping = try Self.raw(served)
            for _ in 0..<200 { try? ping.ping() }
            let pinged = ping.drain()
            XCTAssertTrue(pinged.closed, "PING flood")
            XCTAssertEqual(pinged.goAway, 0xB)

            // SETTINGS: likewise.
            let settings = try Self.raw(served)
            for _ in 0..<200 { try? settings.wire.send(H2Raw.frame(type: 0x4)) }
            XCTAssertTrue(settings.drain().closed, "SETTINGS flood")

            // Empty DATA frames that never end a stream.
            let empty = try Self.raw(served)
            try empty.headers(stream: 1, Self.post, endStream: false)
            for _ in 0..<10 { try? empty.data(stream: 1, Data()) }
            XCTAssertTrue(empty.drain().closed, "empty DATA flood")
        }
    }

    func testHeaderListsOver64KiBAreRefused() async throws {
        let fixture = H2Fixture()
        let served = try await serve(fixture)
        /// A request with `padding` bytes of header, its block cut into
        /// frames under the 16 KiB frame size: what came back.
        func send(_ padding: Int) async throws -> (types: [UInt8], goAway: UInt32?, resets: Int) {
            try await offPool {
                let raw = try Self.raw(served)
                // The 64 KiB bound applies once the client acknowledged the
                // server's SETTINGS (RFC 9113 §6.5.3); before it, NIO's
                // HPACK default (16 KiB) does.
                try raw.awaitSettings()
                let block = raw.block(H2Raw.request("/health") + [("x-pad", String(repeating: "a", count: padding))])
                let pieces = stride(from: 0, to: block.count, by: 16_000).map {
                    Data(block[$0..<min($0 + 16_000, block.count)])
                }
                for (index, piece) in pieces.enumerated() {
                    let last: UInt8 = index == pieces.count - 1 ? 0x4 : 0
                    let frame =
                        index == 0
                        ? H2Raw.frame(type: 0x1, flags: 0x1 | last, stream: 1, piece)
                        : H2Raw.frame(type: 0x9, flags: last, stream: 1, piece)
                    try? raw.wire.send(frame)
                }
                // The answer's DATA, or the refusal: GOAWAY, or RST_STREAM.
                let drained = raw.drain { type, stream in
                    type == 0x7 || (stream == 1 && (type == 0x0 || type == 0x3))
                }
                return (drained.types, drained.goAway, drained.resets.count)
            }
        }
        let fine = try await send(30_000)
        XCTAssertTrue(fine.types.contains(0x0), "30 KiB of headers is answered: \(fine)")
        let refused = try await send(70_000)
        XCTAssertTrue(refused.goAway != nil || refused.resets > 0, "70 KiB is refused: \(refused)")
        XCTAssertFalse(refused.types.contains(0x0))
        XCTAssertEqual(fixture.requests.count, 1, "the 70 KiB request reached no handler")
    }

    func testRequestBodyBudgets() async throws {
        var limits = HTTP2Limits(policy: Self.policy)
        limits.streamBodyBytes = 64 * 1024
        limits.connectionBodyBytes = 100 * 1024
        let fixture = H2Fixture()
        let served = try await serve(fixture, limits: limits)
        let client = try await H2Client.unix(served.socket)
        defer { client.close() }
        let big = try await client.request(
            method: "POST", path: "/echo", headers: [("content-type", "application/json")],
            body: Data(repeating: 0x61, count: 70 * 1024))
        XCTAssertEqual(big.status, 413)
        XCTAssertEqual(
            Self.json(big)?["code"] as? String, "resource_exhausted", "the reset after it does not drop the body")
        let grpc = try await client.grpc("/micropod.v1.SystemService/Ping", Data(repeating: 0, count: 70 * 1024))
        XCTAssertEqual(grpc.grpcStatus, 8, "RESOURCE_EXHAUSTED")
        let fits = try await client.request(
            method: "POST", path: "/echo", headers: [("content-type", "application/json")],
            body: Data(repeating: 0x61, count: 60 * 1024))
        XCTAssertEqual(fits.body.count, 60 * 1024)

        // Two bodies held open at once: the second goes past the
        // connection's budget before it is buffered.
        let resets = try await offPool { () -> [(stream: UInt32, code: UInt32)] in
            let raw = try Self.raw(served)
            let post = H2Raw.request("/echo", method: "POST") + [("content-type", "application/json")]
            try raw.headers(stream: 1, post, endStream: false)
            try raw.headers(stream: 3, post, endStream: false)
            try raw.data(stream: 1, Data(repeating: 0x61, count: 16_000))
            try raw.data(stream: 1, Data(repeating: 0x61, count: 16_000))
            try raw.data(stream: 1, Data(repeating: 0x61, count: 16_000))
            try raw.data(stream: 3, Data(repeating: 0x61, count: 16_000))
            try raw.data(stream: 3, Data(repeating: 0x61, count: 16_000))
            try raw.data(stream: 3, Data(repeating: 0x61, count: 16_000))
            try raw.data(stream: 3, Data(repeating: 0x61, count: 16_000))
            return raw.drain { type, stream in type == 0x3 && stream == 3 }.resets
        }
        XCTAssertEqual(resets.first?.stream, 3)
        XCTAssertEqual(resets.first?.code, 0xB, "ENHANCE_YOUR_CALM")
    }

    func testRequestAndConnectionDeadlines() async throws {
        var policy = Self.policy
        policy.requestIdle = .milliseconds(300)
        policy.keepAliveIdle = .milliseconds(400)
        var limits = HTTP2Limits(policy: policy)
        limits.firstStreamDeadline = .milliseconds(400)
        limits.writeStall = .milliseconds(400)
        let fixture = H2Fixture()
        let served = try await serve(fixture, policy: policy, limits: limits)
        try await offPool {
            // Each request goes in its preface's write: with 400 ms first-stream
            // and idle deadlines, a client held between two writes would find
            // its connection closed before its first stream.

            // Silence mid-request: RST_STREAM(CANCEL).
            let quiet = try Self.raw(served) { $0.headersFrame(stream: 1, Self.post, endStream: false) }
            let reset = quiet.drain { type, _ in type == 0x3 }.resets
            XCTAssertEqual(reset.first?.stream, 1)
            XCTAssertEqual(reset.first?.code, 0x8, "CANCEL")

            // A connection that never opens a stream is closed.
            let started = Date()
            let idle = try Self.raw(served)
            XCTAssertTrue(idle.drain().closed, "no stream: closed")
            XCTAssertGreaterThan(Date().timeIntervalSince(started), 0.3)

            // Idle after a request: GOAWAY(NO_ERROR), then the close.
            let done = try Self.raw(served) { $0.headersFrame(stream: 1, H2Raw.request("/health")) }
            let goAway = done.drain()
            XCTAssertEqual(goAway.goAway, 0x0)
            XCTAssertTrue(goAway.closed)

            // A response the client's window never lets out: reset at the write-stall deadline.
            let stalled = try Self.raw(served, settings: [(0x4, 0)]) {
                $0.headersFrame(stream: 1, Self.post, endStream: false)
                    + H2Raw.frame(type: 0x0, flags: 0x1, stream: 1, Data(repeating: 0x61, count: 1000))
            }
            let stall = stalled.drain { type, stream in type == 0x3 && stream == 1 }.resets
            XCTAssertEqual(stall.first?.code, 0x8, "CANCEL at the write-stall deadline")
        }
    }

    /// A head refused before any handler (here a scheme that is not http),
    /// from a client that never ends its request: the answer, then
    /// RST_STREAM(NO_ERROR), so the stream is closed and the connection
    /// reaches its idle GOAWAY instead of holding its place for good.
    func testARefusedHeadThatNeverEndsIsClosed() async throws {
        var policy = Self.policy
        policy.keepAliveIdle = .milliseconds(400)
        let served = try await serve(H2Fixture(), policy: policy)
        try await offPool {
            // The head goes in the preface's write: with a 400 ms idle bound,
            // a client held between two writes would find the connection idle.
            let fields = [(":method", "GET"), (":scheme", "https"), (":path", "/health")]
            let raw = try Self.raw(served) { $0.headersFrame(stream: 1, fields, endStream: false) }
            let answer = raw.drain()
            XCTAssertEqual(answer.types.filter { $0 == 0x1 || $0 == 0x0 }, [0x1, 0x0], "the 400 and its body")
            XCTAssertEqual(answer.resets.first?.stream, 1)
            XCTAssertEqual(answer.resets.first?.code, 0x0, "NO_ERROR")
            XCTAssertEqual(answer.goAway, 0x0, "idle: GOAWAY(NO_ERROR)")
            XCTAssertTrue(answer.closed)

            // A refused head that did end its stream needs no reset.
            let ended = try Self.raw(served) { $0.headersFrame(stream: 1, fields) }
            let whole = ended.drain()
            XCTAssertTrue(whole.resets.isEmpty)
            XCTAssertEqual(whole.goAway, 0x0)
        }
        try await eventually { served.server.http2?.connections(.owner) == 0 }
        XCTAssertEqual(served.server.http2?.connections(.owner), 0, "neither connection kept its place")
    }

    /// A stream's own error (a header name in upper case, a header value
    /// with CR LF, a WINDOW_UPDATE of zero or one that overflows the window)
    /// resets that stream and leaves the connection and its other streams
    /// alone. The same WINDOW_UPDATE on stream 0 is the connection's error:
    /// GOAWAY and the close.
    func testAStreamErrorLeavesTheOtherStreamsAlone() async throws {
        let fixture = H2Fixture()
        let served = try await serve(fixture)
        let post = Self.post
        @Sendable func update(_ stream: UInt32, _ increment: UInt32) -> Data {
            H2Raw.frame(type: 0x8, stream: stream, Data(withUnsafeBytes(of: increment.bigEndian) { Array($0) }))
        }
        let cases: [(String, @Sendable (H2Raw) throws -> Void)] = [
            ("header name in upper case", { try $0.headers(stream: 3, H2Raw.request("/health") + [("X-Upper", "1")]) }),
            (
                "header value with CR LF",
                { try $0.headers(stream: 3, H2Raw.request("/health") + [("x-a", "b\r\nc: d")]) }
            ),
            (
                "WINDOW_UPDATE of zero",
                {
                    try $0.headers(stream: 3, post, endStream: false)
                    try $0.wire.send(update(3, 0))
                }
            ),
            (
                "WINDOW_UPDATE past the window",
                {
                    try $0.headers(stream: 3, post, endStream: false)
                    try $0.wire.send(update(3, 0x7FFF_FFFF))
                }
            ),
        ]
        /// A connection whose stream 1 is in its handler, held at the gate.
        func blocked() async throws -> H2Raw {
            fixture.shut()
            let entered = fixture.count
            let raw = try await offPool { () -> H2Raw in
                let raw = try Self.raw(served)
                try raw.headers(stream: 1, H2Raw.request("/block"))
                return raw
            }
            try await eventually { fixture.count > entered }
            return raw
        }
        for (name, misbehave) in cases {
            let raw = try await blocked()
            let outcome = try await offPool { () -> (resets: [UInt32], goAway: UInt32?, answered: Bool) in
                try misbehave(raw)
                let fault = raw.drain { type, _ in type == 0x3 || type == 0x7 }
                // Stream 1's answer (HEADERS then DATA) still comes, released
                // only once the fault was answered.
                fixture.open()
                let rest = raw.drain { type, stream in type == 0x7 || (type == 0x0 && stream == 1) }
                return (
                    (fault.resets + rest.resets).map(\.stream), fault.goAway ?? rest.goAway,
                    !rest.closed && rest.types.last == 0x0
                )
            }
            XCTAssertEqual(outcome.resets, [3], "\(name): only the stream at fault is reset")
            XCTAssertNil(outcome.goAway, "\(name): no GOAWAY")
            XCTAssertTrue(outcome.answered, "\(name): the other stream got its answer")
        }
        for (name, increment) in [("zero", UInt32(0)), ("past the window", 0x7FFF_FFFF)] {
            let raw = try await blocked()
            let drained = try await offPool { () -> (goAway: UInt32?, closed: Bool) in
                try raw.wire.send(update(0, increment))
                let drained = raw.drain()
                return (drained.goAway, drained.closed)
            }
            fixture.open()
            XCTAssertNotNil(drained.goAway, "WINDOW_UPDATE(0, \(name)): the connection's error")
            XCTAssertNotEqual(drained.goAway, 0)
            XCTAssertTrue(drained.closed, "WINDOW_UPDATE(0, \(name)): closed after its GOAWAY")
        }
    }

    /// The watch reads NIO's output as frames whatever the buffers' cuts.
    func testTheGoAwayWatchReadsFramesAcrossBuffers() {
        let settings = H2Raw.frame(type: 0x4)
        let data = H2Raw.frame(type: 0x0, stream: 1, Data(repeating: 0x07, count: 300))
        func goAway(_ code: UInt8) -> Data {
            H2Raw.frame(type: 0x7, Data([0, 0, 0, 0, 0, 0, 0, code]) + Data("why".utf8))
        }
        for cut in [1, 2, 9, 13, 400] {
            for (code, expected) in [(UInt8(0), false), (UInt8(1), true)] {
                let watch = HTTP2GoAwayWatch()
                let bytes = settings + data + goAway(code) + settings
                var offset = 0
                while offset < bytes.count {
                    let piece = bytes[
                        (bytes.startIndex + offset)..<min(bytes.endIndex, bytes.startIndex + offset + cut)]
                    watch.scan(ByteBuffer(bytes: piece).readableBytesView)
                    offset += cut
                }
                XCTAssertEqual(watch.sentError, expected, "cut \(cut), code \(code)")
            }
        }
    }

    /// Past the HTTP/2 connection cap a client gets SETTINGS, GOAWAY and the
    /// close; HTTP/1.1 keeps its places.
    func testTheConnectionCap() async throws {
        var limits = HTTP2Limits(policy: Self.policy)
        limits.maxConnections = 2
        let served = try await serve(H2Fixture(), limits: limits)
        let first = try await H2Client.unix(served.socket)
        let second = try await H2Client.unix(served.socket)
        defer {
            first.close()
            second.close()
        }
        _ = try await first.request(path: "/health")
        _ = try await second.request(path: "/health")
        XCTAssertEqual(served.server.http2?.connections(.owner), 2)
        let socket = served.socket
        try await offPool {
            let third = try Self.raw(served)
            let refused = third.drain()
            XCTAssertEqual(refused.types, [0x4, 0x7], "SETTINGS, GOAWAY")
            XCTAssertEqual(refused.goAway, 0xB)
            XCTAssertTrue(refused.closed)
            let wire = try GoldenWire.unix(socket)
            for _ in 0..<3 {
                try wire.send("GET /health HTTP/1.1\r\nHost: localhost\r\n\r\n")
                let reply = HTTP1GoldenBytesTests.kept("200 OK", "application/json", #"{"status":"ok"}"#)
                XCTAssertEqual(try wire.read(reply.utf8.count).text, reply, "HTTP/1.1 is kept as before")
            }
            XCTAssertEqual(served.server.keptConnections, 3, "two HTTP/2 connections and the HTTP/1.1 one")
            wire.shutdownWrite()
        }
    }

    /// A gRPC health Watch does not keep its connection out of the idle
    /// bound: one Watch per connection would otherwise hold every HTTP/2
    /// place of a listener for good, at no cost. The connection gets the
    /// idle GOAWAY and closes, and its place is free again. A stream that
    /// is still working on the same connection holds it open as before.
    func testAHealthWatchDoesNotHoldItsConnectionOpen() async throws {
        var policy = Self.policy
        // Seconds wide: the cap is seen holding while both Watches are
        // within the idle bound, however slowly a loaded host runs this.
        policy.keepAliveIdle = .seconds(5)
        var limits = HTTP2Limits(policy: policy)
        limits.maxConnections = 2
        limits.goAwayGrace = .milliseconds(300)
        let fixture = H2Fixture()
        let served = try await serve(fixture, policy: policy, limits: limits)
        let watch =
            H2Raw.request("/grpc.health.v1.Health/Watch", method: "POST") + [("content-type", "application/grpc")]
        let outcome = try await offPool { () -> (first: [UInt8], goAway: UInt32?, closed: Bool, refused: Bool) in
            let watchers = try (0..<2).map { _ in try Self.raw(served) }
            for raw in watchers {
                try raw.headers(stream: 1, watch, endStream: false)
                try raw.data(stream: 1, GRPCWire.message(Data()), endStream: true)
            }
            let status = watchers[0].drain { type, stream in type == 0x0 && stream == 1 }
            // Both places are taken while the Watches are young.
            let refused = try Self.raw(served).drain().goAway == 0xB
            let idle = watchers[0].drain()
            _ = watchers[1].drain()
            return (status.types.filter { $0 == 0x1 || $0 == 0x0 }, idle.goAway, idle.closed, refused)
        }
        XCTAssertEqual(outcome.first, [0x1, 0x0], "the Watch got its status")
        XCTAssertTrue(outcome.refused, "the cap held while both connections were within the idle bound")
        XCTAssertEqual(outcome.goAway, 0x0, "idle with nothing but a Watch: GOAWAY(NO_ERROR)")
        XCTAssertTrue(outcome.closed)
        try await eventually { served.server.http2?.connections(.owner) == 0 }
        XCTAssertEqual(served.server.http2?.connections(.owner), 0, "both places are free again")
        let client = try await H2Client.unix(served.socket)
        defer { client.close() }
        let answer = try await client.request(path: "/health")
        XCTAssertEqual(answer.status, 200, "another client is served")

        // A working stream beside the Watch keeps the connection: no GOAWAY
        // while /block runs, past the idle bound (5 s): the silence checked
        // must outlast it to mean anything.
        let held = try await offPool { () -> (goAway: UInt32?, closed: Bool) in
            let raw = try Self.raw(served)
            try raw.headers(stream: 1, watch, endStream: false)
            try raw.data(stream: 1, GRPCWire.message(Data()), endStream: true)
            try raw.headers(stream: 3, H2Raw.request("/block"))
            let drained = raw.drain(timeout: 8)
            return (drained.goAway, drained.closed)
        }
        XCTAssertNil(held.goAway, "a stream still working holds the connection")
        XCTAssertFalse(held.closed)
        fixture.open()
    }

    /// A client that never opens its flow-control window cannot take its
    /// answers. Their handlers have returned, so they hold no handler place:
    /// other clients of the listener are still served. (They held one until
    /// the write-stall deadline, and three such connections refused every
    /// other HTTP/2 client of the listener.)
    func testAnswersTheClientDoesNotTakeHoldNoHandlerPlace() async throws {
        var limits = HTTP2Limits(policy: Self.policy)
        limits.handlersPerListener = 4
        let fixture = H2Fixture()
        let served = try await serve(fixture, limits: limits)
        let ping =
            H2Raw.request("/micropod.v1.SystemService/Ping", method: "POST") + [
                ("content-type", "application/grpc")
            ]
        let stalled = try await offPool { () -> H2Raw in
            let raw = try Self.raw(served, settings: [(0x4, 0)])
            try raw.awaitSettings()
            // One at a time: an answer's HEADERS is written once its handler
            // returned and gave its place back (or kept it), so none is
            // refused for the four places themselves; a refusal (RST_STREAM)
            // ends the wait too.
            func answered(_ stream: UInt32) {
                _ = raw.drain { type, id in id == stream && (type == 0x1 || type == 0x3) }
            }
            for index in 0..<6 {
                let stream = UInt32(2 * index + 1)
                try raw.headers(stream: stream, H2Raw.request("/health"))
                answered(stream)
            }
            for stream in [UInt32(13), 15] {
                try raw.headers(stream: stream, ping, endStream: false)
                try raw.data(stream: stream, GRPCWire.message(Data()), endStream: true)
                answered(stream)
            }
            return raw
        }
        XCTAssertEqual(fixture.count, 8, "every stalled request reached its handler")
        XCTAssertEqual(served.server.http2?.handlers(.owner), 0, "answers waiting for a window hold no handler place")
        let client = try await H2Client.unix(served.socket)
        defer { client.close() }
        let health = try await client.request(path: "/health")
        XCTAssertEqual(health.status, 200, "another client is served: \(String(describing: health.reset))")
        let grpc = try await client.grpc("/micropod.v1.SystemService/Ping", Data())
        XCTAssertEqual(grpc.grpcStatus, 0)
        withExtendedLifetime(stalled) {}
    }

    /// The answers a connection has not taken are bounded: past
    /// `unsentResponseBytes` an answer keeps its handler place until it is
    /// written, so a connection cannot park answers in memory without end.
    func testUnsentAnswersPastTheirBoundKeepTheirHandlerPlace() async throws {
        var limits = HTTP2Limits(policy: Self.policy)
        limits.unsentResponseBytes = 1_000
        limits.goAwayGrace = .milliseconds(300)
        let fixture = H2Fixture()
        let served = try await serve(fixture, limits: limits)
        let stalled = try await offPool { () -> H2Raw in
            let raw = try Self.raw(served, settings: [(0x4, 0)])
            try raw.awaitSettings()
            for index in 0..<3 { try raw.headers(stream: UInt32(2 * index + 1), H2Raw.request("/big?bytes=400")) }
            // An answer's HEADERS is written once its place was given back
            // or kept: with all three in, the count of places is final.
            var heads: Set<UInt32> = []
            _ = raw.drain { type, stream in
                if type == 0x1 { heads.insert(stream) }
                return heads.count == 3
            }
            return raw
        }
        XCTAssertEqual(fixture.count, 3)
        XCTAssertEqual(served.server.http2?.handlers(.owner), 1, "two answers fit the bound, the third keeps its place")
        stalled.wire.shutdownWrite()
        try await eventually { served.server.http2?.handlers(.owner) == 0 }
        XCTAssertEqual(served.server.http2?.handlers(.owner), 0, "released when the connection went")
    }

    /// The soak meter counts what NIO's control-frame bound counts.
    func testTheControlFrameMeterCountsAClientsPings() async throws {
        var limits = HTTP2Limits(policy: Self.policy)
        limits.logControlFrames = true
        let served = try await serve(H2Fixture(), limits: limits)
        try await offPool {
            let raw = try Self.raw(served)
            for _ in 0..<40 { try raw.ping() }
            // Every PING was read, and counted, once its ACK came back.
            var pongs = 0
            _ = raw.drain { type, _ in
                if type == 0x6 { pongs += 1 }
                return pongs == 40
            }
            raw.wire.shutdownWrite()
            _ = raw.drain()
        }
        try await eventually { HTTP2ControlFrameMeter.lastPeak.value >= 40 }
        XCTAssertEqual(HTTP2ControlFrameMeter.lastPeak.value, 42, "40 PINGs, SETTINGS and its ACK")
    }

    /// `stop()` sends GOAWAY; the unary call in flight is still answered.
    func testStopSendsGoAwayAndAnswersTheCallInFlight() async throws {
        let fixture = H2Fixture()
        var limits = HTTP2Limits(policy: Self.policy)
        // A failure bound: the call is answered as soon as its gate opens.
        limits.goAwayGrace = .seconds(30)
        let served = try await serve(fixture, limits: limits)
        let client = try await H2Client.unix(served.socket)
        defer { client.close() }
        defer { fixture.open() }
        // In its handler, held at the fixture's gate, when the server stops.
        let call = Task { try await client.request(path: "/block") }
        try await eventually { fixture.inFlight == 1 }
        XCTAssertEqual(fixture.inFlight, 1)
        served.server.stop()
        fixture.open()
        let answer = try await call.value
        XCTAssertEqual(answer.status, 200)
        XCTAssertEqual(String(decoding: answer.body, as: UTF8.self), "unblocked")
    }

    /// A client that sends its requests and ends its side (shutdown
    /// SHUT_WR, as `nc -N` and socat do at end of input) is answered, as on
    /// HTTP/1.1, then gets GOAWAY and the close.
    func testAClientThatHalfClosesIsStillAnswered() async throws {
        let fixture = H2Fixture()
        var limits = HTTP2Limits(policy: Self.policy)
        // A failure bound: the request in flight at the half-close is
        // answered, and the connection closed, as soon as it is done.
        limits.goAwayGrace = .seconds(30)
        let served = try await serve(fixture, limits: limits)
        for path in ["/health", "/slow?ms=300"] {
            let drained = try await offPool { () -> (types: [UInt8], goAway: UInt32?, closed: Bool) in
                let raw = try Self.raw(served)
                try raw.headers(stream: 1, H2Raw.request(path))
                raw.wire.shutdownWrite()
                let drained = raw.drain()
                return (drained.types, drained.goAway, drained.closed)
            }
            XCTAssertEqual(
                drained.types.filter { $0 == 0x1 || $0 == 0x0 }, [0x1, 0x0], "\(path): HEADERS and DATA came back")
            XCTAssertEqual(drained.goAway, 0x0, "\(path): GOAWAY(NO_ERROR)")
            XCTAssertTrue(drained.closed, path)
        }
        try await eventually { served.server.http2?.connections(.owner) == 0 }
        XCTAssertEqual(served.server.http2?.connections(.owner), 0)
    }

    /// A request the client ended its side without finishing can never be
    /// answered: its connection closes within the GOAWAY grace.
    func testAHalfClosedConnectionWithAnUnfinishedRequestClosesWithinTheGrace() async throws {
        var limits = HTTP2Limits(policy: Self.policy)
        limits.goAwayGrace = .milliseconds(300)
        let served = try await serve(H2Fixture(), limits: limits)
        let started = Date()
        let closed = try await offPool { () -> Bool in
            let raw = try Self.raw(served)
            try raw.headers(stream: 1, Self.post, endStream: false)
            raw.wire.shutdownWrite()
            return raw.drain().closed
        }
        XCTAssertTrue(closed)
        // The grace (300 ms), not the request's 30 s idle bound (which would
        // reset the stream and so close the connection) nor the idle one.
        XCTAssertLessThan(Date().timeIntervalSince(started), 15)
    }

    /// The socketpair bridge leaves no descriptor behind, and carries a
    /// large response intact to a reader that takes it slowly.
    func testTheBridgeReturnsEveryDescriptor() async throws {
        let served = try await serve(H2Fixture())
        func descriptors() -> Int {
            (try? FileManager.default.contentsOfDirectory(atPath: "/dev/fd").count) ?? -1
        }
        let warm = try await H2Client.unix(served.socket)
        _ = try await warm.request(path: "/health")
        warm.close()
        try await eventually { served.server.http2?.openConnections == 0 }
        let before = descriptors()
        for _ in 0..<200 {
            let client = try await H2Client.unix(served.socket)
            let health = try await client.request(path: "/health")
            XCTAssertEqual(health.status, 200)
            client.close()
        }
        try await eventually { served.server.http2?.openConnections == 0 && HTTP2Bridge.live.value == 0 }
        XCTAssertEqual(served.server.http2?.openConnections, 0)
        XCTAssertEqual(HTTP2Bridge.live.value, 0)
        try await eventually { descriptors() <= before }
        let after = descriptors()
        XCTAssertLessThanOrEqual(after, before, "200 connections later, no descriptor is left open")
    }

    /// A client that opened its windows wide, asked for more than its
    /// socket holds (but no more than the bridge's socketpair does) and
    /// then stopped reading: the response left NIO, so the connection goes
    /// idle, gets its GOAWAY and NIO's side closes, while a send to the
    /// client never completes. The client's connection is cancelled after
    /// `closeDrain` all the same, and holds its places until then.
    func testAClientThatStoppedReadingIsCutOffAfterTheCloseDrain() async throws {
        var policy = Self.policy
        // Seconds wide, however slowly a loaded host runs the test: the
        // connection is seen open before its idle GOAWAY, and its places
        // still held after NIO's side closed, before `closeDrain` cuts it.
        policy.keepAliveIdle = .seconds(3)
        var limits = HTTP2Limits(policy: policy)
        limits.goAwayGrace = .milliseconds(200)
        limits.closeDrain = .seconds(10)
        let served = try await serve(H2Fixture(), policy: policy, limits: limits)
        let http2 = try XCTUnwrap(served.server.http2)

        let raw = try await offPool { () -> H2Raw in
            let raw = try Self.raw(served, settings: [(0x4, 0x7FFF_FFFF)])
            var one: Int32 = 1
            setsockopt(raw.wire.fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
            // The connection's window too, as far as it goes.
            let increment = UInt32(0x7FFF_FFFF - 65_535)
            try raw.wire.send(H2Raw.frame(type: 0x8, Data(withUnsafeBytes(of: increment.bigEndian) { Array($0) })))
            try raw.headers(stream: 1, H2Raw.request("/big?bytes=\(128 * 1024)"))
            return raw
        }
        try await eventually { http2.openConnections == 1 }
        XCTAssertEqual(http2.openConnections, 1)
        try await eventually { http2.openConnections == 0 }
        XCTAssertEqual(http2.openConnections, 0, "NIO's side closed")
        XCTAssertEqual(http2.connections(.owner), 1, "the client's descriptor is still open: so is its place")
        XCTAssertEqual(served.server.keptConnections, 1)

        // Still nothing read: a write fails once the server closed its
        // descriptor (a failure bound well past `closeDrain`).
        let closed = try await offPool { () -> Bool in
            let ping = H2Raw.frame(type: 0x6, Data(count: 8))
            let deadline = Date().addingTimeInterval(30)
            while Date() < deadline {
                let sent = ping.withUnsafeBytes { send(raw.wire.fd, $0.baseAddress, $0.count, MSG_DONTWAIT) }
                if sent < 0, errno == EPIPE || errno == ECONNRESET { return true }
                usleep(20_000)
            }
            return false
        }
        XCTAssertTrue(closed, "the client's connection was cancelled without its reading a byte")
        try await eventually { http2.connections(.owner) == 0 && served.server.keptConnections == 0 }
        XCTAssertEqual(http2.connections(.owner), 0)
        XCTAssertEqual(served.server.keptConnections, 0)
    }

    /// A client with its windows wide open that asks for more than the
    /// bridge's socketpair holds.
    private static func wideOpen(_ served: Served, bytes: Int) throws -> H2Raw {
        let raw = try raw(served, settings: [(0x4, 0x7FFF_FFFF)])
        var one: Int32 = 1
        setsockopt(raw.wire.fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
        let increment = UInt32(0x7FFF_FFFF - 65_535)
        try raw.wire.send(H2Raw.frame(type: 0x8, Data(withUnsafeBytes(of: increment.bigEndian) { Array($0) })))
        try raw.headers(stream: 1, H2Raw.request("/big?bytes=\(bytes)"))
        return raw
    }

    /// A client that stops reading in the middle of a response larger than
    /// the bridge's socketpair holds: the socket toward it is full, so the
    /// stream's RST_STREAM at `writeStall` is never written, the stream
    /// never ends and the connection never goes idle (no GOAWAY, no close).
    /// `connectionWriteStall` cancels its connection all the same, and its
    /// places and descriptors come back.
    func testAClientThatStopsReadingMidResponseIsCutOffAtTheConnectionWriteStall() async throws {
        var limits = HTTP2Limits(policy: Self.policy)
        limits.writeStall = .milliseconds(300)
        // Seconds wide: the connection is seen still open past the stream's
        // own deadline, however slowly a loaded host runs the test.
        limits.connectionWriteStall = .seconds(10)
        let fixture = H2Fixture()
        let served = try await serve(fixture, limits: limits)
        let http2 = try XCTUnwrap(served.server.http2)
        func descriptors() -> Int {
            (try? FileManager.default.contentsOfDirectory(atPath: "/dev/fd").count) ?? -1
        }
        // The event loops and their descriptors exist before the count.
        let warm = try await H2Client.unix(served.socket)
        _ = try await warm.request(path: "/health")
        warm.close()
        try await eventually { http2.connections(.owner) == 0 && HTTP2Bridge.live.value == 0 }
        XCTAssertEqual(http2.connections(.owner), 0)
        let before = descriptors()
        let asked = fixture.count

        let raw = try await offPool { try Self.wideOpen(served, bytes: 4 << 20) }
        // The handler returned: the response's write, and the stream's
        // write-stall clock, start then.
        try await eventually { http2.openConnections == 1 && fixture.count > asked && fixture.inFlight == 0 }
        XCTAssertEqual(http2.openConnections, 1)
        // Past the stream's own deadline the connection is still there.
        try await Task.sleep(for: .milliseconds(700))
        XCTAssertEqual(http2.openConnections, 1, "the stream's write stall does not end the connection")
        XCTAssertEqual(http2.connections(.owner), 1)
        XCTAssertEqual(served.server.keptConnections, 1)

        // Still nothing read: a write fails once the server closed its
        // descriptor (a failure bound well past the stall). Every PING is
        // answered into NIO's buffer, so they go out slowly enough to stay
        // far below its bound on buffered control frames.
        let closed = try await offPool { () -> Bool in
            let ping = H2Raw.frame(type: 0x6, Data(count: 8))
            let deadline = Date().addingTimeInterval(30)
            while Date() < deadline {
                let sent = ping.withUnsafeBytes { send(raw.wire.fd, $0.baseAddress, $0.count, MSG_DONTWAIT) }
                if sent < 0, errno == EPIPE || errno == ECONNRESET { return true }
                usleep(100_000)
            }
            return false
        }
        XCTAssertTrue(closed, "the client's connection was cancelled without its reading past the stall")
        try await eventually {
            http2.connections(.owner) == 0 && served.server.keptConnections == 0 && http2.openConnections == 0
                && HTTP2Bridge.live.value == 0
        }
        XCTAssertEqual(http2.connections(.owner), 0, "its connection count is given back")
        XCTAssertEqual(served.server.keptConnections, 0, "and its kept place")
        XCTAssertEqual(http2.openConnections, 0, "NIO's side closed")
        XCTAssertEqual(HTTP2Bridge.live.value, 0)
        // The client's own end is this process's too, and still open.
        try await eventually { descriptors() <= before + 1 }
        let after = descriptors()
        XCTAssertLessThanOrEqual(after, before + 1, "the server's three descriptors are closed")
        // The places are given back once: the next connection counts as one.
        let next = try await H2Client.unix(served.socket)
        defer { next.close() }
        let health = try await next.request(path: "/health")
        XCTAssertEqual(health.status, 200)
        XCTAssertEqual(http2.connections(.owner), 1)
        XCTAssertEqual(served.server.keptConnections, 1)
        withExtendedLifetime(raw) {}
    }

    /// A reader that keeps reading is not cut off, however long its
    /// response takes: every send the client's socket completes restarts
    /// the clock. The bridge's clock is the test's own. It stands still
    /// while the test reads, however slowly a loaded machine runs either
    /// side, and moves on by 0.9 of the stall bound each time the bridge
    /// marks progress, so the response spans dozens of stall bounds with no
    /// stall ever due. A bridge that stopped marking progress while the
    /// client reads fails it (30 s without a mark), rather than freezing the
    /// clock; testAReaderThatStopsIsCutOffOnceTheStallBoundPasses is the
    /// other half, on the same clock.
    func testASlowReaderThatKeepsReadingIsNotCutOff() async throws {
        let clock = ManualStallClock()
        var limits = HTTP2Limits(policy: Self.policy)
        limits.connectionWriteStall = .seconds(1)
        limits.stallClock = clock.clock
        let served = try await serve(H2Fixture(), limits: limits)
        let http2 = try XCTUnwrap(served.server.http2)
        let size = 4 << 20
        let (raw, taken, ended, unmarked) = try await offPool { () -> (H2Raw, Int, Bool, Bool) in
            let raw = try Self.wideOpen(served, bytes: size)
            var taken = 0
            var bytes = [UInt8](repeating: 0, count: 64 * 1024)
            var lastAdvance = Date()
            while taken < size {
                var poller = pollfd(fd: raw.wire.fd, events: Int16(POLLIN), revents: 0)
                // Only a hang guard: no stall can come due while the test reads.
                guard poll(&poller, 1, 60_000) > 0 else { return (raw, taken, false, false) }
                let count = Darwin.read(raw.wire.fd, &bytes, bytes.count)
                if count <= 0 { return (raw, taken, true, false) }
                taken += count
                if clock.advanceAfterProgress(by: .milliseconds(900)) {
                    lastAdvance = Date()
                } else if Date().timeIntervalSince(lastAdvance) > 30 {
                    return (raw, taken, false, true)
                }
            }
            return (raw, taken, false, false)
        }
        XCTAssertFalse(unmarked, "the bridge marked no progress for 30 s while the client took \(taken) bytes")
        XCTAssertFalse(ended, "the connection was closed after \(taken) bytes")
        XCTAssertGreaterThanOrEqual(taken, size, "the whole response arrived")
        XCTAssertGreaterThanOrEqual(clock.elapsed, .seconds(10), "over many stall bounds")
        XCTAssertEqual(http2.openConnections, 1)
        XCTAssertEqual(http2.connections(.owner), 1)
        withExtendedLifetime(raw) {}
    }

    /// A client that stops reading is cut off once the stall bound has
    /// passed since the bridge last marked progress, and not before. The
    /// clock stands still until the bridge is blocked on a send the client
    /// never takes (no progress for a while, a check armed); it then moves
    /// 0.9 of the bound (nothing can be due) and on in half bounds, each due
    /// check run before the next step, until the connection closes.
    func testAReaderThatStopsIsCutOffOnceTheStallBoundPasses() async throws {
        let clock = ManualStallClock()
        var limits = HTTP2Limits(policy: Self.policy)
        limits.connectionWriteStall = .seconds(1)
        limits.stallClock = clock.clock
        let served = try await serve(H2Fixture(), limits: limits)
        let http2 = try XCTUnwrap(served.server.http2)
        // Windows wide open, nothing read: the client's socket fills and the
        // bridge's last send stays outstanding.
        let raw = try await offPool { try Self.wideOpen(served, bytes: 4 << 20) }
        var marks = clock.marks
        var quiet = 0
        for _ in 0..<1500 where quiet < 15 {
            try await Task.sleep(for: .milliseconds(20))
            let now = clock.marks
            quiet = now == marks && clock.armedChecks > 0 ? quiet + 1 : 0
            marks = now
        }
        XCTAssertEqual(quiet, 15, "the bridge never settled on a send the client does not take")
        try await clock.advanceAndRunDueChecks(by: .milliseconds(900))
        XCTAssertEqual(http2.openConnections, 1, "cut before a whole stall bound passed")
        // The age of the bridge's progress when each step's checks ran (the
        // cut's own cancellation completes sends, and marks progress, after).
        var since: TimeAmount?
        for _ in 0..<20 where since == nil {
            let age = try await clock.advanceAndRunDueChecks(by: .milliseconds(500))
            for _ in 0..<100 where http2.openConnections != 0 { try await Task.sleep(for: .milliseconds(20)) }
            if http2.openConnections == 0 { since = age }
        }
        let cut = try XCTUnwrap(since, "no cut within 10 stall bounds of a client that reads nothing")
        XCTAssertGreaterThanOrEqual(cut, .seconds(1), "cut before a whole stall bound passed without progress")
        try await eventually { served.server.keptConnections == 0 }
        XCTAssertEqual(served.server.keptConnections, 0, "the cut connection gave its place back")
        withExtendedLifetime(raw) {}
    }

    /// A response far larger than the client's windows and the bridge's
    /// buffers (12 MiB, three times the 4 MiB of unsent response bytes the
    /// bridge holds) arrives whole, over the bridge and NIO's flow control.
    func testALargeResponseArrivesWhole() async throws {
        let served = try await serve(H2Fixture())
        let client = try await H2Client.unix(served.socket)
        defer { client.close() }
        let size = 12 * 1024 * 1024
        let answer = try await client.request(path: "/big?bytes=\(size)", timeout: .seconds(60))
        XCTAssertEqual(answer.status, 200)
        XCTAssertEqual(answer.body.count, size)
        XCTAssertEqual(answer.body, Data((0..<size).map { UInt8(truncatingIfNeeded: $0 &* 31) }))
    }
}

/// A stall clock only the test moves. Every read of `now` is the bridge
/// marking progress (a send handed over with none outstanding, or a send
/// completed) at the current time; a check armed for a deadline runs on its
/// event loop once the time reaches it.
final class ManualStallClock: @unchecked Sendable {
    private struct Armed {
        var id: Int
        var deadline: NIODeadline
        var loop: any EventLoop
        var check: @Sendable () -> Void
    }

    private let lock = NSLock()
    private let start = NIODeadline.uptimeNanoseconds(1_000_000_000)
    private var time = NIODeadline.uptimeNanoseconds(1_000_000_000)
    /// The time of the bridge's latest progress, and how many it marked.
    private var marked: NIODeadline?
    private var markCount = 0
    private var armed: [Armed] = []
    private var nextID = 0

    var elapsed: TimeAmount { lock.withLock { time - start } }
    /// Progress the bridge has marked so far.
    var marks: Int { lock.withLock { markCount } }
    /// Checks armed and not yet due.
    var armedChecks: Int { lock.withLock { armed.count } }

    var clock: HTTP2StallClock {
        HTTP2StallClock(
            now: { [self] in
                lock.withLock {
                    marked = time
                    markCount += 1
                    return time
                }
            },
            schedule: { [self] loop, deadline, check in
                let id = lock.withLock { () -> Int in
                    nextID += 1
                    armed.append(Armed(id: nextID, deadline: deadline, loop: loop, check: check))
                    return nextID
                }
                return { [self] in lock.withLock { armed.removeAll { $0.id == id } } }
            })
    }

    /// Moves the time on by amount if the bridge marked progress at the
    /// current time, so the latest progress is never more than amount behind
    /// it. (Advancing on any progress seen since the last advance would not
    /// do: progress marked just before an advance, and seen after it, would
    /// move the time on twice from one mark.)
    @discardableResult
    func advanceAfterProgress(by amount: TimeAmount) -> Bool {
        let (moved, due) = lock.withLock { () -> (Bool, [Armed]) in
            guard marked == time else { return (false, []) }
            time = time + amount
            let due = armed.filter { $0.deadline <= time }
            armed.removeAll { $0.deadline <= time }
            return (true, due)
        }
        for item in due { item.loop.execute(item.check) }
        return moved
    }

    /// Moves the time on by amount, and returns once every check that came
    /// due has run on its event loop; returns how long before the new time
    /// the bridge last marked progress. A mark between then and a check
    /// running only makes the check see newer progress.
    @discardableResult
    func advanceAndRunDueChecks(by amount: TimeAmount) async throws -> TimeAmount? {
        let (due, age) = lock.withLock { () -> ([Armed], TimeAmount?) in
            time = time + amount
            let due = armed.filter { $0.deadline <= time }
            armed.removeAll { $0.deadline <= time }
            return (due, marked.map { time - $0 })
        }
        for item in due { try await item.loop.submit(item.check).get() }
        return age
    }
}
