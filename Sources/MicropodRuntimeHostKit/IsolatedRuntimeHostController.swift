import Darwin
import Foundation
import MicropodCore
import Security

/// Durable lifecycle authority for the isolated instance only. The existing
/// desktop account's Apple service and resources are never lifecycle targets.
public actor IsolatedRuntimeHostController {
    private let driver: any IsolatedRuntimeHostDriving
    private let journal: URL
    private let gate: RuntimeAdmission
    private let registration: @Sendable (IsolatedRuntimeIdentity) throws -> IsolatedRuntimeRigRegistration?
    private var state = IsolatedRuntimeStatus()
    private var task: Task<Void, Never>?
    private var probe: Task<IsolatedRuntimeObservation, Error>?
    private var workerRunning = false
    /// A component update is being planned off the actor.
    private var componentPlanning = false
    /// The authority's last live check, for status.
    private var protection: String?
    private var fence: RuntimeMaintenanceFence?
    private var runtimeCoordinator: RuntimeCoordinatorAuthority
    private let verifyCoordinatorAccount: @Sendable (IsolatedRuntimeIdentity) throws -> Void
    /// How long a lifecycle action waits for rig work to drain before it
    /// abandons the maintenance and leaves the runtime as it was.
    private let drainTimeout: Duration
    /// Runtime component updates (docs/runtime-component-update.md); nil in
    /// a helper built without them.
    private let components: RuntimeComponentUpdater?
    /// Ends this process once a swapped-in helper must take over; launchd
    /// (KeepAlive on failure) starts the bundle installed now.
    private let relaunch: @Sendable () -> Void
    /// `RuntimeHost` (the journal's directory): what no record keeps is
    /// removed once every operation and update has settled.
    private let storage: RuntimeHostPruner
    /// The prune running off the actor, if any. Removing gigabytes takes
    /// longer than a client waits, and nothing else may wait behind it.
    private var pruning: PruneRun?
    /// The last few finished prunes, for the requests still asking for them.
    private var finishedPrunes: [PruneRun] = []
    /// How long a `prune` request waits for the prune before it replies
    /// with its progress: well inside the client's 10 s.
    private let pruneReplyWait: Duration

    /// Exits with EX_TEMPFAIL shortly after the reply that reported the swap.
    public static let exitForRelaunch: @Sendable () -> Void = {
        DispatchQueue.global().asyncAfter(deadline: .now() + 1) { exit(75) }
    }

    public init(
        driver: any IsolatedRuntimeHostDriving, journal: URL = RootRuntimeStorage.operation,
        admissionRoot: URL = IsolatedRuntimePolicy.admissionRoot,
        registration: @escaping @Sendable (IsolatedRuntimeIdentity) throws -> IsolatedRuntimeRigRegistration? = {
            try IsolatedRuntimeRigRegistration.read(identity: $0)
        },
        components: RuntimeComponentUpdater? = nil,
        relaunch: @escaping @Sendable () -> Void = IsolatedRuntimeHostController.exitForRelaunch
    ) {
        self.init(
            driver: driver, journal: journal, admissionRoot: admissionRoot, registration: registration,
            drainTimeout: .seconds(120), components: components, relaunch: relaunch)
    }

    init(
        driver: any IsolatedRuntimeHostDriving, journal: URL, admissionRoot: URL,
        registration: @escaping @Sendable (IsolatedRuntimeIdentity) throws -> IsolatedRuntimeRigRegistration?,
        drainTimeout: Duration, components: RuntimeComponentUpdater? = nil,
        relaunch: @escaping @Sendable () -> Void = IsolatedRuntimeHostController.exitForRelaunch,
        liveExecutables: @escaping @Sendable ([uid_t]) throws -> RuntimeHostProcessUse = RuntimeHostPruner
            .processExecutables,
        pruneReplyWait: Duration = .seconds(4)
    ) {
        self.components = components
        self.relaunch = relaunch
        self.storage = RuntimeHostPruner(root: journal.deletingLastPathComponent(), liveExecutables: liveExecutables)
        self.pruneReplyWait = pruneReplyWait
        self.driver = driver
        self.registration = registration
        self.journal = journal
        self.gate = RuntimeAdmission(root: admissionRoot)
        self.runtimeCoordinator = RuntimeCoordinatorAuthority(
            fileURL: journal.deletingLastPathComponent().appendingPathComponent("runtime-coordinator.json"),
            ownerUID: geteuid())
        self.verifyCoordinatorAccount = { try ServiceAccountProvisioner.verifyExisting(identity: $0) }
        self.drainTimeout = drainTimeout
        state = Self.initialStatus(journal: journal)
    }

    init(
        driver: any IsolatedRuntimeHostDriving, journal: URL, admissionRoot: URL,
        coordinator: RuntimeCoordinatorAuthority,
        verifyCoordinatorAccount: @escaping @Sendable (IsolatedRuntimeIdentity) throws -> Void = {
            try ServiceAccountProvisioner.verifyExisting(identity: $0)
        },
        drainTimeout: Duration = .seconds(120), components: RuntimeComponentUpdater? = nil,
        relaunch: @escaping @Sendable () -> Void = IsolatedRuntimeHostController.exitForRelaunch,
        liveExecutables: @escaping @Sendable ([uid_t]) throws -> RuntimeHostProcessUse = RuntimeHostPruner
            .processExecutables,
        pruneReplyWait: Duration = .seconds(4)
    ) {
        self.components = components
        self.relaunch = relaunch
        self.storage = RuntimeHostPruner(root: journal.deletingLastPathComponent(), liveExecutables: liveExecutables)
        self.pruneReplyWait = pruneReplyWait
        self.driver = driver
        self.registration = { _ in nil }
        self.journal = journal
        self.gate = RuntimeAdmission(root: admissionRoot)
        self.runtimeCoordinator = coordinator
        self.verifyCoordinatorAccount = verifyCoordinatorAccount
        self.drainTimeout = drainTimeout
        state = Self.initialStatus(journal: journal)
    }

    private static func initialStatus(journal: URL) -> IsolatedRuntimeStatus {
        var state = IsolatedRuntimeStatus()
        if let data = try? RuntimeDurableFile.read(journal, maximumBytes: 65536),
            let status = try? JSONDecoder().decode(IsolatedRuntimeStatus.self, from: data)
        {
            state = status
            if status.phase == "stagingComponents", status.localGeneration == nil, status.rigAttempted != true,
                status.runtimeRigAttempted != true, status.runtimeActionStarted != true
            {
                // Staging precedes the generation, the drain and the fence:
                // an interruption there changed nothing that needs a verify.
                state.phase = "cancelled"
                state.message = "Component staging was interrupted before any drain or runtime change"
                state.error = "The helper stopped while staging; the dedicated runtime is unchanged"
                state.runtimeCancelledBeforeAction = true
                state.actionVerified = true
                state.workerBirth = nil
            } else if !status.isTerminal {
                state.phase = "recoveryRequired"
                state.message = "An interrupted managed runtime operation needs verification"
            }
        } else if FileManager.default.fileExists(atPath: journal.path) {
            state.phase = "recoveryRequired"
            state.message = "Runtime control metadata is unavailable; no lifecycle action is permitted"
        }
        return state
    }

    /// `ownerUID` is the requesting peer's effective uid, which the XPC
    /// server reads from the connection's kernel audit token
    /// (`xpc_connection_get_euid`), never from the request. Uid 0 is root:
    /// it may read status and force a component update, and nothing else.
    /// `force` from any other peer is refused, whatever it asks for.
    public func submit(_ request: IsolatedRuntimeRequest, ownerUID: UInt32) async throws -> IsolatedRuntimeStatus {
        if ownerUID == 0 { return try await submitAsRoot(request) }
        guard request.force == nil else {
            throw MicropodError.message(
                "Only root can force a runtime component update over the protection check: run "
                    + "`sudo micropod runtime update --force`. Nothing was changed")
        }
        guard ownerUID >= 500, state.ownerUID == nil || state.ownerUID == ownerUID,
            state.identity == nil || state.identity?.ownerUID == ownerUID
        else {
            throw MicropodError.message("This runtime belongs to another macOS account")
        }
        if request.action == .status { return statusSnapshot() }
        if request.action == .storage || request.action == .prune {
            // Never an operation: nothing is journaled or recorded.
            let report = request.action == .prune ? await submitPrune(request.operation) : await storageReport()
            var snapshot = state
            snapshot.storage = report
            return snapshot
        }
        if request.action == .probe {
            guard task == nil, !gate.isClosed, let identity = state.identity,
                let digest = state.workerSHA256, let selection = state.selection ?? state.pendingSelection
            else { return state }
            if let probe {
                let observation = try await probe.value
                var snapshot = state
                snapshot.nativeState = observation.state
                snapshot.nativeVersion = observation.nativeVersion
                snapshot.nativeAppRoot = observation.nativeAppRoot
                snapshot.nativeInstallRoot = observation.nativeInstallRoot
                return snapshot
            }
            let attempt = Task { try await self.run(.verify, identity: identity, digest: digest, selection: selection) }
            probe = attempt
            defer { probe = nil }
            adopt(try await attempt.value)
            try save()
            return state
        }
        guard request.action != .session else { throw MicropodError.message("Sessions require a verified IPC peer") }
        if request.action == .cancel {
            task?.cancel()
            return state
        }
        if request.action == .update || request.action == .rollback {
            return try await submitComponentUpdate(request, ownerUID: ownerUID)
        }
        try requireCoordinatorIdentity()
        if state.operation == request.operation {
            guard state.action == request.action else {
                throw MicropodError.message("An operation ID cannot be reused for another action")
            }
            return state
        }
        guard task == nil, probe == nil else {
            throw MicropodError.message("A managed runtime operation is already running")
        }
        guard !componentPlanning else {
            throw MicropodError.message("A runtime component update is being planned")
        }
        // Lenient: an unreadable component journal blocks only updates. A
        // component restart in recovery can always be verified.
        if let record = components?.readLeniently(), !record.phase.isTerminal,
            ![.restarting, .restoringRuntime].contains(record.phase), request.action != .verify
        {
            throw MicropodError.message(
                "Runtime component update \(record.operation.uuidString) is \(record.phase.rawValue); "
                    + "it must finish before another runtime operation")
        }
        if request.action == .verify, gate.isClosed || handoffAttempted {
            state.phase = "recovering"
            state.message = "Verifying the retained private runtime operation"
            try save()
            task = Task { await reconcile() }
            return state
        }
        return try startOperation(request, ownerUID: ownerUID)
    }

    /// A root peer (euid 0 in its audit token): status, and `update` or
    /// `rollback` with `force`, which acts for the runtime's recorded owner.
    /// Everything else is the owner's to ask for.
    private func submitAsRoot(_ request: IsolatedRuntimeRequest) async throws -> IsolatedRuntimeStatus {
        if request.action == .status, request.force == nil { return statusSnapshot() }
        guard request.action == .update || request.action == .rollback else {
            throw MicropodError.message(
                "Root may read status or force a component update (`sudo micropod runtime update --force`); run "
                    + "every other runtime command as the runtime's owner")
        }
        guard request.force == true else {
            throw MicropodError.message(
                "Run `micropod runtime update` as the runtime's owner. Root sends only a forced update "
                    + "(`sudo micropod runtime update --force`)")
        }
        // The owner from root-owned state, never from the request.
        guard let owner = state.identity?.ownerUID, owner >= 500, state.ownerUID == nil || state.ownerUID == owner
        else {
            throw MicropodError.message("Install the dedicated runtime before updating its components")
        }
        return try await submitComponentUpdate(request, ownerUID: owner, force: true)
    }

    private func statusSnapshot() -> IsolatedRuntimeStatus {
        followComponentRuntime()
        var snapshot = state
        snapshot.componentProtocol = components == nil ? nil : RuntimeComponentManifest.protocolVersion
        snapshot.componentUpdate = components?.summary()
        if let components {
            let armed = RuntimeGateHooks.faultArmed()
            snapshot.gateFaultArmed = armed
            snapshot.componentProtection = Self.describeProtection(protection, gateFaultArmed: armed)
            snapshot.forcedComponentUpdate = components.lastForced()
        }
        if let identity = state.identity {
            let pending = gate.root.appendingPathComponent("pending")
            if let files = try? FileManager.default.contentsOfDirectory(
                at: pending, includingPropertiesForKeys: nil)
            {
                snapshot.pendingOperationCount = files.count
                struct PendingRoute: Decodable { let route: String }
                snapshot.pendingOperationRoutes = files.prefix(16).map { file in
                    guard file.pathExtension == "json",
                        UUID(uuidString: file.deletingPathExtension().lastPathComponent) != nil,
                        let bytes = try? RuntimeDurableFile.read(
                            file, maximumBytes: 4096, ownerUID: identity.serviceUID),
                        let item = try? JSONDecoder().decode(PendingRoute.self, from: bytes)
                    else { return "Unconfirmed request" }
                    return String(item.route.prefix(80))
                }
            }
        }
        return snapshot
    }

    /// Records and starts a runtime operation. `stageComponents` first stages
    /// this helper's worker, dedicated API and Apple build, as install does,
    /// so the restart activates them under the usual drain and fence.
    private func startOperation(
        _ request: IsolatedRuntimeRequest, ownerUID: UInt32, staging: ComponentStaging? = nil
    ) throws -> IsolatedRuntimeStatus {
        guard !gate.isClosed, state.phase != "recoveryRequired" else {
            throw MicropodError.message("Verify the retained runtime operation before starting another")
        }
        if let birth = state.workerBirth, try !birth.hasExited() {
            throw MicropodError.message("The prior private worker is still active; no new action was started")
        }
        let history = journal.deletingLastPathComponent().appendingPathComponent("operations")
        try FileManager.default.createDirectory(
            at: history, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        let marker = history.appendingPathComponent(request.operation.uuidString + ".json")
        guard !FileManager.default.fileExists(atPath: marker.path) else {
            throw MicropodError.message(
                "This operation ID was already recorded; check current status instead of replaying it")
        }
        try RuntimeDurableFile.write(request, to: marker)
        state.ownerUID = ownerUID
        state.operation = request.operation
        state.action = request.action
        state.error = nil
        state.workerBirth = nil
        state.rig = nil
        state.rigAttempted = false
        state.runtimeRig = nil
        state.runtimeRigAttempted = false
        state.runtimeCancelledBeforeAction = false
        state.runtimeActionStarted = false
        state.runtimeReleasedStopped = nil
        state.actionVerified = false
        state.localGeneration = nil
        state.phase = "preparing"
        state.message = "Preparing the dedicated runtime"
        try save()
        // Operations come first: a prune stops after the item it is removing,
        // and nothing is staged until it has (``settlePrune()``).
        pruning?.progress.cancel()
        task = Task { await execute(request, ownerUID: ownerUID, staging: staging) }
        return state
    }

    private func execute(_ request: IsolatedRuntimeRequest, ownerUID: UInt32, staging: ComponentStaging? = nil) async {
        defer {
            task = nil
            followComponentRuntime()
            pruneSettledStorage()
        }
        await settlePrune()
        do {
            if request.action == .install {
                try update("installing", "Verifying Apple's runtime and creating the locked service account")
                let prepared = try await driver.prepare(ownerUID: ownerUID)
                if runtimeCoordinator.hasRecord, state.identity != prepared.identity {
                    throw MicropodError.message("Runtime staging changed the enrolled private account")
                }
                state.identity = prepared.identity
                state.pendingSelection = prepared.receipt.selection
                state.workerSHA256 = prepared.workerSHA256
                try update("completed", "Apple container is installed for the dedicated account; start it when ready")
                return
            }
            if let staging {
                // Nothing running changes here; data sessions continue.
                try update(
                    "stagingComponents", "Staging the updated runtime helper, dedicated API and Apple runtime")
                let prepared: PreparedIsolatedRuntime
                switch staging {
                case .install(let source):
                    // The serving build first: restarting onto the copy that
                    // already runs needs no new one (prune removes the rest).
                    var reusing: [ManagedRuntimeLocation.Selection] = []
                    for candidate in [state.selection, state.pendingSelection].compactMap({ $0 })
                    where !reusing.contains(candidate) {
                        reusing.append(candidate)
                    }
                    prepared = try await driver.prepare(ownerUID: ownerUID, components: source, reusing: reusing)
                    guard prepared.workerSHA256 == source.helperSHA256, prepared.api == source.api else {
                        throw MicropodError.message("The staged runtime components are not the verified release")
                    }
                case .restore(let runtime):
                    guard let identity = state.identity else {
                        throw MicropodError.message("The dedicated runtime is not installed")
                    }
                    prepared = try await driver.restore(identity: identity, runtime: runtime)
                    guard prepared.workerSHA256 == runtime.workerSHA256, prepared.api == runtime.api,
                        prepared.receipt.selection == runtime.selection
                    else { throw MicropodError.message("The restored runtime is not the retained one") }
                }
                guard state.identity == prepared.identity else {
                    throw MicropodError.message("Runtime staging changed the private account")
                }
                state.pendingSelection = prepared.receipt.selection
                state.workerSHA256 = prepared.workerSHA256
                try save()
                // A coordinator that will not schedule onto this build is told
                // nothing to drain: the restart settles before any handoff.
                if try runtimeCoordinator.read(identity: prepared.identity) != nil,
                    await coordinatorQualifies() == false
                {
                    state.runtimeCancelledBeforeAction = true
                    state.actionVerified = true
                    state.error =
                        "The rig coordinator does not qualify Apple runtime \(prepared.receipt.selection.version) "
                        + "(\(prepared.receipt.selection.packageSHA256.prefix(12))); nothing was drained and the "
                        + "dedicated runtime is unchanged"
                    try update("failed", "The rig coordinator does not schedule onto this runtime build")
                    return
                }
            }
            guard let identity = state.identity, let digest = state.workerSHA256,
                let selection = state.selection ?? state.pendingSelection
            else {
                throw MicropodError.message("Install the dedicated runtime before using lifecycle controls")
            }
            if request.action == .status || request.action == .verify || request.action == .workload {
                let observation = try await run(
                    request.action, identity: identity, digest: digest, selection: selection)
                adopt(observation)
                try update(
                    "completed",
                    request.action == .workload
                        ? observation.workloadOutput ?? "Isolated workload completed"
                        : "Dedicated runtime readiness checked")
                return
            }
            state.localGeneration = try gate.issueGeneration(operation: request.operation)
            try update("draining", "Waiting for rig work to finish before closing runtime admission")
            let scoped = try runtimeCoordinator.read(identity: identity)
            let legacy = try registration(identity)
            if scoped != nil || legacy != nil {
                state.runtimeRigAttempted = scoped != nil
                state.rigAttempted = scoped == nil
                try save()
                let deadline = ContinuousClock.now.advanced(by: drainTimeout)
                // Until the coordinator answers a drain, it may never have
                // seen this operation; afterwards it has, so a later refusal
                // keeps the handoff.
                var accepted = false
                while true {
                    try Task.checkCancellation()
                    let firstDrain = !accepted && state.runtimeRigAttempted == true
                    let phase: String
                    do {
                        phase = try await handoffPhase("drain")
                    } catch let refusal as RuntimeCoordinatorNotRecorded where firstDrain {
                        try settleUnrecordedHandoff(
                            refusal, phase: "failed",
                            message: "The rig coordinator did not take this maintenance; "
                                + "the dedicated runtime is unchanged")
                        return
                    } catch let unprocessed as RuntimeCoordinatorRefusedUnprocessed where firstDrain {
                        // Refused before the coordinator saw it (an Apple build
                        // the agent does not qualify, for one): nothing holds it.
                        try settleUnrecordedHandoff(
                            unprocessed, phase: "failed",
                            message: "The rig refused this maintenance before recording it; "
                                + "the dedicated runtime is unchanged")
                        return
                    } catch let unsent as RuntimeRigAdmissionError where firstDrain {
                        // Definitely never delivered: the coordinator cannot hold it.
                        try settleUnrecordedHandoff(
                            unsent, phase: "failed",
                            message: "The rig coordinator was unavailable; nothing was drained "
                                + "and the dedicated runtime is unchanged")
                        return
                    }
                    accepted = true
                    if phase == "drained" { break }
                    guard phase == "draining" else {
                        throw MicropodError.message("Rig drain is incomplete; current work was left running")
                    }
                    guard ContinuousClock.now < deadline else {
                        try await abandonDrain()
                        return
                    }
                    try await Task.sleep(
                        until: min(ContinuousClock.now.advanced(by: .milliseconds(500)), deadline),
                        clock: .continuous)
                }
            }
            try Task.checkCancellation()
            let evidence = await staleOperationEvidence(identity: identity, digest: digest, selection: selection)
            let gateDeadline = ContinuousClock.now.advanced(by: .seconds(10))
            while fence == nil {
                try Task.checkCancellation()
                do { fence = try gate.begin(operation: request.operation, evidence: evidence) } catch {
                    guard !gate.isClosed, ContinuousClock.now < gateDeadline else { throw error }
                    try await Task.sleep(for: .milliseconds(50))
                }
            }
            guard fence?.fence.generation == state.localGeneration else {
                throw MicropodError.message("Runtime admission generation changed")
            }
            try publishFence()
            if handoffAttempted { try await requireHandoff("prepare", phase: "prepared") }
            let before = try await run(.verify, identity: identity, digest: digest, selection: selection)
            if request.action == .start, before.state == "nativeReady", state.pendingSelection == nil {
                // A ready native runtime may still need its independent API
                // service restored after an interrupted setup.
                if handoffAttempted { try await requireHandoff("begin", phase: "begun") }
                try beginRuntimeAction()
                let ready = try await run(.start, identity: identity, digest: digest, selection: selection)
                adopt(ready)
                try await finish()
                return
            }
            // Refusal for active workloads must precede actionStarted. That
            // allows verified cancellation to reopen admission so those same
            // workloads can finish or be stopped through the data plane.
            _ = try await run(.verify, identity: identity, digest: digest, selection: selection, requiresIdle: true)
            try Task.checkCancellation()
            if handoffAttempted { try await requireHandoff("begin", phase: "begun") }
            try beginRuntimeAction()
            try update("stopping", "Settling the drained dedicated runtime and API")
            _ = try await run(.stop, identity: identity, digest: digest, selection: selection)
            if request.action == .stop {
                let observed = try await run(.verify, identity: identity, digest: digest, selection: selection)
                guard observed.state == "stopped" else {
                    throw MicropodError.message("Private runtime stop is unconfirmed")
                }
                adopt(observed)
                try await finish()
                return
            }
            state.selection = state.pendingSelection ?? state.selection
            state.pendingSelection = nil
            try driver.activateAPI(identity: identity, selection: state.selection!)
            try update("starting", "Starting Apple's runtime in the dedicated account")
            let started = try await run(.start, identity: identity, digest: digest, selection: state.selection!)
            guard started.state == "nativeReady" else {
                throw MicropodError.message("Private native readiness is unconfirmed")
            }
            adopt(started)
            try update("verifying", "Checking the exact private native runtime")
            let verified = try await run(.verify, identity: identity, digest: digest, selection: state.selection!)
            guard verified.state == "nativeReady" else {
                throw MicropodError.message("Private native readiness is unconfirmed")
            }
            adopt(verified)
            try await finish()
        } catch { fail(error) }
    }

    private func run(
        _ action: IsolatedRuntimeAction, identity: IsolatedRuntimeIdentity, digest: String,
        selection: ManagedRuntimeLocation.Selection, requiresIdle: Bool = false
    ) async throws -> IsolatedRuntimeObservation {
        guard !workerRunning else {
            throw MicropodError.message("A private runtime verification or action is already running")
        }
        workerRunning = true
        defer { workerRunning = false }
        let previous = state.workerBirth
        if let previous, try !previous.hasExited() {
            throw MicropodError.message("The previous private worker is still active; no action was retried")
        }
        state.workerBirth = nil
        try save()
        return try await driver.run(
            identity: identity, workerSHA256: digest,
            request: .init(
                action: action, selection: selection, maintenanceOwner: fence?.fence.operation,
                requiresIdle: requiresIdle)
        ) { birth in
            try await self.recordWorker(birth)
        }
    }
    /// A container listing for ``RuntimeAdmission/begin`` when receipts are
    /// waiting, so stale ones for containers the runtime no longer lists
    /// can be retired. Nil when none wait or the runtime cannot list; begin
    /// then judges them without it.
    private func staleOperationEvidence(
        identity: IsolatedRuntimeIdentity, digest: String, selection: ManagedRuntimeLocation.Selection
    ) async -> StaleOperationEvidence? {
        guard gate.hasPendingOperations else { return nil }
        let requested = Date()
        guard let observed = try? await run(.verify, identity: identity, digest: digest, selection: selection),
            observed.state == "nativeReady", let ids = observed.containerIDs
        else { return nil }
        return StaleOperationEvidence(observedAt: requested, liveContainers: Set(ids))
    }
    private func recordWorker(_ birth: RuntimeProcessBirth) throws {
        guard birth.uid == state.identity?.serviceUID else { throw MicropodError.message("Private worker uid changed") }
        state.workerBirth = birth
        try save()
    }
    private func reconcile() async {
        defer {
            task = nil
            followComponentRuntime()
            pruneSettledStorage()
        }
        await settlePrune()
        do {
            guard let id = state.operation, let identity = state.identity, let digest = state.workerSHA256,
                let selection = state.selection ?? state.pendingSelection
            else { throw MicropodError.message("Recovery metadata is incomplete") }
            if let birth = state.workerBirth, try !birth.hasExited() {
                throw MicropodError.message("The prior runtime worker remains active; wait for its outcome")
            }
            if !gate.isClosed, state.actionVerified == true {
                if state.runtimeReleasedStopped == true {
                    // The stopped release's reply was lost: confirm it again.
                    let observed = try await run(.verify, identity: identity, digest: digest, selection: selection)
                    guard observed.state == "stopped" else {
                        throw MicropodError.message("The stopped runtime changed; no runtime command was replayed")
                    }
                    try await releaseStopped(observed)
                    return
                }
                if state.runtimeCancelledBeforeAction == true {
                    if handoffAttempted { try await requireHandoff("abortComplete", phase: "cancelled") }
                    clearHandoff()
                    state.workerBirth = nil
                    try update("blocked", "Preparation was cancelled before any private runtime change")
                    return
                }
                let observed = try await run(.verify, identity: identity, digest: digest, selection: selection)
                guard observed.state == (state.action == .stop ? "stopped" : "nativeReady") else {
                    throw MicropodError.message("The retained native outcome changed; no runtime command was replayed")
                }
                adopt(observed)
                try await finish()
                return
            }
            if !gate.isClosed, handoffAttempted {
                guard state.runtimeActionStarted == false else {
                    throw MicropodError.message("The retained runtime action may have begun; cancellation is refused")
                }
                do {
                    try await requireHandoff("abort", phase: "aborting")
                } catch let refusal as RuntimeCoordinatorNotRecorded where state.runtimeRigAttempted == true {
                    // A first drain the coordinator refused before recording
                    // left this handoff retained; it can never be aborted there.
                    try settleUnrecordedHandoff(
                        refusal, phase: "cancelled",
                        message: "Maintenance settled before any runtime change; "
                            + "the rig coordinator has no record of it")
                    return
                }
                state.runtimeCancelledBeforeAction = true
                state.actionVerified = true
                try update("releasing", "Cancelling rig preparation before any private runtime change")
                try await requireHandoff("abortComplete", phase: "cancelled")
                clearHandoff()
                try update("cancelled", "Rig preparation was cancelled before any private runtime change")
                return
            }
            if fence == nil { fence = try gate.begin(operation: id, recovering: true) }
            try publishFence()
            if fence?.fence.actionStarted == false {
                // The exact durable local fence positively precedes every
                // native action. It can settle a crash between saving intent
                // and marking that fence, after the worker's exit was proved.
                state.runtimeActionStarted = false
                try save()
                if handoffAttempted { try await requireHandoff("abort", phase: "aborting") }
                state.actionVerified = true
                state.runtimeCancelledBeforeAction = true
                try update("releasing", "Cancelling runtime preparation before any change")
                try fence?.releaseAfterVerification()
                fence = nil
                state.workerBirth = nil
                if handoffAttempted { try await requireHandoff("abortComplete", phase: "cancelled") }
                clearHandoff()
                try update(
                    "blocked",
                    "Preparation ended before any private runtime change; the existing user runtime is unchanged")
                return
            }
            let observed = try await run(.verify, identity: identity, digest: digest, selection: selection)
            let expected = state.action == .stop ? "stopped" : "nativeReady"
            guard observed.state == expected else {
                if observed.state == "stopped", state.runtimeRigAttempted == true {
                    // The action began and the runtime is positively stopped:
                    // the new build did not come up. Settle with the rig held.
                    try await releaseStopped(observed)
                    return
                }
                throw MicropodError.message(
                    "The retained runtime outcome is unconfirmed; no stop or start was replayed")
            }
            adopt(observed)
            try await finish()
        } catch { fail(error) }
    }
    /// Rig work outlived the drain deadline. No fence was taken and no
    /// native action began, so abandon the maintenance with the same two-stage
    /// abort that recovery uses: the rig resumes leasing at once instead of
    /// staying held until `micropod runtime recover`, and the runtime is left
    /// exactly as it was. A failed abort still falls through to recovery.
    private func abandonDrain() async throws {
        let timedOut = "Rig work did not drain within \(drainTimeout.components.seconds) s"
        do {
            try await requireHandoff("abort", phase: "aborting")
            state.runtimeCancelledBeforeAction = true
            state.actionVerified = true
            try update("releasing", "\(timedOut); releasing the rig before any runtime change")
            try await requireHandoff("abortComplete", phase: "cancelled")
        } catch {
            throw MicropodError.message("\(timedOut); abandoning the maintenance failed: \(error.localizedDescription)")
        }
        clearHandoff()
        state.workerBirth = nil
        state.error = "\(timedOut); the maintenance was abandoned and the dedicated runtime is unchanged"
        try update("cancelled", "Maintenance abandoned before any runtime change; the dedicated runtime is unchanged")
    }
    /// The coordinator holds no record of this operation
    /// (``RuntimeCoordinatorNotRecorded``). With no local fence, no runtime
    /// action begun and no worker alive, nothing anywhere remains to
    /// coordinate, so the handoff settles here instead of waiting in recovery
    /// for an abort the coordinator cannot give. Otherwise the refusal stands.
    private func settleUnrecordedHandoff(_ why: Error, phase: String, message: String) throws {
        guard !gate.isClosed, fence == nil, state.runtimeActionStarted != true,
            try state.workerBirth?.hasExited() != false
        else { throw why }
        clearHandoff()
        state.runtimeCancelledBeforeAction = true
        state.actionVerified = true
        state.workerBirth = nil
        state.error = why.localizedDescription
        try update(phase, message)
    }
    private func adopt(_ observation: IsolatedRuntimeObservation) {
        state.nativeState = observation.state
        state.nativeVersion = observation.nativeVersion
        state.nativeAppRoot = observation.nativeAppRoot
        state.nativeInstallRoot = observation.nativeInstallRoot
    }
    private func finish() async throws {
        state.actionVerified = true
        try update("releasing", "Dedicated runtime verified; completing maintenance")
        if handoffAttempted, gate.isClosed { try await requireHandoff("verify", phase: "verified") }
        try fence?.releaseAfterVerification()
        fence = nil
        if handoffAttempted { try await requireHandoff("complete", phase: "completed") }
        clearHandoff()
        state.workerBirth = nil
        state.error = nil
        try update(
            "completed",
            state.action == .stop
                ? "Dedicated runtime stopped; the existing user runtime is unchanged"
                : "Dedicated native runtime is ready")
    }
    private var handoffAttempted: Bool { state.rigAttempted == true || state.runtimeRigAttempted == true }

    /// The release kind a completed action reports.
    private var completedKind: RuntimeCoordinationReleaseKind {
        state.action == .stop || state.runtimeReleasedStopped == true ? .stopped : .running
    }

    /// A start or restart whose action began and left the runtime verified
    /// stopped. Before, only its target state could release it, so the rig
    /// waited in recovery for an outcome that would never come. It is
    /// released as stopped: Cuttlefish keeps intake paused, and only a new
    /// explicit start (or `micropod runtime update --rollback`) resumes work.
    /// An older coordinator refuses this, and the operation stays in recovery.
    private func releaseStopped(_ observed: IsolatedRuntimeObservation) async throws {
        adopt(observed)
        state.runtimeReleasedStopped = true
        state.actionVerified = true
        try update("releasing", "The dedicated runtime did not come up and is stopped; releasing the rig paused")
        try fence?.releaseAfterVerification()
        fence = nil
        try await requireHandoff("complete", phase: "completed")
        clearHandoff()
        state.workerBirth = nil
        state.error =
            "The dedicated runtime did not start after its change and is stopped. Rig intake stays paused until "
            + "`micropod runtime start` or `micropod runtime update --rollback`"
        try update("failed", "Dedicated runtime is stopped; rig intake stays paused")
    }

    private func clearHandoff() {
        state.rigAttempted = false
        state.runtimeRigAttempted = false
    }

    private func handoffPhase(_ action: String) async throws -> String {
        if state.runtimeRigAttempted == true { return try await scopedTransition(action).phase }
        return try await rigTransition(action)?.phase ?? ""
    }

    private func requireHandoff(_ action: String, phase: String) async throws {
        if state.runtimeRigAttempted == true {
            let reply = try await scopedTransition(action)
            guard reply.phase == phase else {
                throw MicropodError.message("The exact private runtime handoff is unconfirmed; admission remains held")
            }
        } else {
            _ = try await requireRig(action, phase: phase)
        }
    }

    private func scopedTransition(_ action: String) async throws -> RuntimeCoordinationRigReply {
        guard let identity = state.identity, let record = try runtimeCoordinator.read(identity: identity) else {
            throw MicropodError.message("The private runtime coordinator is unavailable")
        }
        let operation = try coordinatedOperation()
        let releaseKind: RuntimeCoordinationReleaseKind? =
            action == "abortComplete"
            ? .cancelled : (action == "complete" ? completedKind : nil)
        let challenge = try runtimeCoordinator.issueOperationChallenge(
            identity: identity, peer: record.peer, operation: operation,
            purpose: releaseKind == nil ? "maintenance" : "release-observation")
        defer { runtimeCoordinator.discardChallenge(challenge) }
        let reply = try await driver.coordinateRuntime(
            identity: identity, peer: record.peer,
            call: .init(
                action: action, operation: operation, enrollment: record.enrollment,
                challenge: challenge, releaseKind: releaseKind))
        guard reply.schemaVersion == RuntimeCoordinationEnrollment.capability,
            reply.scope == RuntimeCoordinationEnrollment.runtimeScope, reply.operation == operation.id
        else { throw MicropodError.message("The private runtime handoff changed identity") }
        if reply.phase == RuntimeCoordinationRigReply.notRecordedPhase {
            throw RuntimeCoordinatorNotRecorded(reason: reply.reason ?? "")
        }
        if reply.phase == RuntimeCoordinationRigReply.refusedPhase {
            // The agent refused the call before its coordinator saw it.
            throw RuntimeCoordinatorRefusedUnprocessed(reason: reply.reason ?? "")
        }
        if let reason = reply.reason, !reason.isEmpty, reply.phase != "draining" {
            throw MicropodError.message(reason)
        }
        if let kind = releaseKind {
            guard let retained = state.runtimeRig, let proof = reply.releaseProof, reply.maintenanceProof == nil else {
                throw MicropodError.message("The retained private release proof is unavailable")
            }
            _ = try runtimeCoordinator.observeRelease(
                proof, challenge: challenge, identity: identity, peer: record.peer, retained: retained, kind: kind)
        } else if reply.phase != "draining" {
            guard let proof = reply.maintenanceProof, reply.releaseProof == nil, let snapshot = reply.state else {
                throw MicropodError.message("The signed private scheduler fence is unavailable")
            }
            let receipt = try runtimeCoordinator.authorizeMaintenance(
                proof, challenge: challenge, identity: identity, peer: record.peer,
                operation: operation, resourceGeneration: snapshot.generation)
            if let old = state.runtimeRig {
                guard old.enrollment == receipt.enrollment, old.operation == receipt.operation,
                    old.resourceGeneration == receipt.resourceGeneration
                else { throw MicropodError.message("The retained private runtime resource owner changed") }
            }
            state.runtimeRig = receipt
            try save()
        }
        return reply
    }

    private func rigTransition(_ action: String) async throws -> RuntimeRigReceipt? {
        guard let identity = state.identity, let operation = state.operation, let generation = state.localGeneration,
            let selection = state.pendingSelection ?? state.selection
        else { throw MicropodError.message("Rig maintenance metadata is incomplete") }
        let receipt = try await driver.rigTransition(
            identity: identity, operation: operation, action: action,
            installRoot: RootRuntimeStorage.apple.appendingPathComponent("versions/" + selection.directoryName),
            generation: generation, targetState: state.action == .stop ? "stopped" : "running")
        if let old = state.rig, !old.hostID.isEmpty, let receipt,
            receipt.hostID != old.hostID || receipt.owner != old.owner || receipt.generation != old.generation
        {
            throw MicropodError.message("The retained rig maintenance owner changed")
        }
        state.rig = receipt
        try save()
        return receipt
    }
    private func requireRig(_ action: String, phase: String) async throws -> RuntimeRigReceipt {
        guard let receipt = try await rigTransition(action),
            receipt.phase == phase || (action == "verify" && receipt.phase == "completed")
        else {
            throw MicropodError.message("Rig maintenance \(action) is unconfirmed; admission remains closed")
        }
        return receipt
    }

    public func rigProof(_ call: IsolatedRuntimeRigCall, identity: IsolatedRuntimeIdentity) async throws
        -> IsolatedRuntimeRigProof
    {
        if call.action == "enroll" {
            guard !runtimeCoordinator.hasRecord else {
                throw MicropodError.message(
                    "Runtime-only coordination cannot enroll the public provider or physical host")
            }
            guard let host = call.hostID, !host.isEmpty, host.utf8.count <= 128,
                host.utf8.allSatisfy({
                    (48...57).contains($0) || (65...90).contains($0) || (97...122).contains($0)
                        || [45, 46, 58, 95].contains($0)
                })
            else {
                throw MicropodError.message("The runtime rig host identity is invalid")
            }
            if let old = try IsolatedRuntimeRigRegistration.read(identity: identity) {
                guard old.hostID == host else {
                    throw MicropodError.message("The runtime is enrolled with another rig host")
                }
            } else {
                guard task == nil, !gate.isClosed else {
                    throw MicropodError.message("Complete runtime maintenance before enrolling the rig")
                }
                try RuntimeDurableFile.write(
                    IsolatedRuntimeRigRegistration(identity: identity, hostID: host),
                    to: IsolatedRuntimeRigRegistration.fileURL)
                try FileManager.default.setAttributes(
                    [.posixPermissions: 0o644], ofItemAtPath: IsolatedRuntimeRigRegistration.fileURL.path)
            }
            return .init(
                identity: identity, hostID: host, operation: nil, generation: nil,
                admissionClosed: false, actionVerified: false, phase: "enrolled")
        }
        guard ["coverage", "readiness"].contains(call.action),
            let registration = try IsolatedRuntimeRigRegistration.read(identity: identity),
            state.identity == identity, call.operation == state.operation, call.generation == state.localGeneration,
            call.operation != nil, call.generation != nil
        else { throw MicropodError.message("The runtime proof does not match the rig operation") }
        let closed = gate.isClosed
        if closed {
            guard let fence, try gate.readFence() == fence.fence, fence.fence.generation == call.generation else {
                throw MicropodError.message("The runtime helper does not own the retained admission fence")
            }
        } else {
            guard (state.actionVerified == true && state.phase == "releasing") || state.phase == "recovering" else {
                throw MicropodError.message("Runtime admission proof is unavailable")
            }
        }
        var observation: IsolatedRuntimeObservation?
        if call.action == "readiness" {
            guard let digest = state.workerSHA256, let selection = state.selection ?? state.pendingSelection else {
                throw MicropodError.message("The runtime verification metadata is incomplete")
            }
            observation = try await run(.verify, identity: identity, digest: digest, selection: selection)
        }
        return .init(
            identity: identity, hostID: registration.hostID, operation: state.operation,
            generation: state.localGeneration,
            admissionClosed: closed, actionVerified: state.actionVerified == true, phase: state.phase,
            nativeState: observation?.state, nativeVersion: observation?.nativeVersion,
            nativeInstallRoot: observation?.nativeInstallRoot, nativeAppRoot: observation?.nativeAppRoot)
    }

    /// Runtime-only enrollment does not mutate rig.json, select a public API,
    /// reopen scheduler admission or grant host update/reboot authority.
    public func coordinateRuntime(
        _ call: RuntimeCoordinationCall, identity: IsolatedRuntimeIdentity, peer: RuntimeProcessBirth
    ) throws -> RuntimeCoordinationReply {
        guard state.identity == identity, try registration(identity) == nil,
            try RuntimeProcessBirth.read(peer.pid) == peer, peer.uid == identity.ownerUID
        else { throw MicropodError.message("The dedicated runtime coordinator identity is unconfirmed") }
        try verifyCoordinatorAccount(identity)
        if call.action == "runtime-inspect" {
            guard call.purpose == nil || call.purpose == RuntimeHelperAttestation.purpose, call.proof == nil,
                call.challenge == nil
            else {
                throw MicropodError.message("The runtime inspection request is invalid")
            }
            // Public identity facts only: no nonce, session, registration,
            // admission transition or lifecycle permission is issued here.
            // The install attestation is added only when asked for, so a
            // coordinator that decodes replies strictly is unaffected.
            return .init(
                identity: identity, peer: peer,
                attestation: call.purpose == nil ? nil : helperAttestation())
        }
        if call.action == "runtime-recovery-challenge" || call.action == "runtime-reconcile-peer" {
            guard call.purpose == nil, task == nil, probe == nil, !workerRunning, !gate.isClosed,
                state.phase == "recoveryRequired", state.actionVerified == true, state.runtimeRigAttempted == true,
                try state.workerBirth?.hasExited() != false,
                let retained = state.runtimeRig, try coordinatedOperation() == retained.operation
            else {
                throw MicropodError.message("Only the exact released runtime receipt can refresh its departed peer")
            }
            if call.action == "runtime-recovery-challenge" {
                guard call.challenge == nil, call.proof == nil else {
                    throw MicropodError.message("The release recovery challenge request is invalid")
                }
                let challenge = try runtimeCoordinator.issueReleaseRebindingChallenge(
                    identity: identity, peer: peer, retained: retained)
                return .init(
                    identity: identity, peer: peer, challenge: challenge, enrollment: retained.enrollment,
                    coverage: try runtimeCoverage())
            }
            guard let proof = call.proof, let challenge = call.challenge else {
                throw MicropodError.message("The release recovery proof is incomplete")
            }
            let kind: RuntimeCoordinationReleaseKind =
                state.runtimeCancelledBeforeAction == true ? .cancelled : completedKind
            let enrollment = try runtimeCoordinator.rebindReleasedPeer(
                proof, challenge: challenge, identity: identity, peer: peer, retained: retained, kind: kind)
            return .init(identity: identity, peer: peer, enrollment: enrollment)
        }
        if call.action == "runtime-observe" {
            guard call.purpose == nil, call.proof == nil, call.challenge == nil,
                let record = try runtimeCoordinator.read(identity: identity), record.peer == peer
            else { throw MicropodError.message("The runtime observation request is invalid") }
            return .init(
                identity: identity, peer: peer, enrollment: record.enrollment,
                coverage: try runtimeCoverage())
        }
        let enrolling =
            call.action == "runtime-enroll" || (call.action == "runtime-challenge" && call.purpose == "enrollment")
        if enrolling {
            let exited = try state.workerBirth.map { try $0.hasExited() } ?? true
            guard !workerRunning, probe == nil, exited,
                Self.sessionMayContinue(state, gateClosed: gate.isClosed, taskActive: task != nil)
                    || (runtimeCoordinator.hasRecord && handoffAttempted && state.localGeneration != nil)
            else {
                throw MicropodError.message(
                    "Wait for the retained private worker before refreshing coordinator identity")
            }
        } else {
            // Data credentials can renew while a drain waits for existing work,
            // or while immutable installer files are staged. They confer no
            // new lease or lifecycle permission, and every API request still
            // crosses the common runtime admission gate.
            guard Self.sessionMayContinue(state, gateClosed: gate.isClosed, taskActive: task != nil) else {
                throw MicropodError.message("Complete retained runtime maintenance before opening a data session")
            }
        }
        switch call.action {
        case "runtime-challenge":
            guard let purpose = call.purpose, call.proof == nil, call.challenge == nil else {
                throw MicropodError.message("The runtime challenge request is invalid")
            }
            let challenge = try runtimeCoordinator.issueChallenge(identity: identity, peer: peer, purpose: purpose)
            return .init(identity: identity, peer: peer, challenge: challenge)
        case "runtime-enroll", "runtime-session":
            guard call.purpose == nil, let proof = call.proof, let challenge = call.challenge else {
                throw MicropodError.message("The runtime coordination request is incomplete")
            }
            if call.action == "runtime-enroll" {
                var required: RuntimeCoordinationEnrollment?
                if handoffAttempted {
                    required = try runtimeCoordinator.read(identity: identity)?.enrollment
                    if let retained = state.runtimeRig { required = retained.enrollment }
                }
                let enrollment = try runtimeCoordinator.enroll(
                    proof, challenge: challenge, identity: identity, peer: peer, requiredEnrollment: required)
                return .init(identity: identity, peer: peer, enrollment: enrollment)
            }
            let verified = try runtimeCoordinator.authorizeSession(
                proof, challenge: challenge, identity: identity, peer: peer)
            let session = try IsolatedRuntimeSessionStore.issue(
                identity: identity, subject: peer, expiresAt: Date(timeIntervalSince1970: Double(verified.exp)))
            return .init(identity: identity, peer: peer, enrollment: verified.enrollment, session: session)
        default:
            throw MicropodError.message("Unknown runtime coordination request")
        }
    }

    private func runtimeCoverage() throws -> RuntimeCoordinationCoverage {
        let operation = try coordinatedOperation()
        let closed = gate.isClosed
        let retainedFence = closed ? try gate.readFence() : nil
        if let retainedFence {
            guard retainedFence.operation == state.operation, retainedFence.generation == state.localGeneration else {
                throw MicropodError.message("Runtime observation does not own the admission fence")
            }
        }
        let workerActive = try state.workerBirth.map { try !$0.hasExited() } ?? false
        guard state.runtimeActionStarted != nil,
            closed || state.runtimeActionStarted == false || state.actionVerified == true,
            state.runtimeCancelledBeforeAction != true || state.runtimeActionStarted == false
        else { throw MicropodError.message("The private runtime action outcome remains uncertain") }
        return .init(
            operation: operation, phase: state.phase, admissionClosed: closed,
            actionStarted: retainedFence?.actionStarted == true || state.runtimeActionStarted == true,
            actionVerified: state.actionVerified == true,
            cancelledBeforeAction: state.runtimeCancelledBeforeAction == true,
            workerActive: workerRunning || workerActive, nativeState: state.nativeState,
            nativeVersion: state.nativeVersion, nativeAppRoot: state.nativeAppRoot,
            nativeInstallRoot: state.nativeInstallRoot)
    }

    static func sessionMayContinue(_ state: IsolatedRuntimeStatus, gateClosed: Bool, taskActive: Bool) -> Bool {
        guard !gateClosed else { return false }
        let retained = state.rigAttempted == true || state.runtimeRigAttempted == true
        if !taskActive, !retained,
            state.phase == "completed"
                || (state.runtimeCancelledBeforeAction == true && ["blocked", "cancelled"].contains(state.phase))
        {
            return true
        }
        guard state.runtimeActionStarted == false else { return false }
        return (state.phase == "draining" && state.runtimeRigAttempted == true)
            || (state.action == .install && ["preparing", "installing"].contains(state.phase))
            // A component update stages before it drains: nothing changed yet.
            || (state.phase == "stagingComponents" && state.localGeneration == nil && !retained)
    }

    private func coordinatedOperation() throws -> RuntimeCoordinationOperation {
        guard let operation = state.operation, let identity = state.identity, let action = state.action,
            let generation = state.localGeneration, generation <= UInt64(Int64.max),
            let selection = state.pendingSelection ?? state.selection
        else { throw MicropodError.message("The private runtime operation is incomplete") }
        return try .init(
            operation: operation, identity: identity, action: action.rawValue,
            localGeneration: Int64(generation), selection: selection)
    }

    // MARK: Storage

    /// A prune running (or run) off the actor.
    struct PruneRun: Sendable {
        let id: UUID
        /// The `prune` requests it answers. An automatic prune answers none
        /// until a request joins it.
        var operations: Set<UUID>
        let progress: RuntimeHostPruneProgress
        /// Ends once the actor has recorded the outcome (``pruneFinished(_:)``).
        let task: Task<Void, Never>
    }

    /// Why `RuntimeHost` cannot be pruned now (and the label every item is
    /// kept for meanwhile), or nil once every runtime operation, component
    /// update and prune has settled. Staging happens only inside an
    /// operation, which waits for any prune before it stages
    /// (``settlePrune()``), so nothing a prune sees can be half-staged.
    private func storageBlocked() -> (label: String, reason: String)? {
        guard state.identity != nil else {
            return ("runtime not installed", "the dedicated runtime is not installed")
        }
        if pruning != nil { return ("being pruned", "a prune is already removing what nothing keeps") }
        guard (try? componentsIdle) == true else {
            return (
                "operation in progress",
                "a runtime operation is in progress or needs verification (`micropod runtime recover`)"
            )
        }
        if let components, Self.exists(components.journal) {
            guard let record = try? components.read() else {
                return ("records unreadable", "the runtime component journal is unreadable")
            }
            guard record.phase.isTerminal else {
                return (
                    "update in progress",
                    "runtime component update \(record.operation.uuidString) is \(record.phase.rawValue)"
                )
            }
        }
        return nil
    }

    /// Every record that keeps part of `RuntimeHost`: the serving and staged
    /// Apple builds and worker, the observed install root, the active and
    /// staged dedicated API configurations and launchd jobs, and the
    /// rollback target. Throws when one exists but cannot be read: then
    /// nothing is unreferenced.
    private func storageReferences() throws -> RuntimeHostReferences {
        var references = RuntimeHostReferences()
        references.keep(state.selection, for: "serving")
        references.keep(state.pendingSelection, for: "staged for the next restart")
        references.keep(path: state.nativeInstallRoot, under: storage.root, for: "running")
        references.keep(path: state.runtimeRig?.operation.installRoot, under: storage.root, for: "rig maintenance")
        references.keepTool(state.workerSHA256, for: "worker")
        if let identity = state.identity, let api = components?.environment.activeAPI(identity: identity) {
            references.keepTool(api.toolDirectoryName, for: "dedicated API")
        }
        try RuntimeHostStorage.addServiceReferences(to: &references, root: storage.root, owner: geteuid(), strict: true)
        if let components, Self.exists(components.journal), let record = try components.read(),
            let previous = record.previousRuntime
        {
            references.keep(previous.selection, for: "rollback")
            references.keepTool(previous.workerSHA256, for: "rollback worker")
            references.keepTool(previous.api.toolDirectoryName, for: "rollback dedicated API")
        }
        return references
    }

    private static func exists(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0
    }

    private static func unreadable(_ error: Error) -> RuntimeHostReferences {
        var unknown = RuntimeHostReferences()
        unknown.keepEverything(
            for: "A runtime record is unreadable (\(error.localizedDescription)); nothing counts as reclaimable")
        return unknown
    }

    /// A prune reply that removed nothing, and why.
    private static func unpruned(_ report: IsolatedRuntimeStorageReport, _ note: String?)
        -> IsolatedRuntimeStorageReport
    {
        var report = report
        if let note { report.note = note }
        report.removed = []
        report.removedBytes = 0
        report.incomplete = true
        return report
    }

    /// The `storage` reply: exactly what a prune would remove now. The same
    /// records and the same live processes decide it, and while an operation,
    /// update or prune is in flight nothing is reclaimable, as a prune then
    /// removes nothing. Measured off the actor.
    private func storageReport() async -> IsolatedRuntimeStorageReport {
        let references: RuntimeHostReferences
        do { references = try storageReferences() } catch { references = Self.unreadable(error) }
        let blocked = storageBlocked()
        let uids = state.identity.map { [$0.serviceUID, $0.ownerUID] } ?? []
        let pruner = storage
        return await Task.detached { pruner.report(references: references, uids: uids, blocked: blocked) }.value
    }

    /// A `prune` request. Starts the prune off the actor, or joins the one
    /// running (one at a time), then waits up to ``pruneReplyWait``: the
    /// reply is its outcome, or its progress (`inProgress`) while it still
    /// removes. Asking again with the same operation waits again, and
    /// returns the outcome once it has finished. A prune that cannot run
    /// now removes nothing and says why.
    private func submitPrune(_ operation: UUID) async -> IsolatedRuntimeStorageReport {
        if let run = pruning, run.operations.contains(operation) { return await reply(run) }
        if let run = finishedPrunes.last(where: { $0.operations.contains(operation) }) { return await reply(run) }
        if var run = pruning {
            run.operations.insert(operation)
            pruning = run
            return await reply(run)
        }
        let references: RuntimeHostReferences
        do { references = try storageReferences() } catch {
            let pruner = storage
            let unknown = Self.unreadable(error)
            return Self.unpruned(await Task.detached { pruner.report(references: unknown) }.value, nil)
        }
        guard let identity = state.identity, storageBlocked() == nil else {
            let blocked = storageBlocked() ?? ("runtime not installed", "the dedicated runtime is not installed")
            let pruner = storage
            let report = await Task.detached { pruner.report(references: references, uids: [], blocked: blocked) }
                .value
            return Self.unpruned(report, "Nothing was pruned: " + blocked.reason)
        }
        return await reply(startPrune(references: references, identity: identity, answering: [operation]))
    }

    /// `run`'s outcome once it has one, else its progress after
    /// ``pruneReplyWait``.
    private func reply(_ run: PruneRun) async -> IsolatedRuntimeStorageReport {
        let deadline = ContinuousClock.now.advanced(by: pruneReplyWait)
        while run.progress.result == nil, ContinuousClock.now < deadline {
            try? await Task.sleep(for: .milliseconds(20))
        }
        return run.progress.result ?? run.progress.snapshot()
    }

    /// Starts a prune off the actor. The caller has established that
    /// nothing is in flight (``storageBlocked()``).
    private func startPrune(
        references: RuntimeHostReferences, identity: IsolatedRuntimeIdentity, answering operations: Set<UUID>
    ) -> PruneRun {
        let id = UUID()
        let progress = RuntimeHostPruneProgress()
        let pruner = storage
        let uids = [identity.serviceUID, identity.ownerUID]
        let task = Task.detached {
            let report: IsolatedRuntimeStorageReport
            do { report = try pruner.prune(references: references, uids: uids, progress: progress) } catch {
                // What live processes use is unknown: nothing went.
                var held = references
                held.keepEverything(
                    for: "Nothing was pruned: \(error.localizedDescription)", label: "process unidentified")
                report = Self.unpruned(pruner.report(references: held), nil)
            }
            progress.finish(report)
            await self.pruneFinished(id)
        }
        let run = PruneRun(id: id, operations: operations, progress: progress, task: task)
        pruning = run
        return run
    }

    /// Records a finished prune (kept briefly for the requests polling it)
    /// and logs what it did, or why it did not.
    private func pruneFinished(_ id: UUID) {
        guard let run = pruning, run.id == id else { return }
        pruning = nil
        finishedPrunes.append(run)
        if finishedPrunes.count > 8 { finishedPrunes.removeFirst(finishedPrunes.count - 8) }
        guard let report = run.progress.result else { return }
        let removed = report.removed ?? []
        if !removed.isEmpty {
            fputs(
                "Pruned \(removed.count) unreferenced runtime item(s): "
                    + "\(ByteFormat.string(report.removedBytes ?? 0))\n", stderr)
        }
        if report.incomplete == true || !(report.failed ?? []).isEmpty, let note = report.note {
            fputs("Runtime prune incomplete: \(note)\n", stderr)
        }
    }

    /// Waits for the running prune, asking it to stop after the item it is
    /// removing. Every operation calls this before it stages anything; none
    /// can start meanwhile (``storageBlocked()``).
    private func settlePrune() async {
        while let run = pruning {
            run.progress.cancel()
            await run.task.value
        }
    }

    /// Waits for a running prune to finish on its own (tests).
    func waitForPrune() async {
        while let run = pruning { await run.task.value }
    }

    /// Runs whenever an operation, a recovery or a component update settles,
    /// and at every helper start: removes, off the actor, what no record
    /// keeps. When it cannot run now it logs why; the next settled operation
    /// tries again.
    private func pruneSettledStorage() {
        if let blocked = storageBlocked() {
            fputs("Automatic runtime prune skipped: \(blocked.reason)\n", stderr)
            return
        }
        guard let identity = state.identity else { return }
        do {
            _ = startPrune(references: try storageReferences(), identity: identity, answering: [])
        } catch {
            fputs(
                "Automatic runtime prune skipped: a runtime record is unreadable (\(error.localizedDescription))\n",
                stderr)
        }
    }

    // MARK: Runtime component updates

    /// What a component restart stages before it drains.
    enum ComponentStaging: Sendable {
        /// The verified target, from root's sealed copy.
        case install(RuntimeComponentSource)
        /// The runtime a rollback returns to.
        case restore(RuntimeComponentRuntime)
    }

    private var componentRuntime: RuntimeComponentRuntime? {
        guard let identity = state.identity, let selection = state.selection, let worker = state.workerSHA256,
            let api = components?.environment.activeAPI(identity: identity)
        else { return nil }
        return .init(selection: selection, workerSHA256: worker, api: api)
    }

    private var componentsIdle: Bool {
        get throws {
            try task == nil && probe == nil && !workerRunning && !componentPlanning && !gate.isClosed
                && state.isTerminal && state.phase != "recoveryRequired" && !handoffAttempted
                && state.workerBirth?.hasExited() != false
        }
    }

    /// `update` and `rollback`. The helper swap runs unfenced and undrained:
    /// the dedicated API and Apple runtime keep serving. The runtime follows
    /// in an ordinary coordinated restart (``continueComponentUpdate()``).
    /// `force` is set only by ``submitAsRoot(_:)``, for a root peer.
    private func submitComponentUpdate(_ request: IsolatedRuntimeRequest, ownerUID: UInt32, force: Bool = false)
        async throws -> IsolatedRuntimeStatus
    {
        guard let components else {
            throw MicropodError.message("This runtime helper cannot update its own components")
        }
        refreshProtection()
        func snapshot() -> IsolatedRuntimeStatus {
            var current = state
            current.componentProtocol = RuntimeComponentManifest.protocolVersion
            current.componentUpdate = components.summary()
            let armed = RuntimeGateHooks.faultArmed()
            current.gateFaultArmed = armed
            current.componentProtection = Self.describeProtection(protection, gateFaultArmed: armed)
            current.forcedComponentUpdate = components.lastForced()
            return current
        }
        if let record = components.readLeniently(), record.operation == request.operation {
            guard record.rollback == (request.action == .rollback) else {
                throw MicropodError.message("An operation ID cannot be reused for another action")
            }
            return snapshot()
        }
        guard state.identity != nil, let selection = state.selection ?? state.pendingSelection else {
            throw MicropodError.message("Install the dedicated runtime before updating its components")
        }
        guard try componentsIdle else {
            throw MicropodError.message(
                "Finish or verify the current runtime operation (`micropod runtime recover`) before updating "
                    + "components")
        }
        // Planning reads and hashes another account's files: never on the
        // actor, and nothing else starts meanwhile. A prune stops first: the
        // swap may relaunch this helper.
        componentPlanning = true
        await settlePrune()
        let runtime = componentRuntime
        let rollback = request.action == .rollback
        let planned = await Task.detached {
            Result {
                try components.plan(
                    operation: request.operation, ownerUID: ownerUID, installedSelection: selection,
                    runtime: runtime, rollback: rollback, force: force)
            }
        }.value
        componentPlanning = false
        try start(try planned.get())
        return snapshot()
    }

    /// Starts whatever a planned or resumed record needs next.
    private func start(_ record: RuntimeComponentUpdateRecord) throws {
        switch record.phase {
        case .staging:
            let selection = state.selection ?? state.pendingSelection
            guard let selection else { return }
            task = Task { await swapComponents(record, selection: selection) }
        case .helperReady:
            try continueRuntime(record)
        case .restoringRuntime where record.runtimeOperation == nil:
            try restoreRuntime(record)
        default:
            break
        }
    }

    private func swapComponents(_ record: RuntimeComponentUpdateRecord, selection: ManagedRuntimeLocation.Selection)
        async
    {
        guard let components else { return }
        let swapped = await Task.detached { try? components.stageAndSwap(record, installedSelection: selection) }
            .value
        if let swapped, [.swapping, .relaunching].contains(swapped.phase) {
            // Keep `task` set: no other operation may start in this process.
            relaunch()
            return
        }
        task = nil
        if let swapped, swapped.phase == .helperReady { try? continueRuntime(swapped) }
        // A refused or re-seated update that restarts nothing settles here.
        pruneSettledStorage()
    }

    /// Called once the helper serves: records this helper's protection,
    /// confirms a swapped-in helper, then lets the runtime follow. Returns
    /// false while a swapped-in helper is still unconfirmed, so the launch
    /// watchdog can count it.
    @discardableResult
    public func continueComponentUpdate() async -> Bool {
        guard let components else { return true }
        refreshProtection()
        var confirmed = true
        do {
            if components.readLeniently()?.phase == .relaunching { confirmed = try components.confirmTarget() }
            if let record = components.readLeniently(), !record.phase.isTerminal {
                if [.restarting, .restoringRuntime].contains(record.phase), record.runtimeOperation != nil {
                    followComponentRuntime()
                } else {
                    try start(record)
                }
            }
        } catch {
            confirmed = false
            fputs("Runtime component update could not continue: \(error.localizedDescription)\n", stderr)
        }
        // At every start: whatever an earlier helper (or attempt) left.
        pruneSettledStorage()
        return confirmed
    }

    /// Re-reads the live authority job (``RuntimeAuthority/protection``).
    private func refreshProtection() {
        guard let components else { return }
        let protection = components.environment.protection()
        recordProtection(protection)
        components.publish(protection)
    }

    /// A protection check made off the actor (the helper repeats one every
    /// few minutes, so status and the manifest's `runtime-authority` state
    /// follow a re-enabled legacy job).
    public func recordProtection(_ protection: RuntimeAuthority.Protection) {
        guard components != nil else { return }
        self.protection = protection.described
    }

    /// `runtime-inspect`'s attestation, checked for this reply (and recorded
    /// as status's protection, so the two never disagree for long).
    func helperAttestation(now: Date = Date()) -> RuntimeHelperAttestation {
        let facts = components?.environment.installFacts()
        let protection = facts?.protection ?? .unprotected("this helper cannot update its own components")
        if let facts { recordProtection(facts.protection) }
        let described = protection.described
        return RuntimeHelperAttestation(
            helperIdentifier: IsolatedRuntimePolicy.helperIdentifier,
            helperVersion: components?.environment.runningVersion ?? "",
            componentProtocol: components == nil ? 0 : RuntimeComponentManifest.protocolVersion,
            helperService: facts?.authority == true
                ? IsolatedRuntimePolicy.authorityServiceName : IsolatedRuntimePolicy.serviceName,
            componentProtection: Self.describeProtection(described, gateFaultArmed: RuntimeGateHooks.faultArmed())
                ?? described,
            authorityDefinitionSHA256: RuntimeAuthority.definitionSHA256,
            spawnConstraint: facts?.spawnConstraint ?? false, installSealed: facts?.installSealed ?? false,
            nativeState: state.nativeState, legacyJob: facts?.legacyJob ?? .unknown, checkedAt: now)
    }

    /// `componentProtection` as status reports it: an armed release-gate
    /// fault is always visible.
    static func describeProtection(_ protection: String?, gateFaultArmed: Bool) -> String? {
        guard let protection else { return nil }
        return gateFaultArmed ? protection + "; release-gate fault armed" : protection
    }

    /// Starts the coordinated restart that activates this helper's worker,
    /// API and Apple build, from root's sealed verified copy, or settles the
    /// update when nothing is left to do or the runtime cannot be restarted
    /// now. It never waits on anything.
    private func continueRuntime(_ start: RuntimeComponentUpdateRecord) throws {
        guard let components else { return }
        var record = start
        guard record.phase == .helperReady, let target = record.target else { return }
        let source: URL
        do { source = try components.verifiedSource(record) } catch {
            try components.settle(&record, .recoveryRequired, error.localizedDescription)
            return
        }
        let targetAPI = RuntimeComponentAPI(executableSHA256: target.apiSHA256, guestSHA256: target.guestSHA256)
        if !record.restartRuntime
            || (state.workerSHA256 == target.helperSHA256 && state.pendingSelection == nil
                && state.identity.flatMap({ components.environment.activeAPI(identity: $0) }) == targetAPI)
        {
            try components.finishWithoutRestart(&record)
            return
        }
        // A runtime the operator stopped stays stopped: only a runtime this
        // helper released as stopped is started again.
        if state.action == .stop || (state.nativeState == "stopped" && state.runtimeReleasedStopped != true) {
            try components.deferRuntime(&record, "it was stopped deliberately and stays stopped")
            return
        }
        guard try componentsIdle else {
            try components.deferRuntime(&record, "another runtime operation needs verification first")
            return
        }
        let operation = UUID()
        try components.beginRuntime(&record, operation: operation, previous: componentRuntime)
        do {
            try requireCoordinatorIdentity()
            // A runtime released as stopped (its rig paused) resumes only by
            // an explicit start; otherwise the runtime restarts onto the target.
            let action: IsolatedRuntimeAction = state.runtimeReleasedStopped == true ? .start : .restart
            _ = try startOperation(
                .init(operation: operation, action: action), ownerUID: record.ownerUID,
                staging: .install(.init(bundle: source, helperSHA256: target.helperSHA256, api: targetAPI)))
        } catch {
            try components.deferRuntime(&record, error.localizedDescription)
        }
    }

    /// A rollback whose runtime moved: the current helper, which manages both
    /// builds, restarts the runtime onto the retained previous one first.
    private func restoreRuntime(_ start: RuntimeComponentUpdateRecord) throws {
        guard let components else { return }
        var record = start
        guard let previous = record.previousRuntime else {
            try components.runtimeRestored(&record)
            try self.start(record)
            return
        }
        guard try componentsIdle else {
            try components.deferRuntime(&record, "another runtime operation needs verification first")
            return
        }
        let operation = UUID()
        try components.beginRuntime(&record, operation: operation, previous: nil)
        do {
            try requireCoordinatorIdentity()
            let action: IsolatedRuntimeAction = state.runtimeReleasedStopped == true ? .start : .restart
            _ = try startOperation(
                .init(operation: operation, action: action), ownerUID: record.ownerUID,
                staging: .restore(previous))
        } catch {
            try components.deferRuntime(&record, error.localizedDescription)
        }
    }

    private func requireCoordinatorIdentity() throws {
        if runtimeCoordinator.hasRecord {
            guard let identity = state.identity, try registration(identity) == nil,
                try runtimeCoordinator.read(identity: identity) != nil
            else {
                throw MicropodError.message("The private runtime coordinator identity is incomplete or conflicting")
            }
        }
    }

    /// Lets a component update follow its restart's outcome; a rollback
    /// whose runtime is restored goes on to the helper swap.
    private func followComponentRuntime() {
        guard let components else { return }
        let api = state.identity.flatMap { components.environment.activeAPI(identity: $0) }
        guard (try? components.followRuntime(state, activeAPI: api)) == true,
            let record = components.readLeniently(), task == nil
        else { return }
        try? start(record)
    }

    /// Asks the coordinator, before anything is drained, whether it schedules
    /// onto this build. True or false is its answer; nil means it cannot say
    /// (an older agent), and the drain decides as before.
    private func coordinatorQualifies() async -> Bool? {
        guard let identity = state.identity, let record = try? runtimeCoordinator.read(identity: identity),
            let id = state.operation, let action = state.action,
            let selection = state.pendingSelection ?? state.selection,
            let generation = try? gate.nextGeneration(), generation <= UInt64(Int64.max),
            let operation = try? RuntimeCoordinationOperation(
                operation: id, identity: identity, action: action.rawValue, localGeneration: Int64(generation),
                selection: selection)
        else { return nil }
        var bytes = [UInt8](repeating: 0, count: 32)
        guard SecRandomCopyBytes(kSecRandomDefault, bytes.count, &bytes) == errSecSuccess else { return nil }
        let challenge = bytes.map { String(format: "%02x", $0) }.joined()
        guard
            let reply = try? await driver.coordinateRuntime(
                identity: identity, peer: record.peer,
                call: .init(
                    action: "qualify", operation: operation, enrollment: record.enrollment, challenge: challenge))
        else { return nil }
        switch reply.phase {
        case RuntimeCoordinationRigReply.qualifiedPhase: return true
        case RuntimeCoordinationRigReply.notRecordedPhase: return false
        default: return nil
        }
    }

    private func publishFence() throws {
        // Service-account workers need read access, never write access, to the
        // root-owned fence. The admission directory prevents unlink/replace.
        let file = gate.root.appendingPathComponent("fence.json")
        try FileManager.default.setAttributes([.posixPermissions: 0o644], ofItemAtPath: file.path)
        let fd = open(file.path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC)
        guard fd >= 0 else { throw MicropodError.message("Runtime fence could not be published") }
        defer { close(fd) }
        guard fsync(fd) == 0 else { throw MicropodError.message("Runtime fence synchronization failed") }
    }
    private func beginRuntimeAction() throws {
        guard let fence else { throw MicropodError.message("Runtime admission is not owned") }
        // Retain conservative action intent before touching either the native
        // runtime or its fence. A lost local receipt cannot become cancellation.
        state.runtimeActionStarted = true
        try save()
        try fence.beginAction()
        try publishFence()
    }
    private func fail(_ error: Error) {
        state.error = error.localizedDescription
        state.phase = gate.isClosed || handoffAttempted ? "recoveryRequired" : "failed"
        state.message =
            gate.isClosed
            ? "Dedicated runtime admission remains closed; verification is required"
            : "Dedicated runtime setup could not complete"
        try? save()
    }
    private func update(_ phase: String, _ message: String) throws {
        state.phase = phase
        state.message = message
        try save()
    }
    private func save() throws { try RuntimeDurableFile.write(state, to: journal) }
}
