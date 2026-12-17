import MicropodCore
import SwiftUI

/// Main window shell: an adaptive sidebar that goes full → icon rail →
/// collapsed as the window narrows (HIG Finder-style rail), with the runtime
/// status always reachable. Custom HStack shell (not NavigationSplitView) so
/// the inner tab splits never fight the app sidebar for space.
struct MainPanelView: View {
    @Bindable var store: AppStore

    // Width thresholds (pt): above 1040 = full labelled sidebar;
    // 640–1040 = icon-only rail; below 640 = no sidebar (toolbar dot).
    // The full sidebar is expensive (200 pt) — keep it until the window is
    // genuinely wide so two-column tabs always have room.
    private let fullThreshold: CGFloat = 1040
    private let railThreshold: CGFloat = 640

    @State private var lastKnownWidth: CGFloat?
    @State private var resourcesExpanded = false
    @State private var projectsExpanded = true
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        GeometryReader { geo in
            let width = geo.size.width
            HStack(spacing: 0) {
                if width >= railThreshold {
                    if width >= fullThreshold {
                        fullSidebar
                    } else {
                        iconRail
                    }
                    Divider()
                }
                content
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
                    .safeAreaInset(edge: .bottom, spacing: 0) {
                        if !store.operations.isEmpty {
                            OperationsDrawerView(store: store, maximumListHeight: min(150, geo.size.height * 0.24))
                        }
                    }
                    .navigationTitle(AppInstance.windowTitle)
                    .toolbar {
                        if width < railThreshold {
                            ToolbarItem(placement: .navigation) {
                                StatusDot(color: statusColor, size: 8, active: statusTransitioning)
                                    .help(statusText)
                                    .accessibilityLabel(statusText)
                            }
                        }
                        ToolbarItem(placement: .primaryAction) {
                            Button {
                                store.showCommandPalette = true
                            } label: {
                                HStack(spacing: Tokens.Spacing.sm) {
                                    Image(systemName: "magnifyingglass")
                                    Text(width < 900 ? "Search" : "Search or run a command")
                                    Text("⌘K").foregroundStyle(Tokens.Palette.tertiary)
                                }
                                .font(Tokens.Typography.body)
                            }
                            .keyboardShortcut("k", modifiers: .command)
                            .help("Command Palette (⌘K)")
                        }
                    }
            }
            .background(Tokens.Palette.canvas)
            .tint(Tokens.Palette.accent)
            .onAppear { lastKnownWidth = width }
        }
        .task { store.bootstrap() }
        .onOpenURL { url in
            handleDeepLink(url)
        }
        .onChange(of: store.activeTab) { _, tab in
            UserDefaults.standard.set(tab.rawValue, forKey: UserDefaultsKeys.lastTab)
        }
        .safeAreaInset(edge: .top, spacing: 0) {
            VStack(spacing: 0) {
                if store.appleRuntimeEnabled,
                    store.runtimeDependencyStatus.state == .missingCLI
                        || store.runtimeDependencyStatus.state == .unsupportedHost
                {
                    RuntimeDependencyActions(store: store)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(Tokens.Spacing.md)
                        .background(Tokens.Palette.elevated)
                    Divider()
                }
                // A rig monitor applies and rolls back no machine update
                // (AppRole): the Rig tab shows a staged one.
                UpdateBanner(
                    updates: UpdateController.shared, machine: store.role.managesDesktop ? store.hvfMachine : nil
                )
                .padding(.horizontal, Tokens.Spacing.md)
                .padding(.top, Tokens.Spacing.sm)
                if let error = store.lastRefreshError {
                    ErrorBanner(message: error) { store.lastRefreshError = nil }
                        .padding(.horizontal, Tokens.Spacing.md)
                        .padding(.top, Tokens.Spacing.sm)
                        .transition(
                            reduceMotion ? .opacity : .move(edge: .top).combined(with: .opacity))
                }
            }
        }
        .overlay {
            if store.showCommandPalette {
                CommandPaletteView(store: store)
                    .transition(reduceMotion ? .opacity : .scale(scale: 0.98).combined(with: .opacity))
            }
        }
        .animation(reduceMotion ? nil : .easeOut(duration: 0.15), value: store.showCommandPalette)
        .confirmationDialog(
            "Stop the runtime?", isPresented: $store.runtimeStopConfirmationRequested, titleVisibility: .visible
        ) {
            Button("Stop runtime", role: .destructive) { Task { await store.stopRuntime() } }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text(
                "This interrupts \(store.runtimeStopAffectedCount) running workloads managed by the Apple runtime. You can start the runtime again from Micropod."
            )
        }
    }

    // MARK: - Full sidebar

    private var fullSidebar: some View {
        List(selection: $store.activeTab) {
            Section {
                HStack(spacing: Tokens.Spacing.sm) {
                    BrandMark(size: 28)
                    VStack(alignment: .leading, spacing: 2) {
                        Text("Micropod")
                            .font(.system(size: 15, weight: .semibold))
                            .foregroundStyle(Tokens.Palette.primary)
                        Text(store.hvfMachine.drivesHeader ? "HVF workspace" : "Local workspace")
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                    }
                }
                .padding(.vertical, Tokens.Spacing.sm)
                .listRowSeparator(.hidden)
            }
            Section("Workspace") {
                if store.showsRigPanel { tabRow(.rig) }
                tabRow(.recommendations)
                tabRow(.dashboard)
                tabRow(.workloads)
                tabRow(.machines)
                tabRow(.images)
                tabRow(.cache)
                tabRow(.storage)
                tabRow(.build)
            }
            Section {
                DisclosureGroup("Resources", isExpanded: $resourcesExpanded) {
                    tabRow(.containers)
                    tabRow(.volumes)
                    tabRow(.networks)
                    tabRow(.registries)
                }
                DisclosureGroup("Projects", isExpanded: $projectsExpanded) {
                    tabRow(.compose)
                    tabRow(.environments)
                }
            }
            Section("System") {
                tabRow(.settings)
            }
        }
        .listStyle(.sidebar)
        .scrollContentBackground(.hidden)
        .background(Tokens.Palette.sidebar)
        .frame(minWidth: 192, idealWidth: Tokens.Layout.sidebar)
        .safeAreaInset(edge: .bottom) {
            runtimeStatusCard
        }
        // Cap the whole column (inset included): otherwise the HStack hands
        // the sidebar half the window whenever a tab's content is narrow.
        .frame(maxWidth: 220)
        .onAppear { revealSelection(store.activeTab) }
        .onChange(of: store.activeTab) { _, tab in revealSelection(tab) }
    }

    private func tabRow(_ tab: AppStore.ActiveTab) -> some View {
        let selected = store.activeTab == tab
        return Label {
            Text(tab.title)
                .font(Tokens.Typography.body.weight(selected ? .semibold : .regular))
                .foregroundStyle(selected ? Tokens.Palette.accentText : Tokens.Palette.primary)
        } icon: {
            WorkspaceIcon(name: pictogram(for: tab), size: 18, fallback: tab.icon)
                .foregroundStyle(selected ? Tokens.Palette.accentText : Tokens.Palette.secondary)
        }
        .badge(count(for: tab).flatMap { $0 > 0 ? Text("\($0)") : nil })
        .tag(tab)
    }

    // MARK: - Icon rail

    /// Compact icon-only navigation (Finder-style rail) for medium windows.
    private var iconRail: some View {
        VStack(spacing: Tokens.Spacing.xs) {
            ScrollView(.vertical) {
                VStack(spacing: Tokens.Spacing.xs) {
                    ForEach(AppStore.ActiveTab.allCases.filter { $0 != .rig || store.showsRigPanel }) { tab in
                        let isSelected = store.activeTab == tab
                        Button {
                            store.activeTab = tab
                        } label: {
                            WorkspaceIcon(name: pictogram(for: tab), size: 18, fallback: tab.icon)
                                .frame(width: 36, height: 32)
                                .contentShape(Rectangle())
                                .overlay(alignment: .topTrailing) {
                                    if let count = count(for: tab), count > 0 {
                                        Text("\(count)")
                                            .font(.system(size: 8, weight: .semibold).monospacedDigit())
                                            .foregroundStyle(.white)
                                            .padding(.horizontal, Tokens.Spacing.xs)
                                            .padding(.vertical, 1)
                                            .background(Tokens.Palette.action, in: Capsule())
                                            .contentTransition(.numericText())
                                            .animation(reduceMotion ? nil : .snappy(duration: 0.25), value: count)
                                            .offset(x: -1, y: -1)
                                    }
                                }
                        }
                        .buttonStyle(.plain)
                        .help(tab.title)
                        .accessibilityLabel(tab.title)
                        .foregroundStyle(isSelected ? Tokens.Palette.accentText : Tokens.Palette.secondary)
                        .background(
                            isSelected ? Tokens.Palette.selection : Color.clear,
                            in: RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous))
                    }
                }
            }
            .scrollIndicators(.hidden)
            // Runtime status stays one glance away in rail mode.
            Button {
                if store.role.isRigMonitor {
                    // A rig monitor's status is the rig's: its tab, where a
                    // start asks first (RigControls).
                    store.activeTab = .rig
                } else if store.hvfMachine.drivesHeader {
                    if store.hvfMachine.canStart {
                        Task { await store.hvfMachine.perform(.start) }
                    } else {
                        store.activeTab = .machines
                    }
                } else if store.isRuntimeRunning {
                    store.activeTab = .settings
                } else if store.clientAvailable {
                    Task { await store.startRuntime() }
                }
            } label: {
                StatusDot(color: statusColor, size: 10, active: statusTransitioning)
                    .padding(Tokens.Spacing.sm)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .subtleHoverSurface(cornerRadius: Tokens.Radius.sm)
            .help(railStatusHelp)
            .accessibilityLabel(statusText)
        }
        .padding(.vertical, Tokens.Spacing.sm)
        .frame(width: 52)
        .background(Tokens.Palette.sidebar)
    }

    // MARK: - Content

    @ViewBuilder
    private var content: some View {
        switch store.activeTab {
        case .dashboard: DashboardView(store: store)
        case .workloads: WorkloadsView(store: store)
        case .rig: RigView(store: store)
        case .recommendations: AccelerateView(store: store)
        case .cache: CacheView(store: store)
        case .containers: ContainersView(store: store)
        case .machines: MachinesView(store: store)
        case .images: ImagesView(store: store)
        case .volumes: VolumesView(store: store)
        case .networks: NetworksView(store: store)
        case .registries: RegistriesView(store: store)
        case .build: BuildView(store: store)
        case .compose: ComposeView(store: store)
        case .environments: EnvironmentsView(store: store)
        case .storage: StorageView(store: store)
        case .settings: SettingsView(store: store)
        }
    }

    // MARK: - Runtime status

    /// A rig monitor's card is the rig's: its state and the containers on
    /// the machine, opening the Rig tab (it has no Apple runtime to start).
    @ViewBuilder private var runtimeStatusCard: some View {
        if store.role.isRigMonitor {
            rigStatusCard
        } else {
            desktopStatusCard
        }
    }

    private var rigStatusCard: some View {
        let health = store.rig.health(machine: store.hvfMachine)
        let count = store.rig.runningCount(machine: store.hvfMachine)
        return Button {
            store.activeTab = .rig
        } label: {
            VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                HStack(spacing: Tokens.Spacing.sm) {
                    Image(systemName: health.indicator.symbol)
                        .font(.system(size: 8, weight: .bold))
                        .foregroundStyle(health.indicator.color)
                    Text("Rig \(health.indicator.title)")
                        .font(Tokens.Typography.metadata.weight(.medium))
                        .foregroundStyle(Tokens.Palette.primary)
                        .lineLimit(1)
                    Spacer(minLength: Tokens.Spacing.xs)
                }
                Text(count.map { "\($0) running · HVF machine" } ?? "HVF machine")
                    .font(Tokens.Typography.micro.monospacedDigit())
                    .foregroundStyle(Tokens.Palette.secondary)
                    .contentTransition(.numericText())
                    .animation(reduceMotion ? nil : .snappy(duration: 0.25), value: count)
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .help(health.reasons.joined(separator: "\n"))
        .padding(Tokens.Spacing.md)
        .cardSurface(cornerRadius: Tokens.Radius.md, fillOpacity: 1)
        .padding(Tokens.Spacing.sm)
    }

    private var desktopStatusCard: some View {
        let hvfDriven = store.hvfMachine.drivesHeader
        let running =
            hvfDriven
            ? Int(store.hvfMachine.status?.containersRunning ?? Int32(store.workloadItems.count(where: \.isRunning)))
            : store.workloadItems.count(where: \.isRunning)
        let available =
            hvfDriven ? store.hvfMachine.phase == .running : (store.clientAvailable && store.isRuntimeRunning)
        return VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
            HStack(spacing: Tokens.Spacing.sm) {
                StatusDot(color: statusColor, size: 8, active: statusTransitioning)
                Text(statusText)
                    .font(Tokens.Typography.metadata.weight(.medium))
                    .foregroundStyle(Tokens.Palette.primary)
                    .lineLimit(1)
                Spacer(minLength: Tokens.Spacing.xs)
                if hvfDriven {
                    if store.hvfMachine.canStart {
                        Button {
                            Task { await store.hvfMachine.perform(.start) }
                        } label: {
                            Image(systemName: "play.fill").font(.system(size: 9))
                        }
                        .buttonStyle(.borderless)
                        .accessibilityLabel("Start HVF machine")
                    }
                } else if !store.isRuntimeRunning && store.clientAvailable {
                    Button {
                        Task { await store.startRuntime() }
                    } label: {
                        Image(systemName: "play.fill").font(.system(size: 9))
                    }
                    .buttonStyle(.borderless)
                    .disabled(store.isStartingRuntime)
                    .accessibilityLabel("Start runtime")
                }
            }
            Text(
                hvfDriven
                    ? (available
                        ? "\(running) running · HVF"
                        : "HVF engine · \(store.hvfMachine.phase == .notInstalled ? "Setup needed" : "Offline")")
                    : (available ? "\(running) running · Local" : "\(running) last seen running")
            )
            .font(Tokens.Typography.micro.monospacedDigit())
            .foregroundStyle(Tokens.Palette.secondary)
            .contentTransition(.numericText())
            .animation(reduceMotion ? nil : .snappy(duration: 0.25), value: running)
        }
        .padding(Tokens.Spacing.md)
        .cardSurface(cornerRadius: Tokens.Radius.md, fillOpacity: 1)
        .padding(Tokens.Spacing.sm)
    }

    private var statusText: String {
        if store.hvfMachine.drivesHeader { return store.hvfMachine.headline }
        return store.runtimeDependencyStatus.state.title
    }

    private var statusColor: Color {
        if store.hvfMachine.drivesHeader { return store.hvfMachine.color }
        if !store.clientAvailable { return Tokens.Palette.danger }
        if store.isStartingRuntime || store.runtimeHealth == .wedged { return Tokens.Palette.warning }
        if store.isRuntimeRunning { return Tokens.Palette.success }
        return Tokens.Palette.tertiary
    }

    private var statusTransitioning: Bool {
        if store.hvfMachine.drivesHeader {
            return store.hvfMachine.transitioning || store.hvfMachine.updating
        }
        return store.isStartingRuntime || store.isRestartingRuntime || store.isHealingRuntime
    }

    private var railStatusHelp: String {
        if store.role.isRigMonitor { return "Rig details" }
        if store.hvfMachine.drivesHeader {
            return store.hvfMachine.canStart ? "Start HVF machine" : "HVF machine details"
        }
        return store.isRuntimeRunning ? "Runtime settings" : "Start runtime"
    }

    /// Live counts per tab (HIG: badges communicate state at a glance).
    private func count(for tab: AppStore.ActiveTab) -> Int? {
        switch tab {
        case .workloads: store.workloadItems.count
        case .rig: store.rig.runningCount(machine: store.hvfMachine)
        case .recommendations: store.rig.openRecommendationCount
        case .containers: store.containers.count
        case .machines: store.machines.filter(\.isRunning).count
        case .images: store.images.count
        case .volumes: store.volumes.count
        case .networks: store.networks.count
        default: nil
        }
    }

    private func revealSelection(_ tab: AppStore.ActiveTab) {
        if [.containers, .volumes, .networks, .registries].contains(tab) { resourcesExpanded = true }
        if [.compose, .environments].contains(tab) { projectsExpanded = true }
    }

    private func pictogram(for tab: AppStore.ActiveTab) -> String {
        switch tab {
        case .dashboard: "activity"
        case .workloads: "workloads"
        case .rig: "microvm"
        case .recommendations: "bolt"
        case .containers: "container"
        case .machines: "microvm"
        case .images: "images"
        case .cache: "cache"
        case .storage, .volumes: "storage"
        case .networks, .registries: "network"
        case .build: "terminal"
        case .compose: "stack"
        case .environments: "workloads"
        case .settings: "settings"
        }
    }

    private func handleDeepLink(_ url: URL) {
        guard url.scheme == "micropod" else { return }
        switch url.host {
        case "dashboard": store.activeTab = .dashboard
        case "workloads": store.activeTab = .workloads
        case "rig": store.activeTab = .rig
        case "accelerate", "recommendations": store.activeTab = .recommendations
        case "cache": store.activeTab = .cache
        case "containers":
            store.activeTab = .containers
            if url.pathComponents.count > 1 {
                store.selectedContainerID = url.pathComponents[1]
            }
        case "machines":
            store.activeTab = .machines
            if url.pathComponents.count > 1 {
                store.selectedMachineID = url.pathComponents[1]
            }
        case "images": store.activeTab = .images
        case "volumes": store.activeTab = .volumes
        case "networks": store.activeTab = .networks
        case "registries": store.activeTab = .registries
        case "build": store.activeTab = .build
        case "compose": store.activeTab = .compose
        case "environments": store.activeTab = .environments
        case "storage": store.activeTab = .storage
        case "settings": store.activeTab = .settings
        default: break
        }
        NSApp.activate(ignoringOtherApps: true)
    }
}
