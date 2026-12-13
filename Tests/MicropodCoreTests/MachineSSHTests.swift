import Darwin
import Foundation
import XCTest

@testable import MicropodCore

private final class MockAgentServer: @unchecked Sendable {
    let socketPath: String
    private let listenFD: Int32
    private let lock = NSLock()
    private var stopped = false
    private var thread: Thread?

    init(socketPath: String) throws {
        self.socketPath = socketPath
        _ = unlink(socketPath)
        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(socketPath.utf8)
        withUnsafeMutableBytes(of: &addr.sun_path) { buf in
            buf.copyBytes(from: bytes)
            buf[bytes.count] = 0
        }
        let addrLen = socklen_t(MemoryLayout<sockaddr_un>.size)
        let bound = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(fd, $0, addrLen)
            }
        }
        guard bound == 0, Darwin.listen(fd, 16) == 0 else {
            let code = errno
            Darwin.close(fd)
            throw POSIXError(.init(rawValue: code) ?? .EIO)
        }
        self.listenFD = fd
        let t = Thread { [weak self] in self?.loop() }
        t.start()
        self.thread = t
    }

    func stop() {
        lock.withLock { stopped = true }
        Darwin.shutdown(listenFD, SHUT_RDWR)
        Darwin.close(listenFD)
        _ = unlink(socketPath)
    }

    private func loop() {
        while true {
            let cfd = Darwin.accept(listenFD, nil, nil)
            if cfd < 0 {
                if lock.withLock({ stopped }) { break }
                continue
            }
            Thread.detachNewThread {
                defer { Darwin.close(cfd) }
                var buf = [UInt8](repeating: 0, count: 4096)
                let n = Darwin.read(cfd, &buf, buf.count)
                guard n > 0 else { return }
                let reply = Data("AGENT-OK:".utf8) + Data(buf[0..<n])
                reply.withUnsafeBytes { raw in
                    _ = Darwin.write(cfd, raw.baseAddress, raw.count)
                }
            }
        }
    }
}

final class MachineSSHTests: XCTestCase {
    private var root: URL!

    override func setUpWithError() throws {
        let shortID = String(UUID().uuidString.prefix(8))
        root = URL(fileURLWithPath: "/tmp/mp-ssh-\(shortID)", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        if let root {
            try? FileManager.default.removeItem(at: root)
        }
    }

    func testSSHConfigInstallAndUninstallAreIdempotentAndPreserveUserConfig() throws {
        let sshRoot = root.appendingPathComponent("mp-ssh", isDirectory: true)
        let userConfig = root.appendingPathComponent("user_ssh_config")
        let originalUserContent = """
            # Personal SSH config
            Host github.com
                User git
                IdentityFile ~/.ssh/id_ed25519
            """
        try originalUserContent.write(to: userConfig, atomically: true, encoding: .utf8)

        let manager = MachineSSHConfig(
            sshRoot: sshRoot,
            userSSHConfigURL: userConfig,
            micropodExecutablePath: "/usr/local/bin/micropod")
        try manager.registerIdentity(
            MachineSSHHostIdentity(
                machineName: "dev-ubuntu",
                profile: .isolatedVM,
                instanceID: "inst-1",
                publicKeyMaterial: "AAAAC3NzaC1lZDI1NTE5AAAAITestKeyOne"))

        // Install twice: must be strictly idempotent with one managed Include block.
        try manager.install()
        try manager.install()

        let installedUserText = try String(contentsOf: userConfig, encoding: .utf8)
        XCTAssertEqual(
            installedUserText.components(separatedBy: MachineSSHConfig.beginMarker).count - 1, 1)
        XCTAssertTrue(installedUserText.contains("Host github.com"))
        XCTAssertTrue(installedUserText.contains("IdentityFile ~/.ssh/id_ed25519"))

        let managedText = try String(contentsOf: manager.managedConfigURL, encoding: .utf8)
        XCTAssertTrue(managedText.contains("ProxyCommand \"/usr/local/bin/micropod\" vm ssh-proxy %n"))
        XCTAssertTrue(managedText.contains("StrictHostKeyChecking yes"))
        XCTAssertTrue(managedText.contains("ForwardAgent no"))
        XCTAssertFalse(managedText.contains("ForwardAgent yes"))

        // Uninstall twice: removes ONLY Micropod block and restores exact user config.
        try manager.uninstall()
        try manager.uninstall()
        let restored = try String(contentsOf: userConfig, encoding: .utf8)
        XCTAssertEqual(restored, originalUserContent)
        XCTAssertFalse(FileManager.default.fileExists(atPath: manager.managedConfigURL.path))
        XCTAssertFalse(FileManager.default.fileExists(atPath: manager.knownHostsURL.path))
    }

    func testHostIdentityPinningRejectsStaleKeyAndRotatesOnRecreate() throws {
        let manager = MachineSSHConfig(
            sshRoot: root.appendingPathComponent("pin-ssh", isDirectory: true),
            userSSHConfigURL: root.appendingPathComponent("cfg"))

        let first = MachineSSHHostIdentity(
            machineName: "worker-1",
            profile: .isolatedVM,
            instanceID: "inst-a",
            publicKeyMaterial: "AAAAC3NzaC1lZDI1NTE5AAAAIFirstKeyMaterial")
        try manager.registerIdentity(first)

        // Exact pinned fingerprint passes.
        let verified = try manager.verifyIdentity(
            machineName: "worker-1", presentedFingerprint: first.sha256Fingerprint)
        XCTAssertEqual(verified.instanceID, "inst-a")

        // Stale or MITM fingerprint fails closed.
        XCTAssertThrowsError(
            try manager.verifyIdentity(machineName: "worker-1", presentedFingerprint: "SHA256:bogusFingerprint")
        ) { error in
            XCTAssertTrue("\(error)".contains("mismatch"))
        }

        // Explicit recreate rotation replaces known_hosts and rejects the old key.
        let second = try manager.rotateIdentity(
            machineName: "worker-1",
            profile: .isolatedVM,
            newInstanceID: "inst-b",
            newPublicKeyMaterial: "AAAAC3NzaC1lZDI1NTE5AAAAISecondKeyMaterial")
        XCTAssertNotEqual(first.sha256Fingerprint, second.sha256Fingerprint)
        XCTAssertThrowsError(
            try manager.verifyIdentity(machineName: "worker-1", presentedFingerprint: first.sha256Fingerprint))
        XCTAssertEqual(
            try manager.verifyIdentity(
                machineName: "worker-1", presentedFingerprint: second.sha256Fingerprint
            ).instanceID,
            "inst-b")

        let knownHosts = try String(contentsOf: manager.knownHostsURL, encoding: .utf8)
        XCTAssertTrue(knownHosts.contains("AAAAC3NzaC1lZDI1NTE5AAAAISecondKeyMaterial"))
        XCTAssertFalse(knownHosts.contains("AAAAC3NzaC1lZDI1NTE5AAAAIFirstKeyMaterial"))

        // Deleting machine removes its identity and known_hosts entry cleanly.
        try manager.removeMachine("worker-1")
        XCTAssertNil(try manager.loadIdentity(machineName: "worker-1"))
        XCTAssertEqual(try String(contentsOf: manager.knownHostsURL, encoding: .utf8), "")
    }

    func testAgentForwardingAbsentByDefaultRequiresGrantAndRevokesImmediately() throws {
        let sshRoot = root.appendingPathComponent("agent-ssh", isDirectory: true)
        let manager = MachineSSHConfig(sshRoot: sshRoot, userSSHConfigURL: root.appendingPathComponent("cfg"))
        try manager.registerIdentity(
            MachineSSHHostIdentity(
                machineName: "build-vm",
                profile: .isolatedVM,
                instanceID: "inst-1",
                publicKeyMaterial: "AAAAC3NzaC1lZDI1NTE5AAAAIAgentTestKey"))

        let upstreamSock = root.appendingPathComponent("host-agent.sock").path
        let scopedSock = root.appendingPathComponent("scoped-agent.sock").path
        let agentServer = try MockAgentServer(socketPath: upstreamSock)
        defer { agentServer.stop() }

        // 1. Absent by default: broker refuses to start without an explicit grant.
        XCTAssertFalse(manager.isAgentForwardingAuthorized(machineName: "build-vm"))
        XCTAssertThrowsError(
            try ScopedSSHAgentProxy(
                machineName: "build-vm",
                proxySocketPath: scopedSock,
                upstreamAgentSocketPath: upstreamSock,
                config: manager)
        ) { error in
            XCTAssertTrue("\(error)".contains("not authorized"))
        }

        // 2. Grant explicitly: OpenSSH config updates and scoped 0600 proxy relays requests.
        let grant = try manager.grantAgentForwarding(machineName: "build-vm", profile: .isolatedVM, ttlSeconds: 300)
        XCTAssertTrue(grant.isActive())
        XCTAssertTrue(manager.isAgentForwardingAuthorized(machineName: "build-vm"))
        XCTAssertTrue(manager.renderManagedConfig().contains("ForwardAgent yes"))

        let proxy = try ScopedSSHAgentProxy(
            machineName: "build-vm",
            proxySocketPath: scopedSock,
            upstreamAgentSocketPath: upstreamSock,
            config: manager)

        var st = Darwin.stat()
        XCTAssertEqual(lstat(scopedSock, &st), 0)
        XCTAssertEqual(st.st_mode & 0o777, 0o600)

        // Concurrent requests through the scoped agent proxy succeed.
        final class ReplyBox: @unchecked Sendable {
            private let lock = NSLock()
            private var values: [String] = []
            func append(_ value: String) { lock.withLock { values.append(value) } }
            func snapshot() -> [String] { lock.withLock { values } }
        }
        let group = DispatchGroup()
        let replyBox = ReplyBox()
        for i in 0..<8 {
            group.enter()
            DispatchQueue.global().async {
                defer { group.leave() }
                guard let fd = try? MachineSSHStreamRelay.connectUnixSocket(path: scopedSock) else { return }
                defer { Darwin.close(fd) }
                let msg = Data("sign-req-\(i)".utf8)
                msg.withUnsafeBytes { _ = Darwin.write(fd, $0.baseAddress, $0.count) }
                var buf = [UInt8](repeating: 0, count: 64)
                let n = Darwin.read(fd, &buf, buf.count)
                if n > 0 {
                    replyBox.append(String(decoding: buf[0..<n], as: UTF8.self))
                }
            }
        }
        XCTAssertEqual(group.wait(timeout: .now() + 10), .success)
        let replies = replyBox.snapshot()
        XCTAssertEqual(replies.count, 8)
        XCTAssertTrue(replies.allSatisfy { $0.hasPrefix("AGENT-OK:sign-req-") })

        // 3. Revoke + stop removes scoped socket and blocks any new proxy session.
        proxy.stop()
        try manager.revokeAgentForwarding(machineName: "build-vm")
        XCTAssertFalse(FileManager.default.fileExists(atPath: scopedSock))
        XCTAssertFalse(manager.isAgentForwardingAuthorized(machineName: "build-vm"))
        XCTAssertFalse(manager.renderManagedConfig().contains("ForwardAgent yes"))
        XCTAssertThrowsError(try MachineSSHStreamRelay.connectUnixSocket(path: scopedSock))

        // Shared-kernel vs isolated profile risk notices are distinct and non-empty.
        XCTAssertNotEqual(MachineSSHProfile.isolatedVM.riskNotice, MachineSSHProfile.sharedKernel.riskNotice)
    }

    func testBidirectionalRelaySupportsHalfCloseAndCancellation() throws {
        var pairA = [Int32](repeating: -1, count: 2)
        var pairB = [Int32](repeating: -1, count: 2)
        XCTAssertEqual(socketpair(AF_UNIX, SOCK_STREAM, 0, &pairA), 0)
        XCTAssertEqual(socketpair(AF_UNIX, SOCK_STREAM, 0, &pairB), 0)
        defer {
            for fd in pairA + pairB where fd >= 0 { Darwin.close(fd) }
        }

        let relayFdA = pairA[1]
        let relayFdB = pairB[0]
        let relayDone = expectation(description: "relay completed")
        DispatchQueue.global().async {
            MachineSSHStreamRelay.bridgeBidirectional(fdA: relayFdA, fdB: relayFdB)
            relayDone.fulfill()
        }

        let req = Data("SSH-2.0-MicropodTest\n".utf8)
        req.withUnsafeBytes { _ = Darwin.write(pairA[0], $0.baseAddress, $0.count) }
        _ = Darwin.shutdown(pairA[0], SHUT_WR)

        var recvOnB = [UInt8](repeating: 0, count: 64)
        let nB = Darwin.read(pairB[1], &recvOnB, recvOnB.count)
        XCTAssertEqual(Data(recvOnB.prefix(max(0, nB))), req)
        // Next read sees EOF propagated via SHUT_WR.
        XCTAssertEqual(Darwin.read(pairB[1], &recvOnB, recvOnB.count), 0)

        let resp = Data("EXIT-42\n".utf8)
        resp.withUnsafeBytes { _ = Darwin.write(pairB[1], $0.baseAddress, $0.count) }
        _ = Darwin.shutdown(pairB[1], SHUT_WR)

        var recvOnA = [UInt8](repeating: 0, count: 64)
        let nA = Darwin.read(pairA[0], &recvOnA, recvOnA.count)
        XCTAssertEqual(Data(recvOnA.prefix(max(0, nA))), resp)

        wait(for: [relayDone], timeout: 5)
    }
}
