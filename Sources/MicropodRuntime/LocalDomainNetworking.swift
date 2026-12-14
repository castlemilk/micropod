import Darwin
import Foundation
import MicropodCore
import NIOCore
import NIOPosix

// MARK: - Lifecycle Local Domains & Scoped macOS Resolver Integration (#185)

/// Configuration for Micropod's owned local-domain namespace.
///
/// Defaults to `micropod.test` (RFC 2606 reserved `.test` TLD) so it never collides
/// with Bonjour/mDNS (`.local`) or public/corporate user domains.
public struct LocalDomainConfig: Codable, Sendable, Equatable {
    public static let defaultOwnedSuffix = "micropod.test"
    public static let defaultTTLSeconds: UInt32 = 5
    public static let maxTTLSeconds: UInt32 = 30

    private static let forbiddenSuffixes: Set<String> = [
        "local", "localhost", "com", "org", "net", "io", "dev", "app", "edu", "gov",
    ]

    public let ownedSuffix: String
    public let ttlSeconds: UInt32
    public let listenAddress: String
    public let listenPort: UInt16

    public init(
        ownedSuffix: String = Self.defaultOwnedSuffix,
        ttlSeconds: UInt32 = Self.defaultTTLSeconds,
        listenAddress: String = "127.0.0.1",
        listenPort: UInt16 = 53535
    ) throws {
        let normalized = ownedSuffix.trimmingCharacters(in: CharacterSet(charactersIn: ". ")).lowercased()
        guard !normalized.isEmpty, normalized.contains(".") else {
            throw MicropodError.message(
                "invalidArgument: ownedSuffix '\(ownedSuffix)' must be a multi-label domain (e.g. micropod.test)")
        }
        let labels = normalized.split(separator: ".", omittingEmptySubsequences: false).map(String.init)
        guard labels.allSatisfy(Self.isValidDNSLabel) else {
            throw MicropodError.message("invalidArgument: ownedSuffix '\(ownedSuffix)' contains invalid DNS labels")
        }
        if labels.last == "local" {
            throw MicropodError.message(
                "invalidArgument: ownedSuffix '\(ownedSuffix)' ends in .local which collides with macOS mDNS/Bonjour; use micropod.test"
            )
        }
        if Self.forbiddenSuffixes.contains(normalized) {
            throw MicropodError.message(
                "invalidArgument: ownedSuffix '\(ownedSuffix)' is reserved and cannot be owned by Micropod")
        }
        guard ttlSeconds >= 1 && ttlSeconds <= Self.maxTTLSeconds else {
            throw MicropodError.message(
                "invalidArgument: ttlSeconds \(ttlSeconds) must be within 1...\(Self.maxTTLSeconds) to bound stale records"
            )
        }
        self.ownedSuffix = normalized
        self.ttlSeconds = ttlSeconds
        self.listenAddress = listenAddress
        self.listenPort = listenPort
    }

    /// True if and only if `hostname` is strictly a subdomain of `ownedSuffix`.
    public func owns(hostname: String) -> Bool {
        let normalized = Self.normalizeHostname(hostname)
        guard normalized.hasSuffix(".\(ownedSuffix)") else { return false }
        let prefix = String(normalized.dropLast(ownedSuffix.count + 1))
        guard !prefix.isEmpty else { return false }
        return prefix.split(separator: ".", omittingEmptySubsequences: false).allSatisfy {
            Self.isValidDNSLabel(String($0))
        }
    }

    public static func normalizeHostname(_ raw: String) -> String {
        raw.trimmingCharacters(in: CharacterSet(charactersIn: ". ")).lowercased()
    }

    public static func sanitizeLabel(_ raw: String) throws -> String {
        var result = ""
        for scalar in raw.lowercased().unicodeScalars {
            if ("a"..."z").contains(scalar) || ("0"..."9").contains(scalar) || scalar == "-" {
                result.unicodeScalars.append(scalar)
            } else if scalar == "_" || scalar == " " || scalar == "." || scalar == "/" {
                result.append("-")
            }
        }
        let trimmed = result.trimmingCharacters(in: CharacterSet(charactersIn: "-"))
        let truncated = String(trimmed.prefix(63)).trimmingCharacters(in: CharacterSet(charactersIn: "-"))
        guard isValidDNSLabel(truncated) else {
            throw MicropodError.message("invalidArgument: '\(raw)' cannot form a valid DNS label")
        }
        return truncated
    }

    public static func isValidDNSLabel(_ label: String) -> Bool {
        guard !label.isEmpty, label.count <= 63,
            !label.hasPrefix("-"), !label.hasSuffix("-")
        else { return false }
        return label.unicodeScalars.allSatisfy {
            ("a"..."z").contains($0) || ("0"..."9").contains($0) || $0 == "-"
        }
    }
}

/// Kind of workload publishing a lifecycle-tracked local domain.
public enum LocalDomainWorkloadKind: String, Codable, Sendable, Equatable {
    case container
    case composeService = "compose-service"
    case machine
    case kubernetesIngress = "k8s-ingress"

    /// Optional namespace sub-zone to keep workload classes distinct while integrating with TLS & k8s.
    public var defaultZoneLabel: String? {
        switch self {
        case .container, .composeService: return nil
        case .machine: return "vm"
        case .kubernetesIngress: return "k8s"
        }
    }
}

/// Network trust zone for DNS route isolation.
public enum LocalDomainTrustZone: String, Codable, Sendable, Equatable {
    case local
    case ciIsolated = "ci-isolated"
}

/// Network transition event used to bound stale DNS answers.
public enum LocalDomainNetworkTransition: String, Codable, Sendable, Equatable {
    case vpnConnect = "vpn-connect"
    case vpnDisconnect = "vpn-disconnect"
    case sleepWake = "sleep-wake"
    case offline
    case searchDomainChange = "search-domain-change"
}

/// Explicitly distinguishes genuine macOS scoped-resolver verification from guest `/etc/hosts` entries.
public enum LocalDomainResolutionProof: String, Codable, Sendable, Equatable {
    case scopedMacOSResolver = "scoped-macos-resolver"
    case guestHostsOnly = "guest-hosts-only"

    /// A guest `/etc/hosts` entry is never proof of macOS host wildcard resolution.
    public var provesMacOSWildcardResolution: Bool {
        self == .scopedMacOSResolver
    }
}

/// One lifecycle-managed local domain record.
///
/// DNS answers are strictly separate from host-access grants: having a DNS record
/// grants zero access to host loopback ports or host-gateway services (#175).
public struct LocalDomainRecord: Codable, Sendable, Equatable {
    public let fqdn: String
    public let workloadID: String
    public let workloadName: String
    public let kind: LocalDomainWorkloadKind
    public let ipv4: String
    public let ipv6: String?
    public let ttlSeconds: UInt32
    public let active: Bool
    public let trustZone: LocalDomainTrustZone
    public let grantsHostAccess: Bool
    public let updatedAt: Date

    public init(
        fqdn: String,
        workloadID: String,
        workloadName: String,
        kind: LocalDomainWorkloadKind,
        ipv4: String,
        ipv6: String? = nil,
        ttlSeconds: UInt32 = LocalDomainConfig.defaultTTLSeconds,
        active: Bool = true,
        trustZone: LocalDomainTrustZone = .local,
        updatedAt: Date = Date()
    ) {
        self.fqdn = LocalDomainConfig.normalizeHostname(fqdn)
        self.workloadID = workloadID
        self.workloadName = workloadName
        self.kind = kind
        self.ipv4 = ipv4
        self.ipv6 = ipv6
        self.ttlSeconds = ttlSeconds
        self.active = active
        self.trustZone = trustZone
        self.grantsHostAccess = false
        self.updatedAt = Date(timeIntervalSince1970: floor(updatedAt.timeIntervalSince1970))
    }
}

/// Persisted snapshot of the local-domain registry for crash/restart reconciliation.
private struct LocalDomainRegistryState: Codable, Sendable {
    var schema: Int
    var epoch: UInt64
    var ownedSuffix: String
    var lastTransition: LocalDomainNetworkTransition?
    var records: [String: LocalDomainRecord]
}

/// Thread-safe, disk-backed lifecycle registry for container, Compose, machine, and Kubernetes local domains.
public final class LocalDomainRegistry: @unchecked Sendable {
    public let config: LocalDomainConfig
    public let stateURL: URL?

    private let lock = NSLock()
    private var records: [String: LocalDomainRecord] = [:]
    private var epoch: UInt64 = 1
    private var lastTransition: LocalDomainNetworkTransition?

    public init(config: LocalDomainConfig, stateURL: URL? = nil) throws {
        self.config = config
        self.stateURL = stateURL
        if let stateURL, FileManager.default.fileExists(atPath: stateURL.path) {
            let data = try Data(contentsOf: stateURL)
            let decoder = JSONDecoder()
            decoder.dateDecodingStrategy = .iso8601
            let persisted = try decoder.decode(LocalDomainRegistryState.self, from: data)
            if persisted.ownedSuffix == config.ownedSuffix {
                self.records = persisted.records
                self.epoch = max(1, persisted.epoch)
                self.lastTransition = persisted.lastTransition
            }
        }
    }

    public static var defaultStateURL: URL {
        FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".micropod/local-domains/registry.json")
    }

    /// Computes a deterministic owned FQDN for a workload.
    public func fqdn(
        name: String,
        project: String? = nil,
        kind: LocalDomainWorkloadKind
    ) throws -> String {
        let hostLabel = try LocalDomainConfig.sanitizeLabel(name)
        var labels = [hostLabel]
        if let project, !project.isEmpty {
            labels.append(try LocalDomainConfig.sanitizeLabel(project))
        }
        if let zone = kind.defaultZoneLabel {
            labels.append(zone)
        }
        let fqdn = "\(labels.joined(separator: ".")).\(config.ownedSuffix)"
        guard config.owns(hostname: fqdn) else {
            throw MicropodError.message("permissionDenied: '\(fqdn)' is outside owned suffix '\(config.ownedSuffix)'")
        }
        return fqdn
    }

    /// Registers or updates a workload's local domain record, refusing collisions with other workloads.
    @discardableResult
    public func register(
        workloadID: String,
        name: String,
        project: String? = nil,
        kind: LocalDomainWorkloadKind,
        ipv4: String,
        ipv6: String? = nil,
        active: Bool = true,
        trustZone: LocalDomainTrustZone = .local,
        explicitFQDN: String? = nil
    ) throws -> LocalDomainRecord {
        try Self.validateIPv4(ipv4)
        if let ipv6 { try Self.validateIPv6(ipv6) }

        let targetFQDN: String
        if let explicitFQDN {
            targetFQDN = LocalDomainConfig.normalizeHostname(explicitFQDN)
            guard config.owns(hostname: targetFQDN) else {
                throw MicropodError.message(
                    "permissionDenied: domain '\(explicitFQDN)' is outside owned namespace '\(config.ownedSuffix)'")
            }
        } else {
            targetFQDN = try fqdn(name: name, project: project, kind: kind)
        }

        let record = LocalDomainRecord(
            fqdn: targetFQDN,
            workloadID: workloadID,
            workloadName: name,
            kind: kind,
            ipv4: ipv4,
            ipv6: ipv6,
            ttlSeconds: config.ttlSeconds,
            active: active,
            trustZone: trustZone)

        return try lock.withLock {
            if let existing = records[targetFQDN], existing.workloadID != workloadID {
                throw MicropodError.message(
                    "alreadyExists: domain '\(targetFQDN)' is already owned by workload '\(existing.workloadID)'")
            }
            records[targetFQDN] = record
            try persistLocked()
            return record
        }
    }

    /// Renames a workload's record atomically, removing the old name and publishing the new one.
    @discardableResult
    public func rename(
        workloadID: String,
        newName: String,
        project: String? = nil
    ) throws -> LocalDomainRecord {
        try lock.withLock {
            guard let old = records.values.first(where: { $0.workloadID == workloadID }) else {
                throw MicropodError.message("notFound: no domain record for workload '\(workloadID)'")
            }
            let nextFQDN = try fqdn(name: newName, project: project, kind: old.kind)
            if let colliding = records[nextFQDN], colliding.workloadID != workloadID {
                throw MicropodError.message(
                    "alreadyExists: domain '\(nextFQDN)' is already owned by workload '\(colliding.workloadID)'")
            }
            records.removeValue(forKey: old.fqdn)
            let updated = LocalDomainRecord(
                fqdn: nextFQDN,
                workloadID: old.workloadID,
                workloadName: newName,
                kind: old.kind,
                ipv4: old.ipv4,
                ipv6: old.ipv6,
                ttlSeconds: old.ttlSeconds,
                active: old.active,
                trustZone: old.trustZone)
            records[nextFQDN] = updated
            try persistLocked()
            return updated
        }
    }

    /// Toggles active state (stopped workloads return NXDOMAIN; started workloads resolve immediately).
    public func setRunning(workloadID: String, running: Bool) throws {
        try lock.withLock {
            let matchingKeys = records.filter { $0.value.workloadID == workloadID }.map(\.key)
            for key in matchingKeys {
                guard let old = records[key] else { continue }
                records[key] = LocalDomainRecord(
                    fqdn: old.fqdn,
                    workloadID: old.workloadID,
                    workloadName: old.workloadName,
                    kind: old.kind,
                    ipv4: old.ipv4,
                    ipv6: old.ipv6,
                    ttlSeconds: old.ttlSeconds,
                    active: running,
                    trustZone: old.trustZone)
            }
            try persistLocked()
        }
    }

    /// Removes all records belonging to `workloadID`.
    public func remove(workloadID: String) throws {
        try lock.withLock {
            records = records.filter { $0.value.workloadID != workloadID }
            try persistLocked()
        }
    }

    /// Reconciles persisted state after daemon crash or restart: removes orphaned entries
    /// whose workloads no longer exist and upserts the current live set.
    public func reconcile(liveRecords: [LocalDomainRecord]) throws {
        try lock.withLock {
            var next: [String: LocalDomainRecord] = [:]
            for record in liveRecords {
                guard config.owns(hostname: record.fqdn) else {
                    throw MicropodError.message(
                        "permissionDenied: reconciled domain '\(record.fqdn)' outside '\(config.ownedSuffix)'")
                }
                if let colliding = next[record.fqdn], colliding.workloadID != record.workloadID {
                    throw MicropodError.message(
                        "alreadyExists: reconciled collision on '\(record.fqdn)'")
                }
                next[record.fqdn] = record
            }
            records = next
            epoch += 1
            try persistLocked()
        }
    }

    /// Records a network transition (VPN, sleep/wake, offline, search-domain change) and bumps epoch
    /// so any stale host cache entries expire strictly within `config.ttlSeconds`.
    @discardableResult
    public func recordNetworkTransition(_ transition: LocalDomainNetworkTransition) throws -> UInt64 {
        try lock.withLock {
            epoch += 1
            lastTransition = transition
            try persistLocked()
            return epoch
        }
    }

    public func currentEpoch() -> UInt64 {
        lock.withLock { epoch }
    }

    /// Resolves an active record for `hostname`, or nil if inactive/absent/outside owned suffix.
    public func resolveActive(_ hostname: String) -> LocalDomainRecord? {
        let normalized = LocalDomainConfig.normalizeHostname(hostname)
        guard config.owns(hostname: normalized) else { return nil }
        return lock.withLock {
            guard let record = records[normalized], record.active else { return nil }
            return record
        }
    }

    public func listRecords() -> [LocalDomainRecord] {
        lock.withLock { records.values.sorted { $0.fqdn < $1.fqdn } }
    }

    private func persistLocked() throws {
        guard let stateURL else { return }
        try FileManager.default.createDirectory(
            at: stateURL.deletingLastPathComponent(), withIntermediateDirectories: true,
            attributes: [.posixPermissions: 0o700])
        let state = LocalDomainRegistryState(
            schema: 1,
            epoch: epoch,
            ownedSuffix: config.ownedSuffix,
            lastTransition: lastTransition,
            records: records)
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        let data = try encoder.encode(state)
        let tmp = stateURL.deletingLastPathComponent()
            .appendingPathComponent(".\(stateURL.lastPathComponent).tmp-\(UUID().uuidString.prefix(8))")
        try data.write(to: tmp, options: .atomic)
        guard Darwin.rename(tmp.path, stateURL.path) == 0 else {
            Darwin.unlink(tmp.path)
            throw MicropodError.message("failed to persist local domain registry: \(String(cString: strerror(errno)))")
        }
    }

    private static func validateIPv4(_ value: String) throws {
        var addr = in_addr()
        guard inet_pton(AF_INET, value, &addr) == 1 else {
            throw MicropodError.message("invalidArgument: invalid IPv4 address '\(value)'")
        }
    }

    private static func validateIPv6(_ value: String) throws {
        var addr = in6_addr()
        guard inet_pton(AF_INET6, value, &addr) == 1 else {
            throw MicropodError.message("invalidArgument: invalid IPv6 address '\(value)'")
        }
    }
}

// MARK: - Scoped macOS `/etc/resolver/<suffix>` Management

/// Manages ONLY Micropod's scoped macOS resolver file (`<resolverDir>/<ownedSuffix>`),
/// never modifying or removing unrelated user/VPN resolver entries.
public struct ScopedMacOSResolverManager: Sendable {
    public static let ownershipHeaderPrefix = "# Managed by Micropod (owned-suffix:"

    public let resolverDirectory: URL
    public let config: LocalDomainConfig

    public init(
        config: LocalDomainConfig,
        resolverDirectory: URL = URL(fileURLWithPath: "/etc/resolver", isDirectory: true)
    ) {
        self.config = config
        self.resolverDirectory = resolverDirectory
    }

    public var resolverFileURL: URL {
        resolverDirectory.appendingPathComponent(config.ownedSuffix)
    }

    public func renderResolverFile(searchOrder: Int = 200000) -> String {
        """
        \(Self.ownershipHeaderPrefix) \(config.ownedSuffix))
        # Scoped solely to *.\(config.ownedSuffix); does not override corporate VPN or search domains.
        nameserver \(config.listenAddress)
        port \(config.listenPort)
        search_order \(searchOrder)
        timeout 2
        """ + "\n"
    }

    /// Installs or updates ONLY `<resolverDir>/<ownedSuffix>`. Refuses to overwrite a pre-existing
    /// file that is not owned by Micropod.
    public func install(searchOrder: Int = 200000) throws {
        try FileManager.default.createDirectory(at: resolverDirectory, withIntermediateDirectories: true)
        if FileManager.default.fileExists(atPath: resolverFileURL.path) {
            let existing = (try? String(contentsOf: resolverFileURL, encoding: .utf8)) ?? ""
            guard existing.hasPrefix(Self.ownershipHeaderPrefix) else {
                throw MicropodError.message(
                    "failedPrecondition: '\(resolverFileURL.path)' exists and is not owned by Micropod; refusing to overwrite"
                )
            }
        }
        let content = renderResolverFile(searchOrder: searchOrder)
        let tmp = resolverDirectory.appendingPathComponent(".\(config.ownedSuffix).tmp-\(UUID().uuidString.prefix(8))")
        try Data(content.utf8).write(to: tmp, options: .atomic)
        _ = chmod(tmp.path, 0o644)
        guard rename(tmp.path, resolverFileURL.path) == 0 else {
            unlink(tmp.path)
            throw MicropodError.message(
                "failed to install scoped resolver file '\(resolverFileURL.path)': \(String(cString: strerror(errno)))")
        }
    }

    /// Removes ONLY Micropod's owned resolver file, leaving every other resolver file intact.
    public func uninstall() throws {
        guard FileManager.default.fileExists(atPath: resolverFileURL.path) else { return }
        let existing = (try? String(contentsOf: resolverFileURL, encoding: .utf8)) ?? ""
        guard existing.hasPrefix(Self.ownershipHeaderPrefix) else {
            throw MicropodError.message(
                "failedPrecondition: '\(resolverFileURL.path)' is not owned by Micropod; refusing to delete")
        }
        try FileManager.default.removeItem(at: resolverFileURL)
    }

    public func isInstalled() -> Bool {
        guard let text = try? String(contentsOf: resolverFileURL, encoding: .utf8) else { return false }
        return text.hasPrefix(Self.ownershipHeaderPrefix)
            && text.contains("nameserver \(config.listenAddress)")
            && text.contains("port \(config.listenPort)")
    }
}

// MARK: - Real RFC 1035 Scoped UDP DNS Server

public enum DNSRecordType: UInt16, Sendable, Equatable {
    case a = 1
    case aaaa = 28
}

public enum DNSResponseCode: UInt8, Sendable, Equatable {
    case noError = 0
    case formatError = 1
    case nxDomain = 3
    case refused = 5
}

public struct DNSAnswerRecord: Sendable, Equatable {
    public let name: String
    public let type: DNSRecordType
    public let ttl: UInt32
    public let address: String
}

public struct DNSReply: Sendable, Equatable {
    public let id: UInt16
    public let rcode: DNSResponseCode
    public let answers: [DNSAnswerRecord]
}

/// Minimal, strict RFC 1035 DNS wire codec for Micropod's local-domain UDP responder.
public enum LocalDomainDNSWire {
    public static func encodeQuery(id: UInt16, name: String, qtype: DNSRecordType) -> [UInt8] {
        var bytes: [UInt8] = [
            UInt8(id >> 8), UInt8(id & 0xFF),
            0x01, 0x00,  // Standard query, RD=1
            0x00, 0x01,  // QDCOUNT=1
            0x00, 0x00,  // ANCOUNT=0
            0x00, 0x00,  // NSCOUNT=0
            0x00, 0x00,  // ARCOUNT=0
        ]
        bytes.append(contentsOf: encodeName(name))
        bytes.append(UInt8(qtype.rawValue >> 8))
        bytes.append(UInt8(qtype.rawValue & 0xFF))
        bytes.append(0x00)
        bytes.append(0x01)  // QCLASS=IN
        return bytes
    }

    public static func handleQuery(_ packet: [UInt8], registry: LocalDomainRegistry) -> [UInt8]? {
        guard packet.count >= 12 else { return nil }
        let id = (UInt16(packet[0]) << 8) | UInt16(packet[1])
        let rdBit = packet[2] & 0x01
        guard let (qname, offsetAfterName) = decodeName(packet, start: 12),
            offsetAfterName + 4 <= packet.count
        else {
            return buildResponse(id: id, rdBit: rdBit, rcode: .formatError, questionSlice: [], answers: [])
        }
        let qtypeRaw = (UInt16(packet[offsetAfterName]) << 8) | UInt16(packet[offsetAfterName + 1])
        let questionSlice = Array(packet[12..<(offsetAfterName + 4)])
        let normalized = LocalDomainConfig.normalizeHostname(qname)

        // Never answer for domains outside Micropod's owned suffix!
        guard registry.config.owns(hostname: normalized) else {
            return buildResponse(id: id, rdBit: rdBit, rcode: .refused, questionSlice: questionSlice, answers: [])
        }

        guard let record = registry.resolveActive(normalized) else {
            return buildResponse(id: id, rdBit: rdBit, rcode: .nxDomain, questionSlice: questionSlice, answers: [])
        }

        var answers: [([UInt8], UInt16, UInt32, [UInt8])] = []
        if qtypeRaw == DNSRecordType.a.rawValue, let v4Bytes = ipv4WireBytes(record.ipv4) {
            answers.append((encodeName(normalized), DNSRecordType.a.rawValue, record.ttlSeconds, v4Bytes))
        } else if qtypeRaw == DNSRecordType.aaaa.rawValue,
            let v6 = record.ipv6, let v6Bytes = ipv6WireBytes(v6)
        {
            answers.append((encodeName(normalized), DNSRecordType.aaaa.rawValue, record.ttlSeconds, v6Bytes))
        }
        // NODATA (noError with 0 answers) when record exists for A but client queried AAAA on an IPv4-only record.
        return buildResponse(id: id, rdBit: rdBit, rcode: .noError, questionSlice: questionSlice, answers: answers)
    }

    public static func decodeReply(_ packet: [UInt8]) throws -> DNSReply {
        guard packet.count >= 12 else {
            throw MicropodError.message("invalidArgument: truncated DNS response")
        }
        let id = (UInt16(packet[0]) << 8) | UInt16(packet[1])
        let rcode = DNSResponseCode(rawValue: packet[3] & 0x0F) ?? .formatError
        let qdCount = Int((UInt16(packet[4]) << 8) | UInt16(packet[5]))
        let anCount = Int((UInt16(packet[6]) << 8) | UInt16(packet[7]))

        var offset = 12
        for _ in 0..<qdCount {
            guard let (_, nextOffset) = decodeName(packet, start: offset), nextOffset + 4 <= packet.count else {
                throw MicropodError.message("invalidArgument: malformed DNS question")
            }
            offset = nextOffset + 4
        }

        var answers: [DNSAnswerRecord] = []
        for _ in 0..<anCount {
            guard let (name, afterName) = decodeName(packet, start: offset),
                afterName + 10 <= packet.count
            else {
                throw MicropodError.message("invalidArgument: malformed DNS answer")
            }
            let typeRaw = (UInt16(packet[afterName]) << 8) | UInt16(packet[afterName + 1])
            let ttl =
                (UInt32(packet[afterName + 4]) << 24)
                | (UInt32(packet[afterName + 5]) << 16)
                | (UInt32(packet[afterName + 6]) << 8)
                | UInt32(packet[afterName + 7])
            let rdLength = Int((UInt16(packet[afterName + 8]) << 8) | UInt16(packet[afterName + 9]))
            let rdataStart = afterName + 10
            guard rdataStart + rdLength <= packet.count else {
                throw MicropodError.message("invalidArgument: truncated DNS RDATA")
            }
            let rdata = Array(packet[rdataStart..<(rdataStart + rdLength)])
            offset = rdataStart + rdLength

            if typeRaw == DNSRecordType.a.rawValue, rdata.count == 4 {
                let ip = rdata.map(String.init).joined(separator: ".")
                answers.append(DNSAnswerRecord(name: name, type: .a, ttl: ttl, address: ip))
            } else if typeRaw == DNSRecordType.aaaa.rawValue, rdata.count == 16 {
                var addr = in6_addr()
                _ = withUnsafeMutableBytes(of: &addr) { dst in
                    rdata.withUnsafeBytes { src in memcpy(dst.baseAddress!, src.baseAddress!, 16) }
                }
                var buf = [CChar](repeating: 0, count: Int(INET6_ADDRSTRLEN))
                if inet_ntop(AF_INET6, &addr, &buf, socklen_t(buf.count)) != nil {
                    let ip = String(decoding: buf.prefix { $0 != 0 }.map(UInt8.init(bitPattern:)), as: UTF8.self)
                    answers.append(DNSAnswerRecord(name: name, type: .aaaa, ttl: ttl, address: ip))
                }
            }
        }
        return DNSReply(id: id, rcode: rcode, answers: answers)
    }

    private static func buildResponse(
        id: UInt16,
        rdBit: UInt8,
        rcode: DNSResponseCode,
        questionSlice: [UInt8],
        answers: [([UInt8], UInt16, UInt32, [UInt8])]
    ) -> [UInt8] {
        let qdCount: UInt16 = questionSlice.isEmpty ? 0 : 1
        let anCount = UInt16(answers.count)
        var out: [UInt8] = [
            UInt8(id >> 8), UInt8(id & 0xFF),
            0x84 | rdBit,  // QR=1, AA=1
            rcode.rawValue,
            UInt8(qdCount >> 8), UInt8(qdCount & 0xFF),
            UInt8(anCount >> 8), UInt8(anCount & 0xFF),
            0x00, 0x00,
            0x00, 0x00,
        ]
        out.append(contentsOf: questionSlice)
        for (nameBytes, rtype, ttl, rdata) in answers {
            out.append(contentsOf: nameBytes)
            out.append(UInt8(rtype >> 8))
            out.append(UInt8(rtype & 0xFF))
            out.append(0x00)
            out.append(0x01)  // IN
            out.append(UInt8((ttl >> 24) & 0xFF))
            out.append(UInt8((ttl >> 16) & 0xFF))
            out.append(UInt8((ttl >> 8) & 0xFF))
            out.append(UInt8(ttl & 0xFF))
            out.append(UInt8((rdata.count >> 8) & 0xFF))
            out.append(UInt8(rdata.count & 0xFF))
            out.append(contentsOf: rdata)
        }
        return out
    }

    private static func encodeName(_ name: String) -> [UInt8] {
        var out: [UInt8] = []
        for label in name.split(separator: ".") {
            let utf8 = Array(label.utf8)
            out.append(UInt8(utf8.count))
            out.append(contentsOf: utf8)
        }
        out.append(0x00)
        return out
    }

    private static func decodeName(_ packet: [UInt8], start: Int) -> (String, Int)? {
        var labels: [String] = []
        var offset = start
        var jumped = false
        var endOffset = start
        var hops = 0
        while offset < packet.count {
            hops += 1
            if hops > 64 { return nil }
            let length = Int(packet[offset])
            if length == 0 {
                if !jumped { endOffset = offset + 1 }
                return (labels.joined(separator: "."), endOffset)
            }
            if (length & 0xC0) == 0xC0 {
                guard offset + 1 < packet.count else { return nil }
                let pointer = ((length & 0x3F) << 8) | Int(packet[offset + 1])
                if !jumped { endOffset = offset + 2 }
                jumped = true
                offset = pointer
                continue
            }
            offset += 1
            guard offset + length <= packet.count else { return nil }
            let label = String(decoding: packet[offset..<(offset + length)], as: UTF8.self)
            labels.append(label)
            offset += length
        }
        return nil
    }

    private static func ipv4WireBytes(_ ip: String) -> [UInt8]? {
        var addr = in_addr()
        guard inet_pton(AF_INET, ip, &addr) == 1 else { return nil }
        return withUnsafeBytes(of: &addr) { Array($0) }
    }

    private static func ipv6WireBytes(_ ip: String) -> [UInt8]? {
        var addr = in6_addr()
        guard inet_pton(AF_INET6, ip, &addr) == 1 else { return nil }
        return withUnsafeBytes(of: &addr) { Array($0) }
    }
}

private final class LocalDNSChannelHandler: ChannelInboundHandler, @unchecked Sendable {
    typealias InboundIn = AddressedEnvelope<ByteBuffer>
    typealias OutboundOut = AddressedEnvelope<ByteBuffer>

    private let registry: LocalDomainRegistry

    init(registry: LocalDomainRegistry) {
        self.registry = registry
    }

    func channelRead(context: ChannelHandlerContext, data: NIOAny) {
        let envelope = unwrapInboundIn(data)
        var buffer = envelope.data
        guard let bytes = buffer.readBytes(length: buffer.readableBytes),
            let replyBytes = LocalDomainDNSWire.handleQuery(bytes, registry: registry)
        else { return }
        var outBuf = context.channel.allocator.buffer(capacity: replyBytes.count)
        outBuf.writeBytes(replyBytes)
        let response = AddressedEnvelope(remoteAddress: envelope.remoteAddress, data: outBuf)
        context.writeAndFlush(wrapOutboundOut(response), promise: nil)
    }
}

/// Real loopback UDP DNS server answering queries strictly within `registry.config.ownedSuffix`.
public final class LocalDomainDNSServer: @unchecked Sendable {
    public let registry: LocalDomainRegistry
    private let lock = NSLock()
    private var channel: Channel?
    public private(set) var boundPort: UInt16 = 0

    public init(registry: LocalDomainRegistry) {
        self.registry = registry
    }

    /// Starts listening on `host:port` (`port == 0` picks an ephemeral loopback port).
    @discardableResult
    public func start(host: String = "127.0.0.1", port: UInt16 = 0) throws -> UInt16 {
        let group = MultiThreadedEventLoopGroup.singleton
        let bootstrap = DatagramBootstrap(group: group)
            .channelOption(.socketOption(.so_reuseaddr), value: 1)
            .channelInitializer { [registry] ch in
                ch.pipeline.addHandler(LocalDNSChannelHandler(registry: registry))
            }
        let ch = try bootstrap.bind(host: host, port: Int(port)).wait()
        let actualPort = UInt16(ch.localAddress?.port ?? Int(port))
        lock.withLock {
            self.channel = ch
            self.boundPort = actualPort
        }
        return actualPort
    }

    public func stop() {
        let ch = lock.withLock {
            defer { channel = nil }
            return channel
        }
        if let ch {
            if ch.eventLoop.inEventLoop {
                ch.close(promise: nil)
            } else {
                try? ch.close().wait()
            }
        }
    }

    /// Sends one live UDP DNS query against `host:port` and decodes the wire reply.
    public static func query(
        name: String,
        type: DNSRecordType = .a,
        host: String = "127.0.0.1",
        port: UInt16,
        timeoutSeconds: Double = 2.0
    ) throws -> DNSReply {
        let fd = Darwin.socket(AF_INET, SOCK_DGRAM, 0)
        guard fd >= 0 else {
            throw MicropodError.message("socket failed: \(String(cString: strerror(errno)))")
        }
        defer { Darwin.close(fd) }

        var tv = timeval(
            tv_sec: Int(timeoutSeconds),
            tv_usec: Int32((timeoutSeconds - floor(timeoutSeconds)) * 1_000_000))
        _ = setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))

        var serverAddr = sockaddr_in()
        serverAddr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        serverAddr.sin_family = sa_family_t(AF_INET)
        serverAddr.sin_port = port.bigEndian
        guard inet_pton(AF_INET, host, &serverAddr.sin_addr) == 1 else {
            throw MicropodError.message("invalidArgument: invalid DNS server IP '\(host)'")
        }

        let queryID = UInt16.random(in: 1...65534)
        let packet = LocalDomainDNSWire.encodeQuery(id: queryID, name: name, qtype: type)
        let sent = withUnsafePointer(to: &serverAddr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                packet.withUnsafeBytes { buf in
                    Darwin.sendto(fd, buf.baseAddress, buf.count, 0, sa, socklen_t(MemoryLayout<sockaddr_in>.size))
                }
            }
        }
        guard sent == packet.count else {
            throw MicropodError.message("DNS sendto failed: \(String(cString: strerror(errno)))")
        }

        var responseBuf = [UInt8](repeating: 0, count: 1500)
        let received = Darwin.recv(fd, &responseBuf, responseBuf.count, 0)
        guard received > 0 else {
            throw MicropodError.message("DNS recv failed or timed out: \(String(cString: strerror(errno)))")
        }
        return try LocalDomainDNSWire.decodeReply(Array(responseBuf.prefix(received)))
    }
}

// MARK: - Host Proxy Synchronization, Loop Avoidance & Redaction

/// Snapshot of macOS system proxy configuration.
public struct ProxyHostConfig: Codable, Sendable, Equatable {
    public var httpProxy: String?
    public var httpsProxy: String?
    public var socksProxy: String?
    public var pacURL: String?
    public var noProxy: [String]

    public init(
        httpProxy: String? = nil,
        httpsProxy: String? = nil,
        socksProxy: String? = nil,
        pacURL: String? = nil,
        noProxy: [String] = []
    ) {
        self.httpProxy = httpProxy
        self.httpsProxy = httpsProxy
        self.socksProxy = socksProxy
        self.pacURL = pacURL
        self.noProxy = noProxy
    }
}

/// Per-workload override controlling how host proxy settings propagate into a workload.
public enum ProxyWorkloadOverride: Sendable, Equatable {
    case inheritHost
    case disabled
    case custom(ProxyHostConfig)
}

/// Computed proxy environment for a workload, plus redacted diagnostics and unsupported-feature notices.
public struct ProxySyncResult: Sendable, Equatable {
    public let environment: [String: String]
    public let redactedEnvironment: [String: String]
    public let bypassPatterns: [String]
    public let warnings: [String]
}

/// Synchronizes macOS HTTP/HTTPS proxy settings into workloads with loop avoidance,
/// credential redaction, per-workload overrides, and explicit PAC/SOCKS limitations.
public enum ProxyEnvironmentSync {
    public static func compute(
        hostConfig: ProxyHostConfig,
        override: ProxyWorkloadOverride = .inheritHost,
        ownedDomainSuffix: String = LocalDomainConfig.defaultOwnedSuffix,
        hostGatewayAlias: String = SandboxForwarding.hostAlias
    ) throws -> ProxySyncResult {
        let effective: ProxyHostConfig
        switch override {
        case .inheritHost:
            effective = hostConfig
        case .disabled:
            return ProxySyncResult(environment: [:], redactedEnvironment: [:], bypassPatterns: [], warnings: [])
        case .custom(let custom):
            effective = custom
        }

        var warnings: [String] = []
        if let pac = effective.pacURL, !pac.isEmpty {
            warnings.append(
                "PAC auto-configuration (\(DiagnosticRedactor.redactText(pac))) is not automatically evaluated for Linux workloads; configure explicit HTTP_PROXY/HTTPS_PROXY or a per-workload override."
            )
        }
        if let socks = effective.socksProxy, !socks.isEmpty {
            warnings.append(
                "SOCKS proxy (\(DiagnosticRedactor.redactText(socks))) is not automatically translated into HTTP_PROXY/HTTPS_PROXY; workloads requiring SOCKS must configure ALL_PROXY explicitly."
            )
        }

        // Always bypass loopback, owned local domains, and the host gateway alias to prevent proxy loops.
        var bypass: [String] = [
            "localhost",
            "127.0.0.1",
            "::1",
            ".\(ownedDomainSuffix)",
            ownedDomainSuffix,
            hostGatewayAlias,
        ]
        for entry in effective.noProxy {
            let trimmed = entry.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty && !bypass.contains(trimmed) {
                bypass.append(trimmed)
            }
        }

        var env: [String: String] = [:]
        if let http = effective.httpProxy?.trimmingCharacters(in: .whitespacesAndNewlines), !http.isEmpty {
            try validateNoProxyLoop(urlString: http, ownedDomainSuffix: ownedDomainSuffix)
            env["HTTP_PROXY"] = http
            env["http_proxy"] = http
        }
        if let https = effective.httpsProxy?.trimmingCharacters(in: .whitespacesAndNewlines), !https.isEmpty {
            try validateNoProxyLoop(urlString: https, ownedDomainSuffix: ownedDomainSuffix)
            env["HTTPS_PROXY"] = https
            env["https_proxy"] = https
        }
        if !env.isEmpty {
            let joined = bypass.joined(separator: ",")
            env["NO_PROXY"] = joined
            env["no_proxy"] = joined
        }

        var redacted: [String: String] = [:]
        for (k, v) in env {
            redacted[k] = DiagnosticRedactor.redactText(v)
        }

        return ProxySyncResult(
            environment: env,
            redactedEnvironment: redacted,
            bypassPatterns: bypass,
            warnings: warnings)
    }

    private static func validateNoProxyLoop(urlString: String, ownedDomainSuffix: String) throws {
        guard let url = URL(string: urlString), let host = url.host?.lowercased(), !host.isEmpty else {
            throw MicropodError.message(
                "invalidArgument: invalid proxy URL '\(DiagnosticRedactor.redactText(urlString))'")
        }
        let normalized = LocalDomainConfig.normalizeHostname(host)
        if normalized == ownedDomainSuffix || normalized.hasSuffix(".\(ownedDomainSuffix)") {
            throw MicropodError.message(
                "invalidArgument: proxy loop detected — proxy host '\(normalized)' is inside Micropod's owned domain '\(ownedDomainSuffix)'"
            )
        }
    }
}
