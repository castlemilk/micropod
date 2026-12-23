import AppKit
import MicropodCore
import SwiftUI

// The menu bar panel's parts, shared by the rig's panel and the desktop's.
// At rest the panel is one line on the state, three meters, the busiest
// workloads and one action. The rest is a line per section that opens, and
// what a row can do shows under the pointer or the keyboard. Problems are
// never behind either.

/// A section of the panel that opens; one at a time, so the panel's height
/// stays bounded.
enum PanelSection: String, Equatable, Sendable {
    case machine, caches, activity
}

/// What is open and under the pointer, for a picture or a test: a view drawn
/// off screen has no pointer.
struct PanelPreview: Equatable, Sendable {
    var section: PanelSection?
    var hovered: String?
    var showsAll = false
}

private struct PanelPreviewKey: EnvironmentKey {
    static let defaultValue = PanelPreview()
}

extension EnvironmentValues {
    var panelPreview: PanelPreview {
        get { self[PanelPreviewKey.self] }
        set { self[PanelPreviewKey.self] = newValue }
    }
}

// MARK: - Header

/// The menu bar's gauge, larger, and the state in a few words.
struct PanelHeader<Trailing: View>: View {
    let indicator: RigIndicator
    let levels: MenuBarLevels
    let title: String
    let state: String?
    var help = ""
    @ViewBuilder var trailing: () -> Trailing

    var body: some View {
        HStack(spacing: Tokens.Spacing.md) {
            PanelGauge(indicator: indicator, levels: levels).frame(width: 42, height: 28)
            VStack(alignment: .leading, spacing: 1) {
                Text(title).font(.system(size: 16, weight: .semibold).monospacedDigit())
                    .foregroundStyle(Tokens.Palette.primary).lineLimit(1).minimumScaleFactor(0.8)
                    .contentTransition(.numericText())
                if let state {
                    Text(state).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary).lineLimit(1)
                }
            }
            .accessibilityElement(children: .combine)
            .help(help)
            Spacer(minLength: Tokens.Spacing.xs)
            HStack(spacing: 2) { trailing() }
        }
    }
}

/// `MenuBarImages`' mark at any size.
struct PanelGauge: View {
    let indicator: RigIndicator
    let levels: MenuBarLevels
    @Environment(\.colorScheme) private var scheme

    var body: some View {
        Canvas { context, size in
            context.withCGContext { cg in
                cg.scaleBy(x: size.width / 24, y: size.height / 16)
                MenuBarImages.draw(indicator, levels: levels, badge: nil, dark: scheme == .dark, in: cg)
            }
        }
        .accessibilityHidden(true)
    }
}

/// A quiet icon button of the header.
struct PanelIconButton: View {
    let title: String
    let symbol: String
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            Image(systemName: symbol).frame(width: 28, height: 28).contentShape(Rectangle())
        }
        .buttonStyle(.plain).foregroundStyle(Tokens.Palette.secondary)
        .subtleHoverSurface(cornerRadius: Tokens.Radius.sm)
        .help(title).accessibilityLabel(title)
    }
}

// MARK: - Meters

struct PanelReading: Identifiable, Equatable, Sendable {
    var id: String { title }
    let title: String
    /// 0…1; nil where there is no limit to measure against.
    var share: Double?
    let value: String
    /// The figures behind the value, shown under the pointer.
    let detail: String

    /// The machine's processors, memory and the fuller of its two disks.
    static func machine(_ capacity: Micropod_V1_MachineCapacity?) -> [PanelReading] {
        guard let capacity, capacity.cpus > 0, capacity.memoryBytes > 0 else { return [] }
        let memory = Double(capacity.usage.memoryUsedBytes) / Double(capacity.memoryBytes)
        var readings = [
            PanelReading(
                title: "CPU", share: capacity.usage.cpuBusyFraction, value: percent(capacity.usage.cpuBusyFraction),
                detail: String(format: "%.1f of %u cores", capacity.usage.cpuBusyCpus, capacity.cpus)),
            PanelReading(
                title: "Memory", share: memory, value: percent(memory),
                detail: amount(capacity.usage.memoryUsedBytes, of: capacity.memoryBytes)),
        ]
        let disks = [
            capacity.hasOsDisk ? capacity.osDisk : nil, capacity.hasCacheDisk ? capacity.cacheDisk : nil,
        ].compactMap { $0 }.filter { $0.totalBytes > 0 }.map { disk in
            (used: disk.totalBytes - min(disk.freeBytes, disk.totalBytes), total: disk.totalBytes)
        }
        if let disk = disks.max(by: { Double($0.used) / Double($0.total) < Double($1.used) / Double($1.total) }) {
            let share = Double(disk.used) / Double(disk.total)
            readings.append(
                PanelReading(
                    title: "Disk", share: share, value: percent(share), detail: amount(disk.used, of: disk.total)))
        }
        return readings
    }

    static func percent(_ share: Double) -> String { "\(Int((min(1, max(0, share)) * 100).rounded()))%" }

    /// "9.7 of 25.8 GB": the unit once where both have the same.
    static func amount(_ used: UInt64, of total: UInt64) -> String {
        let used = ByteFormat.string(used)
        let total = ByteFormat.string(total)
        guard let unit = total.split(separator: " ").last, used.hasSuffix(" \(unit)") else {
            return "\(used) of \(total)"
        }
        return "\(used.dropLast(unit.count + 1)) of \(total)"
    }
}

struct PanelMeters: View {
    let readings: [PanelReading]

    var body: some View {
        HStack(alignment: .top, spacing: Tokens.Spacing.lg) {
            ForEach(readings) { PanelMeter(reading: $0) }
        }
    }
}

private struct PanelMeter: View {
    let reading: PanelReading
    @State private var hovering = false
    @Environment(\.panelPreview) private var preview
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private var revealed: Bool { hovering || preview.hovered == reading.id }
    private var nearlyFull: Bool { (reading.share ?? 0) >= MenuBarLevels.nearlyFull }

    var body: some View {
        VStack(alignment: .leading, spacing: 5) {
            ZStack(alignment: .leading) {
                HStack(spacing: Tokens.Spacing.xs) {
                    Text(reading.title).foregroundStyle(Tokens.Palette.secondary)
                    Spacer(minLength: 0)
                    Text(reading.value).fontWeight(.semibold)
                        .foregroundStyle(nearlyFull ? Tokens.Palette.warning : Tokens.Palette.primary)
                        .contentTransition(.numericText())
                }
                .opacity(revealed ? 0 : 1)
                Text(reading.detail).foregroundStyle(Tokens.Palette.primary).minimumScaleFactor(0.8)
                    .opacity(revealed ? 1 : 0)
            }
            .font(Tokens.Typography.metadata.monospacedDigit()).lineLimit(1)
            if let share = reading.share {
                GeometryReader { box in
                    ZStack(alignment: .leading) {
                        Rectangle().fill(Tokens.Palette.elevated)
                        Rectangle().fill(nearlyFull ? Tokens.Palette.warning : Tokens.Palette.action)
                            .frame(width: box.size.width * min(1, max(0.02, share)))
                    }
                }
                .frame(height: revealed ? 6 : 4)
                .frame(height: 6, alignment: .bottom)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .contentShape(Rectangle())
        .animation(reduceMotion ? nil : .easeOut(duration: 0.14), value: revealed)
        .animation(reduceMotion ? nil : .snappy(duration: 0.3), value: reading.share)
        .onHover { hovering = $0 }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(reading.title)
        .accessibilityValue(reading.share == nil ? reading.value : "\(reading.value), \(reading.detail)")
    }
}

// MARK: - Problems

/// Something that needs a look: always in view, and whole.
struct PanelNotice: View {
    enum Tone { case good, warning, danger }

    let text: String
    let tone: Tone
    /// Where it is dealt with.
    var open: (() -> Void)?
    @State private var hovering = false

    var body: some View {
        if let open {
            Button(action: open) { line }.buttonStyle(.plain).onHover { hovering = $0 }
                .accessibilityHint("Opens its details")
        } else {
            line.accessibilityElement(children: .combine)
        }
    }

    private var line: some View {
        HStack(alignment: .firstTextBaseline, spacing: Tokens.Spacing.sm) {
            Image(systemName: tone == .good ? "checkmark" : "exclamationmark.triangle.fill")
                .font(.system(size: 10)).foregroundStyle(color)
            Text(text).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.primary)
                .lineLimit(3).fixedSize(horizontal: false, vertical: true).help(text)
            Spacer(minLength: 0)
            if open != nil {
                Image(systemName: "chevron.right").font(.system(size: 9, weight: .semibold))
                    .foregroundStyle(hovering ? Tokens.Palette.primary : Tokens.Palette.tertiary)
            }
        }
        .padding(.horizontal, 10).padding(.vertical, 7)
        .background(color.opacity(hovering ? 0.2 : 0.12), in: PodPanel(cut: 7))
        .contentShape(Rectangle())
    }

    private var color: Color {
        switch tone {
        case .good: Tokens.Palette.success
        case .warning: Tokens.Palette.warning
        case .danger: Tokens.Palette.danger
        }
    }

    /// "memory pressure is high" as a sentence starts.
    static func sentence(_ text: String) -> String { text.prefix(1).uppercased() + text.dropFirst() }
}

// MARK: - Workloads

struct PanelWorkload: Identifiable, Equatable, Sendable {
    let id: String
    let name: String
    var icon = "container"
    var cores: Double?
    var memoryBytes: UInt64?
    /// Near its limits, by the engine's own rule.
    var warning: String?
    /// The page of the job it belongs to, where its creator named one.
    var link: URL?
    var help = ""

    static func busier(_ lhs: PanelWorkload, _ rhs: PanelWorkload) -> Bool {
        let left = lhs.cores ?? -1, right = rhs.cores ?? -1
        return left == right ? lhs.name.localizedStandardCompare(rhs.name) == .orderedAscending : left > right
    }

    var cpuText: String { cores.map { String(format: "%.2f cores", $0) } ?? "—" }
    var fullText: String {
        [cores.map { String(format: "%.2f cores", $0) }, memoryBytes.map(ByteFormat.string)].compactMap { $0 }
            .joined(separator: " · ")
    }
}

struct PanelRowAction: Identifiable {
    let id: String
    let title: String
    let symbol: String
    /// Asks by turning into the word before it acts.
    var confirms = false
    let run: () -> Void
}

/// The busiest workloads, and the others behind one line.
struct PanelWorkloads: View {
    static let shown = 3
    static let most = 8

    let items: [PanelWorkload]
    let openAll: () -> Void
    let open: (PanelWorkload) -> Void
    let actions: (PanelWorkload) -> [PanelRowAction]
    @State private var expanded = false
    @Environment(\.panelPreview) private var preview

    var body: some View {
        let expanded = expanded || preview.showsAll
        VStack(spacing: 0) {
            ForEach(items.prefix(expanded ? Self.most : Self.shown)) { item in
                PanelWorkloadRow(item: item, open: { open(item) }, actions: actions(item))
            }
            if items.count > Self.shown {
                PanelLine(
                    title: expanded ? "Fewer" : "\(items.count - Self.shown) more", icon: nil, summary: "",
                    expanded: expanded
                ) { self.expanded.toggle() }
            }
            if expanded, items.count > Self.most {
                Button("All \(items.count)", action: openAll).buttonStyle(.link).font(Tokens.Typography.metadata)
                    .frame(maxWidth: .infinity, alignment: .leading).padding(.horizontal, 30).padding(.bottom, 4)
            }
        }
        .padding(.horizontal, -Tokens.Spacing.sm)
    }
}

private struct PanelWorkloadRow: View {
    let item: PanelWorkload
    let open: () -> Void
    let actions: [PanelRowAction]
    @State private var hovering = false
    @State private var asking: String?
    @FocusState private var focus: String?
    @Environment(\.panelPreview) private var preview
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private var revealed: Bool { hovering || focus != nil || preview.hovered == item.id }

    var body: some View {
        HStack(spacing: 2) {
            Button(action: open) {
                HStack(spacing: Tokens.Spacing.sm) {
                    WorkspaceIcon(name: item.icon, size: 14, fallback: "shippingbox")
                        .foregroundStyle(item.warning == nil ? Tokens.Palette.accentText : Tokens.Palette.warning)
                    Text(item.name).font(.system(size: 12, weight: .medium)).foregroundStyle(Tokens.Palette.primary)
                        .lineLimit(1).truncationMode(.middle)
                    Spacer(minLength: Tokens.Spacing.xs)
                    Text(revealed ? item.fullText : item.cpuText)
                        .font(Tokens.Typography.metadata.monospacedDigit()).foregroundStyle(Tokens.Palette.secondary)
                        .lineLimit(1).fixedSize()
                        .contentTransition(.opacity)
                }
                .frame(height: 30).contentShape(Rectangle())
            }
            .buttonStyle(.plain).focused($focus, equals: "open")
            .accessibilityLabel("Open \(item.name)")
            .accessibilityValue([item.fullText, item.warning].compactMap { $0 }.joined(separator: ", "))
            HStack(spacing: 0) {
                ForEach(actions) { action in button(action) }
            }
            .frame(width: revealed ? nil : 0, alignment: .leading).fixedSize(horizontal: revealed, vertical: false)
            .opacity(revealed ? 1 : 0)
            .allowsHitTesting(revealed)
        }
        .padding(.leading, Tokens.Spacing.sm).padding(.trailing, revealed ? 14 : Tokens.Spacing.sm)
        .background { if revealed { PodTag().fill(Tokens.Palette.elevated) } }
        .contentShape(Rectangle())
        .animation(reduceMotion ? nil : .easeOut(duration: 0.14), value: revealed)
        .animation(reduceMotion ? nil : .easeOut(duration: 0.14), value: asking)
        .onHover {
            hovering = $0
            if !$0 { asking = nil }
        }
        .help([item.help, item.warning ?? ""].filter { !$0.isEmpty }.joined(separator: "\n"))
        .contextMenu {
            Button("Open", action: open)
            ForEach(actions) { action in Button(action.title, action: action.run) }
        }
    }

    private func button(_ action: PanelRowAction) -> some View {
        Button {
            if action.confirms, asking != action.id { asking = action.id } else { action.run() }
        } label: {
            Group {
                if asking == action.id {
                    Text("\(action.title)?").font(.system(size: 11, weight: .semibold))
                        .foregroundStyle(Tokens.Palette.danger).padding(.horizontal, 4)
                } else {
                    Image(systemName: action.symbol).font(.system(size: 10, weight: .medium))
                        .foregroundStyle(Tokens.Palette.secondary).frame(width: 22)
                }
            }
            .frame(height: 24).contentShape(Rectangle())
        }
        .buttonStyle(.plain).focused($focus, equals: action.id)
        .help(action.title).accessibilityLabel("\(action.title), \(item.name)")
    }
}

// MARK: - Sections

/// A line that opens what is under it.
private struct PanelLine: View {
    let title: String
    let icon: String?
    let summary: String
    var warning = false
    let expanded: Bool
    let toggle: () -> Void
    @State private var hovering = false
    @FocusState private var focused: Bool
    @Environment(\.panelPreview) private var preview
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        let lit = hovering || focused || preview.hovered == title
        Button(action: toggle) {
            HStack(spacing: Tokens.Spacing.sm) {
                if let icon {
                    WorkspaceIcon(name: icon, size: 14).foregroundStyle(Tokens.Palette.secondary)
                } else {
                    Color.clear.frame(width: 14, height: 14)
                }
                Text(title).font(.system(size: 12, weight: icon == nil ? .regular : .medium))
                    .foregroundStyle(icon == nil && !lit ? Tokens.Palette.secondary : Tokens.Palette.primary)
                    .fixedSize()
                Spacer(minLength: Tokens.Spacing.xs)
                if warning {
                    Image(systemName: "exclamationmark.triangle.fill").font(.system(size: 9))
                        .foregroundStyle(Tokens.Palette.warning)
                }
                Text(summary).font(Tokens.Typography.metadata.monospacedDigit())
                    .foregroundStyle(Tokens.Palette.secondary).lineLimit(1).truncationMode(.tail)
                Image(systemName: "chevron.right").font(.system(size: 9, weight: .semibold))
                    .foregroundStyle(lit ? Tokens.Palette.primary : Tokens.Palette.tertiary)
                    .rotationEffect(.degrees(expanded ? 90 : 0))
            }
            .padding(.horizontal, Tokens.Spacing.sm).frame(height: 30).contentShape(Rectangle())
        }
        .buttonStyle(.plain).focused($focused)
        .background(lit ? Tokens.Palette.elevated : .clear)
        .animation(reduceMotion ? nil : .easeOut(duration: 0.12), value: lit)
        .animation(reduceMotion ? nil : .snappy(duration: 0.2), value: expanded)
        .onHover { hovering = $0 }
        .accessibilityLabel(
            [title, summary, warning ? "needs a look" : ""].filter { !$0.isEmpty }.joined(separator: ", ")
        )
        .accessibilityValue(expanded ? "Open" : "Closed")
    }
}

struct PanelDisclosure<Content: View>: View {
    let section: PanelSection
    let title: String
    let icon: String
    let summary: String
    var warning = false
    @Binding var open: PanelSection?
    @ViewBuilder var content: () -> Content
    @Environment(\.panelPreview) private var preview

    var body: some View {
        let expanded = (preview.section ?? open) == section
        VStack(alignment: .leading, spacing: 0) {
            PanelLine(title: title, icon: icon, summary: summary, warning: warning, expanded: expanded) {
                open = expanded ? nil : section
            }
            if expanded {
                PanelReveal { VStack(alignment: .leading, spacing: 6) { content() } }
                    .padding(.leading, 30).padding(.trailing, Tokens.Spacing.sm).padding(.top, 2).padding(.bottom, 10)
            }
        }
        .padding(.horizontal, -Tokens.Spacing.sm)
    }
}

/// Its content fades in where it opens; the window takes the new height at
/// once, since a menu bar window does not follow an animated one.
private struct PanelReveal<Content: View>: View {
    @ViewBuilder var content: () -> Content
    @State private var shown = false
    @Environment(\.panelPreview) private var preview
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        content()
            .frame(maxWidth: .infinity, alignment: .leading)
            .opacity(shown || reduceMotion || preview.section != nil ? 1 : 0)
            .offset(y: shown || reduceMotion || preview.section != nil ? 0 : -4)
            .onAppear {
                if reduceMotion { shown = true } else { withAnimation(.easeOut(duration: 0.18)) { shown = true } }
            }
    }
}

/// A small text button inside an open section.
struct PanelTextButton: View {
    let title: String
    let action: () -> Void
    @State private var hovering = false

    init(_ title: String, action: @escaping () -> Void) {
        self.title = title
        self.action = action
    }

    var body: some View {
        Button(title, action: action).buttonStyle(.plain).font(Tokens.Typography.metadata.weight(.medium))
            .foregroundStyle(Tokens.Palette.accentText).underline(hovering).onHover { hovering = $0 }
    }
}
