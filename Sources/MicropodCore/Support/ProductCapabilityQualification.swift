import Foundation

// MARK: - Reconciled CLI & Native UI Capability Matrix

public enum ProductEngineKind: String, Sendable, CaseIterable, Codable {
    case hvf
    case apple
    case dockerExternal
}

public enum ProductActionAvailability: Sendable, Equatable, Codable {
    case supported
    case disabled(reason: String)

    public var isSupported: Bool {
        if case .supported = self { return true }
        return false
    }

    public var disabledReason: String? {
        if case .disabled(let reason) = self { return reason }
        return nil
    }
}

public struct ProductActionCapability: Sendable, Equatable, Codable {
    public let actionID: String
    public let cliCommand: String
    public let uiSurface: String
    public let engine: ProductEngineKind
    public let availability: ProductActionAvailability

    public init(
        actionID: String,
        cliCommand: String,
        uiSurface: String,
        engine: ProductEngineKind,
        availability: ProductActionAvailability
    ) {
        self.actionID = actionID
        self.cliCommand = cliCommand
        self.uiSurface = uiSurface
        self.engine = engine
        self.availability = availability
    }
}

/// Reconciled capability matrix mapping documented CLI commands and native UI actions per engine.
/// Every action is either explicitly supported or visibly disabled with an actionable reason.
public enum ProductCapabilityMatrix {
    public static func capabilities(
        for engine: ProductEngineKind,
        privilegedAllowed: Bool = false
    ) -> [ProductActionCapability] {
        switch engine {
        case .hvf:
            return [
                ProductActionCapability(
                    actionID: "containers.lifecycle",
                    cliCommand: "micropod run|ps|stop|rm",
                    uiSurface: "ContainersView",
                    engine: .hvf,
                    availability: .supported),
                ProductActionCapability(
                    actionID: "images.buildx",
                    cliCommand: "docker buildx build",
                    uiSurface: "BuildsView",
                    engine: .hvf,
                    availability: .supported),
                ProductActionCapability(
                    actionID: "cache.manage",
                    cliCommand: "micropod cache status|prune",
                    uiSurface: "CachesView",
                    engine: .hvf,
                    availability: .supported),
                ProductActionCapability(
                    actionID: "machine.ssh",
                    cliCommand: "micropod machine ssh",
                    uiSurface: "MachineDetailView",
                    engine: .hvf,
                    availability: .supported),
                ProductActionCapability(
                    actionID: "k8s.kind",
                    cliCommand: "micropod kind up|status",
                    uiSurface: "KubernetesView",
                    engine: .hvf,
                    availability: privilegedAllowed
                        ? .supported
                        : .disabled(
                            reason:
                                "Privileged mode is disabled on this shared engine; enable per-machine privileged policy for kind"
                        )),
                ProductActionCapability(
                    actionID: "sandbox.checkpoint",
                    cliCommand: "micropod sandbox checkpoint",
                    uiSurface: "SandboxesView",
                    engine: .hvf,
                    availability: .disabled(
                        reason: "Micro-VM snapshots require the Apple containerization engine")),
            ]
        case .apple:
            return [
                ProductActionCapability(
                    actionID: "containers.lifecycle",
                    cliCommand: "micropod run|ps|stop|rm",
                    uiSurface: "ContainersView",
                    engine: .apple,
                    availability: .supported),
                ProductActionCapability(
                    actionID: "images.buildx",
                    cliCommand: "docker buildx build",
                    uiSurface: "BuildsView",
                    engine: .apple,
                    availability: .disabled(
                        reason: "Full Buildx /grpc and /session endpoints require the HVF engine")),
                ProductActionCapability(
                    actionID: "cache.manage",
                    cliCommand: "micropod cache status|prune",
                    uiSurface: "CachesView",
                    engine: .apple,
                    availability: .disabled(
                        reason: "Shared dependency cache disk is only attached to the HVF engine")),
                ProductActionCapability(
                    actionID: "machine.ssh",
                    cliCommand: "micropod machine ssh",
                    uiSurface: "MachineDetailView",
                    engine: .apple,
                    availability: .disabled(
                        reason: "Interactive Linux machine SSH requires the HVF engine")),
                ProductActionCapability(
                    actionID: "k8s.kind",
                    cliCommand: "micropod k8s up|status",
                    uiSurface: "KubernetesView",
                    engine: .apple,
                    availability: .supported),
                ProductActionCapability(
                    actionID: "sandbox.checkpoint",
                    cliCommand: "micropod sandbox checkpoint",
                    uiSurface: "SandboxesView",
                    engine: .apple,
                    availability: .supported),
            ]
        case .dockerExternal:
            return [
                ProductActionCapability(
                    actionID: "containers.lifecycle",
                    cliCommand: "micropod ps|stop|rm",
                    uiSurface: "ContainersView",
                    engine: .dockerExternal,
                    availability: .supported),
                ProductActionCapability(
                    actionID: "cache.manage",
                    cliCommand: "micropod cache status",
                    uiSurface: "CachesView",
                    engine: .dockerExternal,
                    availability: .disabled(
                        reason: "External Docker daemons do not expose Micropod cache disks")),
            ]
        }
    }

    public static func validateNoSilentDisabledReasons(_ rows: [ProductActionCapability]) -> Bool {
        for row in rows {
            if case .disabled(let reason) = row.availability,
                reason.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            {
                return false
            }
        }
        return true
    }
}

// MARK: - Engine Switching State Isolation

public struct EngineScopedUIState: Sendable, Equatable {
    public var activeEngine: ProductEngineKind
    public var generation: UInt64
    public var containerIDs: [String]
    public var imageTags: [String]
    public var activeSessionIDs: [String]
    public var kubernetesHealth: StructuredK8sHealth?

    public init(
        activeEngine: ProductEngineKind,
        generation: UInt64 = 1,
        containerIDs: [String] = [],
        imageTags: [String] = [],
        activeSessionIDs: [String] = [],
        kubernetesHealth: StructuredK8sHealth? = nil
    ) {
        self.activeEngine = activeEngine
        self.generation = generation
        self.containerIDs = containerIDs
        self.imageTags = imageTags
        self.activeSessionIDs = activeSessionIDs
        self.kubernetesHealth = kubernetesHealth
    }

    /// Switches active engine and purges every engine-scoped collection so no stale state leaks.
    public mutating func switchEngine(to next: ProductEngineKind) {
        guard next != activeEngine else { return }
        activeEngine = next
        generation += 1
        containerIDs.removeAll()
        imageTags.removeAll()
        activeSessionIDs.removeAll()
        kubernetesHealth = nil
    }
}

// MARK: - Consistent Machine-Readable & User-Visible Results

public enum ProductOutcomeKind: String, Sendable, Equatable, Codable {
    case succeeded
    case nonZeroExit
    case partialFailure
    case cancelled
    case staleSession
}

public struct ProductActionEnvelope: Sendable, Equatable, Codable {
    public let outcome: ProductOutcomeKind
    public let exitCode: Int
    public let errorCode: String?
    public let userMessage: String
    public let succeededItems: [String]
    public let failedItems: [String: String]
    public let retryable: Bool

    public static func success(items: [String] = [], message: String = "OK") -> ProductActionEnvelope {
        ProductActionEnvelope(
            outcome: .succeeded,
            exitCode: 0,
            errorCode: nil,
            userMessage: message,
            succeededItems: items,
            failedItems: [:],
            retryable: false)
    }

    public static func nonZeroExit(code: Int, detail: String) -> ProductActionEnvelope {
        ProductActionEnvelope(
            outcome: .nonZeroExit,
            exitCode: code == 0 ? 1 : code,
            errorCode: "PROCESS_NONZERO_EXIT",
            userMessage: "Command exited with status \(code == 0 ? 1 : code): \(detail)",
            succeededItems: [],
            failedItems: [:],
            retryable: false)
    }

    public static func partialFailure(
        succeeded: [String],
        failed: [String: String]
    ) -> ProductActionEnvelope {
        ProductActionEnvelope(
            outcome: .partialFailure,
            exitCode: 1,
            errorCode: "PARTIAL_BATCH_FAILURE",
            userMessage:
                "\(succeeded.count) succeeded, \(failed.count) failed",
            succeededItems: succeeded,
            failedItems: failed,
            retryable: true)
    }

    public static func cancelled(reason: String) -> ProductActionEnvelope {
        ProductActionEnvelope(
            outcome: .cancelled,
            exitCode: 130,
            errorCode: "OPERATION_CANCELLED",
            userMessage: "Cancelled: \(reason)",
            succeededItems: [],
            failedItems: [:],
            retryable: true)
    }

    public static func staleSession(sessionID: String) -> ProductActionEnvelope {
        ProductActionEnvelope(
            outcome: .staleSession,
            exitCode: 75,
            errorCode: "STALE_SESSION",
            userMessage: "Session \(sessionID) expired after engine switch or restart; reconnect",
            succeededItems: [],
            failedItems: [:],
            retryable: true)
    }
}

// MARK: - Bounded High-Rate Log Stream Ring Buffer

/// Strictly memory-bounded log stream buffer keeping UI rendering responsive under high-rate bursts.
public struct BoundedLogStreamBuffer: Sendable, Equatable {
    public let maxLines: Int
    public let maxBytes: Int
    private var lines: [String] = []
    private var headIndex: Int = 0
    public private(set) var retainedBytes: Int = 0
    public private(set) var totalIngestedLines: UInt64 = 0
    public private(set) var droppedLines: UInt64 = 0
    public private(set) var droppedBytes: UInt64 = 0

    public init(maxLines: Int = 2000, maxBytes: Int = 256 * 1024) {
        self.maxLines = max(1, maxLines)
        self.maxBytes = max(256, maxBytes)
        self.lines.reserveCapacity(min(self.maxLines, 4096))
    }

    public var retainedLineCount: Int { lines.count - headIndex }

    public mutating func append(_ line: String) {
        totalIngestedLines += 1
        var normalized = line
        if normalized.utf8.count > maxBytes {
            normalized = String(normalized.prefix(max(1, maxBytes / 2)))
        }
        let lineBytes = normalized.utf8.count
        lines.append(normalized)
        retainedBytes += lineBytes

        while (lines.count - headIndex) > maxLines || retainedBytes > maxBytes {
            let evicted = lines[headIndex]
            headIndex += 1
            retainedBytes -= evicted.utf8.count
            droppedLines += 1
            droppedBytes += UInt64(evicted.utf8.count)
        }
        // Compact backing storage periodically so array memory remains strictly bounded.
        if headIndex >= 1024 && headIndex * 2 >= lines.count {
            lines.removeFirst(headIndex)
            headIndex = 0
        }
    }

    public func snapshotLines() -> [String] {
        Array(lines[headIndex...])
    }
}

// MARK: - Hidden / Inactive View Wakeup Budget Tracker

public enum UIViewVisibility: String, Sendable, Codable {
    case visible
    case inactive
    case hidden
}

public struct ViewWakeupBudget: Sendable, Equatable, Codable {
    public let maxWakeupsWhenHidden: Int
    public let maxWakeupsWhenInactive: Int
    public let maxWakeupsPerMinuteWhenVisible: Int

    public init(
        maxWakeupsWhenHidden: Int = 0,
        maxWakeupsWhenInactive: Int = 1,
        maxWakeupsPerMinuteWhenVisible: Int = 60
    ) {
        self.maxWakeupsWhenHidden = maxWakeupsWhenHidden
        self.maxWakeupsWhenInactive = maxWakeupsWhenInactive
        self.maxWakeupsPerMinuteWhenVisible = maxWakeupsPerMinuteWhenVisible
    }
}

public struct ViewWakeupBudgetTracker: Sendable, Equatable {
    public let budget: ViewWakeupBudget
    public private(set) var visibleWakeups: Int = 0
    public private(set) var inactiveWakeups: Int = 0
    public private(set) var hiddenWakeups: Int = 0

    public init(budget: ViewWakeupBudget = ViewWakeupBudget()) {
        self.budget = budget
    }

    public mutating func recordWakeup(visibility: UIViewVisibility) {
        switch visibility {
        case .visible: visibleWakeups += 1
        case .inactive: inactiveWakeups += 1
        case .hidden: hiddenWakeups += 1
        }
    }

    public var withinBudget: Bool {
        hiddenWakeups <= budget.maxWakeupsWhenHidden
            && inactiveWakeups <= budget.maxWakeupsWhenInactive
            && visibleWakeups <= budget.maxWakeupsPerMinuteWhenVisible
    }
}

// MARK: - Structured Kubernetes Readiness (API / Node / Workloads / DNS)

public enum K8sComponentStatus: String, Sendable, Equatable, Codable {
    case healthy
    case degraded
    case unhealthy
}

public struct K8sComponentHealth: Sendable, Equatable, Codable {
    public let status: K8sComponentStatus
    public let detail: String

    public init(status: K8sComponentStatus, detail: String) {
        self.status = status
        self.detail = detail
    }
}

public struct StructuredK8sHealth: Sendable, Equatable, Codable {
    public let apiServer: K8sComponentHealth
    public let node: K8sComponentHealth
    public let workloads: K8sComponentHealth
    public let clusterDNS: K8sComponentHealth

    public init(
        apiServer: K8sComponentHealth,
        node: K8sComponentHealth,
        workloads: K8sComponentHealth,
        clusterDNS: K8sComponentHealth
    ) {
        self.apiServer = apiServer
        self.node = node
        self.workloads = workloads
        self.clusterDNS = clusterDNS
    }

    public var overallStatus: K8sComponentStatus {
        let components = [apiServer.status, node.status, workloads.status, clusterDNS.status]
        if apiServer.status == .unhealthy || node.status == .unhealthy {
            return .unhealthy
        }
        if components.contains(.unhealthy) || components.contains(.degraded) {
            return .degraded
        }
        return .healthy
    }
}

// MARK: - Interactive Craft Journey Verification Receipt

public struct CraftJourneyStepReceipt: Sendable, Equatable, Codable {
    public let stepName: String
    public let passed: Bool
    public let verifiedAssertion: String

    public init(stepName: String, passed: Bool, verifiedAssertion: String) {
        self.stepName = stepName
        self.passed = passed
        self.verifiedAssertion = verifiedAssertion
    }
}

public struct CraftJourneyReceipt: Sendable, Equatable, Codable {
    public let journeyID: String
    public let screenshotOnlyEvidence: Bool
    public let steps: [CraftJourneyStepReceipt]

    public init(
        journeyID: String,
        screenshotOnlyEvidence: Bool = false,
        steps: [CraftJourneyStepReceipt]
    ) {
        self.journeyID = journeyID
        self.screenshotOnlyEvidence = screenshotOnlyEvidence
        self.steps = steps
    }

    /// Static screenshots alone are never valid acceptance for lifecycle behavior.
    public var accepted: Bool {
        !screenshotOnlyEvidence && !steps.isEmpty && steps.allSatisfy(\.passed)
    }
}
