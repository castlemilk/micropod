import CryptoKit
import Darwin
import Foundation
import MicropodCore
import NIOCore
import NIOPosix
import XCTest

@testable import MicropodRuntime

private func readAllFromFD(_ fd: Int32) throws -> Data {
    var out = Data()
    var buf = [UInt8](repeating: 0, count: 64 * 1024)
    while true {
        let n = Darwin.read(fd, &buf, buf.count)
        if n == 0 { break }
        if n < 0 {
            if errno == EINTR { continue }
            throw POSIXError(.init(rawValue: errno) ?? .EIO)
        }
        out.append(contentsOf: buf[0..<n])
    }
    return out
}

final class PortForwardingParityTests: XCTestCase {

    // MARK: - Default Bind Scope & Explicit Capability Gating (#174)

    func testDefaultBindScopeAndExplicitIPv4ParityAcrossEngines() throws {
        // Sandbox PortForward defaults to loopback 127.0.0.1.
        let defaultForward = try PortForward.parse("8080:80")
        XCTAssertEqual(defaultForward, PortForward(hostIP: "127.0.0.1", hostPort: 8080, guestPort: 80))

        // Explicit /tcp suffix and explicit IPv4 addresses are preserved.
        XCTAssertEqual(
            try PortForward.parse("8080:80/tcp"),
            PortForward(hostIP: "127.0.0.1", hostPort: 8080, guestPort: 80))
        XCTAssertEqual(
            try PortForward.parse("0.0.0.0:9090:90"),
            PortForward(hostIP: "0.0.0.0", hostPort: 9090, guestPort: 90))
        XCTAssertEqual(
            try PortForward.parse("127.0.0.1:5432:5432/tcp"),
            PortForward(hostIP: "127.0.0.1", hostPort: 5432, guestPort: 5432))

        // NativeConfigBuilder published ports explicitly map nil/empty hostIP -> 0.0.0.0
        // (matching Docker `-p host:guest`) while retaining explicit 127.0.0.1.
        let nativePorts = try NativeConfigBuilder.publishedPorts([
            PortSpec(hostPort: 8080, containerPort: 80, hostIP: nil),
            PortSpec(hostPort: 8443, containerPort: 443, hostIP: "127.0.0.1"),
        ])
        XCTAssertEqual(nativePorts.count, 2)
        if case .object(let first) = nativePorts[0] {
            XCTAssertEqual(first["hostAddress"], .string("0.0.0.0"))
        } else {
            XCTFail("Expected published port object")
        }
        if case .object(let second) = nativePorts[1] {
            XCTAssertEqual(second["hostAddress"], .string("127.0.0.1"))
        } else {
            XCTFail("Expected published port object")
        }
    }

    func testCapabilityGatedUDPAndIPv6LiteralsAreRejected() {
        let unsupported = [
            "5353:53/udp",
            "127.0.0.1:5353:53/udp",
            "8080:80/sctp",
            "[::1]:8080:80",
            "::1:8080:80",
            ":::8080:80",
            "localhost:8080:80",
            "0:80",
            "8080:0",
            "70000:80",
            "8080",
        ]
        for spec in unsupported {
            XCTAssertThrowsError(try PortForward.parse(spec), "Expected '\(spec)' to be rejected") { error in
                XCTAssertTrue("\(error)".contains("invalidArgument"), "Unexpected error for '\(spec)': \(error)")
            }
        }
    }

    // MARK: - Bind Conflict, Restart Rebind, Churn, Backpressure & Half-Close

    private final class EchoHalfCloseHandler: ChannelInboundHandler, @unchecked Sendable {
        typealias InboundIn = ByteBuffer
        typealias OutboundOut = ByteBuffer

        private var buffered = ByteBuffer()

        func channelRead(context: ChannelHandlerContext, data: NIOAny) {
            var buf = unwrapInboundIn(data)
            buffered.writeBuffer(&buf)
        }

        func userInboundEventTriggered(context: ChannelHandlerContext, event: Any) {
            if let evt = event as? ChannelEvent, evt == .inputClosed {
                // Respond ONLY after receiving client's TCP FIN (proves half-close propagation).
                var out = context.channel.allocator.buffer(capacity: buffered.readableBytes + 4)
                out.writeString("ACK:")
                out.writeBuffer(&buffered)
                let channel = context.channel
                channel.writeAndFlush(out).whenComplete { _ in
                    channel.close(promise: nil)
                }
            }
        }
    }

    private final class StreamEchoHandler: ChannelInboundHandler, @unchecked Sendable {
        typealias InboundIn = ByteBuffer
        typealias OutboundOut = ByteBuffer

        func channelRead(context: ChannelHandlerContext, data: NIOAny) {
            context.writeAndFlush(data, promise: nil)
        }
    }

    private func connectLoopback(port: UInt16) throws -> Int32 {
        let fd = Darwin.socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        var addr = sockaddr_in()
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = port.bigEndian
        inet_pton(AF_INET, "127.0.0.1", &addr.sin_addr)
        let res = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
            }
        }
        guard res == 0 else {
            let code = errno
            Darwin.close(fd)
            throw POSIXError(.init(rawValue: code) ?? .ECONNREFUSED)
        }
        return fd
    }

    private func writeAll(fd: Int32, data: Data) throws {
        var offset = 0
        try data.withUnsafeBytes { raw in
            while offset < raw.count {
                let w = Darwin.write(fd, raw.baseAddress!.advanced(by: offset), raw.count - offset)
                if w < 0 {
                    if errno == EINTR { continue }
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
                offset += w
            }
        }
    }

    func testBindConflictFailsCleanlyAndStopAllowsImmediateRebind() async throws {
        let group = MultiThreadedEventLoopGroup.singleton
        let upstream = try await ServerBootstrap(group: group)
            .childChannelInitializer { ch in ch.pipeline.addHandler(StreamEchoHandler()) }
            .bind(host: "127.0.0.1", port: 0)
            .get()
        defer { upstream.close(promise: nil) }
        let upstreamPort = UInt16(try XCTUnwrap(upstream.localAddress?.port))

        // Grab an ephemeral free port, release it, then bind SandboxForwarding on it.
        let probe = try await ServerBootstrap(group: group).bind(host: "127.0.0.1", port: 0).get()
        let hostPort = UInt16(try XCTUnwrap(probe.localAddress?.port))
        try await probe.close().get()

        let forwarder1 = SandboxForwarding()
        try forwarder1.listen(on: "127.0.0.1", hostPort, to: "127.0.0.1", upstreamPort)

        // Second forwarder on the exact same 127.0.0.1:hostPort must fail cleanly with bind conflict.
        let forwarder2 = SandboxForwarding()
        XCTAssertThrowsError(
            try forwarder2.listen(on: "127.0.0.1", hostPort, to: "127.0.0.1", upstreamPort)
        ) { error in
            XCTAssertTrue("\(error)".contains("unavailable"), "Unexpected bind conflict error: \(error)")
        }

        // Stopping forwarder1 releases the socket so restart rebind on the exact same port succeeds.
        forwarder1.stop()
        let forwarder3 = SandboxForwarding()
        defer { forwarder3.stop() }
        try forwarder3.listen(on: "127.0.0.1", hostPort, to: "127.0.0.1", upstreamPort)

        let fd = try connectLoopback(port: hostPort)
        defer { Darwin.close(fd) }
        let msg = Data("rebound-ok".utf8)
        try writeAll(fd: fd, data: msg)
        var recvBuf = [UInt8](repeating: 0, count: 64)
        let n = Darwin.read(fd, &recvBuf, recvBuf.count)
        XCTAssertEqual(Data(recvBuf.prefix(max(0, n))), msg)
    }

    func testConnectionChurnBackpressureAndHalfCloseWithoutLeaks() async throws {
        let group = MultiThreadedEventLoopGroup.singleton
        let upstream = try await ServerBootstrap(group: group)
            .childChannelOption(.allowRemoteHalfClosure, value: true)
            .childChannelInitializer { ch in ch.pipeline.addHandler(EchoHalfCloseHandler()) }
            .bind(host: "127.0.0.1", port: 0)
            .get()
        defer { upstream.close(promise: nil) }
        let upstreamPort = UInt16(try XCTUnwrap(upstream.localAddress?.port))

        let clients = NativePortClients()
        let listener = try await SandboxForwarding.relay(
            on: "127.0.0.1", port: 0, to: "127.0.0.1", port: upstreamPort, clients: clients
        ).get()
        let relayPort = UInt16(try XCTUnwrap(listener.localAddress?.port))

        // 1. 250-connection churn + TCP half-close (SHUT_WR) verification.
        for i in 0..<250 {
            let fd = try connectLoopback(port: relayPort)
            defer { Darwin.close(fd) }
            let payload = Data("churn-\(i)".utf8)
            try writeAll(fd: fd, data: payload)
            XCTAssertEqual(Darwin.shutdown(fd, SHUT_WR), 0)
            let response = try readAllFromFD(fd)
            XCTAssertEqual(response, Data("ACK:churn-\(i)".utf8))
        }

        // 2. Large 4 MiB backpressure transfer across NIO high/low write watermarks with half-close.
        var block = [UInt8](repeating: 0, count: 4096)
        for i in 0..<block.count {
            block[i] = UInt8((i * 17 + 3) & 0xFF)
        }
        var largePayload = Data(capacity: 4 * 1024 * 1024)
        for _ in 0..<1024 {
            largePayload.append(contentsOf: block)
        }
        let expectedDigest = SHA256.hash(data: Data("ACK:".utf8) + largePayload)
        let largeFD = try connectLoopback(port: relayPort)
        defer { Darwin.close(largeFD) }

        // Read concurrently while writing so TCP buffers never deadlock under backpressure.
        let readFD = largeFD
        let readTask = Task.detached { () throws -> Data in
            try readAllFromFD(readFD)
        }
        try writeAll(fd: largeFD, data: largePayload)
        XCTAssertEqual(Darwin.shutdown(largeFD, SHUT_WR), 0)
        let receivedLarge = try await readTask.value
        XCTAssertEqual(receivedLarge.count, largePayload.count + 4)
        XCTAssertEqual(SHA256.hash(data: receivedLarge), expectedDigest)

        // 3. Clean teardown closes listener & revokes active relays so late connections are refused.
        try await listener.close().get()
        clients.close()
        XCTAssertThrowsError(try connectLoopback(port: relayPort))
    }
}
