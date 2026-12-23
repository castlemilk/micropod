import SwiftUI

/// Tiles of one width in rows that fill the space: an adaptive grid leaves
/// a hole at the right when there are fewer tiles than columns, and one
/// tile alone on the last row when there is one more.
struct TileGrid: Layout {
    let minimum: CGFloat
    let spacing: CGFloat

    static func columns(width: CGFloat, count: Int, minimum: CGFloat, spacing: CGFloat) -> Int {
        guard count > 0 else { return 1 }
        let fit = max(1, Int((width + spacing) / (minimum + spacing)))
        let rows = (count + fit - 1) / fit
        return (count + rows - 1) / rows
    }

    private func rows(width: CGFloat, subviews: Subviews) -> (tile: CGFloat, columns: Int, heights: [CGFloat]) {
        let columns = Self.columns(width: width, count: subviews.count, minimum: minimum, spacing: spacing)
        let tile = max(0, (width - CGFloat(columns - 1) * spacing) / CGFloat(columns))
        let heights = stride(from: 0, to: subviews.count, by: columns).map { start in
            subviews[start..<min(start + columns, subviews.count)]
                .map { $0.sizeThatFits(ProposedViewSize(width: tile, height: nil)).height }.max() ?? 0
        }
        return (tile, columns, heights)
    }

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        guard !subviews.isEmpty else { return .zero }
        let ideal = CGFloat(subviews.count) * (minimum + spacing) - spacing
        let width = proposal.width.map { $0.isFinite ? $0 : ideal } ?? ideal
        let heights = rows(width: width, subviews: subviews).heights
        return CGSize(width: width, height: heights.reduce(0, +) + CGFloat(heights.count - 1) * spacing)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        guard !subviews.isEmpty else { return }
        let grid = rows(width: bounds.width, subviews: subviews)
        var y = bounds.minY
        for (row, height) in grid.heights.enumerated() {
            for column in 0..<grid.columns where row * grid.columns + column < subviews.count {
                subviews[row * grid.columns + column].place(
                    at: CGPoint(x: bounds.minX + CGFloat(column) * (grid.tile + spacing), y: y),
                    anchor: .topLeading, proposal: ProposedViewSize(width: grid.tile, height: height))
            }
            y += height + spacing
        }
    }
}
