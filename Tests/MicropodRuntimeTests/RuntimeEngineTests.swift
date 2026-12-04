import Foundation
import MicropodCore
import Synchronization
import XCTest

@testable import MicropodRuntime

/// Engine routing, configuration and the Docker wire helpers — no VM, no
/// Docker daemon. Live coverage: `RealEngineTests` (MICROPOD_REAL_E2E=1).
final class RuntimeEngineTests: XCTestCase {
    private var configURL: URL!

    override func setUp() {
        configURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("runtimes-\(UUID().uuidString).json")
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: configURL)
        try? FileManager.default.removeItem(at: EngineRegistry.lockURL(for: configURL))
    }

    private func registry(_ extra: [String: String] = [:]) -> EngineRegistry {
        EngineRegistry(
            environment: [
                "MICROPOD_RUNTIMES_CONFIG": configURL.path, "DOCKER_HOST": "unix:///nonexistent.sock",
                // Never the developer's real machine or CI worker: an empty,
                // uninstalled hvf root and a CI home with no session.
                "MICROPOD_HVF_ROOT": "/nonexistent/micropod-hvf",
                "MICROPOD_CI_HOME": "/nonexistent/micropod-ci",
            ]
            .merging(extra) { _, new in new },
            sandbox: SandboxEngine(root: FileManager.default.temporaryDirectory.appendingPathComponent("sbx-\(UUID())"))
        )
    }

    /// A long-lived registry (the app's API) follows `engines.json` when
    /// another process changes it (`micropod runtime use hvf`, `setup
    /// --headless`, a rig cutover), instead of answering for the default it
    /// read at launch; and its own writes keep the other's change.
    func testARegistryFollowsTheConfigAnotherProcessChanges() throws {
        let environment = [
            "MICROPOD_RUNTIMES_CONFIG": configURL.path, "DOCKER_HOST": "unix:///nonexistent.sock",
            "MICROPOD_HVF_ROOT": "/nonexistent/micropod-hvf", "MICROPOD_CI_HOME": "/nonexistent/micropod-ci",
        ]
        let sandbox = SandboxEngine(
            root: FileManager.default.temporaryDirectory.appendingPathComponent("sbx-\(UUID())"))
        let api = EngineRegistry(environment: environment, sandbox: sandbox)
        XCTAssertEqual(api.defaultName, "apple", "no file: an existing install's default")

        try Data(#"{"default": "hvf", "engines": {"apple": {"enabled": false}}}"#.utf8).write(to: configURL)
        XCTAssertEqual(api.defaultName, "hvf", "the other process's choice, on the very next read")
        XCTAssertFalse(api.isEnabled("apple"))

        try api.update("docker", enabled: true, endpoint: nil)
        let written = EngineConfig.load(from: configURL)
        XCTAssertEqual(written.default, "hvf", "a write keeps what another process wrote first")
        XCTAssertEqual(written.engines["apple"]?.enabled, false)
        XCTAssertEqual(written.engines["docker"]?.enabled, true)

        let throttled = EngineRegistry(environment: environment, sandbox: sandbox, refreshInterval: .seconds(3600))
        XCTAssertEqual(throttled.defaultName, "hvf")
        try Data(#"{"default": "apple"}"#.utf8).write(to: configURL)
        XCTAssertEqual(throttled.defaultName, "hvf", "read again at most once per refreshInterval")
        XCTAssertEqual(api.defaultName, "apple")
    }

    /// A runtimes.json that is there but does not decode (a hand edit's
    /// stray comma, `jq … > runtimes.json` truncating it first) is not
    /// adopted: the running API keeps the last configuration that decoded,
    /// says so once per version of the file, and no change is written over
    /// it. Only a file that is gone resets the configuration.
    func testAConfigThatDoesNotDecodeIsNeitherAdoptedNorWrittenOver() throws {
        try Data(
            #"{"default": "hvf", "defaultOrigin": "existing-install", "engines": {"apple": {"enabled": false}}}"#.utf8
        ).write(to: configURL)
        let said = Mutex<[String]>([])
        let api = EngineRegistry(
            environment: registryEnvironment,
            sandbox: SandboxEngine(
                root: FileManager.default.temporaryDirectory.appendingPathComponent("sbx-\(UUID())")),
            log: { line in said.withLock { $0.append(line) } })
        XCTAssertEqual(api.defaultName, "hvf")

        for (bad, why) in [
            (#"{"default": "apple",, "engines": {}}"#, "does not parse"), (#"{"default": "app"#, "does not parse"),
            ("", "is empty"), (#"{"default": 7}"#, "does not parse: default"),
        ] {
            try Data(bad.utf8).write(to: configURL)
            let before = said.withLock { $0.count }
            for _ in 0..<5 {
                XCTAssertEqual(api.defaultName, "hvf", "kept through \(bad.debugDescription)")
                XCTAssertFalse(api.isEnabled("apple"))
                XCTAssertEqual(api.origin, .existing)
            }
            let lines = said.withLock { Array($0.dropFirst(before)) }
            XCTAssertEqual(lines.count, 1, "said once, not parsed on every read: \(lines)")
            XCTAssertTrue(lines.first?.contains(configURL.path) == true, "\(lines)")
            XCTAssertTrue(lines.first?.contains(why) == true, "\(why): \(lines)")
            XCTAssertTrue(lines.first?.contains("stays in use (default hvf)") == true, "\(lines)")

            // A change refuses to write over it, and says why.
            XCTAssertThrowsError(try api.update("docker", enabled: true, endpoint: nil)) { error in
                XCTAssertEqual(ConnectCodeMapping.code(for: error), "failed_precondition")
                XCTAssertTrue(error.localizedDescription.contains(configURL.path), "\(error)")
                XCTAssertTrue(error.localizedDescription.contains(why), "\(error)")
            }
            XCTAssertEqual(try Data(contentsOf: configURL), Data(bad.utf8), "nothing was written over it")
            XCTAssertEqual(api.defaultName, "hvf")
        }

        // A process that starts while it is bad has nothing to keep: the
        // defaults, said once, and still no write over the file.
        let fresh = EngineRegistry(
            environment: registryEnvironment,
            sandbox: SandboxEngine(
                root: FileManager.default.temporaryDirectory.appendingPathComponent("sbx-\(UUID())")),
            log: { line in said.withLock { $0.append(line) } })
        XCTAssertEqual(fresh.defaultName, "apple")
        XCTAssertTrue(said.withLock { $0.last }?.contains("every setting keeps its default") == true)
        XCTAssertThrowsError(try fresh.update("docker", enabled: true, endpoint: nil))

        // Fixed, it is read on the next read; gone, every setting resets.
        try Data(#"{"default": "sandbox"}"#.utf8).write(to: configURL)
        XCTAssertEqual(api.defaultName, "sandbox")
        XCTAssertEqual(fresh.defaultName, "sandbox")
        try api.update("docker", enabled: true, endpoint: nil)
        XCTAssertEqual(EngineConfig.load(from: configURL).default, "sandbox", "the change kept the file's default")
        try FileManager.default.removeItem(at: configURL)
        XCTAssertEqual(api.defaultName, "apple", "no file: an existing install's default")
        XCTAssertNil(api.origin)
    }

    /// A read that re-reads the file races a change, in every order: the
    /// configuration in use is never one file's paired with another file's
    /// stamp, so the change is never hidden. (It once could be: a read
    /// stored the file as it was before the change after the change had
    /// edited the configuration in use, and the change then stored only
    /// the new file's stamp, so the file was never read again.)
    func testAReadRacingAChangeNeverHidesIt() throws {
        enum Order: CaseIterable { case changeLandsLast, readLandsLast, anotherProcessWritesAfter }
        for order in Order.allCases {
            try Data(#"{"engines": {"sandbox": {"enabled": true}}}"#.utf8).write(to: configURL, options: .atomic)
            let gate = Gate()
            let api = EngineRegistry(
                environment: registryEnvironment,
                sandbox: SandboxEngine(
                    root: FileManager.default.temporaryDirectory.appendingPathComponent("sbx-\(UUID())")),
                refreshInterval: .zero, log: { _ in }, checkpoint: { gate.hit($0) })
            XCTAssertEqual(api.config.engines["sandbox"]?.enabled, true)

            // Another process turns sandbox off; a read here reads that and
            // is held before it adopts it, while a change here writes.
            try Data(#"{"engines": {"sandbox": {"enabled": false}}}"#.utf8).write(to: configURL, options: .atomic)
            gate.arm(.read)
            gate.arm(.written)
            let reading = DispatchGroup()
            let changing = DispatchGroup()
            DispatchQueue.global().async(group: reading) { _ = api.config }
            gate.reached(.read)
            DispatchQueue.global().async(group: changing) {
                do {
                    try api.update("docker", enabled: true, endpoint: nil)
                } catch {
                    XCTFail("\(order): \(error)")
                }
            }
            gate.reached(.written)
            func land(_ point: EngineRegistry.Checkpoint, _ group: DispatchGroup) {
                gate.release(point)
                XCTAssertEqual(group.wait(timeout: .now() + 10), .success, "\(order): \(point)")
            }
            switch order {
            case .changeLandsLast:
                land(.read, reading)
                land(.written, changing)
            case .readLandsLast:
                land(.written, changing)
                land(.read, reading)
            case .anotherProcessWritesAfter:
                try Data(#"{"default": "sandbox"}"#.utf8).write(to: configURL, options: .atomic)
                land(.read, reading)
                land(.written, changing)
            }

            let disk = EngineConfig.load(from: configURL)
            XCTAssertEqual(api.config, disk, "\(order): the configuration in use is the file's")
            if order == .anotherProcessWritesAfter {
                XCTAssertEqual(api.defaultName, "sandbox", "a file written right after the change is read")
            } else {
                XCTAssertEqual(disk.engines["docker"]?.enabled, true, "\(order)")
                XCTAssertEqual(disk.engines["sandbox"]?.enabled, false, "\(order): the other process's change is kept")
            }
        }
    }

    /// Holds the first read or change to reach an armed checkpoint until
    /// the test releases it.
    private final class Gate: Sendable {
        private let armed = Mutex<Set<EngineRegistry.Checkpoint>>([])
        private let arrived: [EngineRegistry.Checkpoint: DispatchSemaphore] = [
            .read: DispatchSemaphore(value: 0), .written: DispatchSemaphore(value: 0),
        ]
        private let proceed: [EngineRegistry.Checkpoint: DispatchSemaphore] = [
            .read: DispatchSemaphore(value: 0), .written: DispatchSemaphore(value: 0),
        ]

        func arm(_ point: EngineRegistry.Checkpoint) { _ = armed.withLock { $0.insert(point) } }

        func hit(_ point: EngineRegistry.Checkpoint) {
            guard armed.withLock({ $0.remove(point) != nil }) else { return }
            arrived[point]?.signal()
            proceed[point]?.wait()
        }

        func reached(_ point: EngineRegistry.Checkpoint) {
            XCTAssertEqual(arrived[point]?.wait(timeout: .now() + 10), .success, "\(point) never reached")
        }

        func release(_ point: EngineRegistry.Checkpoint) { proceed[point]?.signal() }
    }

    /// A change in another process (the CLI's beside the API's) holds
    /// `.runtimes.json.lock` across its read, edit and write: a change here
    /// waits for it, so neither change is lost, and gives up with nothing
    /// changed when it is held too long. Another process's hold is its own
    /// open file description, which `flock` treats as another holder.
    func testAChangeWaitsForAnotherProcessesLockAndGivesUpClearly() throws {
        let url: URL = configURL
        let lock = EngineRegistry.lockURL(for: url)
        XCTAssertEqual(lock.lastPathComponent, ".\(url.lastPathComponent).lock")
        func registry(wait: Duration) -> EngineRegistry {
            EngineRegistry(
                environment: registryEnvironment,
                sandbox: SandboxEngine(
                    root: FileManager.default.temporaryDirectory.appendingPathComponent("sbx-\(UUID())")),
                refreshInterval: .zero, log: { _ in }, checkpoint: { _ in }, lockWait: wait)
        }
        try Data(#"{"default": "sandbox"}"#.utf8).write(to: url)
        let api = registry(wait: .milliseconds(200))
        try api.update("docker", enabled: true, endpoint: nil)
        var info = stat()
        XCTAssertEqual(stat(lock.path, &info), 0, "the lock file stays")
        XCTAssertEqual(info.st_mode & 0o777, 0o600)

        let other = open(lock.path, O_RDWR)
        XCTAssertGreaterThanOrEqual(other, 0)
        defer { close(other) }
        XCTAssertEqual(flock(other, LOCK_EX | LOCK_NB), 0)
        let before = try Data(contentsOf: url)
        let started = ContinuousClock.now
        XCTAssertThrowsError(try api.update("ci", enabled: true, endpoint: nil)) { error in
            XCTAssertEqual(ConnectCodeMapping.code(for: error), "unavailable")
            let message = error.localizedDescription
            XCTAssertTrue(message.contains("another process is changing \(url.path)"), message)
            XCTAssertTrue(message.contains("stayed locked for 200 ms"), message)
            XCTAssertTrue(message.contains("nothing was changed"), message)
        }
        XCTAssertGreaterThanOrEqual(ContinuousClock.now - started, .milliseconds(200))
        XCTAssertEqual(try Data(contentsOf: url), before, "nothing was written")

        // Released while a change waits: the change goes ahead only then,
        // on the file as the other process left it.
        let patient = registry(wait: .seconds(30))
        let released = DispatchSemaphore(value: 0)
        let heldOff = Mutex(false)
        DispatchQueue.global().asyncAfter(deadline: .now() + .milliseconds(150)) {
            let seen = EngineConfig.load(from: url)
            heldOff.withLock { $0 = seen.engines["ci"]?.enabled == nil }
            try? Data(#"{"default": "hvf", "engines": {"docker": {"enabled": true}}}"#.utf8)
                .write(to: url, options: .atomic)
            flock(other, LOCK_UN)
            released.signal()
        }
        try patient.update("ci", enabled: true, endpoint: nil)
        released.wait()
        XCTAssertTrue(heldOff.withLock { $0 }, "nothing was written while the other process held the lock")
        let written = EngineConfig.load(from: url)
        XCTAssertEqual(written.default, "hvf", "the other process's change is kept")
        XCTAssertEqual(written.engines["docker"]?.enabled, true)
        XCTAssertEqual(written.engines["ci"]?.enabled, true)
    }

    private var registryEnvironment: [String: String] {
        [
            "MICROPOD_RUNTIMES_CONFIG": configURL.path, "DOCKER_HOST": "unix:///nonexistent.sock",
            "MICROPOD_HVF_ROOT": "/nonexistent/micropod-hvf", "MICROPOD_CI_HOME": "/nonexistent/micropod-ci",
        ]
    }

    /// `bundles` are the ids the runtime keeps on disk (never the real app
    /// root's).
    private func apple(
        _ containers: any ContainerServing = RecordingContainers(ids: ["web"]), stats: any StatsSampling = NoStats(),
        installed: Bool = true, bundles: Set<String> = []
    ) -> AppleEngine {
        AppleEngine(
            services: RuntimeServices(
                kind: .cli, containers: containers, logs: NoLogs(), stats: stats,
                volumes: VolumeService(
                    client: ContainerCLIClient(executableURL: URL(fileURLWithPath: "/usr/bin/true"))),
                api: nil, health: nil, exitCodes: nil),
            cliInstalled: { installed }, bundleOnDisk: { bundles.contains($0) })
    }

    // MARK: Config

    func testDefaultsAppleWithDockerOptIn() {
        let reg = registry()
        XCTAssertEqual(reg.defaultName, "apple")
        XCTAssertTrue(reg.isEnabled("apple"))
        XCTAssertTrue(reg.isEnabled("sandbox"))
        XCTAssertFalse(reg.isEnabled("docker"), "docker must be opt-in")
    }

    func testDedicatedRuntimeCannotEnableRoutingThroughAnEnginePreference() async {
        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/usr/bin/false"))
        let services = await RuntimeBackendResolver.resolve(
            client: client,
            environment: [
                "MICROPOD_RUNTIME": "cli", "MICROPOD_ISOLATED_RUNTIME": "1",
                "MICROPOD_ENGINES": "all", "MICROPOD_DEFAULT_RUNTIME": "docker",
            ])
        XCTAssertNil(services.router, "The fixed private Apple store must not consult another engine's endpoint")
    }

    func testEnvironmentDefaultWins() {
        XCTAssertEqual(registry(["MICROPOD_DEFAULT_RUNTIME": "sandbox"]).defaultName, "sandbox")
    }

    func testUpdatePersistsAndReloads() throws {
        try registry().update("docker", enabled: true, endpoint: "tcp://10.0.0.5:2375")
        let reloaded = registry()
        XCTAssertTrue(reloaded.isEnabled("docker"))
        XCTAssertEqual(reloaded.config.engines["docker"]?.endpoint, "tcp://10.0.0.5:2375")
        XCTAssertEqual(
            (reloaded.engine("docker") as? DockerEngine)?.client?.endpoint, .tcp(host: "10.0.0.5", port: 2375))

        try reloaded.update("docker", enabled: nil, endpoint: "")
        XCTAssertNil(registry().config.engines["docker"]?.endpoint, "empty endpoint restores the default")
    }

    func testChangingDockerEndpointPreservesTheConfiguredAPIPin() throws {
        let reg = registry(["DOCKER_HOST": "unix:///private/tmp/original.sock", "DOCKER_API_VERSION": "1.44"])
        try reg.update("docker", enabled: true, endpoint: "unix:///private/tmp/alternate.sock")
        let changed = try XCTUnwrap((reg.engine("docker") as? DockerEngine)?.client)
        XCTAssertEqual(changed.apiVersion, "v1.44")
        try reg.update("docker", enabled: nil, endpoint: "")
        let original = try XCTUnwrap((reg.engine("docker") as? DockerEngine)?.client)
        XCTAssertEqual(original.endpoint, .unix("/private/tmp/original.sock"))
        XCTAssertEqual(original.apiVersion, "v1.44")
    }

    func testUpdateValidation() {
        let reg = registry()
        XCTAssertThrowsError(try reg.update("apple", enabled: false, endpoint: nil)) {
            XCTAssertEqual(ConnectCodeMapping.code(for: $0), "failed_precondition", "default can't be disabled")
        }
        XCTAssertThrowsError(try reg.update("nope", enabled: true, endpoint: nil))
        XCTAssertThrowsError(try reg.update("sandbox", enabled: nil, endpoint: "unix:///x.sock")) {
            XCTAssertEqual(ConnectCodeMapping.code(for: $0), "invalid_argument")
        }
        XCTAssertThrowsError(try reg.update("docker", enabled: nil, endpoint: "http://x"))
        XCTAssertThrowsError(
            try reg.update(
                "docker", enabled: nil, endpoint: "unix://" + NSString("~/.micropod/docker.sock").expandingTildeInPath),
            "micropod's own shim would loop")
    }

    func testSetDefaultRefusesUnavailable() async {
        let reg = registry()
        do {
            try await reg.setDefault("docker", apple: apple())
            XCTFail("docker socket is missing — must refuse")
        } catch {
            XCTAssertEqual(ConnectCodeMapping.code(for: error), "failed_precondition")
        }
        XCTAssertEqual(reg.defaultName, "apple")
    }

    func testDescribeReportsEveryEngine() async {
        let response = await registry().describe(apple: apple())
        XCTAssertEqual(response.runtimes.map(\.name), ["apple", "docker", "sandbox", "ci", "hvf"])
        XCTAssertEqual(response.default, "apple")
        let docker = response.runtimes[1]
        XCTAssertFalse(docker.available)
        XCTAssertEqual(docker.reason, "Docker socket not found")
        XCTAssertTrue(response.runtimes[0].capabilities.contains("volumes"))
        XCTAssertFalse(response.runtimes[2].capabilities.contains("ports"))
        let hvf = response.runtimes[4]
        XCTAssertEqual(hvf.name, "hvf")
        XCTAssertEqual(hvf.kind, "microvm")
        XCTAssertEqual(hvf.capabilities, HVFEngine.supportedCapabilities)
        XCTAssertFalse(hvf.capabilities.contains("copy"), "the guest engine has no archive API")
        XCTAssertFalse(hvf.capabilities.contains("export"))
        XCTAssertFalse(hvf.available, "nothing installed under the test root")
        XCTAssertTrue(hvf.reason.contains("not installed"), hvf.reason)
        XCTAssertEqual(hvf.endpoint, "unix:///nonexistent/micropod-hvf/run/docker.sock")
        XCTAssertFalse(hvf.enabled, "hvf is opt-in like docker")
    }

    func testStoppedAppleRuntimeIsBestEffortOnlyWhenAnotherEngineIsDefault() async throws {
        let failing = apple(FailingContainers())
        do {
            _ = try await RuntimeRouter(apple: failing, registry: registry()).list()
            XCTFail("apple is the default: its failure is the listing's failure")
        } catch {}
        let router = RuntimeRouter(apple: failing, registry: registry(["MICROPOD_DEFAULT_RUNTIME": "sandbox"]))
        let listed = try await router.list()
        XCTAssertEqual(listed, [], "the default engine's (empty) listing survives a stopped Apple runtime")
    }

    /// Only "the Apple runtime is down" is tolerated when Apple is not the
    /// default; every other Apple failure is still the caller's answer.
    private static let runtimeDown: [(String, any Error)] = [
        ("runtimeNotRunning", MicropodError.runtimeNotRunning),
        ("transport", MicropodError.transport("com.apple.container.apiserver: connection invalidated")),
        ("cliUnavailable", MicropodError.cliUnavailable("/usr/local/bin/container")),
        (
            "cli runtime-down output",
            MicropodError.cliFailure(
                command: "container list", exitCode: 1,
                stderr: "Error: apiserver is not running and not registered with launchd")
        ),
    ]
    private static let realFailures: [(String, any Error)] = [
        ("internal", MicropodError.message("internal: decode failed")),
        ("timeout", MicropodError.cliTimeout(command: "container list")),
        ("cli failure", MicropodError.cliFailure(command: "container list", exitCode: 1, stderr: "Error: boom")),
        ("decode", MicropodError.decode("bad json")),
        ("cancellation", CancellationError()),
    ]

    func testANonDefaultAppleRuntimeToleratesOnlyBeingDown() async throws {
        let others = registry(["MICROPOD_DEFAULT_RUNTIME": "sandbox"])
        for (name, error) in Self.runtimeDown {
            let router = RuntimeRouter(
                apple: apple(FailingContainers(error: error), stats: FailingStats(error)), registry: others)
            let listed = try await router.list()
            XCTAssertEqual(listed, [], name)
            let stats = try await router.snapshot(ids: [])
            XCTAssertEqual(stats.containers, [], name)
            XCTAssertFalse(stats.sampledAt.isEmpty, name)
        }
        for (name, error) in Self.realFailures {
            let router = RuntimeRouter(
                apple: apple(FailingContainers(error: error), stats: FailingStats(error)), registry: others)
            do {
                _ = try await router.list()
                XCTFail("list swallowed \(name)")
            } catch {}
            do {
                _ = try await router.snapshot(ids: [])
                XCTFail("snapshot swallowed \(name)")
            } catch {}
        }
    }

    /// The delete of an id no engine claims reaches the Apple fallback. With
    /// Apple's runtime down and another engine the default, that id is not
    /// found (a reaper forgets it), as the listing says; with Apple the
    /// default, its runtime being down is still `unavailable` (retry once it
    /// runs); any other Apple failure is still the caller's answer.
    func testDeletingAnUnclaimedIdWhileANonDefaultAppleRuntimeIsDownIsNotFound() async throws {
        let others = registry(["MICROPOD_DEFAULT_RUNTIME": "sandbox"])
        for (name, error) in Self.runtimeDown {
            let router = RuntimeRouter(apple: apple(FailingContainers(error: error)), registry: others)
            do {
                try await router.delete("cf-attempt-gone", force: true)
                XCTFail("\(name): a delete of a gone container succeeded")
            } catch {
                XCTAssertEqual(ConnectCodeMapping.code(for: error), "not_found", name)
                let message = error.localizedDescription
                XCTAssertTrue(message.contains("no such container 'cf-attempt-gone'"), message)
                XCTAssertTrue(message.contains("not on sandbox"), message)
                XCTAssertTrue(message.contains("the Apple runtime, not the default here, is not running"), message)
            }
        }
        for (name, error) in Self.realFailures {
            let router = RuntimeRouter(apple: apple(FailingContainers(error: error)), registry: others)
            do {
                try await router.delete("cf-attempt-gone", force: true)
                XCTFail("\(name): the failure was swallowed")
            } catch {
                XCTAssertNotEqual(ConnectCodeMapping.code(for: error), "not_found", name)
            }
        }
        let appleDefault = RuntimeRouter(apple: apple(FailingContainers()), registry: registry())
        do {
            try await appleDefault.delete("web", force: true)
            XCTFail("a delete on a stopped default Apple runtime succeeded")
        } catch {
            XCTAssertEqual(ConnectCodeMapping.code(for: error), "unavailable", "Apple the default: retry once it runs")
        }
        let running = RecordingContainers(ids: ["web"])
        try await RuntimeRouter(apple: apple(running), registry: others).delete("web", force: true)
    }

    /// A container the stopped Apple runtime still keeps on disk is not
    /// "not found": the runtime's own `unavailable` stands, so a reaper keeps
    /// the name until that runtime runs. On Gamma one name in the runner
    /// pool's queue from before the move to hvf still had its bundle.
    func testDeletingAContainerTheStoppedAppleRuntimeKeepsOnDiskStaysUnavailable() async throws {
        let others = registry(["MICROPOD_DEFAULT_RUNTIME": "sandbox"])
        for (name, down) in Self.runtimeDown {
            let router = RuntimeRouter(
                apple: apple(FailingContainers(error: down), bundles: ["cf-attempt-apple"]), registry: others)
            do {
                try await router.delete("cf-attempt-apple", force: true)
                XCTFail("\(name): a delete on a stopped runtime succeeded")
            } catch {
                XCTAssertEqual(ConnectCodeMapping.code(for: error), "unavailable", name)
                XCTAssertEqual(error.localizedDescription, down.localizedDescription, "its own answer, \(name)")
            }
            do {
                try await router.delete("cf-attempt-gone", force: true)
                XCTFail("\(name): a delete of a gone container succeeded")
            } catch {
                XCTAssertEqual(ConnectCodeMapping.code(for: error), "not_found", "no bundle: not found, \(name)")
            }
        }
        for id in ["", ".", "..", "../containers", "a/b"] {
            XCTAssertFalse(AppleEngine.bundleIsOnDisk(id), "never a path outside the app root: '\(id)'")
        }
    }

    /// Another engine the default and Apple's runtime disabled or without
    /// its CLI: listings and stats leave Apple out without asking it (a
    /// `container` child each). An Apple default, or an enabled and
    /// installed Apple runtime, is still asked.
    func testAppleIsNotAskedWhenAnotherEngineIsDefaultAndAppleIsDisabledOrMissing() async throws {
        // Asking this Apple engine fails the call (a failure that is not
        // "down"), so a call that answers did not ask it.
        let boom = MicropodError.message("internal: Apple was asked")
        let others = registry(["MICROPOD_DEFAULT_RUNTIME": "sandbox"])
        let missing = RuntimeRouter(
            apple: apple(FailingContainers(error: boom), stats: FailingStats(boom), installed: false), registry: others)
        let withoutCLI = try await missing.list()
        XCTAssertEqual(withoutCLI, [], "no CLI: Apple is not asked")
        let stats = try await missing.snapshot(ids: [])
        XCTAssertFalse(stats.sampledAt.isEmpty)

        let installed = try await RuntimeRouter(apple: apple(), registry: others).list()
        XCTAssertEqual(installed.map(\.id), ["web"], "enabled and installed: asked as before")

        try others.update("apple", enabled: false, endpoint: nil)
        XCTAssertTrue(others.skipsApple(installed: true))
        let disabled = RuntimeRouter(
            apple: apple(FailingContainers(error: boom), stats: FailingStats(boom)), registry: others)
        let disabledList = try await disabled.list()
        XCTAssertEqual(disabledList, [], "disabled: Apple is not asked")
        _ = try await disabled.snapshot(ids: [])

        let appleDefault = try await RuntimeRouter(apple: apple(installed: false), registry: registry()).list()
        XCTAssertEqual(appleDefault.map(\.id), ["web"], "Apple the default: always asked")
    }

    func testAnAppleDefaultSurfacesEveryAppleFailureAsBefore() async throws {
        for (name, error) in Self.runtimeDown + Self.realFailures {
            let router = RuntimeRouter(
                apple: apple(FailingContainers(error: error), stats: FailingStats(error)), registry: registry())
            do {
                _ = try await router.list()
                XCTFail("list swallowed \(name)")
            } catch {}
            do {
                _ = try await router.snapshot(ids: [])
                XCTFail("snapshot swallowed \(name)")
            } catch {}
        }
    }

    func testNativeCIReportsItsDockerSocketWithoutStartingWorker() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        let environment = ["MICROPOD_CI_HOME": root.path, "MICROPOD_CI_ENGINE": "containerd"]
        let registered = registry(environment)
        let engine = try XCTUnwrap(registered.engine("ci") as? DockerEngine)
        let dockerSocket = root.appendingPathComponent("docker.sock").path
        XCTAssertEqual(engine.client?.endpoint, .unix(dockerSocket))
        XCTAssertFalse(engine.capabilities.contains("restart"))
        XCTAssertTrue(DockerEngine(endpoint: nil, environment: [:]).capabilities.contains("restart"))
        let probe = await engine.probe()
        XCTAssertEqual(probe.endpoint, "unix://" + dockerSocket)
        XCTAssertEqual(probe.reason, "CI worker is stopped")
        XCTAssertFalse(probe.available)
        let runtimes = await registered.describe(apple: apple()).runtimes
        let info = try XCTUnwrap(runtimes.first { $0.name == "ci" })
        XCTAssertFalse(info.available)
        XCTAssertFalse(info.capabilities.contains("restart"))
        XCTAssertFalse(FileManager.default.fileExists(atPath: root.path))
    }

    func testNativeDockerRestartFeatureNeedsLiveWorkerIdentity() throws {
        let worker = UUID()
        let instance = UUID()
        func reply(_ capabilities: Any?, workerID: UUID? = nil, instanceID: UUID? = nil, status: Int = 200)
            throws -> DockerClient.Response
        {
            var info: [String: Any] = [
                "ID": (workerID ?? worker).uuidString,
                "Labels": ["io.micropod.instance=" + (instanceID ?? instance).uuidString],
            ]
            info["MicropodCapabilities"] = capabilities
            return DockerClient.Response(status: status, body: try JSONSerialization.data(withJSONObject: info))
        }
        XCTAssertTrue(try CIWorker.attestedDockerRestart(reply(["restart"]), worker: worker, instance: instance))
        for capabilities in [nil, ["other"], "restart", ["restart", true] as [Any]] as [Any?] {
            XCTAssertFalse(try CIWorker.attestedDockerRestart(reply(capabilities), worker: worker, instance: instance))
        }
        for untrusted in [
            try reply(["restart"], workerID: UUID()),
            try reply(["restart"], instanceID: UUID()),
            try reply(["restart"], status: 503),
        ] {
            XCTAssertThrowsError(try CIWorker.attestedDockerRestart(untrusted, worker: worker, instance: instance))
        }
    }

    // MARK: Routing

    func testRunTargetsRequestedOrDefaultEngine() async throws {
        let containers = RecordingContainers(ids: [])
        let router = RuntimeRouter(apple: apple(containers), registry: registry())
        _ = try await router.run(ContainerRunRequest(image: "alpine"))
        let ran = await containers.ran
        XCTAssertEqual(ran, ["alpine"], "unset runtime → default (apple)")

        do {
            _ = try await router.run(ContainerRunRequest(image: "alpine", runtime: "docker"))
            XCTFail("docker disabled")
        } catch {
            XCTAssertEqual(ConnectCodeMapping.code(for: error), "failed_precondition")
            XCTAssertTrue(error.localizedDescription.contains("disabled"))
        }
        do {
            _ = try await router.run(ContainerRunRequest(image: "alpine", runtime: "firecracker"))
            XCTFail("unknown engine")
        } catch {
            XCTAssertEqual(ConnectCodeMapping.code(for: error), "failed_precondition")
        }
    }

    func testInitImageNeedsTheAppleEngine() async throws {
        let containers = RecordingContainers(ids: [])
        let router = RuntimeRouter(apple: apple(containers), registry: registry())
        let steward = "registry.example.com/vminit:0.47.0-steward.3"
        _ = try await router.run(ContainerRunRequest(image: "alpine", initImage: steward))
        let ran = await containers.ran
        XCTAssertEqual(ran, ["alpine"], "unset runtime → apple, which decides the override itself")
        for runtime in ["sandbox", "docker"] {
            do {
                _ = try await router.create(ContainerRunRequest(image: "alpine", runtime: runtime, initImage: steward))
                XCTFail("init_image on \(runtime) must be refused")
            } catch {
                XCTAssertEqual(ConnectCodeMapping.code(for: error), "unimplemented", "\(runtime): \(error)")
                XCTAssertTrue(error.localizedDescription.contains("init_image"), "\(error)")
            }
        }
    }

    func testIdCallsFallBackToApple() async throws {
        let containers = RecordingContainers(ids: ["web"])
        let router = RuntimeRouter(apple: apple(containers), registry: registry())
        try await router.stop("web", timeout: 1)
        let result = try await router.execDetailed(ContainerExecRequest(containerID: "web", arguments: ["x"]))
        let stopped = await containers.stopped
        XCTAssertEqual(stopped, ["web"])
        XCTAssertEqual(result.output, "detailed", "execDetailed must reach the engine's own implementation")
    }

    func testListStampsRuntime() async throws {
        let router = RuntimeRouter(apple: apple(), registry: registry())
        let list = try await router.list()
        XCTAssertEqual(list.map(\.id), ["web"])
        XCTAssertEqual(list.map(\.runtime), ["apple"])
    }

    func testRoutedIsIdempotent() {
        let services = apple().services.routed(through: registry())
        XCTAssertNotNil(services.router)
        XCTAssertTrue(services.routed(through: registry()).router?.apple.services.router == nil)
    }

    // MARK: Sandbox request mapping

    func testSandboxOptionsMapping() throws {
        var request = ContainerRunRequest(
            image: "golang:1", cpus: 1.5, memory: "1g", env: ["A=1"], volumes: ["/tmp:/src:ro"],
            labels: [LabelSpec(key: SandboxEngine.networkLabel, value: "none")], workdir: "/src",
            entrypoint: "/bin/sh", arguments: ["-c", "go test"])
        let options = try SandboxEngine.options(from: request)
        XCTAssertEqual(options.cpus, 2)
        XCTAssertEqual(options.memoryMiB, 1024)
        XCTAssertEqual(options.mounts, ["/tmp:/src:ro"])
        XCTAssertEqual(options.entrypoint, ["/bin/sh"])
        XCTAssertFalse(options.network)

        request.labels = []
        XCTAssertTrue(try SandboxEngine.options(from: request).network, "API containers are online by default")

        request.publishedPorts = [
            PortSpec(hostPort: 8080, containerPort: 80),
            PortSpec(hostPort: 8443, containerPort: 443, hostIP: "127.0.0.1"),
        ]
        XCTAssertEqual(
            try SandboxEngine.options(from: request).ports,
            [
                PortForward(hostIP: "0.0.0.0", hostPort: 8080, guestPort: 80),
                PortForward(hostPort: 8443, guestPort: 443),
            ],
            "no address is every interface, as with apple and docker")
        request.publishedPorts = [PortSpec(hostPort: 53, containerPort: 53, transportProtocol: "udp")]
        XCTAssertThrowsError(try SandboxEngine.options(from: request)) {
            XCTAssertEqual(ConnectCodeMapping.code(for: $0), "unimplemented")
        }
        request.publishedPorts = []
        request.volumes = ["data:/data"]
        XCTAssertThrowsError(try SandboxEngine.options(from: request), "named volumes are unsupported")
    }

    // MARK: Docker wire helpers

    func testEndpointParsing() throws {
        XCTAssertEqual(try DockerClient.Endpoint.parse("unix:///var/run/docker.sock"), .unix("/var/run/docker.sock"))
        XCTAssertEqual(try DockerClient.Endpoint.parse("/tmp/d.sock"), .unix("/tmp/d.sock"))
        XCTAssertEqual(try DockerClient.Endpoint.parse("tcp://127.0.0.1:2375"), .tcp(host: "127.0.0.1", port: 2375))
        for (url, host) in [("tcp://[::1]:2375", "::1"), ("tcp://[fe80::1%25lo0]:2375", "fe80::1%lo0")] {
            let endpoint = try DockerClient.Endpoint.parse(url)
            XCTAssertEqual(endpoint, .tcp(host: host, port: 2375))
            XCTAssertEqual(endpoint.description, url)
        }
        XCTAssertThrowsError(try DockerClient.Endpoint.parse("tcp://::1:2375"))
        XCTAssertThrowsError(try DockerClient.Endpoint.parse("tcp://host:65536"))
        XCTAssertThrowsError(try DockerClient.Endpoint.parse("tcp://[name]:2375"))
        XCTAssertThrowsError(try DockerClient.Endpoint.parse("tcp://nohost"))
        XCTAssertThrowsError(try DockerClient.Endpoint.parse("ssh://box"))
    }

    func testDemuxSplitsStreams() {
        var framed = Data([1, 0, 0, 0, 0, 0, 0, 3]) + Data("out".utf8)
        framed += Data([2, 0, 0, 0, 0, 0, 0, 3]) + Data("err".utf8)
        let (out, err) = DockerClient.demux(framed)
        XCTAssertEqual(String(decoding: out, as: UTF8.self), "out")
        XCTAssertEqual(String(decoding: err, as: UTF8.self), "err")
        XCTAssertEqual(DockerClient.demux(Data("plain tty\n".utf8)).stdout, Data("plain tty\n".utf8))
    }

    func testLogSplitterHandlesStraddledFrames() {
        let payload = Data("line one\nline two\npartial".utf8)
        let frame = Data([1, 0, 0, 0, 0, 0, 0, UInt8(payload.count)]) + payload
        var splitter = LogFrameSplitter()
        var lines: [String] = []
        for byte in frame { lines += splitter.feed(Data([byte])) }
        lines += splitter.flush()
        XCTAssertEqual(lines, ["line one", "line two", "partial"])
    }

    func testCreateBodyMapping() throws {
        let body = try DockerEngine.createBody(
            ContainerRunRequest(
                image: "nginx", cpus: 0.5, memory: "512m", env: ["A=1"],
                publishedPorts: [PortSpec(hostPort: 8080, containerPort: 80)], volumes: ["/h:/c"],
                labels: [LabelSpec(key: "k", value: "v")], useInit: true, capAdd: ["CAP_NET_ADMIN"],
                entrypoint: "/bin/sh", arguments: ["-c", "true"], privileged: true))
        let host = try XCTUnwrap(body["HostConfig"] as? [String: Any])
        XCTAssertEqual(body["Entrypoint"] as? [String], ["/bin/sh"])
        XCTAssertEqual(body["Cmd"] as? [String], ["-c", "true"])
        XCTAssertEqual(host["NanoCpus"] as? Int, 500_000_000)
        XCTAssertEqual(host["Memory"] as? Int, 512 << 20)
        XCTAssertEqual(host["Binds"] as? [String], ["/h:/c"])
        XCTAssertEqual(host["Privileged"] as? Bool, true)
        let bindings = try XCTUnwrap(host["PortBindings"] as? [String: [[String: String]]])
        XCTAssertEqual(bindings["80/tcp"]?.first?["HostPort"], "8080")
        XCTAssertThrowsError(try DockerEngine.parseBytes("lots"))
        XCTAssertEqual(try DockerEngine.parseBytes("2g"), 2 << 30)
    }

    func testDockerStatusMapsToConnectCodes() {
        XCTAssertEqual(ConnectCodeMapping.code(for: DockerClient.error(status: 404, "x")), "not_found")
        XCTAssertEqual(ConnectCodeMapping.code(for: DockerClient.error(status: 409, "x")), "already_exists")
        XCTAssertEqual(ConnectCodeMapping.code(for: DockerClient.error(status: 400, "x")), "invalid_argument")
        XCTAssertEqual(ConnectCodeMapping.code(for: DockerClient.error(status: 500, "x")), "internal")
    }
}

// MARK: - Fakes

/// An Apple runtime whose every call fails (by default: it is not running).
struct FailingContainers: ContainerServing {
    var error: any Error = MicropodError.runtimeNotRunning
    private var down: any Error { error }
    func list() async throws -> [Micropod_V1_Container] { throw down }
    func inspect(_ id: String) async throws -> Data { throw down }
    func create(_ request: ContainerRunRequest) async throws -> String { throw down }
    func run(_ request: ContainerRunRequest) async throws -> String { throw down }
    func exec(_ request: ContainerExecRequest) async throws -> String { throw down }
    func start(_ id: String) async throws { throw down }
    func stop(_ id: String, timeout: Int) async throws { throw down }
    func restart(_ id: String) async throws { throw down }
    func stopAll() async throws { throw down }
    func kill(_ id: String, signal: String) async throws { throw down }
    func delete(_ id: String, force: Bool) async throws { throw down }
    func deleteAll(force: Bool) async throws { throw down }
    func prune() async throws -> String { throw down }
    func export(_ id: String, to outputPath: String) async throws { throw down }
    func copy(from: String, to: String) async throws { throw down }
}

actor RecordingContainers: ContainerServing {
    let ids: [String]
    var ran: [String] = []
    var stopped: [String] = []

    init(ids: [String]) { self.ids = ids }

    func list() async throws -> [Micropod_V1_Container] {
        ids.map { id in Micropod_V1_Container.with { $0.id = id } }
    }
    func inspect(_ id: String) async throws -> Data { Data() }
    func create(_ request: ContainerRunRequest) async throws -> String { request.image }
    func run(_ request: ContainerRunRequest) async throws -> String {
        ran.append(request.image)
        return request.image
    }
    func exec(_ request: ContainerExecRequest) async throws -> String { "plain" }
    func execDetailed(_ request: ContainerExecRequest) async throws -> ContainerExecResult {
        ContainerExecResult(output: "detailed", error: "", exitCode: 3)
    }
    func start(_ id: String) async throws {}
    func stop(_ id: String, timeout: Int) async throws { stopped.append(id) }
    func restart(_ id: String) async throws {}
    func stopAll() async throws {}
    func kill(_ id: String, signal: String) async throws {}
    func delete(_ id: String, force: Bool) async throws {}
    func deleteAll(force: Bool) async throws {}
    func prune() async throws -> String { "" }
    func export(_ id: String, to outputPath: String) async throws {}
    func copy(from: String, to: String) async throws {}
}

struct NoLogs: LogStreaming {
    func stream(id: String, tail: Int?, boot: Bool) -> AsyncThrowingStream<LogLine, Error> {
        AsyncThrowingStream { $0.finish() }
    }
    func tail(id: String, lines: Int, boot: Bool) async throws -> [LogLine] { [] }
}

struct NoStats: StatsSampling {
    func snapshot() async throws -> Micropod_V1_StatsSnapshot { .init() }
    func snapshot(ids: [String]) async throws -> Micropod_V1_StatsSnapshot { .init() }
}

struct FailingStats: StatsSampling {
    let error: any Error
    init(_ error: any Error) { self.error = error }
    func snapshot() async throws -> Micropod_V1_StatsSnapshot { throw error }
    func snapshot(ids: [String]) async throws -> Micropod_V1_StatsSnapshot { throw error }
}
