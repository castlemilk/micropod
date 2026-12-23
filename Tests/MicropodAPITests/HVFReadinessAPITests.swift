import Darwin
import Foundation
import MicropodCore
import SwiftProtobuf
import XCTest

@testable import MicropodAPI
@testable import MicropodRuntime

/// Ping, GetSystem and WaitContainer against an hvf machine whose guest
/// Docker API is a fake on the machine socket: readiness comes from live
/// state, and a wait costs one guest request per poll.
final class HVFReadinessAPITests: XCTestCase {
    private var root: URL!
    private var held: [HVFFileLock] = []
    private var guest: FakeGuestDockerAPI?

    override func setUp() {
        // Short on purpose: run/docker.sock must fit sockaddr_un.
        root = URL(fileURLWithPath: "/tmp/mphvf-a-\(UUID().uuidString.prefix(8))")
    }

    override func tearDown() {
        guest?.stop()
        for lock in held { lock.release() }
        try? FileManager.default.removeItem(at: root)
    }

    private var layout: HVFMachineLayout { HVFMachineLayout(root: root) }

    private func install() throws {
        let fm = FileManager.default
        try fm.createDirectory(at: layout.tools.appendingPathComponent("runner/bin"), withIntermediateDirectories: true)
        try fm.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
        for url in [
            layout.vmm, layout.kernel, layout.initrd, layout.disk,
            layout.tools.appendingPathComponent("runner/start.sh"),
        ] + HVFMachineLayout.buildkitBundleFiles.map({ layout.tools.appendingPathComponent($0) }) {
            XCTAssertTrue(fm.createFile(atPath: url.path, contents: Data("x".utf8)))
        }
        XCTAssertEqual(chmod(layout.vmm.path, 0o755), 0)
        XCTAssertEqual(chmod(layout.tools.appendingPathComponent("runner/bin/buildkitd").path, 0o755), 0)
        try Data(#"{"cacheApi": 1, "capabilities": ["caches", "buildkit"]}"#.utf8).write(to: layout.toolsManifest)
    }

    /// A supervisor that published `running`, and the fake guest on its socket.
    private func serve(_ route: @escaping FakeGuestDockerAPI.Route) throws -> FakeGuestDockerAPI {
        held.append(try XCTUnwrap(try HVFFileLock.acquire(layout.supervisorLock, wait: .zero)))
        try HVFMachineState(phase: .running, supervisorPID: getpid(), vmmPID: getpid()).save(to: layout.state)
        let guest = try FakeGuestDockerAPI(path: layout.dockerSocket.path, route: route)
        self.guest = guest
        return guest
    }

    private func registry(defaultRuntime: String? = nil) -> EngineRegistry {
        var environment = [
            "MICROPOD_HVF_ROOT": root.path, "DOCKER_HOST": "unix:///nonexistent.sock",
            "MICROPOD_RUNTIMES_CONFIG": root.appendingPathComponent("runtimes.json").path,
            // Placeholder assets: never started on demand here.
            "MICROPOD_HVF_AUTOSTART": "0",
        ]
        environment["MICROPOD_DEFAULT_RUNTIME"] = defaultRuntime
        return EngineRegistry(
            environment: environment,
            sandbox: SandboxEngine(root: FileManager.default.temporaryDirectory.appendingPathComponent("sbx-\(UUID())"))
        )
    }

    private func handlers(
        _ registry: EngineRegistry, helperScans: Tally? = nil, cli: URL? = nil,
        hostComponents: HostComponentCache = HostComponentCache(),
        configure: (inout VersionEnvironment) -> Void = { _ in }
    ) -> APIHandlers {
        let client = ContainerCLIClient(executableURL: cli ?? URL(fileURLWithPath: "/usr/bin/false"))
        var versionEnvironment = VersionEnvironment.live(client: client)
        configure(&versionEnvironment)
        if let helperScans {
            versionEnvironment.helperPrograms = {
                helperScans.add()
                return []
            }
        }
        let services = RuntimeServices(
            kind: .cli, containers: NoAppleContainers(), logs: LogStreamer(client: client),
            stats: StatsSampler(client: client), volumes: VolumeService(client: client), api: nil, health: nil,
            exitCodes: nil
        ).routed(through: registry)
        return APIHandlers(
            client: client, system: SystemService(client: client), images: ImageService(client: client),
            networks: NetworkService(client: client), compose: ComposeService(client: client),
            runtime: RuntimeHolder(initial: services, resolve: { services }, managedSelectionPresent: { false }),
            versionEnvironment: versionEnvironment, hostComponents: hostComponents, engineRegistry: registry)
    }

    private func call<M: Message>(_ api: APIHandlers, _ method: String, _ request: some Message, as type: M.Type)
        async throws -> M
    {
        let response = await api.connectRPC(
            method: method, body: try request.serializedData(), headers: ["content-type": "application/proto"])
        guard case .data(200, "application/proto", let bytes) = response else {
            throw MicropodError.message("unexpected \(method) response: \(String(describing: response))")
        }
        return try M(serializedBytes: bytes)
    }

    private func ping(_ api: APIHandlers) async throws -> Micropod_V1_PingResponse {
        try await call(api, "Ping", Micropod_V1_Empty(), as: Micropod_V1_PingResponse.self)
    }

    // MARK: Readiness

    func testPingAndGetSystemAreRunningOnlyWhileTheGuestAnswers() async throws {
        // A `_ping` answer stands for minutes here: GetSystem's reuse of
        // Ping's must not rest on how far apart a loaded host runs them.
        let freshness = HVFMachineReadiness.freshness.withLock { $0 }
        HVFMachineReadiness.freshness.withLock { $0 = .seconds(600) }
        defer { HVFMachineReadiness.freshness.withLock { $0 = freshness } }
        try install()
        let guest = try serve { _ in (404, Data()) }
        let api = handlers(registry(defaultRuntime: "hvf"))

        let live = try await ping(api)
        XCTAssertEqual(live.status, "running")
        XCTAssertEqual(live.runtimeBackend, "hvf")
        for feature in ["hvf", "rootless", "proto-binary", "caches-v2", "buildkit"] {
            XCTAssertTrue(live.features.contains(feature), "\(feature) in \(live.features)")
        }
        XCTAssertEqual(live.components.first { $0.name == "hvf-machine" }?.state, "running")
        let system = try await call(api, "GetSystem", Micropod_V1_Empty(), as: Micropod_V1_SystemSnapshot.self)
        XCTAssertEqual(system.status.status, "running")
        XCTAssertEqual(guest.requests.map(\.path), ["/_ping"], "GetSystem reused the fresh _ping answer")

        // The guest goes away while the supervisor still says running.
        guest.stop()
        let deadline = ContinuousClock.now + .seconds(30)
        while FileManager.default.fileExists(atPath: layout.dockerSocket.path) {
            guard ContinuousClock.now < deadline else { return XCTFail("the fake guest never closed its socket") }
            try await Task.sleep(for: .milliseconds(10))
        }
        let gone = try await ping(api)
        XCTAssertEqual(gone.status, "not-ready")
        XCTAssertEqual(gone.runtimeBackend, "hvf")
        XCTAssertFalse(gone.features.contains("buildkit"), "\(gone.features)")
        XCTAssertFalse(gone.features.contains("caches-v2"), "\(gone.features)")
        let component = try XCTUnwrap(gone.components.first { $0.name == "hvf-machine" })
        XCTAssertEqual(component.state, "stopped")
        XCTAssertTrue(component.detail.hasPrefix("not-ready: "), component.detail)
    }

    /// A Mac whose default runtime is the engine, with a dedicated Apple
    /// runtime installed beside it that nothing uses (and whose maintenance
    /// may hold Apple's admission gate after a failed authority step): Ping
    /// and GetSystem answer for the engine, never `managed` or `maintenance`,
    /// so a client deciding from the API (a Cuttlefish rig) sees the engine.
    func testAnHVFDefaultAnswersForItselfBesideAnUnusedDedicatedRuntime() async throws {
        try install()
        _ = try serve { _ in (404, Data()) }
        let admission = root.appendingPathComponent("admission")
        let api = handlers(registry(defaultRuntime: "hvf")) { environment in
            environment.role = .connect
            environment.usesDedicatedRuntime = { true }
            environment.runtimeAdmission = { RuntimeAdmission(root: admission) }
            environment.dedicatedRequest = { _, _, _ in throw MicropodError.message("the dedicated API is down") }
        }
        for maintenance in [false, true] {
            let fence = maintenance ? try RuntimeAdmission(root: admission).begin(operation: UUID()) : nil
            defer { withExtendedLifetime(fence) {} }
            let ping = try await ping(api)
            XCTAssertEqual(ping.runtimeBackend, "hvf", "maintenance: \(maintenance)")
            XCTAssertEqual(ping.status, "running", "maintenance: \(maintenance)")
            XCTAssertEqual(ping.defaultRuntime, "hvf")
            XCTAssertEqual(ping.components.first { $0.name == "hvf-machine" }?.state, "running")
            let system = try await call(api, "GetSystem", Micropod_V1_Empty(), as: Micropod_V1_SystemSnapshot.self)
            XCTAssertEqual(system.status.status, "running", "maintenance: \(maintenance)")
        }
    }

    /// The engine's name as the default, with no engine installed, changes
    /// nothing a dedicated-runtime Mac answered: its dedicated runtime still
    /// answers Ping and GetSystem, never the engine's `not-installed`.
    func testAnHVFDefaultThatIsNotInstalledLeavesTheDedicatedRuntimeAnswering() async throws {
        let admission = root.appendingPathComponent("admission")
        let api = handlers(registry(defaultRuntime: "hvf")) { environment in
            environment.role = .connect
            environment.usesDedicatedRuntime = { true }
            environment.runtimeAdmission = { RuntimeAdmission(root: admission) }
            environment.dedicatedRequest = { path, _, _ in
                path.hasSuffix("/Ping")
                    ? Data(#"{"status": "running", "runtimeBackend": "managed", "apiServerVersion": "0.9.9"}"#.utf8)
                    : Data(#"{"status": {"status": "running", "runtimeBackend": "managed"}}"#.utf8)
            }
        }
        let ping = try await ping(api)
        XCTAssertEqual(ping.status, "running")
        XCTAssertEqual(ping.runtimeBackend, "managed", "the dedicated runtime answered")
        XCTAssertNil(ping.components.first { $0.name == "hvf-machine" })
        let system = try await call(api, "GetSystem", Micropod_V1_Empty(), as: Micropod_V1_SystemSnapshot.self)
        XCTAssertEqual(system.status.status, "running")
        XCTAssertEqual(system.status.runtimeBackend, "managed")
    }

    /// The engine answers ahead of Apple's admission gate only on the
    /// desktop account's API, and only once installed: the dedicated
    /// runtime's own API, and an engine that is only a name, answer
    /// `maintenance` first, as they always did.
    func testMaintenanceAnswersFirstOffTheDesktopAPIAndForAnEngineNotInstalled() async throws {
        let admission = root.appendingPathComponent("admission")
        let fence = try RuntimeAdmission(root: admission).begin(operation: UUID())
        defer { withExtendedLifetime(fence) {} }
        func api(_ role: APIServerRole) -> APIHandlers {
            handlers(registry(defaultRuntime: "hvf")) { environment in
                environment.role = role
                environment.usesDedicatedRuntime = { false }
                environment.runtimeAdmission = { RuntimeAdmission(root: admission) }
            }
        }
        let named = try await ping(api(.connect))
        XCTAssertEqual(named.status, "maintenance", "no engine installed")

        try install()
        _ = try serve { _ in (404, Data()) }
        let dedicated = try await ping(api(.dedicated))
        XCTAssertEqual(dedicated.status, "maintenance", "the dedicated runtime's own API")
        let desktop = try await ping(api(.connect))
        XCTAssertEqual(desktop.status, "running")
        XCTAssertEqual(desktop.runtimeBackend, "hvf")
    }

    /// The host components Ping keeps for 2 s never include readiness: with
    /// them warm, the very next Ping after the guest goes away says so.
    /// They are kept for ten minutes here, so a loaded host cannot age them
    /// (and start a new observation) in the middle of the test.
    func testReadinessFlipsOnTheNextPingWhileTheHostComponentsAreKept() async throws {
        try install()
        let guest = try serve { _ in (404, Data()) }
        let scans = Tally()
        let kept = HostComponentCache(maxAge: .seconds(600))
        let api = handlers(registry(defaultRuntime: "hvf"), helperScans: scans, hostComponents: kept)
        for _ in 0..<5 {
            let live = try await ping(api)
            XCTAssertEqual(live.status, "running")
            XCTAssertEqual(live.components.first { $0.name == "hvf-machine" }?.state, "running")
        }
        XCTAssertEqual(scans.value, 1, "the host was observed once")

        guest.stop()
        let deadline = ContinuousClock.now + .seconds(30)
        while FileManager.default.fileExists(atPath: layout.dockerSocket.path) {
            guard ContinuousClock.now < deadline else { return XCTFail("the fake guest never closed its socket") }
            try await Task.sleep(for: .milliseconds(10))
        }
        let gone = try await ping(api)
        XCTAssertEqual(gone.status, "not-ready")
        XCTAssertEqual(gone.components.first { $0.name == "hvf-machine" }?.state, "stopped")
        XCTAssertEqual(scans.value, 1, "the flip came from live readiness, not a new host observation")
        let system = try await call(api, "GetSystem", Micropod_V1_Empty(), as: Micropod_V1_SystemSnapshot.self)
        XCTAssertEqual(system.status.status, "not-ready")
    }

    /// REST `GET /v1/system` always asked Apple's runtime (`container system
    /// status`, and its `launchctl` grandchild): two children per call in
    /// B25. With hvf the default it answers from the machine, like GetSystem.
    func testRESTSystemWithAnHVFDefaultReportsTheMachineWithoutAChild() async throws {
        try install()
        _ = try serve { _ in (404, Data()) }
        let log = root.appendingPathComponent("cli.log")
        let cli = root.appendingPathComponent("bin/container")
        try FileManager.default.createDirectory(at: cli.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data("#!/bin/sh\necho \"$*\" >> \"\(log.path)\"\nexit 1\n".utf8).write(to: cli)
        XCTAssertEqual(chmod(cli.path, 0o755), 0)
        let api = handlers(registry(defaultRuntime: "hvf"), cli: cli)

        let response = await api.handle(
            HTTPRequest(method: .get, path: "/v1/system", query: [:], body: Data(), headers: [:]))
        guard case .json(200, let body) = response else { return XCTFail("unexpected \(response)") }
        XCTAssertEqual(body["status"] as? String, "running")
        XCTAssertEqual(body["runtimeBackend"] as? String, "hvf")
        XCTAssertEqual(body["backend"] as? String, "hvf")
        XCTAssertEqual(body["installRoot"] as? String, root.path)
        let features = try XCTUnwrap(body["features"] as? [String])
        XCTAssertTrue(features.contains("caches-v2"), "\(features)")
        for key in ["cliVersion", "apiServerVersion", "appRoot", "diskUsage"] {
            XCTAssertNotNil(body[key], "the REST keys stay: \(key)")
        }
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: log.path),
            "no `container` child: \((try? String(contentsOf: log, encoding: .utf8)) ?? "")")
    }

    /// `SystemService.GetDiskUsage` (and MCP `df`) must query HVF `/system/df`
    /// when `hvf` is the default runtime rather than failing on a stopped Apple CLI.
    func testGetDiskUsageWithHVFDefaultReadsSystemDFWithoutAppleCLI() async throws {
        try install()
        let dfBody = Data(
            """
            {
              "Images": [
                {"Id": "sha256:a", "RepoTags": ["img:1"], "Size": 2000, "Containers": 1, "Created": 100},
                {"Id": "sha256:b", "RepoTags": ["img:2"], "Size": 3000, "Containers": 0, "Created": 90}
              ],
              "Containers": [
                {"Id": "c1", "State": "running", "SizeRw": 500}
              ],
              "Volumes": [
                {"Name": "v1", "UsageData": {"Size": 4000, "RefCount": 0}}
              ],
              "BuildCache": [
                {"Size": 1000, "InUse": false}
              ]
            }
            """.utf8)
        _ = try serve { req in
            if req.path == "/system/df" { return (200, dfBody) }
            return (404, Data())
        }
        let log = root.appendingPathComponent("cli-df.log")
        let cli = root.appendingPathComponent("bin/container-df")
        try FileManager.default.createDirectory(at: cli.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data("#!/bin/sh\necho \"$*\" >> \"\(log.path)\"\nexit 1\n".utf8).write(to: cli)
        XCTAssertEqual(chmod(cli.path, 0o755), 0)
        let api = handlers(registry(defaultRuntime: "hvf"), cli: cli)

        let usage = try await call(api, "GetDiskUsage", Micropod_V1_Empty(), as: Micropod_V1_DiskUsage.self)
        XCTAssertEqual(usage.images.total, 2)
        XCTAssertEqual(usage.images.active, 1)
        XCTAssertEqual(usage.images.sizeBytes, 5000)
        XCTAssertEqual(usage.images.reclaimableBytes, 3000)
        XCTAssertEqual(usage.containers.total, 1)
        XCTAssertEqual(usage.containers.active, 1)
        XCTAssertEqual(usage.containers.sizeBytes, 500)
        XCTAssertEqual(usage.volumes.total, 1)
        XCTAssertEqual(usage.volumes.reclaimableBytes, 4000)
        XCTAssertEqual(usage.totalReclaimableBytes, 8000)
        XCTAssertFalse(FileManager.default.fileExists(atPath: log.path))
    }

    /// REST `GET /v1/system` is a request any web page can send without a
    /// preflight (`<img src=…/v1/system>`, no Origin): it reports a down
    /// default machine as it is and never starts it. Ping and GetSystem,
    /// Connect POSTs a page cannot send without a preflight, still do.
    func testRESTSystemNeverStartsADownDefaultMachine() async throws {
        try install()
        HVFMachineAutostart.reset()
        defer { HVFMachineAutostart.reset() }
        let registry = EngineRegistry(
            environment: [
                "MICROPOD_HVF_ROOT": root.path, "DOCKER_HOST": "unix:///nonexistent.sock",
                "MICROPOD_RUNTIMES_CONFIG": root.appendingPathComponent("runtimes.json").path,
                "MICROPOD_DEFAULT_RUNTIME": "hvf",
                // Start on demand left on; a start that did happen would
                // run this instead of a supervisor, and fail.
                "MICROPOD_CLI": "/usr/bin/false",
            ],
            sandbox: SandboxEngine(root: FileManager.default.temporaryDirectory.appendingPathComponent("sbx-\(UUID())"))
        )
        let api = handlers(registry)
        for path in ["/v1/system", "/v1/system/anything"] {
            let response = await api.handle(
                HTTPRequest(method: .get, path: path, query: [:], body: Data(), headers: [:]))
            if path == "/v1/system" {
                guard case .json(200, let body) = response else { return XCTFail("unexpected \(response)") }
                XCTAssertEqual(body["status"] as? String, "stopped", "reported as it is")
            } else if case .json(200, _) = response {
                XCTFail("\(path) is not the system status")
            }
        }
        XCTAssertTrue(HVFMachineAutostart.begin(root.path), "no start on demand began")
    }

    func testADefaultHVFMachineThatIsNotInstalledIsNotReported() async throws {
        let api = handlers(registry(defaultRuntime: "hvf"))
        let ping = try await ping(api)
        XCTAssertEqual(ping.status, "not-installed", "never Apple's status under hvf's name")
        XCTAssertEqual(ping.runtimeBackend, "hvf")
        XCTAssertEqual(ping.defaultRuntime, "hvf")
        XCTAssertEqual(ping.components.first { $0.name == "hvf-machine" }?.state, "missing")
    }

    // MARK: WaitContainer

    func testWaitingOnAnHVFContainerMakesOneGuestRequestPerPoll() async throws {
        try install()
        let polls = LockedCounter()
        let guest = try serve { request in
            switch request.path {
            case "/micropod/containers/summary":
                let row = #"{"id": "c0ffee000001", "name": "job", "image": "alpine", "state": "running"}"#
                return (200, Data(#"{"containers": [\#(row)]}"#.utf8))
            case "/containers/job/json":
                // The ownership probe, two polls that see it running, then the exit.
                let exited = polls.increment() > 3
                let state =
                    exited
                    ? #"{"Status": "exited", "Running": false, "ExitCode": 3}"#
                    : #"{"Status": "running", "Running": true, "ExitCode": 0}"#
                return (200, Data(#"{"Id": "c0ffee000001", "Name": "/job", "State": \#(state)}"#.utf8))
            default:
                return (404, Data(#"{"message": "unexpected \#(request.method) \#(request.path)"}"#.utf8))
            }
        }
        let api = handlers(registry())
        let request = Micropod_V1_WaitContainerRequest.with {
            $0.id = "job"
            // A failure bound: the wait returns at the exit it polls for.
            $0.timeoutSeconds = 60
        }
        let wait = try await call(api, "WaitContainer", request, as: Micropod_V1_WaitContainerResponse.self)
        XCTAssertTrue(wait.exited)
        XCTAssertTrue(wait.known, "the guest's exit code is the real one")
        XCTAssertEqual(wait.exitCode, 3)
        XCTAssertEqual(wait.state, "stopped")

        let paths = guest.requests.map(\.path)
        XCTAssertEqual(
            paths.filter { $0 == "/micropod/containers/summary" }.count, 1,
            "listed once, to refuse unknown ids; polls never list: \(paths)")
        // One ownership probe, one inspect per poll (three polls), one exit-code read.
        XCTAssertEqual(paths.filter { $0 == "/containers/job/json" }.count, 5, "\(paths)")
        XCTAssertEqual(paths.count, 6, "\(paths)")
    }

    func testDesktopObserverCoalescesConcurrentProbesWithSingleFlight() async throws {
        let observer = DesktopObserver()
        let probes = LockedCounter()
        var env = VersionEnvironment.live(
            client: ContainerCLIClient(executableURL: URL(fileURLWithPath: "/usr/bin/false")))
        env.desktopReachable = { true }
        env.desktopReport = { _ in
            _ = probes.increment()
            try await Task.sleep(for: .milliseconds(40))
            return ["currentVersion": "0.24.3", "currentSourceRevision": "abc123"]
        }
        let captured = env
        let results = await withTaskGroup(of: DesktopObservation.self) { group in
            for _ in 0..<6 {
                group.addTask { await observer.observe(captured, maxAge: .seconds(2), timeout: 1) }
            }
            var out: [DesktopObservation] = []
            for await obs in group { out.append(obs) }
            return out
        }
        XCTAssertEqual(results.count, 6)
        XCTAssertTrue(results.allSatisfy { $0.app.version == "0.24.3" && $0.app.state == "running" })
        XCTAssertEqual(probes.increment() - 1, 1, "six concurrent desktop probes must coalesce into one IPC call")
    }

    func testReadinessCoalescesConcurrentExpiredGuestPings() async throws {
        try install()
        let guest = try serve { _ in (404, Data()) }
        let client = HVFMachineClient(layout: layout, environment: ["MICROPOD_HVF_AUTOSTART": "0"])
        let results = await withTaskGroup(of: HVFMachineReadiness.self) { group in
            for _ in 0..<6 {
                group.addTask { await client.readiness(pingTimeout: .seconds(10)) }
            }
            var out: [HVFMachineReadiness] = []
            for await r in group { out.append(r) }
            return out
        }
        XCTAssertEqual(results.count, 6)
        XCTAssertTrue(results.allSatisfy(\.isReady))
        XCTAssertEqual(
            guest.requests.map(\.path), ["/_ping"], "six concurrent expired pings must coalesce into one /_ping")
    }

    func testEngineMetricsScrapeCacheCoalescesAndServesStaleWhileRevalidate() async throws {
        let cache = APIHandlers.EngineMetricsScrapeCache(ttl: 0.05, staleTTL: 5.0)
        let fetches = LockedCounter()
        // Six concurrent cold requests coalesce into one fetch.
        let cold = await withTaskGroup(of: String?.self) { group in
            for _ in 0..<6 {
                group.addTask {
                    await cache.getOrFetch {
                        let n = fetches.increment()
                        try? await Task.sleep(for: .milliseconds(30))
                        return "metric_v\(n)"
                    }
                }
            }
            var out: [String?] = []
            for await v in group { out.append(v) }
            return out
        }
        XCTAssertEqual(cold, Array(repeating: "metric_v1", count: 6))
        XCTAssertEqual(fetches.value, 1, "concurrent cold scrapes must single-flight")

        // After fresh TTL expires (within staleTTL), returns cached value immediately and refreshes once in background.
        try await Task.sleep(for: .milliseconds(70))
        let swr = await cache.getOrFetch {
            let n = fetches.increment()
            try? await Task.sleep(for: .milliseconds(20))
            return "metric_v\(n)"
        }
        XCTAssertEqual(swr, "metric_v1", "stale-while-revalidate must serve cached scrape without blocking")
        try await Task.sleep(for: .milliseconds(60))
        let refreshed = await cache.getOrFetch {
            let n = fetches.increment()
            return "metric_v\(n)"
        }
        XCTAssertEqual(refreshed, "metric_v2", "background refresh must publish updated scrape")
        XCTAssertEqual(fetches.value, 2, "fresh post-SWR hit must not trigger another fetch")
    }
}

// MARK: - Fakes

/// No Apple containers: every engine-routed call here belongs to hvf.
private struct NoAppleContainers: ContainerServing {
    private func refuse(_ what: String) -> MicropodError { .message("notFound: no apple container (\(what))") }
    func list() async throws -> [Micropod_V1_Container] { [] }
    func inspect(_ id: String) async throws -> Data { throw refuse(id) }
    func create(_ request: ContainerRunRequest) async throws -> String { throw refuse("create") }
    func run(_ request: ContainerRunRequest) async throws -> String { throw refuse("run") }
    func exec(_ request: ContainerExecRequest) async throws -> String { throw refuse("exec") }
    func start(_ id: String) async throws { throw refuse(id) }
    func stop(_ id: String, timeout: Int) async throws { throw refuse(id) }
    func restart(_ id: String) async throws { throw refuse(id) }
    func stopAll() async throws {}
    func kill(_ id: String, signal: String) async throws { throw refuse(id) }
    func delete(_ id: String, force: Bool) async throws { throw refuse(id) }
    func deleteAll(force: Bool) async throws {}
    func prune() async throws -> String { "" }
    func export(_ id: String, to outputPath: String) async throws { throw refuse(id) }
    func copy(from: String, to: String) async throws { throw refuse(from) }
}

final class LockedCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0

    var value: Int { lock.withLock { count } }

    /// The new count.
    func increment() -> Int {
        lock.withLock {
            count += 1
            return count
        }
    }
}

/// The guest's Docker Engine API on a unix socket: one request per
/// connection, `_ping` answered OK, everything else by `route` with the API
/// version prefix stripped. Every request is recorded.
final class FakeGuestDockerAPI: @unchecked Sendable {
    struct Request: Sendable {
        var method: String
        var path: String
        /// The query string as sent (percent-encoded, without the `?`).
        var query: String = ""
    }

    typealias Route = @Sendable (Request) -> (status: Int, body: Data)

    private let path: String
    private let fd: Int32
    private let route: Route
    private let lock = NSLock()
    private var seen: [Request] = []
    private var stopped = false

    init(path: String, route: @escaping Route) throws {
        self.path = path
        self.route = route
        unlink(path)
        fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw MicropodError.message("socket: \(String(cString: strerror(errno)))") }
        var address = sockaddr_un()
        address.sun_family = sa_family_t(AF_UNIX)
        withUnsafeMutableBytes(of: &address.sun_path) { raw in
            raw.copyBytes(from: path.utf8)
            raw[path.utf8.count] = 0
        }
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                bind(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        guard bound == 0, listen(fd, 16) == 0 else {
            let message = String(cString: strerror(errno))
            close(fd)
            throw MicropodError.message("bind \(path): \(message)")
        }
        Thread.detachNewThread { [self] in serve() }
    }

    var requests: [Request] { lock.withLock { seen } }

    func stop() { lock.withLock { stopped = true } }

    private func serve() {
        defer {
            close(fd)
            unlink(path)
        }
        while !lock.withLock({ stopped }) {
            var poll = pollfd(fd: fd, events: Int16(POLLIN), revents: 0)
            guard Darwin.poll(&poll, 1, 20) > 0 else { continue }
            let client = accept(fd, nil, nil)
            guard client >= 0 else { continue }
            handle(client)
            close(client)
        }
    }

    private func handle(_ client: Int32) {
        var one: Int32 = 1
        setsockopt(client, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
        var data = Data()
        var buffer = [UInt8](repeating: 0, count: 65536)
        let separator = Data("\r\n\r\n".utf8)
        while data.range(of: separator) == nil {
            let n = read(client, &buffer, buffer.count)
            guard n > 0 else { return }
            data.append(contentsOf: buffer[0..<n])
        }
        let head = String(decoding: data[..<data.range(of: separator)!.lowerBound], as: UTF8.self)
        let line = head.split(separator: "\r\n", maxSplits: 1).first?.split(separator: " ") ?? []
        guard line.count >= 2 else { return }
        let components = URLComponents(string: "http://guest" + line[1])
        var path = components?.path ?? ""
        if path.hasPrefix("/v1.") { path = String(path.drop { $0 != "/" }.dropFirst().drop { $0 != "/" }) }
        let request = Request(method: String(line[0]), path: path, query: components?.percentEncodedQuery ?? "")
        lock.withLock { seen.append(request) }
        let (status, body) = path == "/_ping" ? (200, Data("OK".utf8)) : route(request)
        let response =
            Data(
                "HTTP/1.1 \(status) Fake\r\nContent-Type: application/json\r\nContent-Length: \(body.count)\r\n\r\n"
                    .utf8)
            + body
        response.withUnsafeBytes { raw in
            var offset = 0
            while offset < raw.count {
                let n = write(client, raw.baseAddress!.advanced(by: offset), raw.count - offset)
                guard n > 0 else { return }
                offset += n
            }
        }
    }
}
