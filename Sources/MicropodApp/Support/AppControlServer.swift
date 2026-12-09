import AppKit
import Foundation
import MicropodCore
import MicropodRuntime
import Network

/// Newline-JSON control socket the app serves at
/// `~/.micropod/app-control.sock` (overridable via
/// `MICROPOD_APP_CONTROL_SOCKET`). Lets the API server and MCP reach
/// app-process features — starting with the Sparkle updater:
///
///   {"method":"update.check"}   → trigger a background check; returns status
///   {"method":"update.status"}  → last-known updater status
///   {"method":"ping"}           → {"pong":true} liveness
///
/// Same wire shape as the shared-fs socket: `{"id","method","params"}` →
/// `{"id","ok","result","error"}`.
final class AppControlServer: @unchecked Sendable {
    struct UpdateConfiguration: Decodable, Sendable {
        let automaticChecks: Bool?
        let automaticInstallation: Bool?
        let channel: String?
        let idleSeconds: Double?
    }
    static let shared = AppControlServer()

    let socketPath: String
    private let state = NSLock()
    private var listener: NWListener?
    private var stopped = false
    /// The current run of failures to open the socket, also in
    /// `AppControlFailure`'s file (which `micropod status` and `doctor`
    /// read) and on stderr; nil while it serves.
    private var failure: AppControlFailure?
    var lastFailure: String? { state.withLock { failure?.failure } }
    /// How long after the attempt-th failure the socket is opened again: 1,
    /// 2, 4 … seconds, at most 60. It is opened again for as long as the app
    /// runs. A variable for tests.
    var retryDelay: @Sendable (Int) -> TimeInterval = { attempt in min(60, pow(2, Double(min(attempt, 7) - 1))) }
    /// Runs once, the first time the socket is up: the app lets go of a
    /// launch log (`LaunchOutput`). A variable for tests.
    var onFirstReady: @Sendable () -> Void = { LaunchOutput.release() }
    private var wasReady = false
    private let updateController: @MainActor () -> UpdateController
    private let runtimeController: @MainActor () -> ManagedRuntimeController

    init(
        socketPath: String = AppControlClient.defaultSocketPath,
        updateController: @escaping @MainActor () -> UpdateController = { .shared },
        runtimeController: @escaping @MainActor () -> ManagedRuntimeController = { .shared }
    ) {
        self.socketPath = socketPath
        self.updateController = updateController
        self.runtimeController = runtimeController
    }

    func start() {
        guard state.withLock({ listener == nil && !stopped }) else { return }
        open(attempt: 1)
        // Remove the socket file on quit so clients see "app not running"
        // instead of a stale endpoint.
        NotificationCenter.default.addObserver(
            forName: NSApplication.willTerminateNotification,
            object: nil, queue: .main
        ) { [weak self] _ in self?.stop() }
    }

    /// Opens the socket. A listener that fails (the path cannot be bound, its
    /// directory cannot be made) says so on stderr and is opened again, a few
    /// times: before, it failed silently and the app ran without its control
    /// socket, which `micropod update` and a rig upgrade's health gate need.
    private func open(attempt: Int) {
        try? FileManager.default.removeItem(atPath: socketPath)
        try? FileManager.default.createDirectory(
            at: URL(fileURLWithPath: socketPath).deletingLastPathComponent(),
            withIntermediateDirectories: true)
        try? FileManager.default.setAttributes(
            [.posixPermissions: 0o700], ofItemAtPath: URL(fileURLWithPath: socketPath).deletingLastPathComponent().path)
        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .unix(path: socketPath)
        parameters.allowLocalEndpointReuse = true
        let listener: NWListener
        do {
            listener = try NWListener(using: parameters)
        } catch {
            failed("cannot listen at \(socketPath): \(error)", attempt: attempt)
            return
        }
        listener.stateUpdateHandler = { [weak self, socketPath] state in
            switch state {
            case .ready:
                try? FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: socketPath)
                self?.ready()
            case .failed(let error), .waiting(let error):
                // A Unix socket a listener cannot bind waits for ever: it
                // fails as surely as one that reports failed.
                listener.cancel()
                self?.failed("\(socketPath): \(error)", attempt: attempt)
            default:
                break
            }
        }
        listener.newConnectionHandler = { [weak self] connection in
            self?.handle(connection)
        }
        let started = state.withLock {
            guard !stopped else { return false }
            self.listener = listener
            return true
        }
        guard started else { return }
        listener.start(queue: DispatchQueue(label: "app-control-server"))
    }

    private func ready() {
        let first = state.withLock {
            failure = nil
            defer { wasReady = true }
            return !wasReady
        }
        AppControlFailure.remove(socketPath: socketPath)
        if first { onFirstReady() }
    }

    private func failed(_ why: String, attempt: Int) {
        let delay = retryDelay(attempt)
        let now = Date()
        let (stopped, record) = state.withLock {
            let record = AppControlFailure(
                since: failure?.since ?? now, at: now, attempts: attempt, failure: why, retryInSeconds: delay)
            failure = record
            listener = nil
            return (self.stopped, record)
        }
        guard !stopped else { return }
        try? record.write(socketPath: socketPath)
        // Every attempt while they are few, then one line in ten.
        if attempt <= 5 || attempt % 10 == 0 {
            FileHandle.standardError.write(
                Data(
                    ("micropod: the app's control socket failed to open (attempt \(attempt)): \(why); "
                        + "opening it again in \(Int(delay.rounded())) s\n").utf8))
        }
        DispatchQueue.global().asyncAfter(deadline: .now() + delay) { [weak self] in
            self?.open(attempt: attempt + 1)
        }
    }

    func stop() {
        let listener = state.withLock {
            stopped = true
            defer { self.listener = nil }
            return self.listener
        }
        listener?.cancel()
        try? FileManager.default.removeItem(atPath: socketPath)
        AppControlFailure.remove(socketPath: socketPath)
    }

    private func handle(_ connection: NWConnection) {
        connection.start(queue: DispatchQueue(label: "app-control-conn"))
        receive(connection: connection, buffer: Data())
    }

    private func receive(connection: NWConnection, buffer: Data) {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 64 * 1024) {
            data, _, isComplete, error in
            var buffer = buffer
            if let data { buffer.append(data) }
            if error != nil || isComplete || buffer.count > 1024 * 1024 {
                connection.cancel()
                return
            }
            while let nl = buffer.firstIndex(of: 0x0A) {
                let message = buffer.subdata(in: 0..<nl)
                buffer.removeSubrange(0...nl)
                self.dispatch(message, on: connection)
            }
            self.receive(connection: connection, buffer: buffer)
        }
    }

    private func dispatch(_ data: Data, on connection: NWConnection) {
        guard
            let request = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
            let method = request["method"] as? String
        else { return }
        let id = request["id"] as? String ?? ""
        let configuration: UpdateConfiguration?
        if method == "update.configure" {
            do {
                guard let values = request["params"] as? [String: Any], !values.isEmpty,
                    Set(values.keys).isSubset(of: [
                        "automaticChecks", "automaticInstallation", "channel", "idleSeconds",
                    ])
                else { throw AppControlError.callFailed("Unknown update settings") }
                configuration = try JSONDecoder().decode(
                    UpdateConfiguration.self,
                    from: JSONSerialization.data(withJSONObject: values))
            } catch {
                respond(id: id, result: (false, [:], "Invalid update settings"), on: connection)
                return
            }
        } else {
            configuration = nil
        }
        Task { @MainActor in
            let result = await self.route(method, configuration: configuration)
            self.respond(id: id, result: result, on: connection)
        }
    }

    @MainActor
    private func route(_ method: String, configuration: UpdateConfiguration? = nil) async -> (
        ok: Bool, result: [String: Any], error: String?
    ) {
        let managed = runtimeController()
        switch method {
        case "runtime.status":
            await managed.refresh()
            return (true, managed.statusReport, nil)
        case "runtime.cancel":
            await managed.cancel()
            return (true, managed.statusReport, nil)
        case "runtime.recover":
            do {
                try await managed.recover()
                return (true, managed.statusReport, nil)
            } catch { return (false, [:], error.localizedDescription) }
        case "runtime.install", "runtime.repair", "runtime.start", "runtime.stop", "runtime.restart":
            let action = String(method.dropFirst("runtime.".count))
            guard let action = RuntimeLifecycleAction(rawValue: action) else {
                return (false, [:], "Unknown runtime action")
            }
            do {
                _ = try await managed.begin(action)
                return (true, managed.statusReport, nil)
            } catch { return (false, [:], error.localizedDescription) }
        case "ping":
            return (true, ["pong": true], nil)
        case "app.hide":
            NSApp.hide(nil)
            return (true, ["hidden": true], nil)
        case "update.check":
            let updates = updateController()
            guard updates.status != .unavailable else {
                return (false, [:], "no update feed configured (not a packaged build)")
            }
            updates.checkForUpdatesInBackground()
            return (true, updates.statusReport, nil)
        case "update.apply":
            // Runs Sparkle's staged installer: terminates the app,
            // swaps in the update, relaunches on the new version.
            let updates = updateController()
            guard await updates.applyStagedUpdate() else {
                return (false, [:], updates.restartBlockedReason ?? "no staged update ready to install")
            }
            return (true, updates.statusReport, nil)
        case "update.status":
            return (true, updateController().statusReport, nil)
        case "update.configure":
            guard let configuration else { return (false, [:], "Choose update settings") }
            if configuration.channel != nil, UpdateContinuityStore.standard.requiresRecovery {
                return (false, [:], "Finish or reconcile the current update before changing release channels")
            }
            if let channel = configuration.channel, UpdateController.Channel(rawValue: channel) == nil {
                return (false, [:], "Unknown release channel")
            }
            if let idleSeconds = configuration.idleSeconds {
                guard idleSeconds.isFinite, idleSeconds >= 0, idleSeconds <= 3600 else {
                    return (false, [:], "Automatic idle delay must be between 0 and 3600 seconds")
                }
            }
            let updates = updateController()
            if let value = configuration.automaticChecks { updates.checksAutomatically = value }
            if let value = configuration.automaticInstallation { updates.installsAutomatically = value }
            if let channel = configuration.channel, let selected = UpdateController.Channel(rawValue: channel) {
                updates.channel = selected
            }
            if let idleSeconds = configuration.idleSeconds { updates.automaticIdleSeconds = idleSeconds }
            return (true, updates.statusReport, nil)
        case "update.recover":
            let updates = updateController()
            guard await updates.reconcileUpdateRecovery() else {
                return (
                    false, updates.statusReport, "Update recovery is not yet verified; the original receipt is retained"
                )
            }
            return (true, updates.statusReport, nil)
        default:
            return (false, [:], "unknown method: \(method)")
        }
    }

    private func respond(
        id: String, result: (ok: Bool, result: [String: Any], error: String?),
        on connection: NWConnection
    ) {
        var envelope: [String: Any] = ["id": id, "ok": result.ok]
        if result.ok { envelope["result"] = result.result } else { envelope["error"] = result.error }
        guard let body = try? JSONSerialization.data(withJSONObject: envelope) else { return }
        connection.send(content: body + Data("\n".utf8), completion: .contentProcessed { _ in })
    }
}
