import Charts
import MicropodCore
import SwiftUI

/// Machines tab: leads with the shared rootless HVF engine (specs, payload
/// version, live capacity/headroom/PSI, lifecycle & update controls) above
/// persistent `container machine` MicroVMs (keep-alive CI) with live metrics
/// and logs.
struct MachinesView: View {
    @Bindable var store: AppStore

    @State private var showCreateSheet = false
    @State private var confirmDelete: String?
    @State private var compactDetailID: String?

    var body: some View {
        GeometryReader { geometry in
            let compact = geometry.size.width < 760
            VStack(spacing: 0) {
                WorkspacePageHeader(
                    title: "MicroVMs",
                    subtitle: headerSubtitle,
                    icon: "microvm", fallback: "server.rack"
                ) {
                    HStack(spacing: Tokens.Spacing.sm) {
                        if compact, let selected = store.selectedMachineID {
                            Button {
                                compactDetailID = selected
                            } label: {
                                Image(systemName: "sidebar.right")
                            }
                            .buttonStyle(.borderless)
                            .help("Inspect selected machine")
                            .accessibilityLabel("Inspect selected machine")
                        }
                        Button {
                            showCreateSheet = true
                        } label: {
                            IconLabel(title: "Create", icon: "create", fallback: "plus")
                        }
                        .buttonStyle(.borderedProminent)
                        .controlSize(.small)
                        .tint(Tokens.Palette.action)
                    }
                }
                .padding(.horizontal, Tokens.Spacing.contentInset)
                .padding(.vertical, Tokens.Spacing.lg)
                Divider()
                if store.hvfMachine.isShown {
                    sharedHVFEngineSection
                        .padding(.horizontal, Tokens.Spacing.contentInset)
                        .padding(.vertical, Tokens.Spacing.md)
                    Divider()
                }
                if compact {
                    listColumn(compact: true)
                } else {
                    HSplitView {
                        listColumn(compact: false)
                            .frame(minWidth: 220, idealWidth: 280, maxWidth: 320)
                        machineDetail
                            .frame(minWidth: 320, maxWidth: .infinity, maxHeight: .infinity)
                    }
                }
            }
        }
        .background(Tokens.Palette.canvas)
        .task(id: store.mainWindowVisible) {
            guard store.mainWindowVisible else { return }
            let configured = UserDefaults.standard.double(forKey: UserDefaultsKeys.pollIntervalStats)
            let interval = AppStore.statsPollingCadence(configured: configured).visible
            while !Task.isCancelled {
                await store.refreshMachines()
                guard !Task.isCancelled else { return }
                if store.selectedMachineID == nil {
                    store.selectedMachineID = sortedMachines.first(where: \.isRunning)?.name
                }
                try? await Task.sleep(for: .seconds(interval))
            }
        }
        .sheet(isPresented: $showCreateSheet) {
            CreateMachineSheet(store: store)
        }
        .sheet(
            isPresented: Binding(
                get: { compactDetailID != nil },
                set: { if !$0 { compactDetailID = nil } }
            )
        ) {
            VStack(spacing: 0) {
                HStack {
                    Text("MicroVM Inspector").font(Tokens.Typography.section)
                    Spacer()
                    Button("Done") { compactDetailID = nil }.keyboardShortcut(.cancelAction)
                }
                .padding(Tokens.Spacing.md)
                Divider()
                if let compactDetailID {
                    MachineDetailView(store: store, machineID: compactDetailID)
                }
            }
            .frame(minWidth: 320, idealWidth: 640, maxWidth: 900, minHeight: 320, idealHeight: 600, maxHeight: 900)
        }
        .confirmationDialog(
            "Delete machine?",
            isPresented: .init(get: { confirmDelete != nil }, set: { if !$0 { confirmDelete = nil } }),
            presenting: confirmDelete
        ) { name in
            Button("Delete", role: .destructive) {
                Task { await store.deleteMachine(name) }
            }
            Button("Cancel", role: .cancel) {}
        } message: { _ in
            Text("Deleting a machine removes its VM and root disk. This cannot be undone.")
        }
    }

    private var headerSubtitle: String {
        let vmSummary = "\(store.machines.count(where: \.isRunning)) running · \(store.machines.count) MicroVMs"
        if store.hvfMachine.isShown {
            return "Shared HVF engine (\(store.hvfMachine.headline.lowercased())) · \(vmSummary)"
        }
        return "\(store.machines.count(where: \.isRunning)) running · \(store.machines.count) total"
    }

    // MARK: - Shared HVF Engine

    private var sharedHVFEngineSection: some View {
        let hvf = store.hvfMachine
        return PanelCard {
            ResponsiveRow(spacing: Tokens.Spacing.md) {
                HStack(spacing: Tokens.Spacing.sm) {
                    StatusDot(color: hvf.color, size: 8, active: hvf.transitioning || hvf.updating)
                    VStack(alignment: .leading, spacing: 2) {
                        HStack(spacing: Tokens.Spacing.sm) {
                            Text("Shared HVF Engine")
                                .font(Tokens.Typography.section)
                                .foregroundStyle(Tokens.Palette.primary)
                            WorkspaceStatusBadge(title: hvf.headline, color: hvf.color)
                            if let payload = hvf.runningPayloadVersion {
                                Text("payload \(payload)")
                                    .font(Tokens.Typography.micro.monospaced())
                                    .foregroundStyle(Tokens.Palette.tertiary)
                            }
                        }
                        let meta = [hvf.engineLine, hvf.containersLine, hvf.diskFlushLine].compactMap { $0 }
                        if !meta.isEmpty {
                            Text(meta.joined(separator: " · "))
                                .font(Tokens.Typography.metadata.monospacedDigit())
                                .foregroundStyle(Tokens.Palette.secondary)
                                .lineLimit(2)
                        }
                    }
                }
            } trailing: {
                HStack(spacing: Tokens.Spacing.sm) {
                    if hvf.canStart {
                        Button("Start") { Task { await hvf.perform(.start) } }
                            .buttonStyle(.borderedProminent)
                            .tint(Tokens.Palette.action)
                    }
                    if hvf.canRestart {
                        Button("Restart") { Task { await hvf.perform(.restart) } }
                            .buttonStyle(.bordered)
                    }
                    if hvf.canStop {
                        Button("Stop") { Task { await hvf.perform(.stop) } }
                            .buttonStyle(.bordered)
                    }
                    if hvf.canApplyUpdate {
                        Button(hvf.updateAction == .apply ? "Applying…" : "Apply update") {
                            Task { await hvf.applyUpdate() }
                        }
                        .buttonStyle(.borderedProminent)
                        .tint(Tokens.Palette.action)
                    }
                    if hvf.canRollbackUpdate {
                        Button(
                            hvf.updateAction == .rollback
                                ? "Rolling back…"
                                : "Rollback\(hvf.rollbackTargetVersion.map { " (\($0))" } ?? "")"
                        ) {
                            Task { await hvf.rollbackUpdate() }
                        }
                        .buttonStyle(.bordered)
                    }
                }
                .controlSize(.small)
            }

            if hvf.needsSetup {
                Divider()
                MachineSetupView(machine: hvf)
            } else {
                if let reason = hvf.reason {
                    Text(reason)
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.danger)
                }
                if let failure = hvf.lastActivationFailure {
                    Label("Last update activation failed: \(failure)", systemImage: "exclamationmark.triangle")
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.warning)
                }
                if let cap = hvf.capacity {
                    LazyVGrid(
                        columns: [GridItem(.adaptive(minimum: 150), spacing: Tokens.Spacing.sm)],
                        spacing: Tokens.Spacing.sm
                    ) {
                        hvfSpecTile(
                            "vCPU",
                            String(format: "%.2f / %u", cap.usage.cpuBusyCpus, cap.cpus),
                            detail: "load \(String(format: "%.2f", cap.usage.load1))")
                        hvfSpecTile(
                            "Memory",
                            ByteFormat.string(cap.usage.memoryUsedBytes),
                            detail: "of \(ByteFormat.string(cap.memoryBytes))")
                        hvfSpecTile(
                            "Headroom",
                            "+\(cap.headroom.containers) containers",
                            detail: cap.headroom.underPressure
                                ? "under pressure"
                                : "limited by \(cap.headroom.limitedBy.isEmpty ? "capacity" : cap.headroom.limitedBy)")
                        if cap.pressure.available {
                            hvfSpecTile(
                                "PSI (10s)",
                                String(
                                    format: "CPU %.1f%% · Mem %.1f%%", cap.pressure.cpu.some.avg10,
                                    cap.pressure.memory.some.avg10),
                                detail: String(format: "I/O some %.1f%%", cap.pressure.io.some.avg10))
                        }
                        if cap.hasCacheDisk, cap.cacheDisk.totalBytes > 0 {
                            hvfSpecTile(
                                "Cache disk",
                                "\(ByteFormat.string(cap.cacheDisk.freeBytes)) free",
                                detail: "of \(ByteFormat.string(cap.cacheDisk.totalBytes))")
                        }
                    }
                }
            }
        }
        .confirmationDialog(
            hvfDeferralTitle, isPresented: hvfDeferralShown, titleVisibility: .visible, presenting: hvf.deferral
        ) { _ in
            Button(hvfDeferralConfirm, role: .destructive) { Task { await hvf.confirmDeferral() } }
            Button("Cancel", role: .cancel) { hvf.cancelDeferral() }
        } message: { deferral in
            Text("This interrupts \(deferral.reason).")
        }
    }

    private func hvfSpecTile(_ label: String, _ value: String, detail: String) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(label)
                .font(Tokens.Typography.micro)
                .foregroundStyle(Tokens.Palette.tertiary)
            Text(value)
                .font(Tokens.Typography.metadata.weight(.semibold).monospacedDigit())
                .foregroundStyle(Tokens.Palette.primary)
                .lineLimit(1)
            Text(detail)
                .font(Tokens.Typography.micro.monospacedDigit())
                .foregroundStyle(Tokens.Palette.secondary)
                .lineLimit(1)
        }
        .padding(.horizontal, Tokens.Spacing.sm)
        .padding(.vertical, Tokens.Spacing.xs)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(
            RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                .fill(Tokens.Palette.elevated)
                .overlay {
                    RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                        .strokeBorder(Tokens.Palette.separator.opacity(0.65), lineWidth: 1)
                }
        )
    }

    private var hvfDeferralShown: Binding<Bool> {
        Binding(
            get: {
                switch store.hvfMachine.deferral?.request {
                case .control, .applyUpdate, .rollbackUpdate: true
                default: false
                }
            },
            set: { if !$0 { store.hvfMachine.cancelDeferral() } })
    }

    private var hvfDeferralTitle: String {
        switch store.hvfMachine.deferral?.request {
        case .control(.restart): "Restart the HVF engine?"
        case .applyUpdate: "Apply HVF payload update?"
        case .rollbackUpdate: "Roll back HVF payload?"
        default: "Stop the HVF engine?"
        }
    }

    private var hvfDeferralConfirm: String {
        switch store.hvfMachine.deferral?.request {
        case .control(.restart): "Restart anyway"
        case .applyUpdate: "Apply anyway"
        case .rollbackUpdate: "Roll back anyway"
        default: "Stop anyway"
        }
    }

    // MARK: - Legacy MicroVMs split

    @ViewBuilder
    private var machineDetail: some View {
        if let id = store.selectedMachineID, store.machines.contains(where: { $0.name == id }) {
            MachineDetailView(store: store, machineID: id)
        } else {
            WorkspaceSelectionPlaceholder(
                title: "Select a MicroVM", description: "Select a machine to see its metrics and logs.",
                icon: "microvm", fallback: "server.rack")
        }
    }

    private func listColumn(compact: Bool) -> some View {
        VStack(spacing: 0) {
            if let error = store.machineError {
                Text(error)
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.danger)
                    .lineLimit(2)
                    .padding(.horizontal, Tokens.Spacing.sm)
                    .padding(.bottom, Tokens.Spacing.xs)
            }
            if store.machines.isEmpty {
                WorkspaceSelectionPlaceholder(
                    title: "No MicroVMs", description: "Create a persistent Linux VM for work such as a CI runner.",
                    icon: "microvm", fallback: "server.rack")
            } else {
                List(
                    selection: Binding(
                        get: { store.selectedMachineID },
                        set: { selected in
                            store.selectedMachineID = selected
                            if compact { compactDetailID = selected }
                        }
                    )
                ) {
                    ForEach(sortedMachines) { machine in
                        MachineRowView(
                            machine: machine, stats: store.isRuntimeRunning ? store.machineStatsByID[machine.name] : nil
                        )
                        .tag(machine.name)
                        .contextMenu {
                            if machine.isRunning {
                                Button {
                                    Task { await store.stopMachine(machine.name) }
                                } label: {
                                    MenuItemIconLabel(title: "Stop", icon: "stop", fallback: "stop.fill")
                                }
                            }
                            Button(role: .destructive) {
                                confirmDelete = machine.name
                            } label: {
                                MenuItemIconLabel(title: "Delete", icon: "delete", fallback: "trash")
                            }
                        }
                    }
                }
                .listStyle(.inset)
            }
        }
    }

    /// Running first, then newest.
    private var sortedMachines: [MachineEntry] {
        store.machines.sorted { a, b in
            if a.isRunning != b.isRunning { return a.isRunning }
            return (a.created ?? "") > (b.created ?? "")
        }
    }
}

struct MachineRowView: View {
    let machine: MachineEntry
    let stats: Micropod_V1_MachineStats?

    var body: some View {
        HStack(spacing: Tokens.Spacing.sm) {
            WorkspaceIconTile(name: "microvm", size: 28, iconSize: 16, fallback: "server.rack")
            VStack(alignment: .leading, spacing: 2) {
                Text(machine.name)
                    .font(Tokens.Typography.body.weight(.medium))
                    .lineLimit(1)
                    .truncationMode(.middle)
                HStack(spacing: Tokens.Spacing.sm) {
                    WorkspaceStatusBadge(
                        title: machine.state ?? "unknown",
                        color: ContainerStateStyle.color(for: machine.state ?? ""), compact: true)
                    if let ip = machine.ip, !ip.isEmpty { Text(ip) }
                    if machine.defaultMachine == true { Text("default") }
                }
                .lineLimit(1)
                .truncationMode(.middle)
                .font(Tokens.Typography.metadata)
                .foregroundStyle(Tokens.Palette.secondary)
            }
            Spacer()
            if let stats {
                VStack(alignment: .trailing, spacing: 2) {
                    Text(String(format: "%.0f%%", stats.cpuPercent))
                        .font(Tokens.Typography.metadata.monospacedDigit())
                    Text(ByteFormat.string(stats.memoryUsedBytes))
                        .font(Tokens.Typography.micro.monospacedDigit())
                        .foregroundStyle(Tokens.Palette.secondary)
                }
            }
        }
        .padding(.vertical, Tokens.Spacing.xs)
    }
}

/// One machine: header + Metrics / Logs / Inspect panes.
struct MachineDetailView: View {
    @Bindable var store: AppStore
    let machineID: String

    enum Pane: String, CaseIterable, Identifiable {
        case metrics, logs, inspect
        var id: String { rawValue }
        var title: String {
            switch self {
            case .metrics: "Metrics"
            case .logs: "Logs"
            case .inspect: "Inspect (JSON)"
            }
        }
    }

    @State private var pane: Pane = .metrics

    init(store: AppStore, machineID: String, initialPane: Pane = .metrics) {
        self._store = Bindable(store)
        self.machineID = machineID
        self._pane = State(initialValue: initialPane)
    }

    private var machine: MachineEntry? {
        store.machines.first { $0.name == machineID }
    }

    var body: some View {
        VStack(spacing: 0) {
            if let machine {
                header(machine)
                Divider()
                ViewThatFits(in: .horizontal) {
                    Picker("Pane", selection: $pane) {
                        ForEach(Pane.allCases) { p in Text(p.title).tag(p) }
                    }
                    .pickerStyle(.segmented)
                    .labelsHidden()
                    .fixedSize(horizontal: true, vertical: false)
                    Picker("Inspector", selection: $pane) {
                        ForEach(Pane.allCases) { p in Text(p.title).tag(p) }
                    }
                    .pickerStyle(.menu)
                }
                .padding(.horizontal, Tokens.Spacing.md)
                .padding(.vertical, Tokens.Spacing.sm)
                Divider()
                Group {
                    switch pane {
                    case .metrics:
                        MachineMetricsView(store: store, machine: machine)
                    case .logs:
                        ContainerLogsView(store: store, containerID: machineID) { boot in
                            store.dependencies.machine.streamLogs(machineID, tail: 200, boot: boot)
                        }
                        .id(machineID)
                    case .inspect:
                        ContainerInspectView(store: store, containerID: machineID) {
                            try await store.dependencies.machine.inspect(machineID)
                        }
                        .id(machineID)
                    }
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
            } else {
                WorkspaceSelectionPlaceholder(
                    title: "Machine Removed", description: "Select another MicroVM from the inventory.",
                    icon: "microvm", fallback: "server.rack")
            }
        }
        .onChange(of: machineID) { _, _ in pane = .metrics }
    }

    private func header(_ machine: MachineEntry) -> some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            HStack(spacing: Tokens.Spacing.sm) {
                WorkspaceIconTile(name: "microvm", size: 28, iconSize: 16, fallback: "server.rack")
                Text(machine.name)
                    .font(Tokens.Typography.section)
                    .lineLimit(1)
                    .truncationMode(.middle)
                Spacer()
                if machine.isRunning {
                    Button {
                        Task { await store.stopMachine(machine.name) }
                    } label: {
                        IconLabel(title: "Stop", icon: "stop", fallback: "stop.fill")
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                }
                Button {
                    NSPasteboard.general.clearContents()
                    NSPasteboard.general.setString(machine.name, forType: .string)
                } label: {
                    Image(systemName: "doc.on.doc")
                }
                .buttonStyle(.borderless)
                .help("Copy machine ID")
                .accessibilityLabel("Copy machine ID")
            }
            LazyVGrid(
                columns: [GridItem(.adaptive(minimum: 130), spacing: Tokens.Spacing.md, alignment: .leading)],
                alignment: .leading, spacing: Tokens.Spacing.xs
            ) {
                HStack(spacing: Tokens.Spacing.xs) {
                    Text("State").foregroundStyle(Tokens.Palette.secondary)
                    WorkspaceStatusBadge(
                        title: machine.state ?? "unknown",
                        color: ContainerStateStyle.color(for: machine.state ?? ""), compact: true)
                }
                if let ip = machine.ip, !ip.isEmpty { infoItem("IP", ip) }
                if let cpus = machine.cpus { infoItem("CPUs", "\(cpus)") }
                if let memory = machine.memory { infoItem("Memory", memory) }
                if let disk = machine.disk { infoItem("Disk", disk) }
                if let created = machine.created.flatMap(parseDate) {
                    infoItem("Created", created.formatted(.relative(presentation: .named)))
                }
            }
            .font(Tokens.Typography.metadata)
        }
        .padding(Tokens.Spacing.md)
        .background(Tokens.Palette.canvas)
    }

    private func infoItem(_ label: String, _ value: String) -> some View {
        HStack(spacing: Tokens.Spacing.xs) {
            Text(label).foregroundStyle(Tokens.Palette.secondary)
            Text(value).font(Tokens.Typography.log).lineLimit(1).truncationMode(.middle).help(value)
        }
    }
}

/// Live metrics for one machine from the store's rolling history.
struct MachineMetricsView: View {
    @Bindable var store: AppStore
    let machine: MachineEntry

    @State private var window: ChartTimeWindow = .fifteenMinutes
    @State private var stored: [MachineSample] = []
    @State private var historyTarget: String?

    private struct HistoryRequest: Equatable {
        let target: String
        let window: ChartTimeWindow
        let visible: Bool
    }

    private var stats: Micropod_V1_MachineStats? {
        guard store.isRuntimeRunning, store.clientAvailable, machine.isRunning else { return nil }
        return store.machineStatsByID[machine.name]
    }

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: Tokens.Spacing.md) {
                HStack {
                    Spacer()
                    ChartTimeWindowPicker(window: $window)
                }
                if let stats {
                    LazyVGrid(
                        columns: [GridItem(.adaptive(minimum: 120), spacing: Tokens.Spacing.lg, alignment: .leading)],
                        alignment: .leading, spacing: Tokens.Spacing.md
                    ) {
                        statTile(
                            "CPU", String(format: "%.0f%%", stats.cpuPercent),
                            detail: "of \(stats.cpus) vCPU", icon: "cpu")
                        statTile(
                            "Memory", ByteFormat.string(stats.memoryUsedBytes),
                            detail: "of \(ByteFormat.string(stats.memoryLimitBytes))", icon: "memorychip")
                        statTile(
                            "Network", "↓\(ByteFormat.string(stats.networkRxBytes))",
                            detail: "↑\(ByteFormat.string(stats.networkTxBytes))", icon: "network")
                        statTile(
                            "Disk", "r \(ByteFormat.string(stats.blockReadBytes))",
                            detail: "w \(ByteFormat.string(stats.blockWriteBytes))", icon: "internaldrive")
                        statTile("PIDs", "\(stats.pids)", icon: "list.number")
                        statTile("Container", stats.containerID, icon: "shippingbox")
                    }
                } else if !store.isRuntimeRunning || !store.clientAvailable {
                    Text("Live readings unavailable. Recorded history remains available.")
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.secondary)
                } else if machine.isRunning {
                    HStack(spacing: Tokens.Spacing.sm) {
                        ProgressView().controlSize(.small)
                        Text("Waiting for the next stats sample…")
                            .font(Tokens.Typography.metadata)
                            .foregroundStyle(Tokens.Palette.secondary)
                    }
                } else {
                    Text("Machine is stopped — metrics resume when it runs again.")
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.secondary)
                }

                let samples =
                    window.needsStore
                    ? stored
                    : (store.machineHistory[machine.name] ?? [])
                        .filter { $0.timestamp >= Date().addingTimeInterval(-window.duration) }
                let points = downsample(samples, maxPoints: 360)

                PanelCard(title: "CPU % (of one core)", icon: "cpu") {
                    Chart(points, id: \.timestamp) { point in
                        LineMark(x: .value("Time", point.timestamp), y: .value("CPU %", point.cpuPercent))
                            .foregroundStyle(Tokens.Chart.cpu)
                            .interpolationMethod(.catmullRom)
                            .lineStyle(StrokeStyle(lineWidth: 1.5))
                    }
                    .chartYScale(domain: 0...max(100, (points.map(\.cpuPercent).max() ?? 0) + 10))
                    .frame(height: 120)
                }

                PanelCard(title: "Memory", icon: "memory") {
                    Chart(points, id: \.timestamp) { point in
                        AreaMark(
                            x: .value("Time", point.timestamp),
                            y: .value("Memory", Double(point.memoryUsedBytes) / 1_048_576)
                        )
                        .foregroundStyle(Tokens.Chart.memory.opacity(0.16))
                        LineMark(
                            x: .value("Time", point.timestamp),
                            y: .value("Memory", Double(point.memoryUsedBytes) / 1_048_576)
                        )
                        .foregroundStyle(Tokens.Chart.memory)
                        .interpolationMethod(.catmullRom)
                        .lineStyle(StrokeStyle(lineWidth: 1.5))
                    }
                    .chartYAxisLabel("MiB")
                    .frame(height: 120)
                }

                PanelCard(title: "Network", icon: "network") {
                    Chart {
                        ForEach(points, id: \.timestamp) { point in
                            LineMark(x: .value("Time", point.timestamp), y: .value("Rx", point.netRxRate / 1024))
                                .foregroundStyle(by: .value("Direction", "Rx"))
                                .interpolationMethod(.catmullRom)
                            LineMark(x: .value("Time", point.timestamp), y: .value("Tx", point.netTxRate / 1024))
                                .foregroundStyle(by: .value("Direction", "Tx"))
                                .interpolationMethod(.catmullRom)
                        }
                    }
                    .chartForegroundStyleScale(["Rx": Tokens.Chart.networkRx, "Tx": Tokens.Chart.networkTx])
                    .chartLegend(position: .bottom)
                    .chartYAxisLabel("KiB/s")
                    .frame(height: 120)
                }

                PanelCard(title: "Disk I/O", icon: "storage") {
                    Chart {
                        ForEach(points, id: \.timestamp) { point in
                            LineMark(
                                x: .value("Time", point.timestamp), y: .value("Read", point.blockReadRate / 1024)
                            )
                            .foregroundStyle(by: .value("Op", "Read"))
                            .interpolationMethod(.catmullRom)
                            LineMark(
                                x: .value("Time", point.timestamp), y: .value("Write", point.blockWriteRate / 1024)
                            )
                            .foregroundStyle(by: .value("Op", "Write"))
                            .interpolationMethod(.catmullRom)
                        }
                    }
                    .chartForegroundStyleScale(["Read": Tokens.Chart.diskRead, "Write": Tokens.Chart.diskWrite])
                    .chartLegend(position: .bottom)
                    .chartYAxisLabel("KiB/s")
                    .frame(height: 120)
                }
            }
            .padding(Tokens.Spacing.md)
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .task(id: HistoryRequest(target: machine.name, window: window, visible: store.mainWindowVisible)) {
            if historyTarget != machine.name {
                historyTarget = machine.name
                stored = []
            }
            guard store.mainWindowVisible, window.needsStore, store.metrics != nil,
                let metricsStore = MetricsStore.shared
            else { return }
            let name = machine.name
            let range = window.duration
            while !Task.isCancelled {
                let points = await Task.detached(priority: .utility) {
                    metricsStore.history(.machine, name, range: range).points
                }.value
                guard !Task.isCancelled, name == machine.name else { return }
                stored = points.map(MachineSample.init)
                try? await Task.sleep(for: .seconds(60))
            }
        }
    }

    private func statTile(_ label: String, _ value: String, detail: String? = nil, icon: String) -> some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
            HStack(spacing: Tokens.Spacing.xs) {
                WorkspaceIcon(name: metricIcon(icon), size: 12, fallback: icon)
                Text(label)
            }
            .font(Tokens.Typography.metadata)
            .foregroundStyle(Tokens.Palette.secondary)
            Text(value)
                .font(Tokens.Typography.compactMetric)
                .foregroundStyle(Tokens.Palette.primary)
                .lineLimit(2)
                .truncationMode(.middle)
                .help(value)
                .textSelection(.enabled)
            if let detail {
                Text(detail)
                    .font(Tokens.Typography.micro.monospacedDigit())
                    .foregroundStyle(Tokens.Palette.secondary)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func metricIcon(_ symbol: String) -> String {
        switch symbol {
        case "memorychip": "memory"
        case "internaldrive": "storage"
        case "shippingbox": "container"
        case "list.number": "workloads"
        default: symbol
        }
    }
}
