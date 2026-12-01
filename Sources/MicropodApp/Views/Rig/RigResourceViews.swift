import AppKit
import MicropodCore
import SwiftUI

// The Rig tab's resource views, from the engine's series
// (RigResourceSnapshot): the machine's figures at the top, then every
// container by job with sparklines for CPU, memory, disk and PIDs, and a
// detail pane for one container. None reads anything itself except the
// detail pane, which reads its container's series while it shows.

// MARK: - Machine strip

/// The machine's CPU, memory, pressure, disks and running count, each with
/// its 10-minute sparkline and its value now.
struct RigMachineResourcesSection: View {
    let snapshot: RigResourceSnapshot
    let now: Date

    private let columns = [GridItem(.adaptive(minimum: 196, maximum: 320), spacing: Tokens.Spacing.md)]

    var body: some View {
        let metrics = RigMachineMetrics.make(snapshot)
        VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            LazyVGrid(columns: columns, alignment: .leading, spacing: Tokens.Spacing.md) {
                ForEach(metrics) { metric in
                    RigMachineTile(metric: metric)
                }
            }
            if let guardLine = Self.guardLine(snapshot) {
                Label(guardLine.text, systemImage: guardLine.symbol)
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(guardLine.alert ? Tokens.Palette.warning : Tokens.Palette.secondary)
                    .help(
                        "The engine's memory-pressure rule: a container whose own memory stall (full avg10) stays at or over the threshold while it is at its memory limit is killed after the rule's seconds (docs/shared-engine-rig.md)."
                    )
            }
            Text(footnote).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.tertiary)
                .fixedSize(horizontal: false, vertical: true)
        }
    }

    private var footnote: String {
        let age = RigFormat.ago(snapshot.sampledAt, now: now)
        return
            "The engine samples every \(RigStatsFormat.trimmed(snapshot.intervalSeconds)) s; each line is the last 10 minutes in \(RigResourceQuery.listStepSeconds) s buckets (latest sample \(age)). Disk read and write are the machine's: the guest does not account disk IO per container."
    }

    static func guardLine(_ snapshot: RigResourceSnapshot) -> (text: String, symbol: String, alert: Bool)? {
        guard let machine = snapshot.machine, machine.hasPressureGuard else { return nil }
        let g = machine.pressureGuard
        var parts: [String] = []
        switch g.action {
        case "off": parts.append("Memory-pressure rule off")
        case "report":
            parts.append(
                "Memory-pressure rule reports (never kills) at \(RigStatsFormat.percent(g.fullAvg10)) for \(g.seconds) s"
            )
        default:
            parts.append(
                "Memory-pressure rule kills at \(RigStatsFormat.percent(g.fullAvg10)) full stall for \(g.seconds) s")
        }
        parts.append("\(g.watched) followed")
        if g.hot > 0 { parts.append("\(g.hot) thrashing now") }
        parts.append("\(g.killsTotal) killed")
        if g.reportsTotal > 0 { parts.append("\(g.reportsTotal) would have been") }
        if g.killFailuresTotal > 0 { parts.append("\(g.killFailuresTotal) kill(s) failed") }
        return (parts.joined(separator: " · "), g.hot > 0 ? "flame" : "shield.lefthalf.filled", g.hot > 0)
    }
}

struct RigMachineTile: View {
    let metric: RigMachineMetric

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 4) {
                Text(metric.title).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
                if metric.tone != .normal {
                    Image(
                        systemName: metric.tone == .danger
                            ? "exclamationmark.octagon.fill" : "exclamationmark.triangle.fill"
                    )
                    .font(.system(size: 9)).foregroundStyle(toneColor)
                    .accessibilityLabel(metric.tone == .danger ? "high" : "elevated")
                }
                Spacer(minLength: 2)
                if let detail = metric.detail {
                    Text(detail).font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary).lineLimit(1)
                }
            }
            Text(metric.value).font(.system(size: 15, weight: .semibold).monospacedDigit())
                .foregroundStyle(metric.tone == .normal ? Tokens.Palette.primary : toneColor)
                .lineLimit(1).minimumScaleFactor(0.8)
            RigSparkline(values: metric.series, color: color, scaleMax: metric.scaleMax, minimumScale: minimumScale)
                .frame(height: 30)
        }
        .padding(.horizontal, 10).padding(.vertical, 8)
        .cardSurface(cornerRadius: Tokens.Radius.md, fillOpacity: 1)
        .help(metric.help)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(metric.title)
        .accessibilityValue("\(metric.value)\(metric.detail.map { " \($0)" } ?? ""). \(metric.help)")
    }

    private var toneColor: Color { metric.tone == .danger ? Tokens.Palette.danger : Tokens.Palette.warning }

    private var color: Color {
        switch metric.kind {
        case .cpu: RigResourceColor.cpu
        case .memory: RigResourceColor.memory
        case .psiCPU, .psiMemory, .psiIO: RigResourceColor.pressure
        case .osDisk, .cacheDisk: RigResourceColor.disk
        case .diskRead, .diskWrite: RigResourceColor.io
        case .running: Tokens.Palette.accentText
        }
    }

    /// Pressure reads on a 0-100 scale but is drawn against at least 10 %,
    /// so a quiet machine's line stays near the floor.
    private var minimumScale: Double {
        switch metric.kind {
        case .running: 4
        case .diskRead, .diskWrite: 1_048_576
        default: 0
        }
    }
}

// MARK: - Container list

/// The list's columns at a width: the image and PIDs columns go first
/// when the pane narrows (the image then shows under the name).
struct RigResourceColumns: Equatable {
    static let spacing: CGFloat = 12
    static let state: CGFloat = 132
    static let rowHeight: CGFloat = 42
    /// Kept clear at each row's end for the list's scroller.
    static let scrollerInset: CGFloat = 16

    var name: CGFloat
    var image: CGFloat?
    var spark: CGFloat
    var cpuValue: CGFloat = 70
    var memoryValue: CGFloat = 92
    var diskValue: CGFloat = 70
    var pids: Bool

    var cpu: CGFloat { spark + 6 + cpuValue }
    var memory: CGFloat { spark + 6 + memoryValue }
    var disk: CGFloat { spark * 0.8 + 6 + diskValue }
    var pidsWidth: CGFloat { 34 + 6 + 40 }

    static func compute(width: CGFloat) -> RigResourceColumns {
        // The row's leading inset and the list's scroller.
        let usable = max(0, width - 8 - RigResourceColumns.scrollerInset)
        func fixed(image: CGFloat?, spark: CGFloat, pids: Bool) -> CGFloat {
            let probe = RigResourceColumns(name: 0, image: image, spark: spark, pids: pids)
            var total = state + probe.cpu + probe.memory + probe.disk + (pids ? probe.pidsWidth : 0) + (image ?? 0)
            let count = 5 + (pids ? 1 : 0) + (image == nil ? 0 : 1)
            total += CGFloat(count - 1) * spacing
            return total
        }
        for (image, spark, pids) in [
            (CGFloat?(170), CGFloat(84), true), (nil, 84, true), (nil, 84, false), (nil, 64, false),
        ] {
            let rest = usable - fixed(image: image, spark: spark, pids: pids)
            if rest >= 190 {
                return RigResourceColumns(name: rest, image: image, spark: spark, pids: pids)
            }
        }
        return RigResourceColumns(
            name: max(140, usable - fixed(image: nil, spark: 56, pids: false)), image: nil, spark: 56, pids: false)
    }
}

/// Every container by job, sortable, with exited ones kept (greyed) for
/// the engine's retention window.
struct RigResourceList: View {
    let snapshot: RigResourceSnapshot
    let now: Date
    @Binding var selection: String?
    @Binding var order: RigResourceOrder
    @Binding var allStopped: Bool
    @State private var collapsed: Set<String> = []
    @State private var width: CGFloat = 1100

    /// The list scrolls inside the card past this height.
    static let maximumHeight: CGFloat = 560

    var body: some View {
        let groups = RigResourceGrouping.groups(snapshot, now: now, order: order, allStopped: allStopped)
        let columns = RigResourceColumns.compute(width: width)
        let rowCount = groups.reduce(0) { $0 + 1 + (collapsed.contains($1.id) ? 0 : $1.rows.count) }
        VStack(alignment: .leading, spacing: 0) {
            RigResourceHeader(columns: columns, order: $order)
            Divider()
            if groups.isEmpty {
                Text("No containers.").font(Tokens.Typography.body).foregroundStyle(Tokens.Palette.secondary)
                    .padding(.vertical, Tokens.Spacing.md)
            } else {
                ScrollView(.vertical) {
                    LazyVStack(alignment: .leading, spacing: 0, pinnedViews: [.sectionHeaders]) {
                        ForEach(groups) { group in
                            Section {
                                if !collapsed.contains(group.id) {
                                    ForEach(group.rows) { row in
                                        RigResourceRowView(
                                            row: row, columns: columns, now: now, selected: selection == row.id
                                        ) {
                                            selection = selection == row.id ? nil : row.id
                                        }
                                        Divider().opacity(0.5)
                                    }
                                }
                            } header: {
                                RigResourceGroupHeader(
                                    group: group, columns: columns, collapsed: collapsed.contains(group.id)
                                ) {
                                    if collapsed.contains(group.id) {
                                        collapsed.remove(group.id)
                                    } else {
                                        collapsed.insert(group.id)
                                    }
                                }
                            }
                        }
                    }
                }
                .frame(height: min(Self.maximumHeight, CGFloat(rowCount) * (RigResourceColumns.rowHeight + 1) + 4))
            }
        }
        .onGeometryChange(for: CGFloat.self) {
            $0.size.width
        } action: {
            width = $0
        }
    }
}

private struct RigResourceHeader: View {
    let columns: RigResourceColumns
    @Binding var order: RigResourceOrder

    var body: some View {
        HStack(spacing: RigResourceColumns.spacing) {
            button(.name, width: columns.name, alignment: .leading)
            if let image = columns.image { button(.image, width: image, alignment: .leading) }
            button(.state, width: RigResourceColumns.state, alignment: .leading)
            button(.cpu, width: columns.cpu, alignment: .trailing)
            button(.memory, width: columns.memory, alignment: .trailing)
            button(.disk, width: columns.disk, alignment: .trailing)
            if columns.pids { button(.pids, width: columns.pidsWidth, alignment: .trailing) }
        }
        .font(Tokens.Typography.metadata.weight(.semibold)).foregroundStyle(Tokens.Palette.secondary)
        .padding(.leading, 8).padding(.trailing, RigResourceColumns.scrollerInset).padding(.vertical, 6)
    }

    private func button(_ key: RigResourceSort, width: CGFloat, alignment: Alignment) -> some View {
        Button {
            order.select(key)
        } label: {
            HStack(spacing: 3) {
                if alignment == .trailing { Spacer(minLength: 0) }
                Text(title(key)).lineLimit(1)
                if order.key == key {
                    Image(systemName: order.ascending ? "chevron.up" : "chevron.down").font(
                        .system(size: 8, weight: .bold))
                }
                if alignment == .leading { Spacer(minLength: 0) }
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .frame(width: width, alignment: alignment)
        .help("Sort by \(key.title.lowercased())")
        .accessibilityLabel("Sort by \(key.title)")
        .accessibilityValue(order.key == key ? (order.ascending ? "ascending" : "descending") : "not sorted")
    }

    private func title(_ key: RigResourceSort) -> String {
        switch key {
        case .state: "State · age"
        case .cpu: "CPU (cores)"
        case .memory: "Memory (of limit)"
        case .disk: "Disk (layer + volumes)"
        default: key.title
        }
    }
}

/// A job's line: its title and facts, and its running members summed.
private struct RigResourceGroupHeader: View {
    let group: RigResourceGroup
    let columns: RigResourceColumns
    let collapsed: Bool
    let toggle: () -> Void

    var body: some View {
        HStack(spacing: RigResourceColumns.spacing) {
            Button(action: toggle) {
                HStack(spacing: 6) {
                    Image(systemName: collapsed ? "chevron.right" : "chevron.down")
                        .font(.system(size: 9, weight: .semibold)).foregroundStyle(Tokens.Palette.secondary)
                        .frame(width: 10)
                    VStack(alignment: .leading, spacing: 1) {
                        Text(group.title).font(.system(size: 12, weight: .semibold))
                            .foregroundStyle(Tokens.Palette.primary).lineLimit(1).truncationMode(.middle)
                        Text(subtitle).font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary)
                            .lineLimit(1).truncationMode(.tail)
                    }
                    Spacer(minLength: 0)
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .frame(
                width: columns.name + (columns.image.map { $0 + RigResourceColumns.spacing } ?? 0), alignment: .leading
            )
            .accessibilityLabel("\(group.title), \(subtitle)")
            .accessibilityHint(collapsed ? "Shows its containers" : "Hides its containers")
            HStack(spacing: 4) {
                if group.notable {
                    Image(systemName: "flame").foregroundStyle(Tokens.Palette.warning)
                        .accessibilityLabel("a container is thrashing at its memory limit")
                }
                Text("\(group.running) of \(group.rows.count) running")
            }
            .font(.system(size: 10).monospacedDigit()).foregroundStyle(Tokens.Palette.secondary)
            .frame(width: RigResourceColumns.state, alignment: .leading)
            RigMetricCell(
                values: group.cpuSeries, color: RigResourceColor.cpu, value: RigStatsFormat.cores(group.cpu),
                detail: group.cpuLimit.map { "of \(RigStatsFormat.trimmed($0))" } ?? "cores", scaleMax: group.cpuLimit,
                minimumScale: 1, sparkWidth: columns.spark, valueWidth: columns.cpuValue, emphasized: true)
            RigMetricCell(
                values: group.memorySeries, color: RigResourceColor.memory, value: RigStatsFormat.bytes(group.memory),
                detail: group.memoryLimit.map { "of \(RigStatsFormat.bytes($0))" },
                scaleMax: group.memoryLimit.map { Double($0) },
                sparkWidth: columns.spark, valueWidth: columns.memoryValue, emphasized: true)
            RigMetricCell(
                values: group.diskSeries, color: RigResourceColor.disk, value: RigStatsFormat.bytes(group.disk),
                sparkWidth: columns.spark * 0.8, valueWidth: columns.diskValue, emphasized: true)
            if columns.pids {
                RigMetricCell(
                    values: group.pidsSeries, color: RigResourceColor.pids, value: RigStatsFormat.count(group.pids),
                    sparkWidth: 34, valueWidth: 40, emphasized: true)
            }
        }
        .padding(.leading, 8).padding(.trailing, RigResourceColumns.scrollerInset).padding(.vertical, 5)
        .frame(height: RigResourceColumns.rowHeight)
        .background(Tokens.Palette.canvas)
        .overlay(alignment: .bottom) { Divider() }
        .help(([group.title] + group.facts).joined(separator: " · "))
    }

    private var subtitle: String {
        (group.facts + ["\(group.rows.count) container\(group.rows.count == 1 ? "" : "s")"]).joined(separator: " · ")
    }
}

/// One container: who it is, its state, and its sparklines.
struct RigResourceRowView: View {
    let row: RigResourceRow
    let columns: RigResourceColumns
    let now: Date
    let selected: Bool
    let select: () -> Void
    @State private var hovering = false

    var body: some View {
        let dim = !row.isRunning
        Button(action: select) {
            HStack(spacing: RigResourceColumns.spacing) {
                HStack(spacing: 6) {
                    RigStateGlyph(row: row).frame(width: 12)
                    VStack(alignment: .leading, spacing: 1) {
                        Text(row.name).font(.system(size: 12))
                            .foregroundStyle(dim ? Tokens.Palette.secondary : Tokens.Palette.primary)
                            .lineLimit(1).truncationMode(.middle)
                        if let link = row.sourceLink {
                            // Its page opens from the detail pane.
                            Text("\(Image(systemName: "link")) \(link.label)").font(.system(size: 10))
                                .foregroundStyle(Tokens.Palette.accentText).lineLimit(1).truncationMode(.middle)
                        } else if columns.image == nil {
                            Text(row.image).font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary)
                                .lineLimit(1).truncationMode(.middle)
                        } else if let kind = row.kind {
                            Text(kind).font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary).lineLimit(1)
                        }
                    }
                    Spacer(minLength: 0)
                }
                .frame(width: columns.name, alignment: .leading)
                if let image = columns.image {
                    Text(row.image).font(.system(size: 11)).foregroundStyle(Tokens.Palette.secondary)
                        .lineLimit(1).truncationMode(.middle).frame(width: image, alignment: .leading)
                }
                RigStateCell(row: row, now: now).frame(width: RigResourceColumns.state, alignment: .leading)
                RigMetricCell(
                    values: row.cpuSeries, color: RigResourceColor.cpu,
                    value: row.isRunning ? RigStatsFormat.cores(row.cpu) : "—",
                    detail: row.isRunning
                        ? (row.cpuLimit.map { "of \(RigStatsFormat.trimmed($0))" } ?? "no limit") : nil,
                    scaleMax: row.cpuLimit, minimumScale: 1, dimmed: dim, sparkWidth: columns.spark,
                    valueWidth: columns.cpuValue)
                RigMetricCell(
                    values: row.memorySeries, color: RigResourceColor.memory,
                    value: row.isRunning ? RigStatsFormat.bytes(row.memory) : "—", detail: memoryDetail,
                    scaleMax: row.memoryLimit.map { Double($0) }, reference: row.memoryLimit.map { Double($0) },
                    peak: row.memoryPeak.map { Double($0) }, shading: row.pressureSeries, events: row.oomKillSeries,
                    dimmed: dim, sparkWidth: columns.spark, valueWidth: columns.memoryValue)
                RigMetricCell(
                    values: row.diskSeries, color: RigResourceColor.disk, value: RigStatsFormat.bytes(row.disk),
                    detail: row.disk == nil ? "not measured" : nil, dimmed: dim, sparkWidth: columns.spark * 0.8,
                    valueWidth: columns.diskValue)
                if columns.pids {
                    RigMetricCell(
                        values: row.pidsSeries, color: RigResourceColor.pids,
                        value: row.isRunning ? RigStatsFormat.count(row.pids) : "—", dimmed: dim, sparkWidth: 34,
                        valueWidth: 40)
                }
            }
            .padding(.leading, 8).padding(.trailing, RigResourceColumns.scrollerInset).padding(.vertical, 4)
            .frame(height: RigResourceColumns.rowHeight)
            .background(background)
            .overlay(alignment: .leading) {
                if selected { Rectangle().fill(Tokens.Palette.accent).frame(width: 3) }
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .onHover { hovering = $0 }
        .help(help)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(row.name)
        .accessibilityValue(accessibilitySummary)
        .accessibilityAddTraits(selected ? [.isButton, .isSelected] : .isButton)
        .accessibilityHint("Shows its charts, limits and labels")
        .accessibilityIdentifier("rig-container-\(row.name)")
    }

    private var background: Color {
        if selected { return Tokens.Palette.selection }
        return hovering ? Tokens.Palette.selection.opacity(0.45) : .clear
    }

    private var memoryDetail: String? {
        guard row.isRunning else { return row.memoryPeak.map { "peak \(RigStatsFormat.bytes($0))" } }
        guard let limit = row.memoryLimit else { return "no limit" }
        if let fraction = row.memoryFraction {
            return "\(Int((fraction * 100).rounded()))% of \(RigStatsFormat.bytes(limit))"
        }
        return "of \(RigStatsFormat.bytes(limit))"
    }

    private var help: String {
        var lines = ["\(row.name) · \(row.imageFull)"]
        if let link = row.sourceLink { lines.append("\(link.label) · \(link.url.absoluteString)") }
        if let limit = row.memoryLimit { lines.append("Memory limit \(RigStatsFormat.bytes(limit))") }
        if let peak = row.memoryPeak { lines.append("Memory peak since its start \(RigStatsFormat.bytes(peak))") }
        if let pressure = row.pressureFull {
            lines.append("Memory stall (full, avg10) \(RigStatsFormat.percent(pressure)): shaded where 10% or more")
        }
        if let rootfs = row.rootfs { lines.append("Writable layer \(RigStatsFormat.bytes(rootfs))") }
        if let volumes = row.volumes { lines.append("Volumes \(RigStatsFormat.bytes(volumes))") }
        if let kills = row.oomKills, kills > 0 { lines.append("\(kills) process(es) OOM-killed in this start") }
        if let reason = row.guardState?.reason { lines.append(reason) }
        return lines.joined(separator: "\n")
    }

    private var accessibilitySummary: String {
        var parts = [RigStatsFormat.state(row, now: now)]
        if let reason = row.endReason { parts.append(reason) }
        if let g = row.guardState, g.notable { parts.append(g.title) }
        if row.isRunning {
            parts.append("CPU \(RigStatsFormat.cores(row.cpu, limit: row.cpuLimit))")
            parts.append("memory \(RigStatsFormat.bytes(row.memory))\(memoryDetail.map { ", \($0)" } ?? "")")
            if let pids = row.pids { parts.append("\(pids) processes") }
        }
        parts.append("disk \(RigStatsFormat.bytes(row.disk))")
        return parts.joined(separator: "; ")
    }
}

/// A container's state as a shape: running a filled dot, a clean exit a
/// check, a failure a cross, an OOM or pressure kill an octagon.
struct RigStateGlyph: View {
    let row: RigResourceRow

    var body: some View {
        Image(systemName: symbol).font(.system(size: row.isRunning ? 7 : 10, weight: .semibold))
            .foregroundStyle(color)
            .accessibilityHidden(true)
    }

    private var symbol: String {
        switch row.phase {
        case .running, .starting:
            return row.guardState?.state == .hot ? "flame.fill" : "circle.fill"
        case .paused: return "pause.circle"
        case .stopped, .removed:
            if row.oomKilled || row.guardState?.state == .killed { return "xmark.octagon.fill" }
            if row.finished == nil { return "circle.dotted" }
            return row.exitCode == 0 ? "checkmark.circle" : "xmark.circle"
        }
    }

    private var color: Color {
        switch row.phase {
        case .running, .starting:
            return row.guardState?.state == .hot ? Tokens.Palette.warning : Tokens.Palette.success
        case .paused: return Tokens.Palette.secondary
        case .stopped, .removed:
            if row.oomKilled || row.guardState?.state == .killed || (row.finished != nil && row.exitCode != 0) {
                return Tokens.Palette.danger
            }
            return Tokens.Palette.tertiary
        }
    }
}

/// State and age, and under it what needs a look: an OOM or pressure kill,
/// a failed exit, memory pressure now.
struct RigStateCell: View {
    let row: RigResourceRow
    let now: Date

    var body: some View {
        VStack(alignment: .leading, spacing: 1) {
            Text(RigStatsFormat.state(row, now: now)).font(.system(size: 11).monospacedDigit())
                .foregroundStyle(row.isRunning ? Tokens.Palette.primary : Tokens.Palette.secondary)
            if let note {
                Label(note.text, systemImage: note.symbol).labelStyle(RigTightLabelStyle())
                    .font(.system(size: 10)).foregroundStyle(note.color)
            }
        }
        .lineLimit(1)
    }

    private var note: (text: String, symbol: String, color: Color)? {
        if let reason = row.endReason {
            if row.finished == nil { return (reason, "trash", Tokens.Palette.secondary) }
            let kill = row.oomKilled || row.guardState?.state == .killed
            return (reason, kill ? "xmark.octagon" : "xmark.circle", Tokens.Palette.danger)
        }
        if let g = row.guardState, row.isRunning {
            switch g.state {
            case .hot: return ("thrashing \(Int(g.hotSeconds)) s", "flame", Tokens.Palette.warning)
            case .wouldKill: return ("would be killed", "exclamationmark.triangle", Tokens.Palette.warning)
            case .killFailed: return ("pressure kill failed", "exclamationmark.octagon", Tokens.Palette.danger)
            default: break
            }
        }
        if row.isRunning, let pressure = row.pressureFull, pressure >= 10 {
            return (
                "memory stall \(RigStatsFormat.percent(pressure))", "gauge.with.dots.needle.67percent",
                Tokens.Palette.warning
            )
        }
        if row.isRunning, let kills = row.oomKills, kills > 0 {
            return ("\(kills) OOM kill\(kills == 1 ? "" : "s")", "xmark.octagon", Tokens.Palette.danger)
        }
        if row.restarts > 0 {
            return (
                "\(row.restarts) restart\(row.restarts == 1 ? "" : "s")", "arrow.clockwise", Tokens.Palette.secondary
            )
        }
        return nil
    }
}

struct RigTightLabelStyle: LabelStyle {
    func makeBody(configuration: Configuration) -> some View {
        HStack(spacing: 3) {
            configuration.icon
            configuration.title
        }
    }
}

// MARK: - Detail pane

/// One container in full: its series over 10 minutes, an hour or a day,
/// read while the pane shows; its limits, job, cache mounts and labels; and
/// why it ended. Logs and inspect open the existing sheet.
struct RigResourceDetailPane: View {
    let containerID: String
    /// The row as the list last read it (identity, state, the latest sample).
    let row: RigResourceRow?
    let reader: any RigReading
    let guardPolicy: Micropod_V1_EnginePressureGuardSummary?
    let close: () -> Void
    let inspect: (RigContainerSheet.Pane) -> Void

    @State private var window: RigResourceWindow = .tenMinutes
    @State private var reply: Micropod_V1_EngineContainerStats?
    @State private var error: String?
    @State private var mounts: [RigMountFact]?

    init(
        containerID: String, row: RigResourceRow?, reader: any RigReading,
        guardPolicy: Micropod_V1_EnginePressureGuardSummary?, close: @escaping () -> Void,
        inspect: @escaping (RigContainerSheet.Pane) -> Void,
        initial: Micropod_V1_EngineContainerStats? = nil, initialMounts: [RigMountFact]? = nil,
        window: RigResourceWindow = .tenMinutes
    ) {
        self.containerID = containerID
        self.row = row
        self.reader = reader
        self.guardPolicy = guardPolicy
        self.close = close
        self.inspect = inspect
        _reply = State(initialValue: initial)
        _mounts = State(initialValue: initialMounts)
        _window = State(initialValue: window)
    }

    var body: some View {
        let container = reply.map { RigResourceRow.make($0, machineCPUs: nil, machineMemory: nil) } ?? row
        ScrollView {
            VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
                header(container)
                if let container { stateBlock(container) }
                Picker("Window", selection: $window) {
                    ForEach(RigResourceWindow.allCases) { Text($0.rawValue).tag($0) }
                }
                .pickerStyle(.segmented).labelsHidden()
                .accessibilityLabel("Chart window")
                if let error {
                    Text(error).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.warning)
                        .fixedSize(horizontal: false, vertical: true)
                }
                if let reply, reply.hasSeries {
                    RigDetailCharts(series: reply.series, row: container, guardPolicy: guardPolicy)
                } else if error == nil {
                    ProgressView().controlSize(.small).frame(maxWidth: .infinity, minHeight: 80)
                }
                if let container {
                    limitsBlock(container)
                    jobBlock(container)
                    mountsBlock
                    labelsBlock(container)
                }
                HStack {
                    Button("Logs") { inspect(.logs) }
                    Button("Inspect") { inspect(.inspect) }
                    Spacer()
                }
                .controlSize(.small)
                .disabled(container?.phase == .removed)
            }
            .padding(Tokens.Spacing.lg)
        }
        .background(Tokens.Palette.canvas)
        .task(id: "\(containerID)/\(window.rawValue)") { await poll() }
        .task(id: containerID) { await readMounts() }
    }

    private func poll() async {
        while !Task.isCancelled {
            do {
                let answer = try await reader.engineContainerStats(id: containerID, window.query())
                reply = answer.container
                error = nil
            } catch {
                self.error = MachineModel.describe(error)
            }
            try? await Task.sleep(for: .seconds(window.refresh))
        }
    }

    private func readMounts() async {
        guard row?.phase != .removed, let data = try? await reader.inspect(id: containerID) else {
            mounts = []
            return
        }
        mounts = RigMountFact.parse(inspect: data)
    }

    private func header(_ row: RigResourceRow?) -> some View {
        HStack(alignment: .top) {
            VStack(alignment: .leading, spacing: 2) {
                Text(row?.name ?? String(containerID.prefix(12))).font(Tokens.Typography.section)
                    .textSelection(.enabled).lineLimit(2)
                Text(row?.imageFull ?? "").font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
                    .textSelection(.enabled).lineLimit(2).truncationMode(.middle)
                Text(String(containerID.prefix(12))).font(.system(size: 10, design: .monospaced))
                    .foregroundStyle(Tokens.Palette.tertiary).textSelection(.enabled)
            }
            Spacer()
            Button(action: close) {
                Image(systemName: "xmark").font(.system(size: 11, weight: .semibold)).frame(width: 22, height: 22)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain).foregroundStyle(Tokens.Palette.secondary)
            .keyboardShortcut(.cancelAction)
            .help("Close the detail pane").accessibilityLabel("Close")
        }
    }

    @ViewBuilder private func stateBlock(_ row: RigResourceRow) -> some View {
        let now = Date()
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 6) {
                RigStateGlyph(row: row)
                Text(RigStatsFormat.state(row, now: now)).font(Tokens.Typography.body.monospacedDigit())
            }
            if let started = row.started {
                Text(
                    "Started \(RigFormat.clock(started))\(row.finished.map { " · ended \(RigFormat.clock($0))" } ?? "")"
                )
                .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
            }
            if let reason = row.guardState.flatMap({ g in
                g.reason.map { g.state == .wouldKill ? "Would be \($0) (the rule only reports)" : $0 }
            }) ?? row.endReason.map({ "Ended: \($0)" }) {
                Label {
                    Text(reason).fixedSize(horizontal: false, vertical: true).textSelection(.enabled)
                } icon: {
                    Image(
                        systemName: row.guardState?.state == .wouldKill ? "exclamationmark.triangle" : "xmark.octagon")
                }
                .font(Tokens.Typography.metadata)
                .foregroundStyle(row.guardState?.state == .wouldKill ? Tokens.Palette.warning : Tokens.Palette.danger)
                .padding(8)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(
                    RoundedRectangle(cornerRadius: Tokens.Radius.sm).fill(
                        (row.guardState?.state == .wouldKill ? Tokens.Palette.warning : Tokens.Palette.danger).opacity(
                            0.1)))
            } else if let g = row.guardState, g.state == .hot {
                Label(
                    "Thrashing at its memory limit for \(Int(g.hotSeconds)) s (full stall peak \(RigStatsFormat.percent(g.peakFullAvg10)))\(guardPolicy.map { $0.action == "kill" ? "; the engine kills it at \($0.seconds) s" : "" } ?? "")",
                    systemImage: "flame"
                )
                .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.warning)
                .fixedSize(horizontal: false, vertical: true)
            }
        }
    }

    private func limitsBlock(_ row: RigResourceRow) -> some View {
        RigDetailFacts(
            title: "Limits",
            facts: [
                ("CPU", row.cpuLimit.map { "\(RigStatsFormat.trimmed($0)) cores" } ?? "none"),
                ("Memory", row.memoryLimit.map { RigStatsFormat.bytes($0) } ?? "none"),
                ("Memory peak", row.memoryPeak.map { RigStatsFormat.bytes($0) } ?? "—"),
                ("PIDs", row.pidsLimit.map { $0.formatted() } ?? "none"),
                ("Writable layer", RigStatsFormat.bytes(row.rootfs)),
                ("Volumes", RigStatsFormat.bytes(row.volumes)),
            ])
    }

    private func jobBlock(_ row: RigResourceRow) -> some View {
        var facts: [(String, String)] = [("Job", row.family.isEmpty ? "the host's (no family)" : row.family)]
        if let project = row.project { facts.append(("Project", project)) }
        facts.append(("Trust tier", row.trust.isEmpty ? "no cache plan" : row.trust))
        if !row.cacheScope.isEmpty { facts.append(("Cache scope", row.cacheScope)) }
        if let run = row.run { facts.append(("Run", run)) }
        if !row.ownerID.isEmpty { facts.append(("Created by", String(row.ownerID.prefix(12)))) }
        facts.append(("Restarts", "\(row.restarts)"))
        return VStack(alignment: .leading, spacing: 4) {
            RigDetailFacts(title: "Job", facts: facts)
            if let link = row.sourceLink {
                Link(destination: link.url) {
                    Label(link.label, systemImage: "arrow.up.right.square").lineLimit(2)
                }
                .font(Tokens.Typography.metadata)
                .help(link.url.absoluteString)
            }
        }
    }

    @ViewBuilder private var mountsBlock: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text("Cache mounts").font(Tokens.Typography.metadata.weight(.semibold))
                .foregroundStyle(Tokens.Palette.secondary)
            switch mounts {
            case nil: ProgressView().controlSize(.mini)
            case let list? where list.isEmpty:
                Text("None").font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.tertiary)
            case let list?:
                ForEach(list) { mount in
                    HStack(alignment: .firstTextBaseline, spacing: 6) {
                        Image(systemName: mount.cache ? "shippingbox" : "externaldrive").font(.system(size: 10))
                            .foregroundStyle(Tokens.Palette.tertiary).frame(width: 12)
                        VStack(alignment: .leading, spacing: 0) {
                            Text(mount.destination).font(.system(size: 11, design: .monospaced)).lineLimit(1)
                                .truncationMode(.middle)
                            Text("\(mount.title)\(mount.readOnly ? " · read-only" : "")").font(.system(size: 10))
                                .foregroundStyle(Tokens.Palette.tertiary).lineLimit(1).truncationMode(.middle)
                        }
                    }
                    .help("\(mount.title) → \(mount.destination)")
                }
            }
        }
    }

    @ViewBuilder private func labelsBlock(_ row: RigResourceRow) -> some View {
        if !row.labels.isEmpty {
            VStack(alignment: .leading, spacing: 3) {
                Text("Labels").font(Tokens.Typography.metadata.weight(.semibold)).foregroundStyle(
                    Tokens.Palette.secondary)
                ForEach(row.labels.sorted { $0.key < $1.key }, id: \.key) { key, value in
                    (Text(key).foregroundStyle(Tokens.Palette.secondary) + Text(" = ") + Text(value))
                        .font(.system(size: 10, design: .monospaced)).lineLimit(2).truncationMode(.middle)
                        .textSelection(.enabled)
                }
            }
        }
    }
}

private struct RigDetailFacts: View {
    let title: String
    let facts: [(String, String)]

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(title).font(Tokens.Typography.metadata.weight(.semibold)).foregroundStyle(Tokens.Palette.secondary)
            Grid(alignment: .leading, horizontalSpacing: Tokens.Spacing.md, verticalSpacing: 3) {
                ForEach(facts, id: \.0) { label, value in
                    GridRow {
                        Text(label).foregroundStyle(Tokens.Palette.secondary)
                        Text(value).foregroundStyle(Tokens.Palette.primary).textSelection(.enabled).lineLimit(2)
                            .truncationMode(.middle)
                    }
                }
            }
            .font(.system(size: 11).monospacedDigit())
        }
    }
}

/// A mount from the inspect document: the engine's cache stores are
/// volumes named micropod-cache-<scope>[-<kind>].
struct RigMountFact: Identifiable, Equatable, Sendable {
    var id: String { destination + title }
    var title: String
    var destination: String
    var readOnly: Bool
    var cache: Bool

    static func parse(inspect data: Data) -> [RigMountFact] {
        guard let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
            let list = object["Mounts"] as? [[String: Any]]
        else { return [] }
        let facts = list.compactMap { mount -> RigMountFact? in
            guard let destination = mount["Destination"] as? String, !destination.isEmpty else { return nil }
            let name = mount["Name"] as? String ?? ""
            let type = mount["Type"] as? String ?? ""
            let readOnly = (mount["RW"] as? Bool).map { !$0 } ?? false
            let cache = name.hasPrefix("micropod-cache-")
            let title: String
            if cache {
                title = "cache \(name.dropFirst("micropod-cache-".count))"
            } else if !name.isEmpty {
                title = "volume \(name)"
            } else {
                let source = mount["Source"] as? String ?? ""
                title = type == "bind" ? "bind \(URL(fileURLWithPath: source).lastPathComponent)" : type
            }
            return RigMountFact(title: title, destination: destination, readOnly: readOnly, cache: cache)
        }
        return facts.sorted { ($0.cache ? 0 : 1, $0.destination) < ($1.cache ? 0 : 1, $1.destination) }
    }
}

// MARK: - Menu-bar panel

/// The panel's resources, inside its Containers card: the machine's CPU,
/// memory, memory stall and disk IO as small sparklines, and the three
/// containers using the most CPU and the most memory now.
struct RigResourcePanelContent: View {
    let snapshot: RigResourceSnapshot

    static let topCount = 3

    var body: some View {
        let metrics = Dictionary(
            RigMachineMetrics.make(snapshot).map { ($0.kind, $0) }, uniquingKeysWith: { first, _ in first })
        let topCPU = RigResourceGrouping.top(snapshot, by: .cpu, count: Self.topCount)
        let topMemory = RigResourceGrouping.top(snapshot, by: .memory, count: Self.topCount)
        VStack(alignment: .leading, spacing: 7) {
            HStack(spacing: 8) {
                ForEach([RigMachineMetric.Kind.cpu, .memory, .psiMemory], id: \.self) { kind in
                    if let metric = metrics[kind] { RigPanelMetric(metric: metric, compactValue: compact(metric)) }
                }
                if let read = metrics[.diskRead], let write = metrics[.diskWrite] {
                    RigPanelMetric(
                        metric: RigMachineMetric(
                            kind: .diskWrite, title: "Disk IO", value: diskIO, detail: nil,
                            series: RigSeries.sum(read.series, write.series), scaleMax: nil,
                            help: "\(read.help)\n\(write.help)"),
                        compactValue: diskIO)
                }
            }
            if !topCPU.isEmpty || !topMemory.isEmpty {
                HStack(alignment: .top, spacing: 12) {
                    RigPanelTopList(
                        title: "Top CPU", rows: topCPU,
                        value: {
                            RigStatsFormat.cores($0.cpu) + ($0.cpuLimit.map { "/\(RigStatsFormat.trimmed($0))" } ?? "")
                        })
                    RigPanelTopList(title: "Top memory", rows: topMemory, value: { RigStatsFormat.bytes($0.memory) })
                }
            }
        }
    }

    private func compact(_ metric: RigMachineMetric) -> String {
        guard let machine = snapshot.machine, machine.hasLatest else { return metric.value }
        let latest = machine.latest
        switch metric.kind {
        case .cpu: return latest.hasCpuCores ? "\(RigStatsFormat.cores(latest.cpuCores))/\(machine.cpus)" : "—"
        case .memory:
            guard latest.hasMemUsedBytes, machine.memoryBytes > 0 else { return "—" }
            return "\(Int((Double(latest.memUsedBytes) / Double(machine.memoryBytes) * 100).rounded()))%"
        default: return metric.value
        }
    }

    /// Both disks, read and write, now.
    private var diskIO: String {
        guard let machine = snapshot.machine, machine.hasLatest else { return "—" }
        let l = machine.latest
        let parts = [
            l.hasOsDiskReadBps ? l.osDiskReadBps : nil, l.hasOsDiskWriteBps ? l.osDiskWriteBps : nil,
            l.hasCacheDiskReadBps ? l.cacheDiskReadBps : nil, l.hasCacheDiskWriteBps ? l.cacheDiskWriteBps : nil,
        ].compactMap { $0 }
        return parts.isEmpty ? "—" : RigStatsFormat.rate(parts.reduce(0, +))
    }
}

private struct RigPanelMetric: View {
    let metric: RigMachineMetric
    let compactValue: String

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            HStack(spacing: 2) {
                Text(title).foregroundStyle(Tokens.Palette.secondary)
                if metric.tone != .normal {
                    Image(systemName: "exclamationmark.triangle.fill").font(.system(size: 7))
                        .foregroundStyle(metric.tone == .danger ? Tokens.Palette.danger : Tokens.Palette.warning)
                }
            }
            .font(.system(size: 10)).lineLimit(1)
            Text(compactValue).font(.system(size: 11, weight: .medium).monospacedDigit())
                .foregroundStyle(Tokens.Palette.primary).lineLimit(1).minimumScaleFactor(0.8)
            RigSparkline(values: metric.series, color: color, scaleMax: metric.scaleMax, minimumScale: minimumScale)
                .frame(height: 18)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .help(metric.help)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(title)
        .accessibilityValue("\(compactValue). \(metric.help)")
    }

    private var title: String {
        switch metric.kind {
        case .psiMemory: "Mem stall"
        default: metric.title
        }
    }

    private var color: Color {
        switch metric.kind {
        case .cpu: RigResourceColor.cpu
        case .memory: RigResourceColor.memory
        case .psiCPU, .psiMemory, .psiIO: RigResourceColor.pressure
        default: RigResourceColor.io
        }
    }

    private var minimumScale: Double {
        switch metric.kind {
        case .psiCPU, .psiMemory, .psiIO: 10
        case .diskRead, .diskWrite: 1_048_576
        default: 0
        }
    }
}

private struct RigPanelTopList: View {
    let title: String
    let rows: [RigResourceRow]
    let value: (RigResourceRow) -> String

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(title).font(.system(size: 10, weight: .semibold)).foregroundStyle(Tokens.Palette.secondary)
            ForEach(rows) { row in
                // A job its creator named (RigSourceLink): its name, and
                // its page one click away.
                let link = row.sourceLink
                HStack(spacing: 4) {
                    if let state = row.guardState, state.state == .hot || state.state == .wouldKill {
                        Image(systemName: state.symbol).font(.system(size: 8)).foregroundStyle(Tokens.Palette.warning)
                            .accessibilityLabel(state.title)
                    }
                    Text(link?.title ?? row.name).foregroundStyle(Tokens.Palette.primary).lineLimit(1)
                        .truncationMode(.middle)
                    if let link {
                        Link(destination: link.url) {
                            Image(systemName: "arrow.up.right.square").font(.system(size: 9))
                        }
                        .foregroundStyle(Tokens.Palette.accentText)
                        .help("Open \(link.label)")
                        .accessibilityLabel("Open \(link.label)")
                    }
                    Spacer(minLength: 2)
                    Text(value(row)).foregroundStyle(Tokens.Palette.secondary).fixedSize()
                }
                .font(.system(size: 10).monospacedDigit())
                .help(link.map { "\($0.label)\n\(row.name) · \(row.image)" } ?? "\(row.name) · \(row.image)")
                .accessibilityElement(children: .combine)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}
