import CryptoKit
import Darwin
import Foundation

// MARK: - Versioned Machine SSH & Opt-In Agent Forwarding (#189)

/// Execution isolation profile determining agent-forwarding and shared-mount risk boundaries.
public enum MachineSSHProfile: String, Codable, Sendable, Equatable {
    /// Dedicated Linux kernel per VM (`micropod vm` / HVF).
    case isolatedVM = "isolated-vm"
    /// Shared per-user Linux kernel (`hvf` shared engine).
    case sharedKernel = "shared-kernel"

    public var riskNotice: String {
        switch self {
        case .isolatedVM:
            return "Dedicated-kernel VM: SSH agent forwarding is scoped to this VM's single guest kernel "
                + "and active session; host private keys never enter the guest."
        case .sharedKernel:
            return "Shared-kernel engine: all workloads in the engine share one Linux kernel; "
                + "SSH agent forwarding is restricted to explicit trusted sessions and revoked on disconnect."
        }
    }

    public var supportsAgentForwarding: Bool { true }
}

/// Pinned per-machine SSH host identity persisted under `~/.micropod/ssh/identities/<name>.json`.
public struct MachineSSHHostIdentity: Codable, Sendable, Equatable {
    public static let currentSchema = 1

    public let schema: Int
    public let machineName: String
    public let hostAlias: String
    public let profile: MachineSSHProfile
    public let instanceID: String
    public let keyType: String
    public let publicKeyMaterial: String
    public let sha256Fingerprint: String
    public let createdAt: Date

    public init(
        machineName: String,
        profile: MachineSSHProfile,
        instanceID: String,
        keyType: String = "ssh-ed25519",
        publicKeyMaterial: String,
        createdAt: Date = Date()
    ) {
        self.schema = Self.currentSchema
        self.machineName = machineName
        self.hostAlias = "\(machineName).\(MachineSSHConfig.domainSuffix)"
        self.profile = profile
        self.instanceID = instanceID
        self.keyType = keyType
        self.publicKeyMaterial = publicKeyMaterial
        let digest = SHA256.hash(data: Data("\(keyType) \(publicKeyMaterial)".utf8))
        let encoded = Data(digest).base64EncodedString()
            .trimmingCharacters(in: CharacterSet(charactersIn: "="))
        self.sha256Fingerprint = "SHA256:\(encoded)"
        self.createdAt = Date(timeIntervalSince1970: floor(createdAt.timeIntervalSince1970))
    }

    public var knownHostsLine: String {
        "\(hostAlias) \(keyType) \(publicKeyMaterial)"
    }
}

/// Explicit, revocable, time-bounded SSH agent forwarding grant for one machine.
public struct MachineSSHAgentGrant: Codable, Sendable, Equatable {
    public let machineName: String
    public let profile: MachineSSHProfile
    public let grantedAt: Date
    public let expiresAt: Date?
    public var revokedAt: Date?

    public init(
        machineName: String,
        profile: MachineSSHProfile,
        grantedAt: Date = Date(),
        expiresAt: Date? = nil,
        revokedAt: Date? = nil
    ) {
        self.machineName = machineName
        self.profile = profile
        self.grantedAt = Date(timeIntervalSince1970: floor(grantedAt.timeIntervalSince1970))
        self.expiresAt = expiresAt.map { Date(timeIntervalSince1970: floor($0.timeIntervalSince1970)) }
        self.revokedAt = revokedAt.map { Date(timeIntervalSince1970: floor($0.timeIntervalSince1970)) }
    }

    public func isActive(at now: Date = Date()) -> Bool {
        guard revokedAt == nil else { return false }
        if let expiresAt, now >= expiresAt { return false }
        return true
    }
}

/// Manages Micropod-owned OpenSSH configuration (`~/.micropod/ssh/config`),
/// pinned per-machine known_hosts, and idempotent user `~/.ssh/config` inclusion
/// without overwriting unrelated user entries.
public struct MachineSSHConfig: Sendable {
    public static let domainSuffix = "micropod.local"
    public static let beginMarker = "# BEGIN MICROPOD MANAGED SSH"
    public static let endMarker = "# END MICROPOD MANAGED SSH"

    public let sshRoot: URL
    public let userSSHConfigURL: URL
    public let micropodExecutablePath: String

    public init(
        sshRoot: URL? = nil,
        userSSHConfigURL: URL? = nil,
        micropodExecutablePath: String = "micropod",
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) {
        let home = FileManager.default.homeDirectoryForCurrentUser
        if let sshRoot {
            self.sshRoot = sshRoot
        } else if let override = environment["MICROPOD_SSH_ROOT"], !override.isEmpty {
            self.sshRoot = URL(fileURLWithPath: override, isDirectory: true)
        } else {
            self.sshRoot = home.appendingPathComponent(".micropod/ssh", isDirectory: true)
        }
        self.userSSHConfigURL =
            userSSHConfigURL ?? home.appendingPathComponent(".ssh/config")
        self.micropodExecutablePath = micropodExecutablePath
    }

    public var managedConfigURL: URL { sshRoot.appendingPathComponent("config") }
    public var knownHostsURL: URL { sshRoot.appendingPathComponent("known_hosts") }
    public var identitiesDir: URL { sshRoot.appendingPathComponent("identities", isDirectory: true) }
    public var grantsDir: URL { sshRoot.appendingPathComponent("grants", isDirectory: true) }

    // MARK: - Host Identity & Known-Hosts Pinning

    public func registerIdentity(_ identity: MachineSSHHostIdentity) throws {
        try VolumeClone.requireSafeComponent(identity.machineName, as: "machine name")
        try ensureDirectories()
        let url = identitiesDir.appendingPathComponent("\(identity.machineName).json")
        try writeJSON(identity, to: url, mode: 0o600)
        try rebuildManagedFiles()
    }

    public func loadIdentity(machineName: String) throws -> MachineSSHHostIdentity? {
        try VolumeClone.requireSafeComponent(machineName, as: "machine name")
        let url = identitiesDir.appendingPathComponent("\(machineName).json")
        guard let data = try? Data(contentsOf: url) else { return nil }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return try decoder.decode(MachineSSHHostIdentity.self, from: data)
    }

    /// Fails closed whenever a machine presents a stale or mismatched host key.
    public func verifyIdentity(machineName: String, presentedFingerprint: String) throws -> MachineSSHHostIdentity {
        guard let pinned = try loadIdentity(machineName: machineName) else {
            throw VolumeClone.notFound(
                "machine '\(machineName)' has no registered SSH host identity; "
                    + "register or recreate the machine first")
        }
        guard pinned.sha256Fingerprint == presentedFingerprint else {
            throw VolumeClone.failedPrecondition(
                "SSH host key mismatch for '\(machineName)' "
                    + "(pinned \(pinned.sha256Fingerprint), presented \(presentedFingerprint)); "
                    + "refusing connection — rotate identity explicitly if machine was recreated")
        }
        return pinned
    }

    /// Explicit identity rotation on machine recreate.
    public func rotateIdentity(
        machineName: String,
        profile: MachineSSHProfile,
        newInstanceID: String,
        newPublicKeyMaterial: String
    ) throws -> MachineSSHHostIdentity {
        let updated = MachineSSHHostIdentity(
            machineName: machineName,
            profile: profile,
            instanceID: newInstanceID,
            publicKeyMaterial: newPublicKeyMaterial)
        try registerIdentity(updated)
        return updated
    }

    /// Removes a deleted machine's identity, known_hosts entry, and agent grant.
    public func removeMachine(_ machineName: String) throws {
        try VolumeClone.requireSafeComponent(machineName, as: "machine name")
        try? FileManager.default.removeItem(
            at: identitiesDir.appendingPathComponent("\(machineName).json"))
        try? FileManager.default.removeItem(
            at: grantsDir.appendingPathComponent("\(machineName).json"))
        try rebuildManagedFiles()
    }

    public func listIdentities() -> [MachineSSHHostIdentity] {
        let names = (try? FileManager.default.contentsOfDirectory(atPath: identitiesDir.path)) ?? []
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return
            names
            .filter { $0.hasSuffix(".json") }
            .sorted()
            .compactMap { name -> MachineSSHHostIdentity? in
                guard let data = try? Data(contentsOf: identitiesDir.appendingPathComponent(name)) else {
                    return nil
                }
                return try? decoder.decode(MachineSSHHostIdentity.self, from: data)
            }
    }

    // MARK: - Opt-In Agent Forwarding Grants

    public func grantAgentForwarding(
        machineName: String,
        profile: MachineSSHProfile,
        ttlSeconds: TimeInterval? = nil
    ) throws -> MachineSSHAgentGrant {
        try VolumeClone.requireSafeComponent(machineName, as: "machine name")
        try ensureDirectories()
        let now = Date()
        let expires = ttlSeconds.map { now.addingTimeInterval(max(1, $0)) }
        let grant = MachineSSHAgentGrant(
            machineName: machineName, profile: profile, grantedAt: now, expiresAt: expires)
        try writeJSON(grant, to: grantsDir.appendingPathComponent("\(machineName).json"), mode: 0o600)
        try rebuildManagedFiles()
        return grant
    }

    public func revokeAgentForwarding(machineName: String) throws {
        try VolumeClone.requireSafeComponent(machineName, as: "machine name")
        let url = grantsDir.appendingPathComponent("\(machineName).json")
        if var existing = loadAgentGrant(machineName: machineName) {
            existing.revokedAt = Date()
            try writeJSON(existing, to: url, mode: 0o600)
        } else {
            try? FileManager.default.removeItem(at: url)
        }
        try rebuildManagedFiles()
    }

    public func loadAgentGrant(machineName: String) -> MachineSSHAgentGrant? {
        guard VolumeClone.isSafeComponent(machineName) else { return nil }
        let url = grantsDir.appendingPathComponent("\(machineName).json")
        guard let data = try? Data(contentsOf: url) else { return nil }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return try? decoder.decode(MachineSSHAgentGrant.self, from: data)
    }

    public func isAgentForwardingAuthorized(machineName: String, at now: Date = Date()) -> Bool {
        loadAgentGrant(machineName: machineName)?.isActive(at: now) == true
    }

    // MARK: - Owned OpenSSH Config Install / Uninstall

    /// Idempotently renders `~/.micropod/ssh/config` + `known_hosts` and adds
    /// a single fenced `Include` block at the top of `~/.ssh/config` without
    /// altering existing user configuration.
    public func install() throws {
        try ensureDirectories()
        try rebuildManagedFiles()

        let parent = userSSHConfigURL.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true)
        try? FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: parent.path)

        let existing = (try? String(contentsOf: userSSHConfigURL, encoding: .utf8)) ?? ""
        let stripped = Self.removeManagedBlock(from: existing)
        let block = """
            \(Self.beginMarker)
            Include "\(managedConfigURL.path)"
            \(Self.endMarker)
            """
        let combined = stripped.isEmpty ? (block + "\n") : (block + "\n\n" + stripped)
        try writeAtomicText(combined, to: userSSHConfigURL, mode: 0o600)
    }

    /// Idempotently removes ONLY Micropod's fenced `Include` block from
    /// `~/.ssh/config` and deletes Micropod's owned `config` + `known_hosts`,
    /// preserving all user SSH entries verbatim.
    public func uninstall() throws {
        if FileManager.default.fileExists(atPath: userSSHConfigURL.path) {
            let existing = try String(contentsOf: userSSHConfigURL, encoding: .utf8)
            let stripped = Self.removeManagedBlock(from: existing)
            try writeAtomicText(stripped, to: userSSHConfigURL, mode: 0o600)
        }
        try? FileManager.default.removeItem(at: managedConfigURL)
        try? FileManager.default.removeItem(at: knownHostsURL)
    }

    public func renderManagedConfig() -> String {
        let identities = listIdentities()
        var sections: [String] = [
            "# Managed by Micropod (schema v1). Do not edit directly.",
            "# Transport: host-local ProxyCommand over Unix/vsock (no LAN SSH listener).",
            "",
            "Host *.\(Self.domainSuffix)",
            "    User root",
            "    ProxyCommand \"\(micropodExecutablePath)\" vm ssh-proxy %n",
            "    UserKnownHostsFile \"\(knownHostsURL.path)\"",
            "    StrictHostKeyChecking yes",
            "    IdentitiesOnly yes",
            "    ForwardAgent no",
        ]
        for identity in identities {
            let allowAgent = isAgentForwardingAuthorized(machineName: identity.machineName)
            sections += [
                "",
                "# profile=\(identity.profile.rawValue) instance=\(identity.instanceID)",
                "Host \(identity.hostAlias)",
                "    ForwardAgent \(allowAgent ? "yes" : "no")",
            ]
        }
        return sections.joined(separator: "\n") + "\n"
    }

    public func rebuildManagedFiles() throws {
        try ensureDirectories()
        let identities = listIdentities()
        let joined = identities.map(\.knownHostsLine).joined(separator: "\n")
        let knownHosts = identities.isEmpty ? "" : "\(joined)\n"
        try writeAtomicText(knownHosts, to: knownHostsURL, mode: 0o600)
        try writeAtomicText(renderManagedConfig(), to: managedConfigURL, mode: 0o600)
    }

    static func removeManagedBlock(from text: String) -> String {
        let lines = text.split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        var kept: [String] = []
        var skipping = false
        for line in lines {
            if line.trimmingCharacters(in: .whitespaces) == beginMarker {
                skipping = true
                continue
            }
            if skipping {
                if line.trimmingCharacters(in: .whitespaces) == endMarker {
                    skipping = false
                }
                continue
            }
            kept.append(line)
        }
        while kept.first?.trimmingCharacters(in: .whitespaces).isEmpty == true {
            kept.removeFirst()
        }
        return kept.joined(separator: "\n")
    }

    private func ensureDirectories() throws {
        let fm = FileManager.default
        for dir in [sshRoot, identitiesDir, grantsDir] {
            try fm.createDirectory(at: dir, withIntermediateDirectories: true)
            try? fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: dir.path)
        }
    }

    private func writeAtomicText(_ text: String, to url: URL, mode: Int) throws {
        try Data(text.utf8).write(to: url, options: .atomic)
        try? FileManager.default.setAttributes([.posixPermissions: mode], ofItemAtPath: url.path)
    }

    private func writeJSON<T: Encodable>(_ value: T, to url: URL, mode: Int) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        let data = try encoder.encode(value)
        try data.write(to: url, options: .atomic)
        try? FileManager.default.setAttributes([.posixPermissions: mode], ofItemAtPath: url.path)
    }
}

// MARK: - Scoped Per-Session SSH Agent Forwarding Broker (No Private Key Copies)

/// Proxies an authorized host `SSH_AUTH_SOCK` onto a per-session `0600` Unix
/// socket for a single machine without ever copying host private keys into the
/// guest. Closing or revoking tears down all active connections and unlinks the
/// scoped socket immediately.
public final class ScopedSSHAgentProxy: @unchecked Sendable {
    public let machineName: String
    public let proxySocketPath: String
    public let upstreamAgentSocketPath: String

    private let listenFD: Int32
    private let lock = NSLock()
    private var activeClientFDs: Set<Int32> = []
    private var stopped = false
    private var acceptThread: Thread?

    public init(
        machineName: String,
        proxySocketPath: String,
        upstreamAgentSocketPath: String,
        config: MachineSSHConfig
    ) throws {
        guard config.isAgentForwardingAuthorized(machineName: machineName) else {
            throw VolumeClone.failedPrecondition(
                "SSH agent forwarding is not authorized for machine '\(machineName)'; "
                    + "run `micropod vm ssh-agent grant \(machineName)` explicitly")
        }
        guard FileManager.default.fileExists(atPath: upstreamAgentSocketPath) else {
            throw VolumeClone.notFound("host SSH agent socket not found at \(upstreamAgentSocketPath)")
        }
        self.machineName = machineName
        self.proxySocketPath = proxySocketPath
        self.upstreamAgentSocketPath = upstreamAgentSocketPath

        _ = unlink(proxySocketPath)
        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let pathBytes = Array(proxySocketPath.utf8)
        let maxLen = MemoryLayout.size(ofValue: addr.sun_path) - 1
        guard pathBytes.count <= maxLen else {
            Darwin.close(fd)
            throw MicropodError.message("invalidArgument: proxy socket path exceeds \(maxLen) bytes")
        }
        withUnsafeMutableBytes(of: &addr.sun_path) { buf in
            buf.copyBytes(from: pathBytes)
            buf[pathBytes.count] = 0
        }
        let addrLen = socklen_t(MemoryLayout<sockaddr_un>.size)
        let bound = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(fd, $0, addrLen)
            }
        }
        guard bound == 0, chmod(proxySocketPath, 0o600) == 0, Darwin.listen(fd, 16) == 0 else {
            let code = errno
            Darwin.close(fd)
            _ = unlink(proxySocketPath)
            throw POSIXError(.init(rawValue: code) ?? .EIO)
        }
        self.listenFD = fd
        let t = Thread { [weak self] in self?.acceptLoop() }
        t.start()
        self.acceptThread = t
    }

    /// Immediately stops accepting, closes every live agent connection, and
    /// unlinks the scoped socket path.
    public func stop() {
        let toClose: [Int32] = lock.withLock {
            guard !stopped else { return [] }
            stopped = true
            let fds = Array(activeClientFDs)
            activeClientFDs.removeAll()
            return fds
        }
        Darwin.shutdown(listenFD, SHUT_RDWR)
        Darwin.close(listenFD)
        for fd in toClose {
            Darwin.shutdown(fd, SHUT_RDWR)
            Darwin.close(fd)
        }
        _ = unlink(proxySocketPath)
    }

    private func acceptLoop() {
        while true {
            let clientFD = Darwin.accept(listenFD, nil, nil)
            if clientFD < 0 {
                if lock.withLock({ stopped }) { break }
                continue
            }
            let accepted = lock.withLock { () -> Bool in
                guard !stopped else { return false }
                activeClientFDs.insert(clientFD)
                return true
            }
            guard accepted else {
                Darwin.close(clientFD)
                break
            }
            let upstreamPath = self.upstreamAgentSocketPath
            Thread.detachNewThread { [weak self] in
                self?.relaySession(clientFD: clientFD, upstreamPath: upstreamPath)
            }
        }
    }

    private func relaySession(clientFD: Int32, upstreamPath: String) {
        defer {
            let stillTracked = lock.withLock { activeClientFDs.remove(clientFD) != nil }
            if stillTracked {
                Darwin.close(clientFD)
            }
        }
        guard let upstreamFD = try? MachineSSHStreamRelay.connectUnixSocket(path: upstreamPath) else {
            return
        }
        let trackedUpstream = lock.withLock { () -> Bool in
            guard !stopped else { return false }
            activeClientFDs.insert(upstreamFD)
            return true
        }
        guard trackedUpstream else {
            Darwin.close(upstreamFD)
            return
        }
        defer {
            let stillTracked = lock.withLock { activeClientFDs.remove(upstreamFD) != nil }
            if stillTracked {
                Darwin.close(upstreamFD)
            }
        }
        MachineSSHStreamRelay.bridgeBidirectional(fdA: clientFD, fdB: upstreamFD)
    }
}

// MARK: - Bidirectional Unix-Socket Stream Relay (ProxyCommand Transport)

/// Full-duplex POSIX `poll(2)` stream bridge used by `micropod vm ssh-proxy`
/// and `ScopedSSHAgentProxy` with clean half-close and cancellation support.
public enum MachineSSHStreamRelay {
    public static func connectUnixSocket(path: String) throws -> Int32 {
        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else {
            throw MicropodError.message("socket() failed: \(String(cString: strerror(errno)))")
        }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(path.utf8)
        let maxLen = MemoryLayout.size(ofValue: addr.sun_path) - 1
        guard bytes.count <= maxLen else {
            Darwin.close(fd)
            throw MicropodError.message("invalidArgument: Unix socket path exceeds \(maxLen) bytes")
        }
        withUnsafeMutableBytes(of: &addr.sun_path) { buf in
            buf.copyBytes(from: bytes)
            buf[bytes.count] = 0
        }
        let addrLen = socklen_t(MemoryLayout<sockaddr_un>.size)
        let res = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.connect(fd, $0, addrLen)
            }
        }
        guard res == 0 else {
            let code = errno
            Darwin.close(fd)
            throw MicropodError.message(
                "unavailable: cannot connect to \(path): \(String(cString: strerror(code)))")
        }
        return fd
    }

    /// Bridges bytes between two sockets/descriptors until both directions hit
    /// EOF or `shouldStop` returns true. Propagates `SHUT_WR` half-close cleanly.
    public static func bridgeBidirectional(
        fdA: Int32,
        fdB: Int32,
        shouldStop: @Sendable () -> Bool = { false }
    ) {
        var aClosed = false
        var bClosed = false
        var buf = [UInt8](repeating: 0, count: 32 * 1024)

        while !(aClosed && bClosed) {
            if shouldStop() { break }
            var fds = [
                pollfd(fd: aClosed ? -1 : fdA, events: Int16(POLLIN), revents: 0),
                pollfd(fd: bClosed ? -1 : fdB, events: Int16(POLLIN), revents: 0),
            ]
            let ready = Darwin.poll(&fds, 2, 100)
            if ready < 0 {
                if errno == EINTR { continue }
                break
            }
            if ready == 0 { continue }

            if !aClosed && (fds[0].revents & Int16(POLLIN | POLLHUP | POLLERR)) != 0 {
                let n = Darwin.read(fdA, &buf, buf.count)
                if n <= 0 {
                    aClosed = true
                    _ = Darwin.shutdown(fdB, SHUT_WR)
                } else if !writeAll(fd: fdB, bytes: buf, count: n) {
                    break
                }
            }
            if !bClosed && (fds[1].revents & Int16(POLLIN | POLLHUP | POLLERR)) != 0 {
                let n = Darwin.read(fdB, &buf, buf.count)
                if n <= 0 {
                    bClosed = true
                    _ = Darwin.shutdown(fdA, SHUT_WR)
                } else if !writeAll(fd: fdA, bytes: buf, count: n) {
                    break
                }
            }
        }
    }

    private static func writeAll(fd: Int32, bytes: [UInt8], count: Int) -> Bool {
        var offset = 0
        return bytes.withUnsafeBytes { raw in
            while offset < count {
                let w = Darwin.write(fd, raw.baseAddress!.advanced(by: offset), count - offset)
                if w < 0 {
                    if errno == EINTR { continue }
                    return false
                }
                if w == 0 { return false }
                offset += w
            }
            return true
        }
    }
}
