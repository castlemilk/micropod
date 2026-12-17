import AppKit
import MicropodCore
import MicropodRuntime
import Observation
import SwiftUI

// MARK: - Storage

/// One measured bucket of the runtime's on-disk footprint (macOS app support
/// directory). Sizes come from `du`, not estimates.
struct StorageBucket: Identifiable, Equatable, Sendable {
    let name: String
    let path: String
    let sizeBytes: Int64
    let explanation: String
    var id: String { name }
}

// MARK: - Activity feed

/// One aggregate resource sample across all running containers.
/// No per-sample id: the ring is append-only and charted by timestamp, so a
/// UUID would be 16 bytes of pure overhead per sample.
struct ResourceSample: Equatable, Sendable {
    let timestamp: Date
    let cpuPercent: Double
    let memoryUsedBytes: UInt64
    let memoryLimitBytes: UInt64
    /// Bytes per second across running containers.
    let networkRxRate: Double
    let networkTxRate: Double
}

extension ResourceSample {
    /// A persisted history point (its bucket average).
    init(_ point: MetricsStore.Point) {
        self.init(
            timestamp: point.timestamp, cpuPercent: point.average.cpuPercent,
            memoryUsedBytes: UInt64(max(0, point.average.memoryUsedBytes)),
            memoryLimitBytes: UInt64(max(0, point.average.memoryLimitBytes)),
            networkRxRate: point.average.networkRxRate, networkTxRate: point.average.networkTxRate)
    }
}

extension MachineSample {
    init(_ point: MetricsStore.Point) {
        self.init(
            timestamp: point.timestamp, cpuPercent: point.average.cpuPercent,
            memoryUsedBytes: UInt64(max(0, point.average.memoryUsedBytes)),
            netRxRate: point.average.networkRxRate, netTxRate: point.average.networkTxRate,
            blockReadRate: point.average.blockReadRate, blockWriteRate: point.average.blockWriteRate)
    }
}

/// One machine metrics point; rates are per second between polls.
struct MachineSample: Equatable, Sendable {
    let timestamp: Date
    let cpuPercent: Double
    let memoryUsedBytes: UInt64
    let netRxRate: Double
    let netTxRate: Double
    let blockReadRate: Double
    let blockWriteRate: Double
}

struct ActivityEntry: Identifiable, Equatable {
    let id: UUID
    let timestamp: Date
    let category: String
    let message: String
    let level: Level

    enum Level: Equatable {
        case info, success, error
    }

    init(
        id: UUID = UUID(), timestamp: Date = Date(), category: String, message: String,
        level: Level = .info
    ) {
        self.id = id
        self.timestamp = timestamp
        self.category = category
        self.message = message
        self.level = level
    }
}

func launchedContainerID(
    runOutput: String,
    request: ContainerRunRequest,
    previousIDs: Set<String>,
    refreshedContainers: [Micropod_V1_Container]
) -> String? {
    let requestedName = request.name?.trimmingCharacters(in: .whitespacesAndNewlines)
    if let requestedName, !requestedName.isEmpty,
        refreshedContainers.contains(where: { $0.id == requestedName })
    {
        return requestedName
    }

    let output = runOutput.trimmingCharacters(in: .whitespacesAndNewlines)
    if request.detach, refreshedContainers.contains(where: { $0.id == output }) {
        return output
    }

    var candidates = refreshedContainers.filter { !previousIDs.contains($0.id) }
    let matchingImage = candidates.filter { $0.image == request.image }
    if !matchingImage.isEmpty {
        candidates = matchingImage
    }
    if let candidate = candidates.sorted(by: { lhs, rhs in
        let left = parseDate(lhs.createdAt) ?? .distantPast
        let right = parseDate(rhs.createdAt) ?? .distantPast
        return left == right ? lhs.id < rhs.id : left > right
    }).first {
        return candidate.id
    }

    return request.detach && !output.isEmpty ? output : nil
}

@MainActor
@Observable
final class AppStore {
    // MARK: - Dependencies

    let dependencies: AppDependencies
    let cacheStore = CacheStore()
    let ciCacheStore = CICacheStore()
    /// The shared hvf machine over the local API (RigService): the
    /// menu-bar card, the header when hvf is the default runtime, and
    /// Settings' "Start the machine at login".
    let hvfMachine: MachineModel
    /// The HVF machine's shared dependency caches (`caches.ext4`) over `CacheService`.
    let hvfCache: HVFCacheModel
    /// What this copy may do on the Mac (`AppRole`): a rig monitor build
    /// writes nothing outside its own preferences.
    @ObservationIgnored let role: AppRole
    /// The rig's engine, capacity and caches (`RigMonitor`), and its guarded
    /// controls: the menu-bar panel and the Rig tab when the hvf machine
    /// carries the workloads.
    let rig: RigMonitor
    let rigControls: RigControls
    @ObservationIgnored private var rigTabVisible = false
    /// Whether Apple's runtime is enabled (a fresh install makes it opt-in,
    /// `micropod runtime enable apple` turns it on). Without it nothing polls
    /// or starts Apple's runtime and the Docker shim agent defaults off.
    @ObservationIgnored let appleRuntimeEnabled: Bool
    @ObservationIgnored private let ciCacheHistory = CICacheHistoryConsumer()
    var workloadInspectionRequest: UInt64 = 0
    var runtimeStopConfirmationRequested = false

    var runtimeStopAffectedCount: Int {
        workloadItems.count { $0.isRunning && $0.engineLabel == "Apple" }
    }

    /// UI entry points share the main-window confirmation. Direct runtime
    /// operations remain available to the watchdog and confirmed actions.
    func requestRuntimeStop() {
        if runtimeStopAffectedCount > 0 {
            runtimeStopConfirmationRequested = true
        } else {
            Task { await stopRuntime() }
        }
    }

    // MARK: - Navigation

    enum ActiveTab: String, CaseIterable, Identifiable {
        case dashboard, workloads, rig, recommendations, containers, machines, images, cache, volumes, networks,
            registries, build, compose, environments, storage, settings
        var id: String { rawValue }
        var title: String {
            switch self {
            case .dashboard: "Overview"
            case .workloads: "Workloads"
            case .rig: "Rig"
            case .recommendations: "Accelerate"
            case .containers: "Containers"
            case .machines: "MicroVMs"
            case .images: "Images"
            case .cache: "Cache"
            case .volumes: "Volumes"
            case .networks: "Networks"
            case .registries: "Registries"
            case .build: "Build"
            case .compose: "Compose"
            case .environments: "Environments"
            case .storage: "Storage"
            case .settings: "Settings"
            }
        }
        var icon: String {
            switch self {
            case .dashboard: "gauge.with.dots.needle.50percent"
            case .workloads: "list.bullet.rectangle"
            case .rig: "cpu"
            case .recommendations: "bolt.badge.checkmark"
            case .containers: "shippingbox"
            case .machines: "server.rack"
            case .images: "photo.stack"
            case .cache: "archivebox"
            case .volumes: "externaldrive"
            case .networks: "network"
            case .registries: "globe"
            case .build: "hammer"
            case .compose: "square.stack.3d.up"
            case .environments: "folder"
            case .storage: "internaldrive"
            case .settings: "gearshape"
            }
        }
    }

    var activeTab: ActiveTab = .workloads
    var selectedWorkloadID: String?
    var selectedContainerID: String?
    var selectedMachineID: String?
    var selectedImageID: String?
    var selectedVolumeID: String?
    var selectedNetworkID: String?
    var showCommandPalette = false
    /// One-shot flags set by the command palette so views open their sheets.
    var pendingRunSheet = false
    var pendingPullSheet = false
    var appearance: Appearance = .system

    enum Appearance: String, CaseIterable, Identifiable {
        case system, light, dark
        var id: String { rawValue }
        var title: String {
            switch self {
            case .system: "System"
            case .light: "Light"
            case .dark: "Dark"
            }
        }
        var colorScheme: ColorScheme? {
            switch self {
            case .system: nil
            case .light: .light
            case .dark: .dark
            }
        }
    }

    // MARK: - Activity

    private(set) var activity: [ActivityEntry] = []
    private let maxActivityEntries = 200

    func recordActivity(_ category: String, _ message: String, level: ActivityEntry.Level = .info) {
        activity.append(ActivityEntry(category: category, message: message, level: level))
        if activity.count > maxActivityEntries {
            activity.removeFirst(activity.count - maxActivityEntries)
        }
        MicropodNotifier.shared.maybePost(category: category, message: message, level: level)
    }

    func recentActivity(limit: Int) -> [ActivityEntry] {
        guard limit > 0 else { return [] }
        return Array(activity.suffix(limit).reversed())
    }

    // MARK: - Runtime state

    var clientAvailable = false {
        didSet { if clientAvailable != oldValue { workloadMetricsRevision &+= 1 } }
    }
    var systemStatus: Micropod_V1_SystemStatus? {
        didSet { if systemStatus?.status != oldValue?.status { workloadMetricsRevision &+= 1 } }
    }
    var systemStatusError: String?
    private var hasCheckedRuntimeDependency = false
    private var dependencyNativeReadiness = RuntimeDependencyStatus.NativeReadiness.unobserved
    @ObservationIgnored private let runtimeDefaults: UserDefaults
    var runtimeAutoStartEnabled: Bool {
        didSet { runtimeDefaults.set(runtimeAutoStartEnabled, forKey: UserDefaultsKeys.runtimeAutoStart) }
    }
    private(set) var runtimeAutomationPaused: Bool {
        didSet { runtimeDefaults.set(runtimeAutomationPaused, forKey: UserDefaultsKeys.runtimeAutomationPaused) }
    }
    var runtimeDependencyStatus: RuntimeDependencyStatus {
        RuntimeDependencyStatus(
            cliAvailable: hasCheckedRuntimeDependency || systemStatus != nil ? clientAvailable : true,
            cliPath: dependencies.client.executableURL.path,
            status: systemStatus, statusFailed: systemStatusError != nil,
            backend: dependencies.runtime?.kind.rawValue ?? "cli",
            native: dependencyNativeReadiness,
            starting: isStartingRuntime || isRestartingRuntime || isHealingRuntime,
            stopping: isStoppingRuntime,
            unresponsive: runtimeHealth == .wedged)
    }
    var isStartingRuntime = false
    var isStoppingRuntime = false
    var isRestartingRuntime = false
    var isHealingRuntime = false
    var runtimeOperationInProgress: Bool {
        isStartingRuntime || isStoppingRuntime || isRestartingRuntime || isHealingRuntime || isInstallingKernel
            || ManagedRuntimeController.shared.isBusy
    }
    /// Liveness of the apiserver's container path — `system status` can keep
    /// answering while list/create/df are wedged, so health tracks the probe
    /// that exercises the path that actually breaks.
    enum RuntimeHealth: Equatable {
        case unknown, healthy, wedged
    }
    private(set) var runtimeHealth: RuntimeHealth = .unknown
    /// Timing and count of explicit operator recovery attempts.
    private(set) var lastRuntimeHealAt: Date?
    private(set) var runtimeHealCount = 0
    var isInstallingKernel = false
    var kernelInstallProgress: [String] = []
    /// 0...1 when the CLI reports a fraction; nil while indeterminate.
    var kernelInstallFraction: Double?
    var kernelInstallComplete = false
    var kernelInstallError: String?
    var onboardingComplete = UserDefaults.standard.bool(forKey: UserDefaultsKeys.onboardingComplete)

    @ObservationIgnored let workloadCache = WorkloadInventoryCache()
    private(set) var workloadMetadataRevision: UInt64 = 0
    private(set) var workloadMetricsRevision: UInt64 = 0
    private(set) var networkInventoryRevision: UInt64 = 0

    // MARK: - Resource state

    var containers: [Micropod_V1_Container] = [] {
        didSet { if containers != oldValue { workloadMetadataRevision &+= 1 } }
    }
    var images: [Micropod_V1_Image] = []
    private(set) var hasLoadedImages = false
    var volumes: [Micropod_V1_Volume] = []
    var networks: [Micropod_V1_Network] = [] {
        didSet { if networks != oldValue { networkInventoryRevision &+= 1 } }
    }
    var registries: [Micropod_V1_RegistryLogin] = []
    var diskUsage: Micropod_V1_DiskUsage?
    var statsSnapshot: Micropod_V1_StatsSnapshot? {
        didSet { if statsSnapshot != oldValue { workloadMetricsRevision &+= 1 } }
    }
    /// id → stats for the current snapshot; O(1) lookups for rows/sorts
    /// (the linear `containers.first {}` scan was per-row and per-comparison).
    private(set) var statsByID: [String: Micropod_V1_ContainerStats] = [:] {
        didSet { if statsByID != oldValue { workloadMetricsRevision &+= 1 } }
    }

    /// Test/preview seam: install a stats snapshot + disk sizes the way the
    /// pollers would, without a runtime.
    func applyForPreview(stats snapshot: Micropod_V1_StatsSnapshot, diskBytes: [String: UInt64] = [:]) {
        statsSnapshot = snapshot
        statsByID = Dictionary(snapshot.containers.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        diskBytesByID = diskBytes
    }

    /// Test/preview seam: seed the rolling dashboard resource chart history.
    func applyForPreview(statsHistory samples: [ResourceSample]) {
        statsHistory = samples
    }
    /// id → allocated rootfs bytes for running containers (native backend
    /// only; absent under the CLI backend). Refreshed at most every
    /// `diskUsageInterval` while a surface is visible — each id is a runtime
    /// round trip, so it rides the stats cadence rather than its own poller.
    private(set) var diskBytesByID: [String: UInt64] = [:]
    @ObservationIgnored private var diskUsageRefreshedAt = Date.distantPast
    /// False until the first successful container list (see
    /// `recordObservedTransitions`).
    @ObservationIgnored private var hasLoadedContainers = false
    private static let diskUsageInterval: TimeInterval = 15
    var machines: [MachineEntry] = [] {
        didSet { if machines != oldValue { workloadMetadataRevision &+= 1 } }
    }
    var systemProperties: SystemPropertyListResponse?
    var machineError: String?
    /// Latest guest /proc sample per running machine.
    private(set) var machineStatsByID: [String: Micropod_V1_MachineStats] = [:] {
        didSet { if machineStatsByID != oldValue { workloadMetricsRevision &+= 1 } }
    }
    /// Rolling per-machine history for the Machines metrics charts.
    private(set) var machineHistory: [String: [MachineSample]] = [:]
    /// Rolling system-wide resource samples for the dashboard charts —
    /// prefilled from the metrics store at launch, so graphs open with
    /// history rather than empty.
    private(set) var statsHistory: [ResourceSample] = []
    /// Persists every stats sample (rolled up, pruned by age); nil in tests,
    /// which must never write the user's history.
    /// A rig monitor keeps none: it writes nothing under `~/.micropod`.
    @ObservationIgnored let metrics: MetricsRecorder? =
        NSClassFromString("XCTestCase") == nil && AppRole.current.managesDesktop
        ? MetricsStore.shared.map(MetricsRecorder.init) : nil
    @ObservationIgnored private var machinesLoaded = false
    /// Measured runtime storage buckets (app support dir), refreshed on demand.
    private(set) var storageBuckets: [StorageBucket] = []
    private(set) var storageTotalBytes: Int64 = 0
    var isMeasuringStorage = false
    var lastRefreshError: String?

    // MARK: - Derived

    var runningCount: Int { containers.count { $0.state == "running" } }
    var agentWorkloadCount: Int {
        containers.count { WorkloadMetadata(labels: $0.labels).isAgent }
    }
    var localImageCount: Int { images.count }
    var localImageBytes: UInt64 {
        images.reduce(0) { total, image in
            let (sum, overflow) = total.addingReportingOverflow(image.sizeBytes)
            return overflow ? UInt64.max : sum
        }
    }
    var isRuntimeRunning: Bool { systemStatus?.status == "running" }

    // MARK: - Polling

    @ObservationIgnored private var containersTask: Task<Void, Never>?
    @ObservationIgnored private var statsTask: Task<Void, Never>?
    /// Observes dependency health. Starting a confirmed stopped service needs
    /// an explicit opt-in; disruptive automatic recovery is never attempted.
    @ObservationIgnored private var runtimeSupervisorTask: Task<Void, Never>?
    @ObservationIgnored private var consecutiveStartFailures = 0
    @ObservationIgnored private var consecutiveProbeMisses = 0
    @ObservationIgnored private var runtimeIntentGeneration: UInt64 = 0
    @ObservationIgnored private var managedStartIntentGeneration: UInt64 = 0
    /// Coalesces `container system status` spawns: the containers poller,
    /// stats poller, and runtime supervisor would otherwise each fire their
    /// own process every few seconds. One in-flight refresh serves all
    /// callers; a fresh (<2s) result is reused unless `force` is passed.
    @ObservationIgnored private var systemStatusTask: Task<Void, Never>?
    @ObservationIgnored private var systemStatusGeneration: UInt64 = 0
    @ObservationIgnored private var systemStatusCompletedGeneration: UInt64 = 0
    @ObservationIgnored private var systemStatusAt = Date.distantPast
    /// How long a successful status read is reused, in seconds. A variable
    /// for tests: a loaded machine can take longer than 2 s between two calls.
    @ObservationIgnored var systemStatusFreshness: TimeInterval = 2.0
    @ObservationIgnored private var wasVisible = false
    private(set) var mainWindowVisible = false
    @ObservationIgnored private var visibleMainWindows: Set<UUID> = []
    @ObservationIgnored private var metricsHistoryTask: Task<Void, Never>?
    @ObservationIgnored private var machineHistoryTask: Task<Void, Never>?
    @ObservationIgnored private var restoredMachineHistory: Set<String> = []
    @ObservationIgnored private var panelVisible = false
    @ObservationIgnored private var machinesRefreshTask: Task<Void, Never>?
    @ObservationIgnored private var machinesRefreshID: UUID?
    @ObservationIgnored private var machinesRefreshGeneration: UInt64 = 0
    @ObservationIgnored private var machinesCompletedGeneration: UInt64 = 0
    @ObservationIgnored private var machinesRefreshEpoch: UInt64 = 0
    @ObservationIgnored private var machinesRefreshedAt = Date.distantPast

    init(
        dependencies: AppDependencies = AppDependencies.shared, runtimeDefaults: UserDefaults = .standard,
        machineClient: (any MachineControlling)? = nil, hvfCacheClient: (any HVFCacheControlling)? = nil,
        appleRuntimeEnabled: Bool? = nil, role: AppRole = .current, rigReader: (any RigReading)? = nil
    ) {
        self.dependencies = dependencies
        self.runtimeDefaults = runtimeDefaults
        self.role = role
        // A rig monitor never observes or starts Apple's runtime.
        self.appleRuntimeEnabled = role.isRigMonitor ? false : appleRuntimeEnabled ?? Self.appleRuntimeEnabledAtLaunch()
        hvfMachine = MachineModel(client: machineClient ?? LocalAPIMachineClient())
        hvfCache = HVFCacheModel(client: hvfCacheClient ?? LocalAPIHVFCacheClient())
        // The machine root as the CLI finds it: MICROPOD_HVF_ROOT names a
        // throwaway machine (with MICROPOD_API_SOCK and MICROPOD_API_PORT for
        // its API), else ~/.micropod/hvf.
        let layout = HVFMachineLayout(environment: ProcessInfo.processInfo.environment)
        rig = RigMonitor(reader: rigReader ?? LiveRigReader(layout: layout))
        rigControls = RigControls(monitor: rig, machine: hvfMachine, layout: layout)
        runtimeAutoStartEnabled = runtimeDefaults.bool(forKey: UserDefaultsKeys.runtimeAutoStart)
        runtimeAutomationPaused = runtimeDefaults.bool(forKey: UserDefaultsKeys.runtimeAutomationPaused)
        // Restore the last visited tab (macOS convention: return to where
        // you left off).
        if let raw = UserDefaults.standard.string(forKey: UserDefaultsKeys.lastTab),
            let tab = ActiveTab(rawValue: raw)
        {
            activeTab = tab
        } else if role.isRigMonitor {
            activeTab = .rig
        }
    }

    // MARK: - Managed agents (kernel processes)

    /// Live status of the supervised helper daemons (docker shim + HTTP
    /// API), refreshed by the supervisor's monitor tick.
    private(set) var agentStatuses: [AgentStatus] = []
    /// Settings toggles mirrored into observable state so the Agents
    /// section re-renders on change (UserDefaults alone isn't tracked).
    private(set) var agentEnabledOverrides: [String: Bool] = [:]
    @ObservationIgnored private var didInstallTerminationHook = false
    @ObservationIgnored private var terminationSignalSources: [DispatchSourceSignal] = []

    /// The registry's answer for this process (runtimes.json and the
    /// environment). Unit tests keep the Apple runtime as before unless a
    /// test passes `appleRuntimeEnabled`.
    nonisolated static func appleRuntimeEnabledAtLaunch() -> Bool {
        NSClassFromString("XCTestCase") != nil
            || EngineRegistry.appleEnabled(environment: ProcessInfo.processInfo.environment)
    }

    /// An agent with no Settings choice yet: on, except the Docker shim,
    /// which fronts Apple's runtime and so is on only when Apple is enabled.
    nonisolated static func agentEnabledByDefault(_ id: String, appleRuntimeEnabled: Bool) -> Bool {
        id == "docker-shim" ? appleRuntimeEnabled : true
    }

    /// The supervisor owns the agents' full lifecycle: spawn, health probes,
    /// backoff restarts, orphan reaping, and quit-time teardown.
    @ObservationIgnored private(set) lazy var agentSupervisor: AgentSupervisor = {
        let appleEnabled = appleRuntimeEnabled
        return AgentSupervisor.micropodSpecs(
            enabled: { spec in
                UserDefaults.standard.object(forKey: spec.enabledDefaultsKey) == nil
                    ? Self.agentEnabledByDefault(spec.id, appleRuntimeEnabled: appleEnabled)
                    : UserDefaults.standard.bool(forKey: spec.enabledDefaultsKey)
            },
            onStatus: { [weak self] statuses in
                Task { @MainActor in
                    self?.applyAgentStatuses(statuses)
                }
            })
    }()

    private func applyAgentStatuses(_ statuses: [AgentStatus]) {
        let previous = agentStatuses
        agentStatuses = statuses
        for status in statuses {
            let before = previous.first { $0.id == status.id }
            guard before?.state != status.state else { continue }
            switch status.state {
            case .running:
                recordActivity(
                    "agents", "\(status.name) running (pid \(status.pid ?? 0), \(status.endpoint))",
                    level: .success)
            case .adopted:
                recordActivity(
                    "agents", "\(status.name) already serving on \(status.endpoint) — adopted")
            case .retryPending:
                recordActivity(
                    "agents", "\(status.name) down — \(status.lastError ?? "retrying")",
                    level: .error)
            case .missing:
                recordActivity(
                    "agents", "\(status.name) binary not found — \(status.endpoint) unavailable",
                    level: .error)
            case .starting, .stopped:
                break
            }
        }
    }

    func isAgentEnabled(_ id: String) -> Bool {
        if let override = agentEnabledOverrides[id] { return override }
        guard let spec = agentSpecs.first(where: { $0.id == id }) else { return false }
        return UserDefaults.standard.object(forKey: spec.enabledDefaultsKey) == nil
            ? Self.agentEnabledByDefault(spec.id, appleRuntimeEnabled: appleRuntimeEnabled)
            : UserDefaults.standard.bool(forKey: spec.enabledDefaultsKey)
    }

    func setAgentEnabled(_ id: String, _ enabled: Bool) {
        guard let spec = agentSpecs.first(where: { $0.id == id }) else { return }
        UserDefaults.standard.set(enabled, forKey: spec.enabledDefaultsKey)
        agentEnabledOverrides[id] = enabled
        if !enabled {
            recordActivity("agents", "\(spec.displayName) disabled — owned process stopped")
        }
    }

    func restartAgent(_ id: String) {
        recordActivity("agents", "Restarting \(id)…")
        Task { await agentSupervisor.restart(id) }
    }

    /// Specs the supervisor manages — surfaced in Settings.
    var agentSpecs: [AgentSpec] { agentSupervisor.specsForUI }

    /// Registers quit-time teardown once: when the app terminates, every
    /// owned agent is SIGTERMed (SIGKILL fallback). Crashes are covered by
    /// each child's ParentDeathWatch.
    private func installTerminationHookIfNeeded() {
        guard !didInstallTerminationHook else { return }
        didInstallTerminationHook = true
        let supervisor = agentSupervisor
        // queue: nil runs the block synchronously on the posting thread —
        // the app may exit before a main-queue enqueued block ever runs.
        NotificationCenter.default.addObserver(
            forName: NSApplication.willTerminateNotification,
            object: nil, queue: nil
        ) { _ in
            supervisor.terminateOwnedSync()
        }
        // A bare `kill` (SIGTERM/SIGINT/SIGHUP) doesn't reliably reach
        // applicationWillTerminate — handle the signals explicitly so owned
        // agents still die with the app. terminateOwnedSync is synchronous
        // and idempotent, so running it again via willTerminate is harmless.
        for sig in [SIGTERM, SIGINT, SIGHUP] {
            signal(sig, SIG_IGN)
            let source = DispatchSource.makeSignalSource(signal: sig, queue: .main)
            source.setEventHandler {
                supervisor.terminateOwnedSync()
                NSApp.terminate(nil)
            }
            source.resume()
            terminationSignalSources.append(source)
        }
    }

    func bootstrap() {
        guard containersTask == nil else { return }
        clientAvailable = dependencies.client.isAvailable()
        if NSClassFromString("XCTestCase") == nil, role.managesDesktop {
            ManagedRuntimeController.shared.didBegin = { [weak self] action in
                guard let self else { return }
                if action == .stop {
                    runtimeIntentGeneration += 1
                } else {
                    managedStartIntentGeneration = runtimeIntentGeneration
                }
                runtimeAutomationPaused = true
            }
            ManagedRuntimeController.shared.didComplete = { [weak self] operation in
                guard let self else { return }
                if operation.action != .stop, managedStartIntentGeneration == runtimeIntentGeneration {
                    runtimeAutomationPaused = false
                }
                await dependencies.refreshBackendIfNeeded(force: true)
                await refreshSystemStatus(force: true)
            }
        }
        Task {
            await refreshSystemStatus()
            if canAutomaticallyStartRuntime {
                await attemptRuntimeStart(reason: "auto-start on launch")
            }
            await refreshImages()
        }
        loadMetricsHistory()
        startPollers()
        // Apple's runtime is opt-in on a fresh install: nothing watches or
        // starts it until it is enabled.
        if appleRuntimeEnabled { startRuntimeSupervisor() }
        if role.managesDesktop { installTerminationHookIfNeeded() }
        // Unit tests drive bootstrap() — never spawn real daemons there.
        // MICROPOD_AGENTS_DISABLED=1 is the manual escape hatch.
        // A rig monitor supervises nothing: launchd owns the rig's services.
        if NSClassFromString("XCTestCase") == nil, role.managesDesktop,
            ProcessInfo.processInfo.environment["MICROPOD_AGENTS_DISABLED"] != "1"
        {
            Task { await agentSupervisor.start() }
        }
        // Unit tests drive the machine model with a stand-in client.
        if NSClassFromString("XCTestCase") == nil {
            // A rig monitor has no updater (AppRole): touching
            // UpdateController would start Sparkle.
            if role.managesDesktop {
                hvfMachine.onUpdateStatusChange = { info in
                    UpdateController.shared.syncHVFPayloadUpdate(info)
                }
            }
            hvfMachine.startPolling()
            rig.start()
        }
        if NSClassFromString("XCTestCase") == nil, role.managesDesktop {
            UpdateController.shared.restartIsSafe = { [weak self] in
                guard let self else { return false }
                return await self.isRestartSafeForUpdate()
            }
        }
    }

    /// Evaluates whether the desktop process can safely terminate and relaunch
    /// for a Sparkle app update.
    /// - Managed isolated runtime (`usesIsolatedTransport`): workload services
    ///   stay pinned across desktop relaunch, so only desktop admission and
    ///   in-flight desktop operations need to be idle.
    /// - Rootless HVF/Sandbox (`!usesIsolatedTransport`): checks desktop
    ///   admission, in-flight desktop operations, in-process sandboxes, and
    ///   active HVF workloads so rootless updates do not deadlock while idle.
    func isRestartSafeForUpdate(
        desktopClosed: Bool = DesktopActivity.shared.isClosed,
        hasActiveSandboxes: @MainActor () async -> Bool = {
            (try? await EngineRegistry.shared.sandbox.list().isEmpty) != true
        }
    ) async -> Bool {
        guard desktopClosed, !operations.contains(where: { $0.status == .running }) else { return false }
        if dependencies.client.usesIsolatedTransport { return true }
        guard !hvfMachine.transitioning, !hvfMachine.settingUp, !hvfMachine.updating else { return false }
        if let status = hvfMachine.status, status.hasContainersRunning, status.containersRunning > 0 {
            return false
        }
        if let cap = hvfMachine.capacity, cap.containers.running > 0 || cap.containers.starting > 0 {
            return false
        }
        if containers.contains(where: {
            ["hvf", "sandbox"].contains($0.runtime) && !["stopped", "exited"].contains($0.state)
        }) {
            return false
        }
        return !(await hasActiveSandboxes())
    }

    /// Conservative observation of local work. This does not hold admission
    /// and cannot by itself authorize a race-free restart.
    func nothingRunning(
        readLocalAPI: @MainActor () async -> Bool = { await UpdateWorkloadPreflight.readLocalAPI() }
    ) async -> Bool {
        guard restartHasNoLocalObservedWork else { return false }
        guard await readLocalAPI(), !Task.isCancelled else { return false }
        // The MainActor may have accepted local work while the read awaited.
        return restartHasNoLocalObservedWork
    }

    private var restartHasNoLocalObservedWork: Bool {
        clientAvailable && isRuntimeRunning && hasLoadedContainers && lastRefreshError == nil
            && !operations.contains { $0.status == .running }
            && UpdateWorkloadPreflight.hasNoObservedWork(states: containers.map(\.state))
    }

    func stopPollers() {
        machinesRefreshEpoch += 1
        containersTask?.cancel()
        containersTask = nil
        statsTask?.cancel()
        statsTask = nil
        runtimeSupervisorTask?.cancel()
        runtimeSupervisorTask = nil
        metricsHistoryTask?.cancel()
        metricsHistoryTask = nil
        machineHistoryTask?.cancel()
        machineHistoryTask = nil
        machinesRefreshTask?.cancel()
        machinesRefreshTask = nil
        machinesRefreshID = nil
        rig.stop()
        cacheStore.cancelRefresh()
        ciCacheStore.cancelRefresh()
    }

    /// Observe even while automation is disabled so installs performed with
    /// the app open are discovered. Never infer a stopped service from an error.
    private func startRuntimeSupervisor() {
        runtimeSupervisorTask?.cancel()
        runtimeSupervisorTask = Task { [weak self] in
            // Initial pass: wait for the first status to land before deciding.
            try? await Task.sleep(for: .seconds(3))
            while !Task.isCancelled {
                guard let self else { return }
                await self.runRuntimeSupervisorTick()
                let backoff = self.supervisorBackoff()
                try? await Task.sleep(for: .seconds(backoff))
            }
        }
    }

    private func supervisorBackoff() -> Double {
        // 20s normal; up to 90s after repeated failures (kernel download
        // can take a minute; don't hammer the CLI).
        let n = consecutiveStartFailures
        if n <= 0 { return 20 }
        let seconds = min(90.0, 20.0 * pow(2.0, Double(min(n, 3))))
        return seconds
    }

    func runRuntimeSupervisorTick() async {
        // Always refresh status first — the containers/stats pollers don't
        // touch systemStatus, so without this the supervisor would reason
        // on stale data after any external daemon change.
        await refreshSystemStatus()

        // "Wedged" only describes a running-but-unresponsive apiserver —
        // a stopped runtime is just stopped.
        if !isRuntimeRunning {
            runtimeHealth = .unknown
            consecutiveProbeMisses = 0
        }

        guard clientAvailable, !Task.isCancelled else { return }
        if isRuntimeRunning {
            consecutiveStartFailures = 0
            // Status says running — but a crash-looping network plugin (or a
            // stuck pending op) wedges the apiserver so `list`/`create`/`df`
            // hang while status still answers. Probe the container path.
            await probeRuntimeLiveness()
            return
        }
        if canAutomaticallyStartRuntime {
            await attemptRuntimeStart(reason: "auto-start: service confirmed stopped")
        }
    }

    var canAutomaticallyStartRuntime: Bool {
        runtimeAutoStartEnabled && !runtimeAutomationPaused && clientAvailable
            && RuntimeDependencyStatus.hostSupported && systemStatus?.status == "stopped"
            && runtimeDependencyStatus.cliVersionSupported
            && systemStatusError == nil && consecutiveStartFailures < 3
            && !runtimeOperationInProgress && !Task.isCancelled
    }

    /// Liveness failures are diagnostic. Restarting a shared runtime needs
    /// consumer admission fencing; a miss count cannot authorize disruption.
    private func probeRuntimeLiveness() async {
        guard !runtimeOperationInProgress else { return }
        do {
            try await dependencies.system.livenessProbe()
            guard !runtimeOperationInProgress else { return }
            consecutiveProbeMisses = 0
            if runtimeHealth != .healthy { runtimeHealth = .healthy }
        } catch {
            guard !runtimeOperationInProgress else { return }
            consecutiveProbeMisses += 1
            switch Self.runtimeHealDecision(
                consecutiveMisses: consecutiveProbeMisses, runningContainers: runningCount)
            {
            case .reportWedged:
                if runtimeHealth != .wedged {
                    recordActivity(
                        "system",
                        "Runtime liveness probe keeps failing (\(error.localizedDescription)); shared-runtime restart requires maintenance",
                        level: .error)
                }
                runtimeHealth = .wedged
            case .confirm:
                recordActivity(
                    "system",
                    "Runtime liveness probe failed (\(error.localizedDescription)) — confirming",
                    level: .info)
            }
        }
    }

    enum RuntimeHealDecision: Equatable {
        /// Not yet: keep probing.
        case confirm
        /// Wedged. Report without stopping consumers.
        case reportWedged
    }

    /// Misses before reporting an idle runtime as unresponsive.
    static let idleHealMisses = 2
    /// Misses before reporting a busy runtime as unresponsive (~5 min).
    /// A busy apiserver answers
    /// `list` slowly (it serialises requests behind container starts), so a
    /// slow probe under load is not taken for a wedge until it persists.
    static let busyHealMisses = 15

    /// Whether consecutive liveness misses warrant reporting an outage.
    static func runtimeHealDecision(
        consecutiveMisses: Int, runningContainers: Int
    ) -> RuntimeHealDecision {
        let needed = runningContainers > 0 ? busyHealMisses : idleHealMisses
        guard consecutiveMisses >= needed else { return .confirm }
        return .reportWedged
    }

    /// Explicit operator recovery. The health supervisor never calls this.
    private func healRuntime(reason: String) async {
        recordActivity("system", "Runtime recovery requested: \(reason)")
        await restartRuntime()
    }

    /// Explicit operator recovery from Settings.
    func recoverRuntimeNow() {
        recordActivity("system", "Manual runtime recovery requested")
        Task { await healRuntime(reason: "manual recovery") }
    }

    /// User-initiated bounce of the container runtime (stop + start).
    func restartRuntime() async {
        // A rig monitor never restarts Apple's runtime.
        guard role.managesDesktop else { return }
        runtimeAutomationPaused = true
        guard !runtimeOperationInProgress else { return }
        guard dependencies.client.usesManagedLifecycle
        else {
            systemStatusError =
                "Install the managed runtime before requesting coordinated maintenance. The shared service was left running."
            recordActivity("system", systemStatusError!, level: .error)
            return
        }
        do { _ = try await ManagedRuntimeController.shared.begin(.restart) } catch {
            systemStatusError = error.localizedDescription
        }
    }

    /// Restart every enabled agent (Settings "Restart All Agents").
    func restartAllAgents() {
        recordActivity("agents", "Restarting all agents…")
        Task { await agentSupervisor.restartAll() }
    }

    private func attemptRuntimeStart(reason: String) async {
        // A rig monitor never starts Apple's runtime.
        guard role.managesDesktop else { return }
        if dependencies.client.usesIsolatedTransport {
            guard let status = try? await IsolatedRuntimeClient().call(.init(action: .status)), status.action != .stop,
                status.phase != "recoveryRequired"
            else {
                runtimeAutomationPaused = true
                return
            }
        }
        if dependencies.client.usesManagedLifecycle {
            guard canAutomaticallyStartRuntime, !ManagedRuntimeController.shared.isBusy else { return }
            runtimeAutomationPaused = true
            _ = try? await ManagedRuntimeController.shared.begin(.start)
            return
        }
        guard canAutomaticallyStartRuntime else { return }
        let intentGeneration = runtimeIntentGeneration
        // Persist before invoking the CLI. A crash, cancellation or uncertain
        // response leaves automatic retries paused across the next app launch.
        runtimeAutomationPaused = true
        recordActivity("system", "Runtime supervisor: \(reason) — starting…", level: .info)
        isStartingRuntime = true
        defer { isStartingRuntime = false }
        do {
            try await dependencies.system.start()
            consecutiveStartFailures = 0
            recordActivity("system", "Runtime supervisor: started daemon", level: .success)
            await refreshSystemStatus(force: true)
            if isRuntimeRunning, !Task.isCancelled, runtimeIntentGeneration == intentGeneration {
                runtimeAutomationPaused = false
            }
            // Refresh dependents without blocking the supervisor — these
            // can hang on the wedged CLI and we don't want to delay the
            // next supervisor tick.
            Task { await refreshContainers() }
        } catch {
            consecutiveStartFailures += 1
            recordActivity(
                "system",
                "Runtime supervisor: start failed (\(consecutiveStartFailures)x): \(error.localizedDescription)",
                level: .error)
        }
    }

    /// Adjusts polling intensity based on whether any surface (main window or
    /// menu-bar panel) is visible. Both surfaces report independently; the
    /// pollers stay active while either is on screen.
    func setMainWindowVisible(_ visible: Bool) {
        mainWindowVisible = visible
        syncVisibility()
    }

    func setMainWindowVisible(_ visible: Bool, windowID: UUID) {
        if visible { visibleMainWindows.insert(windowID) } else { visibleMainWindows.remove(windowID) }
        setMainWindowVisible(!visibleMainWindows.isEmpty)
    }

    func setPanelVisible(_ visible: Bool) {
        panelVisible = visible
        syncVisibility()
    }

    /// The Rig tab is on screen (its reads speed up like the panel's).
    func setRigTabVisible(_ visible: Bool) {
        rigTabVisible = visible
        syncVisibility()
    }

    /// The menu bar shows the rig rather than Apple's runtime: a rig
    /// monitor always, a desktop when hvf carries the workloads and Apple's
    /// runtime is off.
    var showsRigPanel: Bool {
        role.isRigMonitor || (hvfMachine.drivesHeader && !appleRuntimeEnabled)
    }

    private func syncVisibility() {
        let anyVisible = mainWindowVisible || panelVisible
        hvfMachine.setVisible(anyVisible)
        rig.setVisible(panelVisible || (mainWindowVisible && rigTabVisible))
        if anyVisible != wasVisible {
            wasVisible = anyVisible
            // Both pollers restart: a hidden containers loop sits in a 30s
            // sleep without fetching, so opening the menu-bar panel showed an
            // empty list until that sleep ended — usually after the panel
            // had been closed again.
            if anyVisible { diskUsageRefreshedAt = .distantPast }
            restartContainersPolling()
            restartStatsPolling()
        }
    }

    private func startPollers() {
        restartContainersPolling()
        restartStatsPolling()
    }

    private func restartContainersPolling() {
        containersTask?.cancel()
        let configured = UserDefaults.standard.double(forKey: UserDefaultsKeys.pollIntervalContainers)
        let containerInterval = configured.isFinite && configured > 0 ? max(1, configured) : 3.0
        let hiddenInterval = max(containerInterval, 30.0)
        containersTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                if self.wasVisible {
                    // Refresh system status first so the per-resource polls
                    // don't trip over a stopped daemon with a stale "running"
                    // status cached in `systemStatus`.
                    await self.refreshSystemStatus()
                    await self.refreshContainers()
                    if self.panelVisible || self.activeTab == .workloads || self.activeTab == .machines {
                        await self.refreshMachines()
                    }
                    if self.role.managesDesktop,
                        self.panelVisible || self.activeTab == .cache || self.activeTab == .workloads,
                        !self.cacheStore.isRefreshing
                    {
                        // Cache I/O has its own coalesced cadence; a slow
                        // shared-cache agent must not delay workload polling.
                        Task { await self.cacheStore.refresh() }
                    }
                    try? await Task.sleep(for: .seconds(containerInterval))
                } else {
                    try? await Task.sleep(for: .seconds(hiddenInterval))
                }
            }
        }
    }

    static func statsPollingCadence(configured: Double) -> (visible: Double, hidden: Double) {
        let valid = configured.isFinite && configured > 0 ? configured : 5.0
        return (min(max(1, valid), 5), max(30, valid))
    }

    private func restartStatsPolling() {
        statsTask?.cancel()
        let interval = UserDefaults.standard.double(forKey: UserDefaultsKeys.pollIntervalStats)
        let cadence = Self.statsPollingCadence(configured: interval)
        let visibleInterval = cadence.visible
        let hiddenInterval = cadence.hidden
        statsTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                if self.wasVisible {
                    await self.refreshSystemStatus()
                    await self.refreshStats()
                    await self.refreshContainerDiskUsage()
                    try? await Task.sleep(for: .seconds(visibleInterval))
                } else {
                    // Keep recording history (at the slower cadence) so the
                    // graphs have it when the window opens.
                    if self.metrics != nil { await self.refreshStats() }
                    try? await Task.sleep(for: .seconds(hiddenInterval))
                }
            }
        }
    }

    // MARK: - System

    /// Refreshes `systemStatus`. Coalesced: concurrent callers share one
    /// in-flight CLI spawn, and a successful result younger than ~2s is
    /// reused — the two pollers + supervisor would otherwise triple-spawn
    /// `container system status` every poll cycle. Pass `force` after a
    /// mutation (start/stop/heal) where a cached result would be wrong.
    func refreshSystemStatus(force: Bool = false) async {
        if !force, systemStatusError == nil,
            Date().timeIntervalSince(systemStatusAt) < systemStatusFreshness
        {
            return
        }
        // A force after mutation cannot reuse a read that began before that
        // mutation. Concurrent forced callers can share the next generation.
        let requiredGeneration = force ? systemStatusGeneration + 1 : 0
        while let inFlight = systemStatusTask {
            await inFlight.value
            if !force || systemStatusCompletedGeneration >= requiredGeneration { return }
        }
        systemStatusGeneration += 1
        let generation = systemStatusGeneration
        let task = Task { [weak self] in
            guard let self else { return }
            await self.performSystemStatusRefresh()
            self.systemStatusCompletedGeneration = generation
            self.systemStatusTask = nil
        }
        systemStatusTask = task
        await task.value
    }

    private func performSystemStatusRefresh() async {
        // Re-check on every refresh so installing/removing the CLI mid-session
        // is picked up without relaunching the app.
        clientAvailable = dependencies.client.isAvailable()
        hasCheckedRuntimeDependency = true
        // Not enabled: never spawn `container system status` for it.
        guard appleRuntimeEnabled, clientAvailable, RuntimeDependencyStatus.hostSupported else {
            systemStatus = nil
            systemStatusError = nil
            dependencyNativeReadiness = .unobserved
            systemStatusAt = Date()
            return
        }
        do {
            systemStatus = try await dependencies.system.status()
            systemStatusError = nil
            systemStatusAt = Date()
            if isRuntimeRunning {
                await dependencies.refreshBackendIfNeeded()
                dependencyNativeReadiness = await RuntimeDependencyProbe.nativeReadiness(dependencies.runtime)
            } else {
                dependencyNativeReadiness = .unobserved
            }
            // The kernel banner is stale when the kernel is already on disk
            // (e.g. installed before the app, or by an earlier session).
            if !onboardingComplete, isKernelInstalled {
                onboardingComplete = true
                UserDefaults.standard.set(true, forKey: UserDefaultsKeys.onboardingComplete)
            }
        } catch {
            // CRITICAL: clear the stale cached status so the supervisor
            // detects the daemon has gone down. Without this, `isRuntimeRunning`
            // returns true from the cached "running" value and the supervisor
            // never tries to restart.
            systemStatus = nil
            systemStatusError = error.localizedDescription
            dependencyNativeReadiness = .unobserved
        }
    }

    func startRuntime() async {
        // A rig monitor never starts Apple's runtime, whatever a view asks.
        guard role.managesDesktop else { return }
        if dependencies.client.usesManagedLifecycle {
            _ = try? await ManagedRuntimeController.shared.begin(.start)
            return
        }
        guard dependencies.client.isAvailable(), RuntimeDependencyStatus.hostSupported,
            !runtimeOperationInProgress
        else { return }
        let intentGeneration = runtimeIntentGeneration
        runtimeAutomationPaused = true
        consecutiveStartFailures = 0
        isStartingRuntime = true
        defer { isStartingRuntime = false }
        do {
            try await dependencies.system.start()
            recordActivity("system", "Runtime started", level: .success)
            await refreshSystemStatus(force: true)
            if isRuntimeRunning, !Task.isCancelled, runtimeIntentGeneration == intentGeneration {
                runtimeAutomationPaused = false
            }
        } catch {
            recordActivity("system", "Failed to start runtime: \(error.localizedDescription)", level: .error)
            systemStatusError = error.localizedDescription
        }
    }

    func stopRuntime() async {
        // A stop request also pauses automation when maintenance is refused.
        runtimeIntentGeneration += 1
        runtimeAutomationPaused = true
        guard !runtimeOperationInProgress else { return }
        guard dependencies.client.usesManagedLifecycle
        else {
            systemStatusError =
                "Install the managed runtime before requesting coordinated maintenance. The shared service was left running."
            recordActivity("system", systemStatusError!, level: .error)
            return
        }
        do { _ = try await ManagedRuntimeController.shared.begin(.stop) } catch {
            systemStatusError = error.localizedDescription
        }
    }

    func installRecommendedKernel() async {
        // A rig monitor installs nothing.
        guard role.managesDesktop else { return }
        guard dependencies.client.isAvailable(), RuntimeDependencyStatus.hostSupported,
            !runtimeOperationInProgress
        else { return }
        isInstallingKernel = true
        kernelInstallProgress = []
        kernelInstallFraction = nil
        kernelInstallComplete = false
        kernelInstallError = nil
        defer { isInstallingKernel = false }
        do {
            for try await line in dependencies.system.installRecommendedKernel() {
                kernelInstallProgress.append(line)
                if kernelInstallProgress.count > 200 {
                    kernelInstallProgress.removeFirst(kernelInstallProgress.count - 200)
                }
                // The CLI has no percentage output; derive a rough stage
                // fraction from keyword progress so the bar still moves.
                kernelInstallFraction = Self.estimateKernelFraction(for: line)
            }
            // Green "complete" moment, then clear the banner.
            kernelInstallComplete = true
            MicropodNotifier.shared.postKernel(
                result: "The container runtime kernel was installed successfully.", isError: false)
            try? await Task.sleep(for: .seconds(1.6))
            onboardingComplete = true
            UserDefaults.standard.set(true, forKey: UserDefaultsKeys.onboardingComplete)
            await refreshSystemStatus()
        } catch {
            kernelInstallError = error.localizedDescription
            MicropodNotifier.shared.postKernel(result: error.localizedDescription, isError: true)
        }
    }

    /// Rough download-progress heuristic: the CLI prints one "Installing…
    /// from <url>" line, then silent work, so most of the bar is animated
    /// while it runs. We keep a sensible 0.15 baseline on the first line and
    /// jump to complete on success.
    static func estimateKernelFraction(for line: String) -> Double? {
        let lower = line.lowercased()
        if lower.contains("installing") || lower.contains("downloading") { return 0.15 }
        if lower.contains("extract") || lower.contains("unpack") { return 0.45 }
        if lower.contains("verif") { return 0.7 }
        if lower.contains("install") { return 0.9 }
        return nil
    }

    /// Whether the runtime's kernel is present on disk (the banner is stale
    /// otherwise — containers can already be running).
    var isKernelInstalled: Bool {
        let candidateRoots = [systemStatus?.appRoot, kernelDefaultRoot].compactMap { $0 }
        for root in candidateRoots {
            let kernel = URL(fileURLWithPath: root).appendingPathComponent("kernels/default.kernel-arm64")
            if FileManager.default.fileExists(atPath: kernel.path) { return true }
        }
        return false
    }

    private var kernelDefaultRoot: String {
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        return "\(home)/Library/Application Support/com.apple.container"
    }

    // MARK: - Refresh

    func refreshAll() async {
        await refreshSystemStatus()
        await refreshContainers()
        // Independent CLI spawns — fan out so the first paint doesn't wait
        // on five sequential process launches.
        async let images: () = refreshImages()
        async let volumes: () = refreshVolumes()
        async let networks: () = refreshNetworks()
        async let registries: () = refreshRegistries()
        async let disk: () = refreshDiskUsage()
        async let machines: () = refreshMachines(force: true)
        async let cache: () = cacheStore.refresh(force: true)
        _ = await (images, volumes, networks, registries, disk, machines, cache)
    }

    /// Measures the runtime's on-disk footprint with `du -sk` per bucket
    /// (fast, no recursive Swift enumeration over multi-GB trees).
    func refreshStorage() async {
        guard !isMeasuringStorage else { return }
        isMeasuringStorage = true
        defer { isMeasuringStorage = false }

        let root = storageRoot
        let buckets: [(String, String, String)] = [
            (
                "Snapshots", "snapshots",
                "Image + container filesystem layers — the biggest bucket. Reclaimed by image prune and container deletion."
            ),
            (
                "Containers", "containers",
                "VM disks of running and stopped containers. Deleting containers reclaims their disk."
            ),
            ("Content", "content", "OCI image blobs referenced by the content store."),
            ("Volumes", "volumes", "Named volume data (e.g. database volumes)."),
            ("Kernels", "kernels", "Installed kernel images for the VM runtime."),
            ("Builder", "builder", "BuildKit builder shim state."),
        ]
        let result = await Task.detached(priority: .utility) {
            var measured: [StorageBucket] = []
            var total: Int64 = 0
            for (name, dir, explanation) in buckets {
                guard !Task.isCancelled else { break }
                let path = root.appendingPathComponent(dir).path
                let bytes = Self.diskSize(path)
                total += bytes
                measured.append(StorageBucket(name: name, path: path, sizeBytes: bytes, explanation: explanation))
            }
            return (measured, total)
        }.value
        guard !Task.isCancelled else { return }
        storageBuckets = result.0
        storageTotalBytes = result.1
    }

    var storageRoot: URL {
        if let appRoot = systemStatus?.appRoot, !appRoot.isEmpty {
            return URL(fileURLWithPath: appRoot, isDirectory: true)
        }
        return URL(fileURLWithPath: kernelDefaultRoot, isDirectory: true)
    }

    /// `du -sk` (1 KiB blocks) of a directory; 0 when it doesn't exist.
    nonisolated private static func diskSize(_ path: String) -> Int64 {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/du")
        process.arguments = ["-sk", path]
        let pipe = Pipe()
        process.standardOutput = pipe
        process.standardError = FileHandle.nullDevice
        do {
            try process.run()
            process.waitUntilExit()
            let data = pipe.fileHandleForReading.readDataToEndOfFile()
            guard let line = String(data: data, encoding: .utf8)?.split(separator: "\t").first,
                let kb = Int64(line)
            else { return 0 }
            return kb * 1024
        } catch {
            return 0
        }
    }

    // MARK: - Long-running operations (2.6)

    let operationRegistry = OperationRegistry()

    func cancelOperation(_ id: UUID) {
        operationRegistry.cancel(id)
    }

    var operations: [ActiveOperation] {
        operationRegistry.operations
    }

    /// Registers a pull with the operations drawer and streams it to
    /// completion or failure. Returns the operation id.
    @discardableResult
    func startPull(reference: String, platform: String?) -> UUID {
        let id = operationRegistry.begin("Pull \(reference)", kind: .pull)
        let initial =
            operationRegistry.operation(id) ?? ActiveOperation(title: "Pull \(reference)", kind: .pull, id: id)
        let task = Task {
            do {
                let progress = CoalescedUIStream.snapshots(
                    from: dependencies.images.pull(reference, platform: platform), initial: initial,
                    append: { $0.appendEvents([$1.line]) }, snapshot: { $0 })
                for try await snapshot in progress {
                    try Task.checkCancellation()
                    operationRegistry.update(id) { $0 = snapshot }
                }
                try Task.checkCancellation()
                operationRegistry.finish(id, status: .succeeded)
                await refreshImages()
                recordActivity("images", "Pulled \(reference)", level: .success)
            } catch is CancellationError {
                operationRegistry.finish(id, status: .cancelled)
            } catch {
                operationRegistry.finish(id, status: .failed(error.localizedDescription))
                recordActivity("images", "Failed to pull \(reference): \(error.localizedDescription)", level: .error)
            }
        }
        operationRegistry.registerTask(id, task)
        return id
    }

    /// Registers a build with the operations drawer and streams BuildKit
    /// progress to completion or failure. Returns the operation id.
    @discardableResult
    func startBuild(request: ContainerBuildRequest) -> UUID {
        let tagLabel = request.tags.joined(separator: ", ")
        let id = operationRegistry.begin("Build \(tagLabel.isEmpty ? "image" : tagLabel)", kind: .build)
        let initial =
            operationRegistry.operation(id) ?? ActiveOperation(title: "Build \(tagLabel)", kind: .build, id: id)
        let task = Task {
            do {
                let progress = CoalescedUIStream.snapshots(
                    from: dependencies.images.build(request), initial: initial,
                    append: { $0.appendEvents([$1.line]) }, snapshot: { $0 })
                for try await snapshot in progress {
                    try Task.checkCancellation()
                    operationRegistry.update(id) { $0 = snapshot }
                }
                try Task.checkCancellation()
                await refreshImages()
                operationRegistry.finish(id, status: .succeeded)
                recordActivity("build", "Built \(tagLabel.isEmpty ? "image" : tagLabel)", level: .success)
            } catch is CancellationError {
                operationRegistry.finish(id, status: .cancelled)
            } catch {
                operationRegistry.finish(id, status: .failed(error.localizedDescription))
                recordActivity(
                    "build",
                    "Build failed\(tagLabel.isEmpty ? "" : " for \(tagLabel)"): \(error.localizedDescription)",
                    level: .error)
            }
        }
        operationRegistry.registerTask(id, task)
        return id
    }

    // MARK: - Compose

    /// Streaming variant for the compose stepper — yields each progress line
    /// as it arrives; activity + error recording at the stream's end. Mirrors
    /// the stream into a drawer operation so compose shows up there too.
    func composeUpStream(plan: ComposePlan) -> AsyncThrowingStream<String, Error> {
        let id = operationRegistry.begin("Compose up \(plan.composeName)", kind: .compose)
        let execution = dependencies.compose.startUp(plan: plan)
        operationRegistry.registerTask(id, execution.task)
        return AsyncThrowingStream { continuation in
            Task {
                do {
                    for try await line in execution.stream {
                        operationRegistry.appendEvent(line, to: id)
                        continuation.yield(line)
                    }
                    operationRegistry.finish(id, status: .succeeded)
                    recordActivity(
                        "compose",
                        "Up complete — \(plan.composeName) (\(plan.steps.count) steps)",
                        level: .success)
                    continuation.finish()
                } catch is CancellationError {
                    operationRegistry.finish(id, status: .cancelled)
                    continuation.finish(throwing: CancellationError())
                } catch {
                    operationRegistry.finish(id, status: .failed(error.localizedDescription))
                    recordActivity(
                        "compose",
                        "Up failed for \(plan.composeName): \(error.localizedDescription)",
                        level: .error)
                    continuation.finish(throwing: error)
                }
            }
            continuation.onTermination = { termination in
                if case .cancelled = termination { execution.task.cancel() }
            }
        }
    }

    func composeUp(plan: ComposePlan) async throws -> [String] {
        var progress: [String] = []
        do {
            for try await line in await dependencies.compose.up(plan: plan) {
                progress.append(line)
            }
            recordActivity("compose", "Up complete — \(plan.composeName) (\(plan.steps.count) steps)", level: .success)
        } catch {
            recordActivity("compose", "Up failed for \(plan.composeName): \(error.localizedDescription)", level: .error)
            throw error
        }
        return progress
    }

    func composeDown(composeName: String) async throws {
        do {
            try await dependencies.compose.down(composeName: composeName)
            recordActivity("compose", "Tore down \(composeName)")
        } catch {
            recordActivity("compose", "Down failed for \(composeName): \(error.localizedDescription)", level: .error)
            throw error
        }
    }

    func refreshContainers() async {
        // Don't waste a CLI invocation when the daemon is down; the
        // supervisor will bring it back and the next poll will catch up.
        guard isRuntimeRunning, clientAvailable else { return }
        await dependencies.refreshBackendIfNeeded()
        do {
            let listed = try await dependencies.containers.list()
            recordObservedTransitions(from: containers, to: listed)
            if containers != listed { containers = listed }
            lastRefreshError = nil
        } catch {
            // A transport error can mean the apiserver was re-registered under
            // us: re-resolve now and retry once on the fresh connection before
            // surfacing anything.
            if case MicropodError.transport = error,
                await dependencies.refreshBackendIfNeeded(force: true),
                let recovered = try? await dependencies.containers.list()
            {
                if containers != recovered { containers = recovered }
                lastRefreshError = nil
                return
            }
            // A stopped runtime fails every poll — that's expected state the
            // status card already shows; don't storm the modal alert.
            if isRuntimeRunning {
                lastRefreshError = error.localizedDescription
            }
        }
    }

    /// Feeds Recent Activity from what the poller sees, not only from actions
    /// taken in the app: containers started, stopped or removed by anything
    /// (a CI runner, the CLI, the Docker shim) show up too. Silent on the
    /// first load — that is the starting inventory, not activity.
    func recordObservedTransitions(from old: [Micropod_V1_Container], to new: [Micropod_V1_Container]) {
        guard hasLoadedContainers else {
            hasLoadedContainers = true
            return
        }
        let before = Dictionary(old.map { ($0.id, $0.state) }, uniquingKeysWith: { first, _ in first })
        let after = Dictionary(new.map { ($0.id, $0.state) }, uniquingKeysWith: { first, _ in first })
        for container in new {
            let now = container.state
            switch before[container.id] {
            case nil:
                recordActivity("container", now == "running" ? "Started \(container.id)" : "Created \(container.id)")
            case let was? where was != now && now == "running":
                recordActivity("container", "Started \(container.id)")
            case let was? where was == "running" && now != "running":
                let code = container.exitCode
                let failed = !code.isEmpty && code != "0"
                recordActivity(
                    "container", failed ? "\(container.id) exited (\(code))" : "Stopped \(container.id)",
                    level: failed ? .error : .info)
            default:
                break
            }
        }
        for id in before.keys where after[id] == nil {
            recordActivity("container", "Removed \(id)")
        }
    }

    func refreshImages() async {
        guard isRuntimeRunning, clientAvailable else {
            hasLoadedImages = false
            return
        }
        do {
            images = try await dependencies.images.list()
            hasLoadedImages = true
        } catch {
            hasLoadedImages = false
            // Background refresh: failures surface as stale panes; not banner-worthy.
        }
    }

    func refreshVolumes() async {
        guard isRuntimeRunning, clientAvailable else { return }
        do {
            volumes = try await dependencies.volumes.list()
        } catch {
            // Background refresh: failures surface as stale panes; not banner-worthy.
        }
    }

    func refreshCICacheInventory() async {
        let backend = dependencies.runtime?.kind.rawValue ?? "cli"
        await ciCacheStore.refresh(
            reader: RuntimeCICacheReader(volumes: dependencies.volumes, containers: dependencies.containers),
            sourceID: backend, historyReader: ciCacheHistory)
    }

    func refreshMenuBarCaches() async {
        async let local: Void = cacheStore.refresh(force: true)
        async let ci: Void = refreshCICacheInventory()
        if hvfMachine.phase == .running {
            async let hvf: Void = hvfCache.refresh()
            _ = await (local, ci, hvf)
        } else {
            _ = await (local, ci)
        }
    }

    func refreshNetworks() async {
        guard isRuntimeRunning, clientAvailable else { return }
        do {
            let listed = try await dependencies.networks.list()
            if networks != listed { networks = listed }
        } catch {
            // Background refresh: failures surface as stale panes; not banner-worthy.
        }
    }

    // MARK: - Machine / VM surface (4.1)

    func refreshMachines(force: Bool = false) async {
        guard !Task.isCancelled else { return }
        // Mutations need a read started after their request. Callers waiting
        // behind the same older read can share its one follow-up refresh.
        let epoch = machinesRefreshEpoch
        let requiredGeneration = force ? machinesRefreshGeneration + 1 : nil
        while !Task.isCancelled, epoch == machinesRefreshEpoch {
            let task: Task<Void, Never>
            if let current = machinesRefreshTask {
                task = current
            } else {
                guard force || Date().timeIntervalSince(machinesRefreshedAt) >= 5 else { return }
                machinesRefreshGeneration += 1
                let generation = machinesRefreshGeneration
                let id = UUID()
                task = Task { [weak self] in
                    guard let self else { return }
                    await self.performMachinesRefresh()
                    guard self.machinesRefreshID == id else { return }
                    if !Task.isCancelled { self.machinesCompletedGeneration = generation }
                    self.machinesRefreshTask = nil
                    self.machinesRefreshID = nil
                }
                machinesRefreshTask = task
                machinesRefreshID = id
            }
            await task.value
            guard !Task.isCancelled, !task.isCancelled, epoch == machinesRefreshEpoch else { return }
            guard let requiredGeneration, machinesCompletedGeneration < requiredGeneration else { return }
        }
    }

    private func performMachinesRefresh() async {
        // Apple's runtime VMs: none to list while it is not enabled.
        guard appleRuntimeEnabled else {
            if !machines.isEmpty { machines = [] }
            return
        }
        do {
            let listed = try await dependencies.machine.list()
            guard !Task.isCancelled else { return }
            if machines != listed { machines = listed }
            restoreMachineMetricsHistory()
            machineError = nil
            machinesLoaded = true
            machinesRefreshedAt = Date()
        } catch {
            guard !Task.isCancelled else { return }
            machineError = error.localizedDescription
            machinesRefreshedAt = Date()
        }
    }

    /// Folds the backing containers' stats (already sampled by the stats
    /// poller — running machines appear there as `<machine>-<6 hex>`) into
    /// per-machine stats and history — no extra runtime calls, nothing run
    /// in the guest.
    private func updateMachineStats() {
        let running = machines.filter(\.isRunning)
        let backing = MachineStatsSampler.backingEntries(
            statsByID.map { (id: $0.key, value: $0.value) }, machines: running.map(\.name))
        let now = Date()
        var next: [String: Micropod_V1_MachineStats] = [:]
        for machine in running {
            guard let container = backing[machine.name] else { continue }
            let stats = MachineStatsSampler.stats(machine: machine, container: container)
            var history = machineHistory[machine.name] ?? []
            var rates = (rx: 0.0, tx: 0.0, read: 0.0, write: 0.0)
            if let prev = machineStatsByID[machine.name], prev.containerID == stats.containerID,
                let last = history.last
            {
                let dt = max(now.timeIntervalSince(last.timestamp), 0.001)
                func rate(_ a: UInt64, _ b: UInt64) -> Double { a >= b ? Double(a - b) / dt : 0 }
                rates = (
                    rate(stats.networkRxBytes, prev.networkRxBytes), rate(stats.networkTxBytes, prev.networkTxBytes),
                    rate(stats.blockReadBytes, prev.blockReadBytes), rate(stats.blockWriteBytes, prev.blockWriteBytes)
                )
            }
            history.append(
                MachineSample(
                    timestamp: now, cpuPercent: stats.cpuPercent, memoryUsedBytes: stats.memoryUsedBytes,
                    netRxRate: rates.rx, netTxRate: rates.tx, blockReadRate: rates.read, blockWriteRate: rates.write))
            if let metrics {
                let name = machine.name
                let sample = MetricsStore.Sample(
                    cpuPercent: stats.cpuPercent, memoryUsedBytes: Double(stats.memoryUsedBytes),
                    networkRxRate: rates.rx, networkTxRate: rates.tx, blockReadRate: rates.read,
                    blockWriteRate: rates.write)
                Task.detached(priority: .utility) { metrics.recordMachine(name, sample, at: now) }
            }
            if history.count > 2500 { history.removeFirst(history.count - 2500) }
            machineHistory[machine.name] = history
            next[machine.name] = stats
        }
        machineStatsByID = next
        let live = Set(machines.map(\.name))
        machineHistory = machineHistory.filter { live.contains($0.key) }
    }

    func stopMachine(_ name: String) async {
        do {
            try await dependencies.machine.stop(name)
            recordActivity("system", "Stopped machine \(name)")
            await refreshMachines(force: true)
        } catch {
            machineError = error.localizedDescription
            recordActivity("system", "Failed to stop machine \(name): \(error.localizedDescription)", level: .error)
        }
    }

    func refreshSystemProperties() async {
        do {
            systemProperties = try await dependencies.machine.properties()
            machineError = nil
        } catch {
            machineError = error.localizedDescription
        }
    }

    func createMachine(image: String, name: String, cpus: String, memory: String) async {
        do {
            try await dependencies.machine.create(
                image: image, name: name.isEmpty ? nil : name,
                cpus: cpus.isEmpty ? nil : cpus, memory: memory.isEmpty ? nil : memory)
            recordActivity("system", "Created machine \(name.isEmpty ? image : name)", level: .success)
            await refreshMachines(force: true)
        } catch {
            machineError = error.localizedDescription
            recordActivity("system", "Failed to create machine \(name): \(error.localizedDescription)", level: .error)
        }
    }

    func deleteMachine(_ name: String) async {
        do {
            try await dependencies.machine.delete(name)
            if metrics != nil, let database = MetricsStore.shared {
                await Task.detached(priority: .utility) { database.remove(.machine, name) }.value
            }
            recordActivity("system", "Deleted machine \(name)")
            await refreshMachines(force: true)
        } catch {
            machineError = error.localizedDescription
            recordActivity("system", "Failed to delete machine \(name): \(error.localizedDescription)", level: .error)
        }
    }

    func refreshRegistries() async {
        do {
            registries = try await dependencies.registries.list()
        } catch {
            // Background refresh: failures surface as stale panes; not banner-worthy.
        }
    }

    func refreshDiskUsage() async {
        guard isRuntimeRunning else { return }
        do {
            diskUsage = try await dependencies.system.diskUsage()
        } catch {
            // Dashboard shows "Disk usage unavailable" for this; not banner-worthy.
        }
    }

    /// Per-container rootfs usage via the native backend's
    /// `containerDiskUsage`, concurrently, for running containers only.
    /// A container whose call fails keeps no entry (the row shows "—").
    func refreshContainerDiskUsage() async {
        guard isRuntimeRunning, let api = dependencies.runtime?.api,
            Date().timeIntervalSince(diskUsageRefreshedAt) >= Self.diskUsageInterval
        else { return }
        diskUsageRefreshedAt = Date()
        let ids = containers.filter { $0.state == "running" }.map(\.id)
        let sizes = await withTaskGroup(of: (String, UInt64?).self) { group in
            for id in ids {
                group.addTask { (id, try? await api.diskUsage(id: id)) }
            }
            var out: [String: UInt64] = [:]
            for await (id, bytes) in group {
                if let bytes { out[id] = bytes }
            }
            return out
        }
        diskBytesByID = sizes
    }

    func refreshStats() async {
        // Don't spawn `container stats` while the daemon is down — the call
        // can only fail (or worse, hang against a wedged apiserver until its
        // timeout fires, delaying detection of a healed runtime).
        guard isRuntimeRunning, clientAvailable else { return }
        do {
            let snapshot = try await dependencies.statsSampler.snapshot()
            statsSnapshot = snapshot
            statsByID = Dictionary(snapshot.containers.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
            appendStatsSample(snapshot)
            updateMachineStats()
            if let metrics {
                // Deleted behind our back (another CLI, a CI job): drop the
                // history. Machines' backing containers aren't listed, so the
                // snapshot's ids count as present too.
                let live: (containers: Set<String>, machines: Set<String>?)? =
                    lastRefreshError == nil && (!containers.isEmpty || snapshot.containers.isEmpty)
                    ? (
                        Set(containers.map(\.id)).union(snapshot.containers.map(\.id)),
                        machinesLoaded ? Set(machines.map(\.name)) : nil
                    ) : nil
                // SQLite writes stay off the main actor.
                Task.detached(priority: .utility) {
                    metrics.record(snapshot)
                    if let live { metrics.reconcile(containers: live.containers, machines: live.machines) }
                }
            }
        } catch {
            // Stats are best-effort; silence transient failures.
        }
    }

    @ObservationIgnored private var lastNetworkTotals: (at: Date, rx: UInt64, tx: UInt64)?

    /// Loads persisted history into the in-memory rings, so the charts open
    /// with the last 3 h instead of starting empty.
    func loadMetricsHistory() {
        guard metrics != nil, let database = MetricsStore.shared, metricsHistoryTask == nil else { return }
        metricsHistoryTask = Task { [weak self] in
            let points = await Task.detached(priority: .utility) {
                database.history(.system, "all", range: 3 * 3600).points
            }.value
            guard !Task.isCancelled, let self else { return }
            let persisted = points.map(ResourceSample.init)
            let live = self.statsHistory.filter { $0.timestamp > persisted.last?.timestamp ?? .distantPast }
            self.statsHistory = Array((persisted + live).suffix(2500))
            self.metricsHistoryTask = nil
        }
    }

    /// Restore only machines in the current inventory, not every historical
    /// identifier in SQLite. Deleted machines must not inflate launch memory.
    private func restoreMachineMetricsHistory() {
        guard metrics != nil, let database = MetricsStore.shared, machineHistoryTask == nil else { return }
        let names = machines.map(\.name).filter { !restoredMachineHistory.contains($0) }
        guard !names.isEmpty else { return }
        machineHistoryTask = Task { [weak self] in
            let histories = await Task.detached(priority: .utility) {
                names.map { ($0, database.history(.machine, $0, range: 3 * 3600).points) }
            }.value
            guard !Task.isCancelled, let self else { return }
            let currentNames = Set(self.machines.map(\.name))
            for (name, points) in histories where currentNames.contains(name) {
                let persisted = points.map(MachineSample.init)
                let live = (self.machineHistory[name] ?? []).filter {
                    $0.timestamp > persisted.last?.timestamp ?? .distantPast
                }
                self.machineHistory[name] = Array((persisted + live).suffix(2500))
                self.restoredMachineHistory.insert(name)
            }
            self.restoredMachineHistory.formIntersection(currentNames)
            self.machineHistoryTask = nil
        }
    }

    /// Aggregates one snapshot into the rolling history. Cap covers a 3 h
    /// window at the default 5 s visible cadence (~2160 samples).
    private func appendStatsSample(_ snapshot: Micropod_V1_StatsSnapshot) {
        let containers = snapshot.containers
        let cpu = containers.reduce(0.0) { $0 + $1.cpuPercent }
        let used = containers.reduce(UInt64(0)) { $0 + $1.memoryUsedBytes }
        let limit = containers.reduce(UInt64(0)) { $0 + $1.memoryLimitBytes }
        let rx = containers.reduce(UInt64(0)) { $0 + $1.networkRxBytes }
        let tx = containers.reduce(UInt64(0)) { $0 + $1.networkTxBytes }
        let now = Date()
        var rates = (rx: 0.0, tx: 0.0)
        if let previous = lastNetworkTotals, now > previous.at {
            let seconds = now.timeIntervalSince(previous.at)
            // Totals drop when a container goes away: no rate for that interval.
            rates = (
                rx >= previous.rx ? Double(rx - previous.rx) / seconds : 0,
                tx >= previous.tx ? Double(tx - previous.tx) / seconds : 0
            )
        }
        lastNetworkTotals = (now, rx, tx)
        statsHistory.append(
            ResourceSample(
                timestamp: now, cpuPercent: cpu, memoryUsedBytes: used, memoryLimitBytes: limit,
                networkRxRate: rates.rx, networkTxRate: rates.tx))
        if statsHistory.count > 2500 {
            statsHistory.removeFirst(statsHistory.count - 2500)
        }
    }

    // MARK: - Container actions

    func startContainer(_ id: String) async {
        do {
            try await dependencies.containers.start(id)
            recordActivity("containers", "Started \(id)", level: .success)
        } catch {
            recordActivity("containers", "Failed to start \(id): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshContainers()
    }

    func stopContainer(_ id: String) async {
        do {
            try await dependencies.containers.stop(id)
            recordActivity("containers", "Stopped \(id)")
        } catch {
            recordActivity("containers", "Failed to stop \(id): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshContainers()
    }

    func restartContainer(_ id: String) async {
        do {
            try await dependencies.containers.restart(id)
            recordActivity("containers", "Restarted \(id)", level: .success)
        } catch {
            recordActivity("containers", "Failed to restart \(id): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshContainers()
    }

    func killContainer(_ id: String) async {
        do {
            try await dependencies.containers.kill(id)
            recordActivity("containers", "Killed \(id)")
        } catch {
            recordActivity("containers", "Failed to kill \(id): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshContainers()
    }

    func deleteContainer(_ id: String, force: Bool = false) async {
        do {
            try await dependencies.containers.delete(id, force: force)
            if metrics != nil, let database = MetricsStore.shared {
                await Task.detached(priority: .utility) { database.remove(.container, id) }.value
            }
            recordActivity("containers", "Deleted \(id)")
        } catch {
            recordActivity("containers", "Failed to delete \(id): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        if selectedContainerID == id { selectedContainerID = nil }
        await refreshContainers()
    }

    func pruneContainers() async {
        do {
            let report = try await dependencies.containers.prune()
            recordActivity("containers", "Pruned stopped containers — \(report)")
        } catch {
            recordActivity("containers", "Prune failed: \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshContainers()
    }

    /// Batch actions for multi-select (docker `stop a b c` semantics).
    func batchStop(_ ids: [String]) async {
        var failed = 0
        for id in ids {
            do { try await dependencies.containers.stop(id) } catch { failed += 1 }
        }
        recordActivity(
            "containers", "Stopped \(ids.count - failed)/\(ids.count) containers",
            level: failed == 0 ? .success : .error)
        await refreshContainers()
    }

    func batchStart(_ ids: [String]) async {
        var failed = 0
        for id in ids {
            do { try await dependencies.containers.start(id) } catch { failed += 1 }
        }
        recordActivity(
            "containers", "Started \(ids.count - failed)/\(ids.count) containers",
            level: failed == 0 ? .success : .error)
        await refreshContainers()
    }

    func batchRestart(_ ids: [String]) async {
        var failed = 0
        for id in ids {
            do { try await dependencies.containers.restart(id) } catch { failed += 1 }
        }
        recordActivity(
            "containers", "Restarted \(ids.count - failed)/\(ids.count) containers",
            level: failed == 0 ? .success : .error)
        await refreshContainers()
    }

    func batchKill(_ ids: [String]) async {
        var failed = 0
        for id in ids {
            do { try await dependencies.containers.kill(id) } catch { failed += 1 }
        }
        recordActivity(
            "containers", "Killed \(ids.count - failed)/\(ids.count) containers",
            level: failed == 0 ? .success : .error)
        await refreshContainers()
    }

    func batchDelete(_ ids: [String]) async {
        var failed = 0
        for id in ids {
            do { try await dependencies.containers.delete(id, force: true) } catch { failed += 1 }
        }
        recordActivity(
            "containers", "Deleted \(ids.count - failed)/\(ids.count) containers",
            level: failed == 0 ? .success : .error)
        await refreshContainers()
    }

    func stopAllContainers() async {
        for container in containers where container.state == "running" {
            await stopContainer(container.id)
        }
    }

    func deleteAllContainers(force: Bool = false) async {
        for container in containers {
            await deleteContainer(container.id, force: force)
        }
    }

    @discardableResult
    func startRunContainer(_ request: ContainerRunRequest) -> UUID {
        let label = request.name.flatMap { $0.isEmpty ? nil : $0 } ?? request.image
        let previousIDs = Set(containers.map(\.id))
        let id = operationRegistry.begin("Run \(label)", kind: .container)
        let task = Task {
            do {
                let runOutput = try await dependencies.containers.run(request)
                lastRefreshError = nil
                if request.detach, !runOutput.isEmpty {
                    selectedContainerID = runOutput
                }
                let refreshTask = Task { @MainActor in
                    await refreshContainers()
                }
                await refreshTask.value
                if let resolvedID = launchedContainerID(
                    runOutput: runOutput,
                    request: request,
                    previousIDs: previousIDs,
                    refreshedContainers: containers)
                {
                    selectedContainerID = resolvedID
                }
                operationRegistry.finish(id, status: .succeeded)
                recordActivity("containers", "Launched \(label)", level: .success)
            } catch is CancellationError {
                operationRegistry.finish(id, status: .cancelled)
            } catch {
                let message = error.localizedDescription
                operationRegistry.finish(id, status: .failed(message))
                lastRefreshError = message
                recordActivity("containers", "Failed to launch \(label): \(message)", level: .error)
            }
        }
        operationRegistry.registerTask(id, task)
        return id
    }

    // MARK: - Image actions

    func pullImage(_ reference: String) async {
        do {
            var sawProgress = false
            for try await _ in dependencies.images.pull(reference, platform: nil) {
                sawProgress = true
            }
            _ = sawProgress
            recordActivity("images", "Pulled \(reference)", level: .success)
        } catch {
            recordActivity("images", "Failed to pull \(reference): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshImages()
    }

    func deleteImage(_ reference: String, force: Bool = false) async {
        do {
            try await dependencies.images.delete(reference, force: force)
            recordActivity("images", "Deleted image \(reference)")
        } catch {
            recordActivity(
                "images", "Failed to delete image \(reference): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshImages()
    }

    func pruneImages(all: Bool = false) async {
        do {
            let report = try await dependencies.images.prune(danglingOnly: !all)
            recordActivity("images", "Pruned images — \(report)")
        } catch {
            recordActivity("images", "Image prune failed: \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshImages()
        await refreshDiskUsage()
    }

    func tagImage(source: String, target: String) async {
        do {
            try await dependencies.images.tag(source: source, target: target)
            recordActivity("images", "Tagged \(source) → \(target)")
        } catch {
            recordActivity("images", "Failed to tag \(source): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshImages()
    }

    // MARK: - Volume / Network actions

    func createVolume(name: String, size: String?) async {
        do {
            try await dependencies.volumes.create(name: name, size: size)
            recordActivity("volumes", "Created volume \(name)", level: .success)
        } catch {
            recordActivity("volumes", "Failed to create volume \(name): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshVolumes()
    }

    func deleteVolume(_ name: String) async {
        do {
            try await dependencies.volumes.delete(name)
            recordActivity("volumes", "Deleted volume \(name)")
        } catch {
            recordActivity("volumes", "Failed to delete volume \(name): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshVolumes()
    }

    func pruneVolumes() async {
        do {
            let report = try await dependencies.volumes.prune()
            recordActivity("volumes", "Pruned volumes — \(report)")
        } catch {
            recordActivity("volumes", "Volume prune failed: \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshVolumes()
        await refreshDiskUsage()
    }

    func createNetwork(name: String, internalNetwork: Bool) async {
        do {
            try await dependencies.networks.create(name: name, internal: internalNetwork)
            recordActivity("networks", "Created network \(name)", level: .success)
        } catch {
            recordActivity("networks", "Failed to create network \(name): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshNetworks()
    }

    func deleteNetwork(_ name: String) async {
        do {
            try await dependencies.networks.delete(name)
            recordActivity("networks", "Deleted network \(name)")
        } catch {
            recordActivity("networks", "Failed to delete network \(name): \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshNetworks()
    }

    func pruneNetworks() async {
        do {
            let report = try await dependencies.networks.prune()
            recordActivity("networks", "Pruned networks — \(report)")
        } catch {
            recordActivity("networks", "Network prune failed: \(error.localizedDescription)", level: .error)
            lastRefreshError = error.localizedDescription
        }
        await refreshNetworks()
    }

    // MARK: - Registry actions

    func loginRegistry(server: String, username: String, password: String) async throws {
        do {
            try await dependencies.registries.login(server: server, username: username, password: password)
            recordActivity("registries", "Logged in to \(server)", level: .success)
            await refreshRegistries()
        } catch {
            recordActivity("registries", "Registry login failed: \(error.localizedDescription)", level: .error)
            throw error
        }
    }

    func logoutRegistry(_ server: String) async throws {
        do {
            try await dependencies.registries.logout(server)
            recordActivity("registries", "Logged out of \(server)")
            await refreshRegistries()
        } catch {
            recordActivity("registries", "Registry logout failed: \(error.localizedDescription)", level: .error)
            throw error
        }
    }
}

private extension Double {
    func nonzeroOr(_ fallback: Double) -> Double {
        self > 0 ? self : fallback
    }
}
