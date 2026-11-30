import SwiftUI

/// The series colours of the resource views: the app's chart tokens, one
/// per measure, the same in every row, tile and chart. Each sparkline sits
/// under a column or tile title, so none is identified by colour alone.
enum RigResourceColor {
    static let cpu = Tokens.Chart.cpu
    static let memory = Tokens.Chart.memory
    static let disk = Tokens.Chart.networkRx
    static let pids = Tokens.Palette.tertiary
    static let io = Tokens.Chart.diskRead
    static let pressure = Tokens.Palette.warning
}

/// A small line over a series' buckets (NaN is a gap), drawn in one Canvas
/// so a list of fifty rows with four each stays cheap. Optional: a limit
/// (dashed rule), a peak (dotted rule), shading where memory pressure was
/// high, and marks where the OOM killer ran. The caller labels it; the
/// drawing itself is hidden from VoiceOver.
struct RigSparkline: View {
    var values: [Double]
    var color: Color
    /// The top of the scale (a limit or a capacity); nil scales to the
    /// series' own maximum, never below `minimumScale`.
    var scaleMax: Double? = nil
    var minimumScale: Double = 0
    /// A dashed rule at a value: the limit.
    var reference: Double? = nil
    /// A dotted rule at a value: the peak.
    var peak: Double? = nil
    /// Per bucket, 0-100: buckets at or over `shadingThreshold` are shaded.
    var shading: [Double] = []
    var shadingThreshold: Double = 10
    /// Per bucket: a count of events (OOM kills) marked at the top.
    var events: [Double] = []
    var dimmed = false
    var lineWidth: CGFloat = 1.5

    var body: some View {
        Canvas { context, size in
            draw(in: &context, size: size)
        }
        .accessibilityHidden(true)
    }

    /// The scale's top: the larger of the requested top, the data and the
    /// rules, at least `minimumScale`, and never 0.
    static func top(values: [Double], scaleMax: Double?, minimumScale: Double, reference: Double?, peak: Double?)
        -> Double
    {
        let data = values.filter(\.isFinite).max() ?? 0
        let top = max(scaleMax ?? 0, data, reference ?? 0, peak ?? 0, minimumScale)
        return top > 0 ? top : 1
    }

    private func draw(in context: inout GraphicsContext, size: CGSize) {
        let n = values.count
        guard size.width > 2, size.height > 2 else { return }
        let top = Self.top(
            values: values, scaleMax: scaleMax, minimumScale: minimumScale, reference: reference, peak: peak)
        let inset: CGFloat = 1.5
        let height = size.height - inset * 2
        let step = n > 1 ? size.width / CGFloat(n - 1) : 0
        func x(_ i: Int) -> CGFloat { n > 1 ? CGFloat(i) * step : size.width / 2 }
        func y(_ v: Double) -> CGFloat { inset + height - CGFloat(min(max(v / top, 0), 1)) * height }
        let ink = dimmed ? Tokens.Palette.tertiary : color

        // Pressure shading behind everything.
        if shading.count == n, n > 0 {
            let band = n > 1 ? step : size.width
            for (i, value) in shading.enumerated() where value.isFinite && value >= shadingThreshold {
                let strength = min(1, value / 100)
                let rect = CGRect(x: x(i) - band / 2, y: 0, width: band, height: size.height)
                context.fill(
                    Path(rect),
                    with: .color(Tokens.Palette.warning.opacity((dimmed ? 0.06 : 0.1) + 0.2 * strength)))
            }
        }
        // Baseline.
        var base = Path()
        base.move(to: CGPoint(x: 0, y: size.height - 0.5))
        base.addLine(to: CGPoint(x: size.width, y: size.height - 0.5))
        context.stroke(base, with: .color(Tokens.Palette.separator), lineWidth: 0.5)

        if let reference, reference > 0 {
            var rule = Path()
            rule.move(to: CGPoint(x: 0, y: y(reference)))
            rule.addLine(to: CGPoint(x: size.width, y: y(reference)))
            context.stroke(
                rule, with: .color(Tokens.Palette.tertiary.opacity(0.7)),
                style: StrokeStyle(lineWidth: 0.75, dash: [3, 2]))
        }
        if let peak, peak > 0 {
            var rule = Path()
            rule.move(to: CGPoint(x: 0, y: y(peak)))
            rule.addLine(to: CGPoint(x: size.width, y: y(peak)))
            context.stroke(
                rule, with: .color(ink.opacity(0.55)), style: StrokeStyle(lineWidth: 0.75, dash: [1, 2]))
        }

        // The series, a path per run of numbers.
        var runs: [[(CGFloat, CGFloat)]] = []
        var current: [(CGFloat, CGFloat)] = []
        for (i, value) in values.enumerated() {
            if value.isFinite {
                current.append((x(i), y(value)))
            } else if !current.isEmpty {
                runs.append(current)
                current = []
            }
        }
        if !current.isEmpty { runs.append(current) }
        for run in runs {
            if run.count == 1 {
                let p = run[0]
                context.fill(
                    Path(ellipseIn: CGRect(x: p.0 - 1.5, y: p.1 - 1.5, width: 3, height: 3)), with: .color(ink))
                continue
            }
            var line = Path()
            line.move(to: CGPoint(x: run[0].0, y: run[0].1))
            for p in run.dropFirst() { line.addLine(to: CGPoint(x: p.0, y: p.1)) }
            var area = line
            area.addLine(to: CGPoint(x: run[run.count - 1].0, y: size.height))
            area.addLine(to: CGPoint(x: run[0].0, y: size.height))
            area.closeSubpath()
            context.fill(area, with: .color(ink.opacity(dimmed ? 0.08 : 0.16)))
            context.stroke(
                line, with: .color(ink.opacity(dimmed ? 0.7 : 1)),
                style: StrokeStyle(lineWidth: lineWidth, lineCap: .round, lineJoin: .round))
        }
        // The newest value.
        if !dimmed, let lastIndex = values.lastIndex(where: \.isFinite), lastIndex == n - 1 {
            let p = CGPoint(x: x(lastIndex), y: y(values[lastIndex]))
            context.fill(Path(ellipseIn: CGRect(x: p.x - 2, y: p.y - 2, width: 4, height: 4)), with: .color(ink))
        }
        // OOM kills: a small downward triangle at the top of the bucket.
        if events.count == n {
            for (i, value) in events.enumerated() where value.isFinite && value > 0 {
                var mark = Path()
                let cx = x(i)
                mark.move(to: CGPoint(x: cx - 3, y: 0))
                mark.addLine(to: CGPoint(x: cx + 3, y: 0))
                mark.addLine(to: CGPoint(x: cx, y: 5))
                mark.closeSubpath()
                context.fill(mark, with: .color(Tokens.Palette.danger))
            }
        }
    }
}

/// A sparkline with its value beside it: a list cell or a tile line.
struct RigMetricCell: View {
    var values: [Double]
    var color: Color
    var value: String
    var detail: String? = nil
    var scaleMax: Double? = nil
    var minimumScale: Double = 0
    var reference: Double? = nil
    var peak: Double? = nil
    var shading: [Double] = []
    var events: [Double] = []
    var dimmed = false
    var sparkWidth: CGFloat
    var valueWidth: CGFloat
    var height: CGFloat = 22
    var emphasized = false

    var body: some View {
        HStack(spacing: 6) {
            RigSparkline(
                values: values, color: color, scaleMax: scaleMax, minimumScale: minimumScale, reference: reference,
                peak: peak, shading: shading, events: events, dimmed: dimmed
            )
            .frame(width: sparkWidth, height: height)
            VStack(alignment: .trailing, spacing: 0) {
                Text(value)
                    .font(.system(size: 11, weight: emphasized ? .semibold : .regular).monospacedDigit())
                    .foregroundStyle(dimmed ? Tokens.Palette.tertiary : Tokens.Palette.primary)
                if let detail {
                    Text(detail).font(.system(size: 10).monospacedDigit()).foregroundStyle(Tokens.Palette.tertiary)
                }
            }
            .lineLimit(1)
            .frame(width: valueWidth, alignment: .trailing)
        }
    }
}
