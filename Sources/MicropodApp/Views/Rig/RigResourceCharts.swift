import Charts
import MicropodCore
import SwiftUI

/// One line of a detail chart: its buckets on the chart's grid.
struct RigChartLine: Identifiable {
    var id: String { name }
    var name: String
    var color: Color
    var values: [Double]
    var area = true
    var dashed = false
}

/// A horizontal rule with its name: a limit (dashed), a peak (dotted), a
/// threshold. Named in the chart's legend, not on the plot, so two rules
/// at the same height never print over each other.
struct RigChartRule: Identifiable {
    var id: String { label }
    var label: String
    var value: Double
    var dotted = false
}

/// A detail chart: lines over time with a legend that names each one and
/// its newest value, rules, pressure shading, OOM-kill marks, and a hover
/// rule that reads every line's value at the pointer.
struct RigDetailChart: View {
    let title: String
    let grid: RigStatsGrid
    let lines: [RigChartLine]
    var rules: [RigChartRule] = []
    /// Per bucket, 0-100: shaded where 10 or more.
    var bands: [Double] = []
    /// Per bucket: events (OOM kills) marked at the top.
    var events: [Double] = []
    var scaleMax: Double?
    var minimumScale: Double = 0
    let format: (Double) -> String

    @State private var hover: Date?

    struct Point: Identifiable {
        var id: String { "\(line)-\(index)" }
        var line: String
        var index: Int
        var date: Date
        var value: Double
        var segment: Int
    }

    private var top: Double {
        let data = lines.flatMap(\.values).filter(\.isFinite).max() ?? 0
        let rule = rules.map(\.value).max() ?? 0
        let value = max(scaleMax ?? 0, data * 1.08, rule * 1.04, minimumScale)
        return value > 0 ? value : 1
    }

    private func date(_ index: Int) -> Date {
        Date(timeIntervalSince1970: Double(grid.startMs + Int64(index) * grid.stepMs + grid.stepMs / 2) / 1000)
    }

    private func points(_ line: RigChartLine) -> [Point] {
        var out: [Point] = []
        var segment = 0
        var gap = false
        for (index, value) in line.values.enumerated() {
            guard value.isFinite else {
                gap = true
                continue
            }
            if gap, !out.isEmpty { segment += 1 }
            gap = false
            out.append(Point(line: line.name, index: index, date: date(index), value: value, segment: segment))
        }
        return out
    }

    private var xTicks: [Date] {
        let span = domain.upperBound.timeIntervalSince(domain.lowerBound)
        return [0.18, 0.5, 0.82].map { domain.lowerBound.addingTimeInterval(span * $0) }
    }

    private var domain: ClosedRange<Date> {
        let start = Date(timeIntervalSince1970: Double(grid.startMs) / 1000)
        let end = Date(timeIntervalSince1970: Double(grid.endMs) / 1000)
        return start...max(end, start.addingTimeInterval(1))
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                Text(title).font(Tokens.Typography.metadata.weight(.semibold)).foregroundStyle(Tokens.Palette.primary)
                Spacer(minLength: 4)
                ForEach(lines) { line in
                    HStack(spacing: 3) {
                        RoundedRectangle(cornerRadius: 1).fill(line.color).frame(
                            width: 10, height: line.dashed ? 1.5 : 3)
                        Text(line.name).foregroundStyle(Tokens.Palette.secondary)
                        Text(RigSeries.last(line.values).map(format) ?? "—").foregroundStyle(Tokens.Palette.primary)
                    }
                    .font(.system(size: 10).monospacedDigit())
                    .accessibilityElement(children: .combine)
                }
            }
            if !rules.isEmpty {
                HStack(spacing: 10) {
                    ForEach(rules) { rule in
                        HStack(spacing: 3) {
                            RigRuleSwatch(dotted: rule.dotted).frame(width: 14, height: 2)
                            Text("\(rule.label) \(format(rule.value))")
                        }
                        .accessibilityElement(children: .combine)
                    }
                }
                .font(.system(size: 10).monospacedDigit()).foregroundStyle(Tokens.Palette.tertiary)
            }
            chart.frame(height: 96)
        }
        .accessibilityElement(children: .contain)
        .accessibilityLabel(title)
    }

    private var chart: some View {
        let top = top
        return Chart {
            bandMarks(top: top)
            ForEach(lines) { line in
                lineMarks(line)
            }
            ForEach(rules) { rule in
                RuleMark(y: .value(rule.label, rule.value))
                    .foregroundStyle(Tokens.Palette.tertiary)
                    .lineStyle(StrokeStyle(lineWidth: 0.75, dash: rule.dotted ? [1, 2] : [4, 3]))
            }
            eventMarks(top: top)
            if let hover { hoverMarks(hover) }
        }
        .chartXScale(domain: domain)
        .chartYScale(domain: 0...top)
        .chartXSelection(value: $hover)
        .chartLegend(.hidden)
        .chartYAxis {
            AxisMarks(position: .trailing, values: .automatic(desiredCount: 3)) { value in
                AxisGridLine().foregroundStyle(Tokens.Palette.separator.opacity(0.6))
                AxisValueLabel {
                    if let v = value.as(Double.self) {
                        // One width for every chart's labels, so the plots
                        // (and their time axes) line up down the pane.
                        Text(format(v)).font(.system(size: 9).monospacedDigit()).lineLimit(1)
                            .frame(width: 50, alignment: .leading)
                    }
                }
            }
        }
        .chartXAxis {
            // Three ticks inside the window, so no label is cut at an edge.
            AxisMarks(values: xTicks) { _ in
                AxisGridLine().foregroundStyle(Tokens.Palette.separator.opacity(0.4))
                AxisValueLabel(format: .dateTime.hour().minute()).font(.system(size: 9))
            }
        }
    }

    @ChartContentBuilder private func bandMarks(top: Double) -> some ChartContent {
        ForEach(Array(bands.enumerated()).filter { $0.element.isFinite && $0.element >= 10 }, id: \.offset) {
            index, value in
            RectangleMark(
                xStart: .value("from", date(index).addingTimeInterval(-Double(grid.stepMs) / 2000)),
                xEnd: .value("to", date(index).addingTimeInterval(Double(grid.stepMs) / 2000)),
                yStart: .value("low", 0), yEnd: .value("high", top)
            )
            .foregroundStyle(Tokens.Palette.warning.opacity(0.06 + 0.16 * min(1, value / 100)))
        }
    }

    @ChartContentBuilder private func lineMarks(_ line: RigChartLine) -> some ChartContent {
        ForEach(points(line)) { point in
            if line.area {
                AreaMark(
                    x: .value("Time", point.date), y: .value(line.name, point.value),
                    series: .value("Series", "\(line.name)-\(point.segment)"), stacking: .unstacked
                )
                .foregroundStyle(line.color.opacity(0.14))
            }
            LineMark(
                x: .value("Time", point.date), y: .value(line.name, point.value),
                series: .value("Series", "\(line.name)-\(point.segment)")
            )
            .foregroundStyle(line.color)
            .lineStyle(StrokeStyle(lineWidth: 1.5, lineCap: .round, dash: line.dashed ? [4, 3] : []))
        }
    }

    @ChartContentBuilder private func eventMarks(top: Double) -> some ChartContent {
        ForEach(Array(events.enumerated()).filter { $0.element.isFinite && $0.element > 0 }, id: \.offset) {
            index, count in
            PointMark(x: .value("Time", date(index)), y: .value("OOM kill", top))
                .symbol(.triangle)
                .symbolSize(30)
                .foregroundStyle(Tokens.Palette.danger)
                .annotation(position: .bottom, spacing: 0) {
                    Text("OOM ×\(Int(count))").font(.system(size: 8)).foregroundStyle(Tokens.Palette.danger)
                }
        }
    }

    @ChartContentBuilder private func hoverMarks(_ hover: Date) -> some ChartContent {
        let index = min(
            max(Int((hover.timeIntervalSince1970 * 1000 - Double(grid.startMs)) / Double(max(grid.stepMs, 1))), 0),
            max(grid.count - 1, 0))
        RuleMark(x: .value("Time", date(index)))
            .foregroundStyle(Tokens.Palette.secondary.opacity(0.6))
            .lineStyle(StrokeStyle(lineWidth: 0.75))
            .annotation(
                position: .top, alignment: .center, spacing: 2, overflowResolution: .init(x: .fit, y: .disabled)
            ) {
                VStack(alignment: .leading, spacing: 1) {
                    Text(date(index).formatted(date: .omitted, time: .standard)).foregroundStyle(
                        Tokens.Palette.secondary)
                    ForEach(lines) { line in
                        let value = index < line.values.count ? line.values[index] : .nan
                        Text("\(line.name) \(value.isFinite ? format(value) : "—")")
                    }
                }
                .font(.system(size: 9).monospacedDigit())
                .padding(4)
                .background(RoundedRectangle(cornerRadius: 4).fill(Tokens.Palette.elevated))
                .overlay(RoundedRectangle(cornerRadius: 4).strokeBorder(Tokens.Palette.separator, lineWidth: 0.5))
            }
    }
}

/// The detail pane's charts of one container's series.
struct RigDetailCharts: View {
    let series: Micropod_V1_EngineContainerSeries
    let row: RigResourceRow?
    let guardPolicy: Micropod_V1_EnginePressureGuardSummary?

    var body: some View {
        let grid = RigStatsGrid(startMs: series.startUnixMs, stepMs: series.stepMs, count: Int(series.count))
        let pressureFull = series.memPressureFullAvg10.isEmpty ? series.memPressureFullPct : series.memPressureFullAvg10
        let pressureSome = series.memPressureSomeAvg10.isEmpty ? series.memPressureSomePct : series.memPressureSomeAvg10
        let avg10 = !series.memPressureFullAvg10.isEmpty
        VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            RigDetailChart(
                title: "CPU", grid: grid, lines: cpuLines,
                rules: row?.cpuLimit.map { [RigChartRule(label: "limit", value: $0)] } ?? [], minimumScale: 1,
                format: { RigStatsFormat.cores($0) })
            RigDetailChart(
                title: "Memory", grid: grid, lines: memoryLines, rules: memoryRules, bands: pressureFull,
                events: series.memEventsOomKill, format: { RigStatsFormat.bytes($0) })
            RigDetailChart(
                title: avg10 ? "Memory stall (avg10)" : "Memory stall (share of interval)", grid: grid,
                lines: [
                    RigChartLine(
                        name: "some", color: Tokens.Palette.warning.opacity(0.7), values: pressureSome, area: false),
                    RigChartLine(name: "full", color: Tokens.Palette.danger, values: pressureFull),
                ],
                rules: guardPolicy.flatMap {
                    $0.action == "off"
                        ? nil
                        : [RigChartRule(label: $0.action == "kill" ? "kill at" : "report at", value: $0.fullAvg10)]
                } ?? [],
                scaleMax: nil, minimumScale: 10, format: { RigStatsFormat.percent($0) })
            RigDetailChart(
                title: "Disk", grid: grid,
                lines: [
                    RigChartLine(name: "layer", color: RigResourceColor.disk, values: series.rootfsBytes),
                    RigChartLine(name: "volumes", color: RigResourceColor.io, values: series.volumesBytes, area: false),
                ], format: { RigStatsFormat.bytes($0) })
            RigDetailChart(
                title: "PIDs", grid: grid,
                lines: [RigChartLine(name: "pids", color: Tokens.Palette.secondary, values: series.pids)],
                rules: row?.pidsLimit.flatMap { $0 <= 4096 ? [RigChartRule(label: "limit", value: Double($0))] : nil }
                    ?? [],
                minimumScale: 4, format: { String(Int($0.rounded())) })
            Text(
                "Shaded: memory stall (full) of 10% or more. ▼ the kernel's OOM killer ended a process. Block IO is not accounted per container on this guest (the machine's disk rates are at the top)."
            )
            .font(.system(size: 10)).foregroundStyle(Tokens.Palette.tertiary).fixedSize(
                horizontal: false, vertical: true)
        }
    }

    private var cpuLines: [RigChartLine] {
        var lines = [RigChartLine(name: "used", color: RigResourceColor.cpu, values: series.cpuCores)]
        if (RigSeries.max(series.cpuThrottledCores) ?? 0) >= 0.01 {
            lines.append(
                RigChartLine(
                    name: "throttled", color: Tokens.Palette.warning, values: series.cpuThrottledCores, area: false,
                    dashed: true))
        }
        return lines
    }

    private var memoryLines: [RigChartLine] {
        var lines = [
            RigChartLine(name: "working set", color: RigResourceColor.memory, values: series.memWorkingSetBytes)
        ]
        if !series.memBytes.isEmpty {
            lines.append(
                RigChartLine(
                    name: "with cache", color: RigResourceColor.memory.opacity(0.6), values: series.memBytes,
                    area: false, dashed: true))
        }
        return lines
    }

    private var memoryRules: [RigChartRule] {
        var rules: [RigChartRule] = []
        if let limit = row?.memoryLimit { rules.append(RigChartRule(label: "limit", value: Double(limit))) }
        if let peak = row?.memoryPeak, peak > 0 {
            rules.append(RigChartRule(label: "peak", value: Double(peak), dotted: true))
        }
        return rules
    }
}

/// The legend's sample of a rule: dashed for a limit, dotted for a peak.
private struct RigRuleSwatch: View {
    let dotted: Bool

    var body: some View {
        Canvas { context, size in
            var path = Path()
            path.move(to: CGPoint(x: 0, y: size.height / 2))
            path.addLine(to: CGPoint(x: size.width, y: size.height / 2))
            context.stroke(
                path, with: .color(Tokens.Palette.tertiary),
                style: StrokeStyle(lineWidth: 1, dash: dotted ? [1, 2] : [4, 3]))
        }
        .accessibilityHidden(true)
    }
}
