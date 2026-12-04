import AppKit
import MicropodCore
import SwiftUI

/// The menu-bar panel for a rig whose workloads run in the hvf machine:
/// the machine, the containers on it by job, start latency, the caches and
/// what changed. Keep this root a plain VStack with bounded lists:
/// MenuBarExtra needs a bounded fitting height.
///
/// Each section is its own view that reads only what it draws, so a read
/// re-renders the sections it changed (the listing: the header and the
/// containers; the resource series: the containers) and not the panel.
struct RigMenuBarPanel: View {
    @Bindable var store: AppStore
    /// Opens the main window on a tab and closes the panel.
    let open: (AppStore.ActiveTab) -> Void

    static let groupsShown = 4
    /// Two: the caches' health line took the third one's height (seeds and
    /// failures are in it), and the panel's height stays bounded.
    static let activityShown = 2

    private var monitor: RigMonitor { store.rig }
    private var controls: RigControls { store.rigControls }
    private var machine: MachineModel { store.hvfMachine }

    var body: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            RigPanelHeader(monitor: monitor, machine: machine, controls: controls, open: open)
            RigMachineCard(machine: machine, monitor: monitor, controls: controls, compact: true)
            RigPanelContainers(monitor: monitor, open: open)
            RigPanelCaches(monitor: monitor, open: open)
            RigPanelActivity(monitor: monitor)
            RigPanelFooter(controls: controls, open: open)
        }
        .rigMachineConfirmation(controls)
    }
}

/// The panel's title, the rig's health and its refresh and more menus.
private struct RigPanelHeader: View {
    let monitor: RigMonitor
    let machine: MachineModel
    let controls: RigControls
    let open: (AppStore.ActiveTab) -> Void

    var body: some View { header }

    private var header: some View {
        let health = monitor.health(machine: machine)
        return HStack(spacing: Tokens.Spacing.md) {
            BrandMark(size: 32)
            VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                Text(AppInstance.marker.map { "Micropod \($0)" } ?? "Micropod")
                    .font(.system(size: 16, weight: .semibold))
                    .foregroundStyle(Tokens.Palette.primary)
                HStack(spacing: Tokens.Spacing.xs) {
                    Image(systemName: health.indicator.symbol).font(.system(size: 7, weight: .bold))
                        .foregroundStyle(health.indicator.color)
                    Text(headerLine(health)).font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.secondary).lineLimit(1).truncationMode(.tail)
                }
                .accessibilityElement(children: .combine)
                .help(health.reasons.joined(separator: "\n"))
            }
            Spacer(minLength: Tokens.Spacing.xs)
            Button {
                monitor.refreshNow()
            } label: {
                Image(systemName: "arrow.clockwise").frame(width: 28, height: 28).contentShape(Rectangle())
            }
            .buttonStyle(.plain).foregroundStyle(Tokens.Palette.secondary)
            .subtleHoverSurface(cornerRadius: Tokens.Radius.sm)
            .help("Read the machine again").accessibilityLabel("Refresh")
            overflowMenu
        }
    }

    private func headerLine(_ health: RigHealth) -> String {
        "Rig \(health.indicator.title) · \(health.reasons.first ?? machine.headline.lowercased())"
    }

    private var overflowMenu: some View {
        Menu {
            Button("Copy `micropod machine status`", systemImage: "doc.on.doc") {
                Task { await controls.copyMachineStatus() }
            }
            Divider()
            ForEach(RigLogs.Kind.allCases) { kind in
                Button("Open \(kind.title.lowercased())", systemImage: "doc.text.magnifyingglass") {
                    controls.openLog(kind)
                }
            }
            Button("Reveal logs folder", systemImage: "folder") { controls.revealLogs() }
            Divider()
            Button("Open rig details", systemImage: "macwindow") { open(.rig) }
            Button("Settings…", systemImage: "gearshape") { open(.settings) }
            Divider()
            Button("Quit Micropod", systemImage: "power") { NSApp.terminate(nil) }
        } label: {
            Image(systemName: "ellipsis").frame(width: 28, height: 28).contentShape(Rectangle())
        }
        .menuStyle(.borderlessButton).menuIndicator(.hidden).fixedSize()
        .subtleHoverSurface(cornerRadius: Tokens.Radius.sm)
        .help("Logs, status and more").accessibilityLabel("More actions")
    }
}

/// The containers on the machine by job, its resources and start latency.
private struct RigPanelContainers: View {
    let monitor: RigMonitor
    let open: (AppStore.ActiveTab) -> Void

    var body: some View { containersSection(now: Date()) }

    private func containersSection(now: Date) -> some View {
        let containers = monitor.containers.value ?? []
        let counts = RigContainerGrouping.counts(containers, capacity: monitor.capacity.value)
        let groups = RigContainerGrouping.groups(
            containers, capacity: monitor.capacity.value, usage: monitor.usage,
            defaultTrust: monitor.caches.value?.policy?.defaultTrust, now: now)
        let starts = RigStartFacts.make(capacity: monitor.capacity.value, metrics: monitor.metrics.value)
        return VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
            RigSectionHeading(title: "Containers", icon: "container") {
                Button("View all") { open(.rig) }
                    .buttonStyle(.plain).foregroundStyle(Tokens.Palette.accentText)
                    .help("Open every container on the machine")
            }
            RigCard {
                VStack(alignment: .leading, spacing: 6) {
                    if monitor.containers.value == nil {
                        RigPlaceholder(
                            text: monitor.engineReachable
                                ? (monitor.containers.error ?? "Listing the machine's containers…")
                                : "The machine's engine is not serving")
                    } else {
                        HStack(spacing: 6) {
                            Text(
                                monitor.resources.value != nil && !groups.isEmpty
                                    ? "\(counts.summary) · \(groups.count) job\(groups.count == 1 ? "" : "s")"
                                    : counts.summary
                            )
                            .foregroundStyle(Tokens.Palette.primary)
                            Spacer(minLength: 4)
                            if let headroom = counts.headroom {
                                Text("room for \(headroom)").foregroundStyle(Tokens.Palette.tertiary)
                                    .help(counts.limits ?? "")
                            }
                        }
                        .font(Tokens.Typography.metadata.monospacedDigit())
                        if let error = monitor.containers.error {
                            RigStaleNote(error: error, since: monitor.containers.updatedAt, now: now)
                        }
                        if let snapshot = monitor.resources.value {
                            // The engine's series: the machine's sparklines and
                            // the busiest containers stand in for the job lines
                            // (every job is in Rig details).
                            Divider()
                            RigResourcePanelContent(snapshot: snapshot)
                                .help(groups.map { "\($0.title): \($0.running) running" }.joined(separator: "\n"))
                        } else if groups.isEmpty {
                            Text("No containers running").font(Tokens.Typography.metadata)
                                .foregroundStyle(Tokens.Palette.secondary).padding(.vertical, 4)
                        } else {
                            VStack(spacing: 0) {
                                ForEach(
                                    Array(groups.prefix(RigMenuBarPanel.groupsShown).enumerated()), id: \.element.id
                                ) {
                                    index, group in
                                    if index > 0 { Divider() }
                                    RigGroupLine(group: group)
                                }
                            }
                            if groups.count > RigMenuBarPanel.groupsShown {
                                let rest = groups.dropFirst(RigMenuBarPanel.groupsShown)
                                Text(
                                    "+\(rest.count) more job\(rest.count == 1 ? "" : "s") · \(rest.reduce(0) { $0 + $1.running }) running"
                                )
                                .font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.tertiary)
                            }
                        }
                    }
                    if let line = starts.startLine {
                        Divider()
                        HStack(spacing: 6) {
                            Text("Starts").foregroundStyle(Tokens.Palette.secondary)
                            Text(line).foregroundStyle(Tokens.Palette.primary).lineLimit(1)
                            Spacer(minLength: 2)
                            if let failures = starts.runtimeFailures {
                                Text("\(failures) failed").foregroundStyle(
                                    failures > 0 ? Tokens.Palette.danger : Tokens.Palette.tertiary)
                            }
                        }
                        .font(Tokens.Typography.micro.monospacedDigit())
                        .help(
                            "Start latency over the engine's latest starts (create to process running). Teardown \(starts.teardownP50 ?? "—") p50, \(starts.teardownP95 ?? "—") p95."
                        )
                    }
                }
            }
        }
    }
}

/// The shared caches, the sealed Go store, storage and the caches' health.
private struct RigPanelCaches: View {
    let monitor: RigMonitor
    let open: (AppStore.ActiveTab) -> Void

    var body: some View { cachesSection(now: Date()) }

    private func cachesSection(now: Date) -> some View {
        let facts = RigCacheFacts.make(monitor.caches.value, now: now)
        let storage = RigStorageFacts.make(monitor.diskUsage.value)
        return VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
            RigSectionHeading(title: "Caches", icon: "cache") {
                Button("Manage") { open(.rig) }
                    .buttonStyle(.plain).foregroundStyle(Tokens.Palette.accentText)
                    .help("Scopes, tools, the sealed Go store, and pruning")
            }
            RigCard {
                VStack(alignment: .leading, spacing: 5) {
                    if let unavailable = facts.unavailable {
                        RigPlaceholder(text: "No shared caches this boot: \(unavailable)")
                    } else if let total = facts.totalLine {
                        RigValueRow(title: "Shared caches", value: total)
                            .help(
                                "L0 \(RigFormat.bytes(facts.l0Bytes)) · L1 \(RigFormat.bytes(facts.l1Bytes)) · \(facts.inUse ?? 0) of \(facts.unitCount ?? 0) units in use"
                            )
                        if let utilization = facts.utilization {
                            ProgressView(value: utilization).progressViewStyle(.linear)
                                .tint(utilization > 0.9 ? Tokens.Palette.warning : Tokens.Palette.accent)
                                .accessibilityLabel("Cache budget used")
                                .accessibilityValue("\(Int(utilization * 100)) percent")
                        }
                        if let sealed = facts.sealed {
                            RigValueRow(title: "Sealed Go", value: sealedLine(sealed))
                                .help(sealedHelp(sealed))
                        }
                    } else {
                        RigPlaceholder(
                            text: monitor.caches.error
                                ?? (monitor.engineReachable
                                    ? "Reading the cache inventory…" : "The machine's engine is not serving"))
                    }
                    if storage.buildBytes != nil || storage.images != nil {
                        RigValueRow(
                            title: "BuildKit · images · volumes",
                            value:
                                "\(RigFormat.bytes(storage.buildBytes)) · \(RigFormat.bytes(storage.layersBytes)) · \(RigFormat.bytes(storage.volumesBytes))"
                        )
                        .help(
                            "BuildKit cache \(storage.buildRecords ?? 0) records; \(storage.images ?? 0) images; \(storage.volumes ?? 0) volumes (/system/df, read every 2 minutes while shown)."
                        )
                    }
                    if let error = monitor.caches.error, monitor.caches.value != nil {
                        RigStaleNote(error: error, since: monitor.caches.updatedAt, now: now)
                    }
                    if facts.unavailable == nil, monitor.caches.value != nil {
                        Divider()
                        RigCacheHealthCompact(report: monitor.cacheHealth(now: now))
                            .help("Cache health by workload: open Rig details for the matrix")
                    }
                }
            }
        }
    }

    private func sealedLine(_ sealed: RigSealedFacts) -> String {
        var parts: [String] = []
        if let used = sealed.usedBytes {
            parts.append("\(RigFormat.bytes(used))\(sealed.maxBytes.map { " / \(RigFormat.bytes($0))" } ?? "")")
        }
        if sealed.queued > 0 { parts.append("\(sealed.queued) queued") }
        if !sealed.failed.isEmpty { parts.append("\(sealed.failed.count) failed") }
        return parts.isEmpty ? sealed.mode : parts.joined(separator: " · ")
    }

    private func sealedHelp(_ sealed: RigSealedFacts) -> String {
        var lines = ["Mode \(sealed.mode)"]
        lines += sealed.toolchains.map {
            "\($0.pinned ? "Pinned" : "Not pinned"): \($0.goVersion ?? "?") \($0.reference)"
        }
        lines.append(
            "\(sealed.published) batch(es) published, last \(sealed.lastPublish.map(RigFormat.clock) ?? "never")")
        for failure in sealed.failed.prefix(3) { lines.append("Failed: \(failure.what): \(failure.reason)") }
        return lines.joined(separator: "\n")
    }
}

/// What changed lately: the newest entries, when there are any.
private struct RigPanelActivity: View {
    let monitor: RigMonitor

    var body: some View {
        if !monitor.activity.isEmpty {
            VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                Text("Recent activity").font(Tokens.Typography.metadata.weight(.semibold))
                    .foregroundStyle(Tokens.Palette.secondary)
                ForEach(monitor.activity.prefix(RigMenuBarPanel.activityShown)) { entry in
                    RigActivityLine(entry: entry)
                }
            }
        }
    }
}

/// The last control's outcome, Rig details and Copy status.
private struct RigPanelFooter: View {
    let controls: RigControls
    let open: (AppStore.ActiveTab) -> Void

    var body: some View {
        if let message = controls.message { RigMessageLine(text: message, error: controls.messageIsError) }
        bottomActions
    }

    private var bottomActions: some View {
        HStack(spacing: Tokens.Spacing.sm) {
            Button {
                open(.rig)
            } label: {
                HStack(spacing: Tokens.Spacing.xs) {
                    WorkspaceIcon(name: "microvm", size: 14, fallback: "server.rack")
                    Text("Rig details")
                }
                .frame(maxWidth: .infinity)
            }
            .buttonStyle(.borderedProminent).tint(Tokens.Palette.action)
            Button {
                Task { await controls.copyMachineStatus() }
            } label: {
                HStack(spacing: Tokens.Spacing.xs) {
                    Image(systemName: "doc.on.doc")
                    Text("Copy status")
                }
                .frame(maxWidth: .infinity)
            }
            .buttonStyle(.bordered).disabled(controls.busy)
            .help("Copy `micropod machine status` to the clipboard")
        }
        .controlSize(.regular)
    }
}

// MARK: - Machine card

/// The machine, its facts and its guarded Start, Stop and Restart.
struct RigMachineCard: View {
    @Bindable var machine: MachineModel
    let monitor: RigMonitor
    let controls: RigControls
    var compact: Bool
    /// The clock the facts' ages are told against; nil: when drawn.
    var now: Date? = nil

    /// The facts the menu bar shows; the Rig tab shows all of them.
    static let compactFacts: Set<String> = ["Payload", "Engine", "Uptime", "Watchdog", "Host reach", "Compute"]

    var body: some View {
        let now = now ?? Date()
        let facts = RigMachineFacts.make(
            status: machine.status, record: monitor.record.value, update: monitor.update.value,
            version: monitor.version.value, capacity: monitor.capacity.value, now: now)
        let shown = compact ? facts.filter { Self.compactFacts.contains($0.label) } : facts
        VStack(alignment: .leading, spacing: compact ? 5 : 7) {
            HStack(spacing: Tokens.Spacing.sm) {
                StatusDot(color: machine.color, size: 8, active: machine.transitioning)
                Text(machine.headline).font(.system(size: 12, weight: .semibold))
                    .foregroundStyle(Tokens.Palette.primary).lineLimit(1).fixedSize()
                Spacer(minLength: Tokens.Spacing.xs)
                actions
            }
            if machine.needsSetup {
                MachineSetupView(machine: machine, compact: true)
            } else if let reason = machine.reason {
                Text(reason).font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.danger)
                    .lineLimit(2).truncationMode(.tail).help(reason)
            }
            ForEach(shown) { fact in
                RigFactRow(fact: fact, compact: compact)
            }
        }
        .padding(.horizontal, Tokens.Spacing.md).padding(.vertical, Tokens.Spacing.sm)
        .frame(maxWidth: .infinity, alignment: .leading)
        .cardSurface(cornerRadius: Tokens.Radius.lg, fillOpacity: 1)
    }

    @ViewBuilder private var actions: some View {
        HStack(spacing: Tokens.Spacing.xs) {
            if machine.canStart {
                Button("Start…") { Task { await controls.requestMachine(.start) } }
                    .accessibilityLabel("Start the machine")
            }
            if machine.canRestart {
                Button("Restart…") { Task { await controls.requestMachine(.restart) } }
                    .accessibilityLabel("Restart the machine")
            }
            if machine.canStop {
                Button("Stop…") { Task { await controls.requestMachine(.stop) } }
                    .accessibilityLabel("Stop the machine")
            }
        }
        .buttonStyle(.bordered).controlSize(.small).disabled(controls.busy)
        .help("Asks first, naming every running container it would stop")
    }
}

extension View {
    /// The machine confirmation: it names every container a stop or restart
    /// interrupts, and sends only on the destructive button.
    func rigMachineConfirmation(_ controls: RigControls) -> some View {
        modifier(RigMachineConfirmation(controls: controls))
    }
}

private struct RigMachineConfirmation: ViewModifier {
    @Bindable var controls: RigControls

    func body(content: Content) -> some View {
        content.confirmationDialog(
            controls.machinePlan?.title ?? "", isPresented: presented, titleVisibility: .visible,
            presenting: controls.machinePlan
        ) { plan in
            Button(plan.confirmLabel, role: plan.action == .start ? nil : .destructive) {
                Task { await controls.confirmMachine(plan) }
            }
            Button("Cancel", role: .cancel) { controls.cancelMachine() }
        } message: { plan in
            Text(plan.message)
        }
    }

    private var presented: Binding<Bool> {
        Binding(get: { controls.machinePlan != nil }, set: { if !$0 { controls.cancelMachine() } })
    }
}

// MARK: - Small pieces

struct RigFactRow: View {
    let fact: RigFact
    var compact = true

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            Text(fact.label).foregroundStyle(Tokens.Palette.secondary)
                .frame(width: compact ? 74 : 110, alignment: .leading)
            Text(fact.value).foregroundStyle(color).lineLimit(compact ? 1 : 3).truncationMode(.tail)
                .textSelection(.enabled)
            Spacer(minLength: 0)
        }
        .font(.system(size: compact ? 10 : 12).monospacedDigit())
        .help(fact.detail ?? fact.value)
        .accessibilityElement(children: .combine)
    }

    private var color: Color {
        switch fact.tone {
        case .normal: Tokens.Palette.primary
        case .good: Tokens.Palette.success
        case .warning: Tokens.Palette.warning
        case .danger: Tokens.Palette.danger
        }
    }
}

struct RigGroupLine: View {
    let group: RigContainerGroup

    var body: some View {
        HStack(spacing: 8) {
            WorkspaceIconTile(
                name: "container", size: 24, iconSize: 14, color: Tokens.Palette.accentText, fallback: "shippingbox")
            VStack(alignment: .leading, spacing: 1) {
                Text(group.title).font(.system(size: 11, weight: .medium))
                    .foregroundStyle(Tokens.Palette.primary).lineLimit(1).truncationMode(.middle)
                Text(subtitle).font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.tertiary).lineLimit(1)
                    .truncationMode(.tail)
            }
            Spacer(minLength: 4)
            VStack(alignment: .trailing, spacing: 1) {
                Text(group.cores.map { "\(RigFormat.cores($0)) cores" } ?? "— cores")
                Text(group.memoryBytes.map { RigFormat.bytes($0) } ?? "—")
            }
            .font(Tokens.Typography.micro.monospacedDigit()).foregroundStyle(Tokens.Palette.secondary)
            .fixedSize(horizontal: true, vertical: false)
        }
        .frame(height: 36)
        .accessibilityElement(children: .combine)
        .help(
            group.rows.map { "\($0.name) · \($0.image) · \($0.trust)\($0.scope.map { " · \($0)" } ?? "")" }.joined(
                separator: "\n"))
    }

    private var subtitle: String {
        var parts: [String] = []
        let count = group.familyRunning ?? group.running
        parts.append("\(count) running")
        if let subtitle = group.subtitle { parts.append(subtitle) }
        if let row = group.rows.first {
            parts.append(row.trust)
            if let scope = row.scope { parts.append(scope) }
        }
        return parts.joined(separator: " · ")
    }
}

struct RigActivityLine: View {
    let entry: RigActivity

    var body: some View {
        HStack(spacing: Tokens.Spacing.sm) {
            Image(
                systemName: entry.level == .error
                    ? "exclamationmark.circle" : entry.level == .success ? "checkmark.circle" : "clock"
            )
            .font(Tokens.Typography.micro)
            .foregroundStyle(entry.level == .error ? Tokens.Palette.danger : Tokens.Palette.tertiary).frame(width: 12)
            Text(entry.message).lineLimit(1).truncationMode(.tail)
            Spacer(minLength: Tokens.Spacing.xs)
            Text(entry.at.formatted(.relative(presentation: .named)))
                .foregroundStyle(Tokens.Palette.tertiary).fixedSize(horizontal: true, vertical: false)
        }
        .font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.secondary)
        .help(entry.message).accessibilityElement(children: .combine)
    }
}

struct RigSectionHeading<Action: View>: View {
    let title: String
    let icon: String
    @ViewBuilder var action: () -> Action

    var body: some View {
        HStack(spacing: Tokens.Spacing.xs) {
            WorkspaceIcon(name: icon, size: 14, fallback: "square.stack.3d.up")
                .foregroundStyle(Tokens.Palette.secondary)
            Text(title).fontWeight(.semibold).foregroundStyle(Tokens.Palette.secondary)
            Spacer(minLength: Tokens.Spacing.xs)
            action()
        }
        .font(Tokens.Typography.metadata)
    }
}

struct RigCard<Content: View>: View {
    @ViewBuilder var content: () -> Content

    var body: some View {
        content().padding(.horizontal, Tokens.Spacing.md).padding(.vertical, Tokens.Spacing.sm)
            .frame(maxWidth: .infinity, alignment: .leading)
            .cardSurface(cornerRadius: Tokens.Radius.lg, fillOpacity: 1)
    }
}

struct RigValueRow: View {
    let title: String
    let value: String

    var body: some View {
        HStack(spacing: 4) {
            Text(title).foregroundStyle(Tokens.Palette.secondary).lineLimit(1)
            Spacer(minLength: 2)
            Text(value).fontWeight(.medium).monospacedDigit().foregroundStyle(Tokens.Palette.primary).lineLimit(1)
                .truncationMode(.head)
        }
        .font(Tokens.Typography.metadata)
        .accessibilityElement(children: .combine)
    }
}

struct RigPlaceholder: View {
    let text: String

    var body: some View {
        Text(text).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
            .lineLimit(2).padding(.vertical, 4)
    }
}

/// A source whose last read failed while an older answer is shown.
struct RigStaleNote: View {
    let error: String
    let since: Date?
    let now: Date

    var body: some View {
        Text("Stale (\(RigFormat.ago(since, now: now))): \(error)")
            .font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.warning).lineLimit(1).truncationMode(.tail)
            .help(error)
    }
}

struct RigMessageLine: View {
    let text: String
    let error: Bool

    var body: some View {
        Label(text, systemImage: error ? "exclamationmark.triangle" : "checkmark.circle")
            .font(Tokens.Typography.micro).foregroundStyle(error ? Tokens.Palette.danger : Tokens.Palette.success)
            .lineLimit(3).textSelection(.enabled)
    }
}
