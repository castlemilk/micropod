import Crypto
import Darwin
import Foundation
import MicropodCore
import NIOCore
import NIOPosix
import NIOSSL
import Security
import X509

// MARK: - Opt-In Local Development HTTPS CA & Reverse Proxy (#186)

/// Translates macOS Keychain and privileged helper failures into actionable operator errors.
public enum LocalCAKeychainError: Sendable {
    public static func classify(status: OSStatus, operation: String) -> MicropodError {
        switch status {
        case errSecInteractionNotAllowed:
            return MicropodError.message(
                "failedPrecondition: macOS Keychain is locked during \(operation) "
                    + "(errSecInteractionNotAllowed); unlock your login keychain with "
                    + "`security unlock-keychain` or run interactively in a GUI session.")
        case errSecAuthFailed:
            return MicropodError.message(
                "permissionDenied: Keychain authentication failed during \(operation) "
                    + "(errSecAuthFailed); verify user authorization or dedicated-account keychain password.")
        case errSecUserCanceled:
            return MicropodError.message(
                "cancelled: user cancelled Keychain authorization prompt during \(operation) (errSecUserCanceled).")
        case errSecItemNotFound:
            return MicropodError.message(
                "notFound: Micropod local HTTPS CA item not found in Keychain during \(operation) (errSecItemNotFound)."
            )
        default:
            return MicropodError.message(
                "unavailable: Keychain \(operation) failed with OSStatus \(status); "
                    + "verify Keychain access and helper identity.")
        }
    }

    public static func helperIdentityFailure(reason: String) -> MicropodError {
        MicropodError.message(
            "permissionDenied: local HTTPS trust helper identity check failed (\(reason)); "
                + "reinstall or re-sign Micropod before modifying system trust settings.")
    }
}

/// Explicit opt-in lifecycle state of the local development HTTPS CA.
public enum LocalCATrustState: String, Codable, Sendable, Equatable {
    case uninitialized
    case initializedUntrusted = "initialized-untrusted"
    case trusted
    case uninstalled
}

/// Public, non-secret status of `LocalDevelopmentCA` (never includes private key material).
public struct LocalCAStatus: Codable, Sendable, Equatable {
    public static let currentSchema = 1

    public let schema: Int
    public let ownedSuffix: String
    public let trustState: LocalCATrustState
    public let generation: Int
    public let caFingerprintSHA256: String?
    public let caDirectoryPath: String
    public let isSeparateFromSandboxCA: Bool
    public let createdAt: Date?
    public let expiresAt: Date?

    public var isEnabled: Bool {
        trustState == .trusted && caFingerprintSHA256 != nil
    }
}

/// A short-lived leaf certificate issued strictly for one hostname inside the owned namespace.
public struct LocalIssuedLeafCertificate: Sendable {
    public let hostname: String
    public let caGeneration: Int
    public let leafPEM: String
    public let leafDER: Data
    public let caPEM: String
    public let caDER: Data
    public let notValidAfter: Date
}

/// Opt-in local development Certificate Authority strictly separate from `SandboxCA`
/// (outbound secret-injection MITM) and from registry/application credentials.
///
/// Remains disabled by default until trust is explicitly established.
public final class LocalDevelopmentCA: @unchecked Sendable {
    public static var defaultDirectory: URL {
        FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".micropod/local-https/ca", isDirectory: true)
    }

    public let directory: URL
    public let config: LocalDomainConfig

    private let lock = NSLock()
    private var certificate: Certificate?
    private var caKey: P256.Signing.PrivateKey?
    private var caPEMCache: String?
    private var caDERCache: Data?
    private var leafKey = P256.Signing.PrivateKey()
    private var state: LocalCAStatus
    private var sslContexts: [String: NIOSSLContext] = [:]

    public init(
        config: LocalDomainConfig,
        directory: URL = LocalDevelopmentCA.defaultDirectory
    ) throws {
        // Enforce strict physical separation from SandboxCA (~/.micropod/sandbox/ca).
        let stdDir = directory.standardizedFileURL.path
        let sandboxDir = SandboxCA.directory.standardizedFileURL.path
        if stdDir == sandboxDir || stdDir.hasPrefix(sandboxDir + "/") {
            throw MicropodError.message(
                "invalidArgument: local development HTTPS CA must be strictly separate from SandboxCA (\(sandboxDir))")
        }
        self.config = config
        self.directory = directory

        let stateURL = directory.appendingPathComponent("state.json")
        let certURL = directory.appendingPathComponent("ca.pem")
        let keyURL = directory.appendingPathComponent("ca-key.pem")

        if let data = try? Data(contentsOf: stateURL),
            let loaded = try? Self.makeDecoder().decode(LocalCAStatus.self, from: data)
        {
            self.state = loaded
            if let certPEM = try? String(contentsOf: certURL, encoding: .utf8),
                let keyPEM = try? String(contentsOf: keyURL, encoding: .utf8),
                let cert = try? Certificate(pemEncoded: certPEM),
                let key = try? P256.Signing.PrivateKey(pemRepresentation: keyPEM)
            {
                self.certificate = cert
                self.caKey = key
                self.caPEMCache = certPEM
                self.caDERCache = try? Data(cert.serializeAsPEM().derBytes)
            }
        } else {
            self.state = LocalCAStatus(
                schema: LocalCAStatus.currentSchema,
                ownedSuffix: config.ownedSuffix,
                trustState: .uninitialized,
                generation: 0,
                caFingerprintSHA256: nil,
                caDirectoryPath: directory.path,
                isSeparateFromSandboxCA: true,
                createdAt: nil,
                expiresAt: nil)
        }
    }

    public var caCertificateURL: URL { directory.appendingPathComponent("ca.pem") }
    public var caKeyURL: URL { directory.appendingPathComponent("ca-key.pem") }
    public var stateURL: URL { directory.appendingPathComponent("state.json") }

    public var isEnabled: Bool {
        lock.withLock { state.isEnabled && certificate != nil && caKey != nil }
    }

    public func status() -> LocalCAStatus {
        lock.withLock { state }
    }

    /// Public CA PEM certificate (safe to export or pass to trust anchors; never contains private key).
    public func caCertificatePEM() throws -> String {
        try lock.withLock {
            guard let pem = caPEMCache else {
                throw MicropodError.message("failedPrecondition: local development HTTPS CA is not initialized")
            }
            return pem
        }
    }

    /// Initializes the local development CA. Remains untrusted (`disabled`) unless `markTrusted` is true
    /// after explicit operator trust establishment.
    @discardableResult
    public func initialize(markTrusted: Bool = false) throws -> LocalCAStatus {
        try lock.withLock {
            if certificate == nil || caKey == nil {
                try mintNewCALocked(generation: max(1, state.generation + 1), trusted: markTrusted)
            } else if markTrusted {
                state = LocalCAStatus(
                    schema: LocalCAStatus.currentSchema,
                    ownedSuffix: config.ownedSuffix,
                    trustState: .trusted,
                    generation: state.generation,
                    caFingerprintSHA256: state.caFingerprintSHA256,
                    caDirectoryPath: directory.path,
                    isSeparateFromSandboxCA: true,
                    createdAt: state.createdAt,
                    expiresAt: state.expiresAt)
                try persistStateLocked()
            }
            return state
        }
    }

    /// Explicitly marks trust as established (opt-in activation gate).
    @discardableResult
    public func markTrustEstablished() throws -> LocalCAStatus {
        try lock.withLock {
            guard certificate != nil, caKey != nil else {
                throw MicropodError.message(
                    "failedPrecondition: initialize the local HTTPS CA before establishing trust")
            }
            state = LocalCAStatus(
                schema: LocalCAStatus.currentSchema,
                ownedSuffix: config.ownedSuffix,
                trustState: .trusted,
                generation: state.generation,
                caFingerprintSHA256: state.caFingerprintSHA256,
                caDirectoryPath: directory.path,
                isSeparateFromSandboxCA: true,
                createdAt: state.createdAt,
                expiresAt: state.expiresAt)
            try persistStateLocked()
            return state
        }
    }

    /// Rotates the local development CA keypair and certificate, bumping generation and invalidating
    /// cached leaf SSL contexts while preserving all service routes in `LocalHTTPSRouter`.
    @discardableResult
    public func rotateCA(preserveTrustState: Bool = true) throws -> LocalCAStatus {
        try lock.withLock {
            let nextGen = max(1, state.generation + 1)
            let trusted = preserveTrustState && state.trustState == .trusted
            try mintNewCALocked(generation: nextGen, trusted: trusted)
            return state
        }
    }

    /// Removes ONLY Micropod's local development CA files and disables the feature.
    /// Never touches `SandboxCA` or unrelated certificates/configuration.
    public func uninstall() throws {
        try lock.withLock {
            for url in [caKeyURL, caCertificateURL, stateURL] {
                if FileManager.default.fileExists(atPath: url.path) {
                    try FileManager.default.removeItem(at: url)
                }
            }
            certificate = nil
            caKey = nil
            caPEMCache = nil
            caDERCache = nil
            sslContexts.removeAll()
            state = LocalCAStatus(
                schema: LocalCAStatus.currentSchema,
                ownedSuffix: config.ownedSuffix,
                trustState: .uninstalled,
                generation: state.generation,
                caFingerprintSHA256: nil,
                caDirectoryPath: directory.path,
                isSeparateFromSandboxCA: true,
                createdAt: nil,
                expiresAt: nil)
        }
    }

    /// Issues a scoped P-256 SAN leaf certificate strictly within `config.ownedSuffix`.
    public func issueLeafCertificate(
        for hostname: String,
        validityDays: Int = 30
    ) throws -> LocalIssuedLeafCertificate {
        let normalized = LocalDomainConfig.normalizeHostname(hostname)
        guard config.owns(hostname: normalized) else {
            throw MicropodError.message(
                "permissionDenied: refusing to issue local HTTPS certificate for '\(hostname)' outside owned namespace '\(config.ownedSuffix)'"
            )
        }
        return try lock.withLock {
            guard state.isEnabled, let cert = certificate, let key = caKey,
                let caPEM = caPEMCache, let caDER = caDERCache
            else {
                throw MicropodError.message(
                    "failedPrecondition: local HTTPS is disabled until CA trust is explicitly established")
            }
            let now = Date()
            let expiry = now.addingTimeInterval(TimeInterval(max(1, validityDays) * 86400))
            let leaf = try Certificate(
                version: .v3,
                serialNumber: .init(),
                publicKey: .init(leafKey.publicKey),
                notValidBefore: now.addingTimeInterval(-300),
                notValidAfter: expiry,
                issuer: cert.subject,
                subject: try DistinguishedName { CommonName(normalized) },
                extensions: try Certificate.Extensions {
                    Critical(BasicConstraints.notCertificateAuthority)
                    Critical(KeyUsage(digitalSignature: true))
                    try ExtendedKeyUsage([.serverAuth])
                    SubjectAlternativeNames([.dnsName(normalized)])
                },
                issuerPrivateKey: .init(key))
            let leafDoc = try leaf.serializeAsPEM()
            return LocalIssuedLeafCertificate(
                hostname: normalized,
                caGeneration: state.generation,
                leafPEM: leafDoc.pemString,
                leafDER: Data(leafDoc.derBytes),
                caPEM: caPEM,
                caDER: caDER,
                notValidAfter: expiry)
        }
    }

    /// Returns a cached `NIOSSLContext` for an owned hostname, invalidated automatically on CA rotation.
    public func serverContext(for hostname: String) throws -> NIOSSLContext {
        let normalized = LocalDomainConfig.normalizeHostname(hostname)
        guard config.owns(hostname: normalized) else {
            throw MicropodError.message(
                "permissionDenied: refusing TLS context for '\(hostname)' outside '\(config.ownedSuffix)'")
        }
        let cacheKey = lock.withLock { "\(state.generation):\(normalized)" }
        if let existing = lock.withLock({ sslContexts[cacheKey] }) {
            return existing
        }
        let issued = try issueLeafCertificate(for: normalized)
        let leafKeyPEM = lock.withLock { leafKey.pemRepresentation }
        var tlsConfig = TLSConfiguration.makeServerConfiguration(
            certificateChain: [
                .certificate(try NIOSSLCertificate(bytes: Array(issued.leafPEM.utf8), format: .pem)),
                .certificate(try NIOSSLCertificate(bytes: Array(issued.caPEM.utf8), format: .pem)),
            ],
            privateKey: .privateKey(try NIOSSLPrivateKey(bytes: Array(leafKeyPEM.utf8), format: .pem)))
        tlsConfig.applicationProtocols = ["http/1.1"]
        let context = try NIOSSLContext(configuration: tlsConfig)
        lock.withLock { sslContexts[cacheKey] = context }
        return context
    }

    /// Evaluates a leaf certificate against the anchored local CA using macOS's native `Security.framework`
    /// (`SecTrustEvaluateWithError` with `SecTrustSetAnchorCertificatesOnly(trust, true)`).
    public static func verifyLeafTrustWithMacOSSecTrust(
        leafDER: Data,
        caDER: Data,
        hostname: String
    ) throws {
        guard let leafCert = SecCertificateCreateWithData(nil, leafDER as CFData),
            let caCert = SecCertificateCreateWithData(nil, caDER as CFData)
        else {
            throw MicropodError.message("invalidArgument: failed to parse DER certificates for SecTrust evaluation")
        }
        let policy = SecPolicyCreateSSL(true, hostname as CFString)
        var trustRef: SecTrust?
        let createStatus = SecTrustCreateWithCertificates([leafCert] as CFArray, policy, &trustRef)
        guard createStatus == errSecSuccess, let trust = trustRef else {
            throw LocalCAKeychainError.classify(status: createStatus, operation: "SecTrustCreateWithCertificates")
        }
        let anchorStatus = SecTrustSetAnchorCertificates(trust, [caCert] as CFArray)
        guard anchorStatus == errSecSuccess else {
            throw LocalCAKeychainError.classify(status: anchorStatus, operation: "SecTrustSetAnchorCertificates")
        }
        let onlyStatus = SecTrustSetAnchorCertificatesOnly(trust, true)
        guard onlyStatus == errSecSuccess else {
            throw LocalCAKeychainError.classify(status: onlyStatus, operation: "SecTrustSetAnchorCertificatesOnly")
        }
        var cfError: CFError?
        let trusted = SecTrustEvaluateWithError(trust, &cfError)
        guard trusted else {
            let detail = (cfError as Error?)?.localizedDescription ?? "unknown SecTrust failure"
            throw MicropodError.message("failedPrecondition: macOS SecTrust verification failed: \(detail)")
        }
    }

    // MARK: - Private helpers

    private func mintNewCALocked(generation: Int, trusted: Bool) throws {
        try FileManager.default.createDirectory(
            at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        _ = chmod(directory.path, 0o700)

        let key = P256.Signing.PrivateKey()
        let name = try DistinguishedName {
            OrganizationName("Micropod Local Development")
            CommonName("Micropod Local HTTPS CA (\(config.ownedSuffix) gen-\(generation))")
        }
        let now = Date(timeIntervalSince1970: floor(Date().timeIntervalSince1970))
        let expiry = Date(timeIntervalSince1970: floor(now.addingTimeInterval(5 * 365 * 86400).timeIntervalSince1970))
        let cert = try Certificate(
            version: .v3,
            serialNumber: .init(),
            publicKey: .init(key.publicKey),
            notValidBefore: now.addingTimeInterval(-300),
            notValidAfter: expiry,
            issuer: name,
            subject: name,
            extensions: try Certificate.Extensions {
                Critical(BasicConstraints.isCertificateAuthority(maxPathLength: 0))
                Critical(KeyUsage(keyCertSign: true, cRLSign: true))
            },
            issuerPrivateKey: .init(key))

        let pemDoc = try cert.serializeAsPEM()
        let derData = Data(pemDoc.derBytes)
        let fp = SHA256.hash(data: derData).map { String(format: "%02x", $0) }.joined()

        try Self.writeAtomic(data: Data(key.pemRepresentation.utf8), to: caKeyURL, mode: 0o600)
        try Self.writeAtomic(data: Data(pemDoc.pemString.utf8), to: caCertificateURL, mode: 0o644)

        self.certificate = cert
        self.caKey = key
        self.caPEMCache = pemDoc.pemString
        self.caDERCache = derData
        self.leafKey = P256.Signing.PrivateKey()
        self.sslContexts.removeAll()
        self.state = LocalCAStatus(
            schema: LocalCAStatus.currentSchema,
            ownedSuffix: config.ownedSuffix,
            trustState: trusted ? .trusted : .initializedUntrusted,
            generation: generation,
            caFingerprintSHA256: fp,
            caDirectoryPath: directory.path,
            isSeparateFromSandboxCA: true,
            createdAt: now,
            expiresAt: expiry)
        try persistStateLocked()
    }

    private func persistStateLocked() throws {
        let data = try Self.makeEncoder().encode(state)
        try Self.writeAtomic(data: data, to: stateURL, mode: 0o600)
    }

    private static func writeAtomic(data: Data, to url: URL, mode: Int) throws {
        let dir = url.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let tmp = dir.appendingPathComponent(".\(url.lastPathComponent).tmp-\(UUID().uuidString.prefix(8))")
        let fd = open(tmp.path, O_WRONLY | O_CREAT | O_TRUNC, mode_t(mode))
        guard fd >= 0 else {
            throw MicropodError.message("open \(tmp.path): \(String(cString: strerror(errno)))")
        }
        do {
            try data.withUnsafeBytes { raw in
                guard let base = raw.baseAddress else { return }
                var written = 0
                while written < raw.count {
                    let n = Darwin.write(fd, base.advanced(by: written), raw.count - written)
                    if n < 0 {
                        if errno == EINTR { continue }
                        throw MicropodError.message("write \(tmp.path): \(String(cString: strerror(errno)))")
                    }
                    written += n
                }
            }
            if fcntl(fd, F_FULLFSYNC) != 0 { _ = fsync(fd) }
            Darwin.close(fd)
            guard rename(tmp.path, url.path) == 0 else {
                let code = errno
                unlink(tmp.path)
                throw MicropodError.message("rename \(url.path): \(String(cString: strerror(code)))")
            }
        } catch {
            Darwin.close(fd)
            unlink(tmp.path)
            throw error
        }
    }

    private static func makeEncoder() -> JSONEncoder {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        return encoder
    }

    private static func makeDecoder() -> JSONDecoder {
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return decoder
    }
}

// MARK: - Service Route Registry

/// One owned local HTTPS/HTTP reverse-proxy route mapped to a backend workload endpoint.
public struct LocalServiceRoute: Codable, Sendable, Equatable {
    public let hostname: String
    public let serviceID: String
    public let kind: LocalDomainWorkloadKind
    public let backendHost: String
    public let backendPort: UInt16
    public let updatedAt: Date

    public init(
        hostname: String,
        serviceID: String,
        kind: LocalDomainWorkloadKind,
        backendHost: String = "127.0.0.1",
        backendPort: UInt16,
        updatedAt: Date = Date()
    ) {
        self.hostname = LocalDomainConfig.normalizeHostname(hostname)
        self.serviceID = serviceID
        self.kind = kind
        self.backendHost = backendHost
        self.backendPort = backendPort
        self.updatedAt = Date(timeIntervalSince1970: floor(updatedAt.timeIntervalSince1970))
    }
}

/// Manages owned service routes with deterministic collision and ambiguous-port refusal,
/// lifecycle removal, and restart/rotation persistence.
public final class LocalHTTPSRouter: @unchecked Sendable {
    public let config: LocalDomainConfig
    public let stateURL: URL?

    private let lock = NSLock()
    private var routes: [String: LocalServiceRoute] = [:]

    public init(config: LocalDomainConfig, stateURL: URL? = nil) throws {
        self.config = config
        self.stateURL = stateURL
        if let stateURL, FileManager.default.fileExists(atPath: stateURL.path) {
            let data = try Data(contentsOf: stateURL)
            let decoder = JSONDecoder()
            decoder.dateDecodingStrategy = .iso8601
            let loaded = try decoder.decode([LocalServiceRoute].self, from: data)
            for route in loaded where config.owns(hostname: route.hostname) {
                routes[route.hostname] = route
            }
        }
    }

    /// Registers a service route, enforcing owned namespace, explicit port selection when multiple
    /// ports are exposed, and deterministic collision refusal across distinct services.
    @discardableResult
    public func register(
        hostname: String,
        serviceID: String,
        kind: LocalDomainWorkloadKind,
        backendHost: String = "127.0.0.1",
        selectedPort: UInt16? = nil,
        declaredPorts: [UInt16] = []
    ) throws -> LocalServiceRoute {
        let normalized = LocalDomainConfig.normalizeHostname(hostname)
        guard config.owns(hostname: normalized) else {
            throw MicropodError.message(
                "permissionDenied: route '\(hostname)' is outside owned namespace '\(config.ownedSuffix)'")
        }

        let targetPort: UInt16
        if let selectedPort {
            guard selectedPort > 0 else {
                throw MicropodError.message("invalidArgument: backend port must be > 0")
            }
            if !declaredPorts.isEmpty && !declaredPorts.contains(selectedPort) {
                throw MicropodError.message(
                    "invalidArgument: selected port \(selectedPort) is not among declared ports \(declaredPorts)")
            }
            targetPort = selectedPort
        } else if declaredPorts.count == 1, let only = declaredPorts.first, only > 0 {
            targetPort = only
        } else if declaredPorts.count > 1 {
            let portsText = declaredPorts.sorted().map(String.init).joined(separator: ", ")
            throw MicropodError.message(
                "invalidArgument: ambiguous backend ports [\(portsText)] for '\(normalized)'; select an explicit port")
        } else {
            throw MicropodError.message("invalidArgument: no backend port specified for '\(normalized)'")
        }

        let route = LocalServiceRoute(
            hostname: normalized,
            serviceID: serviceID,
            kind: kind,
            backendHost: backendHost,
            backendPort: targetPort)

        return try lock.withLock {
            if let existing = routes[normalized], existing.serviceID != serviceID {
                throw MicropodError.message(
                    "alreadyExists: route collision on '\(normalized)' (owned by '\(existing.serviceID)', requested by '\(serviceID)')"
                )
            }
            routes[normalized] = route
            try persistLocked()
            return route
        }
    }

    public func removeService(serviceID: String) throws {
        try lock.withLock {
            routes = routes.filter { $0.value.serviceID != serviceID }
            try persistLocked()
        }
    }

    public func route(for hostname: String) -> LocalServiceRoute? {
        let normalized = LocalDomainConfig.normalizeHostname(hostname)
        guard config.owns(hostname: normalized) else { return nil }
        return lock.withLock { routes[normalized] }
    }

    public func listRoutes() -> [LocalServiceRoute] {
        lock.withLock { routes.values.sorted { $0.hostname < $1.hostname } }
    }

    private func persistLocked() throws {
        guard let stateURL else { return }
        try FileManager.default.createDirectory(
            at: stateURL.deletingLastPathComponent(), withIntermediateDirectories: true,
            attributes: [.posixPermissions: 0o700])
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        let data = try encoder.encode(routes.values.sorted { $0.hostname < $1.hostname })
        try data.write(to: stateURL, options: .atomic)
    }
}

// MARK: - TLS ClientHello SNI Parser & SwiftNIO Reverse Proxy

enum TLSClientHelloSNIResult: Sendable, Equatable {
    case needMoreBytes
    case found(String)
    case missingOrInvalid
}

/// Parses the RFC 6066 `server_name` (SNI) extension from a buffered TLS `ClientHello` record.
enum TLSClientHelloSNIParser {
    static func parse(_ bytes: [UInt8]) -> TLSClientHelloSNIResult {
        // TLS record header: 5 bytes (content_type=0x16, version 2B, length 2B).
        guard bytes.count >= 5 else { return .needMoreBytes }
        guard bytes[0] == 0x16 else { return .missingOrInvalid }
        let recordLength = (Int(bytes[3]) << 8) | Int(bytes[4])
        guard bytes.count >= 5 + recordLength else { return .needMoreBytes }

        var idx = 5
        let end = 5 + recordLength
        // Handshake header: type=0x01 (ClientHello), 3-byte length.
        guard idx + 4 <= end, bytes[idx] == 0x01 else { return .missingOrInvalid }
        idx += 4
        // ClientHello: legacy_version (2) + random (32).
        guard idx + 34 <= end else { return .missingOrInvalid }
        idx += 34
        // Session ID.
        guard idx + 1 <= end else { return .missingOrInvalid }
        let sessionLen = Int(bytes[idx])
        idx += 1 + sessionLen
        // Cipher suites.
        guard idx + 2 <= end else { return .missingOrInvalid }
        let cipherLen = (Int(bytes[idx]) << 8) | Int(bytes[idx + 1])
        idx += 2 + cipherLen
        // Compression methods.
        guard idx + 1 <= end else { return .missingOrInvalid }
        let compLen = Int(bytes[idx])
        idx += 1 + compLen
        // Extensions block.
        guard idx + 2 <= end else { return .missingOrInvalid }
        let extTotalLen = (Int(bytes[idx]) << 8) | Int(bytes[idx + 1])
        idx += 2
        let extEnd = min(end, idx + extTotalLen)

        while idx + 4 <= extEnd {
            let extType = (Int(bytes[idx]) << 8) | Int(bytes[idx + 1])
            let extLen = (Int(bytes[idx + 2]) << 8) | Int(bytes[idx + 3])
            idx += 4
            guard idx + extLen <= extEnd else { return .missingOrInvalid }
            if extType == 0x0000 {  // server_name
                var sniIdx = idx
                guard sniIdx + 2 <= idx + extLen else { return .missingOrInvalid }
                let listLen = (Int(bytes[sniIdx]) << 8) | Int(bytes[sniIdx + 1])
                sniIdx += 2
                let listEnd = min(idx + extLen, sniIdx + listLen)
                while sniIdx + 3 <= listEnd {
                    let nameType = bytes[sniIdx]
                    let nameLen = (Int(bytes[sniIdx + 1]) << 8) | Int(bytes[sniIdx + 2])
                    sniIdx += 3
                    guard sniIdx + nameLen <= listEnd else { return .missingOrInvalid }
                    if nameType == 0x00 {
                        let host = String(decoding: bytes[sniIdx..<(sniIdx + nameLen)], as: UTF8.self)
                        return .found(LocalDomainConfig.normalizeHostname(host))
                    }
                    sniIdx += nameLen
                }
            }
            idx += extLen
        }
        return .missingOrInvalid
    }
}

/// Peeks the TLS `ClientHello` SNI hostname, verifies it belongs to an active owned route,
/// installs `NIOSSLServerHandler` with the dynamically minted SAN leaf cert, and forwards bytes.
private final class SNISelectingTLSHandler: ChannelInboundHandler, RemovableChannelHandler, @unchecked Sendable {
    typealias InboundIn = ByteBuffer
    typealias InboundOut = ByteBuffer

    private let ca: LocalDevelopmentCA
    private let router: LocalHTTPSRouter
    private var buffer: ByteBuffer?
    private var upgraded = false

    init(ca: LocalDevelopmentCA, router: LocalHTTPSRouter) {
        self.ca = ca
        self.router = router
    }

    func channelRead(context: ChannelHandlerContext, data: NIOAny) {
        var chunk = unwrapInboundIn(data)
        if upgraded {
            context.fireChannelRead(wrapInboundOut(chunk))
            return
        }
        if buffer == nil {
            buffer = chunk
        } else {
            buffer?.writeBuffer(&chunk)
        }
        guard let accumulated = buffer,
            let bytes = accumulated.getBytes(at: accumulated.readerIndex, length: accumulated.readableBytes)
        else { return }

        switch TLSClientHelloSNIParser.parse(bytes) {
        case .needMoreBytes:
            return
        case .missingOrInvalid:
            context.close(promise: nil)
            return
        case .found(let sniHost):
            guard router.config.owns(hostname: sniHost),
                router.route(for: sniHost) != nil,
                let sslContext = try? ca.serverContext(for: sniHost)
            else {
                context.close(promise: nil)
                return
            }
            upgraded = true
            let replay = accumulated
            buffer = nil
            let sslHandler = NIOSSLServerHandler(context: sslContext)
            let proxyHandler = LocalHTTPReverseProxyHandler(router: router, expectedSNIHost: sniHost)
            do {
                try context.pipeline.syncOperations.addHandler(sslHandler, position: .after(self))
                try context.pipeline.syncOperations.addHandler(proxyHandler, position: .after(sslHandler))
                context.fireChannelRead(wrapInboundOut(replay))
                context.fireChannelReadComplete()
                context.pipeline.removeHandler(self, promise: nil)
            } catch {
                context.close(promise: nil)
            }
        }
    }
}

/// Reverse-proxies HTTP/1.1, streaming responses, and upgraded WebSocket streams to the backend
/// selected by `Host:` (and verified against TLS SNI when HTTPS is active).
private final class LocalHTTPReverseProxyHandler: ChannelInboundHandler, RemovableChannelHandler, @unchecked Sendable {
    typealias InboundIn = ByteBuffer
    typealias OutboundOut = ByteBuffer

    private let router: LocalHTTPSRouter
    private let expectedSNIHost: String?
    private var pendingBytes: ByteBuffer?
    private var connecting = false

    init(router: LocalHTTPSRouter, expectedSNIHost: String?) {
        self.router = router
        self.expectedSNIHost = expectedSNIHost
    }

    func channelRead(context: ChannelHandlerContext, data: NIOAny) {
        var chunk = unwrapInboundIn(data)
        if pendingBytes == nil {
            pendingBytes = chunk
        } else {
            pendingBytes?.writeBuffer(&chunk)
        }
        guard !connecting, let buf = pendingBytes else { return }
        guard let headerEndOffset = Self.findHeaderEnd(in: buf) else {
            if buf.readableBytes > 65536 {
                sendErrorAndClose(
                    context: context, status: "431 Request Header Fields Too Large", body: "headers too large")
            }
            return
        }
        guard let headerBytes = buf.getBytes(at: buf.readerIndex, length: headerEndOffset) else {
            sendErrorAndClose(context: context, status: "400 Bad Request", body: "malformed request")
            return
        }
        let headerText = String(decoding: headerBytes, as: UTF8.self)
        guard let hostHeader = Self.extractHostHeader(from: headerText) else {
            sendErrorAndClose(context: context, status: "400 Bad Request", body: "missing Host header")
            return
        }
        let normalizedHost = LocalDomainConfig.normalizeHostname(hostHeader)
        guard router.config.owns(hostname: normalizedHost) else {
            sendErrorAndClose(
                context: context, status: "403 Forbidden",
                body: "host '\(normalizedHost)' is outside Micropod owned namespace")
            return
        }
        if let expectedSNIHost, expectedSNIHost != normalizedHost {
            sendErrorAndClose(
                context: context, status: "421 Misdirected Request",
                body: "Host '\(normalizedHost)' does not match TLS SNI '\(expectedSNIHost)'")
            return
        }
        guard let route = router.route(for: normalizedHost) else {
            sendErrorAndClose(
                context: context, status: "404 Not Found",
                body: "no Micropod route for '\(normalizedHost)'")
            return
        }

        connecting = true
        let eventLoop = context.eventLoop
        let channel = context.channel
        let allocator = AdaptiveRecvByteBufferAllocator(minimum: 1024, initial: 4096, maximum: 262144)
        let watermark = ChannelOptions.Types.WriteBufferWaterMark(low: 131072, high: 524288)
        let client = ClientBootstrap(group: eventLoop)
            .channelOption(.allowRemoteHalfClosure, value: true)
            .channelOption(.recvAllocator, value: allocator)
            .channelOption(.writeBufferWaterMark, value: watermark)

        client.connect(host: route.backendHost, port: Int(route.backendPort)).whenComplete { result in
            switch result {
            case .failure(let error):
                Self.sendErrorAndClose(
                    channel: channel, status: "502 Bad Gateway",
                    body: "upstream \(route.backendHost):\(route.backendPort) unavailable: \(error)")
            case .success(let outbound):
                let (inboundGlue, outboundGlue) = GlueHandler.matchedPair()
                let initialPayload = self.pendingBytes
                self.pendingBytes = nil
                do {
                    try channel.pipeline.syncOperations.addHandler(inboundGlue, position: .after(self))
                    try outbound.pipeline.syncOperations.addHandler(outboundGlue)
                    if let initialPayload, initialPayload.readableBytes > 0 {
                        outbound.writeAndFlush(initialPayload, promise: nil)
                    }
                    channel.pipeline.removeHandler(self, promise: nil)
                } catch {
                    outbound.close(promise: nil)
                    channel.close(promise: nil)
                }
            }
        }
    }

    private func sendErrorAndClose(context: ChannelHandlerContext, status: String, body: String) {
        Self.sendErrorAndClose(channel: context.channel, status: status, body: body)
    }

    private static func sendErrorAndClose(channel: Channel, status: String, body: String) {
        let payload = Data(body.utf8)
        let response =
            "HTTP/1.1 \(status)\r\nContent-Type: text/plain\r\nContent-Length: \(payload.count)\r\nConnection: close\r\n\r\n\(body)"
        var buf = channel.allocator.buffer(capacity: response.utf8.count)
        buf.writeString(response)
        channel.writeAndFlush(buf).whenComplete { _ in
            channel.close(promise: nil)
        }
    }

    private static func findHeaderEnd(in buffer: ByteBuffer) -> Int? {
        guard let bytes = buffer.getBytes(at: buffer.readerIndex, length: buffer.readableBytes),
            bytes.count >= 4
        else { return nil }
        for i in 0...(bytes.count - 4) {
            if bytes[i] == 13 && bytes[i + 1] == 10 && bytes[i + 2] == 13 && bytes[i + 3] == 10 {
                return i + 4
            }
        }
        return nil
    }

    private static func extractHostHeader(from headerText: String) -> String? {
        for line in headerText.split(separator: "\r\n").dropFirst() {
            if let colon = line.firstIndex(of: ":") {
                let name = line[..<colon].trimmingCharacters(in: .whitespaces).lowercased()
                if name == "host" {
                    let value = line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces)
                    if let portColon = value.lastIndex(of: ":"), !value.hasPrefix("[") {
                        return String(value[..<portColon])
                    }
                    return value
                }
            }
        }
        return nil
    }
}

/// Hosts opt-in local HTTPS (SNI + owned SAN certificates) and optional plain HTTP listeners
/// backed by `LocalHTTPSRouter`.
public final class LocalHTTPSServer: @unchecked Sendable {
    public let ca: LocalDevelopmentCA
    public let router: LocalHTTPSRouter

    private let lock = NSLock()
    private var httpsChannel: Channel?
    private var httpChannel: Channel?
    public private(set) var httpsPort: UInt16 = 0
    public private(set) var httpPort: UInt16 = 0

    public init(ca: LocalDevelopmentCA, router: LocalHTTPSRouter) {
        self.ca = ca
        self.router = router
    }

    /// Starts the HTTPS TLS reverse proxy. Refuses to start until `ca` trust is explicitly established.
    @discardableResult
    public func startHTTPS(host: String = "127.0.0.1", port: UInt16 = 0) throws -> UInt16 {
        guard ca.isEnabled else {
            throw MicropodError.message(
                "failedPrecondition: local HTTPS is disabled until CA trust is explicitly established")
        }
        let group = MultiThreadedEventLoopGroup.singleton
        let allocator = AdaptiveRecvByteBufferAllocator(minimum: 1024, initial: 4096, maximum: 262144)
        let watermark = ChannelOptions.Types.WriteBufferWaterMark(low: 131072, high: 524288)
        let bootstrap = ServerBootstrap(group: group)
            .serverChannelOption(.socketOption(.so_reuseaddr), value: 1)
            .childChannelOption(.allowRemoteHalfClosure, value: true)
            .childChannelOption(.recvAllocator, value: allocator)
            .childChannelOption(.writeBufferWaterMark, value: watermark)
            .childChannelInitializer { [ca, router] inbound in
                inbound.pipeline.addHandler(SNISelectingTLSHandler(ca: ca, router: router))
            }
        let ch = try bootstrap.bind(host: host, port: Int(port)).wait()
        let bound = UInt16(ch.localAddress?.port ?? Int(port))
        lock.withLock {
            httpsChannel = ch
            httpsPort = bound
        }
        return bound
    }

    /// Starts the plain HTTP reverse proxy listener (does not require TLS CA trust).
    @discardableResult
    public func startHTTP(host: String = "127.0.0.1", port: UInt16 = 0) throws -> UInt16 {
        let group = MultiThreadedEventLoopGroup.singleton
        let allocator = AdaptiveRecvByteBufferAllocator(minimum: 1024, initial: 4096, maximum: 262144)
        let watermark = ChannelOptions.Types.WriteBufferWaterMark(low: 131072, high: 524288)
        let bootstrap = ServerBootstrap(group: group)
            .serverChannelOption(.socketOption(.so_reuseaddr), value: 1)
            .childChannelOption(.allowRemoteHalfClosure, value: true)
            .childChannelOption(.recvAllocator, value: allocator)
            .childChannelOption(.writeBufferWaterMark, value: watermark)
            .childChannelInitializer { [router] inbound in
                inbound.pipeline.addHandler(LocalHTTPReverseProxyHandler(router: router, expectedSNIHost: nil))
            }
        let ch = try bootstrap.bind(host: host, port: Int(port)).wait()
        let bound = UInt16(ch.localAddress?.port ?? Int(port))
        lock.withLock {
            httpChannel = ch
            httpPort = bound
        }
        return bound
    }

    public func stop() {
        let channels = lock.withLock { () -> [Channel] in
            defer {
                httpsChannel = nil
                httpChannel = nil
                httpsPort = 0
                httpPort = 0
            }
            return [httpsChannel, httpChannel].compactMap { $0 }
        }
        for ch in channels {
            if ch.eventLoop.inEventLoop {
                ch.close(promise: nil)
            } else {
                try? ch.close().wait()
            }
        }
    }
}

// MARK: - Strict TLS & WebSocket Verification Client

/// Strict TLS/HTTP/WebSocket client used to verify local HTTPS routes end-to-end without
/// ever disabling TLS certificate verification.
public enum LocalHTTPSProbeClient {
    public struct HTTPResponse: Sendable, Equatable {
        public let statusLine: String
        public let body: String
    }

    private final class AccumulatingClientHandler: ChannelInboundHandler, @unchecked Sendable {
        typealias InboundIn = ByteBuffer
        typealias OutboundOut = ByteBuffer

        private let requestData: Data
        private let onComplete: @Sendable (Result<Data, Error>) -> Void
        private var received = Data()
        private var completed = false

        init(requestData: Data, onComplete: @escaping @Sendable (Result<Data, Error>) -> Void) {
            self.requestData = requestData
            self.onComplete = onComplete
        }

        func channelActive(context: ChannelHandlerContext) {
            var buf = context.channel.allocator.buffer(capacity: requestData.count)
            buf.writeBytes(requestData)
            context.writeAndFlush(wrapOutboundOut(buf), promise: nil)
        }

        func channelRead(context: ChannelHandlerContext, data: NIOAny) {
            var buf = unwrapInboundIn(data)
            if let bytes = buf.readBytes(length: buf.readableBytes) {
                received.append(contentsOf: bytes)
            }
        }

        func channelInactive(context: ChannelHandlerContext) {
            finish(.success(received))
        }

        func errorCaught(context: ChannelHandlerContext, error: Error) {
            finish(.failure(error))
            context.close(promise: nil)
        }

        private func finish(_ result: Result<Data, Error>) {
            guard !completed else { return }
            completed = true
            onComplete(result)
        }
    }

    private final class WebSocketProbeHandler: ChannelInboundHandler, @unchecked Sendable {
        typealias InboundIn = ByteBuffer
        typealias OutboundOut = ByteBuffer

        private let handshakeRequest: Data
        private let messagePayload: Data
        private let onComplete: @Sendable (Result<(handshake: String, echoed: String), Error>) -> Void
        private var buffer = Data()
        private var upgraded = false
        private var handshakeHeader = ""
        private var completed = false

        init(
            handshakeRequest: Data,
            messagePayload: Data,
            onComplete: @escaping @Sendable (Result<(handshake: String, echoed: String), Error>) -> Void
        ) {
            self.handshakeRequest = handshakeRequest
            self.messagePayload = messagePayload
            self.onComplete = onComplete
        }

        func channelActive(context: ChannelHandlerContext) {
            var buf = context.channel.allocator.buffer(capacity: handshakeRequest.count)
            buf.writeBytes(handshakeRequest)
            context.writeAndFlush(wrapOutboundOut(buf), promise: nil)
        }

        func channelRead(context: ChannelHandlerContext, data: NIOAny) {
            var chunk = unwrapInboundIn(data)
            guard let bytes = chunk.readBytes(length: chunk.readableBytes) else { return }
            buffer.append(contentsOf: bytes)

            if !upgraded {
                let marker = Data("\r\n\r\n".utf8)
                guard let range = buffer.range(of: marker) else { return }
                handshakeHeader = String(decoding: buffer[..<range.lowerBound], as: UTF8.self)
                buffer.removeSubrange(..<range.upperBound)
                upgraded = true
                var out = context.channel.allocator.buffer(capacity: messagePayload.count)
                out.writeBytes(messagePayload)
                context.writeAndFlush(wrapOutboundOut(out), promise: nil)
            }
            if upgraded && buffer.count >= messagePayload.count {
                let echoed = String(decoding: buffer, as: UTF8.self)
                finish(.success((handshake: handshakeHeader, echoed: echoed)))
                context.close(promise: nil)
            }
        }

        func channelInactive(context: ChannelHandlerContext) {
            if !completed {
                finish(
                    .failure(
                        MicropodError.message(
                            "unexpected close before WebSocket echo (upgraded=\(upgraded), got=\(buffer.count)B)")))
            }
        }

        func errorCaught(context: ChannelHandlerContext, error: Error) {
            finish(.failure(error))
            context.close(promise: nil)
        }

        private func finish(_ result: Result<(handshake: String, echoed: String), Error>) {
            guard !completed else { return }
            completed = true
            onComplete(result)
        }
    }

    /// Executes an HTTPS GET verifying the server certificate strictly against `caPEM`
    /// with full certificate and hostname verification enabled.
    public static func httpsGet(
        connectHost: String = "127.0.0.1",
        port: UInt16,
        sniHostname: String,
        hostHeader: String? = nil,
        path: String = "/",
        caPEM: String
    ) throws -> HTTPResponse {
        let cert = try NIOSSLCertificate(bytes: Array(caPEM.utf8), format: .pem)
        var tlsConfig = TLSConfiguration.makeClientConfiguration()
        tlsConfig.trustRoots = .certificates([cert])
        tlsConfig.certificateVerification = .fullVerification
        let sslContext = try NIOSSLContext(configuration: tlsConfig)

        let rawReq =
            "GET \(path) HTTP/1.1\r\nHost: \(hostHeader ?? sniHostname)\r\nConnection: close\r\n\r\n"
        return try sendRaw(
            connectHost: connectHost, port: port, request: Data(rawReq.utf8),
            sslContext: sslContext, sniHostname: sniHostname)
    }

    /// Executes a plain HTTP GET request.
    public static func httpGet(
        connectHost: String = "127.0.0.1",
        port: UInt16,
        hostHeader: String,
        path: String = "/"
    ) throws -> HTTPResponse {
        let rawReq = "GET \(path) HTTP/1.1\r\nHost: \(hostHeader)\r\nConnection: close\r\n\r\n"
        return try sendRaw(
            connectHost: connectHost, port: port, request: Data(rawReq.utf8),
            sslContext: nil, sniHostname: nil)
    }

    /// Performs a TLS-verified HTTP/1.1 WebSocket upgrade (`101 Switching Protocols`) and verifies
    /// bidirectional payload streaming across the upgraded tunnel.
    public static func httpsWebSocketRoundTrip(
        connectHost: String = "127.0.0.1",
        port: UInt16,
        sniHostname: String,
        path: String = "/ws",
        caPEM: String,
        message: String
    ) throws -> (handshake: String, echoed: String) {
        let cert = try NIOSSLCertificate(bytes: Array(caPEM.utf8), format: .pem)
        var tlsConfig = TLSConfiguration.makeClientConfiguration()
        tlsConfig.trustRoots = .certificates([cert])
        tlsConfig.certificateVerification = .fullVerification
        let sslContext = try NIOSSLContext(configuration: tlsConfig)

        let req =
            "GET \(path) HTTP/1.1\r\nHost: \(sniHostname)\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
            + "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"

        final class ResultBox: @unchecked Sendable {
            let sem = DispatchSemaphore(value: 0)
            var result: Result<(handshake: String, echoed: String), Error>?
            func complete(_ r: Result<(handshake: String, echoed: String), Error>) {
                result = r
                sem.signal()
            }
        }
        let box = ResultBox()
        let group = MultiThreadedEventLoopGroup.singleton
        let bootstrap = ClientBootstrap(group: group).channelInitializer { ch in
            do {
                let ssl = try NIOSSLClientHandler(context: sslContext, serverHostname: sniHostname)
                let handler = WebSocketProbeHandler(
                    handshakeRequest: Data(req.utf8),
                    messagePayload: Data(message.utf8),
                    onComplete: { box.complete($0) })
                try ch.pipeline.syncOperations.addHandler(ssl)
                try ch.pipeline.syncOperations.addHandler(handler)
                return ch.eventLoop.makeSucceededVoidFuture()
            } catch {
                return ch.eventLoop.makeFailedFuture(error)
            }
        }
        let channel = try bootstrap.connect(host: connectHost, port: Int(port)).wait()
        defer { try? channel.close().wait() }
        guard box.sem.wait(timeout: .now() + 5) == .success, let result = box.result else {
            throw MicropodError.message("timed out waiting for WebSocket round-trip")
        }
        return try result.get()
    }

    private static func sendRaw(
        connectHost: String,
        port: UInt16,
        request: Data,
        sslContext: NIOSSLContext?,
        sniHostname: String?
    ) throws -> HTTPResponse {
        final class ResultBox: @unchecked Sendable {
            let sem = DispatchSemaphore(value: 0)
            var result: Result<Data, Error>?
            func complete(_ r: Result<Data, Error>) {
                result = r
                sem.signal()
            }
        }
        let box = ResultBox()
        let group = MultiThreadedEventLoopGroup.singleton
        let bootstrap = ClientBootstrap(group: group).channelInitializer { ch in
            let handler = AccumulatingClientHandler(requestData: request) { box.complete($0) }
            do {
                if let sslContext, let sniHostname {
                    let ssl = try NIOSSLClientHandler(context: sslContext, serverHostname: sniHostname)
                    try ch.pipeline.syncOperations.addHandler(ssl)
                }
                try ch.pipeline.syncOperations.addHandler(handler)
                return ch.eventLoop.makeSucceededVoidFuture()
            } catch {
                return ch.eventLoop.makeFailedFuture(error)
            }
        }
        let channel = try bootstrap.connect(host: connectHost, port: Int(port)).wait()
        defer { try? channel.close().wait() }
        guard box.sem.wait(timeout: .now() + 5) == .success, let result = box.result else {
            throw MicropodError.message("timed out waiting for HTTP response")
        }
        let raw = try result.get()
        let text = String(decoding: raw, as: UTF8.self)
        let parts = text.components(separatedBy: "\r\n\r\n")
        let head = parts.first ?? ""
        let statusLine = head.components(separatedBy: "\r\n").first ?? ""
        let body = parts.count > 1 ? parts.dropFirst().joined(separator: "\r\n\r\n") : ""
        return HTTPResponse(statusLine: statusLine, body: body)
    }
}
