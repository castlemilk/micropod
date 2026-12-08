import MicropodCore
import SwiftUI

/// Settings tab: polling behavior, menu bar, HVF machine, runtime, terminal shell.
struct SettingsView: View {
    @Bindable var store: AppStore

    @AppStorage(UserDefaultsKeys.pollIntervalContainers) private var containerInterval = 3.0
    @AppStorage(UserDefaultsKeys.pollIntervalStats) private var statsInterval = 5.0
    @AppStorage(UserDefaultsKeys.showMenuBarCount) private var showMenuBarCount = true
    @AppStorage(UserDefaultsKeys.terminalShell) private var terminalShell = "/bin/sh"
    @AppStorage(UserDefaultsKeys.notifyPulls) private var notifyPulls = false
    @AppStorage(UserDefaultsKeys.notifyBuilds) private var notifyBuilds = false
    @AppStorage(UserDefaultsKeys.notifyCompose) private var notifyCompose = false
    @AppStorage(UserDefaultsKeys.notifyPrune) private var notifyPrune = false
    @AppStorage(UserDefaultsKeys.notifyKernel) private var notifyKernel = false
    @AppStorage(UpdateController.autoInstallKey) private var installsUpdatesAutomatically = true
    @AppStorage(CLIToolLinks.enabledKey) private var managesCLILinks = true
    @State private var showCreateMachine = false
    @State private var volumePolicy = VolumePolicy.standard
    @State private var volumePolicyLoaded = false
    @State private var newGolden = ""
    @State private var availableWidth: CGFloat = 820

    private var cliLinkStatus: String {
        if let error = CLIToolLinks.lastError { return "Linking failed: \(error)" }
        let linked = CLIToolLinks.linked
        guard CLIToolLinks.bundle != nil else { return "Available once Micropod runs from /Applications" }
        return linked.isEmpty
            ? "Not linked yet"
            : "~/.local/bin: " + linked.joined(separator: ", ") + " → this app (add ~/.local/bin to PATH to use them)"
    }

    /// "Up to date — checked 5 min ago", "0.10.0 ready to install", …
    private var updateStatusText: String {
        let updates = UpdateController.shared
        let checked =
            updates.lastCheckedAt.map {
                " — checked " + RelativeDateTimeFormatter().localizedString(for: $0, relativeTo: Date())
            } ?? ""
        switch updates.status {
        case .unavailable: return "Not available in development builds"
        case .checking: return "Checking…"
        case .upToDate, .idle: return "Up to date (\(updates.currentVersion))" + checked
        case .updateAvailable: return "\(updates.availableVersion ?? "Update") available"
        case .readyToInstall: return "\(updates.stagedVersion ?? "Update") ready to install"
        case .installing: return "Installing…"
        case .error:
            if updates.restartGuard.state == .recoveryRequired { return "Update recovery required" }
            return "Last check failed: \(updates.lastError ?? "unknown error")"
        }
    }

    private var aboutRuntimeDescription: String {
        if store.hvfMachine.drivesHeader {
            return store.appleRuntimeEnabled
                ? "Micropod HVF (default) · Apple container (enabled)"
                : "Micropod HVF (rootless Linux VM)"
        }
        return store.appleRuntimeEnabled
            ? "Apple container (github.com/apple/container)"
            : "Micropod HVF (rootless Linux VM)"
    }

    var body: some View {
        if store.role.isRigMonitor {
            RigMonitorSettings(store: store)
        } else {
            desktopBody
        }
    }

    private var desktopBody: some View {
        VStack(spacing: 0) {
            WorkspacePageHeader(
                title: "Settings", subtitle: "HVF machine, runtime, appearance and app preferences",
                icon: "settings", fallback: "gearshape"
            )
            .padding(Tokens.Spacing.contentInset)
            .frame(maxWidth: 860)
            .frame(maxWidth: .infinity, alignment: .top)
            Form {
                Section("Appearance") {
                    Picker("Theme", selection: $store.appearance) {
                        ForEach(AppStore.Appearance.allCases) { appearance in
                            Text(appearance.title).tag(appearance)
                        }
                    }
                    .pickerStyle(.segmented)
                    Text("Controls the window theme; System follows the macOS appearance.")
                        .font(Tokens.Typography.micro)
                        .foregroundStyle(Tokens.Palette.secondary)
                }
                Section("Polling") {
                    LabeledContent("Container list interval (s)") {
                        TextField("3", value: $containerInterval, format: .number)
                            .labelsHidden()
                            .textFieldStyle(.roundedBorder)
                            .frame(maxWidth: 80)
                            .accessibilityLabel("Container list interval in seconds")
                            .accessibilityIdentifier("settings.pollIntervalContainers")
                    }
                    LabeledContent("Stats interval (s)") {
                        TextField("5", value: $statsInterval, format: .number)
                            .labelsHidden()
                            .textFieldStyle(.roundedBorder)
                            .frame(maxWidth: 80)
                            .accessibilityLabel("Stats interval in seconds")
                    }
                    Text(
                        "Visible stats polling uses up to a five-second interval. Hidden polling uses at least 30 seconds; container-list polling also slows when the app is hidden."
                    )
                    .font(Tokens.Typography.micro)
                    .foregroundStyle(Tokens.Palette.secondary)
                }
                Section("Menu Bar") {
                    Toggle("Show running container count", isOn: $showMenuBarCount)
                        .toggleStyle(.checkbox)
                }
                Section("Updates") {
                    settingValueRow("Status", value: updateStatusText)
                    if let reason = UpdateController.shared.restartBlockedReason {
                        Text(reason)
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                    }
                    Toggle(
                        "Automatically check for updates", isOn: UpdateController.shared.automaticallyChecksForUpdates
                    )
                    .toggleStyle(.checkbox)
                    Toggle("Install updates when I'm away", isOn: $installsUpdatesAutomatically)
                        .toggleStyle(.checkbox)
                        .disabled(!UpdateController.shared.restartGuard.isAvailable)
                    Toggle(
                        "Keep the micropod CLI and MCP server (~/.local/bin) on this app's version",
                        isOn: $managesCLILinks
                    )
                    .toggleStyle(.checkbox)
                    .onChange(of: managesCLILinks) { _, on in if on { CLIToolLinks.refresh() } }
                    if managesCLILinks {
                        Text(cliLinkStatus)
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                    }
                    HStack(spacing: Tokens.Spacing.sm) {
                        Button {
                            UpdateController.shared.checkForUpdates()
                        } label: {
                            IconLabel(title: "Check Now", icon: "check", fallback: "arrow.triangle.2.circlepath")
                        }
                        .controlSize(.small)
                        .disabled(!UpdateController.shared.canCheckForUpdates)
                        if let version = UpdateController.shared.installableVersion {
                            Button("Update to \(version)") {
                                Task { await UpdateController.shared.applyStagedUpdate() }
                            }
                            .buttonStyle(.borderedProminent)
                            .tint(Tokens.Palette.action)
                            .controlSize(.small)
                            .disabled(!UpdateController.shared.restartGuard.isAvailable)
                        }
                    }
                }
                Section("Machine") {
                    HStack(spacing: Tokens.Spacing.sm) {
                        Text("State").font(Tokens.Typography.metadata)
                        Spacer()
                        HStack(spacing: Tokens.Spacing.xs) {
                            StatusDot(
                                color: store.hvfMachine.color, size: 6,
                                active: store.hvfMachine.transitioning || store.hvfMachine.updating)
                            Text(store.hvfMachine.headline)
                                .font(Tokens.Typography.metadata)
                                .foregroundStyle(Tokens.Palette.secondary)
                        }
                    }
                    if let payload = store.hvfMachine.runningPayloadVersion {
                        settingValueRow("Payload version", value: payload, monospaced: true)
                    }
                    if store.hvfMachine.updatePending, let staged = store.hvfMachine.stagedPayloadVersion {
                        settingValueRow("Staged update", value: staged, monospaced: true)
                    }
                    if let endpoint = store.hvfMachine.status?.dockerEndpoint, !endpoint.isEmpty {
                        settingValueRow("Docker endpoint", value: endpoint, monospaced: true)
                    }
                    Toggle("Start the machine at login", isOn: machineAutostartBinding)
                        .toggleStyle(.checkbox)
                        .disabled(store.hvfMachine.status?.installed != true || store.hvfMachine.autostartPending)
                        .accessibilityIdentifier("machine.autostart")
                    Text(
                        store.hvfMachine.autostartSummary
                            ?? "A LaunchAgent starts the machine at login and stops it cleanly at logout (`micropod machine autostart`)."
                    )
                    .font(Tokens.Typography.micro)
                    .foregroundStyle(Tokens.Palette.secondary)
                    if store.hvfMachine.status?.installed == true {
                        HStack(spacing: Tokens.Spacing.sm) {
                            if store.hvfMachine.canStart {
                                Button("Start Machine") { Task { await store.hvfMachine.perform(.start) } }
                                    .buttonStyle(.borderedProminent)
                                    .tint(Tokens.Palette.action)
                            }
                            if store.hvfMachine.canRestart {
                                Button("Restart Machine") { Task { await store.hvfMachine.perform(.restart) } }
                                    .buttonStyle(.bordered)
                            }
                            if store.hvfMachine.canStop {
                                Button("Stop Machine") { Task { await store.hvfMachine.perform(.stop) } }
                                    .buttonStyle(.bordered)
                            }
                            if store.hvfMachine.canApplyUpdate {
                                Button(
                                    store.hvfMachine.updateAction == .apply ? "Applying…" : "Apply Payload Update"
                                ) {
                                    Task { await store.hvfMachine.applyUpdate() }
                                }
                                .buttonStyle(.borderedProminent)
                                .tint(Tokens.Palette.action)
                            }
                            if store.hvfMachine.canRollbackUpdate {
                                Button(store.hvfMachine.updateAction == .rollback ? "Rolling back…" : "Rollback") {
                                    Task { await store.hvfMachine.rollbackUpdate() }
                                }
                                .buttonStyle(.bordered)
                            }
                        }
                        .controlSize(.small)
                    }
                    if let failure = store.hvfMachine.lastActivationFailure {
                        Text("Last update activation failed: \(failure)")
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.warning)
                    }
                    if let reason = store.hvfMachine.reason {
                        Text(reason)
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.danger)
                    }
                }
                .confirmationDialog(
                    machineDeferralTitle, isPresented: machineDeferralShown, titleVisibility: .visible,
                    presenting: store.hvfMachine.deferral
                ) { _ in
                    Button(machineDeferralConfirm, role: .destructive) {
                        Task { await store.hvfMachine.confirmDeferral() }
                    }
                    Button("Cancel", role: .cancel) { store.hvfMachine.cancelDeferral() }
                } message: { deferral in
                    Text("This interrupts \(deferral.reason).")
                }
                if store.hvfMachine.status?.installed == true {
                    Section("Engine resources") {
                        RigEngineResourcesSection(
                            monitor: store.rig, controls: store.rigControls, machine: store.hvfMachine,
                            showsMessage: true)
                    }
                    .rigMachineConfirmation(store.rigControls)
                    .rigResizeConfirmation(store.rigControls)
                    Section("Caches") {
                        CacheEvictionSettingsSection(cache: store.hvfCache)
                    }
                }
                Section("Agents") {
                    ForEach(store.agentSpecs, id: \.id) { spec in
                        agentRow(spec)
                    }
                    Button {
                        store.restartAllAgents()
                    } label: {
                        IconLabel(title: "Restart All Agents", icon: "restart", fallback: "arrow.clockwise")
                    }
                    .controlSize(.small)
                    .disabled(PersistentDesktopAgents.enabled)
                    Text(
                        PersistentDesktopAgents.enabled
                            ? "Workload services stay running when Micropod quits or updates. Their versions remain pinned while the app updates."
                            : "Helper processes start with the app, restart if they die, and quit when Micropod quits."
                    )
                    .font(Tokens.Typography.micro)
                    .foregroundStyle(Tokens.Palette.secondary)
                }
                Section("Terminal") {
                    TextField("Shell", text: $terminalShell)
                        .textFieldStyle(.roundedBorder)
                    Text("Used for the container terminal pane (e.g. /bin/sh or /bin/bash).")
                        .font(Tokens.Typography.micro)
                        .foregroundStyle(Tokens.Palette.secondary)
                }
                Section("Notifications") {
                    Toggle("Image pulls", isOn: $notifyPulls)
                        .toggleStyle(.checkbox)
                    Toggle("Builds", isOn: $notifyBuilds)
                        .toggleStyle(.checkbox)
                    Toggle("Compose up / down", isOn: $notifyCompose)
                        .toggleStyle(.checkbox)
                    Toggle("Prune", isOn: $notifyPrune)
                        .toggleStyle(.checkbox)
                    Toggle("Kernel install", isOn: $notifyKernel)
                        .toggleStyle(.checkbox)
                    Text(
                        "Completions and failures post a system notification. Opt-in per category; the activity feed always records them."
                    )
                    .font(Tokens.Typography.micro)
                    .foregroundStyle(Tokens.Palette.secondary)
                }
                Section("Runtime") {
                    settingValueRow("Dependency", value: store.runtimeDependencyStatus.state.title)
                    settingValueRow("CLI path", value: store.dependencies.client.executableURL.path, monospaced: true)
                    RuntimeDependencyActions(store: store)
                    Toggle("Automatically start a stopped runtime", isOn: $store.runtimeAutoStartEnabled)
                        .toggleStyle(.checkbox)
                        .accessibilityIdentifier("runtime.autoStart")
                    Text(
                        "Off by default. Starts the service only after a confirmed stopped status. Kernel installation stays a separate action; an unresponsive service is reported without an automatic restart."
                    )
                    .font(Tokens.Typography.micro)
                    .foregroundStyle(Tokens.Palette.secondary)
                    if store.runtimeAutomationPaused {
                        Text(
                            "Automatic startup is paused after a stop or an incomplete start. Review runtime status, then use Start Runtime to resume."
                        )
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.secondary)
                    }
                    HStack {
                        Text("Health")
                        Spacer()
                        HStack(spacing: Tokens.Spacing.xs) {
                            StatusDot(color: runtimeHealthColor, size: 6)
                            Text(runtimeHealthText)
                                .font(Tokens.Typography.metadata)
                                .foregroundStyle(Tokens.Palette.secondary)
                        }
                    }
                    HStack {
                        Text("CLI version")
                        Spacer()
                        Text(store.systemStatus?.cliVersion ?? "—")
                            .font(Tokens.Typography.log)
                            .foregroundStyle(Tokens.Palette.secondary)
                    }
                    HStack(spacing: Tokens.Spacing.sm) {
                        Button {
                            Task { await store.restartRuntime() }
                        } label: {
                            IconLabel(
                                title: store.isRestartingRuntime ? "Restarting…" : "Restart Runtime",
                                icon: "restart", fallback: "arrow.clockwise")
                        }
                        .controlSize(.small)
                        .disabled(
                            !store.isRuntimeRunning || store.isRestartingRuntime || store.isHealingRuntime)
                        Button {
                            store.recoverRuntimeNow()
                        } label: {
                            IconLabel(
                                title: store.isHealingRuntime ? "Recovering…" : "Recover Runtime",
                                icon: "refresh", fallback: "stethoscope")
                        }
                        .controlSize(.small)
                        .disabled(store.isHealingRuntime || store.isRestartingRuntime)
                        .help(
                            "Waits for coordinated rig maintenance before restarting the managed Apple container service."
                        )
                    }
                    settingValueRow("App root", value: store.systemStatus?.appRoot ?? "—", monospaced: true)
                    HStack {
                        Text("Machines")
                        Spacer()
                        Button {
                            Task {
                                await store.refreshMachines()
                                await store.refreshSystemProperties()
                            }
                        } label: {
                            IconLabel(title: "Refresh", icon: "refresh", fallback: "arrow.clockwise")
                        }
                        .controlSize(.small)
                    }
                    if let machineError = store.machineError {
                        Text(machineError)
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.danger)
                    }
                    if store.machines.isEmpty {
                        Text("No machines — the runtime uses its embedded default machine.")
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                    } else {
                        ForEach(store.machines, id: \.name) { machine in
                            HStack {
                                VStack(alignment: .leading, spacing: 2) {
                                    HStack(spacing: Tokens.Spacing.sm) {
                                        Text(machine.name).font(Tokens.Typography.metadata.weight(.medium))
                                        if machine.defaultMachine == true {
                                            Text("default")
                                                .font(Tokens.Typography.micro)
                                                .foregroundStyle(Tokens.Palette.tertiary)
                                        }
                                    }
                                    Text(
                                        [
                                            machine.state ?? "—",
                                            machine.cpus.map { "\($0) CPU" } ?? "",
                                            machine.memory ?? "",
                                            machine.ip ?? "",
                                        ].filter { !$0.isEmpty }.joined(separator: " · ")
                                    )
                                    .font(Tokens.Typography.micro.monospacedDigit())
                                    .foregroundStyle(Tokens.Palette.secondary)
                                }
                                Spacer()
                                Button(role: .destructive) {
                                    Task { await store.deleteMachine(machine.name) }
                                } label: {
                                    Image(systemName: "trash")
                                }
                                .buttonStyle(.borderless)
                                .help("Delete machine")
                                .disabled(machine.defaultMachine == true)
                            }
                        }
                    }
                    Button {
                        showCreateMachine = true
                    } label: {
                        IconLabel(title: "Create Machine…", icon: "create", fallback: "plus")
                    }
                    .controlSize(.small)
                }
                StorageLocationSection()

                Section("Volume Caching") {
                    Picker("Named volumes", selection: cloneModeBinding) {
                        Text("Attach shared").tag(VolumePolicy.CloneMode.labels)
                        Text("Clone golden volumes").tag(VolumePolicy.CloneMode.goldens)
                        Text("Clone all").tag(VolumePolicy.CloneMode.all)
                    }
                    .pickerStyle(.menu)
                    if volumePolicy.cloneMode == .goldens {
                        ForEach(volumePolicy.goldenVolumes, id: \.self) { golden in
                            HStack {
                                Text(golden).font(Tokens.Typography.log)
                                Spacer()
                                Button(role: .destructive) {
                                    volumePolicy.goldenVolumes.removeAll { $0 == golden }
                                    saveVolumePolicy()
                                } label: {
                                    Image(systemName: "minus.circle")
                                }
                                .buttonStyle(.borderless)
                                .help("Remove golden volume")
                            }
                        }
                        HStack(spacing: Tokens.Spacing.sm) {
                            TextField("Add golden volume…", text: $newGolden)
                                .textFieldStyle(.roundedBorder)
                                .onSubmit { addGolden() }
                            Menu {
                                ForEach(availableGoldenNames, id: \.self) { name in
                                    Button(name) { addGolden(name) }
                                }
                            } label: {
                                Image(systemName: "list.bullet")
                            }
                            .menuStyle(.borderlessButton)
                            .disabled(availableGoldenNames.isEmpty)
                            .help("Pick an existing volume")
                            Button {
                                addGolden()
                            } label: {
                                Image(systemName: "plus.circle")
                            }
                            .buttonStyle(.borderless)
                            .disabled(newGolden.trimmingCharacters(in: .whitespaces).isEmpty)
                            .help("Add golden volume")
                        }
                    }
                    if volumePolicy.cloneMode != .labels {
                        Toggle("Only for job containers (cuttlefish)", isOn: jobsOnlyBinding)
                    }
                    Picker("Disk sync", selection: syncBinding) {
                        Text("Default").tag("default")
                        Text("Fsync").tag("fsync")
                        Text("No sync (ephemeral)").tag("nosync")
                        Text("Full").tag("full")
                    }
                    .pickerStyle(.menu)
                    Picker("Disk cache", selection: cacheBinding) {
                        ForEach(VolumePolicy.CacheMode.allCases, id: \.self) { mode in
                            Text(mode.rawValue.capitalized).tag(mode)
                        }
                    }
                    .pickerStyle(.segmented)
                    Text(
                        "Cloning forks a golden volume's disk image per container (APFS copy-on-write) so each job gets warm caches at "
                            + "native speed with isolated writes. Applies to the API, docker shim, and MCP too — per-container "
                            + "`com.micropod.cache.*` labels always win."
                    )
                    .font(Tokens.Typography.micro)
                    .foregroundStyle(Tokens.Palette.secondary)
                }
                .onAppear {
                    if !volumePolicyLoaded {
                        volumePolicy = VolumePolicyStore.load()
                        volumePolicyLoaded = true
                    }
                }
                Section("System Properties") {
                    if store.systemProperties == nil {
                        Text("Loading…")
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                    } else {
                        ForEach(systemPropertyRows, id: \.id) { row in
                            settingValueRow(row.label, value: row.value, monospaced: true)
                        }
                    }
                }
                Section("About") {
                    HStack(spacing: Tokens.Spacing.md) {
                        EmptyStateView.brandMark(EmptyStateArtwork.dashboardHero, size: 40)
                        VStack(alignment: .leading, spacing: 2) {
                            Text("Micropod").font(Tokens.Typography.section)
                            Text("Version \(appVersion)")
                                .font(Tokens.Typography.metadata.monospacedDigit())
                                .foregroundStyle(Tokens.Palette.secondary)
                        }
                        Spacer()
                    }
                    .padding(.vertical, Tokens.Spacing.xs)
                    settingValueRow("Runtime", value: aboutRuntimeDescription)
                }
            }
            .formStyle(.grouped)
            .frame(maxWidth: 860)
            .frame(maxWidth: .infinity, alignment: .top)
        }
        .onGeometryChange(for: CGFloat.self) {
            $0.size.width
        } action: {
            availableWidth = $0
        }
        .navigationTitle("Settings")
        .task {
            if store.machines.isEmpty { await store.refreshMachines() }
            if store.systemProperties == nil { await store.refreshSystemProperties() }
        }
        .sheet(isPresented: $showCreateMachine) {
            CreateMachineSheet(store: store)
        }
    }

    /// Keep path and property values readable in compact windows instead of
    /// asking the label and a long unbroken value to share a single row.
    private func settingValueRow(_ title: String, value: String, monospaced: Bool = false) -> some View {
        let layout =
            availableWidth < 740
            ? AnyLayout(VStackLayout(alignment: .leading, spacing: Tokens.Spacing.xs))
            : AnyLayout(HStackLayout(alignment: .top, spacing: Tokens.Spacing.contentInset))
        return layout {
            Text(title)
                .font(Tokens.Typography.metadata)
                .fixedSize(horizontal: false, vertical: true)
                .frame(maxWidth: availableWidth < 740 ? .infinity : 200, alignment: .leading)
            Text(value)
                .font(monospaced ? Tokens.Typography.log : Tokens.Typography.metadata)
                .foregroundStyle(Tokens.Palette.secondary)
                .fixedSize(horizontal: false, vertical: true)
                .textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    /// One agent: enable toggle, live state dot + pid/endpoint, restart.
    private func agentRow(_ spec: AgentSpec) -> some View {
        let status = store.agentStatuses.first { $0.id == spec.id }
        return HStack(spacing: Tokens.Spacing.sm) {
            Toggle(isOn: agentEnabledBinding(spec)) {
                VStack(alignment: .leading, spacing: 2) {
                    Text(spec.displayName).font(Tokens.Typography.metadata.weight(.medium))
                    HStack(spacing: Tokens.Spacing.xs) {
                        StatusDot(color: agentStateColor(status?.state), size: 6)
                        Text(agentStateText(status))
                            .font(Tokens.Typography.micro)
                            .foregroundStyle(Tokens.Palette.secondary)
                            .fixedSize(horizontal: false, vertical: true)
                            .textSelection(.enabled)
                    }
                }
            }
            .toggleStyle(.checkbox)
            .disabled(PersistentDesktopAgents.enabled)
            Spacer()
            if let status, status.restarts > 0 {
                Text("\(status.restarts)× restart")
                    .font(Tokens.Typography.micro.monospacedDigit())
                    .foregroundStyle(Tokens.Palette.tertiary)
                    .fixedSize()
            }
            if store.isAgentEnabled(spec.id) {
                Button {
                    store.restartAgent(spec.id)
                } label: {
                    Image(systemName: "arrow.clockwise")
                }
                .buttonStyle(.borderless)
                .disabled(PersistentDesktopAgents.enabled)
                .help("Restart \(spec.displayName)")
                .accessibilityLabel("Restart \(spec.displayName)")
            }
        }
    }

    // MARK: - Machine & volume policy bindings

    private var machineAutostartBinding: Binding<Bool> {
        Binding(
            get: { store.hvfMachine.autostartEnabled },
            set: { enabled in Task { await store.hvfMachine.setAutostart(enabled) } })
    }

    private var machineDeferralShown: Binding<Bool> {
        Binding(
            get: { store.hvfMachine.deferral != nil },
            set: { if !$0 { store.hvfMachine.cancelDeferral() } })
    }

    private var machineDeferralTitle: String {
        switch store.hvfMachine.deferral?.request {
        case .autostart: "Restart the machine under launchd?"
        case .control(.restart): "Restart the machine?"
        case .control(.stop): "Stop the machine?"
        case .applyUpdate: "Apply machine update?"
        case .rollbackUpdate: "Roll back machine update?"
        default: "Continue machine operation?"
        }
    }

    private var machineDeferralConfirm: String {
        switch store.hvfMachine.deferral?.request {
        case .autostart: "Restart it now"
        case .control(.restart): "Restart anyway"
        case .control(.stop): "Stop anyway"
        case .applyUpdate: "Apply anyway"
        case .rollbackUpdate: "Roll back anyway"
        default: "Continue"
        }
    }

    private var availableGoldenNames: [String] {
        store.volumes.map(\.id).filter { !volumePolicy.goldenVolumes.contains($0) }.sorted()
    }

    private var cloneModeBinding: Binding<VolumePolicy.CloneMode> {
        Binding(
            get: { volumePolicy.cloneMode },
            set: {
                volumePolicy.cloneMode = $0
                saveVolumePolicy()
            })
    }

    private var jobsOnlyBinding: Binding<Bool> {
        Binding(
            get: { volumePolicy.jobsOnly },
            set: {
                volumePolicy.jobsOnly = $0
                saveVolumePolicy()
            })
    }

    private var syncBinding: Binding<String> {
        Binding(
            get: { volumePolicy.sync?.rawValue ?? "default" },
            set: {
                volumePolicy.sync = VolumePolicy.SyncMode(rawValue: $0)
                saveVolumePolicy()
            })
    }

    private var cacheBinding: Binding<VolumePolicy.CacheMode> {
        Binding(
            get: { volumePolicy.cache },
            set: {
                volumePolicy.cache = $0
                saveVolumePolicy()
            })
    }

    private func addGolden(_ name: String? = nil) {
        let trimmed = (name ?? newGolden).trimmingCharacters(in: .whitespaces)
        guard !trimmed.isEmpty, !volumePolicy.goldenVolumes.contains(trimmed) else { return }
        volumePolicy.goldenVolumes.append(trimmed)
        newGolden = ""
        saveVolumePolicy()
    }

    private func saveVolumePolicy() {
        try? VolumePolicyStore.save(volumePolicy)
    }

    private func agentEnabledBinding(_ spec: AgentSpec) -> Binding<Bool> {
        Binding(
            get: { store.isAgentEnabled(spec.id) },
            set: { store.setAgentEnabled(spec.id, $0) })
    }

    private func agentStateColor(_ state: AgentStatus.State?) -> Color {
        switch state {
        case .running: Tokens.Palette.success
        case .adopted: Tokens.Palette.accent
        case .starting, .retryPending: Tokens.Palette.warning
        case .missing: Tokens.Palette.danger
        case .stopped, nil: Tokens.Palette.tertiary
        }
    }

    private func agentStateText(_ status: AgentStatus?) -> String {
        guard let status else { return "starting…" }
        switch status.state {
        case .running:
            return "running · pid \(status.pid ?? 0) · \(status.endpoint)"
        case .adopted:
            return "running externally · \(status.endpoint)"
        case .starting:
            return "starting… · \(status.endpoint)"
        case .retryPending:
            return status.lastError.map { "down — \($0)" } ?? "down — retrying"
        case .missing:
            return "not installed · \(status.endpoint)"
        case .stopped:
            return "off"
        }
    }

    private var runtimeHealthColor: Color {
        if !store.clientAvailable { return Tokens.Palette.danger }
        if store.isHealingRuntime || store.isRestartingRuntime { return Tokens.Palette.warning }
        if store.runtimeHealth == .wedged { return Tokens.Palette.warning }
        return store.isRuntimeRunning ? Tokens.Palette.success : Tokens.Palette.tertiary
    }

    private var runtimeHealthText: String {
        if !store.clientAvailable { return "CLI not found" }
        if store.isHealingRuntime { return "recovering…" }
        if store.isRestartingRuntime { return "restarting…" }
        if store.runtimeHealth == .wedged { return "unresponsive — recovery required" }
        return store.isRuntimeRunning ? "healthy" : "stopped"
    }

    /// Flattened system properties: "section.key = value" rows, sections
    /// grouped and ordered for a stable list.
    private var systemPropertyRows: [PropertyRow] {
        guard let props = store.systemProperties else { return [] }
        var rows: [PropertyRow] = []
        for section in props.keys.sorted() {
            guard let values = props[section] else { continue }
            for key in values.keys.sorted() {
                let value = values[key]?.displayString ?? ""
                rows.append(
                    PropertyRow(
                        id: "\(section).\(key)",
                        label: "\(section).\(key)",
                        value: value))
            }
        }
        return rows
    }

    private struct PropertyRow: Identifiable {
        let id: String
        let label: String
        let value: String
    }

    private var appVersion: String {
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String
        return version ?? "0.1.0"
    }
}
