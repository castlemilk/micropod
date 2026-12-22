import Darwin
import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// Qualification suite covering:
/// - #141: Guest vsock binary framing, oversized frame rejection, half-close, cancellation, and ping/run round-trips
/// - #145: Isolated VM security profile (offline default, host-only egress, loopback port forwarding, overlay isolation)
/// - #151: Keychain / credential-helper interoperability and zero secret leakage into CLI args or error strings
/// - #165: Shared-mount path normalization, reserved-path/mode validation, and mode-migration safety across engines
final class ProtocolSandboxCredsMountQualificationTests: XCTestCase {
    private var scratch: URL!

    override func setUpWithError() throws {
        scratch = URL(fileURLWithPath: "/tmp/mp-qual-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: scratch, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: scratch)
    }

    // MARK: - #141 Guest protocol framing, oversized payloads, half-close & cancellation

    func testVsockFrameDecodingRejectsOversizedAndHandlesHalfClose() throws {
        var fds: [Int32] = [-1, -1]
        XCTAssertEqual(socketpair(AF_UNIX, SOCK_STREAM, 0, &fds), 0)
        defer {
            Darwin.close(fds[0])
            Darwin.close(fds[1])
        }

        // Valid frame round-trip.
        let valid = HVFVsockExecClient.encodeFrame(type: HVFVsockExecClient.framePong, payload: Data("ok".utf8))
        valid.withUnsafeBytes { raw in
            _ = Darwin.write(fds[0], raw.baseAddress!, raw.count)
        }
        XCTAssertEqual(
            HVFVsockExecClient.readFrameResult(fd: fds[1]),
            .frame(HVFVsockExecClient.framePong, Data("ok".utf8)))

        // Oversized header (> 4 MiB) must be rejected without allocating or collapsing into EOF.
        var bigHeader = Data([0x11])
        var tooBig = (HVFVsockExecClient.maxFramePayloadBytes + 1).bigEndian
        withUnsafeBytes(of: &tooBig) { bigHeader.append(contentsOf: $0) }
        bigHeader.withUnsafeBytes { raw in
            _ = Darwin.write(fds[0], raw.baseAddress!, raw.count)
        }
        XCTAssertEqual(
            HVFVsockExecClient.readFrameResult(fd: fds[1]),
            .oversized(HVFVsockExecClient.maxFramePayloadBytes + 1))

        // Truncated header followed by half-close returns clean EOF.
        let truncated = Data([0x11, 0x00, 0x00])
        truncated.withUnsafeBytes { raw in
            _ = Darwin.write(fds[0], raw.baseAddress!, raw.count)
        }
        XCTAssertEqual(Darwin.shutdown(fds[0], SHUT_WR), 0)
        XCTAssertEqual(HVFVsockExecClient.readFrameResult(fd: fds[1]), .eof)
    }

    private func startMockVsockServer(
        socketPath: String,
        handler: @escaping @Sendable (Int32) -> Void
    ) throws -> Int32 {
        let listenFD = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard listenFD >= 0 else { throw MicropodError.message("socket failed") }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(socketPath.utf8)
        withUnsafeMutableBytes(of: &addr.sun_path) { raw in
            for (i, b) in bytes.enumerated() { raw[i] = b }
            raw[bytes.count] = 0
        }
        let addrLen = socklen_t(MemoryLayout<sockaddr_un>.size)
        let rc = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                Darwin.bind(listenFD, sa, addrLen)
            }
        }
        guard rc == 0, Darwin.listen(listenFD, 8) == 0 else {
            Darwin.close(listenFD)
            throw MicropodError.message("bind/listen failed")
        }
        Thread.detachNewThread {
            while true {
                let clientFD = Darwin.accept(listenFD, nil, nil)
                if clientFD < 0 { break }
                handler(clientFD)
                Darwin.close(clientFD)
            }
        }
        return listenFD
    }

    private static func writeAll(_ fd: Int32, _ data: Data) {
        data.withUnsafeBytes { raw in
            guard let base = raw.baseAddress else { return }
            var off = 0
            while off < raw.count {
                let n = Darwin.write(fd, base.advanced(by: off), raw.count - off)
                if n <= 0 { return }
                off += n
            }
        }
    }

    func testVsockPingSupportsPongLegacyFallbackOversizedErrorAndCancellation() async throws {
        // 1. Standard framePong handshake.
        let sockPong = scratch.appendingPathComponent("pong.sock").path
        let fdPong = try startMockVsockServer(socketPath: sockPong) { client in
            _ = HVFVsockExecClient.readFrameResult(fd: client)
            Self.writeAll(client, HVFVsockExecClient.encodeFrame(type: HVFVsockExecClient.framePong))
        }
        defer { Darwin.close(fdPong) }
        try await HVFVsockExecClient.ping(socketPath: sockPong, bootTimeout: .seconds(2))

        // 2. Legacy initrd fallback ("expected EXEC_REQ").
        let sockLegacy = scratch.appendingPathComponent("legacy.sock").path
        let fdLegacy = try startMockVsockServer(socketPath: sockLegacy) { client in
            _ = HVFVsockExecClient.readFrameResult(fd: client)
            Self.writeAll(
                client, HVFVsockExecClient.encodeFrame(type: 0x14, payload: Data("expected EXEC_REQ".utf8)))
        }
        defer { Darwin.close(fdLegacy) }
        try await HVFVsockExecClient.ping(socketPath: sockLegacy, bootTimeout: .seconds(2))

        // 3. Oversized reply fails closed with protocolError.
        let sockBig = scratch.appendingPathComponent("big.sock").path
        let fdBig = try startMockVsockServer(socketPath: sockBig) { client in
            _ = HVFVsockExecClient.readFrameResult(fd: client)
            var hdr = Data([0x14])
            var len = (HVFVsockExecClient.maxFramePayloadBytes + 16).bigEndian
            withUnsafeBytes(of: &len) { hdr.append(contentsOf: $0) }
            Self.writeAll(client, hdr)
        }
        defer { Darwin.close(fdBig) }
        do {
            try await HVFVsockExecClient.ping(socketPath: sockBig, bootTimeout: .seconds(2))
            XCTFail("expected oversized frame to fail")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("protocolError"), error.localizedDescription)
        }

        // 4. Pre-cancelled caller never dials or enqueues a late ping/exec.
        let dialed = LockedFlag()
        let sockCancel = scratch.appendingPathComponent("cancel.sock").path
        let fdCancel = try startMockVsockServer(socketPath: sockCancel) { _ in
            dialed.set()
        }
        defer { Darwin.close(fdCancel) }
        let cancelledTask = Task {
            withUnsafeCurrentTask { $0?.cancel() }
            try await HVFVsockExecClient.ping(socketPath: sockCancel, bootTimeout: .seconds(2))
        }
        do {
            try await cancelledTask.value
            XCTFail("expected CancellationError")
        } catch is CancellationError {
            XCTAssertFalse(dialed.isSet, "pre-cancelled caller must not connect to guest socket")
        }
    }

    func testVsockRunMultiplexesStreamsAndPropagatesExitCodeAndProtocolErrors() async throws {
        // 1. Ack + stdout + stderr + exit 42.
        let sockOK = scratch.appendingPathComponent("run-ok.sock").path
        let fdOK = try startMockVsockServer(socketPath: sockOK) { client in
            guard case .frame(0x01, _) = HVFVsockExecClient.readFrameResult(fd: client) else { return }
            Self.writeAll(client, HVFVsockExecClient.encodeFrame(type: 0x10))  // ack
            Self.writeAll(client, HVFVsockExecClient.encodeFrame(type: 0x11, payload: Data("hello-out".utf8)))
            Self.writeAll(client, HVFVsockExecClient.encodeFrame(type: 0x12, payload: Data("hello-err".utf8)))
            var exitCode = UInt32(42).bigEndian
            let exitPayload = withUnsafeBytes(of: &exitCode) { Data($0) }
            Self.writeAll(client, HVFVsockExecClient.encodeFrame(type: 0x13, payload: exitPayload))
        }
        defer { Darwin.close(fdOK) }

        let outBuf = LockedData()
        let errBuf = LockedData()
        let code = try await HVFVsockExecClient.run(
            socketPath: sockOK,
            request: .init(argv: ["/bin/sh", "-c", "exit 42"]),
            interactive: false,
            bootTimeout: .seconds(2),
            stdoutWriter: { outBuf.append($0) },
            stderrWriter: { errBuf.append($0) }
        )
        XCTAssertEqual(code, 42)
        XCTAssertEqual(String(decoding: outBuf.data, as: UTF8.self), "hello-out")
        XCTAssertEqual(String(decoding: errBuf.data, as: UTF8.self), "hello-err")

        // 2. Oversized mid-stream frame fails with protocolError.
        let sockOverflow = scratch.appendingPathComponent("run-overflow.sock").path
        let fdOverflow = try startMockVsockServer(socketPath: sockOverflow) { client in
            _ = HVFVsockExecClient.readFrameResult(fd: client)
            Self.writeAll(client, HVFVsockExecClient.encodeFrame(type: 0x10))
            var hdr = Data([0x11])
            var len = (HVFVsockExecClient.maxFramePayloadBytes + 1).bigEndian
            withUnsafeBytes(of: &len) { hdr.append(contentsOf: $0) }
            Self.writeAll(client, hdr)
        }
        defer { Darwin.close(fdOverflow) }
        do {
            _ = try await HVFVsockExecClient.run(
                socketPath: sockOverflow,
                request: .init(argv: ["/bin/true"]),
                interactive: false,
                bootTimeout: .seconds(2)
            )
            XCTFail("expected protocolError on oversized stdout frame")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("protocolError"), error.localizedDescription)
        }
    }

    // MARK: - #145 Isolated VM security profile

    func testSandboxProfileDefaultsOfflineAndEnforcesBoundaries() throws {
        // Default sandbox has no NIC, no host mounts, no port forwards, no secrets, no nested Docker.
        let defaults = SandboxVM.Options(base: .image("alpine:3.20"))
        XCTAssertFalse(defaults.network)
        XCTAssertNil(defaults.networkMode)
        XCTAssertTrue(defaults.mounts.isEmpty)
        XCTAssertTrue(defaults.ports.isEmpty)
        XCTAssertTrue(defaults.exposeHost.isEmpty)
        XCTAssertTrue(defaults.egress.isEmpty)
        XCTAssertFalse(defaults.rootlessDocker)

        // Enabling egress policy with network forces host-only vmnet (never direct NAT)
        // so all outbound traffic passes through the host egress proxy.
        var proxied = defaults
        proxied.network = true
        proxied.egress = EgressPolicy(allowHosts: ["api.github.com"], secrets: [])
        XCTAssertEqual(proxied.networkMode, .VMNET_HOST_MODE)

        // PortForward defaults to loopback and rejects UDP and IPv6 literals.
        let pf = try PortForward.parse("8080:80")
        XCTAssertEqual(pf.hostIP, "127.0.0.1")
        XCTAssertEqual(pf.hostPort, 8080)
        XCTAssertEqual(pf.guestPort, 80)
        XCTAssertThrowsError(try PortForward.parse("8080:80/udp"))
        XCTAssertThrowsError(try PortForward.parse("[::1]:8080:80"))

        // HVFSandboxVM overlay isolates guest writes from host source and refuses `/` mounts.
        let hostDir = scratch.appendingPathComponent("host-src")
        try FileManager.default.createDirectory(at: hostDir, withIntermediateDirectories: true)
        let hostFile = hostDir.appendingPathComponent("note.txt")
        try "original".write(to: hostFile, atomically: true, encoding: .utf8)

        let runDir = scratch.appendingPathComponent("sbx-run")
        let overlay = try HVFSandboxVM.parseMountSpec("\(hostDir.path):/work:overlay", runDir: runDir, index: 0)
        XCTAssertFalse(overlay.readOnly)
        XCTAssertNotEqual(overlay.hostPath, hostDir.path)
        try "mutated-in-guest".write(
            to: URL(fileURLWithPath: overlay.hostPath).appendingPathComponent("note.txt"),
            atomically: true, encoding: .utf8)
        XCTAssertEqual(try String(contentsOf: hostFile, encoding: .utf8), "original")

        XCTAssertThrowsError(try HVFSandboxVM.parseMountSpec("/:/mnt:overlay", runDir: runDir, index: 1))
        XCTAssertThrowsError(try HVFSandboxVM.parseMountSpec("\(hostDir.path):/:ro", runDir: runDir, index: 2))
        XCTAssertThrowsError(try HVFSandboxVM.parseMountSpec("\(hostDir.path):/work:bogus", runDir: runDir, index: 3))
        // Path traversal, reserved guest paths, and host HVF machine dir exposure are refused.
        let fakeHVF = scratch.appendingPathComponent("fake-hvf")
        let fakeHVFSub = fakeHVF.appendingPathComponent("run")
        try FileManager.default.createDirectory(at: fakeHVFSub, withIntermediateDirectories: true)
        XCTAssertThrowsError(
            try HVFSandboxVM.parseMountSpec(
                "\(hostDir.path):/work/..:ro", runDir: runDir, index: 4, machineRoot: fakeHVF))
        XCTAssertThrowsError(
            try HVFSandboxVM.parseMountSpec("\(hostDir.path):/proc:ro", runDir: runDir, index: 5, machineRoot: fakeHVF))
        XCTAssertThrowsError(
            try HVFSandboxVM.parseMountSpec(
                "\(hostDir.path):/var/lib/micropod:ro", runDir: runDir, index: 6, machineRoot: fakeHVF))
        XCTAssertThrowsError(
            try HVFSandboxVM.parseMountSpec("\(fakeHVF.path):/leak:ro", runDir: runDir, index: 7, machineRoot: fakeHVF))
        XCTAssertThrowsError(
            try HVFSandboxVM.parseMountSpec(
                "\(fakeHVFSub.path):/leak-sub:ro", runDir: runDir, index: 8, machineRoot: fakeHVF))
    }

    // MARK: - #151 Keychain & registry credential zero-leakage guarantees

    func testRegistryLoginPassesSecretOnlyViaStdinAndSecretsNeverLeakIntoErrors() async throws {
        let secret = "ghp_superSecretToken_9876543210"
        let cmd = ContainerCommandFactory.registryLogin(
            server: "ghcr.io", username: "octocat", password: secret)
        XCTAssertTrue(cmd.arguments.contains("--password-stdin"), "\(cmd.arguments)")
        XCTAssertFalse(
            cmd.arguments.joined(separator: " ").contains(secret),
            "registry password must never appear in process arguments")
        XCTAssertEqual(cmd.stdinData, Data((secret + "\n").utf8))

        // SandboxSecret uses an opaque placeholder that never embeds the real secret,
        // and expired SecretSource errors never echo the secret value.
        let sandboxSecret = SandboxSecret(
            name: "GH_TOKEN",
            source: try SecretSource(value: secret, expiresAt: Date(timeIntervalSinceNow: -60)),
            hosts: ["api.github.com"])
        XCTAssertTrue(sandboxSecret.placeholder.hasPrefix("micropod_secret_"))
        XCTAssertFalse(sandboxSecret.placeholder.contains(secret))
        do {
            _ = try await sandboxSecret.source.value()
            XCTFail("expected expired secret to fail closed")
        } catch {
            let msg = error.localizedDescription
            XCTAssertTrue(msg.contains("expired"), msg)
            XCTAssertFalse(msg.contains(secret), "expired secret error leaked secret value: \(msg)")
        }

        // Docker config credential-helper inspection parses credsStore/credHelpers without reading auths plaintext.
        let dockerDir = scratch.appendingPathComponent("docker-cfg")
        try FileManager.default.createDirectory(at: dockerDir, withIntermediateDirectories: true)
        let dockerConfig = dockerDir.appendingPathComponent("config.json")
        let configJSON = """
            {
              "credsStore": "osxkeychain",
              "credHelpers": { "us-docker.pkg.dev": "gcr" },
              "auths": { "ghcr.io": { "auth": "b2N0b2NhdDpzZWNyZXQ=" } }
            }
            """
        try configJSON.write(to: dockerConfig, atomically: true, encoding: .utf8)
        let wiring = HVFDockerWiring(
            layout: HVFMachineLayout(root: scratch),
            environment: ["DOCKER_CONFIG": dockerDir.path, "PATH": "/usr/bin:/bin"])
        let helpers = wiring.credentialHelpers()
        XCTAssertEqual(helpers.map(\.key), ["credsStore", "us-docker.pkg.dev"])
        XCTAssertEqual(helpers.map(\.name), ["osxkeychain", "gcr"])
    }

    // MARK: - #165 Shared-mount path & ownership mapping across engines

    func testSharedMountValidationAcrossLinuxVMHVFSharesAndNativeConfig() throws {
        let hostDir = scratch.appendingPathComponent("project")
        try FileManager.default.createDirectory(at: hostDir, withIntermediateDirectories: true)
        let fakeHVF = scratch.appendingPathComponent("hvf-root")
        try FileManager.default.createDirectory(at: fakeHVF, withIntermediateDirectories: true)

        // HVFLinuxVMManager.parseMountSpec accepts ro/rw, rejects typos (never silently mounts rw!),
        // rejects reserved guest paths, and rejects exposing the HVF machine directory.
        let ro = try HVFLinuxVMManager.parseMountSpec(
            "\(hostDir.path):/work:ro", machineRoot: fakeHVF, requireExistingHost: true)
        XCTAssertEqual(ro.hostPath, hostDir.path)
        XCTAssertEqual(ro.guestPath, "/work")
        XCTAssertTrue(ro.readOnly)

        XCTAssertThrowsError(
            try HVFLinuxVMManager.parseMountSpec("\(hostDir.path):/work:readonly", machineRoot: fakeHVF))
        XCTAssertThrowsError(
            try HVFLinuxVMManager.parseMountSpec("\(hostDir.path):/work:bogus", machineRoot: fakeHVF))
        XCTAssertThrowsError(
            try HVFLinuxVMManager.parseMountSpec("\(hostDir.path):/", machineRoot: fakeHVF))
        XCTAssertThrowsError(
            try HVFLinuxVMManager.parseMountSpec("\(hostDir.path):/etc/passwd", machineRoot: fakeHVF))
        XCTAssertThrowsError(
            try HVFLinuxVMManager.parseMountSpec("\(fakeHVF.path)/disk.ext4:/stolen:ro", machineRoot: fakeHVF))

        // HVFMachineShare defaults to defaultAccess = .deny and rejects traversal, reserved paths, and HVF overlap.
        let share = HVFMachineShare(name: "datasets", hostPath: hostDir.path, guestPath: "/datasets")
        XCTAssertEqual(share.defaultAccess, .deny)
        try share.validate(machineRoot: fakeHVF)

        XCTAssertThrowsError(
            try HVFMachineShare(name: "bad", hostPath: "\(hostDir.path)/../escape").validate(machineRoot: fakeHVF))
        XCTAssertThrowsError(
            try HVFMachineShare(name: "bad", hostPath: hostDir.path, guestPath: "/var/lib/containerd")
                .validate(machineRoot: fakeHVF))
        XCTAssertThrowsError(
            try HVFMachineShare(name: "bad", hostPath: fakeHVF.path).validate(machineRoot: fakeHVF))

        // NativeConfigBuilder.parseMounts normalizes paths, preserves :ro, and refuses missing host dirs.
        let req = ContainerRunRequest(
            image: "alpine:3.20",
            volumes: ["\(hostDir.path)/.:/workspace:ro"],
            tmpfs: ["/tmp:rw,noexec"]
        )
        let mounts = try NativeConfigBuilder.parseMounts(request: req)
        XCTAssertEqual(mounts.count, 2)
        if case .virtiofs(let src, let dst, let opts) = mounts[1] {
            XCTAssertEqual(src, hostDir.path)
            XCTAssertEqual(dst, "/workspace")
            XCTAssertEqual(opts, ["ro"])
        } else {
            XCTFail("expected virtiofs mount")
        }

        let missingReq = ContainerRunRequest(image: "alpine:3.20", volumes: ["/nonexistent/host/path:/work"])
        XCTAssertThrowsError(try NativeConfigBuilder.parseMounts(request: missingReq))
    }
}

private final class LockedFlag: @unchecked Sendable {
    private let lock = NSLock()
    private var flag = false
    var isSet: Bool { lock.withLock { flag } }
    func set() { lock.withLock { flag = true } }
}

private final class LockedData: @unchecked Sendable {
    private let lock = NSLock()
    private var buf = Data()
    var data: Data { lock.withLock { buf } }
    func append(_ chunk: Data) { lock.withLock { buf.append(chunk) } }
}
