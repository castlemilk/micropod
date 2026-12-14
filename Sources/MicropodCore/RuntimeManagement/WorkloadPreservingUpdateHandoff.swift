import Foundation

/// Classifies Micropod components by whether they can be replaced while
/// in-flight workloads remain running or require an explicit drain window (#90).
public enum UpdateComponentKind: String, Codable, Equatable, Hashable, Sendable, CaseIterable {
    case micropodApp = "micropod-app"
    case micropodCLI = "micropod-cli"
    case micropodMCP = "micropod-mcp"
    case connectAPI = "connect-api"
    case dockerShim = "docker-shim"
    case sharedFSDaemon = "shared-fs-daemon"
    case appleRuntime = "apple-runtime"
    case guestKernel = "guest-kernel"
    case hypervisorVMM = "hypervisor-vmm"

    public enum Replaceability: String, Codable, Equatable, Sendable {
        case liveReplaceable
        case drainRequired
    }

    public var replaceability: Replaceability {
        switch self {
        case .micropodApp, .micropodCLI, .micropodMCP, .connectAPI, .dockerShim, .sharedFSDaemon:
            return .liveReplaceable
        case .appleRuntime, .guestKernel, .hypervisorVMM:
            return .drainRequired
        }
    }

    public var blockedRecoveryGuidance: String? {
        switch replaceability {
        case .liveReplaceable:
            return nil
        case .drainRequired:
            return "Drain active workloads or schedule a maintenance window before upgrading \(rawValue)."
        }
    }
}

/// Identifies a signed Micropod build and schema version bound to a handoff.
public struct UpdateBuildIdentity: Codable, Equatable, Sendable {
    public let version: String
    public let sourceRevision: String
    public let executableSHA256: String
    public let workloadProtocolVersion: Int

    public init(
        version: String,
        sourceRevision: String,
        executableSHA256: String,
        workloadProtocolVersion: Int = 1
    ) {
        self.version = version
        self.sourceRevision = sourceRevision
        self.executableSHA256 = executableSHA256
        self.workloadProtocolVersion = workloadProtocolVersion
    }
}

/// Cuttlefish lease and heartbeat state preserved across owner replacement.
public struct CuttlefishLeaseRecord: Codable, Equatable, Sendable {
    public let leaseID: String
    public var heartbeatSequence: UInt64
    public var ttlSeconds: Int
    public var active: Bool

    public init(leaseID: String, heartbeatSequence: UInt64 = 1, ttlSeconds: Int = 60, active: Bool = true) {
        self.leaseID = leaseID
        self.heartbeatSequence = heartbeatSequence
        self.ttlSeconds = ttlSeconds
        self.active = active
    }
}

/// Durable snapshot of one in-flight workload whose execution, logs, mounts,
/// and exit status survive signed Micropod self-update replacement.
public struct PreservedWorkloadState: Codable, Equatable, Sendable {
    public let workloadID: String
    public let containerID: String
    public let volumes: [String]
    public let networks: [String]
    public var lease: CuttlefishLeaseRecord
    public var logSequence: UInt64
    public var logByteOffset: UInt64
    public var logChunks: [String]
    public var isRunning: Bool
    public var exitCode: Int32?

    public init(
        workloadID: String,
        containerID: String,
        volumes: [String],
        networks: [String],
        lease: CuttlefishLeaseRecord,
        logSequence: UInt64 = 0,
        logByteOffset: UInt64 = 0,
        logChunks: [String] = [],
        isRunning: Bool = true,
        exitCode: Int32? = nil
    ) {
        self.workloadID = workloadID
        self.containerID = containerID
        self.volumes = volumes
        self.networks = networks
        self.lease = lease
        self.logSequence = logSequence
        self.logByteOffset = logByteOffset
        self.logChunks = logChunks
        self.isRunning = isRunning
        self.exitCode = exitCode
    }
}

/// Pending create/delete intent preserved across control-plane handoff.
public struct PendingOperationIntent: Codable, Equatable, Sendable {
    public enum Kind: String, Codable, Equatable, Sendable {
        case create
        case delete
        case exec
    }

    public let idempotencyKey: String
    public let workloadID: String
    public let kind: Kind
    public var settled: Bool

    public init(idempotencyKey: String, workloadID: String, kind: Kind, settled: Bool = false) {
        self.idempotencyKey = idempotencyKey
        self.workloadID = workloadID
        self.kind = kind
        self.settled = settled
    }
}

/// Actionable GUI/CLI/MCP/API status distinguishing availability, live handoff,
/// explicit blocks (with setup/recovery), retained-fence recovery, and completion.
public enum WorkloadPreservingUpdateStatus: Codable, Equatable, Sendable {
    case available(currentVersion: String, targetVersion: String, signedArtifactVerified: Bool)
    case staged(operationID: UUID, targetVersion: String, generation: UInt64)
    case handoffInProgress(operationID: UUID, generation: UInt64, preservedWorkloadCount: Int)
    case blocked(reason: String, requiredSetup: String, supportedRecovery: String)
    case recoveryRequired(operationID: UUID, generation: UInt64, reason: String)
    case verified(operationID: UUID, generation: UInt64, activeVersion: String, preservedWorkloadIDs: [String])
    case rolledBack(operationID: UUID, generation: UInt64, restoredVersion: String, preservedWorkloadIDs: [String])
}

/// Durable journal written atomically (temp + fsync + rename) to survive crashes
/// and transfer authoritative workload ownership to the replacement build (#90).
public struct WorkloadHandoffJournal: Codable, Equatable, Sendable {
    public enum Phase: String, Codable, Equatable, Sendable {
        case staged
        case handoffInProgress
        case verified
        case recoveryRequired
        case rolledBack

        public var isTerminal: Bool {
            self == .verified || self == .rolledBack
        }
    }

    public static let currentSchemaVersion = 1

    public let schemaVersion: Int
    public let operationID: UUID
    public var fencingGeneration: UInt64
    public var activeOwnerID: String
    public var activeBuild: UpdateBuildIdentity
    public let sourceBuild: UpdateBuildIdentity
    public let targetBuild: UpdateBuildIdentity
    public let components: [UpdateComponentKind]
    public var phase: Phase
    public var admissionOpen: Bool
    public var detail: String?
    public var workloads: [PreservedWorkloadState]
    public var pendingIntents: [PendingOperationIntent]
    public let beginDeadlineMonotonicNanos: UInt64
    public var updatedAt: Date
}

public enum WorkloadHandoffError: Error, Equatable, LocalizedError, Sendable {
    case incompatibleComponentBlocked(component: UpdateComponentKind, reason: String, recovery: String)
    case invalidArtifactSignature(detail: String)
    case unsupportedSchemaOrProtocol(detail: String)
    case duplicateUpdateOperation(activeOperationID: UUID)
    case staleGeneration(expected: UInt64, provided: UInt64)
    case staleOwnerFenced(activeOwner: String, callerOwner: String)
    case noActiveJournal
    case unknownWorkload(String)
    case admissionClosed(reason: String)

    public var errorDescription: String? {
        switch self {
        case .incompatibleComponentBlocked(let component, let reason, let recovery):
            return "Blocked update for \(component.rawValue): \(reason) Recovery: \(recovery)"
        case .invalidArtifactSignature(let detail):
            return "Artifact signature verification failed: \(detail)"
        case .unsupportedSchemaOrProtocol(let detail):
            return "Unsupported update schema or workload protocol: \(detail)"
        case .duplicateUpdateOperation(let id):
            return "An update operation (\(id.uuidString)) is already in flight or awaiting recovery."
        case .staleGeneration(let expected, let provided):
            return "Stale fencing generation \(provided); current authoritative generation is \(expected)."
        case .staleOwnerFenced(let active, let caller):
            return "Stale owner '\(caller)' is fenced; authoritative owner is '\(active)'."
        case .noActiveJournal:
            return "No active workload handoff journal exists."
        case .unknownWorkload(let id):
            return "Unknown workload '\(id)'."
        case .admissionClosed(let reason):
            return "New workload admission is gated: \(reason)"
        }
    }
}

/// Durable workload-preserving self-update handoff coordinator (#90).
///
/// Replaces blanket updater refusal with a durable, generation-fenced ownership
/// handoff that keeps running workloads, Cuttlefish leases, log streams, volumes,
/// networks, and exit statuses alive across signed live-replaceable updates while
/// continuing to block drain-required runtime/kernel upgrades explicitly.
public final class WorkloadPreservingUpdateHandoff: @unchecked Sendable {
    private let lock = NSLock()
    public let storeDirectory: URL
    public var journalURL: URL { storeDirectory.appendingPathComponent("handoff.json") }
    private var journal: WorkloadHandoffJournal?

    public init(storeDirectory: URL) throws {
        self.storeDirectory = storeDirectory
        try FileManager.default.createDirectory(at: storeDirectory, withIntermediateDirectories: true)
        if FileManager.default.fileExists(atPath: journalURL.path) {
            let data = try RuntimeDurableFile.read(journalURL, maximumBytes: 1 << 20)
            let decoded = try JSONDecoder().decode(WorkloadHandoffJournal.self, from: data)
            guard decoded.schemaVersion == WorkloadHandoffJournal.currentSchemaVersion else {
                throw WorkloadHandoffError.unsupportedSchemaOrProtocol(
                    detail: "Unsupported handoff journal schema \(decoded.schemaVersion)"
                )
            }
            self.journal = decoded
        }
    }

    public func currentJournal() -> WorkloadHandoffJournal? {
        lock.lock()
        defer { lock.unlock() }
        return journal
    }

    /// Computes an honest, actionable status for GUI/CLI/MCP/API consumers.
    public func status(
        installedBuild: UpdateBuildIdentity,
        availableTarget: UpdateBuildIdentity? = nil,
        components: [UpdateComponentKind] = [.micropodApp, .micropodCLI, .micropodMCP],
        signedArtifactVerified: Bool = false
    ) -> WorkloadPreservingUpdateStatus {
        lock.lock()
        defer { lock.unlock() }

        if let current = journal {
            switch current.phase {
            case .staged:
                return .staged(
                    operationID: current.operationID,
                    targetVersion: current.targetBuild.version,
                    generation: current.fencingGeneration
                )
            case .handoffInProgress:
                return .handoffInProgress(
                    operationID: current.operationID,
                    generation: current.fencingGeneration,
                    preservedWorkloadCount: current.workloads.filter(\.isRunning).count
                )
            case .recoveryRequired:
                return .recoveryRequired(
                    operationID: current.operationID,
                    generation: current.fencingGeneration,
                    reason: current.detail
                        ?? "Interrupted handoff retains admission fence until verified reconciliation."
                )
            case .verified:
                return .verified(
                    operationID: current.operationID,
                    generation: current.fencingGeneration,
                    activeVersion: current.activeBuild.version,
                    preservedWorkloadIDs: current.workloads.map(\.workloadID)
                )
            case .rolledBack:
                return .rolledBack(
                    operationID: current.operationID,
                    generation: current.fencingGeneration,
                    restoredVersion: current.activeBuild.version,
                    preservedWorkloadIDs: current.workloads.map(\.workloadID)
                )
            }
        }

        if let drainComponent = components.first(where: { $0.replaceability == .drainRequired }) {
            return .blocked(
                reason: "\(drainComponent.rawValue) cannot be replaced without stopping running workloads.",
                requiredSetup: "Schedule a drain window or use disruptive maintenance mode.",
                supportedRecovery: drainComponent.blockedRecoveryGuidance ?? "Drain active workloads and retry."
            )
        }

        if let target = availableTarget {
            return .available(
                currentVersion: installedBuild.version,
                targetVersion: target.version,
                signedArtifactVerified: signedArtifactVerified
            )
        }

        return .available(
            currentVersion: installedBuild.version,
            targetVersion: installedBuild.version,
            signedArtifactVerified: signedArtifactVerified
        )
    }

    /// Prepares a workload-preserving update while jobs remain in flight:
    /// verifies component replaceability, signature, and protocol compatibility,
    /// closes new admission atomically, and fsyncs the full workload snapshot.
    @discardableResult
    public func prepareHandoff(
        operationID: UUID = UUID(),
        currentOwnerID: String,
        sourceBuild: UpdateBuildIdentity,
        targetBuild: UpdateBuildIdentity,
        components: [UpdateComponentKind],
        signatureVerified: Bool,
        workloads: [PreservedWorkloadState],
        pendingIntents: [PendingOperationIntent] = [],
        nowMonotonicNanos: UInt64 = DispatchTime.now().uptimeNanoseconds,
        beginWindowNanos: UInt64 = 30_000_000_000
    ) throws -> WorkloadHandoffJournal {
        lock.lock()
        defer { lock.unlock() }

        if let existing = journal, !existing.phase.isTerminal {
            throw WorkloadHandoffError.duplicateUpdateOperation(activeOperationID: existing.operationID)
        }
        if let drainComponent = components.first(where: { $0.replaceability == .drainRequired }) {
            throw WorkloadHandoffError.incompatibleComponentBlocked(
                component: drainComponent,
                reason: "Cannot preserve live workload execution across \(drainComponent.rawValue) upgrade.",
                recovery: drainComponent.blockedRecoveryGuidance ?? "Drain running workloads before upgrading."
            )
        }
        guard signatureVerified else {
            throw WorkloadHandoffError.invalidArtifactSignature(
                detail: "EdDSA signature check failed for target \(targetBuild.version)"
            )
        }
        guard sourceBuild.workloadProtocolVersion == targetBuild.workloadProtocolVersion,
            targetBuild.workloadProtocolVersion >= 1
        else {
            throw WorkloadHandoffError.unsupportedSchemaOrProtocol(
                detail:
                    "Protocol mismatch \(sourceBuild.workloadProtocolVersion) -> \(targetBuild.workloadProtocolVersion)"
            )
        }

        let nextGeneration = (journal?.fencingGeneration ?? 0) + 1
        let record = WorkloadHandoffJournal(
            schemaVersion: WorkloadHandoffJournal.currentSchemaVersion,
            operationID: operationID,
            fencingGeneration: nextGeneration,
            activeOwnerID: currentOwnerID,
            activeBuild: sourceBuild,
            sourceBuild: sourceBuild,
            targetBuild: targetBuild,
            components: components,
            phase: .handoffInProgress,
            admissionOpen: false,
            detail: "New workload admission gated; in-flight workloads preserved during signed replacement.",
            workloads: workloads,
            pendingIntents: pendingIntents,
            beginDeadlineMonotonicNanos: nowMonotonicNanos &+ beginWindowNanos,
            updatedAt: Date()
        )
        try persistLocked(record)
        journal = record
        return record
    }

    /// Completes ownership transfer to the newly launched signed build after
    /// verifying build identity, fencing generation, and native backend health.
    /// Wrong builds or unready backends transition to `.recoveryRequired` and
    /// retain the fence rather than reopening admission.
    @discardableResult
    public func completeHandoff(
        newOwnerID: String,
        installedBuild: UpdateBuildIdentity,
        expectedGeneration: UInt64,
        signedBuildVerified: Bool,
        backendReady: Bool
    ) throws -> WorkloadHandoffJournal {
        lock.lock()
        defer { lock.unlock() }

        guard var current = journal else {
            throw WorkloadHandoffError.noActiveJournal
        }
        guard expectedGeneration == current.fencingGeneration else {
            throw WorkloadHandoffError.staleGeneration(
                expected: current.fencingGeneration,
                provided: expectedGeneration
            )
        }

        // Verify installed signed build matches expected target & native backend is healthy.
        if !signedBuildVerified || installedBuild != current.targetBuild || !backendReady {
            current.phase = .recoveryRequired
            current.admissionOpen = false
            current.detail =
                "Replacement verification failed (signed=\(signedBuildVerified), buildMatch=\(installedBuild == current.targetBuild), backendReady=\(backendReady)); fence retained."
            current.updatedAt = Date()
            try persistLocked(current)
            journal = current
            return current
        }

        // Advance monotonic generation so the previous process is permanently fenced.
        current.fencingGeneration += 1
        current.activeOwnerID = newOwnerID
        current.activeBuild = installedBuild
        current.phase = .verified
        current.admissionOpen = true
        current.detail = "Signed replacement verified; authoritative ownership transferred without stopping workloads."
        current.updatedAt = Date()
        try persistLocked(current)
        journal = current
        return current
    }

    /// Handles timeout expiry or interrupted acknowledgement: NEVER blindly
    /// reopens admission on timeout. Can settle a lost acknowledgement ONLY if
    /// the verified target build and backend are proven healthy.
    @discardableResult
    public func reconcileInterruptedHandoff(
        observedOwnerID: String,
        observedBuild: UpdateBuildIdentity,
        signedBuildVerified: Bool,
        backendReady: Bool,
        nowMonotonicNanos: UInt64
    ) throws -> WorkloadHandoffJournal {
        lock.lock()
        defer { lock.unlock() }

        guard var current = journal else {
            throw WorkloadHandoffError.noActiveJournal
        }

        // Lost acknowledgement settlement: expected signed replacement is live and ready.
        if signedBuildVerified && observedBuild == current.targetBuild && backendReady {
            current.fencingGeneration += 1
            current.activeOwnerID = observedOwnerID
            current.activeBuild = observedBuild
            current.phase = .verified
            current.admissionOpen = true
            current.detail = "Settled lost acknowledgement after verifying live signed target build."
            current.updatedAt = Date()
            try persistLocked(current)
            journal = current
            return current
        }

        // Timeout expiry or unknown state MUST retain fence in recoveryRequired!
        let expired = nowMonotonicNanos >= current.beginDeadlineMonotonicNanos
        current.phase = .recoveryRequired
        current.admissionOpen = false
        current.detail =
            expired
            ? "Handoff deadline expired with unverified replacement; fence retained until verified recovery or rollback."
            : "Interrupted handoff outcome unknown; fence retained until verified recovery or rollback."
        current.updatedAt = Date()
        try persistLocked(current)
        journal = current
        return current
    }

    /// Executes verified rollback back to `sourceBuild` while keeping preserved
    /// workloads alive. If rollback verification fails, the fence stays closed.
    @discardableResult
    public func verifyRollback(
        restoredOwnerID: String,
        restoredBuild: UpdateBuildIdentity,
        signedBuildVerified: Bool,
        backendReady: Bool
    ) throws -> WorkloadHandoffJournal {
        lock.lock()
        defer { lock.unlock() }

        guard var current = journal else {
            throw WorkloadHandoffError.noActiveJournal
        }
        guard signedBuildVerified && restoredBuild == current.sourceBuild && backendReady else {
            current.phase = .recoveryRequired
            current.admissionOpen = false
            current.detail = "Rollback verification failed; admission fence remains closed."
            current.updatedAt = Date()
            try persistLocked(current)
            journal = current
            return current
        }

        current.fencingGeneration += 1
        current.activeOwnerID = restoredOwnerID
        current.activeBuild = restoredBuild
        current.phase = .rolledBack
        current.admissionOpen = true
        current.detail = "Verified rollback to \(restoredBuild.version); preserved workloads intact."
        current.updatedAt = Date()
        try persistLocked(current)
        journal = current
        return current
    }

    /// Enforces single-authoritative-owner mutation for live log append,
    /// Cuttlefish lease heartbeat renewal, or final exit status capture.
    @discardableResult
    public func mutateWorkload(
        ownerID: String,
        generation: UInt64,
        workloadID: String,
        appendLogLine: String? = nil,
        renewLease: Bool = false,
        finalExitCode: Int32? = nil
    ) throws -> PreservedWorkloadState {
        lock.lock()
        defer { lock.unlock() }

        guard var current = journal else {
            throw WorkloadHandoffError.noActiveJournal
        }
        guard generation == current.fencingGeneration else {
            throw WorkloadHandoffError.staleGeneration(expected: current.fencingGeneration, provided: generation)
        }
        guard ownerID == current.activeOwnerID else {
            throw WorkloadHandoffError.staleOwnerFenced(activeOwner: current.activeOwnerID, callerOwner: ownerID)
        }
        guard let idx = current.workloads.firstIndex(where: { $0.workloadID == workloadID }) else {
            throw WorkloadHandoffError.unknownWorkload(workloadID)
        }

        var w = current.workloads[idx]
        if let line = appendLogLine {
            w.logChunks.append(line)
            w.logSequence += 1
            w.logByteOffset += UInt64(line.utf8.count)
        }
        if renewLease {
            w.lease.heartbeatSequence += 1
            w.lease.active = true
        }
        if let code = finalExitCode {
            w.isRunning = false
            w.exitCode = code
        }
        current.workloads[idx] = w
        current.updatedAt = Date()
        try persistLocked(current)
        journal = current
        return w
    }

    /// Guards admission of brand-new workloads while an update fence is active.
    public func checkNewWorkloadAdmission() throws {
        lock.lock()
        defer { lock.unlock() }
        if let current = journal, !current.admissionOpen {
            throw WorkloadHandoffError.admissionClosed(
                reason: current.detail ?? "Update handoff or recovery fence is active."
            )
        }
    }

    private func persistLocked(_ record: WorkloadHandoffJournal) throws {
        try RuntimeDurableFile.write(record, to: journalURL)
    }
}
