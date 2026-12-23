import Foundation
import MicropodCore
import MicropodRuntime
import Observation
import SwiftProtobuf
import SwiftUI

/// The hvf machine as the app drives it: RigService over the local API
/// (`GetMachineStatus`, `GetMachineCapacity`, `GetHVFUpdateStatus`,
/// `ApplyHVFUpdate`, `RollbackHVFUpdate`, `ControlMachine`,
/// `SetMachineAutostart`, `GetRigMode`). Setting the engine up is the CLI's
/// `micropod setup`, run by ``MachineSetupRunning``.
protocol MachineControlling: Sendable {
    func status() async throws -> Micropod_V1_HVFMachineStatus
    func control(_ action: String, force: Bool) async throws -> Micropod_V1_HVFMachineStatus
    func setAutostart(_ enabled: Bool, force: Bool) async throws -> Micropod_V1_HVFMachineStatus
    /// The default runtime's name (`GetRigMode`).
    func defaultRuntime() async throws -> String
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
    /// One step of "Set up Micropod engine" as setup reported it.
    struct SetupStep: Equatable, Sendable {
        var id: String
        /// running, done, kept, skipped, failed or pending.
        var state: String
        var detail: String
    }

    /// The last setup's steps so far, and whether one runs now.
    private(set) var setupSteps: [SetupStep] = []
    private(set) var settingUp = false
    /// What the running setup is doing now ("downloading docker:29.9.3-dind: 45 MiB of 128 MiB (35%)").
    private(set) var setupActivity: String?
    /// The disk image download's progress, 0…1, while one runs.
    private(set) var setupDownload: Double?
    /// The last finished step's position, of all of setup's steps.
    private(set) var setupStepIndex = 0
    private(set) var setupStepTotal = 0
    /// Where the last setup stopped and why, or why it could not run.
    private(set) var setupError: String?
    /// The one command that finishes it from Terminal, when setup named one.
    private(set) var setupRetry: String?
    var deferral: Deferral?
    @ObservationIgnored var onUpdateStatusChange: (@MainActor (UpdateController.HVFPayloadUpdateInfo?) -> Void)?

    @ObservationIgnored let client: any MachineControlling
    @ObservationIgnored let setupRunner: any MachineSetupRunning
    @ObservationIgnored private var pollTask: Task<Void, Never>?
    @ObservationIgnored private(set) var visible = false
    @ObservationIgnored let visibleInterval: Duration
    @ObservationIgnored let hiddenInterval: Duration

    init(
        client: any MachineControlling, setupRunner: any MachineSetupRunning = CLIMachineSetup.live(),
        visibleInterval: Duration = .seconds(5), hiddenInterval: Duration = .seconds(30)
    ) {
        self.client = client
        self.setupRunner = setupRunner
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

    /// "Set up Micropod engine": `micropod setup --autostart --docker --use`
    /// (``CLIMachineSetup``), its steps and download shown as they come,
    /// then a fresh status. A failure keeps where it stopped and the one
    /// command that finishes it; pressing the button again retries.
    func setUp() async {
        guard !settingUp else { return }
        settingUp = true
        setupError = nil
        setupRetry = nil
        setupSteps = []
        setupActivity = nil
        setupDownload = nil
        setupStepIndex = 0
        setupStepTotal = 0
        do {
            var reported = false
            for try await event in setupRunner.events() {
                apply(event)
                reported = reported || event.kind == .result
            }
            if !reported { setupError = "Setup ended before it reported a result." }
        } catch {
            setupError = Self.describe(error)
        }
        settingUp = false
        setupActivity = nil
        setupDownload = nil
        await refresh()
    }

    /// One `--events` line into the steps, the activity and the download.
    func apply(_ event: HVFSetupEvent) {
        switch event.kind {
        case .started:
            setupActivity = event.detail
            setupDownload = nil
            if let id = event.step { record(SetupStep(id: id, state: "running", detail: event.detail)) }
        case .detail:
            setupActivity = event.detail
            if let bytes = HVFDownloadProgress.parse(event.detail), bytes.total > 0 {
                setupDownload = min(1, Double(bytes.done) / Double(bytes.total))
            }
        case .finished:
            setupDownload = nil
            if let id = event.step { record(SetupStep(id: id, state: event.state ?? "done", detail: event.detail)) }
            if let index = event.index, let total = event.total {
                setupStepIndex = index
                setupStepTotal = total
            }
        case .result:
            if event.ok != true {
                setupError = event.failure ?? "Setup did not finish."
                setupRetry = event.retry
            }
        }
    }

    private func record(_ step: SetupStep) {
        if let at = setupSteps.firstIndex(where: { $0.id == step.id }) {
            setupSteps[at] = step
        } else {
            setupSteps.append(step)
        }
    }

    /// The app should offer setup: hvf is the default and its machine is
    /// not installed (a fresh install, or an app updated on a Mac that never
    /// set the engine up); or a setup runs, or stopped short of a running
    /// engine, so its progress or its failure and retry stay in view while
    /// status catches up.
    var needsSetup: Bool {
        if settingUp { return true }
        guard defaultRuntime == "hvf" else { return false }
        return phase == .notInstalled || (setupError != nil && phase != .running)
    }

    /// The last setup stopped at a step.
    var setupFailure: SetupStep? { setupSteps.first { $0.state == "failed" } }

    /// The command that does the same setup from Terminal: the one setup
    /// named when it stopped, else the button's own.
    var setupCommand: String { setupRetry ?? CLIMachineSetup.command }

    /// The running setup's progress for a bar: the download while one runs,
    /// else the finished steps of all.
    var setupFraction: Double? {
        if let setupDownload { return setupDownload }
        guard setupStepTotal > 0 else { return nil }
        return Double(setupStepIndex) / Double(setupStepTotal)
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
        case .notInstalled: "The engine is not set up yet"
        case .notReady: "Machine not answering"
        case .unavailable: "Machine status unavailable"
        }
    }

    /// Why it is failed or unreachable. An engine that is not set up yet
    /// has no reason to show: what is missing is setup's to fill in, and
    /// the card offers it instead (``needsSetup``).
    var reason: String? {
        if let actionError { return actionError }
        switch phase {
        case .notInstalled:
            return nil
        case .failed, .notReady:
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

    /// `diskFlushLine` up to its explanation, for a line that has no room
    /// for one; the tooltip has the whole.
    var diskFlushSummary: String? {
        diskFlushLine.map { line in line.firstRange(of: ": ").map { String(line[..<$0.lowerBound]) } ?? line }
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
