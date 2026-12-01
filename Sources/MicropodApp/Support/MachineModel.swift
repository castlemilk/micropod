import Foundation
import MicropodCore
import Observation
import SwiftProtobuf
import SwiftUI

/// The hvf machine as the app drives it: RigService over the local API
/// (`GetMachineStatus`, `GetMachineCapacity`, `GetHVFUpdateStatus`,
/// `ApplyHVFUpdate`, `RollbackHVFUpdate`, `ControlMachine`,
/// `SetMachineAutostart`, `GetRigMode`, `SetupMachine`), never a subprocess.
protocol MachineControlling: Sendable {
    func status() async throws -> Micropod_V1_HVFMachineStatus
    func control(_ action: String, force: Bool) async throws -> Micropod_V1_HVFMachineStatus
    func setAutostart(_ enabled: Bool, force: Bool) async throws -> Micropod_V1_HVFMachineStatus
    /// The default runtime's name (`GetRigMode`).
    func defaultRuntime() async throws -> String
    /// `SetupMachine`: the machine's first run (local sources only).
    func setup(_ request: Micropod_V1_SetupMachineRequest) async throws -> Micropod_V1_SetupMachineResult
    /// `GetMachineCapacity`: live vCPU, memory, PSI pressure, disk and container headroom.
    func capacity() async throws -> Micropod_V1_MachineCapacity
    /// `GetHVFUpdateStatus`: active, staged and known-good HVF payloads.
    func hvfUpdateStatus() async throws -> Micropod_V1_HVFUpdateStatus
    /// `ApplyHVFUpdate`: activate staged HVF payload (deferred while containers run unless forced).
    func applyHVFUpdate(force: Bool) async throws -> Micropod_V1_HVFUpdateResult
    /// `RollbackHVFUpdate`: return to the last known-good HVF payload.
    func rollbackHVFUpdate(force: Bool) async throws -> Micropod_V1_HVFUpdateResult
}

extension MachineControlling {
    func setup(_ request: Micropod_V1_SetupMachineRequest) async throws -> Micropod_V1_SetupMachineResult {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "machine setup is not available")
    }

    func capacity() async throws -> Micropod_V1_MachineCapacity {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "machine capacity is not available")
    }

    func hvfUpdateStatus() async throws -> Micropod_V1_HVFUpdateStatus {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "hvf update status is not available")
    }

    func applyHVFUpdate(force: Bool) async throws -> Micropod_V1_HVFUpdateResult {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "hvf update apply is not available")
    }

    func rollbackHVFUpdate(force: Bool) async throws -> Micropod_V1_HVFUpdateResult {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "hvf update rollback is not available")
    }
}

/// `MachineControlling` through `LocalAPI` (api.sock, then loopback TCP).
struct LocalAPIMachineClient: MachineControlling {
    let api: LocalAPI

    init(api: LocalAPI = .live()) { self.api = api }

    func status() async throws -> Micropod_V1_HVFMachineStatus {
        try await api.unary(
            "RigService", "GetMachineStatus", Micropod_V1_Empty(), as: Micropod_V1_HVFMachineStatus.self, timeout: 10)
    }

    /// A start returns once the guest answers (up to 180 s on the server),
    /// after growing a disk a resize recorded (`machine resize`), which can
    /// take minutes on a large, full disk.
    func control(_ action: String, force: Bool) async throws -> Micropod_V1_HVFMachineStatus {
        try await api.unary(
            "RigService", "ControlMachine",
            Micropod_V1_ControlMachineRequest.with {
                $0.action = action
                $0.force = force
            }, as: Micropod_V1_HVFMachineStatus.self, timeout: action == "stop" ? 240 : 900)
    }

    func setAutostart(_ enabled: Bool, force: Bool) async throws -> Micropod_V1_HVFMachineStatus {
        try await api.unary(
            "RigService", "SetMachineAutostart",
            Micropod_V1_SetMachineAutostartRequest.with {
                $0.enabled = enabled
                $0.force = force
            }, as: Micropod_V1_HVFMachineStatus.self, timeout: 240)
    }

    func defaultRuntime() async throws -> String {
        try await api.unary("RigService", "GetRigMode", Micropod_V1_Empty(), as: Micropod_V1_RigMode.self, timeout: 10)
            .defaultRuntime
    }

    /// A copy of the base disk and a boot: minutes at most.
    func setup(_ request: Micropod_V1_SetupMachineRequest) async throws -> Micropod_V1_SetupMachineResult {
        try await api.unary(
            "RigService", "SetupMachine", request, as: Micropod_V1_SetupMachineResult.self, timeout: 600)
    }

    func capacity() async throws -> Micropod_V1_MachineCapacity {
        try await api.unary(
            "RigService", "GetMachineCapacity", Micropod_V1_Empty(), as: Micropod_V1_MachineCapacity.self, timeout: 5)
    }

    func hvfUpdateStatus() async throws -> Micropod_V1_HVFUpdateStatus {
        try await api.unary(
            "RigService", "GetHVFUpdateStatus", Micropod_V1_Empty(), as: Micropod_V1_HVFUpdateStatus.self, timeout: 10)
    }

    func applyHVFUpdate(force: Bool) async throws -> Micropod_V1_HVFUpdateResult {
        try await api.unary(
            "RigService", "ApplyHVFUpdate",
            Micropod_V1_HVFUpdateRequest.with { $0.force = force },
            as: Micropod_V1_HVFUpdateResult.self, timeout: 240)
    }

    func rollbackHVFUpdate(force: Bool) async throws -> Micropod_V1_HVFUpdateResult {
        try await api.unary(
            "RigService", "RollbackHVFUpdate",
            Micropod_V1_HVFUpdateRequest.with { $0.force = force },
            as: Micropod_V1_HVFUpdateResult.self, timeout: 240)
    }
}

/// The machine card, the menu-bar header when hvf is the default runtime,
/// and Settings' "Start the machine at login", fed by polling
/// `GetMachineStatus`. A stop, restart or autostart change the API defers
/// (containers would be interrupted) becomes `deferral`, which the view
/// confirms and retries with `force`.
@MainActor
@Observable
final class MachineModel {
    enum Action: String, Sendable {
        case start, stop, restart
    }

    enum UpdateAction: String, Sendable {
        case apply, rollback
    }

    /// What a deferred request was, so it can be retried with `force`.
    enum Deferred: Equatable, Sendable {
        case control(Action)
        case autostart(Bool)
        case applyUpdate
        case rollbackUpdate
    }

    struct Deferral: Identifiable, Equatable {
        let id = UUID()
        let request: Deferred
        /// The API's reason ("3 running container(s) on the machine").
        let reason: String
    }

    enum Phase: Equatable {
        case running, starting, stopping, stopped, failed, notInstalled, notReady, unavailable
    }

    private(set) var status: Micropod_V1_HVFMachineStatus?
    /// Live guest capacity, load, PSI pressure and container headroom (`GetMachineCapacity`).
    private(set) var capacity: Micropod_V1_MachineCapacity?
    /// Active, staged and known-good HVF payload state (`GetHVFUpdateStatus`).
    private(set) var updateStatus: Micropod_V1_HVFUpdateStatus?
    /// Why the API could not be asked (not running, an error).
    private(set) var unavailableReason: String?
    private(set) var defaultRuntime: String?
    /// The request in flight, if any.
    private(set) var pendingAction: Action?
    private(set) var updateAction: UpdateAction?
    private(set) var lastUpdateResult: Micropod_V1_HVFUpdateResult?
    private(set) var autostartPending = false
    /// The last request's failure, shown until the next one.
    private(set) var actionError: String?
    /// The last setup's steps (`SetupMachine`), and whether one runs now.
    private(set) var setupSteps: [Micropod_V1_SetupMachineStep] = []
    private(set) var settingUp = false
    /// Why the last setup could not be asked for at all.
    private(set) var setupError: String?
    var deferral: Deferral?
    @ObservationIgnored var onUpdateStatusChange: (@MainActor (UpdateController.HVFPayloadUpdateInfo?) -> Void)?

    @ObservationIgnored let client: any MachineControlling
    @ObservationIgnored private var pollTask: Task<Void, Never>?
    @ObservationIgnored private(set) var visible = false
    @ObservationIgnored let visibleInterval: Duration
    @ObservationIgnored let hiddenInterval: Duration

    init(
        client: any MachineControlling, visibleInterval: Duration = .seconds(5), hiddenInterval: Duration = .seconds(30)
    ) {
        self.client = client
        self.visibleInterval = visibleInterval
        self.hiddenInterval = hiddenInterval
    }

    // MARK: Polling

    var isPolling: Bool { pollTask != nil }

    func startPolling() {
        guard pollTask == nil else { return }
        pollTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                await self.refresh()
                let interval =
                    self.pendingAction != nil ? .seconds(1) : self.visible ? self.visibleInterval : self.hiddenInterval
                try? await Task.sleep(for: interval)
            }
        }
    }

    func stopPolling() {
        pollTask?.cancel()
        pollTask = nil
    }

    /// The panel or main window opened or closed: polls faster while one
    /// shows, and refreshes at once when one opens.
    func setVisible(_ visible: Bool) {
        let opened = visible && !self.visible
        self.visible = visible
        if opened, isPolling {
            stopPolling()
            startPolling()
        }
    }

    func refresh() async {
        do {
            let status = try await client.status()
            self.status = status
            unavailableReason = nil
            if let name = try? await client.defaultRuntime() { defaultRuntime = name }
            if status.installed {
                if let updates = try? await client.hvfUpdateStatus() {
                    updateStatus = updates
                }
                let effective = status.readiness.isEmpty ? status.phase : status.readiness
                if effective == "running" {
                    if let cap = try? await client.capacity() {
                        capacity = cap
                    }
                } else {
                    capacity = nil
                }
            } else {
                capacity = nil
                updateStatus = nil
            }
            notifyUpdateStatus()
        } catch {
            unavailableReason = Self.describe(error)
        }
    }

    /// Previews and snapshot tests.
    func applyForPreview(
        _ status: Micropod_V1_HVFMachineStatus?, defaultRuntime: String? = "hvf",
        capacity: Micropod_V1_MachineCapacity? = nil,
        updateStatus: Micropod_V1_HVFUpdateStatus? = nil
    ) {
        self.status = status
        self.defaultRuntime = defaultRuntime
        self.capacity = capacity
        self.updateStatus = updateStatus
        unavailableReason = status == nil ? "Micropod API daemon not reachable" : nil
        notifyUpdateStatus()
    }

    private func notifyUpdateStatus() {
        guard let onUpdateStatusChange else { return }
        guard let status, status.installed else {
            onUpdateStatusChange(nil)
            return
        }
        onUpdateStatusChange(
            UpdateController.HVFPayloadUpdateInfo(
                pending: updatePending,
                runningVersion: runningPayloadVersion,
                stagedVersion: stagedPayloadVersion,
                lastFailure: updateStatus?.hasLastActivationFailure == true ? updateStatus?.lastActivationFailure : nil
            ))
    }

    // MARK: Requests

    func perform(_ action: Action, force: Bool = false) async {
        guard pendingAction == nil, updateAction == nil else { return }
        pendingAction = action
        actionError = nil
        defer { pendingAction = nil }
        do {
            status = try await client.control(action.rawValue, force: force)
            unavailableReason = nil
            if status?.readiness == "running" || status?.phase == "running" {
                capacity = try? await client.capacity()
            } else {
                capacity = nil
            }
            if let updates = try? await client.hvfUpdateStatus() { updateStatus = updates }
            notifyUpdateStatus()
        } catch {
            handle(error, request: .control(action))
        }
    }

    func applyUpdate(force: Bool = false) async {
        guard pendingAction == nil, updateAction == nil else { return }
        updateAction = .apply
        actionError = nil
        defer { updateAction = nil }
        do {
            lastUpdateResult = try await client.applyHVFUpdate(force: force)
            unavailableReason = nil
            await refresh()
        } catch {
            handle(error, request: .applyUpdate)
        }
    }

    func rollbackUpdate(force: Bool = false) async {
        guard pendingAction == nil, updateAction == nil else { return }
        updateAction = .rollback
        actionError = nil
        defer { updateAction = nil }
        do {
            lastUpdateResult = try await client.rollbackHVFUpdate(force: force)
            unavailableReason = nil
            await refresh()
        } catch {
            handle(error, request: .rollbackUpdate)
        }
    }

    func setAutostart(_ enabled: Bool, force: Bool = false) async {
        guard !autostartPending else { return }
        autostartPending = true
        actionError = nil
        defer { autostartPending = false }
        do {
            status = try await client.setAutostart(enabled, force: force)
        } catch {
            handle(error, request: .autostart(enabled))
        }
    }

    /// Sets the machine up over the API: the runtime files and base disk
    /// from the app's own bundle, or the disk from `diskFrom`, then a start.
    func setUp(diskFrom: URL? = nil) async {
        guard !settingUp else { return }
        settingUp = true
        setupError = nil
        defer { settingUp = false }
        do {
            let result = try await client.setup(
                .with {
                    if let diskFrom { $0.diskFrom = diskFrom.path }
                    $0.start = true
                })
            setupSteps = result.steps
            if result.hasMachine { status = result.machine }
            unavailableReason = nil
        } catch {
            setupError = Self.describe(error)
        }
    }

    /// The app should offer setup: hvf is the default and its machine is
    /// not installed.
    var needsSetup: Bool { phase == .notInstalled && defaultRuntime == "hvf" }

    /// The last setup stopped at a step.
    var setupFailure: Micropod_V1_SetupMachineStep? { setupSteps.first { $0.state == "failed" } }

    /// The command that finishes setup from a terminal when the app cannot:
    /// a package with no base disk needs a local disk image (or a download
    /// the app never starts on its own).
    var setupCommand: String {
        if setupFailure?.id == "disk" {
            return "micropod setup --disk-from <ext4>    (or: micropod setup --disk-image default)"
        }
        return "micropod setup"
    }

    /// The confirmed deferral, retried with `force`.
    func confirmDeferral() async {
        guard let deferral else { return }
        self.deferral = nil
        switch deferral.request {
        case .control(let action): await perform(action, force: true)
        case .autostart(let enabled): await setAutostart(enabled, force: true)
        case .applyUpdate: await applyUpdate(force: true)
        case .rollbackUpdate: await rollbackUpdate(force: true)
        }
    }

    func cancelDeferral() { deferral = nil }

    private func handle(_ error: Error, request: Deferred) {
        if let remote = error as? LocalAPI.RemoteError, remote.code == "failed_precondition",
            remote.message.hasPrefix("deferred: ")
        {
            let reason = remote.message.dropFirst("deferred: ".count).split(separator: ";").first.map(String.init)
            deferral = Deferral(request: request, reason: reason ?? remote.message)
            return
        }
        actionError = Self.describe(error)
    }

    static func describe(_ error: Error) -> String {
        if let remote = error as? LocalAPI.RemoteError { return remote.message }
        return error.localizedDescription
    }

    // MARK: Presentation

    /// The card shows once the API answered for a machine that is installed
    /// or is the default runtime's.
    var isShown: Bool {
        guard let status else { return defaultRuntime == "hvf" }
        return status.installed || defaultRuntime == "hvf"
    }

    /// The header and the menu-bar dot follow the machine.
    var drivesHeader: Bool { defaultRuntime == "hvf" }

    var phase: Phase {
        if pendingAction == .start || pendingAction == .restart { return .starting }
        if pendingAction == .stop { return .stopping }
        guard let status else { return .unavailable }
        switch status.readiness.isEmpty ? status.phase : status.readiness {
        case "running": return .running
        case "starting": return .starting
        case "stopping": return .stopping
        case "failed", "unusable": return .failed
        case "not-installed": return .notInstalled
        case "not-ready": return .notReady
        default: return status.installed ? .stopped : .notInstalled
        }
    }

    var headline: String {
        switch phase {
        case .running: "Machine running"
        case .starting: "Starting…"
        case .stopping: "Stopping…"
        case .stopped: "Machine stopped"
        case .failed: "Machine failed"
        case .notInstalled: "Machine not set up"
        case .notReady: "Machine not answering"
        case .unavailable: "Machine status unavailable"
        }
    }

    /// Why it is failed, not set up or unreachable.
    var reason: String? {
        if let actionError { return actionError }
        switch phase {
        case .failed, .notReady, .notInstalled:
            guard let status else { return nil }
            return status.hasFailureReason ? status.failureReason : status.summary
        case .unavailable: return unavailableReason
        default: return nil
        }
    }

    var color: Color {
        switch phase {
        case .running: Tokens.Palette.success
        case .starting, .stopping, .notReady: Tokens.Palette.warning
        case .failed, .unavailable: Tokens.Palette.danger
        case .stopped, .notInstalled: Tokens.Palette.tertiary
        }
    }

    var transitioning: Bool { phase == .starting || phase == .stopping }

    var engineLine: String? {
        guard let status, status.hasEngineVersion else { return nil }
        let range =
            status.hasEngineMinApiVersion
            ? "\(status.engineMinApiVersion)–\(status.engineApiVersion)" : status.engineApiVersion
        return "\(status.engineVersion.isEmpty ? "Engine" : status.engineVersion) · Docker API \(range)"
    }

    var containersLine: String? {
        guard let status, status.hasContainersTotal else { return nil }
        return
            "\(status.containersRunning) running · \(status.containersTotal) container\(status.containersTotal == 1 ? "" : "s")"
    }

    var cacheDiskLine: String? {
        guard let status, status.installed, status.hasCacheDisk else { return nil }
        let disk = status.cacheDisk
        if disk.mounted, disk.hasFreeBytes, disk.hasSizeBytes {
            return "Cache disk \(ByteFormat.string(disk.freeBytes)) free of \(ByteFormat.string(disk.sizeBytes))"
        }
        return disk.summary.isEmpty ? nil : "Cache disk \(disk.summary)"
    }

    var diskFlushLine: String? {
        guard let status, status.installed, !status.diskFlush.isEmpty else { return nil }
        return "Disk flush \(status.diskFlush)"
    }

    var updatePending: Bool {
        status?.updatePending == true || updateStatus?.updatePending == true
    }

    var updating: Bool { updateAction != nil }

    var runningPayloadVersion: String? {
        if let u = updateStatus, u.hasRunningVersion, !u.runningVersion.isEmpty { return u.runningVersion }
        if let s = status, s.hasPayloadVersion, !s.payloadVersion.isEmpty { return s.payloadVersion }
        if let u = updateStatus, u.hasCurrent, !u.current.version.isEmpty { return u.current.version }
        return nil
    }

    var stagedPayloadVersion: String? {
        if let u = updateStatus, u.hasStaged, !u.staged.version.isEmpty { return u.staged.version }
        if let s = status, s.hasStagedVersion, !s.stagedVersion.isEmpty { return s.stagedVersion }
        return nil
    }

    var rollbackTargetVersion: String? {
        if let u = updateStatus, u.hasKnownGood, !u.knownGood.version.isEmpty { return u.knownGood.version }
        if let u = updateStatus, u.hasPrevious, !u.previous.version.isEmpty { return u.previous.version }
        return nil
    }

    var lastActivationFailure: String? {
        guard let u = updateStatus, u.hasLastActivationFailure, !u.lastActivationFailure.isEmpty else { return nil }
        return u.lastActivationFailure
    }

    var updateLabel: String {
        if let staged = stagedPayloadVersion { return "Update \(staged) pending" }
        return "Update pending"
    }

    var canApplyUpdate: Bool {
        updatePending && pendingAction == nil && updateAction == nil
    }

    var canRollbackUpdate: Bool {
        guard pendingAction == nil, updateAction == nil, let u = updateStatus else { return false }
        let target = u.hasKnownGoodPath ? u.knownGoodPath : (u.hasPreviousPath ? u.previousPath : nil)
        let current = u.hasRunningPath ? u.runningPath : (u.hasCurrentPath ? u.currentPath : nil)
        guard let target, !target.isEmpty else { return false }
        return target != current
    }

    var autostartEnabled: Bool { status?.autostart.enabled == true }

    var autostartSummary: String? {
        guard let status, status.hasAutostart else { return nil }
        return status.autostart.summary
    }

    /// Start when it is down, Stop and Restart when it runs.
    var canStart: Bool {
        [.stopped, .failed, .notReady].contains(phase) && pendingAction == nil && updateAction == nil
    }
    var canStop: Bool { [.running, .notReady].contains(phase) && pendingAction == nil && updateAction == nil }
    var canRestart: Bool { phase == .running && pendingAction == nil && updateAction == nil }
}
