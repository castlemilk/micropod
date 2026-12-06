import Darwin
import Foundation
import MicropodCore
import Security

/// The socket that serves registry logins' secrets
/// (`~/.micropod/registry.sock`, `MICROPOD_REGISTRY_SOCK` moves it, `off`
/// turns it off): 0600, the owner's, one request per connection, and a
/// secret only to a peer whose code is Micropod's. The owner's API socket
/// cannot tell which program asks (Network.framework gives no peer), and any
/// process of the owner's, a CI job's or an agent's shell among them, can
/// open it; this one reads the peer's audit token (LOCAL_PEERTOKEN) and
/// checks the code behind it: Micropod's Developer ID team and the docker
/// command's, the CLI's or the app's identifier. Anything else may list the
/// logins (server and username) and is refused the rest, 403, before the
/// keychain is asked.
final class RegistryCredentialSocket: @unchecked Sendable {
    static let environment = "MICROPOD_REGISTRY_SOCK"

    /// The socket's path: MICROPOD_REGISTRY_SOCK, else
    /// ~/.micropod/registry.sock; nil when it is "off".
    static func path(environment: [String: String] = ProcessInfo.processInfo.environment) -> String? {
        switch environment[Self.environment] {
        case "off": return nil
        case let value? where !value.isEmpty: return (value as NSString).expandingTildeInPath
        default:
            return FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(".micropod/registry.sock")
                .path
        }
    }

    let path: String
    let service: RegistryCredentialService
    /// nil admits the peer on the connection fd; a string is why not.
    let secretPeer: @Sendable (Int32) -> String?
    private var source: DispatchSourceRead?
    private let slots = DispatchSemaphore(value: 16)

    init(
        path: String, store: RegistryCredentialBackend,
        secretPeer: @escaping @Sendable (Int32) -> String? = MicropodSignedPeer.check
    ) {
        self.path = path
        self.service = RegistryCredentialService(store: store)
        self.secretPeer = secretPeer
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

    /// One request: its head (to a blank line, at most 64 KiB), a body of
    /// its Content-Length (at most 64 KiB), one answer, and the end.
    private func serve(_ client: Int32) throws {
        let peer = try RuntimeUnixSocket.peer(client)
        guard peer.uid == getuid() else { throw Refused() }
        try RuntimeUnixSocket.timeout(client, seconds: 10)
        var data = Data()
        var buffer = [UInt8](repeating: 0, count: 4096)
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
                method: method, segments: segments, body: Data(body), secretPeer: { self.secretPeer(client) })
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

/// Whether the peer on a unix socket is Micropod's own code: its audit
/// token's code satisfies Micropod's Developer ID team and the docker
/// command's, the CLI's or the app's identifier.
enum MicropodSignedPeer {
    static let identifiers = ["com.skunkworq.micropod.docker", "com.skunkworq.micropod.cli", "com.skunkworq.micropod"]

    static let requirement =
        RuntimeCodeIdentity.developerID(IsolatedRuntimePolicy.teamIdentifier) + " and ("
        + identifiers.map { "identifier \"" + $0 + "\"" }.joined(separator: " or ") + ")"

    static let refusal =
        "only Micropod's signed docker command reads, stores or removes a registry login; the program asking "
        + "is not signed by Micropod (it may list the logins: server and username)"

    /// nil when the peer on fd is Micropod's code; why not otherwise.
    @Sendable static func check(_ fd: Int32) -> String? {
        #if DEBUG
            // Development builds only (never compiled into a release): tests
            // that drive the socket from an unsigned process.
            if ProcessInfo.processInfo.environment["MICROPOD_REGISTRY_TRUST_UNSIGNED_PEERS"] == "1" { return nil }
        #endif
        var token = audit_token_t()
        var length = socklen_t(MemoryLayout<audit_token_t>.size)
        guard getsockopt(fd, SOL_LOCAL, LOCAL_PEERTOKEN, &token, &length) == 0 else { return refusal }
        let tokenData = withUnsafeBytes(of: &token) { Data($0) }
        var code: SecCode?
        var rule: SecRequirement?
        guard
            SecCodeCopyGuestWithAttributes(
                nil, [kSecGuestAttributeAudit as String: tokenData] as CFDictionary, [], &code) == errSecSuccess,
            let code, SecRequirementCreateWithString(requirement as CFString, [], &rule) == errSecSuccess, let rule,
            SecCodeCheckValidity(code, [], rule) == errSecSuccess
        else { return refusal }
        return nil
    }
}
