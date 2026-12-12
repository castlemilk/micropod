import Foundation
import LocalAuthentication
import Security

// Registry logins kept for Micropod's docker command (micropod-docker):
// its `docker login` stores here, and its pull, push and run read here, so
// that a login lives in the login keychain under Micropod's signed API and
// never in ~/.docker/config.json as plaintext, and the docker command runs
// no credential helper. Served only on the owner's private socket
// (`~/.micropod/api.sock`): never on loopback TCP, which other local
// processes and browser pages reach.
//
//   GET    /v1/registry/credentials          the logins: server and username, no secret
//   GET    /v1/registry/credentials/{host}   one login, with its secret
//   PUT    /v1/registry/credentials/{host}   {username, password} or {username?, identityToken}
//   DELETE /v1/registry/credentials/{host}   {removed: bool}

/// One registry login. Exactly one of `password` and `identityToken` is set.
struct RegistryCredential: Codable, Equatable, Sendable {
    var server: String
    var username: String
    var password: String?
    var identityToken: String?
}

/// A login as listed: no secret.
struct RegistryCredentialSummary: Codable, Equatable, Sendable {
    var server: String
    var username: String
}

/// Where logins are kept: the login keychain, or a stand-in in tests.
protocol RegistryCredentialBackend: Sendable {
    func list() throws -> [RegistryCredentialSummary]
    func get(_ server: String) throws -> RegistryCredential?
    func store(_ credential: RegistryCredential) throws
    /// False when there was no login for the server.
    func erase(_ server: String) throws -> Bool
}

/// The keychain could not be used (locked, or no keychain in this session):
/// 503, with what to do.
struct RegistryCredentialsUnavailable: Error {
    let message: String
}

/// A registry server's key: its host (and port), lowercased, from a bare
/// host, a host with a path, or a URL; Docker Hub's names
/// (`https://index.docker.io/v1/`, `index.docker.io`,
/// `registry-1.docker.io`, `registry.hub.docker.com`) are `docker.io`.
/// nil when it names no host. micropod-docker keys its requests the same
/// way (dockercli/internal/credentials).
enum RegistryServer {
    static let dockerHub = "docker.io"
    private static let hubAliases: Set<String> = [
        "docker.io", "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com",
    ]

    /// A host name, or a bracketed IPv6 address, and an optional port.
    private static let hostPattern =
        #"^(\[[0-9a-f:.]+\]|[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*)"#
        + #"(:[0-9]{1,5})?$"#

    static func key(_ raw: String) -> String? {
        var text = raw.trimmingCharacters(in: .whitespaces).lowercased()
        if let scheme = text.range(of: "://") {
            text = String(text[scheme.upperBound...])
        }
        if let slash = text.firstIndex(of: "/") {
            text = String(text[..<slash])
        }
        guard text.range(of: hostPattern, options: .regularExpression) != nil else { return nil }
        return hubAliases.contains(text) ? dockerHub : text
    }
}

/// Logins in the login keychain: one generic password per registry host
/// under Micropod's own service name (never Docker's "Docker Credentials"
/// items), the username in the item's attributes (so a list reads no
/// secret) and the secret in its data.
struct KeychainRegistryCredentials: RegistryCredentialBackend {
    static let defaultService = "com.skunkworq.micropod.registry-login"
    /// The items' service name; tests use one of their own.
    let service: String

    init(service: String = Self.defaultService) { self.service = service }

    private struct Secret: Codable {
        var password: String?
        var identityToken: String?
    }

    private func query(_ server: String?) -> [String: Any] {
        let context = LAContext()
        context.interactionNotAllowed = true
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            // Never a prompt (a headless rig would hang on one): a query that
            // would need one fails, and is the 503 that says so.
            kSecUseAuthenticationContext as String: context,
        ]
        if let server { query[kSecAttrAccount as String] = server }
        return query
    }

    private func check(_ status: OSStatus) throws {
        guard status != errSecSuccess else { return }
        if status == errSecInteractionNotAllowed || status == errSecNotAvailable || status == errSecNoSuchKeychain {
            throw RegistryCredentialsUnavailable(
                message:
                    "the login keychain is not available to Micropod (locked, or this session has none): "
                    + "log in to this Mac, unlock the keychain, and try again")
        }
        let text = SecCopyErrorMessageString(status, nil) as String? ?? "OSStatus \(status)"
        throw MicropodKeychainError(message: "keychain: \(text)")
    }

    func list() throws -> [RegistryCredentialSummary] {
        var query = query(nil)
        query[kSecMatchLimit as String] = kSecMatchLimitAll
        query[kSecReturnAttributes as String] = true
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        if status == errSecItemNotFound { return [] }
        try check(status)
        let items = result as? [[String: Any]] ?? []
        return items.compactMap { attributes -> RegistryCredentialSummary? in
            guard let server = attributes[kSecAttrAccount as String] as? String else { return nil }
            let username =
                (attributes[kSecAttrGeneric as String] as? Data).flatMap { String(data: $0, encoding: .utf8) } ?? ""
            return RegistryCredentialSummary(server: server, username: username)
        }.sorted { $0.server < $1.server }
    }

    func get(_ server: String) throws -> RegistryCredential? {
        var query = query(server)
        query[kSecMatchLimit as String] = kSecMatchLimitOne
        query[kSecReturnAttributes as String] = true
        query[kSecReturnData as String] = true
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        try check(status)
        guard let attributes = result as? [String: Any], let data = attributes[kSecValueData as String] as? Data,
            let secret = try? JSONDecoder().decode(Secret.self, from: data)
        else { throw MicropodKeychainError(message: "keychain: the login for \(server) is unreadable") }
        let username =
            (attributes[kSecAttrGeneric as String] as? Data).flatMap { String(data: $0, encoding: .utf8) } ?? ""
        return RegistryCredential(
            server: server, username: username, password: secret.password, identityToken: secret.identityToken)
    }

    func store(_ credential: RegistryCredential) throws {
        let secret = try JSONEncoder().encode(
            Secret(password: credential.password, identityToken: credential.identityToken))
        let attributes: [String: Any] = [
            kSecValueData as String: secret,
            kSecAttrGeneric as String: Data(credential.username.utf8),
            kSecAttrLabel as String: "Micropod registry login (\(credential.server))",
            kSecAttrDescription as String: "Micropod registry login",
        ]
        let status = SecItemUpdate(query(credential.server) as CFDictionary, attributes as CFDictionary)
        if status == errSecItemNotFound {
            var add = query(credential.server).merging(attributes) { $1 }
            add.removeValue(forKey: kSecUseAuthenticationUI as String)
            try check(SecItemAdd(add as CFDictionary, nil))
            return
        }
        try check(status)
    }

    func erase(_ server: String) throws -> Bool {
        let status = SecItemDelete(query(server) as CFDictionary)
        if status == errSecItemNotFound { return false }
        try check(status)
        return true
    }
}

/// A keychain failure other than an unavailable keychain: 500.
struct MicropodKeychainError: Error {
    let message: String
}

/// The registry logins' requests, wherever they arrive: listing (no
/// secret) for any of the owner's processes; reading, storing or removing a
/// login only for a peer `secretPeer` admits (Micropod's signed docker
/// command, CLI or app, checked by code identity on the dedicated socket).
struct RegistryCredentialService: Sendable {
    let store: RegistryCredentialBackend

    /// (status, JSON body). `secretPeer` is asked only for a request that
    /// reads, stores or removes a secret, before the store is: nil admits the
    /// peer, a string is why not (403).
    func handle(
        method: HTTPMethod, segments: [String], body: Data, secretPeer: () -> String?,
        engine: () -> String? = { MicropodSignedPeer.noEngine }
    ) -> (Int, Data) {
        func json(_ status: Int, _ object: [String: Any]) -> (Int, Data) {
            (status, (try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])) ?? Data())
        }
        func encoded<T: Encodable>(_ status: Int, _ value: T) -> (Int, Data) {
            let enc = JSONEncoder()
            enc.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
            return (status, (try? enc.encode(value)) ?? Data())
        }
        do {
            if segments.count == 3 {
                guard method == .get else {
                    return json(405, ["error": "registry credentials: \(method.rawValue) needs a server"])
                }
                return encoded(200, ["credentials": try store.list()])
            }
            guard segments.count == 4, let raw = segments[3].removingPercentEncoding,
                let server = RegistryServer.key(raw)
            else {
                return json(400, ["error": "registry credentials: expected /v1/registry/credentials/{host[:port]}"])
            }
            guard [.get, .put, .delete, .post].contains(method) else {
                return json(405, ["error": "registry credentials: \(method.rawValue) is not served"])
            }
            if let refused = secretPeer() {
                return json(403, ["code": "permission_denied", "error": refused])
            }
            // A secret is read out only with the engine connection it is
            // for, and only when that connection's listener is Micropod's
            // signed engine; POST …/engine asks that alone (before `login`
            // sends a password on it).
            if method == .get || method == .post, let refused = engine() {
                return json(403, ["code": "permission_denied", "error": refused])
            }
            switch method {
            case .post:
                guard segments[3] == "engine" else {
                    return json(405, ["error": "registry credentials: POST is served on …/engine only"])
                }
                return json(200, ["engine": "micropod"])
            case .get:
                guard let credential = try store.get(server) else {
                    return json(404, ["error": "no Micropod login for \(server)"])
                }
                return encoded(200, credential)
            case .put:
                let fields = try RequestFields(
                    body, allowed: ["username", "password", "identityToken"], what: "registry credentials")
                let username = try fields.string("username") ?? ""
                let password = try fields.string("password") ?? ""
                let token = try fields.string("identityToken") ?? ""
                guard password.isEmpty != token.isEmpty else {
                    return json(400, ["error": "registry credentials: give a password or an identityToken, not both"])
                }
                guard token.isEmpty ? !username.isEmpty : true, !username.contains(":") else {
                    return json(400, ["error": "registry credentials: a password needs a username, without ':'"])
                }
                try store.store(
                    RegistryCredential(
                        server: server, username: username, password: password.isEmpty ? nil : password,
                        identityToken: token.isEmpty ? nil : token))
                return encoded(200, RegistryCredentialSummary(server: server, username: username))
            default:
                return json(200, ["server": server, "removed": try store.erase(server)])
            }
        } catch let error as BadRequest {
            return json(400, ["error": error.message])
        } catch let error as RegistryCredentialsUnavailable {
            return json(503, ["error": error.message])
        } catch let error as MicropodKeychainError {
            return json(500, ["error": error.message])
        } catch {
            return json(500, ["error": "registry credentials: \(error.localizedDescription)"])
        }
    }
}

extension APIHandlers {
    static let registryCredentialsOwnerOnly =
        "registry credentials are listed only on the owner's private API socket (~/.micropod/api.sock); "
        + "nothing was read or written"
    static let registryCredentialsSecretSocket =
        "a registry login's secret is served only to Micropod's signed docker command, on "
        + "~/.micropod/registry.sock; this socket lists the logins (server and username) only"

    /// `/v1/registry/credentials` on the API's sockets: the list, on the
    /// owner's socket only. A secret is never read, stored or removed here:
    /// this socket cannot tell which program asks (RegistryCredentialSocket).
    func registryCredentials(_ request: HTTPRequest, _ segments: [String]) throws -> HTTPResponse {
        guard RequestOrigin.ownerSocket else { throw OwnerSocketOnly(message: Self.registryCredentialsOwnerOnly) }
        let service = RegistryCredentialService(store: registryCredentialStore)
        let (status, body) = service.handle(
            method: request.method, segments: segments, body: request.body,
            secretPeer: { Self.registryCredentialsSecretSocket })
        return .data(status, "application/json", body)
    }
}
