import AppKit
import MicropodCore
import SwiftUI

/// Keep this root a plain VStack: MenuBarExtra needs a bounded fitting height.
struct MenuBarPanelView: View {
    @Bindable var store: AppStore
    var activateRuntimeObservation = true
    /// Native lifecycle tests can observe cache reads without bootstrapping a runtime.
    var cacheRefresh: (@MainActor () async -> Void)? = nil
    @Environment(\.openWindow) private var openWindow
    @Environment(\.dismiss) private var dismiss
    @State private var section: PanelSection?
    @State private var confirmRuntimeStop = false
    @State private var cacheObservation = MenuBarCacheObservation()

    var body: some View {
        Group {
            if store.showsRigPanel {
                // The hvf machine carries the workloads: the rig's panel.
                RigMenuBarPanel(store: store) { tab in openAndSet { store.activeTab = tab } }
            } else {
                desktopPanel
            }
        }
        .padding(Tokens.Spacing.md)
        .frame(width: Tokens.Layout.trayWidth)
        .background(Tokens.Palette.canvas)
        .onAppear {
            if activateRuntimeObservation {
                store.bootstrap()
                store.setPanelVisible(true)
            }
            if !store.showsRigPanel, activateRuntimeObservation || cacheRefresh != nil {
                cacheObservation.open(refresh: cacheRefresh ?? { await store.refreshMenuBarCaches() })
            }
        }
        .onDisappear {
            cacheObservation.close()
            if activateRuntimeObservation { store.setPanelVisible(false) }
        }
        .confirmationDialog("Stop the runtime?", isPresented: $confirmRuntimeStop, titleVisibility: .visible) {
            Button("Stop runtime", role: .destructive) { Task { await store.stopRuntime() } }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text(
                "This interrupts \(store.runtimeStopAffectedCount) running workloads managed by the Apple runtime. You can start the runtime again from this menu."
            )
        }
    }

    private var desktopPanel: some View {
        // Filtered and sorted once a render, not once a use.
        let running = runningWorkloads
        return VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            header(running)
            if let reason = store.hvfMachine.reason, store.hvfMachine.isShown, !store.hvfMachine.needsSetup {
                PanelNotice(text: PanelNotice.sentence(reason), tone: .danger)
            }
            meters(running)
            if running.isEmpty {
                Text(
                    computeAvailable
                        ? "Run a container and it shows here."
                        : (store.hvfMachine.drivesHeader
                            ? "Start the machine to run workloads." : "Start the runtime to run workloads.")
                )
                .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
            } else {
                PanelWorkloads(
                    items: running.map(Self.item), openAll: { openAndSet { store.activeTab = .workloads } },
                    open: { item in
                        guard let workload = running.first(where: { $0.id == item.id }) else { return }
                        openAndSet { store.openWorkload(workload) }
                    }, actions: { item in actions(running.first { $0.id == item.id }) })
            }
            if store.hvfMachine.needsSetup { MachineSetupView(machine: store.hvfMachine, compact: true) }
            VStack(alignment: .leading, spacing: 0) {
                if store.hvfMachine.isShown, !store.hvfMachine.needsSetup { machineSection }
                cacheSection
                if !store.activity.isEmpty { activitySection }
            }
            .overlay(alignment: .top) { Divider().offset(y: -Tokens.Spacing.sm) }
            bottomActions
        }
        .rigMachineConfirmation(store.rigControls)
    }

    private func header(_ running: [WorkloadItem]) -> some View {
        PanelHeader(
            indicator: store.desktopIndicator,
            levels: MenuBarLevels(capacity: store.hvfMachine.drivesHeader ? store.hvfMachine.capacity : nil),
            title: computeAvailable ? (running.isEmpty ? "Nothing running" : "\(running.count) running") : healthLabel,
            state: computeAvailable ? healthLabel : nil,
            help: "Runners that are idle count as running: whether a runner has a job is not known here."
        ) {
            PanelIconButton(title: "Settings", symbol: "gearshape") { openAndSet { store.activeTab = .settings } }
            overflowMenu
        }
    }

    private var overflowMenu: some View {
        Menu {
            if store.hvfMachine.drivesHeader {
                if store.hvfMachine.needsSetup {
                    Button("Set up Micropod engine…", systemImage: "wrench.and.screwdriver") {
                        openAndSet { store.activeTab = .machines }
                    }
                } else {
                    // Like the machine card's buttons, each asks first and
                    // names the containers it interrupts (RigControls).
                    if store.hvfMachine.canStart {
                        Button("Start machine…", systemImage: "play.circle") {
                            Task { await store.rigControls.requestMachine(.start) }
                        }
                    }
                    if store.hvfMachine.canRestart {
                        Button("Restart machine…", systemImage: "arrow.clockwise") {
                            Task { await store.rigControls.requestMachine(.restart) }
                        }
                    }
                    if store.hvfMachine.canStop {
                        Button("Stop machine…", systemImage: "stop.circle", role: .destructive) {
                            Task { await store.rigControls.requestMachine(.stop) }
                        }
                    }
                    if store.hvfMachine.canApplyUpdate {
                        Button("Apply machine update", systemImage: "arrow.down.circle") {
                            Task { await store.hvfMachine.applyUpdate() }
                        }
                    }
                }
                Button("Refresh machine status", systemImage: "arrow.triangle.2.circlepath") {
                    Task { await store.hvfMachine.refresh() }
                }
            } else if store.isRuntimeRunning {
                Button("Stop runtime…", systemImage: "stop.circle", role: .destructive) { requestRuntimeStop() }
                    .disabled(runtimeTransitioning)
            } else if store.clientAvailable {
                Button("Start runtime", systemImage: "play.circle") { Task { await store.startRuntime() } }
                    .disabled(runtimeTransitioning)
            } else {
                Link("Get Apple container…", destination: ContainerExecutableLocator.installerURL)
                Button("Retry runtime detection", systemImage: "arrow.clockwise") {
                    Task { await store.refreshSystemStatus(force: true) }
                }
            }
            Divider()
            Button("Pull image…", systemImage: "arrow.down.to.line") {
                openAndSet {
                    store.activeTab = .images
                    store.pendingPullSheet = true
                }
            }
            Button("Command palette…", systemImage: "command") {
                openAndSet { store.showCommandPalette = true }
            }
            Divider()
            if let version = UpdateController.shared.stagedVersion {
                Button("Install update \(version)", systemImage: "arrow.down.circle") {
                    Task { await UpdateController.shared.applyStagedUpdate() }
                }
                .disabled(!UpdateController.shared.restartGuard.isAvailable)
            } else {
                Button("Check for updates…", systemImage: "arrow.triangle.2.circlepath") {
                    UpdateController.shared.checkForUpdates()
                }
                .disabled(!UpdateController.shared.canCheckForUpdates)
            }
            Button("Quit Micropod", systemImage: "power") { NSApp.terminate(nil) }
        } label: {
            Image(systemName: "ellipsis")
                .frame(width: 28, height: 28)
                .contentShape(Rectangle())
        }
        .menuStyle(.borderlessButton)
        .menuIndicator(.hidden)
        .fixedSize()
        .subtleHoverSurface(cornerRadius: Tokens.Radius.sm)
        .help("Runtime and more actions")
        .accessibilityLabel("Runtime and more actions")
    }

    private var computeAvailable: Bool {
        if store.hvfMachine.drivesHeader {
            return store.hvfMachine.phase == .running || store.isRuntimeRunning
        }
        return store.isRuntimeRunning
    }

    /// The machine's own readings, or what the running guests report where
    /// there is no machine to measure against.
    @ViewBuilder private func meters(_ running: [WorkloadItem]) -> some View {
        let capacity =
            store.hvfMachine.drivesHeader && store.hvfMachine.phase == .running ? store.hvfMachine.capacity : nil
        let readings = PanelReading.machine(capacity)
        if !readings.isEmpty {
            PanelMeters(readings: readings)
        } else if !running.isEmpty {
            let metrics = MenuBarGuestMetrics(workloads: running, available: computeAvailable)
            PanelMeters(readings: [
                PanelReading(title: "CPU", share: nil, value: "\(metrics.cpuText) cores", detail: metrics.detail),
                PanelReading(title: "Memory", share: nil, value: metrics.memoryText, detail: metrics.detail),
            ])
            .help(metrics.detail)
        }
    }

    private static func item(_ workload: WorkloadItem) -> PanelWorkload {
        let stale = workload.metricsAreStale(at: Date())
        return PanelWorkload(
            id: workload.id, name: workload.name, icon: workload.kind == .container ? "container" : "microvm",
            cores: stale ? nil : workload.cpuCores, memoryBytes: stale ? nil : workload.memoryBytes,
            help: "\(workload.kindLabel) · \(workload.engineLabel)\n\(workload.image)")
    }

    private func actions(_ workload: WorkloadItem?) -> [PanelRowAction] {
        guard let workload else { return [] }
        var actions = [
            PanelRowAction(id: "copy", title: "Copy name", symbol: "doc.on.doc") {
                store.rigControls.copy(workload.name)
            }
        ]
        if case .container(let id) = workload.route {
            actions.append(
                PanelRowAction(id: "stop", title: "Stop", symbol: "stop.fill", confirms: true) {
                    Task { await store.stopContainer(id) }
                })
        }
        return actions
    }

    private var machineSection: some View {
        PanelDisclosure(
            section: .machine, title: "Machine", icon: "microvm",
            summary: store.hvfMachine.updatePending
                ? "Update ready" : store.hvfMachine.phase == .running ? "Running" : store.hvfMachine.headline,
            open: $section
        ) { MachineStatusCard(model: store.hvfMachine, controls: store.rigControls).padding(.leading, -22) }
    }

    private var cacheSection: some View {
        let summary = MenuBarCacheSummary(cache: store.cacheStore, ci: store.ciCacheStore, now: Date())
        let measured =
            store.hvfCache.isAvailable || store.cacheStore.snapshot != nil || store.ciCacheStore.inventory != nil
            || store.ciCacheStore.inventoryError != nil || store.ciCacheStore.telemetry != nil
        return PanelDisclosure(
            section: .caches, title: "Caches", icon: "cache", summary: cacheLine(summary, measured: measured),
            warning: measured && summary.hasWarning, open: $section
        ) {
            if measured {
                MenuBarCacheView(cache: store.cacheStore, ci: store.ciCacheStore, hvfCache: store.hvfCache)
            } else {
                Text("Nothing has been measured yet.").font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.secondary)
            }
            HStack(spacing: Tokens.Spacing.md) {
                PanelTextButton("Manage caches") { openAndSet { store.activeTab = .cache } }
                PanelTextButton("Measure again") { cacheObservation.refreshNow() }
                    .disabled(
                        store.cacheStore.isRefreshing || store.ciCacheStore.isRefreshing || store.hvfCache.isRefreshing)
            }
            .padding(.top, 2)
        }
    }

    private func cacheLine(_ summary: MenuBarCacheSummary, measured: Bool) -> String {
        guard measured else { return "Not measured" }
        if store.hvfCache.isAvailable { return ByteFormat.string(store.hvfCache.totalBytes) }
        if let volumes = store.ciCacheStore.inventory?.volumes.count {
            return "\(volumes) volume\(volumes == 1 ? "" : "s")"
        }
        return store.ciCacheStore.inventoryError == nil ? summary.build : "Unavailable"
    }

    private var activitySection: some View {
        let entries = store.recentActivity(limit: 4)
        return PanelDisclosure(
            section: .activity, title: "Activity", icon: "activity",
            summary: entries.first?.timestamp.formatted(.relative(presentation: .named)) ?? "",
            warning: entries.contains { $0.level == .error }, open: $section
        ) {
            ForEach(entries) { entry in
                RigActivityLine(
                    entry: RigActivity(
                        at: entry.timestamp, level: entry.level, category: entry.category, message: entry.message))
            }
        }
    }

    /// Start where nothing can run yet, else Run; and the app.
    private var bottomActions: some View {
        let machine = store.hvfMachine
        return HStack(spacing: Tokens.Spacing.sm) {
            if machine.drivesHeader, machine.canStart, !machine.needsSetup {
                Button {
                    Task { await store.rigControls.requestMachine(.start) }
                } label: {
                    Text("Start…").frame(maxWidth: .infinity)
                }
                .buttonStyle(.pod).disabled(store.rigControls.busy).accessibilityLabel("Start the machine")
            } else {
                Button {
                    openAndSet {
                        store.activeTab = .workloads
                        store.pendingRunSheet = true
                    }
                } label: {
                    Text("Run…").frame(maxWidth: .infinity)
                }
                .buttonStyle(.pod).accessibilityLabel("Run a container")
            }
            Button {
                openAndSet {}
            } label: {
                Text("Open Micropod").frame(maxWidth: .infinity)
            }
            .buttonStyle(.bordered)
        }
        .controlSize(.regular)
    }

    private var runningWorkloads: [WorkloadItem] {
        store.workloadItems.filter(\.isRunning).sorted {
            let lhs = $0.cpuCores ?? -1, rhs = $1.cpuCores ?? -1
            return lhs == rhs ? $0.name.localizedStandardCompare($1.name) == .orderedAscending : lhs > rhs
        }
    }
    private var runtimeTransitioning: Bool {
        store.hvfMachine.drivesHeader
            ? (store.hvfMachine.transitioning || store.hvfMachine.updating)
            : store.runtimeOperationInProgress
    }
    private var healthLabel: String {
        // With hvf the default runtime, the header is the machine's.
        if store.hvfMachine.drivesHeader { return store.hvfMachine.headline }
        if !store.clientAvailable { return "Runtime unavailable" }
        if store.isStoppingRuntime { return "Stopping runtime…" }
        if store.isHealingRuntime { return "Recovering runtime…" }
        if store.isStartingRuntime || store.isRestartingRuntime { return "Starting runtime…" }
        if store.isInstallingKernel { return "Installing Linux kernel…" }
        if store.runtimeHealth == .wedged { return "Runtime unresponsive" }
        if !store.isRuntimeRunning { return "Runtime stopped" }
        if agentsDegraded { return "Runtime running · helper unavailable" }
        return store.runtimeHealth == .healthy ? "Runtime healthy" : "Runtime running · checking health"
    }
    private var agentsDegraded: Bool {
        store.agentStatuses.contains { $0.state == .retryPending || $0.state == .missing }
    }
    private func requestRuntimeStop() {
        if store.runtimeStopAffectedCount == 0 { Task { await store.stopRuntime() } } else { confirmRuntimeStop = true }
    }
    private func openAndSet(_ configure: () -> Void) {
        configure()
        dismiss()
        MainWindowPresenter.shared.show { openWindow(id: MainWindowPresenter.sceneID) }
    }
}

/// Missing/stale samples remain unavailable. Partial guest totals are lower
/// bounds; these values never claim to include host/runtime memory overhead.
struct MenuBarGuestMetrics {
    let cpuText: String
    let memoryText: String
    let detail: String

    init(workloads: [WorkloadItem], available: Bool = true, at date: Date = Date()) {
        let running = workloads.filter(\.isRunning)
        let fresh = available ? running.filter { !$0.metricsAreStale(at: date) } : []
        let cpu = fresh.compactMap(\.cpuCores).filter { $0.isFinite && $0 >= 0 }
        let memory = fresh.compactMap(\.memoryBytes)
        cpuText =
            cpu.isEmpty ? "—" : "\(cpu.count < running.count ? "≥ " : "")\(String(format: "%.2f", cpu.reduce(0, +)))"
        let memorySum = memory.reduce(UInt64(0)) { sum, value in
            let result = sum.addingReportingOverflow(value)
            return result.overflow ? UInt64.max : result.partialValue
        }
        memoryText = memory.isEmpty ? "—" : "\(memory.count < running.count ? "≥ " : "")\(ByteFormat.string(memorySum))"
        let sampled = fresh.count { $0.cpuCores != nil && $0.memoryBytes != nil }
        if !available {
            detail = "Guest measurements unavailable"
        } else if cpu.isEmpty && memory.isEmpty {
            detail = "Waiting for guest measurements"
        } else if sampled < running.count {
            detail = "\(sampled) of \(running.count) sampled · totals are lower bounds"
        } else {
            detail = "Guest usage · host overhead excluded"
        }
    }
}
