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
            header
            if store.hvfMachine.isShown { MachineStatusCard(model: store.hvfMachine, controls: store.rigControls) }
            resourceSummary(running)
            workloadSection(running)
            cacheSection
            if !store.activity.isEmpty { activitySection }
            bottomActions
        }
        .rigMachineConfirmation(store.rigControls)
    }

    private var header: some View {
        HStack(spacing: Tokens.Spacing.md) {
            BrandMark(size: 32)
            VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                Text("Micropod")
                    .font(.system(size: 16, weight: .semibold))
                    .foregroundStyle(Tokens.Palette.primary)
                HStack(spacing: Tokens.Spacing.xs) {
                    StatusDot(color: healthColor, size: 6, active: runtimeTransitioning)
                    Text(healthLabel)
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.secondary)
                        .lineLimit(1)
                }
                .accessibilityElement(children: .combine)
            }
            Spacer(minLength: Tokens.Spacing.xs)
            Button {
                openAndSet { store.activeTab = .settings }
            } label: {
                WorkspaceIcon(name: "settings", size: 18, fallback: "gearshape")
                    .frame(width: 28, height: 28)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .foregroundStyle(Tokens.Palette.secondary)
            .subtleHoverSurface(cornerRadius: Tokens.Radius.sm)
            .help("Micropod settings")
            .accessibilityLabel("Open Micropod settings")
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

    private func resourceSummary(_ runningWorkloads: [WorkloadItem]) -> some View {
        let metrics = MenuBarGuestMetrics(workloads: runningWorkloads, available: computeAvailable)
        return card {
            VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
                HStack(spacing: Tokens.Spacing.md) {
                    metric(
                        "\(runningWorkloads.count)",
                        label: computeAvailable ? "Running compute" : "Last seen compute")
                    metric(metrics.cpuText, label: "CPU · cores")
                    metric(metrics.memoryText, label: "Guest memory")
                }
                // Runtime state and resource samples describe compute, not
                // runner job activity. Without a fresh, identity-bound job
                // observation we cannot label a running runner busy or idle.
                HStack(spacing: Tokens.Spacing.sm) {
                    Text("Active jobs: Unknown").fixedSize()
                    Text(metrics.detail)
                        .lineLimit(1)
                        .foregroundStyle(Tokens.Palette.tertiary)
                }
                .font(Tokens.Typography.micro)
                .foregroundStyle(Tokens.Palette.secondary)
                .accessibilityElement(children: .combine)
                .help("Job activity is unavailable. Running compute includes idle runners. \(metrics.detail).")
            }
        }
    }

    private func metric(_ value: String, label: String) -> some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
            Text(value)
                .font(Tokens.Typography.metric)
                .foregroundStyle(Tokens.Palette.primary)
                .lineLimit(1)
                .minimumScaleFactor(0.75)
            Text(label)
                .font(Tokens.Typography.micro)
                .foregroundStyle(Tokens.Palette.secondary)
                .lineLimit(1)
        }
        .frame(minWidth: 0, maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(label): \(value)")
    }

    private func workloadSection(_ runningWorkloads: [WorkloadItem]) -> some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
            sectionHeading("Running compute", icon: "workloads") {
                Button("View all") { openAndSet { store.activeTab = .workloads } }
                    .buttonStyle(.plain)
                    .foregroundStyle(Tokens.Palette.accentText)
                    .help("Open all containers and microVMs")
                    .accessibilityLabel("View all containers and microVMs")
            }
            card {
                if runningWorkloads.isEmpty {
                    HStack(spacing: Tokens.Spacing.sm) {
                        WorkspaceIcon(name: "workloads", size: 18, fallback: "square.stack.3d.up")
                        Text(
                            computeAvailable
                                ? "No workloads running"
                                : (store.hvfMachine.drivesHeader
                                    ? "Start the machine to run workloads" : "Start the runtime to run workloads")
                        )
                        .lineLimit(2)
                    }
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.secondary)
                    .padding(.vertical, Tokens.Spacing.sm)
                } else {
                    VStack(spacing: 0) {
                        ForEach(Array(runningWorkloads.prefix(3).enumerated()), id: \.element.id) { index, item in
                            if index > 0 { Divider() }
                            workloadShortcut(item)
                        }
                        if runningWorkloads.count > 3 {
                            Text("+\(runningWorkloads.count - 3) more running · View all to inspect")
                                .font(Tokens.Typography.micro)
                                .foregroundStyle(Tokens.Palette.tertiary)
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .padding(.top, Tokens.Spacing.xs)
                        }
                    }
                }
            }
        }
    }

    private func workloadShortcut(_ item: WorkloadItem) -> some View {
        Button {
            openAndSet { store.openWorkload(item) }
        } label: {
            HStack(spacing: Tokens.Spacing.sm) {
                WorkspaceIconTile(
                    name: item.kind == .container ? "container" : "microvm", size: 28, iconSize: 16,
                    color: Tokens.Palette.accentText, fallback: item.kind.symbol
                )
                VStack(alignment: .leading, spacing: 2) {
                    Text(item.name)
                        .font(.system(size: 12, weight: .medium))
                        .foregroundStyle(Tokens.Palette.primary)
                        .lineLimit(1)
                        .truncationMode(.middle)
                    Text("\(item.kindLabel) · \(item.engineLabel)")
                        .font(Tokens.Typography.micro)
                        .foregroundStyle(Tokens.Palette.tertiary)
                        .lineLimit(1)
                }
                Spacer(minLength: Tokens.Spacing.xs)
                VStack(alignment: .trailing, spacing: 2) {
                    Text(
                        item.metricsAreStale(at: Date())
                            ? "— cores" : item.cpuCores.map { String(format: "%.2f cores", $0) } ?? "— cores")
                    Text(item.metricsAreStale(at: Date()) ? "—" : item.memoryBytes.map(ByteFormat.string) ?? "—")
                }
                .font(Tokens.Typography.micro.monospacedDigit())
                .foregroundStyle(Tokens.Palette.secondary)
                .fixedSize(horizontal: true, vertical: false)
                Image(systemName: "chevron.right")
                    .font(.system(size: 9, weight: .medium))
                    .foregroundStyle(Tokens.Palette.tertiary)
            }
            .frame(height: Tokens.Layout.tableRow)
            .contentShape(Rectangle())
            .subtleHoverSurface(cornerRadius: Tokens.Radius.sm)
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Open \(item.name), \(item.kindLabel), \(item.state)")
        .help("Inspect \(item.name)")
    }

    private var cacheSection: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
            sectionHeading("Cache", icon: "cache") {
                HStack(spacing: Tokens.Spacing.sm) {
                    Button {
                        cacheObservation.refreshNow()
                    } label: {
                        Image(systemName: "arrow.clockwise")
                    }
                    .buttonStyle(.plain)
                    .foregroundStyle(Tokens.Palette.secondary)
                    .disabled(
                        store.cacheStore.isRefreshing || store.ciCacheStore.isRefreshing || store.hvfCache.isRefreshing
                    )
                    .help("Refresh cache observations")
                    .accessibilityLabel("Refresh cache observations")
                    Button("Manage") { openAndSet { store.activeTab = .cache } }
                        .buttonStyle(.plain)
                        .foregroundStyle(Tokens.Palette.accentText)
                        .accessibilityLabel("Open cache management")
                }
            }
            card {
                MenuBarCacheView(cache: store.cacheStore, ci: store.ciCacheStore, hvfCache: store.hvfCache)
            }
        }
    }

    private var activitySection: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
            Text("Recent activity")
                .font(Tokens.Typography.metadata.weight(.semibold))
                .foregroundStyle(Tokens.Palette.secondary)
            ForEach(store.recentActivity(limit: 2)) { entry in
                HStack(spacing: Tokens.Spacing.sm) {
                    Image(systemName: activityIcon(entry))
                        .font(Tokens.Typography.micro)
                        .foregroundStyle(entry.level == .error ? Tokens.Palette.danger : Tokens.Palette.tertiary)
                        .frame(width: 12)
                    Text(entry.message)
                        .lineLimit(1)
                        .truncationMode(.tail)
                    Spacer(minLength: Tokens.Spacing.xs)
                    Text(entry.timestamp.formatted(.relative(presentation: .named)))
                        .foregroundStyle(Tokens.Palette.tertiary)
                        .fixedSize(horizontal: true, vertical: false)
                }
                .font(Tokens.Typography.micro)
                .foregroundStyle(Tokens.Palette.secondary)
                .help(entry.message)
                .accessibilityElement(children: .combine)
            }
        }
    }

    private var bottomActions: some View {
        HStack(spacing: Tokens.Spacing.sm) {
            Button {
                openAndSet {
                    store.activeTab = .workloads
                    store.pendingRunSheet = true
                }
            } label: {
                HStack(spacing: Tokens.Spacing.xs) {
                    WorkspaceIcon(name: "play", size: 14, fallback: "play")
                    Text("Run…")
                }
                .frame(maxWidth: .infinity)
            }
            .buttonStyle(.borderedProminent)
            .tint(Tokens.Palette.action)
            .accessibilityLabel("Run a container")
            Button {
                openAndSet {}
            } label: {
                HStack(spacing: Tokens.Spacing.xs) {
                    WorkspaceIcon(name: "external-link", size: 14, fallback: "arrow.up.right.square")
                    Text("Open Micropod")
                }
                .frame(maxWidth: .infinity)
            }
            .buttonStyle(.bordered)
        }
        .controlSize(.regular)
    }

    private func card<Content: View>(@ViewBuilder _ content: () -> Content) -> some View {
        content()
            .padding(.horizontal, Tokens.Spacing.md)
            .padding(.vertical, Tokens.Spacing.sm)
            .frame(maxWidth: .infinity, alignment: .leading)
            .cardSurface(cornerRadius: Tokens.Radius.lg, fillOpacity: 1)
    }

    private func sectionHeading<Action: View>(_ title: String, icon: String, @ViewBuilder action: () -> Action)
        -> some View
    {
        HStack(spacing: Tokens.Spacing.xs) {
            WorkspaceIcon(name: icon, size: 14, fallback: "square.stack.3d.up")
                .foregroundStyle(Tokens.Palette.secondary)
            Text(title)
                .fontWeight(.semibold)
                .foregroundStyle(Tokens.Palette.secondary)
            Spacer(minLength: Tokens.Spacing.xs)
            action()
        }
        .font(Tokens.Typography.metadata)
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
    private var healthColor: Color {
        if store.hvfMachine.drivesHeader { return store.hvfMachine.color }
        if !store.clientAvailable { return Tokens.Palette.danger }
        if runtimeTransitioning || store.runtimeHealth == .wedged || agentsDegraded { return Tokens.Palette.warning }
        return store.isRuntimeRunning && store.runtimeHealth == .healthy
            ? Tokens.Palette.success : Tokens.Palette.tertiary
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
    private func activityIcon(_ entry: ActivityEntry) -> String {
        switch entry.level {
        case .success: "checkmark.circle"
        case .error: "exclamationmark.circle"
        case .info: "clock"
        }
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
