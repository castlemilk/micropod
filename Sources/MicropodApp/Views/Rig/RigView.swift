import AppKit
import MicropodCore
import SwiftUI

/// The Rig tab: everything the menu bar summarises, in full. The hvf
/// machine, every container on it by job, start latency and failures, the
/// shared caches and the sealed Go store, storage, and what changed.
///
/// Each card is its own view that reads only what it draws, so a read
/// re-renders the cards it changed: the resource series redraw the
/// resource cards, not the cache matrix, the timeline and the scopes.
struct RigView: View {
    @Bindable var store: AppStore
    @State private var showStopped = false
    @State private var inspecting: RigInspectRequest?
    @State private var expanded: Set<String> = []
    @State private var selection: String?
    @State private var order = RigResourceOrder()
    @State private var allStopped = false

    private var monitor: RigMonitor { store.rig }
    private var controls: RigControls { store.rigControls }

    var body: some View {
        ScrollView {
            // Lazy: opening the tab builds the cards on screen (the header,
            // the machine, the resources); the cache matrix, the timeline
            // and the scopes below them are built when scrolled to.
            LazyVStack(alignment: .leading, spacing: Tokens.Spacing.xl) {
                RigTabHeader(monitor: monitor, machine: store.hvfMachine, controls: controls)
                RigTabMachine(monitor: monitor, machine: store.hvfMachine, controls: controls)
                RigTabEngineResources(monitor: monitor, controls: controls, machine: store.hvfMachine)
                RigTabContainers(
                    monitor: monitor, showStopped: $showStopped, expanded: $expanded, selection: $selection,
                    order: $order, allStopped: $allStopped, inspecting: $inspecting)
                RigTabStarts(monitor: monitor)
                RigRecommendationsSummaryCard(monitor: monitor) {
                    store.activeTab = .recommendations
                }
                RigTabCacheHealth(monitor: monitor)
                RigTabCaches(monitor: monitor, controls: controls)
                RigTabStorage(monitor: monitor)
                RigTabActivity(monitor: monitor)
            }
            .padding(Tokens.Spacing.xl)
            .frame(maxWidth: 1200, alignment: .leading)
            .frame(maxWidth: .infinity)
        }
        .background(Tokens.Palette.canvas)
        .onAppear { store.setRigTabVisible(true) }
        .onDisappear { store.setRigTabVisible(false) }
        .rigMachineConfirmation(controls)
        .rigResizeConfirmation(controls)
        .sheet(item: Binding(get: { controls.prunePreview }, set: { if $0 == nil { controls.cancelPrune() } })) {
            preview in
            RigPruneSheet(preview: preview, controls: controls)
        }
        .sheet(item: $inspecting) { request in
            RigContainerSheet(row: request.row, reader: monitor.reader, pane: request.pane)
        }
        .inspector(isPresented: detailPresented) {
            detailPane
                .inspectorColumnWidth(min: 340, ideal: 400, max: 560)
        }
    }

    // MARK: Resources

    private var detailPresented: Binding<Bool> {
        Binding(get: { selection != nil && monitor.resources.value != nil }, set: { if !$0 { selection = nil } })
    }

    @ViewBuilder private var detailPane: some View {
        if let id = selection {
            let snapshot = monitor.resources.value
            let row = snapshot?.containers.first { $0.id == id }.map {
                RigResourceRow.make($0, machineCPUs: nil, machineMemory: snapshot?.machine?.memoryBytes)
            }
            RigResourceDetailPane(
                containerID: id, row: row, reader: monitor.reader,
                guardPolicy: snapshot?.machine.flatMap { $0.hasPressureGuard ? $0.pressureGuard : nil },
                close: { selection = nil },
                inspect: { pane in
                    guard let row else { return }
                    inspecting = RigInspectRequest(
                        row: RigContainerRow(
                            id: row.id, name: row.name, image: row.image, state: row.state,
                            status: RigStatsFormat.state(row, now: Date()), age: nil, cores: row.cpu,
                            memoryBytes: row.memory, trust: row.trust, trustFromLabel: true,
                            scope: row.cacheScope.isEmpty ? nil : row.cacheScope, kind: row.kind, owner: row.project,
                            exitCode: Int(row.exitCode)),
                        pane: pane)
                }
            )
            .id(id)
        }
    }
}

/// The page header: the rig's health, Refresh, Copy status, logs, and troubleshoot menu.
struct RigTabHeader: View {
    let monitor: RigMonitor
    let machine: MachineModel
    let controls: RigControls

    var body: some View {
        let health = monitor.health(machine: machine)
        WorkspacePageHeader(
            title: "Rig",
            subtitle: "The hvf machine: \(health.indicator.title) · \(health.reasons.joined(separator: " · "))",
            icon: "microvm", fallback: "server.rack"
        ) {
            HStack(spacing: Tokens.Spacing.sm) {
                Button {
                    monitor.refreshNow()
                } label: {
                    Label("Refresh", systemImage: "arrow.clockwise")
                }
                Button {
                    Task { await controls.copyMachineStatus() }
                } label: {
                    Label("Copy status", systemImage: "doc.on.doc")
                }
                .disabled(controls.busy)
                .help("Copy `micropod machine status`")
                Menu {
                    ForEach(RigLogs.Kind.allCases) { kind in
                        Button(kind.title) { controls.openLog(kind) }
                    }
                    Divider()
                    Button("Reveal logs folder") { controls.revealLogs() }
                } label: {
                    Label("Logs", systemImage: "doc.text.magnifyingglass")
                }
                .fixedSize()
                Menu {
                    Button("Open Troubleshooting Guide…") {
                        DocsLinks.open(DocsLinks.uiTroubleshooting)
                    }
                    Button("Open Benchmarks & Perf Docs…") {
                        DocsLinks.open(DocsLinks.benchmarks)
                    }
                    Divider()
                    Button("Copy `micropod telemetry issues`") {
                        NSPasteboard.general.clearContents()
                        NSPasteboard.general.setString("micropod telemetry issues", forType: .string)
                    }
                    Button("Copy `micropod doctor`") {
                        NSPasteboard.general.clearContents()
                        NSPasteboard.general.setString("micropod doctor", forType: .string)
                    }
                } label: {
                    Label("Troubleshoot", systemImage: "questionmark.circle")
                }
                .fixedSize()
            }
        }
        if let message = controls.message {
            RigMessageLine(text: message, error: controls.messageIsError)
                .font(Tokens.Typography.body)
        }
    }
}

/// The machine card and the record's stale note.
private struct RigTabMachine: View {
    let monitor: RigMonitor
    let machine: MachineModel
    let controls: RigControls

    var body: some View {
        let now = Date()
        PanelCard(title: "Machine", icon: "microvm") {
            RigMachineCard(machine: machine, monitor: monitor, controls: controls, compact: false, now: now)
            if let error = monitor.record.error {
                RigStaleNote(error: error, since: monitor.record.updatedAt, now: now)
            }
            Text(
                "Start, stop and restart ask first and name every container a stop interrupts. Trust policy, the watchdog mode and host reach are not changed from here."
            )
            .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.tertiary)
        }
    }
}

/// The machine's resources and every container, from the engine's series,
/// else the containers by job from the listing.
private struct RigTabContainers: View {
    let monitor: RigMonitor
    @Binding var showStopped: Bool
    @Binding var expanded: Set<String>
    @Binding var selection: String?
    @Binding var order: RigResourceOrder
    @Binding var allStopped: Bool
    @Binding var inspecting: RigInspectRequest?

    var body: some View {
        let now = Date()
        if let snapshot = monitor.resources.value {
            resourcesCard(snapshot, now: now)
            resourceContainersCard(snapshot, now: now)
        } else {
            containersCard(now: now)
        }
    }

    private func resourcesCard(_ snapshot: RigResourceSnapshot, now: Date) -> some View {
        PanelCard(title: "Resources", icon: "activity") {
            RigMachineResourcesSection(snapshot: snapshot, now: now)
            if let error = monitor.resources.error {
                RigStaleNote(error: error, since: monitor.resources.updatedAt, now: now)
            }
        }
    }

    private func resourceContainersCard(_ snapshot: RigResourceSnapshot, now: Date) -> some View {
        let containers = monitor.containers.value ?? []
        let counts = RigContainerGrouping.counts(containers, capacity: monitor.capacity.value)
        return PanelCard(title: "Containers", icon: "container", subtitle: counts.summary) {
            HStack(spacing: Tokens.Spacing.sm) {
                if let limits = counts.limits {
                    Text(limits).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
                }
                Text(
                    "· stopped ones stay \(RigStatsFormat.minutes(snapshot.retainExitedSeconds)) after they exit · click a row for its charts"
                )
                .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.tertiary).lineLimit(1)
                Spacer()
                Toggle("Older stopped", isOn: $allStopped).toggleStyle(.checkbox)
                    .font(Tokens.Typography.metadata)
                    .help("Also list containers that stopped longer ago, or never started")
            }
            RigResourceList(
                snapshot: snapshot, now: now, selection: $selection, order: $order, allStopped: $allStopped)
        }
    }

    private func containersCard(now: Date) -> some View {
        let containers = monitor.containers.value ?? []
        let counts = RigContainerGrouping.counts(containers, capacity: monitor.capacity.value)
        let groups = RigContainerGrouping.groups(
            containers, capacity: monitor.capacity.value, usage: monitor.usage,
            defaultTrust: monitor.caches.value?.policy?.defaultTrust, now: now, includeStopped: showStopped)
        return PanelCard(title: "Containers", icon: "container", subtitle: counts.summary) {
            HStack {
                if let limits = counts.limits {
                    Text(limits).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
                }
                if let requested = counts.requestedMemoryBytes {
                    Text("· \(RigFormat.bytes(requested)) memory requested")
                        .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
                }
                Spacer()
                Toggle("Show stopped", isOn: $showStopped).toggleStyle(.checkbox)
                    .font(Tokens.Typography.metadata)
            }
            if let error = monitor.containers.error {
                RigStaleNote(error: error, since: monitor.containers.updatedAt, now: now)
            }
            if case .unsupported(let why) = monitor.engineStatsSupport {
                Text(
                    "This engine keeps no resource series (\(why)): CPU and memory are sampled from docker stats every 15 s instead, with no history."
                )
                .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.tertiary).lineLimit(2)
            }
            if groups.isEmpty {
                Text(monitor.containers.value == nil ? "Not listed yet." : "No containers.")
                    .font(Tokens.Typography.body).foregroundStyle(Tokens.Palette.secondary)
            }
            ForEach(groups) { group in
                DisclosureGroup(isExpanded: expandedBinding(group.id)) {
                    VStack(spacing: 0) {
                        RigContainerHeaderRow()
                        ForEach(group.rows) { row in
                            Divider()
                            RigContainerRowView(row: row) { inspecting = RigInspectRequest(row: row, pane: $0) }
                        }
                    }
                    .padding(.top, 4)
                } label: {
                    RigGroupLine(group: group)
                }
            }
        }
    }

    private func expandedBinding(_ id: String) -> Binding<Bool> {
        Binding(
            get: { expanded.contains(id) },
            set: { open in
                if open { expanded.insert(id) } else { expanded.remove(id) }
            })
    }
}

/// Start latency, teardown and the engine's failures.
private struct RigTabStarts: View {
    let monitor: RigMonitor

    var body: some View {
        let starts = RigStartFacts.make(capacity: monitor.capacity.value, metrics: monitor.metrics.value)
        PanelCard(title: "Starts and failures", icon: "activity") {
            Grid(alignment: .leading, horizontalSpacing: Tokens.Spacing.lg, verticalSpacing: Tokens.Spacing.xs) {
                gridRow("Start latency", starts.startLine ?? "—")
                gridRow("Slowest start", starts.maxMs.map { "\($0) ms" } ?? "—")
                gridRow("Starts since boot", starts.total.map(String.init) ?? "—")
                gridRow("In flight", starts.inFlight.map(String.init) ?? "—")
                gridRow("Teardown", "p50 \(starts.teardownP50 ?? "—") · p95 \(starts.teardownP95 ?? "—")")
                gridRow("Runtime failures", starts.runtimeFailures.map(String.init) ?? "—")
                gridRow("Engine 5xx", starts.serverErrors.map(String.init) ?? "—")
            }
            .font(Tokens.Typography.body.monospacedDigit())
            if !starts.recentErrors.isEmpty {
                Text("Recent engine errors").font(Tokens.Typography.metadata.weight(.semibold))
                    .foregroundStyle(Tokens.Palette.secondary)
                ForEach(starts.recentErrors, id: \.self) { line in
                    Text(line).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.danger)
                        .lineLimit(2).textSelection(.enabled)
                }
            }
        }
    }
}

/// The cache health matrix, the jobs by hour, the budget and the sealed Go
/// store: one report, drawn with the time it was built at, so a report the
/// monitor reuses redraws none of them.
private struct RigTabCacheHealth: View {
    let monitor: RigMonitor

    var body: some View {
        let (health, now) = monitor.cacheHealthBuilt(now: Date())
        cacheHealthCard(health, now: now)
        cacheTimelineCard(health, now: now)
        cacheBudgetCard(health, now: now)
        sealedCard(health, now: now)
    }

    private func cacheHealthCard(_ health: RigCacheHealthReport, now: Date) -> some View {
        PanelCard(
            title: "Cache health by workload", icon: "cache",
            subtitle:
                "Each CI workload (project and trust tier) against each kind of cache: what its latest job found, and the store's size now. Click a cell for its stores, jobs and skips."
        ) {
            RigCacheHealthSection(report: health, growth: monitor.cacheGrowth, now: now)
            if let error = monitor.caches.error {
                RigStaleNote(error: error, since: monitor.caches.updatedAt, now: Date())
            }
        }
    }

    private func cacheTimelineCard(_ health: RigCacheHealthReport, now: Date) -> some View {
        PanelCard(
            title: "Jobs by hour", icon: "activity",
            subtitle:
                "Each workload's jobs over the last 24 hours: the green share of an hour is the share of the cache stores they wanted that they found to attach."
        ) {
            RigCacheTimelineSection(monitor: monitor, report: health, now: now)
        }
    }

    private func cacheBudgetCard(_ health: RigCacheHealthReport, now: Date) -> some View {
        PanelCard(title: "Cache budget", icon: "storage") {
            RigCacheBudgetSection(budget: health.budget, now: now)
        }
    }

    private func sealedCard(_ health: RigCacheHealthReport, now: Date) -> some View {
        PanelCard(title: "Sealed Go build store", icon: "cache-pin") {
            RigSealedStoreSection(sealed: health.sealed, read: monitor.caches.value != nil, now: now)
        }
    }
}

/// The cache stores by scope and tool, and their guarded prunes.
private struct RigTabCaches: View {
    let monitor: RigMonitor
    let controls: RigControls

    var body: some View {
        let now = Date()
        let facts = RigCacheFacts.make(monitor.caches.value, now: now)
        PanelCard(title: "Cache stores and pruning", icon: "cache", subtitle: facts.totalLine) {
            if let unavailable = facts.unavailable {
                Text("No shared caches this boot: \(unavailable)").foregroundStyle(Tokens.Palette.warning)
            }
            Text(
                "L0 \(RigFormat.bytes(facts.l0Bytes)) · L1 \(RigFormat.bytes(facts.l1Bytes)) · \(facts.scopeCount ?? 0) scopes · \(facts.unitCount ?? 0) units · \(facts.inUse ?? 0) in use · \(facts.dirty ?? 0) dirty"
            )
            .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
            if let evictions = facts.evictions {
                Text(evictions).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
            }
            if let error = monitor.caches.error {
                RigStaleNote(error: error, since: monitor.caches.updatedAt, now: now)
            }
            if !facts.scopes.isEmpty {
                Text("By scope").font(Tokens.Typography.section)
                Grid(alignment: .leading, horizontalSpacing: Tokens.Spacing.md, verticalSpacing: 6) {
                    GridRow {
                        Text("Scope")
                        Text("Bytes").gridColumnAlignment(.trailing)
                        Text("Files").gridColumnAlignment(.trailing)
                        Text("Last used")
                        Text("In use")
                        Text("Tools")
                        Text("")
                    }
                    .font(Tokens.Typography.metadata.weight(.semibold)).foregroundStyle(Tokens.Palette.secondary)
                    ForEach(facts.scopes) { scope in
                        GridRow {
                            Text(scope.scope).lineLimit(1).truncationMode(.middle).textSelection(.enabled)
                                .frame(maxWidth: 260, alignment: .leading)
                            Text(RigFormat.bytes(scope.bytes))
                            Text(scope.files.formatted())
                            Text(RigFormat.ago(scope.lastUsed, now: now))
                            Text(scope.readers.map { "\($0) readers" } ?? "\(scope.inUse) of \(scope.units)")
                                .foregroundStyle(scope.inUse > 0 ? Tokens.Palette.accentText : Tokens.Palette.secondary)
                            Text(scope.tools.joined(separator: ", ")).lineLimit(1).truncationMode(.tail)
                                .foregroundStyle(Tokens.Palette.tertiary).frame(maxWidth: 220, alignment: .leading)
                            Button("Prune…") { controls.previewPrune(scope: scope.scope) }
                                .controlSize(.small).disabled(controls.busy)
                                .help(
                                    "Preview what a prune of \(scope.scope) removes; nothing is removed until you confirm"
                                )
                        }
                        .font(Tokens.Typography.metadata.monospacedDigit())
                    }
                }
            }
            if !facts.tools.isEmpty {
                Text("By tool").font(Tokens.Typography.section)
                Grid(alignment: .leading, horizontalSpacing: Tokens.Spacing.lg, verticalSpacing: 4) {
                    ForEach(facts.tools) { tool in
                        GridRow {
                            Text(tool.kind)
                            Text(RigFormat.bytes(tool.bytes))
                            Text("\(tool.files.formatted()) files")
                            Text("\(tool.units) units · \(tool.inUse) in use").foregroundStyle(Tokens.Palette.secondary)
                        }
                        .font(Tokens.Typography.metadata.monospacedDigit())
                    }
                }
            }
            if !facts.l0Units.isEmpty {
                Text("Shared L0 stores").font(Tokens.Typography.section)
                ForEach(facts.l0Units, id: \.unit) { unit in
                    Text(
                        "\(unit.scope)/\(unit.unit) · \(RigFormat.bytes(unit.bytes)) · \((unit.files ?? 0).formatted()) files\(unit.inUse == true ? " · in use" : "")"
                    )
                    .font(Tokens.Typography.metadata.monospacedDigit())
                }
            }
        }
    }
}

/// BuildKit, images, volumes and writable layers from `/system/df`.
private struct RigTabStorage: View {
    let monitor: RigMonitor

    var body: some View {
        let storage = RigStorageFacts.make(monitor.diskUsage.value)
        PanelCard(title: "Storage", icon: "storage") {
            Grid(alignment: .leading, horizontalSpacing: Tokens.Spacing.lg, verticalSpacing: Tokens.Spacing.xs) {
                gridRow(
                    "BuildKit cache",
                    "\(RigFormat.bytes(storage.buildBytes)) · \(storage.buildRecords ?? 0) records · \(storage.buildInUse ?? 0) in use"
                )
                gridRow("Images", "\(storage.images ?? 0) · layers \(RigFormat.bytes(storage.layersBytes))")
                gridRow("Volumes", "\(storage.volumes ?? 0) · \(RigFormat.bytes(storage.volumesBytes))")
                gridRow("Writable layers", RigFormat.bytes(storage.writableBytes))
            }
            .font(Tokens.Typography.body.monospacedDigit())
            Text(
                monitor.diskUsage.updatedAt.map {
                    "Read \(RigFormat.ago($0, now: Date())) from /system/df (every 2 minutes while shown)."
                }
                    ?? (monitor.diskUsage.error ?? "Not read yet.")
            )
            .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.tertiary)
        }
    }
}

/// What changed since the monitor started, and the engine's counters.
private struct RigTabActivity: View {
    let monitor: RigMonitor

    var body: some View {
        PanelCard(
            title: "Activity", icon: "activity", subtitle: RigActivityDiff.countersLine(metrics: monitor.metrics.value)
        ) {
            if monitor.activity.isEmpty {
                Text("Nothing has changed since Micropod started watching.").font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.secondary)
            }
            ForEach(monitor.activity.prefix(40)) { entry in
                RigActivityLine(entry: entry)
            }
        }
    }
}

private func gridRow(_ title: String, _ value: String) -> some View {
    GridRow {
        Text(title).foregroundStyle(Tokens.Palette.secondary)
        Text(value).textSelection(.enabled)
    }
}

// MARK: - Container rows

private struct RigContainerHeaderRow: View {
    var body: some View {
        HStack(spacing: Tokens.Spacing.md) {
            Text("Name").frame(minWidth: 180, maxWidth: .infinity, alignment: .leading)
            Text("Image").frame(width: 200, alignment: .leading)
            Text("Age").frame(width: 70, alignment: .trailing)
            Text("CPU").frame(width: 60, alignment: .trailing)
            Text("Memory").frame(width: 80, alignment: .trailing)
            Text("Trust · scope").frame(width: 220, alignment: .leading)
            Text("").frame(width: 120)
        }
        .font(Tokens.Typography.metadata.weight(.semibold)).foregroundStyle(Tokens.Palette.secondary)
        .padding(.vertical, 4)
    }
}

/// A container's logs or inspect document, asked for from its row.
struct RigInspectRequest: Identifiable {
    let row: RigContainerRow
    let pane: RigContainerSheet.Pane
    var id: String { row.id + pane.rawValue }
}

private struct RigContainerRowView: View {
    let row: RigContainerRow
    let inspect: (RigContainerSheet.Pane) -> Void

    var body: some View {
        HStack(spacing: Tokens.Spacing.md) {
            VStack(alignment: .leading, spacing: 1) {
                Text(row.name).lineLimit(1).truncationMode(.middle).textSelection(.enabled)
                Text(row.state == "running" ? (row.kind ?? "running") : row.status)
                    .font(.system(size: 10))
                    .foregroundStyle(
                        row.exitCode.map { $0 != 0 } == true ? Tokens.Palette.danger : Tokens.Palette.tertiary)
            }
            .frame(minWidth: 180, maxWidth: .infinity, alignment: .leading)
            Text(row.image).lineLimit(1).truncationMode(.middle).frame(width: 200, alignment: .leading)
                .help(row.image)
            Text(row.age.map(RigFormat.duration) ?? "—").frame(width: 70, alignment: .trailing)
            Text(RigFormat.cores(row.cores)).frame(width: 60, alignment: .trailing)
            Text(row.memoryBytes.map { RigFormat.bytes($0) } ?? "—").frame(width: 80, alignment: .trailing)
            Text("\(row.trust)\(row.trustFromLabel ? "" : " (default)")\(row.scope.map { " · \($0)" } ?? "")")
                .lineLimit(1).truncationMode(.middle).frame(width: 220, alignment: .leading)
                .foregroundStyle(Tokens.Palette.secondary)
            HStack(spacing: 4) {
                Button("Logs") { inspect(.logs) }
                Button("Inspect") { inspect(.inspect) }
            }
            .controlSize(.small).frame(width: 120)
        }
        .font(Tokens.Typography.metadata.monospacedDigit())
        .padding(.vertical, 5)
    }
}

// MARK: - Prune

/// What a prune of one scope removes, from the inventory already read, and
/// the one button that sends it.
struct RigPruneSheet: View {
    let preview: RigPrunePreview
    let controls: RigControls
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            Text("Prune \(preview.scope)?").font(Tokens.Typography.pageTitle)
            Text(
                "Removes \(preview.evict.count) unit(s), \(RigFormat.bytes(preview.freedBytes)) and \(preview.freedFiles.formatted()) files. "
                    + "Previewed from the inventory read \(RigFormat.ago(preview.readAt, now: Date())); the engine checks each unit's lock again and skips one a job holds."
            )
            .foregroundStyle(Tokens.Palette.secondary).fixedSize(horizontal: false, vertical: true)
            if preview.shared {
                Label(
                    "Every job reads this scope. Pruning it makes every job fetch these dependencies again.",
                    systemImage: "exclamationmark.triangle"
                )
                .foregroundStyle(Tokens.Palette.warning)
            }
            ScrollView {
                VStack(alignment: .leading, spacing: 4) {
                    ForEach(preview.evict) { item in
                        Text(
                            "Remove \(item.unit) (\(item.kind)) · \(RigFormat.bytes(item.bytes)) · last written \(RigFormat.ago(item.lastUsed, now: Date()))"
                        )
                    }
                    ForEach(preview.skippedInUse) { item in
                        Text("Keep \(item.unit): in use").foregroundStyle(Tokens.Palette.secondary)
                    }
                    ForEach(preview.skippedDirty) { item in
                        Text("Keep \(item.unit): not synced yet (dirty)").foregroundStyle(Tokens.Palette.secondary)
                    }
                    if preview.beyondLimit > 0 {
                        Text(
                            "\(preview.beyondLimit) more unit(s) are past the \(RigPruneGuard.maxUnits)-unit limit of one prune."
                        )
                        .foregroundStyle(Tokens.Palette.secondary)
                    }
                }
                .font(Tokens.Typography.metadata.monospacedDigit())
                .frame(maxWidth: .infinity, alignment: .leading)
            }
            .frame(minHeight: 120, maxHeight: 260)
            HStack {
                Spacer()
                Button("Cancel", role: .cancel) {
                    controls.cancelPrune()
                    dismiss()
                }
                .keyboardShortcut(.cancelAction)
                Button("Prune \(preview.evict.count) unit(s)", role: .destructive) {
                    let confirmed = preview
                    dismiss()
                    Task { await controls.confirmPrune(confirmed) }
                }
                .disabled(!preview.canPrune)
            }
        }
        .padding(Tokens.Spacing.xl)
        .frame(width: 560)
    }
}
