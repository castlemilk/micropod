import Darwin
import Foundation
import MicropodCore
import MicropodRuntime
import Network

// MicropodAPI — a local HTTP/1.1 and HTTP/2 (h2c) API over the same service
// layer the desktop app and MCP server use: REST, Connect, and gRPC over
// HTTP/2 (see HTTP2/). Docker-shaped routes where it makes sense:
//
//   GET  /health
//   GET  /v1/system                      status + disk usage
//   GET  /v1/containers                  list containers
//   POST /v1/containers                  run a container
//   POST /v1/containers/create           create without starting
//   POST /v1/containers/:id/{start,stop,restart,kill}
//   DELETE /v1/containers/:id
//   GET  /v1/containers/:id/logs?tail=N  SSE stream
//   GET  /v1/images                      list images
//   POST /v1/images/pull                 {reference}
//   DELETE /v1/images/:ref
//   GET  /v1/volumes                     list volumes
//   POST /v1/volumes                     create {name,size}
//   DELETE /v1/volumes/:name
//   GET  /v1/networks                    list networks
//   POST /v1/networks                    create {name,internal,subnet}
//   DELETE /v1/networks/:name
//   GET  /v1/stats                       latest resource snapshot
//   POST /v1/compose/up                  {path,profiles}
//   POST /v1/compose/down                {name}
//   POST /v1/exec                        {id,command,workdir,env}
//   POST /v1/system/update               trigger a background app update check (Sparkle)
//   GET  /v1/system/update               last-known updater status
//
// Environment: MICROPOD_API_PORT (default 45454), MICROPOD_CONTAINER_CLI_PATH.

@main
struct MicropodAPI {
    static func main() async {
        // First: anything written under ~/.micropod before it would make a
        // fresh install look like an existing one.
        InstallOrigin.resolve()
        // When spawned by the app, die with it — no orphaned apiserver.
        ParentDeathWatch.install()
        // Before anything opens a descriptor: launchd's soft limit (256)
        // is what the kept connections would otherwise share with every
        // listener, database and child (see `ConnectionPolicy`).
        let fileLimit = FileDescriptorLimit.raise()

        let port = UInt16(ProcessInfo.processInfo.environment["MICROPOD_API_PORT"] ?? "45454") ?? 45454

        let isolated = ProcessInfo.processInfo.environment["MICROPOD_ISOLATED_RUNTIME"] == "1"
        let identity: IsolatedRuntimeIdentity?
        let client: ContainerCLIClient
        do {
            if isolated {
                let account = try IsolatedRuntimeIdentity.readRootOwned()
                let configuration = try IsolatedRuntimeAPIConfiguration.read(identity: account)
                guard getuid() == account.serviceUID, geteuid() == account.serviceUID,
                    getgid() == account.serviceGID,
                    try await ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/launchctl")).run(
                        .init(arguments: ["managername"]), timeout: .seconds(5)
                    ).trimmingCharacters(in: .whitespacesAndNewlines) == "Background",
                    UInt32(
                        try await ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/launchctl")).run(
                            .init(arguments: ["manageruid"]), timeout: .seconds(5)
                        ).trimmingCharacters(in: .whitespacesAndNewlines)) == account.serviceUID
                else { throw MicropodError.message("The managed API is outside its dedicated service namespace") }
                let root = IsolatedRuntimePolicy.root.appendingPathComponent(
                    "apple/versions/" + configuration.selection.directoryName)
                try await ManagedRuntimeInstaller(root: IsolatedRuntimePolicy.root.appendingPathComponent("apple"))
                    .verify(
                        .init(
                            selection: configuration.selection,
                            files: AppleRuntimeRelease.payload(for: configuration.selection) ?? [:]))
                identity = account
                client = ContainerCLIClient(executableURL: root.appendingPathComponent("bin/container"))
            } else {
                identity = nil
                // Every `container` command this server runs first asks
                // whether Apple's runtime is known to be down (one XPC ping,
                // kept for 2 s): a down runtime costs no child per request.
                let appleLiveness = AppleRuntimeLiveness()
                appleLiveness.start()
                client = ContainerCLIClient().gated(by: appleLiveness)
            }
        } catch {
            fputs("Managed API identity verification failed: \(error.localizedDescription)\n", stderr)
            exit(1)
        }
        let runtime = await RuntimeBackendResolver.resolve(client: client)
        // Started before the runtime (or against an unverified apiserver):
        // re-resolve lazily and swap to native once it answers. The request
        // path never waits on more than a short ping for that.
        let holder = RuntimeHolder(
            initial: runtime,
            resolve: { await RuntimeBackendResolver.resolve(client: client, pingTimeout: .seconds(2)) })
        let api = APIHandlers(
            client: client,
            system: SystemService(client: client),
            images: ImageService(client: client),
            networks: NetworkService(client: client),
            compose: ComposeService(client: client),
            runtime: holder)

        let server = HTTPServer(
            port: port, policy: .init(environment: ProcessInfo.processInfo.environment, fileLimit: fileLimit),
            isolatedRuntime: isolated, cancellable: api.cancelsWithItsClient, handler: api.handle)
        do {
            if let identity {
                let gateway = IsolatedRuntimeGateway(identity: identity)
                try await server.startPrivateSocket()
                try gateway.start()
                // launchd owns this service; the GUI and root helper may exit.
                // Parked like the owner path below: a continuation that is
                // never resumed is reported as leaked.
                while true {
                    try await Task.sleep(for: .seconds(86_400))
                    withExtendedLifetime(gateway) {}
                }
            }
            let unixSockEnv = ProcessInfo.processInfo.environment["MICROPOD_API_SOCK"]
            let unixSockPath: String? =
                unixSockEnv == "off"
                ? nil
                : (unixSockEnv?.isEmpty == false
                    ? (unixSockEnv! as NSString).expandingTildeInPath
                    : FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(".micropod/api.sock").path)
            // Only a socket that is actually serving is advertised.
            var ownerSocket: String?
            if let unixSockPath { ownerSocket = await startOwnerSocket(server, path: unixSockPath) }
            // Registry logins' secrets, only to Micropod's signed code.
            var registrySocket: RegistryCredentialSocket?
            if let path = RegistryCredentialSocket.path() {
                let socket = RegistryCredentialSocket(path: path, store: api.registryCredentialStore)
                do {
                    try socket.start()
                    registrySocket = socket
                } catch {
                    fputs("Registry credentials socket unix://\(path) failed, not serving it: \(error)\n", stderr)
                }
            }
            try server.startListening()
            print(
                "Micropod API listening on http://127.0.0.1:\(port), http://[::1]:\(port)"
                    + (ownerSocket.map { ", unix://\($0)" } ?? "")
                    + " (cli: \(client.executableURL.path), backend: \(runtime.kind.rawValue))"
            )
            fflush(stdout)
            // Serve until killed. A continuation that is never resumed would
            // park this task too, but the runtime reports it as leaked.
            while true {
                try await Task.sleep(for: .seconds(86_400))
                withExtendedLifetime(registrySocket) {}
            }
        } catch {
            fputs("API failed to start: \(error)\n", stderr)
            exit(1)
        }
    }

    /// Serves the owner's private socket (`~/.micropod/api.sock`, or
    /// `MICROPOD_API_SOCK`), creating its directory 0700 when it does not
    /// exist yet. A socket that cannot be bound is logged as the failure it
    /// is and not served or advertised (nil); the loopback TCP API starts
    /// regardless, so clients fall back to it.
    static func startOwnerSocket(
        _ server: HTTPServer, path: String, log: (String) -> Void = { fputs($0 + "\n", stderr) }
    ) async -> String? {
        do {
            try HTTPServer.createPrivateDirectory(URL(fileURLWithPath: path).deletingLastPathComponent())
            try await server.startPrivateSocket(path: path, admission: .ownerOnly, keepAlive: true)
            return path
        } catch {
            log("API private socket unix://\(path) failed, not serving it: \(error.localizedDescription)")
            return nil
        }
    }
}

// MARK: - HTTP plumbing

enum HTTPMethod: String, Sendable {
    case get = "GET"
    case post = "POST"
    case put = "PUT"
    case patch = "PATCH"
    case delete = "DELETE"
    case options = "OPTIONS"
}

struct HTTPRequest: Sendable {
    let method: HTTPMethod
    let path: String
    let query: [String: String]
    let body: Data
    /// Request headers, lowercased keys.
    let headers: [String: String]

    func string(_ key: String) -> String { query[key] ?? "" }
}

enum HTTPResponse {
    /// A complete upstream HTTP response, including duplex upgrades.
    case relay(@Sendable (NWConnection) async -> Void)
    case json(Int, [String: Any])
    case text(Int, String)
    /// Raw body + content type — for byte-exact payloads like proto-JSON
    /// encodings and Connect error objects.
    case data(Int, String, Data)
    case stream(Int, String, AsyncStream<Data>)
    /// Raw duplex take-over: the head is written, then the closure owns the
    /// connection until it returns (used by the guest vsock bridge).
    case bridge(Int, @Sendable (NWConnection) async -> Void)
}

/// The API's HTTP/1.1 server on Network.framework.
///
/// Connections persist (RFC 9112 §9.3) on the loopback TCP listener and the
/// owner's socket: after a reply framed by Content-Length the connection
/// reads the next request, including one already pipelined behind it. A
/// reply closes it instead (`Connection: close`) when the request asked to
/// close, is HTTP/1.0 without `keep-alive`, or was refused before a handler
/// (bad framing, the request guard, admission); when the listener serves one
/// request per connection (the managed runtime's internal socket); when the
/// server already keeps `ConnectionPolicy.maxKeptConnections`; or once it is
/// stopping. Streams, the vsock bridge and relays are delimited by the close
/// that ends them, as before — except a stream whose request asks for
/// chunked framing (`X-Micropod-Stream-Framing: chunked`, see
/// `HTTPStreamFraming`) on a connection that may persist: its body is sent
/// in chunks, ends with the zero-length chunk, and the connection then serves
/// the next request. See `ConnectionPolicy` for the timeouts.
///
/// A connection on those two listeners whose first bytes are the HTTP/2
/// prior-knowledge preface is handed to `HTTP2Engine` instead; its streams
/// reach the same `guardRejection`, `admissionClaim` and handler.
final class HTTPServer: @unchecked Sendable {
    let port: UInt16
    let handler: (HTTPRequest) async -> HTTPResponse
    let policy: ConnectionPolicy
    /// Kept connections per kind of listener (each bounded by
    /// `maxKeptConnections`), so loopback TCP and the internal socket, which
    /// other local processes reach, cannot take the owner socket's places.
    private let kept: KeptConnections
    private let ownerKept: KeptConnections

    /// This is the dedicated runtime account's API
    /// (`MICROPOD_ISOLATED_RUNTIME=1`): requests other than `/health` and
    /// maintenance go through `RuntimeAdmission`. Read once, at start-up,
    /// not from a freshly built environment per request.
    let isolatedRuntime: Bool
    /// The gate a request of the dedicated runtime's API claims before its
    /// handler runs (`admissionClaim`).
    let runtimeAdmission: RuntimeAdmission
    /// HTTP/2 with prior knowledge on the listeners that keep connections
    /// (the owner's socket, loopback TCP); nil when `MICROPOD_API_HTTP2=0`.
    let http2: HTTP2Engine?
    /// Whether a request's handler runs as its own task, cancelled when the
    /// client hangs up (on closing connections) or its `Connect-Timeout-Ms`
    /// passes (``UnaryCancellation``). Only unary calls this process answers
    /// itself qualify: a relayed or bridged request reads the connection
    /// after the handler returns, and a hangup watch would take its bytes.
    let cancellable: @Sendable (HTTPRequest) -> Bool

    init(
        port: UInt16, policy: ConnectionPolicy = .live,
        isolatedRuntime: Bool = getenv("MICROPOD_ISOLATED_RUNTIME").map { String(cString: $0) } == "1",
        runtimeAdmission: RuntimeAdmission = .shared,
        http2: HTTP2Limits? = nil, http2Enabled: Bool = HTTP2Limits.enabled(),
        cancellable: @escaping @Sendable (HTTPRequest) -> Bool = UnaryCancellation.applies,
        handler: @escaping (HTTPRequest) async -> HTTPResponse
    ) {
        self.port = port
        self.cancellable = cancellable
        self.handler = handler
        self.policy = policy
        self.isolatedRuntime = isolatedRuntime
        self.runtimeAdmission = runtimeAdmission
        self.kept = KeptConnections(limit: policy.maxKeptConnections)
        self.ownerKept = KeptConnections(limit: policy.maxKeptConnections)
        self.http2 = http2Enabled ? HTTP2Engine(limits: http2 ?? HTTP2Limits(policy: policy)) : nil
    }

    /// Connections the server currently keeps for another request.
    var keptConnections: Int { kept.count + ownerKept.count }

    /// Tests: runs after a chunked stream's last chunk went out and before
    /// its connection waits for the next request, to widen that window.
    var afterLastChunk: (@Sendable () async -> Void)?

    /// Loopback addresses the API listens on: IPv4 and IPv6, so
    /// `http://localhost:45454` works whichever family the client's resolver
    /// tries first (docs, SDK examples and the explorer use `localhost`).
    static let loopbackAddresses = ["127.0.0.1", "::1"]

    /// Who reaches a listener, and so whether `LocalRequestGuard` runs
    /// before a handler.
    enum Admission: Sendable, Equatable {
        /// Loopback TCP, which any local process and any browser page can
        /// reach; and the managed runtime's internal socket, whose gateway
        /// relays other callers' requests: the Host, Content-Type and
        /// Origin checks apply.
        case guarded
        /// The owner's private socket: 0600, verified to be this user's,
        /// unreachable from a browser, and with no TCP port to name in
        /// Host. The one listener the guard does not run on.
        case ownerOnly
    }

    /// `startListening`, then serves until the process ends.
    func run() async throws {
        try startListening()
        try await Task.sleep(for: .seconds(3600 * 24 * 365))
    }

    /// Starts the loopback TCP listeners and returns. `keepAlive`: serve
    /// more than one request per connection (see the type's comment).
    /// TCP for a loopback listener, with Nagle off: on a kept connection no
    /// close flushes the tail of a reply longer than one segment, so with
    /// Nagle on it would wait for the client's delayed ACK (100 ms or more).
    static func loopbackTCPParameters() -> NWParameters {
        let tcp = NWProtocolTCP.Options()
        tcp.noDelay = true
        return NWParameters(tls: nil, tcp: tcp)
    }

    func startListening(keepAlive: Bool = true) throws {
        // Loopback only: the API is unauthenticated and can launch privileged
        // workloads, so it must never be reachable from the network.
        // (`NWListener(using:on:)` alone binds every interface.)
        for address in Self.loopbackAddresses {
            let parameters = Self.loopbackTCPParameters()
            // Network.framework reserves a port per process across
            // addresses: without this the second (::1) listener fails
            // EADDRINUSE. Probed: another process still cannot bind either
            // address (with or without SO_REUSEADDR/SO_REUSEPORT), so this
            // opens no port-sharing hole.
            parameters.allowLocalEndpointReuse = true
            parameters.requiredLocalEndpoint = .hostPort(
                host: NWEndpoint.Host(address), port: NWEndpoint.Port(rawValue: port)!)
            let listener = try NWListener(using: parameters)
            listener.newConnectionHandler = { [weak self] connection in
                guard let self else { return }
                connection.start(queue: .global(qos: .userInitiated))
                self.startReading(connection, keepAlive: keepAlive)
            }
            let start = ListenerStart(address: address)
            listener.stateUpdateHandler = { [port] state in
                switch state {
                case .ready:
                    start.settle(.ready)
                case .failed(let error):
                    // IPv6 may be disabled on the host: the IPv4 listener
                    // still serves; say so instead of failing silently.
                    fputs("API listener \(address):\(port) failed: \(error)\n", stderr)
                    start.settle(.failed("\(error)", error))
                case .cancelled:
                    start.settle(.failed("cancelled", nil))
                default:
                    break
                }
            }
            listener.start(queue: .global(qos: .userInitiated))
            listeners.append(listener)
            listenerStarts.append(start)
        }
    }

    /// Returns once the listeners `startListening` started have each come up
    /// or failed. `NWListener` binds asynchronously, so a client that
    /// connects as soon as `startListening` returns can be refused; one that
    /// connects after this is accepted. Throws when the IPv4 loopback
    /// listener did not come up within `timeout` (IPv6 may be disabled on
    /// the host, so ::1 failing is only logged).
    func untilListening(timeout: DispatchTimeInterval = .seconds(10)) async throws {
        for start in listenerStarts {
            DispatchQueue.global().asyncAfter(deadline: .now() + timeout) {
                start.settle(.failed("not ready within \(timeout)", nil))
            }
            if case .failed(let reason, let error) = await start.outcome(), start.address == Self.loopbackAddresses[0] {
                throw ListenerFailure(address: start.address, port: port, reason: reason, error: error)
            }
        }
    }

    /// The IPv4 loopback listener did not come up.
    struct ListenerFailure: Error, CustomStringConvertible {
        let address: String
        let port: UInt16
        let reason: String
        /// The listener's own error; nil when it was cancelled or timed out.
        let error: NWError?

        /// Another socket holds the port (one picked as free can be taken
        /// before the listener binds it).
        var addressInUse: Bool { error == .posix(.EADDRINUSE) }
        var description: String { "API listener \(address):\(port) did not come up: \(reason)" }
    }

    /// The first state a loopback listener settles in.
    private final class ListenerStart: @unchecked Sendable {
        enum Outcome: Sendable {
            case ready
            case failed(String, NWError?)
        }

        let address: String
        private let lock = NSLock()
        private var settled: Outcome?
        private var waiters: [CheckedContinuation<Outcome, Never>] = []

        init(address: String) { self.address = address }

        /// Records `outcome` unless one already was, and wakes the waiters.
        func settle(_ outcome: Outcome) {
            let woken = lock.withLock { () -> [CheckedContinuation<Outcome, Never>] in
                guard settled == nil else { return [] }
                settled = outcome
                defer { waiters = [] }
                return waiters
            }
            for waiter in woken { waiter.resume(returning: outcome) }
        }

        func outcome() async -> Outcome {
            await withCheckedContinuation { continuation in
                let known = lock.withLock { () -> Outcome? in
                    if let settled { return settled }
                    waiters.append(continuation)
                    return nil
                }
                if let known { continuation.resume(returning: known) }
            }
        }
    }

    private var listenerStarts: [ListenerStart] = []

    /// Creates `directory` (and any missing parents) 0700 whatever the
    /// umask. One that already exists keeps its mode.
    static func createPrivateDirectory(_ directory: URL) throws {
        try FileManager.default.createDirectory(
            at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
    }

    /// Serves `path`, a Unix socket only this user may open (0600, and
    /// checked to be this user's socket once bound). By default it is the
    /// managed runtime's internal socket, whose requests stay `guarded`.
    /// Throws, serving nothing, when the socket cannot be bound or protected,
    /// or when another live process serves `path`: only a stale socket file
    /// is replaced, so a second API (a test, a scratch server) never takes
    /// the path from the one already running there.
    ///
    /// `keepAlive` is off by default, for the internal socket: its gateway
    /// (`IsolatedRuntimeGateway`) checks the caller's capability on a
    /// connection's first request head only, strips it, and then relays
    /// bytes. A second request on that connection would arrive unchecked,
    /// so this listener must answer one request per connection and close.
    func startPrivateSocket(
        path: String = IsolatedRuntimeAPIConfiguration.internalSocketURL.path, admission: Admission = .guarded,
        keepAlive: Bool = false
    ) async throws {
        var existing = stat()
        if lstat(path, &existing) == 0 {
            guard existing.st_uid == getuid(), existing.st_mode & S_IFMT == S_IFSOCK else {
                throw MicropodError.message("The private API socket has another owner")
            }
            try Self.refuseLiveSocket(path)
            guard unlink(path) == 0 else {
                throw MicropodError.message("Could not replace the private API socket")
            }
        } else if errno != ENOENT {
            throw MicropodError.message("Could not inspect the private API socket")
        }
        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .unix(path: path)
        let listener = try NWListener(using: parameters)
        listener.newConnectionHandler = { [weak self] connection in
            guard let self else {
                connection.cancel()
                return
            }
            connection.start(queue: .global(qos: .userInitiated))
            self.startReading(connection, admission: admission, keepAlive: keepAlive)
        }
        listeners.append(listener)
        do {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                let once = PrivateListenerStart(continuation)
                listener.stateUpdateHandler = { state in
                    switch state {
                    case .ready:
                        if chmod(path, 0o600) == 0, Self.isOwnPrivateSocket(path) {
                            once.finish(.success(()))
                        } else {
                            once.finish(.failure(MicropodError.message("Could not protect the private API socket")))
                        }
                    case .failed(let error): once.finish(.failure(error))
                    case .cancelled: once.finish(.failure(MicropodError.message("Private API listener was cancelled")))
                    default: break
                    }
                }
                listener.start(queue: .global(qos: .userInitiated))
                DispatchQueue.global().asyncAfter(deadline: .now() + 10) {
                    once.finish(.failure(MicropodError.message("Private API listener readiness timed out")))
                }
            }
        } catch {
            // Never leave a listener behind that may still come up unannounced.
            listener.cancel()
            listeners.removeAll { $0 === listener }
            throw error
        }
    }

    /// Throws when a live process accepts connections on `path`: replacing
    /// its socket file would leave that server running unreachable.
    static func refuseLiveSocket(_ path: String) throws {
        guard let pid = RuntimeUnixSocket.listeningPeerPID(path) else { return }
        let owner = pid > 0 ? "pid \(pid)" : "another process"
        throw MicropodError.message(
            "failedPrecondition: \(owner) is serving unix://\(path); refusing to replace its socket "
                + "(set MICROPOD_API_SOCK to another path, or to off)")
    }

    /// A socket of this user's that nobody else may open.
    static func isOwnPrivateSocket(_ path: String) -> Bool {
        var info = stat()
        return lstat(path, &info) == 0 && info.st_mode & S_IFMT == S_IFSOCK && info.st_uid == getuid()
            && info.st_mode & 0o077 == 0
    }

    private final class PrivateListenerStart: @unchecked Sendable {
        private let lock = NSLock()
        private var continuation: CheckedContinuation<Void, Error>?
        init(_ continuation: CheckedContinuation<Void, Error>) { self.continuation = continuation }
        func finish(_ result: Result<Void, Error>) {
            let pending = lock.withLock {
                let value = continuation
                continuation = nil
                return value
            }
            pending?.resume(with: result)
        }
    }

    private var listeners: [NWListener] = []

    /// Stops listening and closes the connections kept idle; one with a
    /// request in flight is answered and then closed.
    func stop() {
        for listener in listeners { listener.cancel() }
        listeners.removeAll()
        // HTTP/2 connections get GOAWAY first; each holds a kept place
        // until it closes.
        http2?.stop()
        for connection in kept.stop() + ownerKept.stop() { connection.cancel() }
    }

    /// One accepted connection and what its listener allows.
    private struct Peer: @unchecked Sendable {
        let connection: NWConnection
        let admission: Admission
        /// The listener serves more than one request per connection.
        let keepAlive: Bool
        /// Where its listener keeps connections.
        let kept: KeptConnections
        /// The connection's first bytes may be an HTTP/2 preface: a
        /// listener that keeps connections, outside the dedicated runtime's
        /// API (whose internal socket answers one request per connection).
        let allowsHTTP2: Bool
    }

    /// The read state of one request and its one timer: the keep-alive wait
    /// for the first byte of a request on a kept connection, then the
    /// request's `requestDeadline` and its `requestIdle` silence window. The
    /// timer and the receive loop race to finish the read; whichever wins
    /// first decides. Finishing cancels the timer, so a read that ended
    /// leaves nothing scheduled behind it (a pipelining client used to leave
    /// two or three timers per request, each holding its connection, for
    /// up to 120 s).
    private final class PendingRead: @unchecked Sendable {
        enum Expiry { case keepAlive, deadline, silence }
        enum Arrival { case finished, began, continuing }

        private let lock = NSLock()
        private let policy: ConnectionPolicy
        private let timer: DispatchSourceTimer
        private var finished = false
        /// The read of a connection's first request, whose first bytes may
        /// be an HTTP/2 preface instead.
        let first: Bool
        /// Waiting for the first byte of a request on a kept connection.
        private var idle: Bool
        private var keepAliveAt: DispatchTime?
        private var deadlineAt: DispatchTime?
        private var silenceAt: DispatchTime?
        /// When the timer is next due.
        private var due = DispatchTime.distantFuture
        private var onExpire: (@Sendable (Expiry) -> Void)?
        private let live: LiveCount

        init(
            policy: ConnectionPolicy, idle: Bool, first: Bool = false, live: LiveCount,
            onExpire: @escaping @Sendable (Expiry) -> Void
        ) {
            self.policy = policy
            self.idle = idle
            self.first = first
            self.live = live
            self.onExpire = onExpire
            timer = DispatchSource.makeTimerSource(queue: .global(qos: .userInitiated))
            let now = DispatchTime.now()
            if idle {
                keepAliveAt = now + policy.keepAliveIdle
            } else {
                deadlineAt = now + policy.requestDeadline
                silenceAt = now + policy.requestIdle
            }
            live.add(1)
            // Holds the read until it finishes; `finish` and expiry cancel
            // the timer, which releases this handler.
            timer.setEventHandler { [self] in fire() }
            lock.withLock { scheduleLocked() }
            timer.activate()
        }

        deinit { live.add(-1) }

        /// The earliest clock that applies now. Call with the lock held.
        private func scheduleLocked() {
            let next = (idle ? [keepAliveAt] : [deadlineAt, silenceAt]).compactMap { $0 }.min()
            guard let next, next < due else { return }
            due = next
            timer.schedule(deadline: next, leeway: .milliseconds(10))
        }

        private func fire() {
            lock.lock()
            guard !finished else { return lock.unlock() }
            let now = DispatchTime.now()
            let expiry: Expiry? =
                if idle {
                    keepAliveAt.map { $0 <= now } == true ? .keepAlive : nil
                } else if deadlineAt.map({ $0 <= now }) == true {
                    .deadline
                } else if silenceAt.map({ $0 <= now }) == true {
                    .silence
                } else {
                    nil
                }
            guard let expiry else {
                // A later silence window replaced the one this was due for.
                due = .distantFuture
                scheduleLocked()
                return lock.unlock()
            }
            finished = true
            let handler = onExpire
            onExpire = nil
            lock.unlock()
            timer.cancel()
            handler?(expiry)
        }

        /// Bytes arrived: `.began` when they are the first of a request on a
        /// kept connection (its own clocks start now), `.finished` when the
        /// timer settled it first. Every arrival opens a new silence window.
        func arrive() -> Arrival {
            lock.withLock {
                if finished { return .finished }
                let now = DispatchTime.now()
                silenceAt = now + policy.requestIdle
                guard idle else { return .continuing }
                idle = false
                keepAliveAt = nil
                deadlineAt = now + policy.requestDeadline
                scheduleLocked()
                return .began
            }
        }

        /// Marks the read finished; false if it already was.
        func finish() -> Bool {
            let won = lock.withLock {
                if finished { return false }
                finished = true
                onExpire = nil
                return true
            }
            if won { timer.cancel() }
            return won
        }
    }

    /// This server's reads whose timer may still fire (tests: nothing is
    /// left scheduled behind requests that were answered).
    let liveReads = LiveCount()

    /// A read whose expiry closes `peer` (keep-alive) or answers 408.
    private func pendingRead(_ peer: Peer, idle: Bool, first: Bool = false) -> PendingRead {
        PendingRead(policy: policy, idle: idle, first: first, live: liveReads) { [weak self] expiry in
            switch expiry {
            case .keepAlive:
                // No byte of another request came: close without a reply.
                peer.kept.release(peer.connection)
                peer.connection.cancel()
            case .deadline:
                self?.reject(peer.connection, status: 408, reason: "request not received in time")
            case .silence:
                self?.reject(peer.connection, status: 408, reason: "request incomplete: client went idle")
            }
        }
    }

    private func startReading(_ connection: NWConnection, admission: Admission = .guarded, keepAlive: Bool) {
        let peer = Peer(
            connection: connection, admission: admission, keepAlive: keepAlive,
            kept: admission == .ownerOnly ? ownerKept : kept, allowsHTTP2: keepAlive && http2 != nil && !isolatedRuntime
        )
        readRequest(peer, buffer: Data(), pending: pendingRead(peer, idle: false, first: true))
    }

    /// After a reply that kept the connection: the request already buffered
    /// behind it (pipelined) is served at once; otherwise the connection
    /// waits idle for the next one.
    private func readNext(_ peer: Peer, leftover: Data) {
        guard leftover.isEmpty else {
            peer.kept.release(peer.connection)
            let pending = pendingRead(peer, idle: false)
            if handleBuffered(peer, leftover, pending: pending) { return }
            readRequest(peer, buffer: leftover, pending: pending)
            return
        }
        guard peer.kept.park(peer.connection) else {
            peer.connection.cancel()
            return
        }
        readRequest(peer, buffer: Data(), pending: pendingRead(peer, idle: true))
    }

    private func readRequest(_ peer: Peer, buffer: Data, pending: PendingRead) {
        let connection = peer.connection
        connection.receive(minimumIncompleteLength: 1, maximumLength: 64 * 1024) {
            [weak self] data, _, isComplete, error in
            guard let self else {
                connection.cancel()
                return
            }
            self.received(
                peer, buffer: buffer, data: data, isComplete: isComplete, failed: error != nil, pending: pending)
        }
    }

    /// One receive's worth of a request: bytes to parse, or the peer gone.
    private func received(
        _ peer: Peer, buffer: Data, data: Data?, isComplete: Bool, failed: Bool, pending: PendingRead
    ) {
        let connection = peer.connection
        var newBuffer = buffer
        if let data, !data.isEmpty {
            switch pending.arrive() {
            case .finished:
                // The timer settled this read first (408, or an idle close).
                return
            case .began:
                // The next request on a kept connection: no longer idle.
                peer.kept.release(connection)
            case .continuing:
                break
            }
            newBuffer.append(data)
            if handleBuffered(peer, newBuffer, pending: pending) { return }
        }
        if isComplete || failed || data == nil || data?.isEmpty == true {
            // Peer closed (or the read failed) before a full request
            // arrived: say so if we can, then close. A kept connection
            // the client closed while idle just closes.
            guard pending.finish() else { return }
            peer.kept.release(connection)
            if !newBuffer.isEmpty && !failed {
                reject(connection, status: 400, reason: "request truncated")
            } else {
                connection.cancel()
            }
            return
        }
        readRequest(peer, buffer: newBuffer, pending: pending)
    }

    /// Parses what has arrived of the current request: true once it is
    /// settled (handed to `dispatch`, or refused and closing), false to read
    /// more. Bytes after the request are the next one's, kept for it.
    private func handleBuffered(_ peer: Peer, _ buffer: Data, pending: PendingRead) -> Bool {
        if pending.first, peer.allowsHTTP2, let http2 {
            switch HTTP2Preface.classify(buffer) {
            case .partial:
                // Read on: the request clocks keep running, so a client
                // that stops mid-preface still gets its 408.
                return false
            case .match:
                guard pending.finish() else { return true }
                http2.adopt(
                    peer.connection, initial: buffer, kind: peer.admission == .ownerOnly ? .owner : .tcp,
                    kept: peer.kept, context: http2Context(peer.admission))
                return true
            case .mismatch:
                break
            }
        }
        switch HTTPParser.parse(buffer) {
        case .incomplete:
            return false
        case .reject(let status, let reason):
            guard pending.finish() else { return true }
            reject(peer.connection, status: status, reason: reason)
            return true
        case .request(let request, let persistence, let consumed):
            guard pending.finish() else { return true }
            let leftover =
                consumed < buffer.count
                ? buffer.subdata(in: buffer.index(buffer.startIndex, offsetBy: consumed)..<buffer.endIndex) : Data()
            dispatch(request, peer: peer, persistence: persistence, leftover: leftover)
            return true
        }
    }

    /// Answers a request that never reached a handler and closes.
    private func reject(_ connection: NWConnection, status: Int, reason: String) {
        connection.send(
            content: HTTPRequestFraming.errorResponse(status: status, reason: reason),
            completion: .contentProcessed { _ in connection.cancel() })
    }

    /// Cross-site / DNS-rebinding defence, before any handler runs (see
    /// LocalRequestGuard): loopback Host, a non-simple Content-Type on
    /// mutations, and an allowlisted Origin when one is sent. Only the
    /// owner's private socket skips it (see `Admission`). The refusal to
    /// answer, or nil when the request may reach its handler. Every
    /// transport (HTTP/1.1, HTTP/2, gRPC) asks this one function.
    func guardRejection(_ request: HTTPRequest, admission: Admission) -> HTTPResponse? {
        guard admission == .guarded else { return nil }
        let verdict = LocalRequestGuard.evaluateAPI(
            method: request.method.rawValue, headers: request.headers, bodyLength: request.body.count,
            port: port, originAllowed: { _ in CORSPolicy.allowedOrigin(for: request) != nil })
        guard case .reject(let status, let reason) = verdict else { return nil }
        let code = status == 415 ? "invalid_argument" : "permission_denied"
        let body =
            (try? JSONSerialization.data(
                withJSONObject: ["code": code, "message": reason, "error": reason])) ?? Data()
        return .data(status, "application/json", body)
    }

    /// The dedicated runtime's API admits every request other than
    /// `/health` and maintenance through `RuntimeAdmission`: the claim the
    /// request holds until its handler settles (nil when none applies).
    /// Throws when maintenance has closed admission (`admissionClosed`).
    func admissionClaim(_ request: HTTPRequest) throws -> RuntimeAdmissionClaim? {
        isolatedRuntime && !Self.admissionExempt.contains(request.path)
            ? try runtimeAdmission.claim("managed-api:" + request.path) : nil
    }

    /// What an HTTP/2 stream reaches: this server's own guard, admission
    /// and handler, with the listener's admission.
    func http2Context(_ admission: Admission) -> HTTP2ExchangeContext {
        HTTP2ExchangeContext(
            admission: admission,
            guardRejection: { [self] request, admission in guardRejection(request, admission: admission) },
            admissionClaim: { [self] request in try admissionClaim(request) },
            handler: { [self] request in
                let ownerSocket = admission == .ownerOnly
                if cancellable(request), UnaryCancellation.deadline(of: request) != nil {
                    return await UnaryCancellation.runWithDeadline(request) {
                        await RequestOrigin.$ownerSocket.withValue(ownerSocket) { await self.handler(request) }
                    }
                }
                return await RequestOrigin.$ownerSocket.withValue(ownerSocket) { await handler(request) }
            },
            relay: { request in await IsolatedRuntimeProxy.forwardParsed(request) })
    }

    /// Paths `admissionClaim` never claims for.
    static let admissionExempt: Set<String> = ["/health", "/v1/managed/maintenance"]

    /// The answer to a request `admissionClaim` refused.
    static func admissionClosed() -> HTTPResponse {
        .json(503, ["code": "unavailable", "message": "Runtime maintenance has closed workload admission"])
    }

    private func dispatch(
        _ request: HTTPRequest, peer: Peer, persistence: HTTPPersistence, leftover: Data
    ) {
        let connection = peer.connection
        // Browser-facing CORS/PNA headers — computed once per request so
        // normal, streaming, and preflight responses are all covered.
        let cors = CORSPolicy.responseHeaders(for: request)
        if let refusal = guardRejection(request, admission: peer.admission) {
            connection.send(
                content: Self.serialize(refusal, extraHeaders: cors),
                completion: .contentProcessed { _ in connection.cancel() })
            return
        }
        Task {
            let claim: RuntimeAdmissionClaim?
            do {
                claim = try self.admissionClaim(request)
            } catch {
                connection.send(
                    content: Self.serialize(Self.admissionClosed()),
                    completion: .contentProcessed { _ in connection.cancel() })
                return
            }
            let ownerSocket = peer.admission == .ownerOnly
            let keepAlive = peer.keepAlive && persistence == .persistent
            let answer: UnaryCancellation.Answer?
            if cancellable(request), !keepAlive || UnaryCancellation.deadline(of: request) != nil {
                answer = await UnaryCancellation.run(
                    request, on: connection, server: self, ownerSocket: ownerSocket, watchHangup: !keepAlive)
            } else {
                answer = nil
            }
            let response: HTTPResponse
            if let answer {
                response = answer.response
            } else {
                response = await RequestOrigin.$ownerSocket.withValue(ownerSocket) {
                    await handler(request)
                }
            }
            if let answer, answer.early {
                // Answered at the deadline; the cancelled handler may still
                // be finishing, and its admission claim lasts until it has.
                connection.send(
                    content: Self.serialize(response, extraHeaders: cors, closing: true),
                    completion: .contentProcessed { _ in connection.cancel() })
                await answer.finished.value
                try? claim?.completed()
                withExtendedLifetime(claim) {}
                return
            }
            switch response {
            case .relay(let forward):
                await forward(connection)
                try? claim?.completed()
                withExtendedLifetime(claim) {}
            case .bridge(let status, let attach):
                let head = Self.streamHead(
                    status: status, contentType: "application/octet-stream",
                    extraHeaders: cors)
                connection.send(
                    content: head,
                    completion: .contentProcessed { _ in
                        Task {
                            await attach(connection)
                            try? claim?.completed()
                            withExtendedLifetime(claim) {}
                        }
                    })
            // Chunked framing is HTTP/1.1's (RFC 9112 §6.1): an HTTP/1.0
            // client, even one asking to keep the connection, reads a
            // stream to its close.
            case .stream(let status, let contentType, let events)
            where peer.keepAlive && persistence == .persistent && leftover.isEmpty
                && HTTPStreamFraming.wantsChunks(request.headers) && peer.kept.reserve(connection):
                streamChunked(
                    status: status, contentType: contentType, events: events, cors: cors, peer: peer
                ) {
                    try? claim?.completed()
                    withExtendedLifetime(claim) {}
                }
            case .stream(let status, let contentType, let events):
                // SSE/connect-stream: write the head without Content-Length,
                // then stream each event on the live connection. Every send
                // is awaited: cancelling right after the last fire-and-forget
                // send drops the final frame (the Connect EndStream trailer),
                // which connect-go reports as "unexpected EOF".
                let head = Self.streamHead(
                    status: status, contentType: contentType, extraHeaders: cors)
                connection.send(
                    content: head,
                    completion: .contentProcessed { _ in
                        let pump = Task {
                            for await chunk in events {
                                let delivered = await withCheckedContinuation {
                                    (c: CheckedContinuation<Bool, Never>) in
                                    connection.send(
                                        content: chunk,
                                        completion: .contentProcessed { error in
                                            c.resume(returning: error == nil)
                                        })
                                }
                                // Peer went away: stop pulling from the source
                                // (dropping the iterator cancels the producer)
                                // instead of pumping frames into a dead socket.
                                // The stream ends here as it would at its last
                                // frame: a vanished reader must not strand the
                                // admission receipt.
                                guard delivered else {
                                    try? claim?.completed()
                                    withExtendedLifetime(claim) {}
                                    connection.cancel()
                                    return
                                }
                            }
                            try? claim?.completed()
                            withExtendedLifetime(claim) {}
                            // Half-close so the peer sees EOF only after every
                            // frame was processed.
                            connection.send(
                                content: nil, contentContext: .finalMessage, isComplete: true,
                                completion: .contentProcessed { _ in connection.cancel() })
                        }
                        // A failed send only reveals a vanished peer when
                        // there is something to send; a quiet stream (an idle
                        // container's logs) would never notice. The request
                        // body is already consumed, so any read completing —
                        // EOF or error — means the client hung up: cancel the
                        // pump, which drops the iterator and ends the source.
                        Self.watchForHangup(connection) { pump.cancel() }
                    })
            default:
                // The handler has settled; delivery failure cannot replay it.
                try? claim?.completed()
                withExtendedLifetime(claim) {}
                self.reply(response, cors: cors, peer: peer, persistence: persistence, leftover: leftover)
            }
        }
    }

    /// A stream on a connection that persists, for a client that asked for
    /// chunked framing: the head says `Transfer-Encoding: chunked`, every
    /// event goes out as one chunk (each send awaited, as for a closing
    /// stream), the zero-length chunk ends the body, and the connection then
    /// waits for the next request as after any kept reply. The client
    /// closing its side, or failing a send, stops the stream and the
    /// connection. A request that arrives before the stream ended (a client
    /// that sends its next request as soon as it read the last chunk) is
    /// held and served after it (`StreamWatch`); from its arrival to the
    /// stream's end only a failed send notices a client that left.
    /// `finished` runs once the source is done or abandoned.
    private func streamChunked(
        status: Int, contentType: String, events: AsyncStream<Data>, cors: [(String, String)], peer: Peer,
        finished: @escaping @Sendable () -> Void
    ) {
        let connection = peer.connection
        let head = Self.streamHead(
            status: status, contentType: contentType,
            extraHeaders: cors + [("Transfer-Encoding", "chunked"), (HTTPStreamFraming.header, "chunked")],
            closing: false)
        let watch = StreamWatch()
        connection.send(
            content: head,
            completion: .contentProcessed { [weak self] _ in
                let pump = Task {
                    func send(_ bytes: Data) async -> Bool {
                        await withCheckedContinuation { (c: CheckedContinuation<Bool, Never>) in
                            connection.send(
                                content: bytes, completion: .contentProcessed { c.resume(returning: $0 == nil) })
                        }
                    }
                    for await chunk in events where !chunk.isEmpty {
                        guard await send(HTTPStreamFraming.chunk(chunk)) else { break }
                    }
                    finished()
                    guard !Task.isCancelled, await send(HTTPStreamFraming.lastChunk), let self else {
                        peer.kept.release(connection)
                        connection.cancel()
                        return
                    }
                    if let pause = self.afterLastChunk { await pause() }
                    self.resumeAfterStream(peer, watch: watch)
                }
                Self.watchStream(connection, watch: watch) { pump.cancel() }
            })
    }

    /// The chunked stream ended: wait for the next request, as `readNext`
    /// does on an empty buffer. Its first bytes arrive through the receive
    /// the stream's watch already has outstanding.
    private func resumeAfterStream(_ peer: Peer, watch: StreamWatch) {
        guard peer.kept.park(peer.connection) else {
            peer.connection.cancel()
            return
        }
        let pending = pendingRead(peer, idle: true)
        let resumed = watch.end { [weak self] data, isComplete, failed in
            guard let self else {
                peer.connection.cancel()
                return
            }
            self.received(peer, buffer: Data(), data: data, isComplete: isComplete, failed: failed, pending: pending)
        }
        if !resumed {
            // The client closed its side.
            guard pending.finish() else { return }
            peer.kept.release(peer.connection)
            peer.connection.cancel()
        }
    }

    /// While a chunked stream runs, its connection's one reader: the client
    /// closing stops the stream. The next request's first bytes stop it
    /// reading; they, and after the stream ended any later bytes, go to the
    /// next request (`StreamWatch.end`).
    static func watchStream(_ connection: NWConnection, watch: StreamWatch, onHangup: @escaping @Sendable () -> Void) {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 64 * 1024) { data, _, isComplete, error in
            switch watch.received(data, closed: isComplete || error != nil, failed: error != nil) {
            case .hangUp: onHangup()
            case .handedOff, .held: break
            case .watch: watchStream(connection, watch: watch, onHangup: onHangup)
            }
        }
    }

    /// Writes a reply framed by Content-Length, then serves the
    /// connection's next request when the listener, the request and the
    /// server's bound all allow it; otherwise says `Connection: close` and
    /// closes once the reply is out.
    private func reply(
        _ response: HTTPResponse, cors: [(String, String)], peer: Peer, persistence: HTTPPersistence,
        leftover: Data
    ) {
        let connection = peer.connection
        let keep = peer.keepAlive && persistence != .close && peer.kept.reserve(connection)
        var headers = cors
        if keep && persistence == .announced { headers.append(("Connection", "keep-alive")) }
        let data = Self.serialize(response, extraHeaders: headers, closing: !keep)
        connection.send(
            content: data,
            completion: .contentProcessed { [weak self] error in
                guard keep, error == nil, let self else {
                    if keep { peer.kept.release(connection) }
                    connection.cancel()
                    return
                }
                self.readNext(peer, leftover: leftover)
            })
    }

    /// Calls `onHangup` once the peer closes its side or the connection
    /// fails. Stray bytes after the request (none are expected) are read
    /// and ignored.
    static func watchForHangup(_ connection: NWConnection, onHangup: @escaping @Sendable () -> Void) {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 4096) { _, _, isComplete, error in
            if isComplete || error != nil {
                onHangup()
            } else {
                watchForHangup(connection, onHangup: onHangup)
            }
        }
    }

    static func streamHead(
        status: Int, contentType: String, extraHeaders: [(String, String)] = [], closing: Bool = true
    ) -> Data {
        // A closing stream's status line keeps the bytes it has always had
        // (the reason phrase repeats the version and code; clients read only
        // the code). A chunked stream is new and says it plainly.
        var head = closing ? "HTTP/1.1 \(status) \(reasonLine(for: status))\r\n" : "\(reasonLine(for: status))\r\n"
        head += "Content-Type: \(contentType)\r\n"
        for (key, value) in extraHeaders {
            head += "\(key): \(value)\r\n"
        }
        head += "Cache-Control: no-cache\r\n"
        head += closing ? "Connection: close\r\n\r\n" : "\r\n"
        return Data(head.utf8)
    }

    /// A framed reply. `closing`: it ends the connection, and says so with
    /// `Connection: close`; otherwise the client may send another request.
    static func serialize(
        _ response: HTTPResponse, extraHeaders: [(String, String)] = [], closing: Bool = true
    ) -> Data {
        let statusLine: String
        var headers: [(String, String)] = []
        var body: Data = Data()

        switch response {
        case .json(let status, let object):
            statusLine = reasonLine(for: status)
            headers.append(("Content-Type", "application/json"))
            body = (try? JSONSerialization.data(withJSONObject: object)) ?? Data("{}".utf8)
        case .text(let status, let text):
            statusLine = reasonLine(for: status)
            headers.append(("Content-Type", "text/plain"))
            body = Data(text.utf8)
        case .data(let status, let contentType, let raw):
            statusLine = reasonLine(for: status)
            headers.append(("Content-Type", contentType))
            body = raw
        case .stream, .bridge, .relay:
            // Streams/bridges are written via streamHead + live chunks;
            // this path is unreachable for well-formed responses.
            return Data()
        }
        headers.append(contentsOf: extraHeaders)
        headers.append(("X-Micropod-Codecs", "json,proto"))

        var head = "\(statusLine)\r\n"
        for (key, value) in headers {
            head += "\(key): \(value)\r\n"
        }
        head += "Content-Length: \(body.count)\r\n"
        if closing { head += "Connection: close\r\n" }
        head += "\r\n"
        return Data(head.utf8) + body
    }

    private static func reasonLine(for status: Int) -> String {
        let reason: String
        switch status {
        case 200: reason = "OK"
        case 201: reason = "Created"
        case 202: reason = "Accepted"
        case 400: reason = "Bad Request"
        case 401: reason = "Unauthorized"
        case 403: reason = "Forbidden"
        case 404: reason = "Not Found"
        case 405: reason = "Method Not Allowed"
        case 409: reason = "Conflict"
        case 412: reason = "Precondition Failed"
        case 415: reason = "Unsupported Media Type"
        case 429: reason = "Too Many Requests"
        // Connect `canceled` (nginx convention; no IANA phrase).
        case 499: reason = "Client Closed Request"
        case 500: reason = "Internal Server Error"
        case 503: reason = "Service Unavailable"
        case 504: reason = "Gateway Timeout"
        default: reason = "Unknown"
        }
        return "HTTP/1.1 \(status) \(reason)"
    }
}

/// Request parsing for MicropodAPI: framing (binary-safe head/body split,
/// Content-Length and chunked bodies, limits) is ``HTTPRequestFraming``;
/// this maps the head onto ``HTTPRequest``.
enum HTTPParser {
    enum Outcome {
        case incomplete
        /// `consumed`: the bytes of the buffer this request occupied;
        /// anything after them belongs to the next (pipelined) request.
        case request(HTTPRequest, persistence: HTTPPersistence, consumed: Int)
        /// Answer with `status` and close.
        case reject(status: Int, reason: String)
    }

    /// A request target's path and its decoded query (`a=1&b=x%20y`): the
    /// HTTP/1.1 request line's target and HTTP/2's `:path` alike.
    static func splitTarget(_ target: String) -> (path: String, query: [String: String]) {
        let targetParts = target.split(separator: "?", maxSplits: 1, omittingEmptySubsequences: false)
        let path = String(targetParts[0])
        var query: [String: String] = [:]
        if targetParts.count > 1 {
            for pair in targetParts[1].split(separator: "&") {
                let kv = pair.split(separator: "=", maxSplits: 1)
                guard let key = kv.first else { continue }
                query[String(key)] =
                    kv.count > 1 ? String(kv[1]).removingPercentEncoding ?? String(kv[1]) : ""
            }
        }
        return (path, query)
    }

    static func parse(_ data: Data, limits: HTTPRequestFraming.Limits = .api) -> Outcome {
        switch HTTPRequestFraming.parse(data, limits: limits) {
        case .incomplete:
            return .incomplete
        case .invalid(let status, let reason):
            return .reject(status: status, reason: reason)
        case .complete(let head, let body, let consumed):
            guard let method = HTTPMethod(rawValue: head.method) else {
                return .reject(status: 405, reason: "method \(head.method) not allowed")
            }
            let (path, query) = splitTarget(head.target)
            // A request with both Transfer-Encoding and Content-Length is
            // read by its chunks, and its connection closes after the reply
            // (RFC 9112 §6.1): the two framings disagree on where the next
            // request starts, so nothing after it is served.
            let ambiguousFraming =
                head.headers["transfer-encoding"] != nil && head.headers["content-length"] != nil
            return .request(
                HTTPRequest(method: method, path: path, query: query, body: body, headers: head.headers),
                persistence: ambiguousFraming
                    ? .close
                    : HTTPPersistence(
                        version: head.version,
                        // Every Connection field counts, not just the last.
                        connection: head.fields.filter { $0.name.lowercased() == "connection" }.map(\.value)
                            .joined(separator: ",")),
                consumed: consumed)
        }
    }
}
