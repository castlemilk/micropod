import Foundation
import XCTest

@testable import MicropodCore
@testable import MicropodDockerShim
@testable import MicropodRuntime

/// Boots the shim Router in-process against the shared mock CLI and exposes a
/// random TCP port for RawHTTPClient-driven tests.
enum ShimTestSupport {
    static var mockScriptURL: URL {
        URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()  // Support
            .deletingLastPathComponent()  // MicropodDockerShimTests
            .deletingLastPathComponent()  // Tests
            .appendingPathComponent("MicropodIntegrationTests/Support/mock-container")
    }

    final class MockShim: @unchecked Sendable {
        let client: ContainerCLIClient
        let stateDir: URL
        let port: UInt16
        let buildCache: BuildContextCache
        let server: ShimHTTPServer
        private let listener: ShimHTTPServer.TCPListener
        private let eventsTask: Task<Void, Never>
        private let previousEnv: [(String, String?)]
        private let lock = NSLock()
        private var stopped = false
        /// This shim's `VolumeClone.cloneRoot` (see `makeMockShim`).
        var cloneRoot: URL { stateDir.appendingPathComponent("volume-clones", isDirectory: true) }
        /// This shim's volume policy file (absent: the standard policy).
        var volumePolicyFile: URL { stateDir.appendingPathComponent("volume-policy.json") }

        var isStopped: Bool {
            lock.lock()
            defer { lock.unlock() }
            return stopped
        }

        private static let abandonmentLock = NSLock()
        nonisolated(unsafe) private static var abandonmentHandlerStorage: (@Sendable (URL) -> Void)?

        /// Test-only hook notified if a `MockShim` deallocates without `stop()`
        /// having been called.
        static var onAbandonedFixture: (@Sendable (URL) -> Void)? {
            get {
                abandonmentLock.lock()
                defer { abandonmentLock.unlock() }
                return abandonmentHandlerStorage
            }
            set {
                abandonmentLock.lock()
                abandonmentHandlerStorage = newValue
                abandonmentLock.unlock()
            }
        }

        init(
            client: ContainerCLIClient, stateDir: URL, port: UInt16, buildCache: BuildContextCache,
            server: ShimHTTPServer, listener: ShimHTTPServer.TCPListener,
            eventsTask: Task<Void, Never>, previousEnv: [(String, String?)]
        ) {
            self.client = client
            self.stateDir = stateDir
            self.port = port
            self.buildCache = buildCache
            self.server = server
            self.listener = listener
            self.eventsTask = eventsTask
            self.previousEnv = previousEnv
        }

        deinit {
            let needsCleanup: Bool = {
                lock.lock()
                defer { lock.unlock() }
                if stopped { return false }
                stopped = true
                return true
            }()
            if needsCleanup {
                Self.onAbandonedFixture?(stateDir)
                eventsTask.cancel()
                listener.close()
                server.closeSynchronously()
                restoreEnvironment()
                try? FileManager.default.removeItem(at: stateDir)
            }
        }

        /// Explicit bounded teardown: cancels and awaits the events loop,
        /// closes the listener and all active connections, restores process
        /// environment variables, and removes `stateDir`.
        func stop() async {
            let shouldStop: Bool = {
                lock.lock()
                defer { lock.unlock() }
                if stopped { return false }
                stopped = true
                return true
            }()
            guard shouldStop else { return }
            eventsTask.cancel()
            await eventsTask.value
            await server.shutdown()
            restoreEnvironment()
            try? FileManager.default.removeItem(at: stateDir)
        }

        private func restoreEnvironment() {
            for (key, previous) in previousEnv {
                if let previous {
                    setenv(key, previous, 1)
                } else {
                    unsetenv(key)
                }
            }
        }

        func raw() -> RawHTTPClient { RawHTTPClient(port: port) }
    }

    static func makeMockShim(file: StaticString = #filePath, line: UInt = #line) throws -> MockShim {
        try makeMockShim(extraEnv: [:], file: file, line: line)
    }

    /// `containers` replaces the mock-CLI container service (the runtime
    /// backend's seat, as `ShimBootstrap` fills it) so a test can script
    /// exactly what the runtime answers; `exitCodes` injects the native
    /// backend's exit-code registry; `configure` adjusts the shim config.
    static func makeMockShim(
        extraEnv: [String: String],
        containers: (any ContainerServing)? = nil,
        exitCodes: ExitCodeRegistry? = nil,
        configure: (inout ShimConfig) -> Void = { _ in },
        file: StaticString = #filePath, line: UInt = #line
    ) throws -> MockShim {
        let dir = FileManager.default.temporaryDirectory
            .appendingPathComponent("micropod-shim-mock-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)

        let script = mockScriptURL
        guard FileManager.default.isExecutableFile(atPath: script.path) else {
            try? FileManager.default.removeItem(at: dir)
            throw XCTInternalError(
                "mandatory mock container CLI missing or not executable at \(script.path)",
                file: file, line: line)
        }

        // The shim runs in this process, and its prunes read — and sweep —
        // the clone root and read the volume policy: point both into this
        // shim's state dir, never at the real ones in Application Support, and
        // restore prior values on teardown.
        let envKeys = ["MICROPOD_VOLUME_CLONE_ROOT", "MICROPOD_VOLUME_POLICY"]
        let previousEnv: [(String, String?)] = envKeys.map { key in
            (key, ProcessInfo.processInfo.environment[key])
        }
        setenv("MICROPOD_VOLUME_CLONE_ROOT", dir.appendingPathComponent("volume-clones").path, 1)
        setenv("MICROPOD_VOLUME_POLICY", dir.appendingPathComponent("volume-policy.json").path, 1)

        let wrapper = dir.appendingPathComponent("mock-container")
        var wrapperScript =
            "#!/bin/bash\n"
            + "export MICROPOD_MOCK_STATE_DIR=\"\(dir.path)\"\n"
            + "export MICROPOD_MOCK_NO_SLEEP=\"${MICROPOD_MOCK_NO_SLEEP:-1}\"\n"
        for (key, value) in extraEnv.sorted(by: { $0.key < $1.key }) {
            wrapperScript += "export \(key)=\"\(value)\"\n"
        }
        wrapperScript += "exec \"\(script.path)\" \"$@\"\n"
        let contents = wrapperScript
        try Data(contents.utf8).write(to: wrapper)
        try FileManager.default.setAttributes(
            [.posixPermissions: 0o755], ofItemAtPath: wrapper.path)

        let client = ContainerCLIClient(executableURL: wrapper)
        let containerService: any ContainerServing = containers ?? ContainerService(client: client)
        let runtime: RuntimeServices? =
            (containers != nil || exitCodes != nil)
            ? RuntimeServices(
                kind: .native, containers: containerService, logs: LogStreamer(client: client),
                stats: StatsSampler(client: client), volumes: VolumeService(client: client),
                api: nil, health: nil, exitCodes: exitCodes)
            : nil
        let state = ShimState()
        let readCache = ReadThroughCache()
        let events = EventsHub(
            containers: containerService, interval: 0.1, readCache: readCache, exitCodes: exitCodes)
        var config = ShimConfig(
            bridgeHost: "192.168.64.1", tcpPort: 45455, defaultVolumeSize: "64g")
        // Builds stage their contexts here, never under the real home.
        config.buildStagingRoot = dir.appendingPathComponent("builds", isDirectory: true)
        configure(&config)
        // Isolated on-disk build-context cache (never the real home dir).
        let buildCache = BuildContextCache(
            root: dir.appendingPathComponent("build-cache", isDirectory: true),
            maxBytes: 1 << 30)
        let router = Router(
            config: config, state: state, events: events, client: client,
            sharedFS: nil, buildCache: buildCache, readCache: readCache, runtime: runtime)
        let server = ShimHTTPServer(handler: { request, connection in
            await router.route(request, connection)
        })
        let listener = try server.listenTCP(host: "127.0.0.1", port: 0)
        // listenTCP sets boundPort synchronously before returning.
        if let port = server.boundPort, port > 0 {
            let eventsTask = Task { await events.start(state: state) }
            return MockShim(
                client: client, stateDir: dir, port: port, buildCache: buildCache,
                server: server, listener: listener, eventsTask: eventsTask, previousEnv: previousEnv)
        }
        server.closeSynchronously()
        for (key, previous) in previousEnv {
            if let previous { setenv(key, previous, 1) } else { unsetenv(key) }
        }
        try? FileManager.default.removeItem(at: dir)
        throw XCTInternalError("listener never reported a bound port", file: file, line: line)
    }

    static func jsonBody(_ object: [String: Any]) -> Data {
        try! JSONSerialization.data(withJSONObject: object)
    }
}

struct XCTInternalError: Error {
    let message: String
    init(_ message: String, file: StaticString, line: UInt) {
        self.message = message
    }
}
