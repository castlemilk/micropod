import AppKit
import MicropodCore
import SwiftUI

/// The menu-bar panel for a rig whose workloads run in the hvf machine: its
/// state, three meters, the busiest containers and Rig details; the machine,
/// the caches and what changed are a line each that opens. Whatever needs a
/// look is a notice, never behind a line. Keep this root a plain VStack with
/// bounded lists: MenuBarExtra needs a bounded fitting height.
///
/// Each part is its own view that reads only what it draws, so a read
/// re-renders the parts it changed (the listing: the header and the
/// containers) and not the panel.
struct RigMenuBarPanel: View {
    @Bindable var store: AppStore
    /// Opens the main window on a tab and closes the panel.
    let open: (AppStore.ActiveTab) -> Void
    @State private var section: PanelSection?

    static let activityShown = 4

    private var monitor: RigMonitor { store.rig }
    private var controls: RigControls { store.rigControls }
    private var machine: MachineModel { store.hvfMachine }

    var body: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            RigPanelHeader(monitor: monitor, machine: machine, controls: controls, open: open)
            RigPanelNotices(monitor: monitor, machine: machine, controls: controls, open: open)
            RigPanelMeters(monitor: monitor, machine: machine)
            RigPanelContainers(monitor: monitor, controls: controls, open: open)
            if machine.needsSetup {
                MachineSetupView(machine: machine, compact: true)
            } else {
                VStack(alignment: .leading, spacing: 0) {
                    RigPanelMachine(monitor: monitor, machine: machine, controls: controls, section: $section)
                    RigPanelCaches(monitor: monitor, section: $section, open: open)
                    RigPanelActivity(monitor: monitor, section: $section)
                }
                .overlay(alignment: .top) { Divider().offset(y: -Tokens.Spacing.sm) }
            }
            RigPanelFooter(machine: machine, controls: controls, open: open)
        }
        .rigMachineConfirmation(controls)
    }
}

/// The gauge, how many run and how the rig is.
private struct RigPanelHeader: View {
    let monitor: RigMonitor
    let machine: MachineModel
    let controls: RigControls
    let open: (AppStore.ActiveTab) -> Void

    var body: some View {
        let health = monitor.health(machine: machine)
        PanelHeader(
            indicator: health.indicator, levels: MenuBarLevels(capacity: monitor.capacity.value),
            title: title(health), state: state(health), help: health.reasons.joined(separator: "\n")
        ) {
            PanelIconButton(title: "Refresh", symbol: "arrow.clockwise") { monitor.refreshNow() }
            overflowMenu
        }
    }

    private func title(_ health: RigHealth) -> String {
        switch health.indicator {
        case .stopped: machine.headline
        case .unhealthy: PanelNotice.sentence(health.reasons.first ?? machine.headline)
        case .idle: "Nothing running"
        case .running, .busy:
            machine.transitioning
                ? machine.headline
                : monitor.runningCount(machine: machine).map { "\($0) running" } ?? machine.headline
        }
    }

    private func state(_ health: RigHealth) -> String? {
        let word: String? =
            switch health.indicator {
            case .running, .idle: "Healthy"
            case .busy: machine.transitioning ? nil : "Busy"
            case .unhealthy: "Needs a look"
            case .stopped: nil
            }
        return [AppInstance.marker, word].compactMap { $0 }.joined(separator: " · ").nonEmpty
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

extension String {
    fileprivate var nonEmpty: String? { isEmpty ? nil : self }
}

/// What needs a look: why the rig is busy or unhealthy, a cache that keeps
/// failing, and the last control's outcome.
private struct RigPanelNotices: View {
    let monitor: RigMonitor
    let machine: MachineModel
    let controls: RigControls
    let open: (AppStore.ActiveTab) -> Void

    var body: some View {
        let health = monitor.health(machine: machine)
        // The header has an unhealthy rig's first reason.
        let reasons =
            health.indicator == .busy && !machine.transitioning
            ? health.reasons : health.indicator == .unhealthy ? Array(health.reasons.dropFirst()) : []
        let failing =
            monitor.caches.value == nil
            ? [] : monitor.cacheHealth(now: Date()).attention.filter { $0.severity == .danger }
        let failure = machine.needsSetup ? nil : machine.reason
        if controls.message != nil || !reasons.isEmpty || failure != nil || !failing.isEmpty {
            VStack(spacing: Tokens.Spacing.xs) {
                if let message = controls.message {
                    PanelNotice(text: message, tone: controls.messageIsError ? .danger : .good)
                }
                if !reasons.isEmpty {
                    PanelNotice(
                        text: PanelNotice.sentence(reasons.joined(separator: "; ")),
                        tone: health.indicator == .unhealthy ? .danger : .warning)
                }
                if let failure {
                    PanelNotice(text: PanelNotice.sentence(failure), tone: .danger)
                }
                if let first = failing.first {
                    PanelNotice(
                        text: failing.count > 1
                            ? "\(first.compactTitle), and \(failing.count - 1) more" : first.compactTitle,
                        tone: .danger
                    ) { open(.rig) }
                }
            }
        }
    }
}

private struct RigPanelMeters: View {
    let monitor: RigMonitor
    let machine: MachineModel

    var body: some View {
        let readings = machine.phase == .running ? PanelReading.machine(monitor.capacity.value) : []
        if !readings.isEmpty { PanelMeters(readings: readings) }
    }
}

/// The busiest containers. A container's job page and name are a click away.
private struct RigPanelContainers: View {
    let monitor: RigMonitor
    let controls: RigControls
    let open: (AppStore.ActiveTab) -> Void

    var body: some View {
        let items = Self.items(monitor)
        if !items.isEmpty {
            PanelWorkloads(items: items, openAll: { open(.rig) }, open: { _ in open(.rig) }, actions: actions)
        }
    }

    private func actions(_ item: PanelWorkload) -> [PanelRowAction] {
        var actions: [PanelRowAction] = []
        if let link = item.link {
            actions.append(
                PanelRowAction(id: "job", title: "Open its job", symbol: "arrow.up.right") {
                    NSWorkspace.shared.open(link)
                })
        }
        actions.append(
            PanelRowAction(id: "copy", title: "Copy name", symbol: "doc.on.doc") { controls.copy(item.name) })
        return actions
    }

    /// The engine's series where it has one, else the listing with the last
    /// sampled use; busiest first.
    private static func items(_ monitor: RigMonitor) -> [PanelWorkload] {
        if let snapshot = monitor.resources.value {
            return RigResourceGrouping.top(snapshot, by: .cpu, count: snapshot.containers.count).map { row in
                let near = row.guardState.map { $0.state == .hot || $0.state == .wouldKill } ?? false
                return PanelWorkload(
                    id: row.id, name: row.sourceLink?.title ?? row.name, cores: row.cpu, memoryBytes: row.memory,
                    warning: near ? row.guardState?.title : nil, link: row.sourceLink?.url,
                    help: "\(row.name)\n\(row.image)")
            }
        }
        return (monitor.containers.value ?? []).filter(\.isRunning).map { container in
            let use = monitor.usage[container.id]
            return PanelWorkload(
                id: container.id, name: container.name, cores: use?.cores, memoryBytes: use?.memoryBytes,
                link: RigSourceLink(labels: container.labels)?.url, help: container.shortImage)
        }
        .sorted(by: PanelWorkload.busier)
    }
}

/// The machine's facts, its live series, start times, and its guarded Start,
/// Stop and Restart.
private struct RigPanelMachine: View {
    let monitor: RigMonitor
    let machine: MachineModel
    let controls: RigControls
    @Binding var section: PanelSection?

    static let facts: Set<String> = [
        "Payload", "Engine", "Uptime", "Restarts", "Watchdog", "Host reach", "OS disk", "Cache disk",
    ]

    var body: some View {
        let facts = RigMachineFacts.make(
            status: machine.status, record: monitor.record.value, update: monitor.update.value,
            version: monitor.version.value, capacity: monitor.capacity.value, now: Date()
        ).filter { Self.facts.contains($0.label) }
        let uptime = facts.first { $0.label == "Uptime" }?.value.components(separatedBy: " (").first
        PanelDisclosure(
            section: .machine, title: "Machine", icon: "microvm",
            summary: machine.phase == .running ? uptime.map { "Up \($0)" } ?? "Running" : "",
            warning: facts.contains { $0.tone == .warning || $0.tone == .danger }, open: $section
        ) {
            if let snapshot = monitor.resources.value { RigPanelSeries(snapshot: snapshot) }
            ForEach(facts) { RigFactRow(fact: $0, lines: 2) }
            let starts = RigStartFacts.make(capacity: monitor.capacity.value, metrics: monitor.metrics.value)
            if let line = starts.startLine {
                RigFactRow(
                    fact: RigFact(
                        label: "Starts",
                        value: line + (starts.runtimeFailures.map { $0 > 0 ? " · \($0) failed" : "" } ?? ""),
                        tone: (starts.runtimeFailures ?? 0) > 0 ? .danger : .normal,
                        detail:
                            "Start latency over the engine's latest starts (create to process running). Teardown \(starts.teardownP50 ?? "—") p50, \(starts.teardownP95 ?? "—") p95."
                    ), lines: 2)
            }
            HStack(spacing: Tokens.Spacing.sm) {
                RigMachineActions(machine: machine, controls: controls)
                Spacer(minLength: 0)
                PanelTextButton("Copy status") { Task { await controls.copyMachineStatus() } }
                    .disabled(controls.busy).help("Copy `micropod machine status` to the clipboard")
            }
            .padding(.top, 2)
        }
    }
}

/// The shared caches, the sealed Go store, storage and the caches' health.
private struct RigPanelCaches: View {
    let monitor: RigMonitor
    @Binding var section: PanelSection?
    let open: (AppStore.ActiveTab) -> Void

    var body: some View {
        let now = Date()
        let facts = RigCacheFacts.make(monitor.caches.value, now: now)
        if facts.totalBytes != nil || facts.unavailable != nil || monitor.caches.error != nil {
            PanelDisclosure(
                section: .caches, title: "Caches", icon: "cache",
                summary: facts.totalLine?.components(separatedBy: " · ").first ?? "Unavailable",
                warning: monitor.caches.error != nil || (facts.utilization ?? 0) > 0.9, open: $section
            ) { details(facts, now: now) }
        }
    }

    @ViewBuilder private func details(_ facts: RigCacheFacts, now: Date) -> some View {
        let storage = RigStorageFacts.make(monitor.diskUsage.value)
        if let unavailable = facts.unavailable {
            RigPlaceholder(text: "No shared caches this boot: \(unavailable)")
        } else if facts.totalBytes != nil {
            if let utilization = facts.utilization {
                RigValueRow(title: "Of its limit", value: PanelReading.percent(utilization))
                    .help(
                        "L0 \(RigFormat.bytes(facts.l0Bytes)) · L1 \(RigFormat.bytes(facts.l1Bytes)) · \(facts.inUse ?? 0) of \(facts.unitCount ?? 0) units in use"
                    )
            }
            if let sealed = facts.sealed {
                RigValueRow(title: "Sealed Go", value: sealedLine(sealed)).help(sealedHelp(sealed))
            }
        }
        if storage.buildBytes != nil || storage.images != nil {
            RigValueRow(title: "BuildKit", value: RigFormat.bytes(storage.buildBytes))
                .help("\(storage.buildRecords ?? 0) records (/system/df, read every 2 minutes while shown)")
            RigValueRow(title: "Images", value: RigFormat.bytes(storage.layersBytes)).help(
                "\(storage.images ?? 0) images")
            RigValueRow(title: "Volumes", value: RigFormat.bytes(storage.volumesBytes))
                .help("\(storage.volumes ?? 0) volumes")
        }
        if let error = monitor.caches.error {
            RigStaleNote(error: error, since: monitor.caches.updatedAt, now: now)
        }
        if facts.unavailable == nil, monitor.caches.value != nil {
            RigCacheHealthCompact(report: monitor.cacheHealth(now: now))
                .help("Cache health by workload: open Rig details for the matrix")
        }
        PanelTextButton("Manage caches") { open(.rig) }.padding(.top, 2)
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
    @Binding var section: PanelSection?

    var body: some View {
        if let latest = monitor.activity.first {
            let shown = monitor.activity.prefix(RigMenuBarPanel.activityShown)
            PanelDisclosure(
                section: .activity, title: "Activity", icon: "activity",
                summary: latest.at.formatted(.relative(presentation: .named)),
                warning: shown.contains { $0.level == .error }, open: $section
            ) {
                ForEach(shown) { RigActivityLine(entry: $0) }
            }
        }
    }
}

/// The one main action: start a stopped machine, else Rig details.
private struct RigPanelFooter: View {
    let machine: MachineModel
    let controls: RigControls
    let open: (AppStore.ActiveTab) -> Void

    var body: some View {
        HStack(spacing: Tokens.Spacing.sm) {
            if machine.canStart, !machine.needsSetup {
                Button {
                    Task { await controls.requestMachine(.start) }
                } label: {
                    Text("Start…").frame(maxWidth: .infinity)
                }
                .buttonStyle(.pod).disabled(controls.busy).accessibilityLabel("Start the machine")
                Button {
                    open(.rig)
                } label: {
                    Text("Rig details").frame(maxWidth: .infinity)
                }
                .buttonStyle(.bordered)
            } else {
                Button {
                    open(.rig)
                } label: {
                    Text("Rig details").frame(maxWidth: .infinity)
                }
                .buttonStyle(.pod)
            }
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
    /// The clock the facts' ages are told against; nil: when drawn.
    var now: Date? = nil

    var body: some View {
        let now = now ?? Date()
        let facts = RigMachineFacts.make(
            status: machine.status, record: monitor.record.value, update: monitor.update.value,
            version: monitor.version.value, capacity: monitor.capacity.value, now: now)
        VStack(alignment: .leading, spacing: 7) {
            HStack(spacing: Tokens.Spacing.sm) {
                StatusDot(color: machine.color, size: 8, active: machine.transitioning)
                Text(machine.headline).font(.system(size: 12, weight: .semibold))
                    .foregroundStyle(Tokens.Palette.primary).lineLimit(1).fixedSize()
                Spacer(minLength: Tokens.Spacing.xs)
                RigMachineActions(machine: machine, controls: controls)
            }
            if machine.needsSetup {
                MachineSetupView(machine: machine, compact: true)
            } else if let reason = machine.reason {
                Text(reason).font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.danger)
                    .lineLimit(2).truncationMode(.tail).help(reason)
            }
            ForEach(facts) { fact in
                RigFactRow(fact: fact, compact: false)
            }
        }
        .padding(.horizontal, Tokens.Spacing.md).padding(.vertical, Tokens.Spacing.sm)
        .frame(maxWidth: .infinity, alignment: .leading)
        .cardSurface(cornerRadius: Tokens.Radius.lg, fillOpacity: 1)
    }

}

/// The machine's guarded Start, Restart and Stop.
struct RigMachineActions: View {
    let machine: MachineModel
    let controls: RigControls

    var body: some View {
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
    var lines: Int?

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            Text(fact.label).foregroundStyle(Tokens.Palette.secondary)
                .frame(width: compact ? 74 : 110, alignment: .leading)
            Text(fact.value).foregroundStyle(color).lineLimit(lines ?? (compact ? 1 : 3)).truncationMode(.tail)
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
