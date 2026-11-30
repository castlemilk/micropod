import MicropodCore
import SwiftUI

// The cache-health views of the Rig tab and the menu-bar panel. Every one
// takes a `RigCacheHealthReport` (or the timeline) the caller built from the
// monitor's reads; none reads anything itself.

extension RigMonitor {
    func cacheHealthInput(now: Date) -> RigCacheHealthInput {
        RigCacheHealthInput(
            report: caches.value, disk: diskUsage.value, containers: containers.value, history: cacheHistory.value,
            historyError: readsCacheHistory() ? cacheHistory.error : nil, metrics: metrics.value,
            growth: cacheGrowth, now: now)
    }

    func cacheHealth(now: Date) -> RigCacheHealthReport {
        var report = RigCacheHealth.make(cacheHealthInput(now: now))
        if !readsCacheHistory() { report.history = .off }
        return report
    }
}

enum RigCacheLayout {
    static let rowHeader: CGFloat = 196
    static let cell: CGFloat = 70
    static let cellHeight: CGFloat = 24
    static let spacing: CGFloat = 3
    static let hourCell: CGFloat = 24
}

// MARK: - Health card

/// Attention, the legend and the workload × cache matrix.
struct RigCacheHealthSection: View {
    let report: RigCacheHealthReport
    let growth: RigCacheGrowth
    let now: Date
    @State private var showQuiet = false
    @State private var showAllAttention = false

    var body: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            if report.empty {
                Text("Reading the cache inventory…").font(Tokens.Typography.body)
                    .foregroundStyle(Tokens.Palette.secondary)
            } else {
                RigCacheSummaryChips(report: report, compact: false)
                if !report.attention.isEmpty {
                    RigCacheAttentionList(
                        items: Array(report.attention.prefix(showAllAttention ? 40 : 5)), compact: false)
                    if report.attention.count > 5 {
                        Button(showAllAttention ? "Show fewer" : "Show all \(report.attention.count)") {
                            showAllAttention.toggle()
                        }
                        .buttonStyle(.link).font(Tokens.Typography.metadata)
                    }
                } else {
                    Label("Nothing needs attention.", systemImage: "checkmark.circle")
                        .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
                }
                Divider()
                RigCacheLegend(states: legendStates)
                if report.columns.isEmpty {
                    Text("No workload has a cache store or a recorded job yet.")
                        .font(Tokens.Typography.body).foregroundStyle(Tokens.Palette.secondary)
                } else {
                    ScrollView(.horizontal) {
                        RigCacheMatrix(report: report, growth: growth, now: now, showQuiet: $showQuiet)
                            .padding(.bottom, 4)
                    }
                    .scrollIndicators(.automatic)
                }
                Text(footnote).font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.tertiary)
                    .fixedSize(horizontal: false, vertical: true)
            }
        }
    }

    private var legendStates: [RigCacheHealthState] {
        RigCacheHealthState.allCases.filter { $0 != .unknown || (report.counts[.unknown] ?? 0) > 0 }
    }

    private var footnote: String {
        var parts = [
            "Each cell is the latest job's outcome and the store's size now. It is not a hit rate: the engine reports whether a job found a store, not how much of its work the store saved."
        ]
        switch report.history {
        case .read(let from, let gap):
            parts.append(
                "Jobs: the local Cuttlefish agent's records of the last 24 h\(from.map { " (complete from \(RigFormat.clock($0)))" } ?? "")\(gap ? ", with records missing between two reads" : "")."
            )
        case .unavailable(let error):
            parts.append("No per-job records (\(error)): the cells show stores only.")
        case .off: parts.append("Per-job records are off in Settings: the cells show stores only.")
        case .notRead: parts.append("Per-job records are not read yet.")
        }
        if report.unreadablePlans > 0 {
            parts.append("\(report.unreadablePlans) job(s) had no readable cache plan and are left out.")
        }
        return parts.joined(separator: " ")
    }
}

// MARK: - Summary chips

/// Cell counts by state, worst first: glyph, count, title.
struct RigCacheSummaryChips: View {
    let report: RigCacheHealthReport
    var compact: Bool

    var body: some View {
        let workloads = report.groups.reduce(0) { $0 + $1.rows.count }
        HStack(spacing: compact ? 8 : 12) {
            ForEach(report.summary.prefix(compact ? 4 : 8), id: \.state) { entry in
                HStack(spacing: 3) {
                    Image(systemName: entry.state.symbol).font(.system(size: compact ? 9 : 10, weight: .semibold))
                        .foregroundStyle(entry.state.color)
                    Text("\(entry.count)").monospacedDigit().foregroundStyle(Tokens.Palette.primary)
                    Text(entry.state.title.lowercased()).foregroundStyle(Tokens.Palette.secondary)
                }
                .help(
                    "\(entry.count) cell\(entry.count == 1 ? "" : "s") \(entry.state.title.lowercased()): \(entry.state.meaning)"
                )
                .accessibilityElement(children: .combine)
            }
            Spacer(minLength: 4)
            if !compact {
                Text(
                    "\(workloads) workload\(workloads == 1 ? "" : "s") · \(report.jobs) job\(report.jobs == 1 ? "" : "s") in 24 h"
                )
                .foregroundStyle(Tokens.Palette.tertiary)
            }
        }
        .font(compact ? .system(size: 10) : Tokens.Typography.metadata)
        .lineLimit(1)
    }
}

// MARK: - Attention

struct RigCacheAttentionList: View {
    let items: [RigCacheAttention]
    var compact: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: compact ? 3 : 6) {
            ForEach(items) { item in
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    Image(systemName: symbol(item.severity)).font(.system(size: compact ? 9 : 11))
                        .foregroundStyle(color(item.severity)).frame(width: compact ? 11 : 14)
                    VStack(alignment: .leading, spacing: 1) {
                        Text(compact ? item.compactTitle : item.title).foregroundStyle(Tokens.Palette.primary)
                            .lineLimit(compact ? 1 : 2).truncationMode(.tail)
                        if !compact, !item.detail.isEmpty {
                            Text(item.detail).font(.system(size: 10)).foregroundStyle(Tokens.Palette.secondary)
                                .lineLimit(2).fixedSize(horizontal: false, vertical: true)
                        }
                    }
                }
                .help(item.detail.isEmpty ? item.title : "\(item.title)\n\(item.detail)")
                .accessibilityElement(children: .combine)
                .accessibilityLabel("\(label(item.severity)): \(item.title). \(item.detail)")
            }
        }
        .font(compact ? .system(size: 10) : Tokens.Typography.metadata)
    }

    private func symbol(_ severity: RigCacheAttention.Severity) -> String {
        switch severity {
        case .danger: "exclamationmark.octagon.fill"
        case .warning: "exclamationmark.triangle.fill"
        case .info: "info.circle"
        }
    }

    private func color(_ severity: RigCacheAttention.Severity) -> Color {
        switch severity {
        case .danger: Tokens.Palette.danger
        case .warning: Tokens.Palette.warning
        case .info: Tokens.Palette.tertiary
        }
    }

    private func label(_ severity: RigCacheAttention.Severity) -> String {
        switch severity {
        case .danger: "Problem"
        case .warning: "Warning"
        case .info: "Note"
        }
    }
}

// MARK: - Legend

struct RigCacheLegend: View {
    let states: [RigCacheHealthState]

    var body: some View {
        RigFlowLayout(spacing: 14, lineSpacing: 6) {
            ForEach(states) { state in
                HStack(spacing: 5) {
                    RigCacheSwatch(state: state)
                    Text(state.title).fontWeight(.medium).foregroundStyle(Tokens.Palette.primary)
                    Text(state.meaning).foregroundStyle(Tokens.Palette.secondary)
                }
                .accessibilityElement(children: .combine)
            }
        }
        .font(.system(size: 10))
    }
}

/// A small cell: the state's fill, outline and symbol.
struct RigCacheSwatch: View {
    let state: RigCacheHealthState
    var size: CGFloat = 16

    var body: some View {
        ZStack {
            RigCacheCellShape(state: state)
            Image(systemName: state.symbol).font(.system(size: size * 0.5, weight: .semibold))
                .foregroundStyle(state.color)
        }
        .frame(width: size, height: size)
    }
}

/// A cell's background: a tint and an outline in the state's colour; dashed
/// for an empty store, none for an unused one.
struct RigCacheCellShape: View {
    let state: RigCacheHealthState

    var body: some View {
        let shape = RoundedRectangle(cornerRadius: 4, style: .continuous)
        switch state {
        case .unused:
            shape.fill(Color.clear)
        case .empty, .unknown:
            // Quiet: an empty store is common and rarely the problem.
            shape.strokeBorder(state.color.opacity(0.55), style: StrokeStyle(lineWidth: 1, dash: [3, 2]))
        default:
            shape.fill(state.color.opacity(Tokens.CacheHealth.fillOpacity))
                .overlay(shape.strokeBorder(state.color.opacity(0.55), lineWidth: 1))
        }
    }
}

// MARK: - Matrix

struct RigCacheMatrix: View {
    let report: RigCacheHealthReport
    let growth: RigCacheGrowth
    let now: Date
    @Binding var showQuiet: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: RigCacheLayout.spacing) {
            header
            ForEach(report.groups) { group in
                groupHeader(group.tier, count: group.rows.count)
                ForEach(group.rows) { row in
                    RigCacheMatrixRow(row: row, columns: report.columns, growth: growth, now: now)
                }
            }
            if !report.quiet.isEmpty {
                DisclosureGroup(isExpanded: $showQuiet) {
                    VStack(alignment: .leading, spacing: RigCacheLayout.spacing) {
                        ForEach(report.quiet) { row in
                            RigCacheMatrixRow(row: row, columns: report.columns, growth: growth, now: now)
                        }
                    }
                } label: {
                    Text(
                        "\(report.quiet.count) more with nothing cached and no job seen: \(report.quiet.prefix(4).map(\.project).joined(separator: ", "))\(report.quiet.count > 4 ? "…" : "")"
                    )
                    .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary).lineLimit(1)
                }
                .padding(.top, 4)
            }
        }
    }

    private var header: some View {
        HStack(alignment: .bottom, spacing: RigCacheLayout.spacing) {
            Text("Workload").frame(width: RigCacheLayout.rowHeader, alignment: .leading)
            ForEach(report.columns) { kind in
                Text(kind.title).frame(width: RigCacheLayout.cell).help(kind.detail)
            }
        }
        .font(.system(size: 10, weight: .semibold)).foregroundStyle(Tokens.Palette.secondary)
        .lineLimit(1)
    }

    private func groupHeader(_ tier: RigCacheWorkload.Tier, count: Int) -> some View {
        HStack(spacing: 6) {
            Text(tier.title).font(.system(size: 11, weight: .semibold)).foregroundStyle(Tokens.Palette.primary)
            Text(tier.detail).font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary).lineLimit(1)
        }
        .padding(.top, 8).padding(.bottom, 1)
        .accessibilityAddTraits(.isHeader)
    }
}

struct RigCacheMatrixRow: View {
    let row: RigCacheWorkload
    let columns: [RigCacheKind]
    let growth: RigCacheGrowth
    let now: Date

    var body: some View {
        HStack(spacing: RigCacheLayout.spacing) {
            RigCacheRowHeader(row: row, now: now).frame(width: RigCacheLayout.rowHeader, alignment: .leading)
            ForEach(columns) { kind in
                RigCacheMatrixCell(row: row, cell: row.cell(kind), growth: growth, now: now)
            }
        }
    }
}

struct RigCacheRowHeader: View {
    let row: RigCacheWorkload
    let now: Date

    var body: some View {
        VStack(alignment: .leading, spacing: 1) {
            HStack(spacing: 4) {
                Text(row.project).font(.system(size: 11, weight: .medium)).foregroundStyle(Tokens.Palette.primary)
                    .lineLimit(1).truncationMode(.middle)
                ForEach(row.sources, id: \.self) { source in
                    Text(source == .githubActions ? "GHA" : "CF")
                        .font(.system(size: 8, weight: .semibold)).foregroundStyle(Tokens.Palette.secondary)
                        .padding(.horizontal, 3).padding(.vertical, 1)
                        .overlay(Capsule().strokeBorder(Tokens.Palette.separator, lineWidth: 0.5))
                        .help(source.rawValue)
                }
            }
            Text(subtitle).font(.system(size: 9.5)).foregroundStyle(Tokens.Palette.tertiary).lineLimit(1)
                .truncationMode(.tail)
        }
        .help(help)
        .accessibilityElement(children: .combine)
    }

    private var subtitle: String {
        var parts: [String] = []
        if row.tier == .shared {
            parts.append(row.jobs > 0 ? "read by \(row.jobs) job\(row.jobs == 1 ? "" : "s")" : "every job may read it")
        } else if row.jobs > 0 {
            parts.append("\(row.jobs) job\(row.jobs == 1 ? "" : "s")")
        }
        if row.running > 0 { parts.append("\(row.running) running") }
        if let last = row.lastActivity, row.running == 0 { parts.append(RigCacheHealth.shortAgo(last, now: now)) }
        let misses = row.engineSkips.filter { RigCacheSkip.wanted($0.key) }.values.reduce(0, +)
        if row.jobs == 0, misses > 0 { parts.append("\(misses) missed (engine count)") }
        if row.jobs == 0, row.running == 0, row.tier != .shared, misses == 0 {
            let last = row.cells.values.compactMap(\.lastUsed).max()
            parts.append(last.map { "used \(RigCacheHealth.shortAgo($0, now: now))" } ?? "no job seen")
        }
        if let share = row.proxy.requests > 0 ? Double(row.proxy.localHits) / Double(row.proxy.requests) : nil {
            parts.append("proxy \(Int((share * 100).rounded()))% local")
        }
        return parts.joined(separator: " · ")
    }

    private var help: String {
        var lines = ["\(row.project) · \(row.tier.title)"]
        if !row.scopes.isEmpty { lines.append("Scopes: \(row.scopes.joined(separator: ", "))") }
        if !row.sources.isEmpty { lines.append("Jobs from \(row.sources.map(\.rawValue).joined(separator: " and "))") }
        if row.proxy.requests > 0 {
            lines.append(
                "Dependency proxy: \(row.proxy.localHits) of \(row.proxy.requests) requests answered from its local store over \(row.proxy.jobs) jobs"
            )
        }
        if !row.engineSkips.isEmpty {
            lines.append(
                "Engine skips since it started (all tools): "
                    + row.engineSkips.sorted { $0.key < $1.key }.map { "\($0.key) \($0.value)" }.joined(separator: ", ")
            )
        }
        return lines.joined(separator: "\n")
    }
}

struct RigCacheMatrixCell: View {
    let row: RigCacheWorkload
    let cell: RigCacheCell
    let growth: RigCacheGrowth
    let now: Date
    @State private var showing = false
    @State private var hovering = false

    var body: some View {
        Button {
            if cell.state != .unused || !cell.stores.isEmpty || cell.tally.jobs > 0 { showing = true }
        } label: {
            ZStack {
                RigCacheCellShape(state: cell.state)
                if hovering, cell.state != .unused {
                    RoundedRectangle(cornerRadius: 4).strokeBorder(Tokens.Palette.focus, lineWidth: 1.5)
                }
                content
            }
            .frame(width: RigCacheLayout.cell, height: RigCacheLayout.cellHeight)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .onHover { hovering = $0 }
        .help("\(cell.state.title)\(cell.headline.isEmpty ? "" : " · \(cell.headline)"): \(cell.why)")
        .accessibilityLabel("\(row.project) \(row.tier.short), \(cell.accessibilityLabel)")
        .popover(isPresented: $showing, arrowEdge: .bottom) {
            RigCacheCellDetail(row: row, cell: cell, growth: growth, now: now)
        }
    }

    @ViewBuilder private var content: some View {
        if cell.state == .unused {
            Text("–").font(.system(size: 10)).foregroundStyle(Tokens.CacheHealth.unused)
        } else {
            HStack(spacing: 3) {
                Image(systemName: cell.state.symbol).font(.system(size: 9, weight: .semibold))
                    .foregroundStyle(cell.state.color)
                Text(cell.headline).font(.system(size: 10).monospacedDigit())
                    .foregroundStyle(
                        [.empty, .unknown].contains(cell.state) ? Tokens.Palette.tertiary : Tokens.Palette.primary
                    )
                    .lineLimit(1).minimumScaleFactor(0.8)
                if cell.liveJobs > 0 {
                    Circle().fill(Tokens.Palette.accent).frame(width: 4, height: 4)
                        .accessibilityLabel("in use now")
                }
            }
            .padding(.horizontal, 4)
        }
    }
}

// MARK: - Cell detail

struct RigCacheCellDetail: View {
    let row: RigCacheWorkload
    let cell: RigCacheCell
    let growth: RigCacheGrowth
    let now: Date

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 10) {
                VStack(alignment: .leading, spacing: 3) {
                    Text("\(row.project) · \(cell.kind.title)").font(Tokens.Typography.section)
                    Text("\(row.tier.title)\(row.scopes.isEmpty ? "" : " · \(row.scopes.joined(separator: ", "))")")
                        .font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary).lineLimit(2)
                        .textSelection(.enabled)
                }
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    RigCacheSwatch(state: cell.state, size: 18)
                    VStack(alignment: .leading, spacing: 2) {
                        Text("\(cell.state.title)\(cell.headline.isEmpty ? "" : " · \(cell.headline)")")
                            .font(.system(size: 12, weight: .semibold))
                        Text(cell.why).foregroundStyle(Tokens.Palette.secondary)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                }
                if !cell.stores.isEmpty { storesSection }
                if cell.tally.jobs > 0 { jobsSection }
                if cell.kind == .goBuild, !cell.tally.lowers.isEmpty || cell.tally.upperJobs > 0 { sealedSection }
                if let proxy = cell.proxy, proxy.requests > 0 { proxySection(proxy) }
                if !cell.sealedFailures.isEmpty {
                    section("Sealed seeds") {
                        ForEach(cell.sealedFailures, id: \.self) { line in
                            Text(line).foregroundStyle(Tokens.Palette.danger).textSelection(.enabled)
                        }
                    }
                }
                footer
            }
            .font(.system(size: 11))
            .padding(14)
        }
        .frame(width: 400)
        .frame(maxHeight: 520)
    }

    private var storesSection: some View {
        section("Stores") {
            ForEach(cell.stores) { store in
                VStack(alignment: .leading, spacing: 1) {
                    HStack {
                        Text(store.title).lineLimit(1).truncationMode(.middle).textSelection(.enabled)
                        Spacer(minLength: 6)
                        Text(RigFormat.bytes(store.bytes)).monospacedDigit()
                    }
                    Text(storeLine(store)).font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary)
                }
            }
        }
    }

    private func storeLine(_ store: RigCacheStoreRef) -> String {
        let source: String =
            switch store.source {
            case .scope: "engine store"
            case .shared: "shared L0 store, read copy-on-write"
            case .golden: "Cuttlefish golden volume"
            case .sealed: "sealed Go generation"
            }
        var parts = [source]
        if let files = store.files { parts.append("\(files.formatted()) files") }
        if store.source == .golden, let created = store.created {
            parts.append("created \(RigFormat.ago(created, now: now))")
        } else if let last = store.lastUsed {
            parts.append("last used \(RigFormat.ago(last, now: now))")
        }
        if store.inUse { parts.append("in use") }
        if store.dirty { parts.append("dirty (not synced yet)") }
        if store.source == .scope || store.source == .shared,
            let delta = growth.delta(keys: [store.id], current: store.bytes ?? 0, now: now)
        {
            parts.append(
                "\(delta.delta >= 0 ? "+" : "−")\(RigFormat.bytes(UInt64(abs(delta.delta)))) since \(RigFormat.clock(delta.since))"
            )
        }
        return parts.joined(separator: " · ")
    }

    private var jobsSection: some View {
        let tally = cell.tally
        return section("Jobs in the last 24 h") {
            line("Named it", "\(tally.jobs)")
            line(
                "Found a store",
                "\(tally.attached)\(tally.attached > 0 ? " (" + attachModes(tally) + ")" : "")")
            if tally.goldenHits + tally.seeded + tally.cold > 0 {
                line("Goldens", "\(tally.goldenHits) existing · \(tally.seeded) seeded · \(tally.cold) created empty")
            }
            ForEach(tally.skipped.sorted { $0.value > $1.value }, id: \.key) { reason, count in
                line("Skipped", "\(count): \(RigCacheSkip.describe(reason))")
            }
            if !tally.commits.isEmpty {
                line(
                    "Saves",
                    tally.commits.sorted { $0.value > $1.value }.map { "\($0.key) \($0.value)" }.joined(separator: ", ")
                )
            }
            if let last = tally.lastAt { line("Latest job", RigFormat.ago(last, now: now)) }
            if cell.liveJobs > 0 {
                line("Now", "mounted by \(cell.liveJobs) running job\(cell.liveJobs == 1 ? "" : "s")")
            }
        }
    }

    private func attachModes(_ tally: RigCacheAttachTally) -> String {
        var parts: [String] = []
        if tally.readWrite > 0 { parts.append("\(tally.readWrite) as writer") }
        if tally.copyOnWrite > 0 { parts.append("\(tally.copyOnWrite) copy-on-write") }
        if tally.readOnly > 0 { parts.append("\(tally.readOnly) read-only") }
        if tally.shared > 0 { parts.append("\(tally.shared) from the shared L0 store") }
        return parts.joined(separator: ", ")
    }

    private var sealedSection: some View {
        let tally = cell.tally
        return section("Sealed Go store") {
            if !tally.lowers.isEmpty {
                line(
                    "Read",
                    tally.lowers.sorted { $0.key < $1.key }.map { "\($0.key) ×\($0.value)" }.joined(separator: ", "))
            }
            if tally.upperJobs > 0 {
                line(
                    "Wrote",
                    "\(RigFormat.bytes(tally.upperBytes)) of build output into \(tally.upperJobs) job layer\(tally.upperJobs == 1 ? "" : "s")"
                )
            }
            if !tally.harvest.isEmpty {
                line(
                    "Harvest",
                    tally.harvest.sorted { $0.value > $1.value }.map { "\($0.key) \($0.value)" }.joined(separator: ", ")
                )
            }
        }
    }

    private func proxySection(_ proxy: RigCacheProxyTally) -> some View {
        section("Dependency proxy") {
            line(
                "Local",
                "\(proxy.localHits.formatted()) of \(proxy.requests.formatted()) requests (\(Int(((proxy.localShare ?? 0) * 100).rounded()))%)"
            )
            line("Upstream", "\(proxy.upstream.formatted()) · \(proxy.errors) errors · \(proxy.jobs) jobs")
            Text("Measured by the proxy itself: requests it answered from its own store, for this client's downloads.")
                .font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary)
                .fixedSize(horizontal: false, vertical: true)
        }
    }

    @ViewBuilder private var footer: some View {
        if let agesOut = cell.agesOut {
            Text("Unused, the janitor's age limit takes it after \(RigFormat.clock(agesOut)).")
                .font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary)
        }
    }

    private func section<Content: View>(_ title: String, @ViewBuilder content: () -> Content) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(title).font(.system(size: 11, weight: .semibold)).foregroundStyle(Tokens.Palette.secondary)
            content()
        }
    }

    private func line(_ title: String, _ value: String) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Text(title).foregroundStyle(Tokens.Palette.secondary).frame(width: 92, alignment: .leading)
            Text(value).monospacedDigit().fixedSize(horizontal: false, vertical: true).textSelection(.enabled)
        }
    }
}

// MARK: - Timeline

/// Workload × hour: how many of the stores each hour's jobs wanted they
/// found, as the green share of the cell.
struct RigCacheTimelineSection: View {
    let monitor: RigMonitor
    let report: RigCacheHealthReport
    let now: Date
    @State private var kind: RigCacheKind? = nil

    var body: some View {
        let timeline = RigCacheTimeline.make(monitor.cacheHealthInput(now: now), kind: kind)
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            HStack(spacing: Tokens.Spacing.md) {
                Picker("Cache", selection: $kind) {
                    Text("Every cache").tag(RigCacheKind?.none)
                    Divider()
                    ForEach(RigCacheKind.allCases) { kind in Text(kind.title).tag(RigCacheKind?.some(kind)) }
                }
                .pickerStyle(.menu).fixedSize()
                RigCacheTimelineLegend()
                Spacer(minLength: 0)
            }
            switch report.history {
            case .unavailable(let error):
                RigPlaceholder(text: "The Cuttlefish agent's per-job records did not answer: \(error)")
            case .off:
                RigPlaceholder(text: "Per-job records are off in Settings.")
            case .notRead:
                RigPlaceholder(text: "Reading the Cuttlefish agent's per-job records…")
            case .read:
                if timeline.rows.isEmpty {
                    RigPlaceholder(text: "No job recorded in the last 24 hours.")
                } else {
                    ScrollView(.horizontal) { RigCacheTimelineGrid(timeline: timeline, now: now) }
                }
            }
        }
    }
}

struct RigCacheTimelineLegend: View {
    var body: some View {
        HStack(spacing: 12) {
            item(found: 1, label: "all found")
            item(found: 0.5, label: "some missed")
            item(found: 0, label: "none found")
            HStack(spacing: 4) {
                RoundedRectangle(cornerRadius: 2).fill(Tokens.CacheHealth.unused.opacity(0.7)).frame(
                    width: 12, height: 12)
                Text("ran, wanted none")
            }
            HStack(spacing: 4) {
                RoundedRectangle(cornerRadius: 2).strokeBorder(Tokens.Palette.separator, lineWidth: 1)
                    .frame(width: 12, height: 12)
                Text("no job")
            }
        }
        .font(.system(size: 10)).foregroundStyle(Tokens.Palette.secondary)
    }

    private func item(found: Double, label: String) -> some View {
        HStack(spacing: 4) {
            RigCacheHourBar(bucket: .init(jobs: 1, wanted: 2, found: Int(found * 2))).frame(width: 12, height: 12)
            Text(label)
        }
    }
}

struct RigCacheTimelineGrid: View {
    let timeline: RigCacheTimeline
    let now: Date

    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack(spacing: 2) {
                Text("Workload").frame(width: RigCacheLayout.rowHeader, alignment: .leading)
                ForEach(0..<timeline.hours, id: \.self) { index in
                    // A label may run past its hour: the next one is three over.
                    Text(index % 3 == 0 || index == timeline.hours - 1 ? label(index) : "")
                        .lineLimit(1).fixedSize()
                        .frame(width: RigCacheLayout.hourCell, alignment: .leading)
                }
            }
            .font(.system(size: 9).monospacedDigit()).foregroundStyle(Tokens.Palette.tertiary)
            ForEach(timeline.rows) { row in
                HStack(spacing: 2) {
                    HStack(spacing: 4) {
                        Text(row.project).font(.system(size: 11, weight: .medium)).lineLimit(1)
                        Text("\(row.tier.short) · \(row.jobs)").font(.system(size: 9.5))
                            .foregroundStyle(Tokens.Palette.tertiary).lineLimit(1)
                    }
                    .frame(width: RigCacheLayout.rowHeader, alignment: .leading)
                    ForEach(Array(row.buckets.enumerated()), id: \.offset) { index, bucket in
                        RigCacheHourBar(bucket: bucket)
                            .frame(width: RigCacheLayout.hourCell - 2, height: 18)
                            .frame(width: RigCacheLayout.hourCell, alignment: .leading)
                            .help(help(row, index, bucket))
                            .accessibilityLabel(help(row, index, bucket))
                    }
                }
            }
        }
    }

    private func label(_ index: Int) -> String {
        index == timeline.hours - 1
            ? "now" : String(format: "%02d:00", Calendar.current.component(.hour, from: timeline.hour(index)))
    }

    private func help(_ row: RigCacheTimeline.Row, _ index: Int, _ bucket: RigCacheTimeline.Bucket) -> String {
        let start = timeline.hour(index)
        let range =
            "\(start.formatted(date: .omitted, time: .shortened))–\(start.addingTimeInterval(3600).formatted(date: .omitted, time: .shortened))"
        guard bucket.jobs > 0 else { return "\(row.project) · \(range): no job" }
        let jobs = "\(bucket.jobs) job\(bucket.jobs == 1 ? "" : "s")"
        guard bucket.wanted > 0 else { return "\(row.project) · \(range): \(jobs), none wanted this cache" }
        return "\(row.project) · \(range): \(jobs) found \(bucket.found) of the \(bucket.wanted) stores they wanted"
    }
}

/// One hour: the found share as a green bar from the bottom over the missed
/// share in amber, so the proportion reads by height as well as colour.
struct RigCacheHourBar: View {
    let bucket: RigCacheTimeline.Bucket

    var body: some View {
        GeometryReader { proxy in
            let shape = RoundedRectangle(cornerRadius: 2, style: .continuous)
            switch bucket.state {
            case .none:
                shape.strokeBorder(Tokens.Palette.separator.opacity(0.7), lineWidth: 0.75)
            case .nothingWanted:
                shape.fill(Tokens.CacheHealth.unused.opacity(0.7))
            default:
                let share = bucket.share ?? 0
                ZStack(alignment: .bottom) {
                    shape.fill(Tokens.CacheHealth.missed.opacity(0.75))
                    Rectangle().fill(Tokens.CacheHealth.warm)
                        .frame(height: proxy.size.height * share)
                }
                .clipShape(shape)
            }
        }
    }
}

// MARK: - Budget

struct RigCacheBudgetSection: View {
    let budget: RigCacheBudget
    let now: Date

    var body: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            if let used = budget.usedBytes {
                HStack(alignment: .firstTextBaseline) {
                    Text(
                        "\(RigFormat.bytes(used))\(budget.budgetBytes.map { " of \(RigFormat.bytes($0))" } ?? "")\(budget.utilization.map { " (\(Int(($0 * 100).rounded()))%)" } ?? "")"
                    )
                    .font(.system(size: 12, weight: .semibold).monospacedDigit())
                    if let growth = budget.growth {
                        Text(
                            "\(growth.delta >= 0 ? "+" : "−")\(RigFormat.bytes(UInt64(abs(growth.delta)))) since \(RigFormat.clock(growth.since))"
                        )
                        .font(Tokens.Typography.metadata.monospacedDigit()).foregroundStyle(Tokens.Palette.secondary)
                        .help(
                            "Measured by this app from its own reads, every 5 minutes while the panel or Rig tab is open"
                        )
                    }
                    Spacer()
                    if let free = budget.diskFreeBytes, let total = budget.diskTotalBytes {
                        Text("Cache disk \(RigFormat.bytes(free)) free of \(RigFormat.bytes(total))")
                            .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
                    }
                }
                if let utilization = budget.utilization {
                    RigBudgetBar(utilization: utilization)
                        .frame(height: 8)
                        .accessibilityLabel("Shared cache budget used")
                        .accessibilityValue("\(Int(utilization * 100)) percent")
                }
                if !budget.segments.isEmpty {
                    Text("What holds it, most recently used on the left; the janitor takes from the right")
                        .font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary)
                    RigLRUBar(segments: budget.segments, next: Set(budget.next.map(\.id)), now: now)
                        .frame(height: 22)
                    nextList
                }
                Text(sweepLine).font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary)
                    .fixedSize(horizontal: false, vertical: true)
            } else {
                RigPlaceholder(text: "The cache inventory is not read yet.")
            }
        }
    }

    private var nextList: some View {
        VStack(alignment: .leading, spacing: 3) {
            Text(
                budget.overBudget
                    ? "Over budget: the janitor takes these first" : "First out, under budget pressure or the age limit"
            )
            .font(.system(size: 11, weight: .semibold)).foregroundStyle(Tokens.Palette.secondary)
            ForEach(Array(budget.next.enumerated()), id: \.element.id) { index, segment in
                HStack(spacing: 6) {
                    Text("\(index + 1).").foregroundStyle(Tokens.Palette.tertiary).frame(
                        width: 16, alignment: .trailing)
                    Text("\(segment.scope) · \(segment.unit)").lineLimit(1).truncationMode(.middle)
                    Text(RigFormat.bytes(segment.bytes)).monospacedDigit()
                    Text(
                        "last used \(RigFormat.ago(segment.lastUsed, now: now))\(segment.agesOut.map { " · age limit \(RigFormat.clock($0))" } ?? "")"
                    )
                    .foregroundStyle(Tokens.Palette.tertiary).lineLimit(1)
                }
                .font(.system(size: 11))
            }
            if budget.next.isEmpty {
                Text("Every unit with content is held by a job or not synced yet.").font(.system(size: 11))
                    .foregroundStyle(Tokens.Palette.secondary)
            }
        }
    }

    private var sweepLine: String {
        var parts: [String] = []
        if let maxAge = budget.maxAgeDays, maxAge > 0 {
            parts.append(
                "Units unused for \(maxAge) days go at the next sweep; over budget, Go build caches are trimmed oldest file first before whole units go."
            )
        }
        if let evictions = budget.evictions {
            parts.append(
                evictions == 0
                    ? "No eviction since the engine started."
                    : "\(evictions) sweep\(evictions == 1 ? "" : "s") evicted \(RigFormat.bytes(budget.evictedBytes)) since the engine started\(budget.lastSweep.map { ", last \(RigFormat.ago($0, now: now))" } ?? "")."
            )
        }
        return parts.joined(separator: " ")
    }
}

struct RigBudgetBar: View {
    let utilization: Double

    var body: some View {
        GeometryReader { proxy in
            ZStack(alignment: .leading) {
                Capsule().fill(Tokens.Palette.separator.opacity(0.5))
                Capsule().fill(utilization > 0.9 ? Tokens.Palette.warning : Tokens.Palette.accent)
                    .frame(width: max(3, proxy.size.width * min(1, utilization)))
                // The janitor's threshold.
                Rectangle().fill(Tokens.Palette.tertiary).frame(width: 1)
                    .offset(x: proxy.size.width - 1)
            }
        }
    }
}

/// The units with content end to end by size, most recently used first; the
/// next the janitor takes are outlined.
struct RigLRUBar: View {
    let segments: [RigCacheBudget.Segment]
    let next: Set<String>
    let now: Date

    var body: some View {
        GeometryReader { proxy in
            let total = max(1, segments.reduce(0.0) { $0 + Double($1.bytes) })
            let gaps = CGFloat(max(0, segments.count - 1))
            let width = max(0, proxy.size.width - gaps)
            HStack(spacing: 1) {
                ForEach(Array(segments.enumerated()), id: \.element.id) { index, segment in
                    let share = Double(segment.bytes) / total
                    RoundedRectangle(cornerRadius: 2)
                        .fill(color(segment).opacity(index % 2 == 0 ? 0.42 : 0.28))
                        .overlay {
                            if next.contains(segment.id) {
                                RoundedRectangle(cornerRadius: 2)
                                    .strokeBorder(
                                        Tokens.Palette.warning, style: StrokeStyle(lineWidth: 1.5, dash: [3, 2]))
                            }
                        }
                        .overlay(alignment: .leading) {
                            if width * share > 56 {
                                Text(label(segment))
                                    .font(.system(size: 9, weight: .medium)).foregroundStyle(Tokens.Palette.primary)
                                    .lineLimit(1).truncationMode(.tail).padding(.horizontal, 4)
                            }
                        }
                        .frame(width: max(2, width * share))
                        .help(
                            "\(segment.scope)/\(segment.unit) · \(RigFormat.bytes(segment.bytes)) · last used \(RigFormat.ago(segment.lastUsed, now: now))\(segment.inUse ? " · in use" : "")\(segment.dirty ? " · dirty" : "")"
                        )
                }
            }
        }
    }

    private func label(_ segment: RigCacheBudget.Segment) -> String {
        segment.scope == "global"
            ? "L0 \(segment.unit)" : "\(RigCacheNames.parse(segment.scope).base) · \(segment.unit)"
    }

    private func color(_ segment: RigCacheBudget.Segment) -> Color {
        if !segment.evictable { return Tokens.Palette.tertiary }
        return segment.layer == "L0" ? Tokens.Chart.cpu : Tokens.Chart.memory
    }
}

// MARK: - Sealed store

struct RigSealedStoreSection: View {
    let sealed: RigSealedHealth?
    let read: Bool
    let now: Date

    var body: some View {
        if let sealed {
            VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
                header(sealed)
                if !sealed.series.isEmpty { seriesTable(sealed) }
                if !sealed.seeds.isEmpty { seedsTable(sealed) }
                if !sealed.readers.isEmpty { readers(sealed) }
            }
        } else {
            RigPlaceholder(text: read ? "The engine reports no sealed store." : "Not read yet.")
        }
    }

    private func header(_ sealed: RigSealedHealth) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                Text("Mode \(sealed.mode)\(sealed.whyNot.map { " (\($0))" } ?? "")")
                    .font(.system(size: 12, weight: .semibold))
                Text(
                    "\(RigFormat.bytes(sealed.usedBytes)) of \(RigFormat.bytes(sealed.maxBytes)) · held \(RigFormat.bytes(sealed.heldBytes)) · \(sealed.queued) queued · \(sealed.running ?? "none running")"
                )
                .font(Tokens.Typography.metadata.monospacedDigit()).foregroundStyle(Tokens.Palette.secondary)
            }
            if let used = sealed.usedBytes, let max = sealed.maxBytes, max > 0 {
                RigBudgetBar(utilization: Double(used) / Double(max)).frame(height: 6)
            }
            ForEach(sealed.toolchains) { toolchain in
                Label(
                    "\(toolchain.pinned ? "Pinned" : "Not pinned (its jobs' writes are not harvested)"): \(toolchain.goVersion ?? "?") · \(toolchain.reference)",
                    systemImage: toolchain.pinned ? "pin.fill" : "pin.slash"
                )
                .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary).lineLimit(1)
                .truncationMode(.middle).textSelection(.enabled)
            }
            if !sealed.views.isEmpty {
                Text(
                    "Job views since the engine started: "
                        + sealed.views.sorted { $0.key < $1.key }.map { "\($0.key) \($0.value)" }.joined(
                            separator: " · ")
                        + (sealed.harvest.isEmpty
                            ? ""
                            : " · harvest "
                                + sealed.harvest.sorted { $0.key < $1.key }.map { "\($0.key) \($0.value)" }.joined(
                                    separator: ", "))
                )
                .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.tertiary)
            }
        }
    }

    private func seriesTable(_ sealed: RigSealedHealth) -> some View {
        Grid(alignment: .leading, horizontalSpacing: Tokens.Spacing.md, verticalSpacing: 6) {
            GridRow {
                Text("Series")
                Text("Generations")
                Text("Size").gridColumnAlignment(.trailing)
                Text("Files").gridColumnAlignment(.trailing)
                Text("Published")
            }
            .font(.system(size: 10, weight: .semibold)).foregroundStyle(Tokens.Palette.secondary)
            ForEach(sealed.series) { series in
                GridRow {
                    Text("\(series.name)\(series.goVersion.map { " · \($0)" } ?? "")")
                    HStack(spacing: 4) {
                        ForEach(series.generations, id: \.self) { generation in
                            generationChip(
                                generation, current: generation == series.current,
                                held: series.held.contains(generation))
                        }
                    }
                    Text(RigFormat.bytes(series.bytes))
                    Text((series.files ?? 0).formatted())
                    Text(RigFormat.ago(series.published, now: now)).foregroundStyle(Tokens.Palette.secondary)
                }
                .font(.system(size: 11).monospacedDigit())
            }
        }
    }

    private func generationChip(_ generation: String, current: Bool, held: Bool) -> some View {
        HStack(spacing: 3) {
            if held { Image(systemName: "pin.fill").font(.system(size: 8)) }
            Text(
                generation.hasPrefix("gen-")
                    ? "gen \(Int(generation.dropFirst(4)).map(String.init) ?? String(generation.dropFirst(4)))"
                    : generation)
            if current { Text("current").font(.system(size: 8, weight: .semibold)) }
        }
        .font(.system(size: 10).monospacedDigit())
        .padding(.horizontal, 6).padding(.vertical, 2)
        .foregroundStyle(current ? Tokens.Palette.accentText : Tokens.Palette.secondary)
        .background(Capsule().fill(current ? Tokens.Palette.selection : Color.clear))
        .overlay(
            Capsule().strokeBorder(
                current ? Tokens.Palette.accent.opacity(0.6) : Tokens.Palette.separator, lineWidth: 0.75)
        )
        .help("\(generation)\(current ? ", the current generation" : "")\(held ? ", held by a running job" : "")")
    }

    private func seedsTable(_ sealed: RigSealedHealth) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Text("Seeds").font(.system(size: 11, weight: .semibold)).foregroundStyle(Tokens.Palette.secondary)
            Grid(alignment: .leading, horizontalSpacing: Tokens.Spacing.md, verticalSpacing: 5) {
                GridRow {
                    Text("")
                    Text("Seed")
                    Text("Into")
                    Text("From")
                    Text("Size").gridColumnAlignment(.trailing)
                    Text("CPU").gridColumnAlignment(.trailing)
                    Text("Published")
                    Text("Last read")
                }
                .font(.system(size: 10, weight: .semibold)).foregroundStyle(Tokens.Palette.secondary)
                ForEach(sealed.seeds) { seed in
                    GridRow {
                        Image(
                            systemName: seed.status == "failed"
                                ? "exclamationmark.triangle.fill"
                                : seed.status == "published" ? "checkmark.circle" : "clock"
                        )
                        .foregroundStyle(
                            seed.status == "failed"
                                ? Tokens.Palette.danger
                                : seed.status == "published" ? Tokens.Palette.success : Tokens.Palette.tertiary
                        )
                        .accessibilityLabel(seed.status)
                        Text([seed.kind, seed.config].compactMap { $0 }.joined(separator: " "))
                        Text([seed.series, seed.generation].compactMap { $0 }.joined(separator: " @ "))
                        Text(seed.workload ?? "toolchain").lineLimit(1).truncationMode(.middle).frame(
                            maxWidth: 200, alignment: .leading)
                        Text(RigFormat.bytes(seed.bytes))
                        Text(seed.cpuSeconds.map { String(format: "%.0f s", $0) } ?? "—")
                        Text(seed.status == "failed" ? failure(seed) : RigFormat.ago(seed.published, now: now))
                            .foregroundStyle(seed.status == "failed" ? Tokens.Palette.danger : Tokens.Palette.secondary)
                            .lineLimit(2).frame(maxWidth: 280, alignment: .leading)
                        Text(seed.lastUsed.map { RigFormat.ago($0, now: now) } ?? "—").foregroundStyle(
                            Tokens.Palette.secondary)
                    }
                    .font(.system(size: 11).monospacedDigit())
                    .help(seed.reason ?? seed.id)
                }
            }
        }
    }

    private func failure(_ seed: RigSealedHealth.Seed) -> String {
        [seed.reason, seed.failures.map { "\($0) tries" }, seed.retryAt.map { "retry \(RigFormat.clock($0))" }]
            .compactMap { $0 }.joined(separator: " · ")
    }

    private func readers(_ sealed: RigSealedHealth) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Text("Read in the last 24 h").font(.system(size: 11, weight: .semibold))
                .foregroundStyle(Tokens.Palette.secondary)
            ForEach(sealed.readers) { reader in
                HStack(spacing: 6) {
                    Text(reader.title).frame(width: 200, alignment: .leading).lineLimit(1)
                    Text(
                        reader.generations.sorted { $0.key < $1.key }.map { "\($0.key) ×\($0.value)" }.joined(
                            separator: " · ")
                    )
                    .monospacedDigit()
                    if reader.upperBytes > 0 {
                        Text(
                            "· wrote \(RigFormat.bytes(reader.upperBytes))\(reader.harvest.isEmpty ? "" : " · harvest " + reader.harvest.sorted { $0.key < $1.key }.map { "\($0.key) \($0.value)" }.joined(separator: ", "))"
                        )
                        .foregroundStyle(Tokens.Palette.tertiary)
                    }
                }
                .font(.system(size: 11)).lineLimit(1)
            }
        }
    }
}

// MARK: - Menu-bar summary

/// The compact panel's cache health: counts by state and the first items
/// that need attention.
struct RigCacheHealthCompact: View {
    let report: RigCacheHealthReport

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            RigCacheSummaryChips(report: report, compact: true)
            if let first = report.attention.first {
                HStack(spacing: 4) {
                    RigCacheAttentionList(items: [first], compact: true)
                    Spacer(minLength: 2)
                    if report.attention.count > 1 {
                        Text("+\(report.attention.count - 1)").font(.system(size: 10).monospacedDigit())
                            .foregroundStyle(Tokens.Palette.tertiary).fixedSize()
                            .help(report.attention.dropFirst().map(\.title).joined(separator: "\n"))
                    }
                }
            }
        }
        .accessibilityElement(children: .contain)
    }
}

// MARK: - Flow layout

/// Wraps its children onto as many lines as the width needs.
struct RigFlowLayout: Layout {
    var spacing: CGFloat = 8
    var lineSpacing: CGFloat = 4

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let width = proposal.width ?? .infinity
        var x: CGFloat = 0
        var y: CGFloat = 0
        var line: CGFloat = 0
        var widest: CGFloat = 0
        for subview in subviews {
            let size = subview.sizeThatFits(.unspecified)
            if x > 0, x + size.width > width {
                y += line + lineSpacing
                x = 0
                line = 0
            }
            x += size.width + spacing
            line = max(line, size.height)
            widest = max(widest, x - spacing)
        }
        return CGSize(width: proposal.width ?? widest, height: y + line)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        var x = bounds.minX
        var y = bounds.minY
        var line: CGFloat = 0
        for subview in subviews {
            let size = subview.sizeThatFits(.unspecified)
            if x > bounds.minX, x + size.width > bounds.maxX {
                y += line + lineSpacing
                x = bounds.minX
                line = 0
            }
            subview.place(at: CGPoint(x: x, y: y), proposal: ProposedViewSize(size))
            x += size.width + spacing
            line = max(line, size.height)
        }
    }
}
