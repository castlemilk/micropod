import Darwin
import Foundation
import MicropodCore
import MicropodRuntime
import Security

/// The socket that serves registry logins' secrets
/// (`~/.micropod/registry.sock`): 0600, the owner's, one request per
/// connection, and a secret only to a peer whose code is Micropod's, for an
/// engine connection (passed with the request) whose listener is Micropod's
/// signed engine. The owner's API socket
/// cannot tell which program asks (Network.framework gives no peer), and any
/// process of the owner's, a CI job's or an agent's shell among them, can
/// open it; this one reads the peer's audit token (LOCAL_PEERTOKEN) and
/// checks the code behind it: Micropod's Developer ID team and the docker
/// command's, the CLI's or the app's identifier. Anything else may list the
/// logins (server and username) and is refused the rest, 403, before the
/// keychain is asked.
final class RegistryCredentialSocket: @unchecked Sendable {
    static let environment = "MICROPOD_REGISTRY_SOCK"

    /// The socket's path: ~/.micropod/registry.sock, where Micropod's
    /// docker command looks for it (it honours no variable that would move
    /// it). Development builds only (never a release) read
    /// MICROPOD_REGISTRY_SOCK, "off" for none.
    static func path(environment: [String: String] = ProcessInfo.processInfo.environment) -> String? {
        #if DEBUG
            switch environment[Self.environment] {
            case "off": return nil
            case let value? where !value.isEmpty: return (value as NSString).expandingTildeInPath
            default: break
            }
        #endif
        return FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(".micropod/registry.sock").path
    }

    let path: String
    let service: RegistryCredentialService
    /// nil admits the peer on the connection fd; a string is why not.
    let secretPeer: @Sendable (Int32) -> String?
    /// nil admits an engine connection passed with a request (its listener
    /// is Micropod's signed engine); a string is why not.
    let engine: @Sendable (Int32) -> String?
    private var source: DispatchSourceRead?
    private let slots = DispatchSemaphore(value: 16)

    init(
        path: String, store: RegistryCredentialBackend,
        secretPeer: @escaping @Sendable (Int32) -> String? = MicropodSignedPeer.check,
        engine: @escaping @Sendable (Int32) -> String? = MicropodSignedPeer.checkEngine
    ) {
        self.path = path
        self.service = RegistryCredentialService(store: store)
        self.secretPeer = secretPeer
        self.engine = engine
    }

    func stop() {
        source?.cancel()
        source = nil
    }

    func start() throws {
        try HTTPServer.createPrivateDirectory(URL(fileURLWithPath: path).deletingLastPathComponent())
        var existing = stat()
        if lstat(path, &existing) == 0 {
            guard existing.st_uid == getuid(), existing.st_mode & S_IFMT == S_IFSOCK else {
                throw MicropodError.message("The registry credentials socket has another owner")
            }
            try HTTPServer.refuseLiveSocket(path)
            guard unlink(path) == 0 else {
                throw MicropodError.message("Could not replace the registry credentials socket")
            }
        } else if errno != ENOENT {
            throw MicropodError.message("Could not inspect the registry credentials socket")
        }
        let fd = try RuntimeUnixSocket.open()
        do {
            var address = try RuntimeUnixSocket.address(path)
            let previous = umask(0o177)
            let result = withUnsafePointer(to: &address) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    Darwin.bind(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
                }
            }
            umask(previous)
            guard result == 0, chmod(path, 0o600) == 0, HTTPServer.isOwnPrivateSocket(path), listen(fd, 32) == 0,
                fcntl(fd, F_SETFL, O_NONBLOCK) == 0
            else { throw MicropodError.message("Could not listen on the registry credentials socket") }
            let source = DispatchSource.makeReadSource(fileDescriptor: fd, queue: .global(qos: .userInitiated))
            source.setEventHandler { [self] in
                while true {
                    let client = accept(fd, nil, nil)
                    if client < 0 { return }
                    do { try RuntimeUnixSocket.configureAccepted(client) } catch {
                        close(client)
                        continue
                    }
                    guard slots.wait(timeout: .now()) == .success else {
                        close(client)
                        continue
                    }
                    DispatchQueue.global(qos: .userInitiated).async { [self] in
                        defer {
                            slots.signal()
                            close(client)
                        }
                        // Secrets, request bodies and paths never enter logs.
                        try? serve(client)
                    }
                }
            }
            source.setCancelHandler { close(fd) }
            self.source = source
            source.resume()
        } catch {
            close(fd)
            throw error
        }
    }

    private struct Refused: Error {}

    /// One recvmsg: the bytes read into buffer and any descriptors passed
    /// with them (SCM_RIGHTS).
    static func receive(_ fd: Int32, _ buffer: inout [UInt8]) throws -> (Int, [Int32]) {
        var control = [UInt8](repeating: 0, count: 64)
        var received = 0
        var descriptors: [Int32] = []
        try buffer.withUnsafeMutableBytes { bytes in
            try control.withUnsafeMutableBytes { controlBytes in
                var vector = iovec(iov_base: bytes.baseAddress, iov_len: bytes.count)
                var message = msghdr()
                withUnsafeMutablePointer(to: &vector) { message.msg_iov = $0 }
                message.msg_iovlen = 1
                message.msg_control = controlBytes.baseAddress
                message.msg_controllen = socklen_t(controlBytes.count)
                var count = -1
                repeat {
                    count = withUnsafeMutablePointer(to: &vector) { pointer in
                        message.msg_iov = pointer
                        return recvmsg(fd, &message, 0)
                    }
                } while count < 0 && errno == EINTR
                guard count > 0 else { throw Refused() }
                received = count
                // struct cmsghdr { u32 len; i32 level; i32 type; } then the
                // data, 4-byte aligned on Darwin.
                let header = 12
                var offset = 0
                let total = Int(message.msg_controllen)
                while offset + header <= total {
                    let length = Int(controlBytes.load(fromByteOffset: offset, as: UInt32.self))
                    let level = controlBytes.load(fromByteOffset: offset + 4, as: Int32.self)
                    let type = controlBytes.load(fromByteOffset: offset + 8, as: Int32.self)
                    guard length >= header, offset + length <= total else { break }
                    if level == SOL_SOCKET, type == SCM_RIGHTS {
                        var at = offset + header
                        while at + 4 <= offset + length {
                            let received = controlBytes.load(fromByteOffset: at, as: Int32.self)
                            // macOS has no MSG_CMSG_CLOEXEC: close-on-exec at once.
                            _ = fcntl(received, F_SETFD, FD_CLOEXEC)
                            descriptors.append(received)
                            at += 4
                        }
                    }
                    offset += (length + 3) & ~3
                }
            }
        }
        return (received, descriptors)
    }

    /// One request: its head (to a blank line, at most 64 KiB), a body of
    /// its Content-Length (at most 64 KiB), one answer, and the end.
    private func serve(_ client: Int32) throws {
        let peer = try RuntimeUnixSocket.peer(client)
        guard peer.uid == getuid() else { throw Refused() }
        try RuntimeUnixSocket.timeout(client, seconds: 10)
        var data = Data()
        var buffer = [UInt8](repeating: 0, count: 4096)
        // The first bytes may carry the engine connection the request is
        // for (SCM_RIGHTS): it is checked, never used, and closed.
        let (first, passed) = try Self.receive(client, &buffer)
        defer { for fd in passed { close(fd) } }
        data.append(contentsOf: buffer.prefix(first))
        func readMore() throws {
            let count = Darwin.read(client, &buffer, buffer.count)
            if count < 0, errno == EINTR { return }
            guard count > 0 else { throw Refused() }
            data.append(contentsOf: buffer.prefix(count))
            guard data.count <= 131_072 else { throw Refused() }
        }
        while data.range(of: Data("\r\n\r\n".utf8)) == nil { try readMore() }
        guard let boundary = data.range(of: Data("\r\n\r\n".utf8)),
            let head = String(data: data[..<boundary.lowerBound], encoding: .utf8)
        else { throw Refused() }
        let lines = head.components(separatedBy: "\r\n")
        let start = lines[0].split(separator: " ")
        guard start.count == 3, let method = HTTPMethod(rawValue: String(start[0])) else { throw Refused() }
        var length = 0
        for line in lines.dropFirst() {
            let parts = line.split(separator: ":", maxSplits: 1)
            if parts.count == 2, parts[0].lowercased() == "content-length" {
                guard let value = Int(parts[1].trimmingCharacters(in: .whitespaces)), (0...65536).contains(value) else {
                    throw Refused()
                }
                length = value
            }
        }
        while data.count - boundary.upperBound < length { try readMore() }
        let body = data[boundary.upperBound..<(boundary.upperBound + length)]
        let target = String(start[1])
        let path = target.split(separator: "?", maxSplits: 1).first.map(String.init) ?? target
        let segments = path.split(separator: "/").map(String.init)
        let (status, answer): (Int, Data)
        if segments.count >= 3, segments[0] == "v1", segments[1] == "registry", segments[2] == "credentials" {
            (status, answer) = service.handle(
                method: method, segments: segments, body: Data(body), secretPeer: { self.secretPeer(client) },
                engine: { passed.first.map { self.engine($0) } ?? MicropodSignedPeer.noEngine })
        } else {
            (status, answer) = (404, Data(#"{"error":"not found"}"#.utf8))
        }
        let reason = HTTPURLResponse.localizedString(forStatusCode: status).capitalized
        var response = Data(
            ("HTTP/1.1 \(status) \(reason)\r\nContent-Type: application/json\r\nContent-Length: \(answer.count)\r\n"
                + "Cache-Control: no-store\r\nConnection: close\r\n\r\n").utf8)
        response.append(answer)
        try RuntimeUnixSocket.write(response, to: client)
    }
}

/// Whether the peer on a unix socket is Micropod's own code, signed with
/// Micropod's Developer ID team and the hardened runtime (a team-signed build
/// without it could be debugged into a deputy).
enum MicropodSignedPeer {
    /// Who may read, store or remove a login: the docker command, the CLI,
    /// the app.
    static let identifiers = ["com.skunkworq.micropod.docker", "com.skunkworq.micropod.cli", "com.skunkworq.micropod"]
    /// Who may receive one: the engine's host side, the VMM that serves the
    /// machine's Docker socket (~/.micropod/hvf/run/docker.sock).
    static let engineIdentifiers = ["com.skunkworq.micropod.vmm"]

    static func requirement(_ identifiers: [String]) -> String {
        RuntimeCodeIdentity.developerID(IsolatedRuntimePolicy.teamIdentifier) + " and ("
            + identifiers.map { "identifier \"" + $0 + "\"" }.joined(separator: " or ") + ")"
    }

    static let refusal =
        "only Micropod's signed docker command reads, stores or removes a registry login; the program asking "
        + "is not signed by Micropod (it may list the logins: server and username)"
    static let engineRefusal =
        "its listener is not Micropod's signed engine (a Cuttlefish runner's socket, or another program's), so no "
        + "stored login is read out for it"
    static let noEngine =
        "a login is read out only with the connection to Micropod's engine it is for"

    /// The code behind fd's peer satisfies requirement, signed with the
    /// hardened runtime.
    static func peerIs(_ fd: Int32, _ identifiers: [String]) -> Bool {
        var token = audit_token_t()
        var length = socklen_t(MemoryLayout<audit_token_t>.size)
        guard getsockopt(fd, SOL_LOCAL, LOCAL_PEERTOKEN, &token, &length) == 0 else { return false }
        let tokenData = withUnsafeBytes(of: &token) { Data($0) }
        var code: SecCode?
        var rule: SecRequirement?
        var staticCode: SecStaticCode?
        var information: CFDictionary?
        guard
            SecCodeCopyGuestWithAttributes(
                nil, [kSecGuestAttributeAudit as String: tokenData] as CFDictionary, [], &code) == errSecSuccess,
            let code,
            SecRequirementCreateWithString(requirement(identifiers) as CFString, [], &rule) == errSecSuccess,
            let rule, SecCodeCheckValidity(code, [], rule) == errSecSuccess,
            SecCodeCopyStaticCode(code, [], &staticCode) == errSecSuccess, let staticCode,
            SecCodeCopySigningInformation(staticCode, SecCSFlags(rawValue: kSecCSSigningInformation), &information)
                == errSecSuccess,
            let flags = (information as? [String: Any])?[kSecCodeInfoFlags as String] as? UInt32
        else { return false }
        return flags & UInt32(SecCodeSignatureFlags.runtime.rawValue) != 0
    }

    /// The test bypass: development builds only, never compiled into a
    /// release.
    static var trustsUnsigned: Bool {
        #if DEBUG
            return ProcessInfo.processInfo.environment["MICROPOD_REGISTRY_TRUST_UNSIGNED_PEERS"] == "1"
        #else
            return false
        #endif
    }

    /// nil when the peer on fd is Micropod's docker command, CLI or app.
    @Sendable static func check(_ fd: Int32) -> String? {
        trustsUnsigned || peerIs(fd, identifiers) ? nil : refusal
    }

    static let notThisMachine =
        "its listener is not this machine's VMM (the one Micropod's supervisor started and recorded), so no stored "
        + "login is read out for it"

    /// The VMM Micropod's supervisor started for this machine, as its state
    /// records it (pid and start time): nil when there is no record.
    static func machineVMM(environment: [String: String] = ProcessInfo.processInfo.environment) -> (Int32, Int64)? {
        let layout = HVFMachineLayout(root: HVFMachineLayout.defaultRoot(environment: environment))
        struct Record: Decodable {
            var vmmPID: Int32?
            var vmmStartSeconds: Int64?
        }
        guard let data = try? Data(contentsOf: layout.state),
            let record = try? JSONDecoder().decode(Record.self, from: data), let pid = record.vmmPID,
            let start = record.vmmStartSeconds
        else { return nil }
        return (pid, start)
    }

    /// nil when fd's listener is the recorded VMM: the same pid, started at
    /// the recorded second. No record fails closed.
    static func isMachineVMM(_ fd: Int32, record: (Int32, Int64)?) -> String? {
        guard let (pid, start) = record else { return notThisMachine }
        var peer: pid_t = 0
        var length = socklen_t(MemoryLayout<pid_t>.size)
        guard getsockopt(fd, SOL_LOCAL, LOCAL_PEERPID, &peer, &length) == 0, peer == pid,
            let birth = try? RuntimeProcessBirth.read(peer), birth.seconds == start
        else { return notThisMachine }
        return nil
    }

    /// nil when fd (a connection to an engine) is to Micropod's signed
    /// engine, and to this machine's own VMM: a genuine micropod-vmm some
    /// other process started (with its own guest) is a different process.
    @Sendable static func checkEngine(_ fd: Int32) -> String? {
        if trustsUnsigned { return nil }
        guard peerIs(fd, engineIdentifiers) else { return engineRefusal }
        return isMachineVMM(fd, record: machineVMM())
    }
}
