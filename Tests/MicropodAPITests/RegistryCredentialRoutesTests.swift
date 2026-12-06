import Darwin
import Foundation
import MicropodCore
import MicropodRuntime
import Security
import XCTest

@testable import MicropodAPI

/// `/v1/registry/credentials`: Micropod's docker command's registry logins.
/// Only the owner's private socket reaches them (loopback TCP gets 403 and
/// the store is never asked), a list carries no secret, and a body the
/// route cannot read exactly is a 400 that stores nothing.
final class RegistryCredentialRoutesTests: XCTestCase {
    /// An in-memory store that records every call.
    final class MemoryStore: RegistryCredentialBackend, @unchecked Sendable {
        private let lock = NSLock()
        private var logins: [String: RegistryCredential] = [:]
        private(set) var calls: [String] = []
        var unavailable = false

        private func record(_ call: String) throws {
            lock.lock()
            calls.append(call)
            lock.unlock()
            if unavailable { throw RegistryCredentialsUnavailable(message: "the login keychain is locked") }
        }

        func list() throws -> [RegistryCredentialSummary] {
            try record("list")
            return lock.withLock {
                logins.values.map { RegistryCredentialSummary(server: $0.server, username: $0.username) }
                    .sorted { $0.server < $1.server }
            }
        }

        func get(_ server: String) throws -> RegistryCredential? {
            try record("get \(server)")
            return lock.withLock { logins[server] }
        }

        func store(_ credential: RegistryCredential) throws {
            try record("store \(credential.server)")
            lock.withLock { logins[credential.server] = credential }
        }

        func erase(_ server: String) throws -> Bool {
            try record("erase \(server)")
            return lock.withLock { logins.removeValue(forKey: server) != nil }
        }
    }

    private func makeHandlers(_ store: MemoryStore) async -> APIHandlers {
        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/usr/bin/false"))
        let services = await RuntimeBackendResolver.resolveApple(
            client: client, environment: ["MICROPOD_RUNTIME": "cli"])
        let holder = RuntimeHolder(initial: services, resolve: { services }, managedSelectionPresent: { false })
        return APIHandlers(
            client: client,
            system: SystemService(client: client),
            images: ImageService(client: client),
            networks: NetworkService(client: client),
            compose: ComposeService(client: client),
            runtime: holder,
            registryCredentialStore: store)
    }

    private func send(
        _ api: APIHandlers, _ method: HTTPMethod, _ path: String, _ body: String = "", owner: Bool = true
    ) async -> (status: Int, body: [String: Any], text: String) {
        let request = HTTPRequest(
            method: method, path: path, query: [:], body: Data(body.utf8),
            headers: ["content-type": "application/json"])
        let response = await RequestOrigin.$ownerSocket.withValue(owner) { await api.handle(request) }
        switch response {
        case .json(let status, let object):
            let data = (try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])) ?? Data()
            return (status, object, String(decoding: data, as: UTF8.self))
        case .data(let status, _, let data):
            return (
                status, (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:],
                String(decoding: data, as: UTF8.self)
            )
        default: return (-1, [:], "")
        }
    }

    func testLoopbackTCPNeverReachesTheStore() async {
        let store = MemoryStore()
        let api = await makeHandlers(store)
        for (method, path, body) in [
            (HTTPMethod.get, "/v1/registry/credentials", ""),
            (.get, "/v1/registry/credentials/ghcr.io", ""),
            (.put, "/v1/registry/credentials/ghcr.io", #"{"username":"u","password":"p"}"#),
            (.delete, "/v1/registry/credentials/ghcr.io", ""),
        ] {
            let reply = await send(api, method, path, body, owner: false)
            XCTAssertEqual(reply.status, 403, "\(method) \(path) on loopback TCP")
            XCTAssertEqual(reply.body["code"] as? String, "permission_denied")
        }
        XCTAssertEqual(store.calls, [], "a loopback request reached the store")
    }

    /// The service as the registry socket runs it, with the peer admitted.
    private func serve(
        _ store: MemoryStore, _ method: HTTPMethod, _ path: String, _ body: String = "", admit: Bool = true,
        engine: Bool = true
    ) -> (status: Int, body: [String: Any], text: String) {
        let service = RegistryCredentialService(store: store)
        let (status, data) = service.handle(
            method: method, segments: path.split(separator: "/").map(String.init), body: Data(body.utf8),
            secretPeer: { admit ? nil : "not Micropod's" }, engine: { engine ? nil : "not Micropod's engine" })
        return (
            status, (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:],
            String(decoding: data, as: UTF8.self)
        )
    }

    func testStoreListGetAndEraseForMicropodsOwnCode() {
        let store = MemoryStore()
        var reply = serve(
            store, .put, "/v1/registry/credentials/ghcr.io", #"{"username":"octo","password":"s3cret-pass"}"#)
        XCTAssertEqual(reply.status, 200)
        XCTAssertEqual(reply.body["server"] as? String, "ghcr.io")
        XCTAssertFalse(reply.text.contains("s3cret-pass"), "a store answered with the secret: \(reply.text)")

        reply = serve(
            store, .put, "/v1/registry/credentials/https:%2F%2Findex.docker.io%2Fv1%2F",
            #"{"identityToken":"refresh-token"}"#)
        XCTAssertEqual(reply.status, 200)
        XCTAssertEqual(reply.body["server"] as? String, "docker.io")

        reply = serve(store, .get, "/v1/registry/credentials")
        XCTAssertEqual(reply.status, 200)
        let listed = reply.body["credentials"] as? [[String: Any]] ?? []
        XCTAssertEqual(listed.map { $0["server"] as? String }, ["docker.io", "ghcr.io"])
        XCTAssertEqual(listed.map { $0["username"] as? String }, ["", "octo"])
        XCTAssertFalse(
            reply.text.contains("s3cret-pass") || reply.text.contains("refresh-token"),
            "the list carried a secret: \(reply.text)")

        reply = serve(store, .get, "/v1/registry/credentials/GHCR.io")
        XCTAssertEqual(reply.status, 200)
        XCTAssertEqual(reply.body["username"] as? String, "octo")
        XCTAssertEqual(reply.body["password"] as? String, "s3cret-pass")
        XCTAssertNil(reply.body["identityToken"])

        reply = serve(store, .get, "/v1/registry/credentials/registry-1.docker.io")
        XCTAssertEqual(reply.body["identityToken"] as? String, "refresh-token")

        reply = serve(store, .delete, "/v1/registry/credentials/ghcr.io")
        XCTAssertEqual(reply.status, 200)
        XCTAssertEqual(reply.body["removed"] as? Bool, true)
        reply = serve(store, .delete, "/v1/registry/credentials/ghcr.io")
        XCTAssertEqual(reply.body["removed"] as? Bool, false)
        reply = serve(store, .get, "/v1/registry/credentials/ghcr.io")
        XCTAssertEqual(reply.status, 404)
        XCTAssertEqual(reply.body["error"] as? String, "no Micropod login for ghcr.io")
    }

    /// A peer that is not Micropod's code reads, stores and removes nothing:
    /// 403, and the store is never asked. It may list.
    func testAPeerThatIsNotMicropodsCodeIsRefusedBeforeTheStore() {
        let store = MemoryStore()
        for (method, body) in [(HTTPMethod.get, ""), (.put, #"{"username":"u","password":"p"}"#), (.delete, "")] {
            let reply = serve(store, method, "/v1/registry/credentials/ghcr.io", body, admit: false)
            XCTAssertEqual(reply.status, 403, "\(method)")
            XCTAssertEqual(reply.body["code"] as? String, "permission_denied")
        }
        XCTAssertEqual(store.calls, [], "a refused peer reached the store")
        XCTAssertEqual(serve(store, .get, "/v1/registry/credentials", admit: false).status, 200)
    }

    /// A secret is read out only for an engine connection whose listener is
    /// Micropod's signed engine: 403 otherwise, and the store is never asked
    /// for it. Storing and removing need no engine.
    func testASecretIsReadOutOnlyForMicropodsEngine() {
        let store = MemoryStore()
        try? store.store(RegistryCredential(server: "ghcr.io", username: "octo", password: "pw"))
        let reply = serve(store, .get, "/v1/registry/credentials/ghcr.io", engine: false)
        XCTAssertEqual(reply.status, 403)
        XCTAssertFalse(reply.text.contains("pw"))
        XCTAssertEqual(serve(store, .post, "/v1/registry/credentials/engine", engine: false).status, 403)
        XCTAssertEqual(serve(store, .post, "/v1/registry/credentials/engine").status, 200)
        XCTAssertEqual(store.calls, ["store ghcr.io"], "the store was asked for a secret: \(store.calls)")
        XCTAssertEqual(serve(store, .delete, "/v1/registry/credentials/ghcr.io", engine: false).status, 200)
    }

    /// The owner's API socket lists and nothing more: it cannot tell which
    /// program asks.
    func testTheAPISocketListsAndServesNoSecret() async {
        let store = MemoryStore()
        try? store.store(RegistryCredential(server: "ghcr.io", username: "octo", password: "pw"))
        let api = await makeHandlers(store)
        let listed = await send(api, .get, "/v1/registry/credentials")
        XCTAssertEqual(listed.status, 200)
        for (method, body) in [(HTTPMethod.get, ""), (.put, #"{"username":"u","password":"p"}"#), (.delete, "")] {
            let reply = await send(api, method, "/v1/registry/credentials/ghcr.io", body)
            XCTAssertEqual(reply.status, 403, "\(method) on the API socket")
            XCTAssertTrue(reply.text.contains("registry.sock"), reply.text)
            XCTAssertFalse(reply.text.contains("pw"))
        }
        XCTAssertEqual(store.calls.filter { !$0.hasPrefix("list") }, ["store ghcr.io"])
    }

    func testABodyItCannotReadExactlyStoresNothing() {
        let store = MemoryStore()
        for (body, why) in [
            ("", "an empty body"),
            (#"{"username":"u"}"#, "no secret"),
            (#"{"password":"p"}"#, "a password without a username"),
            (#"{"username":"u","password":"p","identityToken":"t"}"#, "both secrets"),
            (#"{"username":"u:x","password":"p"}"#, "a username with ':'"),
            (#"{"username":"u","password":"p","email":"e"}"#, "an unknown field"),
            (#"{"username":"u","password":1}"#, "a mistyped field"),
        ] {
            XCTAssertEqual(serve(store, .put, "/v1/registry/credentials/ghcr.io", body).status, 400, why)
        }
        XCTAssertEqual(
            serve(store, .put, "/v1/registry/credentials/not a host", #"{"username":"u","password":"p"}"#).status, 400)
        XCTAssertFalse(store.calls.contains { $0.hasPrefix("store") }, "a refused body was stored: \(store.calls)")
    }

    func testALockedKeychainIsA503ThatSaysSo() {
        let store = MemoryStore()
        store.unavailable = true
        let reply = serve(store, .get, "/v1/registry/credentials/ghcr.io")
        XCTAssertEqual(reply.status, 503)
        XCTAssertEqual(reply.body["error"] as? String, "the login keychain is locked")
    }

    /// One request over a unix socket, as micropod-docker sends it: with
    /// `passing`'s descriptor attached (SCM_RIGHTS) when given.
    private func request(_ path: String, _ head: String, body: String = "", passing: Int32? = nil) throws -> (
        Int, String
    ) {
        let fd = try RuntimeUnixSocket.connect(path, expectedUID: getuid())
        defer { close(fd) }
        let bytes = Array((head + "\r\nHost: micropod\r\nContent-Length: \(body.utf8.count)\r\n\r\n" + body).utf8)
        if let passing {
            // struct cmsghdr { u32 len; i32 level; i32 type; } and one int.
            var control = [UInt8](repeating: 0, count: 16)
            control.withUnsafeMutableBytes { raw in
                raw.storeBytes(of: UInt32(16), toByteOffset: 0, as: UInt32.self)
                raw.storeBytes(of: SOL_SOCKET, toByteOffset: 4, as: Int32.self)
                raw.storeBytes(of: SCM_RIGHTS, toByteOffset: 8, as: Int32.self)
                raw.storeBytes(of: passing, toByteOffset: 12, as: Int32.self)
            }
            var data = bytes
            let sent = data.withUnsafeMutableBytes { dataBytes in
                control.withUnsafeMutableBytes { controlBytes -> Int in
                    var vector = iovec(iov_base: dataBytes.baseAddress, iov_len: dataBytes.count)
                    return withUnsafeMutablePointer(to: &vector) { pointer in
                        var message = msghdr()
                        message.msg_iov = pointer
                        message.msg_iovlen = 1
                        message.msg_control = controlBytes.baseAddress
                        message.msg_controllen = socklen_t(controlBytes.count)
                        return sendmsg(fd, &message, 0)
                    }
                }
            }
            XCTAssertEqual(sent, bytes.count)
        } else {
            try RuntimeUnixSocket.write(Data(bytes), to: fd)
        }
        var data = Data()
        var buffer = [UInt8](repeating: 0, count: 4096)
        while true {
            let count = read(fd, &buffer, buffer.count)
            if count <= 0 { break }
            data.append(contentsOf: buffer.prefix(count))
        }
        let text = String(decoding: data, as: UTF8.self)
        let status = Int(text.split(separator: " ").dropFirst().first ?? "") ?? -1
        return (status, text.components(separatedBy: "\r\n\r\n").last ?? "")
    }

    /// A listener on a path of its own, and a connection to it: an engine
    /// connection to pass.
    private func listener(_ path: String) throws -> (listening: Int32, connected: Int32) {
        let listening = try RuntimeUnixSocket.open()
        var address = try RuntimeUnixSocket.address(path)
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(listening, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        XCTAssertEqual(bound, 0)
        XCTAssertEqual(listen(listening, 4), 0)
        let connected = try RuntimeUnixSocket.connect(path, expectedUID: getuid())
        return (listening, connected)
    }

    /// The listener path a passed descriptor is connected to.
    private static func peerPath(_ fd: Int32) -> String? {
        var address = sockaddr_un()
        var length = socklen_t(MemoryLayout<sockaddr_un>.size)
        let result = withUnsafeMutablePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getpeername(fd, $0, &length) }
        }
        guard result == 0 else { return nil }
        return withUnsafeBytes(of: address.sun_path) { raw in
            String(decoding: raw.prefix { $0 != 0 }, as: UTF8.self)
        }
    }

    /// The engine connection travels with the request (SCM_RIGHTS) and is
    /// what the engine check is asked about: a connection to the genuine
    /// listener gets the secret, one to another listener, or none, does not.
    func testTheEngineConnectionTravelsWithTheRequest() throws {
        let dir = URL(fileURLWithPath: "/tmp/mp-rs-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let genuine = dir.appendingPathComponent("engine.sock").path
        let impostor = dir.appendingPathComponent("x.sock").path
        let seen = Seen()
        let store = MemoryStore()
        try store.store(RegistryCredential(server: "ghcr.io", username: "octo", password: "pw"))
        let socket = RegistryCredentialSocket(
            path: dir.appendingPathComponent("registry.sock").path, store: store, secretPeer: { _ in nil },
            engine: { fd in
                let path = Self.peerPath(fd)
                seen.append(path ?? "?")
                return path == genuine ? nil : "its listener is not Micropod's signed engine"
            })
        try socket.start()
        defer { socket.stop() }
        let good = try listener(genuine)
        let bad = try listener(impostor)
        defer { [good.listening, good.connected, bad.listening, bad.connected].forEach { close($0) } }
        var (status, body) = try request(
            socket.path, "GET /v1/registry/credentials/ghcr.io HTTP/1.1", passing: good.connected)
        XCTAssertEqual(status, 200, body)
        XCTAssertTrue(body.contains(#""password":"pw""#), body)
        (status, body) = try request(
            socket.path, "GET /v1/registry/credentials/ghcr.io HTTP/1.1", passing: bad.connected)
        XCTAssertEqual(status, 403, body)
        XCTAssertFalse(body.contains("pw"), body)
        (status, body) = try request(socket.path, "GET /v1/registry/credentials/ghcr.io HTTP/1.1")
        XCTAssertEqual(status, 403, body)
        XCTAssertEqual(seen.values, [genuine, impostor], "the engine check was asked about \(seen.values)")
        XCTAssertEqual(
            store.calls.filter { $0.hasPrefix("get") }, ["get ghcr.io"], "the store was asked for a refused secret")
    }

    final class Seen: @unchecked Sendable {
        private let lock = NSLock()
        private var list: [String] = []
        func append(_ value: String) { lock.withLock { list.append(value) } }
        var values: [String] { lock.withLock { list } }
    }

    /// The real socket and the real code check: this test process is not
    /// signed by Micropod, so it lists and is refused the rest, and the
    /// store is never asked for a secret.
    func testTheRegistrySocketRefusesAProgramMicropodDidNotSign() throws {
        let dir = URL(fileURLWithPath: "/tmp/mp-rs-\(UUID().uuidString.prefix(8))")
        defer { try? FileManager.default.removeItem(at: dir) }
        let path = dir.appendingPathComponent("registry.sock").path
        let store = MemoryStore()
        let socket = RegistryCredentialSocket(path: path, store: store)
        try socket.start()
        defer { socket.stop() }
        var info = stat()
        XCTAssertEqual(lstat(path, &info), 0)
        XCTAssertEqual(info.st_mode & 0o777, 0o600)
        var (status, body) = try request(path, "GET /v1/registry/credentials HTTP/1.1")
        XCTAssertEqual(status, 200, body)
        (status, body) = try request(path, "GET /v1/registry/credentials/ghcr.io HTTP/1.1")
        XCTAssertEqual(status, 403, body)
        XCTAssertTrue(body.contains("only Micropod's signed docker command"), body)
        (status, body) = try request(
            path, "PUT /v1/registry/credentials/ghcr.io HTTP/1.1", body: #"{"username":"u","password":"p"}"#)
        XCTAssertEqual(status, 403, body)
        XCTAssertEqual(store.calls, ["list"], "an unsigned peer reached the store")
    }

    /// The socket's request handling, with the peer admitted by the seam.
    func testTheRegistrySocketServesAnAdmittedPeer() throws {
        let dir = URL(fileURLWithPath: "/tmp/mp-rs-\(UUID().uuidString.prefix(8))")
        defer { try? FileManager.default.removeItem(at: dir) }
        let path = dir.appendingPathComponent("registry.sock").path
        let store = MemoryStore()
        let socket = RegistryCredentialSocket(path: path, store: store, secretPeer: { _ in nil }, engine: { _ in nil })
        try socket.start()
        defer { socket.stop() }
        var (status, body) = try request(
            path, "PUT /v1/registry/credentials/ghcr.io HTTP/1.1", body: #"{"username":"u","password":"p"}"#)
        XCTAssertEqual(status, 200, body)
        let engine = try listener(dir.appendingPathComponent("engine.sock").path)
        defer {
            close(engine.listening)
            close(engine.connected)
        }
        (status, body) = try request(path, "GET /v1/registry/credentials/ghcr.io HTTP/1.1", passing: engine.connected)
        XCTAssertEqual(status, 200, body)
        XCTAssertTrue(body.contains(#""password":"p""#), body)
        (status, _) = try request(path, "GET /elsewhere HTTP/1.1")
        XCTAssertEqual(status, 404)
    }

    func testServerKeys() {
        for (raw, want) in [
            ("ghcr.io", "ghcr.io"), ("https://ghcr.io/v2/", "ghcr.io"), ("GHCR.IO", "ghcr.io"),
            ("localhost:5000", "localhost:5000"), ("http://localhost:5000/v2", "localhost:5000"),
            ("https://index.docker.io/v1/", "docker.io"), ("index.docker.io", "docker.io"),
            ("registry-1.docker.io", "docker.io"), ("registry.hub.docker.com", "docker.io"),
            ("us-docker.pkg.dev/project/repo", "us-docker.pkg.dev"),
            ("123456789012.dkr.ecr.us-east-1.amazonaws.com", "123456789012.dkr.ecr.us-east-1.amazonaws.com"),
            ("[::1]:5000", "[::1]:5000"),
        ] {
            XCTAssertEqual(RegistryServer.key(raw), want, raw)
        }
        for raw in ["", "not a host", "-bad.example", "host:port", "https://"] {
            XCTAssertNil(RegistryServer.key(raw), raw)
        }
    }

    /// The keychain itself, on a service name of the test's own (opt-in:
    /// it writes to the login keychain of whoever runs it, then removes it).
    func testTheKeychainStoreRoundTrips() throws {
        guard ProcessInfo.processInfo.environment["MICROPOD_KEYCHAIN_TESTS"] == "1" else {
            throw XCTSkip("set MICROPOD_KEYCHAIN_TESTS=1 to use the login keychain")
        }
        let store = KeychainRegistryCredentials(service: "com.skunkworq.micropod.registry-login.test-\(UUID())")
        defer { _ = try? store.erase("ghcr.io") }
        XCTAssertEqual(try store.list(), [])
        try store.store(RegistryCredential(server: "ghcr.io", username: "octo", password: "one"))
        try store.store(RegistryCredential(server: "ghcr.io", username: "octo", password: "two"))
        XCTAssertEqual(try store.list(), [RegistryCredentialSummary(server: "ghcr.io", username: "octo")])
        XCTAssertEqual(try store.get("ghcr.io")?.password, "two")
        XCTAssertNil(try store.get("docker.io"))
        XCTAssertTrue(try store.erase("ghcr.io"))
        XCTAssertFalse(try store.erase("ghcr.io"))
    }
}

/// The code requirement against Micropod's own signed release (opt-in: it
/// needs a Developer ID signed Micropod.app in /Applications): the app and
/// its CLI are admitted; its API, same team but another identifier, is not;
/// nor is this unsigned test process.
final class MicropodSignedPeerTests: XCTestCase {
    private func admits(_ path: String) -> Bool {
        var code: SecStaticCode?
        var rule: SecRequirement?
        guard SecStaticCodeCreateWithPath(URL(fileURLWithPath: path) as CFURL, [], &code) == errSecSuccess, let code,
            SecRequirementCreateWithString(
                MicropodSignedPeer.requirement(MicropodSignedPeer.identifiers) as CFString, [], &rule) == errSecSuccess,
            let rule
        else { return false }
        return SecStaticCodeCheckValidity(code, [], rule) == errSecSuccess
    }

    func testTheRequirementAdmitsMicropodsAppAndCLIAndNotItsAPI() throws {
        guard ProcessInfo.processInfo.environment["MICROPOD_PEER_TESTS"] == "1" else {
            throw XCTSkip("set MICROPOD_PEER_TESTS=1 with a signed Micropod.app in /Applications")
        }
        let macOS = "/Applications/Micropod.app/Contents/MacOS/"
        XCTAssertTrue(admits(macOS + "Micropod"), "the signed app is not admitted")
        XCTAssertTrue(admits(macOS + "micropod-cli"), "the signed CLI is not admitted")
        XCTAssertFalse(admits(macOS + "MicropodAPI"), "the API's identifier is admitted")
        XCTAssertFalse(admits(CommandLine.arguments[0]), "this unsigned test process is admitted")
    }

    /// The real engine check against this Mac's machine socket: its listener
    /// here is the installed release's micropod-vmm (Developer ID, hardened
    /// runtime), so it is admitted; a listener of this test process is not.
    func testTheMachineSocketsListenerIsMicropodsSignedEngine() throws {
        guard ProcessInfo.processInfo.environment["MICROPOD_PEER_TESTS"] == "1" else {
            throw XCTSkip("set MICROPOD_PEER_TESTS=1 with Micropod's machine running")
        }
        let machine = FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(
            ".micropod/hvf/run/docker.sock"
        ).path
        let fd = try RuntimeUnixSocket.connect(machine, expectedUID: getuid())
        defer { close(fd) }
        XCTAssertNil(MicropodSignedPeer.checkEngine(fd), "the machine socket's listener is not admitted")
        XCTAssertNotNil(MicropodSignedPeer.check(fd), "the VMM is admitted as a docker command")
    }

    /// The engine must be this machine's own VMM, as Micropod's supervisor
    /// recorded it: the same pid, started at the recorded second. Another
    /// process (another VMM, even the genuine binary) or no record fails.
    func testTheEngineMustBeTheVMMTheSupervisorRecorded() throws {
        let dir = URL(fileURLWithPath: "/tmp/mp-vm-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let path = dir.appendingPathComponent("engine.sock").path
        let listening = try RuntimeUnixSocket.open()
        var address = try RuntimeUnixSocket.address(path)
        _ = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(listening, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        XCTAssertEqual(listen(listening, 2), 0)
        let connected = try RuntimeUnixSocket.connect(path, expectedUID: getuid())
        defer {
            close(connected)
            close(listening)
        }
        let me = try XCTUnwrap(try RuntimeProcessBirth.read(getpid()))
        XCTAssertNil(MicropodSignedPeer.isMachineVMM(connected, record: (getpid(), me.seconds)))
        XCTAssertNotNil(MicropodSignedPeer.isMachineVMM(connected, record: (getpid() + 1, me.seconds)))
        XCTAssertNotNil(MicropodSignedPeer.isMachineVMM(connected, record: (getpid(), me.seconds - 1)))
        XCTAssertNotNil(MicropodSignedPeer.isMachineVMM(connected, record: nil))
        let root = dir.appendingPathComponent("hvf")
        try FileManager.default.createDirectory(
            at: root.appendingPathComponent("run"), withIntermediateDirectories: true)
        XCTAssertNil(MicropodSignedPeer.machineVMM(environment: ["MICROPOD_HVF_ROOT": root.path]))
        try Data(#"{"vmmPID":42,"vmmStartSeconds":7}"#.utf8).write(to: root.appendingPathComponent("run/state.json"))
        let record = try XCTUnwrap(MicropodSignedPeer.machineVMM(environment: ["MICROPOD_HVF_ROOT": root.path]))
        XCTAssertEqual(record.0, 42)
        XCTAssertEqual(record.1, 7)
    }
}
