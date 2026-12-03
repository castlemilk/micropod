import Foundation
import MicropodCore
import Synchronization

/// An execution engine micropod can drive: "apple" (a micro-VM per
/// container via container-apiserver), "docker" (a Docker Engine socket) or
/// "sandbox" (in-process ephemeral micro-VMs).
///
/// Engines are orthogonal to `RuntimeBackendKind`, which only picks the
/// transport (XPC vs CLI) to the apple engine.
public protocol RuntimeEngine: Sendable {
    var name: String { get }
    /// "vm", "microvm" or "container" (`RuntimeInfo.kind`).
    var kind: String { get }
    var summary: String { get }
    /// `RuntimeInfo.capabilities`; calls outside it throw `.unsupported`.
    var capabilities: [String] { get }
    var containers: any ContainerServing { get }
    var logs: any LogStreaming { get }
    var stats: (any StatsSampling)? { get }
    /// Named volumes this engine keeps, for `VolumeRouter`; nil when it has
    /// none of its own. The Apple runtime's are passed to the router by
    /// each surface instead.
    var volumeStore: (any EngineVolumeServing)? { get }
    /// Images this engine keeps, for `ImageRouter`; nil when it has none.
    var imageStore: (any EngineImageServing)? { get }
    func probe() async -> EngineProbe
    /// Cheap ownership test used to route id-based calls.
    func owns(_ id: String) async -> Bool
    /// `owns` with a third answer, for an engine that can fail to answer
    /// (hvf: a serving guest that did not answer and an index without the
    /// id). The router routes on `holds` only; `unknown` keeps another
    /// engine's "not running" from becoming "not found".
    func ownership(_ id: String) async -> ContainerOwnership
    /// Park until container `id` may have changed state (it exited) or
    /// `timeout` passes; false when the engine has no such signal and the
    /// caller should poll instead.
    func awaitStateChange(_ id: String, timeout: Duration) async -> Bool
    /// Exit code of an exited container when this engine tracks it natively
    /// (e.g. `hvf` or `sandbox`), or nil when unknown / still running.
    func exitCode(_ id: String) async -> Int32?
}

/// What an engine says when asked whether it holds a container.
public enum ContainerOwnership: Sendable, Equatable {
    /// It holds the container.
    case holds
    /// It said it does not.
    case doesNotHold
    /// It gave no answer: the container may be on it.
    case unknown
}

extension RuntimeEngine {
    public func ownership(_ id: String) async -> ContainerOwnership {
        await owns(id) ? .holds : .doesNotHold
    }
    public func awaitStateChange(_ id: String, timeout: Duration) async -> Bool { false }
    public func exitCode(_ id: String) async -> Int32? { nil }
    public var volumeStore: (any EngineVolumeServing)? { nil }
    public var imageStore: (any EngineImageServing)? { nil }
}

/// `RuntimeInfo.capabilities` for volume and image management, beyond the
/// container ones. "volumes" (mounting, listing, creating, inspecting and
/// removing named volumes) and "images" (listing, inspecting and pulling)
/// are the base; the rest are each one more operation.
public enum ResourceCapability {
    public static let imageRemove = "image-remove"  // rmi and image prune
    public static let imageTag = "image-tag"
    public static let imagePush = "image-push"
    public static let imageSave = "image-save"
    public static let imageLoad = "image-load"
    public static let build = "build"
    public static let volumePrune = "volume-prune"
    public static let volumeClone = "volume-clone"  // CloneVolume / CommitVolumeClone
}

public struct EngineProbe: Sendable, Equatable {
    public var available: Bool
    public var reason = ""
    public var version = ""
    public var endpoint = ""
    /// Live capabilities for engines that can vary with the active worker build.
    public var capabilities: [String]?

    public init(
        available: Bool, reason: String = "", version: String = "", endpoint: String = "", capabilities: [String]? = nil
    ) {
        self.available = available
        self.reason = reason
        self.version = version
        self.endpoint = endpoint
        self.capabilities = capabilities
    }
}

/// First-class execution modes: fast shared-VM containers (`hvf`) vs
/// 1-microVM-per-workload isolated sandboxes (`sandbox`).
public enum RuntimeMode: String, CaseIterable, Sendable {
    case container
    case sandbox

    public var engineName: String {
        switch self {
        case .container: return "hvf"
        case .sandbox: return "sandbox"
        }
    }

    public var summary: String {
        switch self {
        case .container: return "Fast shared Linux microVM (hvf — Docker API, BuildKit, 10-tool caches)"
        case .sandbox: return "Isolated 1-microVM-per-workload sandbox (ephemeral rootfs, checkpoints, egress control)"
        }
    }

    public init?(engineName: String) {
        switch EngineRegistry.canonicalName(engineName) {
        case "hvf": self = .container
        case "sandbox": self = .sandbox
        default: return nil
        }
    }
}

// MARK: - Persisted configuration

/// `~/.micropod/runtimes.json` (`MICROPOD_RUNTIMES_CONFIG` overrides the
/// path). Written by `SetDefaultRuntime` / `UpdateRuntime`, and first by
/// `InstallOrigin.resolve`, which pins `defaultOrigin`.
public struct EngineConfig: Codable, Sendable, Equatable {
    public struct Engine: Codable, Sendable, Equatable {
        public var enabled: Bool?
        public var endpoint: String?
    }

    public var `default`: String?
    public var engines: [String: Engine] = [:]
    /// `InstallOrigin` raw value: "fresh-install" makes hvf the default and
    /// the Apple runtime opt-in; "existing-install" (or none) keeps Apple.
    /// It records how the install began, not who set `default`.
    public var defaultOrigin: String?
    /// The default `micropod setup --make-default` replaced when it made the
    /// engine the default (`EngineRegistry.makeDefault(fromSetup:)`):
    /// `micropod runtime use <previousDefault>` puts it back. Present only
    /// while `default` is the one setup chose; choosing a default any other
    /// way removes it. 0.14.4 and earlier read past the key (and drop it
    /// when they write the file).
    public var previousDefault: String?

    public init(
        default: String? = nil, engines: [String: Engine] = [:], defaultOrigin: String? = nil,
        previousDefault: String? = nil
    ) {
        self.default = `default`
        self.engines = engines
        self.defaultOrigin = defaultOrigin
        self.previousDefault = previousDefault
    }

    /// Every key is optional: a hand-written `{"default": "hvf"}` is a
    /// valid file, not an empty configuration.
    public init(from decoder: any Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        self.default = try container.decodeIfPresent(String.self, forKey: .default)
        engines = try container.decodeIfPresent([String: Engine].self, forKey: .engines) ?? [:]
        defaultOrigin = try container.decodeIfPresent(String.self, forKey: .defaultOrigin)
        previousDefault = try container.decodeIfPresent(String.self, forKey: .previousDefault)
    }

    public var origin: InstallOrigin? { defaultOrigin.flatMap(InstallOrigin.init(rawValue:)) }

    /// "docker" is opt-in so an existing Docker Desktop's containers don't
    /// appear in `ps` until asked for; everything else defaults on, except
    /// Apple on a fresh install (`appleEnabledByDefault`).
    static let enabledByDefault: Set<String> = ["apple", "sandbox"]

    /// Apple's runtime is opt-in on a fresh install: `runtime enable apple`,
    /// `runtime use apple` or `MICROPOD_LEGACY_APPLE=1` turns it on.
    var appleEnabledByDefault: Bool { origin != .fresh }

    func isEnabled(_ name: String) -> Bool {
        if let explicit = engines[name]?.enabled { return explicit }
        if name == "apple" { return appleEnabledByDefault }
        return Self.enabledByDefault.contains(name)
    }

    /// The default when neither `MICROPOD_DEFAULT_RUNTIME` nor the file
    /// names one: hvf for a fresh install, else Apple.
    var implicitDefault: String { origin == .fresh ? InstallOrigin.freshDefaultRuntime : "apple" }

    static func url(environment: [String: String]) -> URL {
        InstallOrigin.configURL(environment: environment)
    }

    /// runtimes.json as one read found it.
    enum Read: Equatable {
        /// There is no file: every setting is its default.
        case missing
        case config(EngineConfig)
        /// The file is there but cannot be read or does not decode (why):
        /// half-written (`jq … > runtimes.json` truncates it first), or a
        /// hand edit with a stray comma. Not an empty configuration.
        case unreadable(String)
    }

    static func read(from url: URL) -> Read {
        let data: Data
        do {
            data = try Data(contentsOf: url)
        } catch {
            var info = stat()
            if lstat(url.path, &info) != 0, errno == ENOENT { return .missing }
            return .unreadable("cannot be read: \(error.localizedDescription)")
        }
        guard !data.isEmpty else { return .unreadable("is empty") }
        do {
            return .config(try JSONDecoder().decode(EngineConfig.self, from: data))
        } catch {
            return .unreadable("does not parse: \(Self.reason(error))")
        }
    }

    /// A decoding error as the place and what is wrong there, not
    /// Foundation's "isn't in the correct format".
    static func reason(_ error: any Error) -> String {
        guard let decoding = error as? DecodingError else { return error.localizedDescription }
        let context: DecodingError.Context
        switch decoding {
        case .dataCorrupted(let found), .keyNotFound(_, let found), .typeMismatch(_, let found),
            .valueNotFound(_, let found):
            context = found
        @unknown default: return error.localizedDescription
        }
        let underlying = (context.underlyingError as NSError?)?.userInfo[NSDebugDescriptionErrorKey] as? String
        let detail = underlying ?? context.debugDescription
        let path = context.codingPath.map(\.stringValue).joined(separator: ".")
        return path.isEmpty ? detail : "\(path): \(detail)"
    }

    /// The file's configuration; every default when there is none or it
    /// does not decode (one-shot readers: a registry keeps the last one
    /// that did).
    static func load(from url: URL) -> EngineConfig {
        if case .config(let config) = read(from: url) { return config }
        return EngineConfig()
    }

    /// Writes the file whole beside `url` and renames it into place, and
    /// returns that file's stamp, taken before the rename (which keeps it):
    /// the stamp is this write's even when another process replaces the
    /// file right after it, never the other process's.
    @discardableResult
    func save(to url: URL) throws -> EngineRegistry.ConfigStamp? {
        let directory = url.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        let staged = directory.appendingPathComponent(".\(url.lastPathComponent).\(getpid()).\(UUID().uuidString)")
        do {
            try encoder.encode(self).write(to: staged)
        } catch {
            // A write cut short (a full disk) leaves no staged file behind.
            unlink(staged.path)
            throw error
        }
        let stamp = EngineRegistry.ConfigStamp.of(staged)
        guard rename(staged.path, url.path) == 0 else {
            let code = errno
            unlink(staged.path)
            throw POSIXError(POSIXErrorCode(rawValue: code) ?? .EIO)
        }
        return stamp
    }
}

// MARK: - Registry

/// Process-wide engine set + config. The non-apple engines live here (not in
/// `RuntimeServices`) because they must survive the apple backend's
/// CLI→native swaps: sandbox sessions are owned by this process.
///
/// The configuration follows `runtimes.json` on disk: another process
/// changing it (`micropod runtime use hvf`, `micropod setup --headless`, a
/// rig cutover) is read on the next read after it, so a long-lived API (the
/// app's, a LaunchAgent's) never answers for a default runtime the Mac no
/// longer has: a client that runs `micropod runtime use hvf` and then pings
/// sees hvf. A file that is there but does not decode (half-written, or a
/// hand edit with a stray comma) is not adopted: the last configuration
/// that decoded stays in use, it is said once, and nothing is written over
/// it. Only a missing file resets every setting.
public final class EngineRegistry: Sendable {
    public static let shared = EngineRegistry()

    private struct State {
        /// The last configuration that decoded (every default when none has).
        var config: EngineConfig
        var docker: DockerEngine
        var hvf: HVFEngine
        /// The file as last examined (nil: there was none): `config`'s, or
        /// one that did not decode, so it is not parsed again until it
        /// changes.
        var stamp: ConfigStamp?
        var checkedAt: ContinuousClock.Instant
    }

    /// Identity and change time of `runtimes.json`: a rename-into-place
    /// (`save` writes atomically) changes the inode, an edit the mtime.
    struct ConfigStamp: Equatable, Sendable {
        var device: Int32
        var inode: UInt64
        var size: Int64
        var seconds: Int
        var nanoseconds: Int

        static func of(_ url: URL) -> ConfigStamp? {
            var info = stat()
            guard stat(url.path, &info) == 0 else { return nil }
            return ConfigStamp(
                device: info.st_dev, inode: info.st_ino, size: info.st_size, seconds: info.st_mtimespec.tv_sec,
                nanoseconds: info.st_mtimespec.tv_nsec)
        }
    }

    private let state: Mutex<State>
    /// Held across a change's read, edit and write of `runtimes.json`, so
    /// two changes in this process never write over each other; the lock
    /// file (`withFileLock`) does the same across processes.
    private let writing = Mutex(())
    /// How long a change waits for another process's change to finish.
    private let lockWait: Duration
    /// How often a read may look at `runtimes.json` again: every read by
    /// default (one `stat`); a longer interval only where reads are hot and
    /// staleness is harmless.
    private let refreshInterval: Duration
    /// Says that `runtimes.json` did not decode, once per version of it.
    private let log: @Sendable (String) -> Void
    private let configURL: URL
    private let dockerEnvironment: [String: String]
    /// `MICROPOD_DEFAULT_RUNTIME` overrides the persisted default (CI jobs).
    private let envDefault: String?
    /// `MICROPOD_LEGACY_APPLE=1` enables the Apple runtime whatever the
    /// configuration says (a fresh install makes it opt-in).
    private let legacyApple: Bool
    /// Where a docker engine endpoint must not point: the hvf machine's
    /// socket and the canonical link (`update`).
    private let machineSockets: (machine: URL, canonical: URL)
    public let sandbox: SandboxEngine
    private let ci: DockerEngine

    /// Where a read or a change of `runtimes.json` stands; tests hold one
    /// there to interleave another.
    enum Checkpoint: Sendable {
        /// A read has read the file and not yet adopted it.
        case read
        /// A change has written the file and not yet adopted it.
        case written
    }
    private let checkpoint: @Sendable (Checkpoint) -> Void

    public convenience init(
        environment: [String: String] = ProcessInfo.processInfo.environment,
        sandbox: SandboxEngine = SandboxEngine(), refreshInterval: Duration = .zero,
        log: @escaping @Sendable (String) -> Void = EngineRegistry.stderrLog
    ) {
        self.init(
            environment: environment, sandbox: sandbox, refreshInterval: refreshInterval, log: log,
            checkpoint: { _ in })
    }

    init(
        environment: [String: String], sandbox: SandboxEngine, refreshInterval: Duration,
        log: @escaping @Sendable (String) -> Void, checkpoint: @escaping @Sendable (Checkpoint) -> Void,
        lockWait: Duration = .seconds(5)
    ) {
        configURL = EngineConfig.url(environment: environment)
        self.refreshInterval = refreshInterval
        self.lockWait = lockWait
        self.log = log
        self.checkpoint = checkpoint
        dockerEnvironment = environment.filter { $0.key == "DOCKER_HOST" || $0.key == "DOCKER_API_VERSION" }
        let stamp = ConfigStamp.of(configURL)
        var config = EngineConfig()
        switch EngineConfig.read(from: configURL) {
        case .missing: break
        case .config(let read): config = read
        case .unreadable(let why): log(Self.notAdopted(configURL, why, keeping: nil))
        }
        envDefault = environment["MICROPOD_DEFAULT_RUNTIME"]
        legacyApple = environment["MICROPOD_LEGACY_APPLE"] == "1"
        machineSockets = (
            HVFMachineLayout(environment: environment).dockerSocket,
            HVFMachineLayout.canonicalDockerSocket(environment: environment)
        )
        self.sandbox = sandbox
        ci = DockerEngine(worker: CIWorker(environment: environment))
        state = Mutex(
            State(
                config: config,
                docker: DockerEngine(endpoint: config.engines["docker"]?.endpoint, environment: environment),
                hvf: HVFEngine(environment: environment), stamp: stamp, checkedAt: .now))
    }

    public static let stderrLog: @Sendable (String) -> Void = { message in
        FileHandle.standardError.write(Data("micropod: \(message)\n".utf8))
    }

    /// The line said once for a `runtimes.json` that is there but does not
    /// decode; `keeping` is the default still in effect from the last file
    /// that did (nil: none has, in this process).
    static func notAdopted(_ url: URL, _ why: String, keeping: String?) -> String {
        let kept =
            keeping.map { "the configuration read before it stays in use (default \($0))" }
            ?? "every setting keeps its default until it does"
        return "\(url.path) \(why): \(kept); nothing is written over it until it decodes (fix it, or move it aside "
            + "to start over)"
    }

    /// Reads `runtimes.json` again when another process changed it: at most
    /// once per `refreshInterval`, and only when its stamp (one `stat`)
    /// differs, so a read almost never parses the file.
    private func refreshFromDisk() {
        let now = ContinuousClock.now
        let due = state.withLock { state -> Bool in
            guard now - state.checkedAt >= refreshInterval else { return false }
            state.checkedAt = now
            return true
        }
        guard due else { return }
        // Taken before the read: a change after it shows as a new stamp on
        // the next read, never as one this read claims to have seen.
        let stamp = ConfigStamp.of(configURL)
        guard state.withLock({ $0.stamp != stamp }) else { return }
        let read = EngineConfig.read(from: configURL)
        checkpoint(.read)
        let message = state.withLock { state -> String? in
            switch read {
            case .missing:
                adopt(EngineConfig(), stamp: stamp, into: &state)
            case .config(let config):
                adopt(config, stamp: stamp, into: &state)
            case .unreadable(let why):
                // Kept: the last configuration that decoded. Remembered: this
                // file, so it is parsed (and said) again only once it changes.
                state.stamp = stamp
                return Self.notAdopted(
                    configURL, why, keeping: Self.defaultName(config: state.config, environmentDefault: nil))
            }
            return nil
        }
        if let message { log(message) }
    }

    /// `config`, read from (or just written to) the file at `stamp`, as the
    /// one in use: the two always change together, under the one lock, so a
    /// configuration is never paired with another file's stamp.
    private func adopt(_ config: EngineConfig, stamp: ConfigStamp?, into state: inout State) {
        let endpoint = config.engines["docker"]?.endpoint
        if state.config.engines["docker"]?.endpoint != endpoint {
            state.docker = DockerEngine(endpoint: endpoint, environment: dockerEnvironment)
        }
        state.config = config
        state.stamp = stamp
    }

    public static let engineNames = ["apple", "docker", "sandbox", "ci", "hvf"]

    /// Normalizes ergonomic mode aliases (`container` -> `hvf`, `isolated`/`microvm` -> `sandbox`)
    /// so every CLI and API surface speaks both clean modes and concrete engine names.
    public static func canonicalName(_ raw: String) -> String {
        switch raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() {
        case "container", "containers": return "hvf"
        case "sandbox", "sandboxes", "isolated", "microvm": return "sandbox"
        default: return raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        }
    }

    public var config: EngineConfig {
        refreshFromDisk()
        return state.withLock { $0.config }
    }

    public var defaultName: String {
        Self.defaultName(config: config, environmentDefault: envDefault)
    }

    static func defaultName(config: EngineConfig, environmentDefault: String?) -> String {
        if let environmentDefault { return canonicalName(environmentDefault) }
        if let persisted = config.default { return canonicalName(persisted) }
        return config.implicitDefault
    }

    /// Whether the Apple runtime is enabled under `environment`'s
    /// configuration, without building a registry: the backend resolver
    /// asks before it pings Apple's apiserver.
    public static func appleEnabled(environment: [String: String]) -> Bool {
        let config = EngineConfig.load(from: EngineConfig.url(environment: environment))
        return appleEnabled(
            config: config, environmentDefault: environment["MICROPOD_DEFAULT_RUNTIME"],
            legacy: environment["MICROPOD_LEGACY_APPLE"] == "1")
    }

    static func appleEnabled(config: EngineConfig, environmentDefault: String?, legacy: Bool) -> Bool {
        if defaultName(config: config, environmentDefault: environmentDefault) == "apple" || legacy { return true }
        return config.isEnabled("apple")
    }

    /// The configuration's install origin (`InstallOrigin`), if pinned.
    public var origin: InstallOrigin? { config.origin }

    public var activeMode: RuntimeMode? { RuntimeMode(engineName: defaultName) }

    /// Whether a merged listing leaves Apple's runtime out without asking
    /// it: another engine is the default and Apple's is disabled or not
    /// installed. With Apple the default, or enabled and installed, it is
    /// asked as before (a stopped runtime is then skipped by its error, which
    /// a gated client answers without spawning).
    public func skipsApple(installed: @autoclosure () -> Bool) -> Bool {
        defaultName != "apple" && (!isEnabled("apple") || !installed())
    }

    public func isEnabled(_ rawName: String) -> Bool {
        let name = Self.canonicalName(rawName)
        if name == defaultName { return true }
        if name == "apple", legacyApple { return true }
        refreshFromDisk()
        return state.withLock { state in
            if let explicit = state.config.engines[name]?.enabled { return explicit }
            // Auto-enable HVF once installed on disk so users don't need a separate `runtime enable hvf`.
            if name == "hvf" { return state.hvf.machine.status().installed }
            return state.config.isEnabled(name)
        }
    }

    /// Non-apple engine by name (enabled or not).
    public func engine(_ rawName: String) -> (any RuntimeEngine)? {
        switch Self.canonicalName(rawName) {
        case "docker":
            refreshFromDisk()
            return state.withLock { $0.docker }
        case "ci": return ci
        case "sandbox": return sandbox
        case "hvf": return state.withLock { $0.hvf }
        default: return nil
        }
    }

    /// Enabled non-apple engines, in routing order (cheapest ownership
    /// check first: sandbox is in-memory, docker is one socket round trip).
    public func extraEngines() -> [any RuntimeEngine] {
        ["sandbox", "ci", "docker", "hvf"].filter(isEnabled).compactMap(engine)
    }

    public func setDefault(_ rawName: String, apple: any RuntimeEngine) async throws {
        let name = Self.canonicalName(rawName)
        guard Self.engineNames.contains(name) else {
            throw MicropodError.message("failedPrecondition: unknown runtime '\(rawName)'")
        }
        try await select(name, target: name == "apple" ? apple : engine(name)!)
    }

    /// `runtimes.json`'s default, whatever `MICROPOD_DEFAULT_RUNTIME` says:
    /// the one `micropod runtime use` and `setup --make-default` change.
    public var persistedDefault: String { Self.defaultName(config: config, environmentDefault: nil) }

    /// `MICROPOD_DEFAULT_RUNTIME`, when set: it wins over `runtimes.json` in
    /// every process that has it.
    public var environmentDefault: String? { envDefault.map(Self.canonicalName) }

    /// What `makeDefault(fromSetup:)` did.
    public enum SetupDefault: Sendable, Equatable {
        /// The engine was the default in `runtimes.json` already: nothing
        /// was written.
        case already
        /// The engine is the default now; `previous` was, and is recorded as
        /// `previousDefault` (`micropod runtime use <previous>` puts it back).
        case selected(previous: String)
    }

    /// `micropod setup --make-default`'s last step, once the engine it set
    /// up runs: the operator asked for it, so `rawName` becomes
    /// `runtimes.json`'s default whatever the file named, and the default it
    /// replaces is recorded as `previousDefault`. Decided on the file as it
    /// is when written, under the lock, so a change another process made
    /// just before is what is recorded, never lost.
    public func makeDefault(fromSetup rawName: String) async throws -> SetupDefault {
        let name = Self.canonicalName(rawName)
        guard name != "apple", Self.engineNames.contains(name), let target = engine(name) else {
            throw MicropodError.message("failedPrecondition: unknown runtime '\(rawName)'")
        }
        if persistedDefault == name { return .already }
        let probe = await target.probe()
        guard probe.available else {
            throw MicropodError.message("failedPrecondition: runtime '\(name)' unavailable: \(probe.reason)")
        }
        var outcome = SetupDefault.already
        try mutate { config in
            let current = Self.defaultName(config: config, environmentDefault: nil)
            if current == name { return false }
            config.previousDefault = current
            config.default = name
            config.engines[name, default: .init()].enabled = true
            outcome = .selected(previous: current)
            return true
        }
        return outcome
    }

    private func select(_ name: String, target: any RuntimeEngine) async throws {
        let probe = await target.probe()
        guard probe.available else {
            throw MicropodError.message("failedPrecondition: runtime '\(name)' unavailable: \(probe.reason)")
        }
        try mutate { config in
            config.default = name
            // Chosen with `runtime use`: no longer the one setup replaced.
            config.previousDefault = nil
            config.engines[name, default: .init()].enabled = true
            return true
        }
    }

    public func update(_ rawName: String, enabled: Bool?, endpoint: String?) throws {
        let name = Self.canonicalName(rawName)
        guard Self.engineNames.contains(name) else {
            throw MicropodError.message("failedPrecondition: unknown runtime '\(rawName)'")
        }
        if enabled == false, name == defaultName {
            throw MicropodError.message(
                "failedPrecondition: '\(name)' is the default runtime — set another default first")
        }
        if let endpoint, !endpoint.isEmpty {
            guard name == "docker" else {
                throw MicropodError.message("invalidArgument: runtime '\(name)' has no configurable endpoint")
            }
            if case .unix(let path) = try DockerClient.Endpoint.parse(endpoint),
                let refusal = Self.ownSocketRefusal(
                    path, machineSocket: machineSockets.machine,
                    canonicalLinks: [
                        machineSockets.canonical,
                        URL(fileURLWithPath: NSString("~/.micropod/docker.sock").expandingTildeInPath),
                    ])
            {
                throw MicropodError.message("invalidArgument: \(refusal)")
            }
        }
        // A new endpoint takes effect as the change is adopted (`adopt`).
        try mutate { config in
            if let enabled { config.engines[name, default: .init()].enabled = enabled }
            if let endpoint {
                config.engines[name, default: .init()].endpoint = endpoint.isEmpty ? nil : endpoint
            }
            return true
        }
    }

    /// Why a `docker` engine endpoint at `path` would only reach micropod
    /// itself: the hvf machine's socket, or a canonical link to a machine
    /// (both are the hvf runtime already), or the Docker shim's socket in
    /// the canonical place (it fronts the Apple runtime). Paths compare with
    /// symlinks resolved, so `/tmp/x` and `/private/tmp/x` are one socket.
    static func ownSocketRefusal(_ path: String, machineSocket: URL, canonicalLinks: [URL]) -> String? {
        let machine =
            "that is the micropod machine's own socket — it is the hvf runtime already "
            + "(`micropod runtime use hvf`; `micropod docker install` gives the docker CLI a context for it)"
        if HVFBuilderSetup.sameEndpoint("unix://" + path, "unix://" + machineSocket.path) { return machine }
        // The link's own path, its directory resolved: not what it points at.
        func spelled(_ path: String) -> String {
            let url = URL(fileURLWithPath: path)
            return (HVFBuilderSetup.resolvedPath(url.deletingLastPathComponent().path) as NSString)
                .appendingPathComponent(url.lastPathComponent)
        }
        for link in canonicalLinks where spelled(path) == spelled(link.path) {
            var info = stat()
            guard lstat(link.path, &info) == 0 else {
                return "that is micropod's own Docker socket path (\(link.path)): the hvf machine links it and the "
                    + "Docker shim serves it"
            }
            if info.st_mode & S_IFMT == S_IFLNK { return machine }
            return "that is micropod's own Docker shim — it already fronts the apple runtime"
        }
        return nil
    }

    /// Changes `runtimes.json` as it is on disk now, so a change another
    /// process made since the last read is kept, not overwritten with this
    /// one's old copy; `body` returns false when there is nothing to write.
    /// The read, the edit and the write hold this process's `writing` lock
    /// and the lock file every process's change takes (`withFileLock`), so
    /// the CLI's change and the API's never cross. A file that is there but
    /// does not decode is never written over: the change is refused with
    /// the file's path and what is wrong with it, and the last
    /// configuration that decoded stays in use.
    private func mutate(_ body: (inout EngineConfig) -> Bool) throws {
        try writing.withLock { _ in
            try Self.withFileLock(Self.lockURL(for: configURL), guarding: configURL, wait: lockWait) {
                try change(body)
            }
        }
    }

    /// `mutate`'s read, edit and write, under both locks.
    private func change(_ body: (inout EngineConfig) -> Bool) throws {
        let stamp = ConfigStamp.of(configURL)
        var config: EngineConfig
        switch EngineConfig.read(from: configURL) {
        case .missing: config = EngineConfig()
        case .config(let read): config = read
        case .unreadable(let why):
            throw MicropodError.message(
                "failedPrecondition: \(configURL.path) \(why); nothing was changed: fix the file (or move it "
                    + "aside to start over) and try again")
        }
        guard body(&config) else {
            state.withLock { adopt(config, stamp: stamp, into: &$0) }
            return
        }
        let written = try config.save(to: configURL)
        checkpoint(.written)
        // The configuration and the stamp of the file it was written as,
        // together: a read that raced this one may have stored an older
        // file's configuration, but never with this file's stamp, so the
        // next read reads this file again.
        state.withLock { adopt(config, stamp: written, into: &$0) }
    }

    /// `runtimes.json`'s lock file, beside it: `.runtimes.json.lock`.
    static func lockURL(for url: URL) -> URL {
        url.deletingLastPathComponent().appendingPathComponent(".\(url.lastPathComponent).lock")
    }

    /// Runs `body` holding an exclusive `flock` on `lock`, which every
    /// process's change of `config` takes. The lock file is created 0600
    /// and never deleted: one removed while another process waits on it
    /// would let two changes each hold a lock, on two files. Waits at most
    /// `wait` for another holder, then refuses with nothing changed.
    static func withFileLock<T>(_ lock: URL, guarding config: URL, wait: Duration, _ body: () throws -> T) throws
        -> T
    {
        try FileManager.default.createDirectory(
            at: lock.deletingLastPathComponent(), withIntermediateDirectories: true)
        let descriptor = open(lock.path, O_RDWR | O_CREAT | O_CLOEXEC | O_NOFOLLOW, 0o600)
        guard descriptor >= 0 else {
            throw MicropodError.message(
                "failedPrecondition: cannot open \(lock.path): \(String(cString: strerror(errno))); nothing was "
                    + "changed")
        }
        defer { close(descriptor) }
        let deadline = ContinuousClock.now + wait
        while flock(descriptor, LOCK_EX | LOCK_NB) != 0 {
            let code = errno
            guard code == EWOULDBLOCK || code == EINTR else {
                throw MicropodError.message(
                    "failedPrecondition: cannot lock \(lock.path): \(String(cString: strerror(code))); nothing was "
                        + "changed")
            }
            guard ContinuousClock.now < deadline else {
                throw MicropodError.message(
                    "unavailable: another process is changing \(config.path) (\(lock.path) stayed locked for "
                        + "\(spoken(wait))); nothing was changed: try again")
            }
            usleep(10_000)
        }
        defer { flock(descriptor, LOCK_UN) }
        return try body()
    }

    /// "5 s", or "250 ms" for less than whole seconds.
    static func spoken(_ duration: Duration) -> String {
        let (seconds, attoseconds) = duration.components
        let milliseconds = seconds * 1000 + attoseconds / 1_000_000_000_000_000
        return milliseconds % 1000 == 0 ? "\(milliseconds / 1000) s" : "\(milliseconds) ms"
    }

    /// `ListRuntimes` payload; `apple` is the live apple engine.
    public func describe(apple: any RuntimeEngine) async -> Micropod_V1_ListRuntimesResponse {
        let defaultName = self.defaultName
        let engines: [any RuntimeEngine] = [apple] + ["docker", "sandbox", "ci", "hvf"].compactMap(engine)
        var infos: [Micropod_V1_RuntimeInfo] = []
        for engine in engines {
            let probe = await engine.probe()
            infos.append(
                Micropod_V1_RuntimeInfo.with {
                    $0.name = engine.name
                    $0.kind = engine.kind
                    $0.description_p = engine.summary
                    $0.available = probe.available
                    $0.reason = probe.reason
                    $0.version = probe.version
                    $0.endpoint = probe.endpoint
                    $0.default = engine.name == defaultName
                    $0.enabled = isEnabled(engine.name)
                    $0.capabilities = probe.capabilities ?? engine.capabilities
                })
        }
        return Micropod_V1_ListRuntimesResponse.with {
            $0.runtimes = infos
            $0.default = defaultName
        }
    }
}

// MARK: - Apple engine

/// The existing backend (native XPC or CLI) presented as an engine.
public struct AppleEngine: RuntimeEngine {
    public let services: RuntimeServices
    /// Whether the `container` CLI is on disk; injectable for tests.
    private let cliInstalled: @Sendable () -> Bool
    public var name: String { "apple" }
    public var kind: String { "vm" }
    public var summary: String { "Apple container runtime — one micro-VM per container" }
    public var capabilities: [String] {
        [
            "run", "create", "start", "stop", "restart", "kill", "delete", "exec", "logs", "stats", "ports",
            "volumes", "networks", "export", "copy", "images", ResourceCapability.imageRemove,
            ResourceCapability.imageTag, ResourceCapability.imagePush, ResourceCapability.imageSave,
            ResourceCapability.imageLoad, ResourceCapability.build, ResourceCapability.volumePrune,
            ResourceCapability.volumeClone,
        ]
    }
    public var containers: any ContainerServing { services.containers }
    public var logs: any LogStreaming { services.logs }
    public var stats: (any StatsSampling)? { services.stats }

    /// The `container` CLI a CLI-backed probe looks for; injectable for tests.
    private let cliPath: String
    /// Whether the runtime keeps a bundle for a container id on disk,
    /// answered without the runtime; injectable for tests.
    private let bundleOnDisk: @Sendable (String) -> Bool

    public init(
        services: RuntimeServices, cliInstalled: @escaping @Sendable () -> Bool = AppleEngine.cliIsInstalled,
        cliPath: String = AppleEngine.defaultCLIPath(),
        bundleOnDisk: @escaping @Sendable (String) -> Bool = AppleEngine.bundleIsOnDisk
    ) {
        self.services = services
        self.cliInstalled = cliInstalled
        self.cliPath = cliPath
        self.bundleOnDisk = bundleOnDisk
    }

    /// The runtime's default app root; it keeps each container as a bundle
    /// under `containers/<id>` there, while it runs and while it is stopped.
    public static let defaultAppRoot = FileManager.default.homeDirectoryForCurrentUser
        .appendingPathComponent("Library/Application Support/com.apple.container")

    /// A bundle for `id` under the default app root (a runtime started with
    /// another `--app-root` is not seen). Never a path outside it.
    @Sendable public static func bundleIsOnDisk(_ id: String) -> Bool {
        guard !id.isEmpty, id != ".", id != "..", !id.contains("/") else { return false }
        var isDirectory: ObjCBool = false
        let bundle = defaultAppRoot.appendingPathComponent("containers").appendingPathComponent(id)
        return FileManager.default.fileExists(atPath: bundle.path, isDirectory: &isDirectory) && isDirectory.boolValue
    }

    /// The runtime holds container `id` (it has its bundle), whether or not
    /// it is running.
    func keepsBundle(_ id: String) -> Bool { bundleOnDisk(id) }

    /// `MICROPOD_CONTAINER_CLI_PATH`, else `/usr/local/bin/container`.
    public static func defaultCLIPath() -> String {
        ProcessInfo.processInfo.environment["MICROPOD_CONTAINER_CLI_PATH"] ?? "/usr/local/bin/container"
    }

    /// The `container` CLI the default client would run is on disk.
    @Sendable public static func cliIsInstalled() -> Bool {
        ContainerExecutableLocator.isExecutableFile(ContainerExecutableLocator.resolve().path)
    }

    /// Reachable without a local CLI over XPC (native) or the managed
    /// gateway, else only through the CLI.
    public var isInstalled: Bool { services.kind != .cli || cliInstalled() }

    public func probe() async -> EngineProbe {
        let version = services.health?.apiServerVersion ?? ""
        // A CLI backend is still usable while the runtime daemon is up; the
        // native ping having succeeded is the strong signal.
        if services.kind == .native {
            return EngineProbe(available: true, version: version, endpoint: "xpc:com.apple.container.apiserver")
        }
        let cli = cliPath
        guard FileManager.default.isExecutableFile(atPath: cli) else {
            return EngineProbe(available: false, reason: "container CLI not found at \(cli)", endpoint: cli)
        }
        return EngineProbe(available: true, version: version, endpoint: cli)
    }

    public func owns(_ id: String) async -> Bool { true }
}

/// What an id-based call reaches when no enabled engine owns the id and
/// the Apple runtime is not asked: every call says it is not found, or,
/// when an engine gave no answer about it (`unanswered`), that it is
/// unavailable, so the caller tries again instead of forgetting it.
struct UnownedContainer: RuntimeEngine, ContainerServing, LogStreaming {
    let id: String
    let searched: [String]
    var unanswered: [String] = []

    var name: String { "none" }
    var kind: String { "none" }
    var summary: String { "no engine owns this container" }
    var capabilities: [String] { [] }
    var containers: any ContainerServing { self }
    var logs: any LogStreaming { self }
    var stats: (any StatsSampling)? { nil }
    func probe() async -> EngineProbe { EngineProbe(available: false, reason: summary) }
    func owns(_ id: String) async -> Bool { false }

    var notFound: MicropodError {
        guard unanswered.isEmpty else {
            return RuntimeRouter.noAnswer(about: id, from: unanswered, apple: "the Apple runtime is not enabled")
        }
        let where_ = searched.isEmpty ? "no runtime is enabled" : "not on \(searched.joined(separator: ", "))"
        return .message(
            "notFound: no such container '\(id)' (\(where_); the Apple runtime is not enabled: "
                + "`micropod runtime enable apple`)")
    }

    func list() async throws -> [Micropod_V1_Container] { [] }
    func inspect(_ id: String) async throws -> Data { throw notFound }
    func create(_ request: ContainerRunRequest) async throws -> String { throw notFound }
    func run(_ request: ContainerRunRequest) async throws -> String { throw notFound }
    func exec(_ request: ContainerExecRequest) async throws -> String { throw notFound }
    func execDetailed(_ request: ContainerExecRequest) async throws -> ContainerExecResult { throw notFound }
    func execAttached(_ request: ContainerExecRequest, stdin: FileHandle, stdout: FileHandle, stderr: FileHandle)
        async throws -> Int32
    { throw notFound }
    func start(_ id: String) async throws { throw notFound }
    func stop(_ id: String, timeout: Int) async throws { throw notFound }
    func restart(_ id: String) async throws { throw notFound }
    func stopAll() async throws {}
    func kill(_ id: String, signal: String) async throws { throw notFound }
    func delete(_ id: String, force: Bool) async throws { throw notFound }
    func deleteAll(force: Bool) async throws {}
    func prune() async throws -> String { "" }
    func export(_ id: String, to outputPath: String) async throws { throw notFound }
    func copy(from: String, to: String) async throws { throw notFound }
    func state(of id: String) async -> String { "unknown" }
    func stream(id: String, tail: Int?, boot: Bool) -> AsyncThrowingStream<LogLine, Error> {
        let error = notFound
        return AsyncThrowingStream { $0.finish(throwing: error) }
    }
    func tail(id: String, lines: Int, boot: Bool) async throws -> [LogLine] { throw notFound }
}

// MARK: - Router

/// `ContainerServing` over every enabled engine. `run`/`create` go to the
/// requested (or default) engine; id-based calls go to the engine that owns
/// the id, resolved sandbox → docker → apple; `list` merges all enabled
/// engines and stamps `Container.runtime`.
public struct RuntimeRouter: ContainerServing, LogStreaming, StatsSampling {
    public let apple: AppleEngine
    public let registry: EngineRegistry

    public init(apple: AppleEngine, registry: EngineRegistry) {
        self.apple = apple
        self.registry = registry
    }

    /// Engine for a new container.
    func target(_ request: ContainerRunRequest) async throws -> any RuntimeEngine {
        let name = request.runtime.map(EngineRegistry.canonicalName) ?? registry.defaultName
        if request.sandbox != nil && name != "sandbox" {
            throw MicropodError.unsupported("sandbox options need runtime 'sandbox', not '\(name)'")
        }
        if request.initImage != nil && name != "apple" {
            throw MicropodError.unsupported("init_image needs runtime 'apple', not '\(name)'")
        }
        if name == "apple" {
            guard registry.isEnabled("apple") else { throw Self.appleOptIn }
            return apple
        }
        guard let engine = registry.engine(name) else {
            throw MicropodError.message(
                "failedPrecondition: unknown runtime '\(name)' (known: \(EngineRegistry.engineNames.joined(separator: ", ")))"
            )
        }
        if let hvf = engine as? HVFEngine {
            let missing = hvf.machine.status().missing
            if !missing.isEmpty {
                throw MicropodError.message(
                    "failedPrecondition: the micropod machine is not set up (missing \(missing.joined(separator: ", "))): "
                        + "run `micropod setup`")
            }
        }
        guard registry.isEnabled(name) else {
            throw MicropodError.message(
                "failedPrecondition: runtime '\(name)' is disabled — enable it with UpdateRuntime")
        }
        let probe = await engine.probe()
        guard probe.available else {
            throw MicropodError.message("failedPrecondition: runtime '\(name)' unavailable: \(probe.reason)")
        }
        return engine
    }

    /// A call for the Apple runtime while it is not enabled (a fresh
    /// install makes it opt-in).
    public static let appleOptIn = MicropodError.message(
        "failedPrecondition: the Apple runtime is opt-in: `micropod runtime enable apple` turns it on "
            + "(`micropod runtime use apple` also makes it the default)")

    /// `RuntimeEngine.awaitStateChange` on the engine that owns `id`.
    public func awaitStateChange(_ id: String, timeout: Duration) async -> Bool {
        await owner(id).awaitStateChange(id, timeout: timeout)
    }

    /// Exit code reported by the engine that owns `id`, if available.
    public func exitCode(_ id: String) async -> Int32? {
        await owner(id).exitCode(id)
    }

    public func state(of id: String) async -> String {
        await owner(id).containers.state(of: id)
    }

    /// Engine that owns an existing container id. Each call probes the
    /// enabled engines (a guest round trip for hvf); a caller that observes
    /// one container repeatedly resolves it once.
    public func owner(_ id: String) async -> any RuntimeEngine {
        await resolve(id).engine
    }

    /// `owner`, with the engines asked before it that gave no answer about
    /// `id` (`ContainerOwnership.unknown`).
    func resolve(_ id: String) async -> (engine: any RuntimeEngine, unanswered: [String]) {
        let engines = registry.extraEngines()
        var unanswered: [String] = []
        for engine in engines {
            switch await engine.ownership(id) {
            case .holds: return (engine, unanswered)
            case .unknown: unanswered.append(engine.name)
            case .doesNotHold: continue
            }
        }
        // Apple's runtime is the fallback only when it may be asked: with it
        // disabled (a fresh install) an id no engine owns is not found,
        // rather than a `container` command against a runtime that is off.
        if registry.skipsApple(installed: apple.isInstalled) {
            return (UnownedContainer(id: id, searched: engines.map(\.name), unanswered: unanswered), unanswered)
        }
        return (apple, unanswered)
    }

    /// An id no engine claimed while `engines` gave no answer about it and
    /// Apple's runtime cannot be asked (`apple` says why): `unavailable`, so
    /// a client tries again rather than forgetting a container that may be
    /// running on an engine that is slow to answer.
    static func noAnswer(about id: String, from engines: [String], apple: String) -> MicropodError {
        .message(
            "unavailable: \(engines.joined(separator: ", ")) gave no answer about container '\(id)' and \(apple): "
                + "try again once \(engines.count == 1 ? "it answers" : "they answer")")
    }

    /// The Apple runtime is not running or cannot be reached: the errors
    /// `ConnectCodeMapping` classifies `unavailable` (`runtimeNotRunning`,
    /// a lost XPC channel, a missing `container` CLI, the CLI's own
    /// runtime-down output). Timeouts, decode failures, refusals and
    /// cancellation are not.
    static func appleRuntimeIsDown(_ error: any Error) -> Bool {
        if error is CancellationError { return false }
        return ConnectCodeMapping.code(for: error) == "unavailable"
    }

    static func require(_ engine: any RuntimeEngine, _ capability: String) throws {
        guard engine.capabilities.contains(capability) else {
            throw MicropodError.unsupported("runtime '\(engine.name)' does not support \(capability)")
        }
    }

    // MARK: ContainerServing

    public func list() async throws -> [Micropod_V1_Container] {
        var all: [Micropod_V1_Container] = []
        do {
            if !registry.skipsApple(installed: apple.isInstalled) {
                all = try await apple.containers.list().map { container in
                    var container = container
                    container.runtime = "apple"
                    return container
                }
            }
        } catch {
            // With another engine as the default, a stopped Apple runtime is
            // just one more best-effort engine: its absence must not hide
            // the default engine's containers. Any other Apple failure is
            // still the listing's failure.
            guard registry.defaultName != "apple", Self.appleRuntimeIsDown(error) else { throw error }
        }
        // Other engines are best-effort: a stopped Docker Desktop must not
        // fail the listing of containers that are running fine elsewhere.
        for engine in registry.extraEngines() {
            guard let listed = try? await engine.containers.list() else { continue }
            all += listed.map { container in
                var container = container
                container.runtime = engine.name
                return container
            }
        }
        return all
    }

    public func inspect(_ id: String) async throws -> Data {
        try await owner(id).containers.inspect(id)
    }

    public func create(_ request: ContainerRunRequest) async throws -> String {
        let engine = try await target(request)
        try Self.require(engine, "create")
        return try await engine.containers.create(try Self.cacheLabels(request, for: engine))
    }

    public func run(_ request: ContainerRunRequest) async throws -> String {
        let engine = try await target(request)
        return try await engine.containers.run(try Self.cacheLabels(request, for: engine))
    }

    /// `--cache`/`--cache-scope` as labels for engines other than hvf,
    /// which maps them itself (`HVFEngine.admit`).
    static func cacheLabels(_ request: ContainerRunRequest, for engine: any RuntimeEngine) throws
        -> ContainerRunRequest
    {
        engine.name == "hvf" ? request : try ContainerCacheOptions.admitted(request, runtime: engine.name)
    }

    public func exec(_ request: ContainerExecRequest) async throws -> String {
        try await owner(request.containerID).containers.exec(request)
    }

    public func execDetailed(_ request: ContainerExecRequest) async throws -> ContainerExecResult {
        try await owner(request.containerID).containers.execDetailed(request)
    }

    public func execAttached(_ request: ContainerExecRequest, stdin: FileHandle, stdout: FileHandle, stderr: FileHandle)
        async throws -> Int32
    {
        try Task.checkCancellation()
        let engine = await owner(request.containerID)
        try Task.checkCancellation()
        return try await engine.containers.execAttached(request, stdin: stdin, stdout: stdout, stderr: stderr)
    }

    public func start(_ id: String) async throws { try await owner(id).containers.start(id) }

    public func stop(_ id: String, timeout: Int) async throws {
        try await owner(id).containers.stop(id, timeout: timeout)
    }

    public func restart(_ id: String) async throws { try await owner(id).containers.restart(id) }

    public func stopAll() async throws {
        if !registry.skipsApple(installed: apple.isInstalled) { try await apple.containers.stopAll() }
        for engine in registry.extraEngines() { try? await engine.containers.stopAll() }
    }

    public func kill(_ id: String, signal: String) async throws {
        try await owner(id).containers.kill(id, signal: signal)
    }

    /// A delete no other engine claims falls back to the Apple runtime. When
    /// that runtime is not the default and is down, the id is not found, as
    /// `list` (which leaves a down non-default Apple runtime out) already
    /// says: a container whose runtime is not running is not in any
    /// listing, and "The container runtime is not running" (`unavailable`)
    /// told a client to retry the delete of a container that is gone
    /// forever. A Cuttlefish agent on an hvf machine whose Apple runtime is
    /// stopped retried seven such names every few minutes for a day
    /// (Gamma, 28-29 Nov 2026, 1,700 warnings).
    ///
    /// Only when every other engine said no: an engine that gave no answer
    /// (a serving hvf guest that did not answer, with the id not in its
    /// index) may hold the container, so the delete stays `unavailable` and
    /// is retried. Not found there let a Cuttlefish agent release the
    /// workspace of an attempt whose container was still running. Nor when
    /// the Apple runtime keeps a bundle for the id on disk: that container
    /// is Apple's, and the runtime's "not running" is still the answer.
    public func delete(_ id: String, force: Bool) async throws {
        let (engine, unanswered) = await resolve(id)
        do {
            try await engine.containers.delete(id, force: force)
        } catch {
            guard engine.name == apple.name, registry.defaultName != apple.name, Self.appleRuntimeIsDown(error) else {
                throw error
            }
            guard unanswered.isEmpty else {
                throw Self.noAnswer(
                    about: id, from: unanswered, apple: "the Apple runtime, not the default here, is not running")
            }
            // A bundle on disk is a container the stopped runtime still
            // holds: its own answer stands (start it, then delete). Gamma's
            // runner-pool queue kept one such name from before its move to
            // hvf; not found would have dropped it.
            guard !apple.keepsBundle(id) else { throw error }
            let searched = registry.extraEngines().map(\.name)
            let where_ = searched.isEmpty ? "no other runtime is enabled" : "not on \(searched.joined(separator: ", "))"
            throw MicropodError.message(
                "notFound: no such container '\(id)' (\(where_); the Apple runtime, not the default here, is not "
                    + "running: if the container is Apple's, start that runtime and delete it again)")
        }
    }

    public func deleteAll(force: Bool) async throws {
        if !registry.skipsApple(installed: apple.isInstalled) { try await apple.containers.deleteAll(force: force) }
        for engine in registry.extraEngines() { try? await engine.containers.deleteAll(force: force) }
    }

    public func prune() async throws -> String {
        var reports = registry.skipsApple(installed: apple.isInstalled) ? [] : [try await apple.containers.prune()]
        for engine in registry.extraEngines() {
            if let report = try? await engine.containers.prune(), !report.isEmpty {
                reports.append("\(engine.name): \(report)")
            }
        }
        return reports.joined(separator: "\n")
    }

    public func export(_ id: String, to outputPath: String) async throws {
        let engine = await owner(id)
        try Self.require(engine, "export")
        try await engine.containers.export(id, to: outputPath)
    }

    public func copy(from: String, to: String) async throws {
        // `id:path` on either side names the container.
        let ref = [from, to].first { !$0.hasPrefix("/") && !$0.hasPrefix(".") && $0.contains(":") }
        let id = ref.map { String($0.prefix { $0 != ":" }) }
        let engine: any RuntimeEngine = if let id { await owner(id) } else { apple }
        try Self.require(engine, "copy")
        try await engine.containers.copy(from: from, to: to)
    }

    // MARK: LogStreaming

    public func stream(id: String, tail: Int?, boot: Bool) -> AsyncThrowingStream<LogLine, Error> {
        AsyncThrowingStream { continuation in
            let task = Task {
                do {
                    for try await line in await owner(id).logs.stream(id: id, tail: tail, boot: boot) {
                        continuation.yield(line)
                    }
                    continuation.finish()
                } catch {
                    continuation.finish(throwing: error)
                }
            }
            continuation.onTermination = { _ in task.cancel() }
        }
    }

    public func tail(id: String, lines: Int, boot: Bool) async throws -> [LogLine] {
        try await owner(id).logs.tail(id: id, lines: lines, boot: boot)
    }

    // MARK: StatsSampling

    public func snapshot() async throws -> Micropod_V1_StatsSnapshot {
        try await snapshot(ids: [])
    }

    public func snapshot(ids: [String]) async throws -> Micropod_V1_StatsSnapshot {
        var merged = Micropod_V1_StatsSnapshot()
        do {
            if registry.skipsApple(installed: apple.isInstalled) {
                merged.sampledAt = ISO8601DateFormatter().string(from: Date())
            } else {
                merged = try await apple.stats?.snapshot(ids: ids) ?? merged
            }
        } catch {
            // As in `list`: a stopped Apple runtime is skipped when Apple is
            // not the default; any other Apple failure still surfaces.
            guard registry.defaultName != "apple", Self.appleRuntimeIsDown(error) else { throw error }
            merged.sampledAt = ISO8601DateFormatter().string(from: Date())
        }
        for engine in registry.extraEngines() {
            guard let sampler = engine.stats, let snap = try? await sampler.snapshot(ids: ids) else { continue }
            merged.containers += snap.containers
        }
        return merged
    }
}

extension RuntimeServices {
    /// These services with containers/logs/stats routed across every
    /// enabled engine. `volumes`, the XPC client and exit codes stay
    /// apple's: surfaces route volumes and images with `VolumeRouter` and
    /// `ImageRouter` over `router?.registry`.
    public func routed(through registry: EngineRegistry = .shared) -> RuntimeServices {
        guard router == nil else { return self }
        let router = RuntimeRouter(apple: AppleEngine(services: self), registry: registry)
        return RuntimeServices(
            kind: kind, containers: router, logs: router, stats: router, volumes: volumes,
            api: api, health: health, exitCodes: exitCodes, followsManagedSelection: followsManagedSelection)
    }

    /// The router when these services are routed, for engine management.
    public var router: RuntimeRouter? { containers as? RuntimeRouter }
}
