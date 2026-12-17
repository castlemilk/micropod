import Darwin
import Foundation
import MicropodCore
import MicropodRuntime
import XCTest

@testable import MicropodAPI

/// `POST /v1/caches/prune`, `PUT /v1/caches/policy` and
/// `GET /v1/caches/explain/{id}` on a throwaway HVF root, with a fake guest
/// engine on the machine's Docker socket. A prune is a dry run unless the
/// body says otherwise, and a body the route cannot read exactly is a 400
/// that never reaches the guest or machine.json.
final class CacheRoutesTests: XCTestCase {
    private var root: URL!
    private var layout: HVFMachineLayout!

    override func setUpWithError() throws {
        root = URL(fileURLWithPath: "/tmp/mp-cr-\(UUID().uuidString.prefix(8))")
        layout = HVFMachineLayout(root: root)
        try FileManager.default.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: root)
    }

    private func makeHandlers() async -> APIHandlers {
        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/usr/bin/false"))
        let services = await RuntimeBackendResolver.resolveApple(
            client: client, environment: ["MICROPOD_RUNTIME": "cli"])
        let holder = RuntimeHolder(initial: services, resolve: { services }, managedSelectionPresent: { false })
        let registry = EngineRegistry(environment: [
            "MICROPOD_HVF_ROOT": root.path,
            "MICROPOD_RUNTIMES_CONFIG": root.appendingPathComponent("runtimes.json").path,
        ])
        return APIHandlers(
            client: client,
            system: SystemService(client: client),
            images: ImageService(client: client),
            networks: NetworkService(client: client),
            compose: ComposeService(client: client),
            runtime: holder,
            engineRegistry: registry)
    }

    private func send(
        _ api: APIHandlers, _ method: HTTPMethod, _ path: String, _ body: String
    ) async -> (status: Int, body: [String: Any]) {
        let response = await api.handle(
            HTTPRequest(
                method: method, path: path, query: [:], body: Data(body.utf8),
                headers: ["content-type": "application/json"]))
        switch response {
        case .json(let status, let object): return (status, object)
        case .data(let status, _, let data):
            return (status, (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:])
        default: return (-1, [:])
        }
    }

    // MARK: Prune

    func testPruneIsADryRunUnlessTheBodySaysDryRunFalse() async throws {
        let guest = try FakeGuestEngine(path: layout.dockerSocket.path)
        defer { guest.stop() }
        let api = await makeHandlers()
        let bodies = [
            #"{}"#,
            #"{"dryRun": true, "scope": "proj"}"#,
            #"{"dryRun": false, "maxBytes": 1000}"#,
            #"{"dryRun": false, "all": true}"#,
            #"{"dryRun": false, "tool": "go", "olderThanSecs": 3600, "partialGoBuild": false, "maxUnits": 5}"#,
        ]
        for body in bodies {
            let reply = await send(api, .post, "/v1/caches/prune", body)
            XCTAssertEqual(reply.status, 200, "\(body): \(reply.body)")
        }
        let prunes = guest.requests.filter { $0.path == "/micropod/caches/prune" }.map(\.json)
        guard prunes.count == bodies.count else {
            return XCTFail("the guest got \(prunes.count) prunes for \(bodies.count) bodies")
        }
        XCTAssertEqual(prunes.map { $0["dryRun"] as? Bool }, [true, true, false, false, false])
        XCTAssertEqual(prunes[0]["reason"] as? String, "api")
        XCTAssertEqual(prunes[1]["scope"] as? String, "proj")
        XCTAssertEqual((prunes[2]["maxBytes"] as? NSNumber)?.uint64Value, 1000)
        XCTAssertNil(prunes[3]["maxBytes"])
        XCTAssertNil(prunes[3]["all"], "the confirmation stays on the host")
        XCTAssertEqual(prunes[4]["tool"] as? String, "go")
        XCTAssertEqual((prunes[4]["olderThanSecs"] as? NSNumber)?.int64Value, 3600)
        XCTAssertEqual(prunes[4]["partialGoBuild"] as? Bool, false)
        XCTAssertEqual((prunes[4]["maxUnits"] as? NSNumber)?.intValue, 5)
    }

    func testPruneRefusesEmptyMalformedMistypedOrUnconfirmedBodiesBeforeTheGuest() async throws {
        let guest = try FakeGuestEngine(path: layout.dockerSocket.path)
        defer { guest.stop() }
        let api = await makeHandlers()
        let refused: [(String, String)] = [
            ("", "expected a JSON object body"),
            ("dry run please", "not a JSON object"),
            ("[]", "not a JSON object"),
            (#"{"dryRun": false}"#, #"add "all": true to confirm"#),
            (#"{"dryRun": false, "partialGoBuild": true}"#, #"add "all": true to confirm"#),
            (#"{"dryRun": "false"}"#, "dryRun must be a boolean"),
            (#"{"dryRun": 0}"#, "dryRun must be a boolean"),
            (#"{"dryrun": false}"#, "unknown field 'dryrun'"),
            (#"{"maxBytes": "20g"}"#, "maxBytes must be a non-negative integer"),
            (#"{"maxBytes": 1.5}"#, "maxBytes must be a non-negative integer"),
            (#"{"maxBytes": 0, "dryRun": false}"#, "maxBytes must be positive"),
            (#"{"olderThanSecs": -1}"#, "olderThanSecs must be positive"),
            (#"{"scope": "Bad Scope"}"#, "scope 'Bad Scope' must match"),
            (#"{"tool": "nonsense"}"#, "unknown tool 'nonsense'"),
            (#"{"all": "yes"}"#, "all must be a boolean"),
        ]
        for (body, expected) in refused {
            let reply = await send(api, .post, "/v1/caches/prune", body)
            XCTAssertEqual(reply.status, 400, "\(body): \(reply.body)")
            XCTAssertTrue((reply.body["error"] as? String ?? "").contains(expected), "\(body): \(reply.body)")
        }
        XCTAssertEqual(guest.requests.filter { $0.path == "/micropod/caches/prune" }.count, 0)
    }

    // MARK: Policy

    /// `send` as a request that arrived on the owner's private socket.
    private func ownerSend(
        _ api: APIHandlers, _ method: HTTPMethod, _ path: String, _ body: String
    ) async -> (status: Int, body: [String: Any]) {
        await RequestOrigin.$ownerSocket.withValue(true) { await self.send(api, method, path, body) }
    }

    private func writeConfig(_ config: HVFMachineConfig) throws -> Data {
        try config.save(to: layout.config)
        return try Data(contentsOf: layout.config)
    }

    func testPolicyPutRefusesEmptyUnknownOrMistypedBodiesWithoutWriting() async throws {
        let saved = try writeConfig(HVFMachineConfig())
        let api = await makeHandlers()
        let refused: [(String, String)] = [
            ("", "expected a JSON object body"),
            ("{", "not a JSON object"),
            ("{}", "nothing was written"),
            (#"{"sharedL0": null}"#, "nothing was written"),
            (#"{"sharedL0": "true"}"#, "sharedL0 must be a boolean"),
            (#"{"sharedL0": 1}"#, "sharedL0 must be a boolean"),
            (#"{"sharedl0": true}"#, "unknown field 'sharedl0'"),
            (#"{"version": 2}"#, "unknown field 'version'"),
            (#"{"mode": "bogus"}"#, "mode must be auto or off"),
            (#"{"goProxy": "ftp://proxy"}"#, "goProxy 'ftp://proxy' entries (separated by ',' or '|') must be"),
            (#"{"maxBytes": -5}"#, "maxBytes must be a non-negative integer"),
            (#"{"maxAgeDays": "14"}"#, "maxAgeDays must be a non-negative integer"),
            (#"{"tools": ["go", 5]}"#, "tools must be an array of strings"),
            (#"{"defaultScope": "Not A Scope"}"#, "default scope 'Not A Scope' must match"),
        ]
        for (body, expected) in refused {
            let reply = await ownerSend(api, .put, "/v1/caches/policy", body)
            XCTAssertEqual(reply.status, 400, "\(body): \(reply.body)")
            XCTAssertTrue((reply.body["error"] as? String ?? "").contains(expected), "\(body): \(reply.body)")
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), saved, "machine.json is untouched")
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.cachePolicyFile.path))
    }

    func testPolicyPutWritesTypedFieldsAndClearsWithZeroOrNull() async throws {
        _ = try writeConfig(HVFMachineConfig())
        let api = await makeHandlers()
        var reply = await ownerSend(
            api, .put, "/v1/caches/policy",
            #"{"sharedL0": true, "maxBytes": 1073741824, "maxAgeDays": 14, "minFreeBytes": 4096, "goProxy": "http://10.43.0.1:7677/go,direct", "pnpmLegacyEnv": false}"#
        )
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        var policy = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertTrue(policy.sharedL0)
        XCTAssertEqual(policy.maxBytes, 1 << 30)
        XCTAssertEqual(policy.maxAgeDays, 14)
        XCTAssertEqual(policy.minFreeBytes, 4096)
        XCTAssertEqual(policy.goProxy, "http://10.43.0.1:7677/go,direct")
        XCTAssertFalse(policy.pnpmLegacyEnv)
        XCTAssertTrue(FileManager.default.fileExists(atPath: layout.cachePolicyFile.path))

        reply = await ownerSend(
            api, .put, "/v1/caches/policy", #"{"maxBytes": 0, "goProxy": null, "maxAgeDays": null, "minFreeBytes": 0}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        policy = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertNil(policy.maxBytes)
        XCTAssertNil(policy.goProxy)
        XCTAssertNil(policy.maxAgeDays)
        XCTAssertNil(policy.minFreeBytes)
        XCTAssertTrue(policy.sharedL0, "fields the body does not name keep their values")
    }

    func testPolicyPutSetsTheDefaultTrustTier() async throws {
        _ = try writeConfig(HVFMachineConfig())
        let api = await makeHandlers()
        var reply = await ownerSend(
            api, .put, "/v1/caches/policy", #"{"defaultTrust": "untrusted", "proxyUntrusted": true}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        var policy = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertEqual(policy.defaultTrust, .untrusted)
        XCTAssertTrue(policy.proxyUntrusted)
        let rendered = try String(contentsOf: layout.cachePolicyFile, encoding: .utf8)
        XCTAssertTrue(rendered.contains(#""defaultTrust" : "untrusted""#), rendered)

        reply = await ownerSend(api, .put, "/v1/caches/policy", #"{"defaultTrust": "trusted"}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        policy = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertEqual(policy.defaultTrust, .trusted)
        XCTAssertTrue(policy.proxyUntrusted, "fields the body does not name keep their values")

        let saved = try Data(contentsOf: layout.config)
        for (body, expected) in [
            (#"{"defaultTrust": "semi"}"#, "defaultTrust must be trusted or untrusted"),
            (#"{"proxyUntrusted": "yes"}"#, "proxyUntrusted must be a boolean"),
        ] {
            reply = await ownerSend(api, .put, "/v1/caches/policy", body)
            XCTAssertEqual(reply.status, 400, "\(body): \(reply.body)")
            XCTAssertTrue((reply.body["error"] as? String ?? "").contains(expected), "\(body): \(reply.body)")
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), saved, "a refused write leaves machine.json alone")
    }

    /// What a container naming no limit may use is the owner's to say too.
    func testPolicyPutChangesTheDefaultLimitsOnlyOnTheOwnersSocket() async throws {
        let saved = try writeConfig(HVFMachineConfig())
        let api = await makeHandlers()
        var reply = await send(api, .put, "/v1/caches/policy", #"{"defaultLimits": "none"}"#)
        XCTAssertEqual(reply.status, 403, "\(reply.body)")
        XCTAssertTrue(
            (reply.body["message"] as? String ?? "").contains("--default-limits job|none"), "\(reply.body)")
        XCTAssertEqual(try Data(contentsOf: layout.config), saved, "a refused write leaves machine.json alone")

        reply = await RequestOrigin.$ownerSocket.withValue(true) {
            await send(api, .put, "/v1/caches/policy", #"{"defaultLimits": "none"}"#)
        }
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        XCTAssertEqual(
            try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy.defaultLimits,
            HVFMachineCachePolicy.DefaultLimits.none)
        let rendered = try String(contentsOf: layout.cachePolicyFile, encoding: .utf8)
        XCTAssertTrue(rendered.contains(#""defaultLimits" : "none""#), rendered)

        reply = await RequestOrigin.$ownerSocket.withValue(true) {
            await send(api, .put, "/v1/caches/policy", #"{"defaultLimits": "unlimited"}"#)
        }
        XCTAssertEqual(reply.status, 400, "\(reply.body)")
        XCTAssertTrue(
            (reply.body["error"] as? String ?? "").contains("defaultLimits must be job or none"), "\(reply.body)")
    }

    /// Who may be given a Docker socket is the owner's to say: the field is
    /// written only by a request that arrived on the owner's private socket.
    func testPolicyPutChangesTheDockerSocketPolicyOnlyOnTheOwnersSocket() async throws {
        let saved = try writeConfig(HVFMachineConfig())
        let api = await makeHandlers()
        for body in [
            #"{"dockerSocket": "any"}"#, #"{"dockerSocket": "trusted"}"#,
            #"{"sharedL0": true, "dockerSocket": "any"}"#, #"{"dockerSocket": "everyone"}"#,
        ] {
            let reply = await send(api, .put, "/v1/caches/policy", body)
            XCTAssertEqual(reply.status, 403, "\(body): \(reply.body)")
            XCTAssertEqual(reply.body["code"] as? String, "permission_denied", "\(reply.body)")
            XCTAssertTrue(
                (reply.body["message"] as? String ?? "").contains("owner's private API socket"), "\(reply.body)")
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), saved, "a refused write leaves machine.json alone")
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.cachePolicyFile.path))

        var reply = await RequestOrigin.$ownerSocket.withValue(true) {
            await send(api, .put, "/v1/caches/policy", #"{"dockerSocket": "any", "defaultTrust": "untrusted"}"#)
        }
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        var policy = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertEqual(policy.dockerSocket, .any)
        XCTAssertEqual(policy.defaultTrust, .untrusted)
        let rendered = try String(contentsOf: layout.cachePolicyFile, encoding: .utf8)
        XCTAssertTrue(rendered.contains(#""dockerSocket" : "any""#), rendered)

        // Loopback TCP still changes every other field, and leaves this one.
        reply = await send(api, .put, "/v1/caches/policy", #"{"sharedL0": true}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        policy = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertEqual(policy.dockerSocket, .any, "fields the body does not name keep their values")
        reply = await send(api, .get, "/v1/caches/policy", "")
        XCTAssertEqual(reply.status, 200, "\(reply.body)")

        let before = try Data(contentsOf: layout.config)
        reply = await RequestOrigin.$ownerSocket.withValue(true) {
            await send(api, .put, "/v1/caches/policy", #"{"dockerSocket": "everyone"}"#)
        }
        XCTAssertEqual(reply.status, 400, "\(reply.body)")
        XCTAssertTrue(
            (reply.body["error"] as? String ?? "").contains("dockerSocket must be trusted or any"), "\(reply.body)")
        XCTAssertEqual(try Data(contentsOf: layout.config), before)

        reply = await RequestOrigin.$ownerSocket.withValue(true) {
            await send(api, .put, "/v1/caches/policy", #"{"dockerSocket": "trusted"}"#)
        }
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        XCTAssertEqual(try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy.dockerSocket, .trusted)
    }

    func testSealedGoPolicyRequiresOwnerSocketAndEphemeralTmpfsPersists() async throws {
        let saved = try writeConfig(HVFMachineConfig())
        let api = await makeHandlers()
        let digest = "docker.io/library/golang@sha256:" + String(repeating: "d", count: 64)

        // Loopback TCP cannot modify host-owned sealedGo.
        var reply = await send(
            api, .put, "/v1/caches/policy", #"{"sealedGo": {"mode": "std", "toolchains": ["\#(digest)"]}}"#)
        XCTAssertEqual(reply.status, 403, "\(reply.body)")
        XCTAssertEqual(try Data(contentsOf: layout.config), saved)

        // Owner socket updates sealedGo and ephemeralServiceTmpfsBytes together.
        reply = await RequestOrigin.$ownerSocket.withValue(true) {
            await send(
                api, .put, "/v1/caches/policy",
                #"{"ephemeralServiceTmpfsBytes": 8589934592, "sealedGo": {"mode": "modules", "toolchains": ["\#(digest)"]}}"#
            )
        }
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        let loaded = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertEqual(loaded.ephemeralServiceTmpfsBytes, 8 << 30)
        XCTAssertEqual(loaded.sealedGo?.mode, .modules)
        XCTAssertEqual(loaded.sealedGo?.toolchains, [digest])

        // Applying stale volume prune over loopback TCP is also refused.
        reply = await send(api, .post, "/v1/volumes/prune", #"{"apply": true}"#)
        XCTAssertEqual(reply.status, 403, "\(reply.body)")
    }

    /// Whose image names a job writes is the owner's to say, like the socket
    /// policy: written only by a request on the owner's private socket, and
    /// shown by GET as Cuttlefish's shared-engine check reads it.
    func testPolicyPutChangesImageNamesOnlyOnTheOwnersSocket() async throws {
        let saved = try writeConfig(HVFMachineConfig())
        let api = await makeHandlers()
        for body in [
            #"{"imageNames": "family"}"#, #"{"imageNames": "shared"}"#, #"{"sharedL0": true, "imageNames": "x"}"#,
        ] {
            let reply = await send(api, .put, "/v1/caches/policy", body)
            XCTAssertEqual(reply.status, 403, "\(body): \(reply.body)")
            XCTAssertEqual(reply.body["code"] as? String, "permission_denied", "\(reply.body)")
            XCTAssertTrue(
                (reply.body["message"] as? String ?? "").contains("--image-names shared|family"), "\(reply.body)")
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), saved, "a refused write leaves machine.json alone")

        var reply = await send(api, .get, "/v1/caches/policy", "")
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        XCTAssertNil(reply.body["imageNames"], "unset is not shown: a reader takes it as shared")

        reply = await RequestOrigin.$ownerSocket.withValue(true) {
            await send(api, .put, "/v1/caches/policy", #"{"imageNames": "family"}"#)
        }
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        XCTAssertEqual(reply.body["imageNames"] as? String, "family", "\(reply.body)")
        XCTAssertEqual(try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy.imageNames, .family)
        let rendered = try String(contentsOf: layout.cachePolicyFile, encoding: .utf8)
        XCTAssertTrue(rendered.contains(#""imageNames" : "family""#), rendered)

        // Loopback TCP still changes every other field, and keeps this one.
        reply = await send(api, .put, "/v1/caches/policy", #"{"sharedL0": true}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        reply = await send(api, .get, "/v1/caches/policy", "")
        XCTAssertEqual(reply.body["imageNames"] as? String, "family", "\(reply.body)")

        let before = try Data(contentsOf: layout.config)
        reply = await RequestOrigin.$ownerSocket.withValue(true) {
            await send(api, .put, "/v1/caches/policy", #"{"imageNames": "own"}"#)
        }
        XCTAssertEqual(reply.status, 400, "\(reply.body)")
        XCTAssertTrue(
            (reply.body["error"] as? String ?? "").contains("imageNames must be shared or family"), "\(reply.body)")
        XCTAssertEqual(try Data(contentsOf: layout.config), before)
    }

    /// What decides a container's trust tier or where its dependencies come
    /// from is the owner's to change: over loopback TCP each such field is
    /// refused and nothing is written, and the rest still change there.
    func testPolicyFieldsThatChangeTrustOrSourcesAreOwnerSocketOnly() async throws {
        let saved = try writeConfig(HVFMachineConfig())
        let api = await makeHandlers()
        let bodies = [
            (#"{"defaultTrust": "untrusted"}"#, "defaultTrust", "--default-trust"),
            (#"{"proxyUntrusted": true}"#, "proxyUntrusted", "--proxy-untrusted"),
            (#"{"goProxy": "http://10.42.0.1:7677/go|direct"}"#, "goProxy", "--go-proxy"),
            (#"{"goProxy": null}"#, "goProxy", "--go-proxy"),
            (#"{"npmRegistry": "http://10.42.0.1:7677/npm"}"#, "npmRegistry", "--npm-registry"),
            (#"{"allowedScopes": ["*"]}"#, "allowedScopes", "--allow-scopes"),
            (#"{"defaultScope": "proj"}"#, "defaultScope", "--default-scope"),
            (#"{"sharedL0": true, "defaultTrust": "trusted"}"#, "defaultTrust", "--default-trust"),
        ]
        for (body, field, flag) in bodies {
            let reply = await send(api, .put, "/v1/caches/policy", body)
            XCTAssertEqual(reply.status, 403, "\(body): \(reply.body)")
            XCTAssertEqual(reply.body["code"] as? String, "permission_denied", "\(reply.body)")
            let message = reply.body["message"] as? String ?? ""
            XCTAssertTrue(message.contains("\(field) is changed only on the owner's private API socket"), message)
            XCTAssertTrue(message.contains(flag), message)
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), saved, "a refused write leaves machine.json alone")
        XCTAssertFalse(FileManager.default.fileExists(atPath: layout.cachePolicyFile.path))

        for (body, _, _) in bodies {
            let reply = await ownerSend(api, .put, "/v1/caches/policy", body)
            XCTAssertEqual(reply.status, 200, "\(body): \(reply.body)")
        }
        let policy = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertEqual(policy.defaultTrust, .trusted)
        XCTAssertTrue(policy.proxyUntrusted)
        XCTAssertNil(policy.goProxy)
        XCTAssertEqual(policy.npmRegistry, "http://10.42.0.1:7677/npm")
        XCTAssertEqual(policy.defaultScope, "proj")

        // Mode, tools, budgets and the hash-verified shared stores still
        // change over loopback TCP (the app's fallback when api.sock is gone).
        let reply = await send(
            api, .put, "/v1/caches/policy",
            #"{"mode": "auto", "tools": ["go"], "sharedL0": false, "maxBytes": 1073741824, "minFreeBytes": 4096}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
    }

    /// GET says what the running guest applies beside what machine.json
    /// says: absent with no machine, the rendered copy's value while one
    /// runs, and family when that copy is missing (the guest fails closed).
    func testPolicyGetReportsTheImageNamesTheRunningGuestApplies() async throws {
        var config = HVFMachineConfig()
        config.cache = HVFMachineCachePolicy(imageNames: .family)
        _ = try writeConfig(config)
        let api = await makeHandlers()
        var reply = await send(api, .get, "/v1/caches/policy", "")
        XCTAssertEqual(reply.body["imageNames"] as? String, "family", "\(reply.body)")
        XCTAssertNil(reply.body["imageNamesApplied"], "no machine runs: \(reply.body)")

        // A supervisor holds the machine.
        let fd = open(layout.supervisorLock.path, O_RDWR | O_CREAT, 0o600)
        XCTAssertGreaterThanOrEqual(fd, 0)
        XCTAssertEqual(flock(fd, LOCK_EX), 0)
        defer { close(fd) }
        reply = await send(api, .get, "/v1/caches/policy", "")
        XCTAssertEqual(reply.body["imageNamesApplied"] as? String, "family", "no rendered copy fails closed")

        // machine.json edited by hand to family over a copy rendered as shared.
        try HVFMachineCachePolicy.write(HVFMachineCachePolicy(), layout: layout)
        reply = await send(api, .get, "/v1/caches/policy", "")
        XCTAssertEqual(reply.body["imageNames"] as? String, "family", "\(reply.body)")
        XCTAssertEqual(reply.body["imageNamesApplied"] as? String, "shared", "\(reply.body)")

        reply = await ownerSend(api, .put, "/v1/caches/policy", #"{"imageNames": "family"}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        reply = await send(api, .get, "/v1/caches/policy", "")
        XCTAssertEqual(reply.body["imageNamesApplied"] as? String, "family", "\(reply.body)")
    }

    /// Turning image names back to shared says, in the reply, what it exposes.
    func testPolicyPutWarnsWhatImageNamesSharedExposes() async throws {
        var config = HVFMachineConfig()
        config.cache = HVFMachineCachePolicy(imageNames: .family)
        _ = try writeConfig(config)
        let api = await makeHandlers()
        var reply = await ownerSend(api, .put, "/v1/caches/policy", #"{"imageNames": "shared"}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        XCTAssertEqual(reply.body["warnings"] as? [String], [HVFMachineCachePolicy.imageNamesSharedExposure])
        reply = await ownerSend(api, .put, "/v1/caches/policy", #"{"imageNames": "family"}"#)
        XCTAssertNil(reply.body["warnings"], "tightening exposes nothing: \(reply.body)")
    }

    /// The guest's copy is rendered before machine.json is saved, and put
    /// back when the save fails: GET never reports a value the guest does
    /// not have because the save failed.
    func testAFailedSaveLeavesTheGuestsCopyAsMachineJSONSays() async throws {
        let saved = try writeConfig(HVFMachineConfig())
        let api = await makeHandlers()
        var reply = await ownerSend(api, .put, "/v1/caches/policy", #"{"sharedL0": true}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        let before = try Data(contentsOf: layout.cachePolicyFile)
        let config = try Data(contentsOf: layout.config)
        XCTAssertNotEqual(config, saved)

        // The machine root refuses new files: machine.json cannot be replaced.
        XCTAssertEqual(chmod(root.path, 0o555), 0)
        defer { chmod(root.path, 0o755) }
        reply = await ownerSend(api, .put, "/v1/caches/policy", #"{"imageNames": "family"}"#)
        XCTAssertNotEqual(reply.status, 200, "\(reply.body)")
        XCTAssertEqual(try Data(contentsOf: layout.config), config, "machine.json is as it was")
        XCTAssertEqual(try Data(contentsOf: layout.cachePolicyFile), before, "and so is the guest's copy")
    }

    /// Who may create privileged containers is set only with the CLI: the
    /// API neither names it nor drops it when it writes another field.
    func testPolicyPutKeepsPrivilegedContainersAndCannotSetThem() async throws {
        var config = HVFMachineConfig()
        config.cache = HVFMachineCachePolicy(privilegedContainers: .trusted)
        _ = try writeConfig(config)
        let api = await makeHandlers()

        var reply = await send(api, .put, "/v1/caches/policy", #"{"sharedL0": true, "maxAgeDays": 9}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        XCTAssertEqual(reply.body["privilegedContainers"] as? String, "trusted", "\(reply.body)")
        var policy = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertTrue(policy.sharedL0)
        XCTAssertEqual(policy.privilegedContainers, .trusted, "fields the body does not name keep their values")
        XCTAssertTrue(policy.extra.isEmpty, "\(policy.extra)")
        let rendered = try String(contentsOf: layout.cachePolicyFile, encoding: .utf8)
        XCTAssertTrue(rendered.contains(#""privilegedContainers" : "trusted""#), rendered)

        reply = await RequestOrigin.$ownerSocket.withValue(true) {
            await send(api, .put, "/v1/caches/policy", #"{"defaultLimits": "none"}"#)
        }
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        policy = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertEqual(policy.privilegedContainers, .trusted, "an owner-socket write keeps it too")

        reply = await send(api, .get, "/v1/caches/policy", "")
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        XCTAssertEqual(reply.body["privilegedContainers"] as? String, "trusted", "\(reply.body)")

        let saved = try Data(contentsOf: layout.config)
        for origin in [false, true] {
            reply = await RequestOrigin.$ownerSocket.withValue(origin) {
                await send(api, .put, "/v1/caches/policy", #"{"privilegedContainers": "host"}"#)
            }
            XCTAssertEqual(reply.status, 400, "\(reply.body)")
            let error = reply.body["error"] as? String ?? ""
            XCTAssertTrue(error.contains("unknown field 'privilegedContainers'"), "\(reply.body)")
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), saved, "a refused write leaves machine.json alone")
    }

    /// The removal of unreferenced anonymous volumes is set only with the
    /// CLI, as privileged containers are: the API neither sets it nor drops
    /// it when it writes another field.
    func testPolicyPutKeepsPruneAnonymousVolumesAndCannotSetIt() async throws {
        var config = HVFMachineConfig()
        config.cache = HVFMachineCachePolicy(pruneAnonymousVolumesAfterSeconds: 7200)
        _ = try writeConfig(config)
        let api = await makeHandlers()

        var reply = await send(api, .put, "/v1/caches/policy", #"{"sharedL0": true}"#)
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        XCTAssertEqual(reply.body["pruneAnonymousVolumesAfterSeconds"] as? Int, 7200, "\(reply.body)")
        let policy = try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy
        XCTAssertEqual(
            policy.pruneAnonymousVolumesAfterSeconds, 7200, "fields the body does not name keep their values")
        let rendered = try String(contentsOf: layout.cachePolicyFile, encoding: .utf8)
        XCTAssertTrue(rendered.contains(#""pruneAnonymousVolumesAfterSeconds" : 7200"#), rendered)

        let saved = try Data(contentsOf: layout.config)
        for origin in [false, true] {
            reply = await RequestOrigin.$ownerSocket.withValue(origin) {
                await send(api, .put, "/v1/caches/policy", #"{"pruneAnonymousVolumesAfterSeconds": 300}"#)
            }
            XCTAssertEqual(reply.status, 400, "\(reply.body)")
            let error = reply.body["error"] as? String ?? ""
            XCTAssertTrue(error.contains("unknown field 'pruneAnonymousVolumesAfterSeconds'"), "\(reply.body)")
        }
        XCTAssertEqual(try Data(contentsOf: layout.config), saved, "a refused write leaves machine.json alone")
    }

    func testPolicyPutNeverReplacesAnUnreadableMachineConfigWithDefaults() async throws {
        let broken = Data(#"{"cpus": "#.utf8)
        try broken.write(to: layout.config)
        let api = await makeHandlers()
        let reply = await send(api, .put, "/v1/caches/policy", #"{"sharedL0": true}"#)
        XCTAssertNotEqual(reply.status, 200, "\(reply.body)")
        XCTAssertTrue(
            (reply.body["error"] as? String ?? "").contains("is not a valid hvf machine config"), "\(reply.body)")
        XCTAssertEqual(try Data(contentsOf: layout.config), broken)
    }

    /// GET policy and rig health never present the defaults as the config
    /// in force when machine.json does not load.
    func testAnUnreadableMachineConfigIsReportedNotReplacedByDefaults() async throws {
        try Data(#"{"cpus": "#.utf8).write(to: layout.config)
        let api = await makeHandlers()
        let policy = await send(api, .get, "/v1/caches/policy", "")
        XCTAssertNotEqual(policy.status, 200, "\(policy.body)")
        XCTAssertTrue((policy.body["error"] as? String ?? "").contains("is not a valid hvf machine config"))
        let health = await send(api, .get, "/v1/rig/health", "")
        XCTAssertEqual(health.status, 200)
        XCTAssertTrue(
            (health.body["configError"] as? String ?? "").contains("is not a valid hvf machine config"),
            "\(health.body)")
    }

    /// A policy URL that opens no host port is saved, and the reply says so.
    func testPolicyPutWarnsWhenAPolicyURLOpensNoHostPort() async throws {
        _ = try writeConfig(HVFMachineConfig())
        let api = await makeHandlers()
        let opened = await ownerSend(
            api, .put, "/v1/caches/policy", #"{"goProxy": "http://10.42.0.1:7677/go|direct"}"#)
        XCTAssertEqual(opened.status, 200, "\(opened.body)")
        XCTAssertNil(opened.body["warnings"], "the depproxy port is opened: \(opened.body)")
        let refused = await ownerSend(api, .put, "/v1/caches/policy", #"{"goProxy": "http://10.43.0.1:5555/go"}"#)
        XCTAssertEqual(refused.status, 200, "\(refused.body)")
        let warnings = refused.body["warnings"] as? [String] ?? []
        XCTAssertFalse(warnings.isEmpty, "\(refused.body)")
        XCTAssertEqual(
            try HVFMachineConfig.load(from: layout.config).effectiveCachePolicy.goProxy, "http://10.43.0.1:5555/go")
    }

    // MARK: Rollback

    func testRollbackReadsOnlyForceAndMapsADeferralToAConflict() async throws {
        let api = await makeHandlers()
        try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
        for body in [#"{"force": "yes"}"#, #"{"forced": true}"#, "[]"] {
            let reply = await send(api, .post, "/v1/rig/hvf/update/rollback", body)
            XCTAssertEqual(reply.status, 400, "\(body): \(reply.body)")
        }
        // No known-good yet: refused, whether forced or not.
        for body in ["", "{}", #"{"force": true}"#] {
            let reply = await send(api, .post, "/v1/rig/hvf/update/rollback", body)
            XCTAssertNotEqual(reply.status, 200, "\(body): \(reply.body)")
            XCTAssertTrue((reply.body["error"] as? String ?? "").contains("no known-good"), "\(reply.body)")
        }
        XCTAssertEqual(APIHandlers.rollbackStatus(.noop), 200)
        XCTAssertEqual(APIHandlers.rollbackStatus(.rolledBack), 200)
        XCTAssertEqual(APIHandlers.rollbackStatus(.deferred), 409)
        XCTAssertEqual(APIHandlers.rollbackStatus(.failedRollback), 500)
        let deferred = HVFActivationResult(action: .deferred, activeContainers: 2, detail: "2 running container(s)")
        let encoded = try XCTUnwrap(
            try JSONSerialization.jsonObject(with: JSONEncoder().encode(APIHandlers.RollbackReply(result: deferred)))
                as? [String: Any])
        XCTAssertEqual(encoded["action"] as? String, "deferred")
        XCTAssertEqual(encoded["error"] as? String, "2 running container(s)")
        let done = try XCTUnwrap(
            try JSONSerialization.jsonObject(
                with: JSONEncoder().encode(APIHandlers.RollbackReply(result: .init(action: .noop, detail: "x"))))
                as? [String: Any])
        XCTAssertNil(done["error"])
    }

    // MARK: Explain

    func testExplainDecodesTheIdAndRefusesOnesThatAreNotContainerReferences() async throws {
        let guest = try FakeGuestEngine(path: layout.dockerSocket.path)
        defer { guest.stop() }
        let api = await makeHandlers()
        for path in ["/v1/caches/explain/a%20b", "/v1/caches/explain/..%2F..%2Fimages", "/v1/caches/explain/a%3Fb"] {
            let reply = await send(api, .get, path, "")
            XCTAssertEqual(reply.status, 400, "\(path): \(reply.body)")
        }
        XCTAssertEqual(guest.requests.count, 0)
        let reply = await send(api, .get, "/v1/caches/explain/web-1", "")
        XCTAssertEqual(reply.status, 200, "\(reply.body)")
        XCTAssertEqual(reply.body["containerName"] as? String, "web-1")
        // The plan's tier and the policy digest it was decided under, as the
        // guest's inspect has them (MCP cache_explain returns this body).
        let cache = try XCTUnwrap(reply.body["cache"] as? [String: Any], "\(reply.body)")
        XCTAssertEqual(cache["trust"] as? String, "untrusted")
        XCTAssertEqual(cache["policyDigest"] as? String, "7a3e25f1ddb256fe")
        XCTAssertEqual(guest.requests.map(\.path), ["/containers/web-1/json"])
    }
}

/// The guest engine's cache routes on a Unix socket: records each request
/// (Docker API version prefix stripped) and answers like the guest would.
private final class FakeGuestEngine: @unchecked Sendable {
    struct Request: Sendable {
        var method: String
        var path: String
        var body: Data
        var json: [String: Any] { (try? JSONSerialization.jsonObject(with: body) as? [String: Any]) ?? [:] }
    }

    private let path: String
    private let fd: Int32
    private let lock = NSLock()
    private var seen: [Request] = []
    private var stopped = false

    init(path: String) throws {
        self.path = path
        unlink(path)
        fd = socket(AF_UNIX, SOCK_STREAM, 0)
        var address = try RuntimeUnixSocket.address(path)
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                bind(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        guard fd >= 0, bound == 0, listen(fd, 16) == 0 else {
            Darwin.close(fd)
            throw MicropodError.message("fake guest: bind \(path): \(String(cString: strerror(errno)))")
        }
        Thread.detachNewThread { [self] in serve() }
    }

    var requests: [Request] { lock.withLock { seen } }

    func stop() { lock.withLock { stopped = true } }

    private func serve() {
        defer {
            Darwin.close(fd)
            unlink(path)
        }
        while !lock.withLock({ stopped }) {
            var poll = pollfd(fd: fd, events: Int16(POLLIN), revents: 0)
            guard Darwin.poll(&poll, 1, 20) > 0 else { continue }
            let client = accept(fd, nil, nil)
            guard client >= 0 else { continue }
            handle(client)
            Darwin.close(client)
        }
    }

    private func handle(_ client: Int32) {
        var one: Int32 = 1
        setsockopt(client, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
        var data = Data()
        var buffer = [UInt8](repeating: 0, count: 65536)
        func fill() -> Bool {
            let count = read(client, &buffer, buffer.count)
            guard count > 0 else { return false }
            data.append(contentsOf: buffer[0..<count])
            return true
        }
        let separator = Data("\r\n\r\n".utf8)
        while data.range(of: separator) == nil { guard fill() else { return } }
        guard let end = data.range(of: separator) else { return }
        let lines = String(decoding: data[data.startIndex..<end.lowerBound], as: UTF8.self)
            .components(separatedBy: "\r\n")
        let requestLine = lines[0].split(separator: " ")
        guard requestLine.count >= 2 else { return }
        let length =
            lines.dropFirst().first { $0.lowercased().hasPrefix("content-length:") }
            .flatMap { Int($0.split(separator: ":")[1].trimmingCharacters(in: .whitespaces)) } ?? 0
        while data.count - end.upperBound < length { guard fill() else { break } }
        var target = String(requestLine[1]).split(separator: "?", maxSplits: 1).first.map(String.init) ?? ""
        if target.hasPrefix("/v1.") { target = String(target.drop { $0 != "/" }.dropFirst().drop { $0 != "/" }) }
        let request = Request(method: String(requestLine[0]), path: target, body: Data(data[end.upperBound...]))
        let reply: Data
        switch request.path {
        case "/_ping":
            reply = Data("OK".utf8)
        case "/micropod/caches/prune":
            lock.withLock { seen.append(request) }
            let dryRun = request.json["dryRun"] as? Bool ?? false
            reply = Data(
                #"{"dryRun":\#(dryRun),"reason":"x","freedBytes":0,"freedFiles":0,"evictedUnits":0,"skippedInUse":0,"beforeBytes":0,"afterBytes":0,"actions":[]}"#
                    .utf8)
        default:
            lock.withLock { seen.append(request) }
            reply = Data(
                #"{"Id":"0123abcd","Name":"/web-1","Image":"alpine","State":{"Status":"running"},"MicropodCache":{"scope":"s","uid":0,"trust":"untrusted","policyDigest":"7a3e25f1ddb256fe","tools":{}}}"#
                    .utf8)
        }
        let response =
            Data(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: \(reply.count)\r\nConnection: close\r\n\r\n"
                    .utf8) + reply
        _ = response.withUnsafeBytes { write(client, $0.baseAddress, $0.count) }
    }
}

final class CacheObservabilityModelTests: XCTestCase {
    func testCacheProtoAndControlPlaneJSONPreserveMetricsSealedAndEvictionDetails() throws {
        let raw = #"""
            {
              "root": "/var/lib/micropod/caches",
              "mountPoint": "/micropod/cache",
              "policyDigest": "abc123",
              "scopes": {"global": ["gomod"], "empty-scope": []},
              "units": [{
                "scope": "global", "kind": "gomod", "unit": "gomod", "layer": "L0",
                "path": "scopes/global/gomod", "bytes": 1024, "logicalBytes": 1000,
                "files": 12, "lastUsedUnix": 1700000000, "lastWrittenUnix": 1700000100,
                "inUse": false, "dirty": false
              }],
              "evictions": {
                "evictions": 2, "evictedUnits": 3, "evictedFiles": 40, "evictedBytes": 8192,
                "byReason": {"age": {"units": 3, "files": 40, "bytes": 8192}},
                "shortfall": {"unix": 1700000200, "trigger": "pressure", "needBytes": 1000, "shortBytes": 500, "freeBytes": 200, "reserveBytes": 700}
              },
              "metrics": {
                "cache_attach": {"gomod": 42},
                "cache_skip": {"no-store-to-read": 7},
                "cache_janitor_passes": {"timer": 15},
                "cache_janitor_shortfalls": 1,
                "cache_probes": 3,
                "cache_probe_failures": 0,
                "cache_prune_skipped_dirty": 2
              },
              "sealed": {
                "mode": "modules",
                "usedBytes": 2048,
                "maxBytes": 8192,
                "queueDepth": 0,
                "keys": [{
                  "key": "k1",
                  "pinned": true,
                  "goVersion": "go1.27.4",
                  "batches": [{"id": "b1", "kind": "modules", "config": "cgo1", "status": "published", "errors": ["404"]}]
                }]
              }
            }
            """#
        let inspection = try JSONDecoder().decode(HVFCacheInspection.self, from: Data(raw.utf8))
        let proto = CacheProto.status(inspection)
        XCTAssertEqual(proto.units.first?.lastWrittenUnix, 1_700_000_100)
        XCTAssertEqual(proto.evictions.byReason["age"]?.bytes, 8192)
        XCTAssertEqual(proto.evictions.shortfall.shortBytes, 500)
        XCTAssertEqual(proto.metrics.attach["gomod"], 42)
        XCTAssertEqual(proto.metrics.skip["no-store-to-read"], 7)
        XCTAssertEqual(proto.metrics.janitorPasses["timer"], 15)
        XCTAssertEqual(proto.sealed.mode, "modules")
        XCTAssertEqual(proto.sealed.keys.first?.batches.first?.errorCount, 1)

        let json = ControlPlaneJSON.status(proto)
        XCTAssertNotNil(json["metrics"])
        XCTAssertNotNil(json["sealed"])
    }

    func testHVFSystemDFDecodeComputesCategoryTotalsAndReclaimable() throws {
        let raw = #"""
            {
              "Images": [
                {"Id": "sha256:aaa", "RepoTags": ["app:1"], "Size": 1000, "Containers": 1, "Created": 10},
                {"Id": "sha256:bbb", "RepoTags": ["old:1"], "Size": 2500, "Containers": 0, "Created": 5}
              ],
              "Containers": [
                {"Id": "c1", "State": "running", "SizeRw": 400},
                {"Id": "c2", "State": "exited", "SizeRw": 600}
              ],
              "Volumes": [
                {"Name": "v1", "UsageData": {"Size": 5000, "RefCount": 0}},
                {"Name": "v2", "UsageData": {"Size": 2000, "RefCount": 1}}
              ],
              "BuildCache": [
                {"Size": 3000, "InUse": false, "Shared": false},
                {"Size": 1000, "InUse": true, "Shared": true}
              ]
            }
            """#
        let report = try HVFSystemDFReport.decode(from: Data(raw.utf8))
        XCTAssertEqual(report.images.sizeBytes, 3500)
        XCTAssertEqual(report.images.reclaimableBytes, 2500)
        XCTAssertEqual(report.containers.activeCount, 1)
        XCTAssertEqual(report.containers.reclaimableBytes, 600)
        XCTAssertEqual(report.volumes.reclaimableBytes, 5000)
        XCTAssertEqual(report.buildCache.reclaimableBytes, 3000)
    }

    func testResolveTelemetryTargetPrefersHVFWhenLegacyCIWorkerIsStopped() throws {
        let tmp = URL(fileURLWithPath: "/tmp/mp-tel-\(UUID().uuidString.prefix(8))")
        let layout = HVFMachineLayout(root: tmp)
        try FileManager.default.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: tmp) }
        FileManager.default.createFile(atPath: layout.dockerSocket.path, contents: Data())
        let target = CIWorker.resolveTelemetryTarget(environment: [
            "MICROPOD_HVF_ROOT": tmp.path,
            "HOME": tmp.path,
        ])
        XCTAssertEqual(target.hvfLayout?.root.path, layout.root.path)
        XCTAssertEqual(target.dockerSocket.path, layout.dockerSocket.path)
        XCTAssertEqual(target.telemetrySocket.path, layout.vmmTelemetrySocket.path)
    }

    func testRecommendationsAndStaleVolumesProtoRoundTripMatchesRESTJSON() throws {
        let report = HVFRecommendationsReport(
            generatedAt: "2026-12-17T06:00:00Z",
            score: 88,
            activeAccelerators: [
                .init(id: "sealed-go", title: "Sealed Go", status: "active", detail: "modules")
            ],
            recommendations: [
                .init(
                    id: "enable-go-trimpath", category: "caches", impact: "high",
                    title: "Enable Go -trimpath", summary: "Share build outputs across workspaces.",
                    current: "goTrimpath=false", recommended: "goTrimpath=true",
                    evidence: ["go builds observed"], command: "micropod cache policy --go-trimpath")
            ],
            versionGroups: [
                .init(
                    ecosystem: "go", dominantVersion: "1.27.5",
                    versions: [.init(version: "1.27.5", count: 2, images: ["golang:1.27.5"])],
                    fragmented: false)
            ])
        let proto = CacheProto.recommendations(report)
        let json = ControlPlaneJSON.recommendations(proto)
        XCTAssertEqual(json["score"] as? Int, 88)
        XCTAssertEqual(json["generated_at"] as? String, "2026-12-17T06:00:00Z")
        let recs = json["recommendations"] as? [[String: Any]]
        XCTAssertEqual(recs?.first?["id"] as? String, "enable-go-trimpath")
        XCTAssertEqual(recs?.first?["command"] as? String, "micropod cache policy --go-trimpath")

        let filtered = report.filtered(category: "toolchains")
        XCTAssertTrue(filtered.recommendations.isEmpty)

        let stale = HVFStaleVolumesReport(
            unusedForSeconds: 259_200, unreferencedNamed: 2, staleCount: 1, staleBytes: 4096,
            reusableCacheCount: 1, reusableCacheBytes: 8192, recentCount: 0, recentBytes: 0,
            stale: [
                .init(
                    name: "tel-old", sizeBytes: 4096, sizeCached: true, unusedSeconds: 300_000, useCount: 1,
                    createdAt: "2026-12-10T00:00:00Z", lastActiveAt: "2026-12-10T01:00:00Z",
                    reusableCache: false, labels: ["env": "test"])
            ],
            reusableCaches: [
                .init(
                    name: "cuttle-go-cache", sizeBytes: 8192, sizeCached: true, unusedSeconds: 100, useCount: 12,
                    reusableCache: true, labels: ["cuttle.kind": "cache"])
            ])
        let staleJSON = ControlPlaneJSON.staleVolumes(CacheProto.staleVolumes(stale))
        XCTAssertEqual(staleJSON["stale_count"] as? Int, 1)
        XCTAssertEqual(staleJSON["reusable_cache_count"] as? Int, 1)
        XCTAssertEqual((staleJSON["stale"] as? [[String: Any]])?.first?["name"] as? String, "tel-old")

        let prune = HVFStaleVolumesPruneResult(
            dryRun: true, unusedForSeconds: 259_200, keepCaches: true, pruned: stale.stale,
            reclaimedBytes: 4096, keptReusableCaches: 1, keptReusableBytes: 8192)
        let pruneJSON = ControlPlaneJSON.pruneStaleVolumes(CacheProto.pruneStaleVolumes(prune))
        XCTAssertEqual(pruneJSON["dry_run"] as? Bool, true)
        XCTAssertEqual(pruneJSON["reclaimed_bytes"] as? Int64, 4096)
    }

    func testCachePolicyProtoRoundTripsServiceTmpfsAndSealedGo() throws {
        let digest = "docker.io/library/golang@sha256:" + String(repeating: "c", count: 64)
        let policy = HVFMachineCachePolicy(
            goTrimpath: true,
            sealedGo: .init(mode: .modules, toolchains: [digest], configs: ["cgo1", "notrimpath"]),
            ephemeralServiceTmpfsBytes: 12 << 30)
        let proto = CacheProto.policy(policy)
        XCTAssertEqual(proto.ephemeralServiceTmpfsBytes, 12 << 30)
        XCTAssertEqual(proto.sealedGo.mode, "modules")
        XCTAssertEqual(proto.sealedGo.toolchains, [digest])
        let json = ControlPlaneJSON.policy(proto)
        XCTAssertEqual(json["ephemeralServiceTmpfsBytes"] as? UInt64, 12 << 30)
        let sg = json["sealedGo"] as? [String: Any]
        XCTAssertEqual(sg?["mode"] as? String, "modules")
        XCTAssertEqual(sg?["toolchains"] as? [String], [digest])
    }
}
