import Darwin
import Foundation
import MicropodCore
import XCTest

@testable import MicropodMCP

/// The cache and rig tools, driven through the server's JSON-RPC entry
/// point against a fake API daemon that speaks binary Connect.
final class CacheToolsTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        // Short: a Unix socket path must fit in 104 bytes.
        directory = URL(fileURLWithPath: "/tmp/mpmcp-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: directory)
    }

    private var socketPath: String { directory.appendingPathComponent("api.sock").path }

    private func makeServer(tcpPort: Int = 1, socketTimeoutSeconds: Int = 30, longCallSeconds: Int? = nil)
        -> MCPServer
    {
        MCPTestServer.make(
            socketPath: socketPath, tcpPort: tcpPort, socketTimeoutSeconds: socketTimeoutSeconds,
            longCallSeconds: longCallSeconds)
    }

    private func call(_ server: MCPServer, _ tool: String, _ arguments: [String: Any]) async throws
        -> MCPTestServer.ToolReply
    {
        try await MCPTestServer.call(server, tool, arguments)
    }

    private func prunes(_ fake: FakeLocalAPI) throws -> [Micropod_V1_PruneCachesRequest] {
        try fake.requests.filter { $0.rpc == "PruneCaches" }.map { try $0.message(Micropod_V1_PruneCachesRequest.self) }
    }

    private func policyWrites(_ fake: FakeLocalAPI) throws -> [Micropod_V1_SetCachePolicyRequest] {
        try fake.requests.filter { $0.rpc == "SetCachePolicy" }
            .map { try $0.message(Micropod_V1_SetCachePolicyRequest.self) }
    }

    // MARK: engine_stats

    func testEngineStatsIsOneRigServiceCallWithTheQuery() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        fake.respond { request in
            switch request.rpc {
            case "ListEngineContainerStats":
                return FakeLocalAPI.unary(
                    Micropod_V1_EngineContainerStatsList.with {
                        $0.schema = "micropod.stats.v1"
                        $0.containers = [
                            .with {
                                $0.id = "abc"
                                $0.name = "burn"
                                $0.latest = .with { $0.cpuCores = 1.5 }
                            }
                        ]
                    })
            case "GetEngineContainerStats":
                return FakeLocalAPI.unary(
                    Micropod_V1_EngineContainerStatsReply.with { $0.container = .with { $0.name = "burn" } })
            case "GetEngineMachineStats":
                return FakeLocalAPI.unary(
                    Micropod_V1_EngineMachineStatsReply.with { $0.machine = .with { $0.cpus = 6 } })
            default:
                return FakeLocalAPI.unary(
                    Micropod_V1_EngineFamilyStatsList.with { $0.families = [.with { $0.name = "run-1" }] })
            }
        }
        let server = makeServer()
        var reply = try await call(
            server, "engine_stats",
            ["since": "10m", "step": 30, "fields": ["cpu_cores", "mem_bytes"], "state": "running"])
        XCTAssertFalse(reply.isError, reply.text)
        XCTAssertTrue(reply.text.contains(#""cpu_cores":1.5"#), "the engine's own field names: \(reply.text)")
        reply = try await call(server, "engine_stats", ["id": "burn"])
        XCTAssertTrue(reply.text.contains(#""name":"burn""#), reply.text)
        reply = try await call(server, "engine_stats", ["view": "machine"])
        XCTAssertTrue(reply.text.contains(#""cpus":6"#), reply.text)
        reply = try await call(server, "engine_stats", ["view": "families", "family": "run-1"])
        XCTAssertTrue(reply.text.contains("run-1"), reply.text)
        reply = try await call(server, "engine_stats", ["view": "container"])
        XCTAssertTrue(reply.isError, "a container view names one")

        XCTAssertEqual(
            fake.requests.map(\.rpc),
            ["ListEngineContainerStats", "GetEngineContainerStats", "GetEngineMachineStats", "ListEngineFamilyStats"])
        let list = try fake.requests[0].message(Micropod_V1_EngineStatsQuery.self)
        XCTAssertEqual(list.sinceSeconds, 600)
        XCTAssertEqual(list.stepSeconds, 30)
        XCTAssertEqual(list.fields, ["cpu_cores", "mem_bytes"])
        XCTAssertEqual(list.state, "running")
        XCTAssertEqual(try fake.requests[1].message(Micropod_V1_GetEngineContainerStatsRequest.self).id, "burn")
        XCTAssertEqual(try fake.requests[3].message(Micropod_V1_EngineStatsQuery.self).family, "run-1")
    }

    // MARK: cache_prune

    func testPruneIsADryRunUnlessApplyIsTrue() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        let calls: [[String: Any]] = [["dry_run": true], [:], ["dry_run": "true"], ["apply": false]]
        for arguments in calls {
            let reply = try await call(server, "cache_prune", arguments)
            XCTAssertFalse(reply.isError, "\(arguments): \(reply.text)")
        }
        XCTAssertEqual(
            fake.requests.map(\.path), Array(repeating: "/api/micropod.v1.CacheService/PruneCaches", count: 4))
        for (request, arguments) in zip(try prunes(fake), calls) {
            XCTAssertFalse(request.apply, "\(arguments): apply false is the dry run")
            XCTAssertFalse(request.hasMaxBytes, "\(arguments)")
            XCTAssertEqual(request.reason, "mcp")
        }
    }

    func testPruneApplyCarriesTypedSelectors() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        var reply = try await call(server, "cache_prune", ["apply": true, "max_bytes": 1000])
        XCTAssertFalse(reply.isError, reply.text)
        reply = try await call(
            server, "cache_prune",
            [
                "apply": "yes", "max_bytes": "20g", "older_than_secs": "14d", "scope": "proj", "tool": "go",
                "partial_go_build": false,
            ])
        XCTAssertFalse(reply.isError, reply.text)
        reply = try await call(server, "cache_prune", ["apply": true, "all": true])
        XCTAssertFalse(reply.isError, reply.text)

        let requests = try prunes(fake)
        guard requests.count == 3 else { return XCTFail("\(requests.count) requests, want 3") }
        XCTAssertTrue(requests[0].apply)
        XCTAssertEqual(requests[0].maxBytes, 1000)
        XCTAssertTrue(requests[1].apply)
        XCTAssertEqual(requests[1].maxBytes, 20 << 30)
        XCTAssertEqual(requests[1].olderThanSecs, 14 * 86400)
        XCTAssertEqual(requests[1].scope, "proj")
        XCTAssertEqual(requests[1].tool, "go")
        XCTAssertTrue(requests[1].hasPartialGoBuild)
        XCTAssertFalse(requests[1].partialGoBuild)
        XCTAssertTrue(requests[2].apply)
        XCTAssertTrue(requests[2].all)
    }

    func testPruneRefusesAmbiguousOrMistypedCallsBeforeAnyRequest() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        let refused: [([String: Any], String)] = [
            (["apply": true], "pass all: true to confirm"),
            (["apply": true, "partial_go_build": true], "pass all: true to confirm"),
            (["dry_run": false], "pass apply: true to evict"),
            (["dry_run": true, "apply": true], "contradict"),
            (["dry_run": "maybe"], "dry_run must be a boolean"),
            (["apply": 1], "apply must be a boolean"),
            (["max_bytes": true], "max_bytes must be a size"),
            (["max_bytes": 0, "apply": true], "max_bytes must be positive"),
            (["older_than_secs": "fortnight"], "older_than_secs must be a duration"),
            (["dryrun": false], "unknown argument 'dryrun'"),
        ]
        for (arguments, expected) in refused {
            let reply = try await call(server, "cache_prune", arguments)
            XCTAssertTrue(reply.isError, "\(arguments)")
            XCTAssertTrue(reply.text.contains(expected), "\(arguments): \(reply.text)")
        }
        XCTAssertEqual(fake.requests.count, 0, "a refused call sends nothing")
    }

    // MARK: cache_policy_set

    func testPolicySetSendsOnlyTheNamedSettingsAsTheirTypes() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        var reply = try await call(server, "cache_policy_set", ["shared_l0": true])
        XCTAssertFalse(reply.isError, reply.text)
        reply = try await call(
            server, "cache_policy_set",
            [
                "shared_l0": "false", "max_bytes": "50g", "max_age_days": "14", "go_proxy": "off",
                "npm_registry": "http://10.43.0.1:5555/npm", "default_scope": "none", "mode": "auto",
            ])
        XCTAssertFalse(reply.isError, reply.text)

        let requests = try policyWrites(fake)
        guard requests.count == 2 else { return XCTFail("\(requests.count) writes, want 2") }
        XCTAssertEqual(try requests[0].jsonString(), #"{"sharedL0":true}"#, "only the setting named")
        let second = requests[1]
        XCTAssertFalse(second.sharedL0)
        XCTAssertTrue(second.hasSharedL0)
        XCTAssertEqual(second.maxBytes, 50 << 30)
        XCTAssertEqual(second.maxAgeDays, 14)
        XCTAssertEqual(second.goProxy, "", "off clears the proxy")
        XCTAssertTrue(second.hasGoProxy)
        XCTAssertEqual(second.npmRegistry, "http://10.43.0.1:5555/npm")
        XCTAssertEqual(second.defaultScope, "", "none: only containers naming a scope")
        XCTAssertTrue(second.hasDefaultScope)
        XCTAssertEqual(second.mode, "auto")
    }

    func testPolicySetSendsTheDockerSocketPolicy() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        let reply = try await call(server, "cache_policy_set", ["docker_socket": "any"])
        XCTAssertFalse(reply.isError, reply.text)
        let requests = try policyWrites(fake)
        XCTAssertEqual(requests.count, 1)
        XCTAssertEqual(try requests.first?.jsonString(), #"{"dockerSocket":"any"}"#)
    }

    func testPolicySetSendsTheImageNames() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        let reply = try await call(server, "cache_policy_set", ["image_names": "family"])
        XCTAssertFalse(reply.isError, reply.text)
        let requests = try policyWrites(fake)
        XCTAssertEqual(requests.count, 1)
        XCTAssertEqual(try requests.first?.jsonString(), #"{"imageNames":"family"}"#)

        let refused = try await call(server, "cache_policy_set", ["image_names": "own"])
        XCTAssertTrue(refused.isError, refused.text)
        XCTAssertEqual(try policyWrites(fake).count, 1, "a value outside the choices sends nothing")
    }

    func testPolicySetSendsTheDefaultTrustTier() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        let reply = try await call(
            server, "cache_policy_set", ["default_trust": "untrusted", "proxy_untrusted": false])
        XCTAssertFalse(reply.isError, reply.text)
        let requests = try policyWrites(fake)
        XCTAssertEqual(requests.count, 1)
        guard let body = requests.first else { return }
        XCTAssertEqual(body.defaultTrust, "untrusted")
        XCTAssertTrue(body.hasProxyUntrusted)
        XCTAssertFalse(body.proxyUntrusted)
        XCTAssertEqual(try body.jsonString(), #"{"defaultTrust":"untrusted","proxyUntrusted":false}"#)
    }

    /// `""` for a URL or the default scope is the earlier clear, not an
    /// omission: it is sent, alone or beside another setting.
    func testPolicySetSendsAnEmptyURLAsAClear() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        var reply = try await call(server, "cache_policy_set", ["go_proxy": "", "shared_l0": true])
        XCTAssertFalse(reply.isError, reply.text)
        reply = try await call(server, "cache_policy_set", ["npm_registry": ""])
        XCTAssertFalse(reply.isError, reply.text)
        reply = try await call(server, "cache_policy_set", ["default_scope": "", "go_proxy": NSNull()])
        XCTAssertFalse(reply.isError, reply.text)
        let bodies = try policyWrites(fake)
        guard bodies.count == 3 else { return XCTFail("\(bodies.count) requests, want 3") }
        XCTAssertTrue(bodies[0].hasGoProxy)
        XCTAssertEqual(bodies[0].goProxy, "")
        XCTAssertTrue(bodies[0].sharedL0)
        XCTAssertEqual(try bodies[1].jsonString(), #"{"npmRegistry":""}"#)
        XCTAssertEqual(try bodies[2].jsonString(), #"{"defaultScope":""}"#, "null still means omitted")
    }

    func testPolicySetNeverTurnsAnOmittedOrMistypedSettingIntoAWrite() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        let refused: [([String: Any], String)] = [
            ([:], "nothing was written"),
            (["shared_l0": ""], "nothing was written"),
            (["shared_l0": "maybe"], "shared_l0 must be a boolean"),
            (["shared_l0": 1], "shared_l0 must be a boolean"),
            (["shared_LO": true], "unknown argument 'shared_LO'"),
            (["mode": "bogus"], "Unknown mode 'bogus'"),
            (["max_bytes": "plenty"], "max_bytes must be a size"),
            (["max_age_days": 1.5], "max_age_days must be an integer"),
        ]
        for (arguments, expected) in refused {
            let reply = try await call(server, "cache_policy_set", arguments)
            XCTAssertTrue(reply.isError, "\(arguments)")
            XCTAssertTrue(reply.text.contains(expected), "\(arguments): \(reply.text)")
        }
        XCTAssertEqual(fake.requests.count, 0)
    }

    // MARK: ids and queries

    func testExplainRefusesIdsThatWouldRewriteTheRequestLine() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        for id in ["a b", "a?b", "a#b", "a\u{1}b", "a\r\nX-Evil: 1", "a/b", "../../v1/caches/prune", "..", "a\\b"] {
            let reply = try await call(server, "cache_explain", ["id": id])
            XCTAssertTrue(reply.isError, id)
            XCTAssertTrue(reply.text.contains("is not a valid id"), "\(id): \(reply.text)")
        }
        let missing = try await call(server, "cache_explain", [:])
        XCTAssertEqual(missing.text, "cache_explain requires id")
        XCTAssertEqual(fake.requests.count, 0)

        for id in ["web-1", "my.box_2", "0123abcdef"] {
            let reply = try await call(server, "cache_explain", ["id": id])
            XCTAssertFalse(reply.isError, reply.text)
        }
        XCTAssertEqual(
            try fake.requests.map { try $0.message(Micropod_V1_ContainerRef.self).id },
            ["web-1", "my.box_2", "0123abcdef"])
        XCTAssertEqual(try LocalAPI.pathSegment("ü:x", name: "id"), "%C3%BC%3Ax", "anything else is encoded")
    }

    func testDedupeBucketsAreATypedBoundedInteger() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        for bad: Any in [300, 0, "many", true] {
            let reply = try await call(server, "cache_dedupe", ["buckets": bad])
            XCTAssertTrue(reply.isError, "\(bad)")
        }
        _ = try await call(server, "cache_dedupe", ["buckets": "32"])
        _ = try await call(server, "cache_dedupe", [:])
        XCTAssertEqual(
            try fake.requests.map { try $0.message(Micropod_V1_SampleCacheDedupeRequest.self).buckets }, [32, 16])
    }

    // MARK: update_hvf_rollback

    func testRollbackSendsForceOnlyWhenAskedAndReportsADeferralAsAnError() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let server = makeServer()
        var reply = try await call(server, "update_hvf_rollback", [:])
        XCTAssertFalse(reply.isError, reply.text)
        reply = try await call(server, "update_hvf_rollback", ["force": true])
        XCTAssertFalse(reply.isError, reply.text)
        reply = try await call(server, "update_hvf_rollback", ["force": "maybe"])
        XCTAssertTrue(reply.isError, reply.text)
        XCTAssertEqual(
            try fake.requests.map { try $0.message(Micropod_V1_HVFUpdateRequest.self).force }, [false, true])

        // The daemon answers a deferral with failed_precondition and its detail.
        fake.respond { _ in
            .error(status: 400, code: "failed_precondition", message: "deferred: 2 running container(s)")
        }
        reply = try await call(server, "update_hvf_rollback", [:])
        XCTAssertTrue(reply.isError, "a deferred rollback changed nothing: \(reply.text)")
        XCTAssertEqual(reply.text, "deferred: 2 running container(s)")
    }

    // MARK: Transport

    /// Nothing is resent, so a call whose route replies only when the work
    /// is done waits the long deadline; ordinary calls keep the short one.
    func testLongCallsWaitForASlowReplyAndShortOnesDoNot() async throws {
        // The reply comes 4 s late: well past the 1 s short deadline however
        // late load fires it, and well inside the 30 s long one.
        let fake = try FakeLocalAPI(unixSocket: socketPath, behavior: .respondAfter(seconds: 4))
        let tcp = try FakeLocalAPI(tcpLoopback: .respond)
        defer {
            fake.stop()
            tcp.stop()
        }
        let server = makeServer(tcpPort: tcp.port, socketTimeoutSeconds: 1, longCallSeconds: 30)
        let pruned = try await call(server, "cache_prune", ["dry_run": true])
        XCTAssertFalse(pruned.isError, pruned.text)
        let policy = try await call(server, "cache_policy", [:])
        XCTAssertTrue(policy.isError, "a 4 s reply to a 1 s call: \(policy.text)")
        XCTAssertTrue(policy.text.contains("It was not resent"), policy.text)
        // Recorded once the fake's thread has read it. A failure bound.
        let deadline = ContinuousClock.now.advanced(by: .seconds(30))
        while fake.requests.count < 2, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(10))
        }
        XCTAssertEqual(fake.requests.map(\.rpc), ["PruneCaches", "GetCachePolicy"])
        XCTAssertEqual(tcp.requests.count, 0)
    }

    /// A daemon that took the request and then went quiet may be applying
    /// it: the server must report that, not resend over TCP.
    func testMutationsAreSentOnceWhenTheSocketTakesThemAndNeverAnswers() async throws {
        let socket = try FakeLocalAPI(unixSocket: socketPath, behavior: .stall)
        let tcp = try FakeLocalAPI(tcpLoopback: .respond)
        defer {
            socket.stop()
            tcp.stop()
        }
        let server = makeServer(tcpPort: tcp.port, socketTimeoutSeconds: 1)
        let mutations: [(String, [String: Any])] = [
            ("cache_prune", ["apply": true, "all": true]),
            ("cache_policy_set", ["shared_l0": true]),
            ("runtime_mode", ["mode": "sandbox"]),
            ("update_hvf_rollback", [:]),
            ("exec", ["id": "web-1", "command": "echo once >> /out/x"]),
        ]
        for (index, (tool, arguments)) in mutations.enumerated() {
            let reply = try await call(server, tool, arguments)
            XCTAssertTrue(reply.isError, "\(tool): \(reply.text)")
            XCTAssertTrue(reply.text.contains("It was not resent"), "\(tool): \(reply.text)")
            // The fake records a request once its thread has read it, which
            // load can delay past the 1 s timeout. A failure bound: ends as
            // soon as it is recorded.
            let deadline = ContinuousClock.now.advanced(by: .seconds(30))
            while socket.requests.count < index + 1, ContinuousClock.now < deadline {
                try await Task.sleep(for: .milliseconds(10))
            }
            XCTAssertEqual(socket.requests.count, index + 1, "\(tool) reached the socket exactly once")
            XCTAssertEqual(tcp.requests.count, 0, "\(tool) was replayed over TCP")
        }
        XCTAssertEqual(
            socket.requests.map(\.rpc), ["PruneCaches", "SetCachePolicy", "SetRigMode", "RollbackHVFUpdate", "Exec"])
    }

    /// A socket nobody listens on refused the connection before a byte
    /// was written, so loopback TCP may carry the request — once.
    func testLoopbackTCPCarriesARequestTheSocketRefused() async throws {
        // A stale socket file: bound, never listened on, then closed.
        let stale = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        var address = try RuntimeUnixSocket.address(socketPath)
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(stale, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        XCTAssertEqual(bound, 0)
        Darwin.close(stale)
        XCTAssertTrue(FileManager.default.fileExists(atPath: socketPath))

        let tcp = try FakeLocalAPI(tcpLoopback: .respond)
        defer { tcp.stop() }
        let server = makeServer(tcpPort: tcp.port, socketTimeoutSeconds: 1)
        let reply = try await call(server, "cache_prune", ["apply": true, "scope": "proj"])
        XCTAssertFalse(reply.isError, reply.text)
        XCTAssertEqual(tcp.requests.count, 1)
        XCTAssertEqual(tcp.requests.first?.contentType, "application/proto")
        XCTAssertEqual(try tcp.requests.first?.message(Micropod_V1_PruneCachesRequest.self).scope, "proj")
    }
}

/// The eviction surface of the cache tools: cache_pressure, cache_explain of
/// a scope/unit, cache_prune's targets and live trim, and cache_policy_set's
/// eviction settings (merged over machine.json's, since SetCachePolicy
/// replaces the whole object).
final class CacheEvictionToolsTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        directory = URL(fileURLWithPath: "/tmp/mpmcp-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: directory)
    }

    private var socketPath: String { directory.appendingPathComponent("api.sock").path }

    func testPressureExplainPruneAndEvictionPolicy() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        fake.respond { request in
            switch request.rpc {
            case "GetCachePressure":
                return FakeLocalAPI.unary(
                    Micropod_V1_CachePressure.with {
                        $0.state = "critical"
                        $0.stuck = false
                        $0.reclaimableBytes = 60 << 30
                        $0.pinnedByReason = ["in-use-recent": 8 << 30]
                        $0.pinned = [
                            .with {
                                $0.scope = "ci"
                                $0.unit = "gobuild"
                                $0.bytes = 8 << 30
                                $0.reason = "in-use"
                                $0.holders = .with {
                                    $0.total = 4
                                    $0.containers = 3
                                    $0.views = 3
                                    $0.foreign = 1
                                }
                                $0.containers = [
                                    .with {
                                        $0.id = "0123456789ab"
                                        $0.name = "runner-7"
                                        $0.createdUnix = 1_796_000_000
                                        $0.owner = "gha-runner-7"
                                    }
                                ]
                            }
                        ]
                    })
            case "ExplainCacheUnit":
                return FakeLocalAPI.unary(
                    Micropod_V1_CacheUnitExplain.with {
                        $0.evictable = "live-trim"
                        $0.liveTrimGate = .with { $0.ok = true }
                    })
            case "TrimCaches":
                return FakeLocalAPI.unary(
                    Micropod_V1_PruneCachesResponse.with {
                        $0.liveTrimmedBytes = 1
                        $0.targetReached = true
                    })
            case "GetCachePolicy":
                return FakeLocalAPI.unary(
                    Micropod_V1_CachePolicy.with {
                        $0.eviction = .with {
                            $0.lowWaterPct = 80
                            $0.scopes = ["ci": .with { $0.priority = -5 }]
                        }
                    })
            default:
                return FakeLocalAPI.unary(Micropod_V1_SetCachePolicyResponse())
            }
        }
        let server = MCPTestServer.make(
            socketPath: socketPath, tcpPort: 1, socketTimeoutSeconds: 30, longCallSeconds: nil)

        var reply = try await MCPTestServer.call(server, "cache_pressure", ["measure": true])
        XCTAssertFalse(reply.isError, reply.text)
        XCTAssertTrue(reply.text.contains(#""state":"critical""#), reply.text)
        XCTAssertTrue(reply.text.contains(#""in-use-recent":8589934592"#), reply.text)
        // pinned-holders, as REST answers it.
        let answer = try XCTUnwrap(
            try JSONSerialization.jsonObject(with: Data(reply.text.utf8)) as? [String: Any])
        let pinned = try XCTUnwrap((answer["pinned"] as? [[String: Any]])?.first)
        XCTAssertEqual((pinned["holders"] as? [String: Any])?["total"] as? Int, 4)
        XCTAssertEqual((pinned["holders"] as? [String: Any])?["foreign"] as? Int, 1)
        XCTAssertEqual((pinned["containers"] as? [[String: Any]])?.first?["owner"] as? String, "gha-runner-7")
        XCTAssertTrue(try fake.requests.last!.message(Micropod_V1_GetCachePressureRequest.self).measure)

        XCTAssertNil(CacheTools.unitReference("a/b"), "not a cache kind: a container id, refused as such")
        XCTAssertNil(CacheTools.unitReference("../gobuild"))
        XCTAssertNil(CacheTools.unitReference("ci/pip.x1"))
        XCTAssertEqual(CacheTools.unitReference("ci/pip.u1000")?.1, "pip.u1000")
        reply = try await MCPTestServer.call(server, "cache_explain", ["id": "ci/gobuild"])
        XCTAssertTrue(reply.text.contains(#""evictable":"live-trim""#), reply.text)
        let explain = try fake.requests.last!.message(Micropod_V1_ExplainCacheUnitRequest.self)
        XCTAssertEqual(explain.scope, "ci")
        XCTAssertEqual(explain.unit, "gobuild")

        reply = try await MCPTestServer.call(
            server, "cache_trim", ["apply": true, "target_free_bytes": "12g", "live": false, "unit": "gobuild"])
        XCTAssertFalse(reply.isError, reply.text)
        XCTAssertTrue(reply.text.contains(#""targetReached":true"#), reply.text)
        let trim = try fake.requests.last!.message(Micropod_V1_TrimCachesRequest.self)
        XCTAssertEqual(trim.targetFreeBytes, 12 << 30)
        XCTAssertFalse(trim.live)
        XCTAssertTrue(trim.hasLive)
        XCTAssertEqual(trim.unit, "gobuild")
        XCTAssertTrue(trim.apply)
        // live true is never sent: a request cannot turn live trim on.
        reply = try await MCPTestServer.call(server, "cache_trim", ["max_bytes": "20g", "live": true])
        XCTAssertFalse(try fake.requests.last!.message(Micropod_V1_TrimCachesRequest.self).hasLive)
        reply = try await MCPTestServer.call(server, "cache_trim", ["unit": "gobuild"])
        XCTAssertTrue(reply.isError && reply.text.contains("name a target"), reply.text)
        XCTAssertTrue(fake.requests.allSatisfy { $0.rpc != "PruneCaches" }, "a trim never becomes a prune")

        reply = try await MCPTestServer.call(
            server, "cache_policy_set",
            [
                "unit_cap": "40%", "live_trim_idle_seconds": "8h", "protected_scopes": ["main", "release-*"],
                "scope_caps": ["big=10g"], "tool_live_trim": ["gobuild=off"], "eviction_defaults": ["low_water_pct"],
            ])
        XCTAssertFalse(reply.isError, reply.text)
        let written = try XCTUnwrap(fake.requests.last { $0.rpc == "SetCachePolicy" })
        let write = try written.message(Micropod_V1_SetCachePolicyRequest.self)
        let e = write.eviction
        XCTAssertEqual(e.unitCapPct, 40)
        XCTAssertFalse(e.hasUnitCapBytes)
        XCTAssertEqual(e.liveTrimIdleSeconds, 8 * 3600)
        XCTAssertEqual(e.protectedScopes, ["main", "release-*"])
        XCTAssertEqual(e.scopes["big"]?.capBytes, 10 << 30)
        XCTAssertEqual(e.scopes["ci"]?.priority, -5, "machine.json's own override is sent back")
        XCTAssertFalse(e.hasLowWaterPct, "eviction_defaults restored it")
        XCTAssertEqual(e.tools["gobuild"]?.liveTrim, false)
        XCTAssertFalse(write.hasMaxBytes, "only eviction was named")

        reply = try await MCPTestServer.call(server, "cache_policy_set", ["unit_cap": "lots"])
        XCTAssertTrue(reply.isError)
        XCTAssertTrue(reply.text.contains("unit_cap wants a share such as 50%"), reply.text)
        reply = try await MCPTestServer.call(server, "cache_policy_set", ["eviction_defaults": ["nope"]])
        XCTAssertTrue(reply.text.contains("not an eviction setting"), reply.text)
    }

    /// An API daemon that predates TrimCaches answers unimplemented: the
    /// tool fails, and nothing is pruned in its place.
    func testATrimAgainstAnOlderDaemonFailsAndPrunesNothing() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        fake.respond { request in
            request.rpc == "TrimCaches"
                ? .error(status: 404, code: "unimplemented", message: "no such procedure")
                : FakeLocalAPI.unary(Micropod_V1_PruneCachesResponse())
        }
        let server = MCPTestServer.make(
            socketPath: socketPath, tcpPort: 1, socketTimeoutSeconds: 30, longCallSeconds: nil)
        let reply = try await MCPTestServer.call(
            server, "cache_trim", ["apply": true, "target_free_bytes": "12g", "unit": "gobuild"])
        XCTAssertTrue(reply.isError, reply.text)
        XCTAssertEqual(fake.requests.map(\.rpc), ["TrimCaches"])
    }

    /// cache_reclaim sends the disks and the budget it was given, answers the
    /// engine's per-disk report, and refuses a budget that is not positive
    /// before sending anything.
    func testReclaimSendsTheDisksAndTheBudget() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        fake.respond { _ in
            FakeLocalAPI.unary(
                Micropod_V1_ReclaimCacheDisksResponse.with {
                    $0.discardedBytes = 3 << 30
                    $0.disks = [
                        .with {
                            $0.disk = "cache"
                            $0.path = "/var/lib/micropod/caches"
                            $0.discardedBytes = 3 << 30
                            $0.ranges = 95
                            $0.durationMs = 3400
                            $0.complete = true
                        }
                    ]
                })
        }
        let server = MCPTestServer.make(
            socketPath: socketPath, tcpPort: 1, socketTimeoutSeconds: 30, longCallSeconds: nil)

        var reply = try await MCPTestServer.call(server, "cache_reclaim", ["system": true, "budget_seconds": "90s"])
        XCTAssertFalse(reply.isError, reply.text)
        XCTAssertTrue(reply.text.contains(#""discardedBytes":3221225472"#), reply.text)
        XCTAssertTrue(reply.text.contains(#""complete":true"#), reply.text)
        var sent = try fake.requests.last!.message(Micropod_V1_ReclaimCacheDisksRequest.self)
        XCTAssertEqual(fake.requests.last?.rpc, "ReclaimCacheDisks")
        XCTAssertTrue(sent.system)
        XCTAssertEqual(sent.budgetSeconds, 90)

        reply = try await MCPTestServer.call(server, "cache_reclaim", [:])
        XCTAssertFalse(reply.isError, reply.text)
        sent = try fake.requests.last!.message(Micropod_V1_ReclaimCacheDisksRequest.self)
        XCTAssertFalse(sent.hasSystem, "the cache disk alone")
        XCTAssertFalse(sent.hasBudgetSeconds, "the policy's pass budget")

        reply = try await MCPTestServer.call(server, "cache_reclaim", ["budget_seconds": 0])
        XCTAssertTrue(reply.isError && reply.text.contains("budget_seconds must be positive"), reply.text)
        XCTAssertEqual(fake.requests.count, 2, "nothing was sent")
    }

    /// An engine without the cache-reclaim feature (the daemon refuses with
    /// failed_precondition, sending it nothing) or a daemon that predates
    /// ReclaimCacheDisks: the tool fails and says why.
    func testAReclaimTheEngineOrDaemonCannotTakeFails() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let refusal =
            "failedPrecondition: the running engine predates cache reclaims (it names no `cache-reclaim` feature); "
            + "nothing was sent"
        fake.respond { _ in .error(status: 412, code: "failed_precondition", message: refusal) }
        let server = MCPTestServer.make(
            socketPath: socketPath, tcpPort: 1, socketTimeoutSeconds: 30, longCallSeconds: nil)
        var reply = try await MCPTestServer.call(server, "cache_reclaim", ["system": true])
        XCTAssertTrue(reply.isError, reply.text)
        XCTAssertTrue(reply.text.contains("cache-reclaim") && reply.text.contains("nothing was sent"), reply.text)

        fake.respond { _ in .error(status: 404, code: "unimplemented", message: "no such procedure") }
        reply = try await MCPTestServer.call(server, "cache_reclaim", [:])
        XCTAssertTrue(reply.isError, reply.text)
        XCTAssertEqual(fake.requests.map(\.rpc), ["ReclaimCacheDisks", "ReclaimCacheDisks"])
    }

    // MARK: cache_recommendations, volume_stale, volume_prune_stale, policy parity

    func testCacheRecommendationsCallsRPCAndForwardsFilters() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        fake.respond { _ in
            FakeLocalAPI.unary(
                Micropod_V1_CacheRecommendations.with {
                    $0.generatedAt = "2026-12-17T06:00:00Z"
                    $0.score = 84
                    $0.activeAccelerators = [
                        .with {
                            $0.id = "sealed-go"
                            $0.title = "Sealed Go build store"
                            $0.status = "active"
                            $0.detail = "modules mode · 2 toolchains"
                        }
                    ]
                    $0.recommendations = [
                        .with {
                            $0.id = "align-go-versions"
                            $0.category = "toolchains"
                            $0.impact = "high"
                            $0.title = "Consolidate Go toolchain versions"
                            $0.summary = "2 Go tags in use."
                            $0.current = "1.27.4, 1.27.5"
                            $0.recommended = "Pin 1.27.5"
                            $0.evidence = ["2 tags"]
                            $0.command = "micropod cache policy --sealed-go-add golang@sha256:aaa"
                            $0.affected = ["golang:1.27.4"]
                        }
                    ]
                    $0.versionGroups = [
                        .with {
                            $0.ecosystem = "go"
                            $0.dominantVersion = "1.27.5"
                            $0.fragmented = true
                            $0.versions = [
                                .with {
                                    $0.version = "1.27.5"
                                    $0.count = 4
                                    $0.images = ["golang:1.27.5"]
                                }
                            ]
                        }
                    ]
                })
        }
        let server = MCPTestServer.make(
            socketPath: socketPath, tcpPort: 1, socketTimeoutSeconds: 30, longCallSeconds: nil)
        let reply = try await MCPTestServer.call(
            server, "cache_recommendations", ["category": "toolchains", "impact": "high"])
        XCTAssertFalse(reply.isError, reply.text)
        XCTAssertTrue(reply.text.contains(#""score":84"#), reply.text)
        XCTAssertTrue(reply.text.contains(#""id":"align-go-versions""#), reply.text)
        XCTAssertTrue(reply.text.contains(#""dominant_version":"1.27.5""#), reply.text)
        let req = try fake.requests.last!.message(Micropod_V1_GetCacheRecommendationsRequest.self)
        XCTAssertEqual(fake.requests.last?.rpc, "GetCacheRecommendations")
        XCTAssertEqual(req.category, "toolchains")
        XCTAssertEqual(req.impact, "high")
    }

    func testVolumeStaleAndPruneStaleHonorDryRunGuardrails() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        fake.respond { request in
            switch request.rpc {
            case "GetStaleVolumes":
                return FakeLocalAPI.unary(
                    Micropod_V1_StaleVolumesReport.with {
                        $0.unusedForSeconds = 72 * 3600
                        $0.unreferencedNamed = 3
                        $0.staleCount = 1
                        $0.staleBytes = 500_000_000
                        $0.reusableCacheCount = 2
                        $0.reusableCacheBytes = 4_000_000_000
                        $0.stale = [
                            .with {
                                $0.name = "tel-old-fixture"
                                $0.sizeBytes = 500_000_000
                                $0.sizeCached = true
                                $0.unusedSeconds = 100 * 3600
                                $0.reusableCache = false
                            }
                        ]
                    })
            default:
                let req = try! request.message(Micropod_V1_PruneStaleVolumesRequest.self)
                return FakeLocalAPI.unary(
                    Micropod_V1_PruneStaleVolumesResponse.with {
                        $0.dryRun = !req.apply
                        $0.unusedForSeconds = 72 * 3600
                        $0.keepCaches = req.hasKeepCaches ? req.keepCaches : true
                        $0.reclaimedBytes = 500_000_000
                        $0.keptReusableCaches = 2
                        $0.keptReusableBytes = 4_000_000_000
                    })
            }
        }
        let server = MCPTestServer.make(
            socketPath: socketPath, tcpPort: 1, socketTimeoutSeconds: 30, longCallSeconds: nil)

        var reply = try await MCPTestServer.call(server, "volume_stale", ["unused_for": "48h", "measure": true])
        XCTAssertFalse(reply.isError, reply.text)
        XCTAssertTrue(reply.text.contains(#""name":"tel-old-fixture""#), reply.text)
        let staleReq = try fake.requests.last!.message(Micropod_V1_GetStaleVolumesRequest.self)
        XCTAssertEqual(staleReq.unusedFor, "48h")
        XCTAssertTrue(staleReq.measure)

        // Default is dry run.
        reply = try await MCPTestServer.call(server, "volume_prune_stale", [:])
        XCTAssertFalse(reply.isError, reply.text)
        XCTAssertTrue(reply.text.contains(#""dry_run":true"#), reply.text)
        var pruneReq = try fake.requests.last!.message(Micropod_V1_PruneStaleVolumesRequest.self)
        XCTAssertFalse(pruneReq.apply)

        // Contradicting dry_run & apply is refused locally.
        let countBefore = fake.requests.count
        reply = try await MCPTestServer.call(server, "volume_prune_stale", ["apply": true, "dry_run": true])
        XCTAssertTrue(reply.isError, reply.text)
        reply = try await MCPTestServer.call(server, "volume_prune_stale", ["dry_run": false])
        XCTAssertTrue(reply.isError, reply.text)
        XCTAssertEqual(fake.requests.count, countBefore, "invalid calls must not hit daemon")

        // Real apply propagates keep_caches and unused_for.
        reply = try await MCPTestServer.call(
            server, "volume_prune_stale", ["apply": true, "unused_for": "168h", "keep_caches": false])
        XCTAssertFalse(reply.isError, reply.text)
        XCTAssertTrue(reply.text.contains(#""dry_run":false"#), reply.text)
        pruneReq = try fake.requests.last!.message(Micropod_V1_PruneStaleVolumesRequest.self)
        XCTAssertTrue(pruneReq.apply)
        XCTAssertEqual(pruneReq.unusedFor, "168h")
        XCTAssertTrue(pruneReq.hasKeepCaches && !pruneReq.keepCaches)
    }

    func testCachePolicySetSupportsTrimpathServiceTmpfsAndSealedGoMerge() async throws {
        let fake = try FakeLocalAPI(unixSocket: socketPath)
        defer { fake.stop() }
        let existingDigest = "docker.io/library/golang@sha256:" + String(repeating: "a", count: 64)
        let addedDigest = "docker.io/library/golang@sha256:" + String(repeating: "b", count: 64)
        fake.respond { request in
            if request.rpc == "GetCachePolicy" {
                return FakeLocalAPI.unary(
                    Micropod_V1_CachePolicy.with {
                        $0.version = 1
                        $0.mode = "auto"
                        $0.sealedGo = .with {
                            $0.mode = "std"
                            $0.toolchains = [existingDigest]
                        }
                    })
            }
            return FakeLocalAPI.unary(Micropod_V1_SetCachePolicyResponse())
        }
        let server = MCPTestServer.make(
            socketPath: socketPath, tcpPort: 1, socketTimeoutSeconds: 30, longCallSeconds: nil)
        let reply = try await MCPTestServer.call(
            server, "cache_policy_set",
            [
                "go_trimpath": true,
                "ephemeral_service_tmpfs_bytes": "12g",
                "sealed_go_mode": "modules",
                "sealed_go_add": [addedDigest],
            ])
        XCTAssertFalse(reply.isError, reply.text)
        let writes = try fake.requests.filter { $0.rpc == "SetCachePolicy" }
            .map { try $0.message(Micropod_V1_SetCachePolicyRequest.self) }
        XCTAssertEqual(writes.count, 1)
        let write = writes[0]
        XCTAssertTrue(write.hasGoTrimpath && write.goTrimpath)
        XCTAssertEqual(write.ephemeralServiceTmpfsBytes, 12 << 30)
        XCTAssertEqual(write.sealedGo.mode, "modules")
        XCTAssertEqual(write.sealedGo.toolchains, [existingDigest, addedDigest])
    }
}
