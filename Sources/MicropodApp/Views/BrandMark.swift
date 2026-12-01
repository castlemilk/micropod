import AppKit
import CoreText
import SwiftUI

/// MenuBarExtra extracts native images from its label; arbitrary SwiftUI
/// shapes are omitted. Keep a vector-backed template at its native size.
@MainActor
enum MenuBarImages {
    static let brandMark: NSImage = {
        let image = NSImage(size: NSSize(width: 24, height: 16), flipped: true) { rect in
            guard let context = NSGraphicsContext.current?.cgContext else { return false }
            context.setStrokeColor(NSColor.black.cgColor)
            context.setLineWidth(7 * rect.height / 64)
            context.setLineCap(.square)
            context.setLineJoin(.round)
            context.addPath(MicropodGlyph.PodShape().path(in: rect).cgPath)
            context.strokePath()
            return true
        }
        image.isTemplate = true
        image.accessibilityDescription = "Micropod"
        return image
    }()

    /// The brand mark with the running count as its superscript
    /// (`MenuBarBadge`). The status item keeps only the label's image and
    /// text, so a count that has to stay small and sit on the mark is drawn
    /// into the template image.
    static func brandMark(badge: String) -> NSImage {
        badged(nil, badge)
    }

    /// The rig's icon: the brand mark with the rig's state drawn into the
    /// same template image, because the status item keeps only the label's
    /// image and text (an overlay or a second image never reaches the menu
    /// bar). A dot while it runs, a ring while idle, a dot in a ring when
    /// busy, a triangle when unhealthy and a square when stopped: shapes,
    /// so the state reads in a monochrome menu bar.
    @MainActor static func rig(_ indicator: RigIndicator) -> NSImage {
        if let cached = rigCache[indicator] { return cached }
        let image = NSImage(size: NSSize(width: 33, height: 16), flipped: true) { _ in
            guard let context = NSGraphicsContext.current?.cgContext else { return false }
            drawPod(in: context, top: 0)
            drawRigMark(indicator, in: CGRect(x: 26, y: 4.5, width: 7, height: 7), context: context)
            return true
        }
        image.isTemplate = true
        image.accessibilityDescription = "Micropod rig \(indicator.title)"
        rigCache[indicator] = image
        return image
    }

    /// `rig(_:)` with the running count as a superscript on the brand mark;
    /// the state mark moves right to stay clear of it.
    static func rig(_ indicator: RigIndicator, badge: String) -> NSImage {
        badged(indicator, badge)
    }

    @MainActor private static var rigCache: [RigIndicator: NSImage] = [:]

    private struct BadgeKey: Hashable {
        var indicator: RigIndicator?
        var badge: String
    }

    /// Bounded: `MenuBarLabel.badgeText` yields at most 101 strings ("0"
    /// through "99", then "99+"), each with or without one of five states.
    @MainActor private static var badgeCache: [BadgeKey: NSImage] = [:]

    private static func badged(_ indicator: RigIndicator?, _ badge: String) -> NSImage {
        let key = BadgeKey(indicator: indicator, badge: badge)
        if let cached = badgeCache[key] { return cached }
        let image = NSImage(size: MenuBarBadge.imageSize(badge, rig: indicator != nil), flipped: true) { _ in
            guard let context = NSGraphicsContext.current?.cgContext else { return false }
            drawPod(in: context, top: MenuBarBadge.inset)
            if let indicator { drawRigMark(indicator, in: MenuBarBadge.rigMark(badge), context: context) }
            MenuBarBadge.draw(badge, in: context)
            return true
        }
        image.isTemplate = true
        image.accessibilityDescription = indicator.map { "Micropod rig \($0.title)" } ?? "Micropod"
        badgeCache[key] = image
        return image
    }

    /// The brand mark's 24 × 16 pt pod, its top edge at `top`.
    nonisolated private static func drawPod(in context: CGContext, top: CGFloat) {
        context.setStrokeColor(NSColor.black.cgColor)
        context.setFillColor(NSColor.black.cgColor)
        context.setLineWidth(7 * 16 / 64)
        context.setLineCap(.square)
        context.setLineJoin(.round)
        context.addPath(MicropodGlyph.PodShape().path(in: CGRect(x: 0, y: top, width: 24, height: 16)).cgPath)
        context.strokePath()
    }

    nonisolated private static func drawRigMark(_ indicator: RigIndicator, in mark: CGRect, context: CGContext) {
        context.setLineWidth(1.4)
        switch indicator {
        case .running:
            context.fillEllipse(in: mark)
        case .idle:
            context.strokeEllipse(in: mark.insetBy(dx: 0.7, dy: 0.7))
        case .busy:
            context.strokeEllipse(in: mark.insetBy(dx: 0.7, dy: 0.7))
            context.fillEllipse(in: mark.insetBy(dx: 2.2, dy: 2.2))
        case .unhealthy:
            context.move(to: CGPoint(x: mark.midX, y: mark.minY - 1))
            context.addLine(to: CGPoint(x: mark.maxX + 0.5, y: mark.maxY + 0.5))
            context.addLine(to: CGPoint(x: mark.minX - 0.5, y: mark.maxY + 0.5))
            context.closePath()
            context.fillPath()
        case .stopped:
            context.fill(mark.insetBy(dx: 1, dy: 1))
        }
    }
}

/// The running count as a superscript on the menu-bar mark: tabular digits
/// in 8 pt bold condensed type (compressed for "99+"), raised above the
/// brand mark and right-aligned `overhang` past its 24 pt box, with a 1 pt
/// knockout where it meets the mark's arrow. It is template ink, so it takes
/// the menu bar's own colour in light and dark bars and when highlighted.
enum MenuBarBadge {
    /// Rows added above and below the 16 pt mark: the count rises above the
    /// mark, and the mark stays centred in the bar.
    static let inset: CGFloat = 1
    /// How far the count's right edge reaches past the 24 pt brand mark.
    static let overhang: CGFloat = 3
    /// The count's ink starts no further left than this, at the arrow's
    /// upper slope: every count to 99 fits within `overhang` (the widest,
    /// "40", is 8.15 pt), and "99+" widens the image instead of covering
    /// the arrow.
    static let minX: CGFloat = 18.75
    /// The knockout round the count.
    static let halo: CGFloat = 1
    static let pointSize: CGFloat = 8

    nonisolated static func font(for text: String) -> NSFont {
        let base = NSFont.systemFont(
            ofSize: pointSize, weight: .bold, width: text.count > 2 ? .compressed : .condensed)
        let tabular = base.fontDescriptor.addingAttributes([
            .featureSettings: [
                [
                    NSFontDescriptor.FeatureKey.typeIdentifier: kNumberSpacingType,
                    NSFontDescriptor.FeatureKey.selectorIdentifier: kMonospacedNumbersSelector,
                ]
            ]
        ])
        return NSFont(descriptor: tabular, size: pointSize) ?? base
    }

    /// The count's glyph outlines, baseline at the origin, y up.
    nonisolated static func outline(_ text: String) -> CGPath {
        // Digits and "+" are in the system font: one run, no fallback font.
        let font = font(for: text)
        let line = CTLineCreateWithAttributedString(NSAttributedString(string: text, attributes: [.font: font]))
        let path = CGMutablePath()
        for case let run as CTRun in CTLineGetGlyphRuns(line) as NSArray {
            let count = CTRunGetGlyphCount(run)
            var glyphs = [CGGlyph](repeating: 0, count: count)
            var positions = [CGPoint](repeating: .zero, count: count)
            CTRunGetGlyphs(run, CFRange(location: 0, length: count), &glyphs)
            CTRunGetPositions(run, CFRange(location: 0, length: count), &positions)
            for (glyph, position) in zip(glyphs, positions) {
                guard let outline = CTFontCreatePathForGlyph(font as CTFont, glyph, nil) else { continue }
                path.addPath(outline, transform: CGAffineTransform(translationX: position.x, y: position.y))
            }
        }
        return path
    }

    /// The count's ink in the badged image (flipped, y down).
    nonisolated static func frame(_ text: String) -> CGRect {
        let ink = outline(text).boundingBoxOfPath
        let right = max(24 + overhang, minX + ink.width)
        return CGRect(x: right - ink.width, y: 0.25, width: ink.width, height: ink.height)
    }

    /// Whole points wide: the brand mark and the count, then for the rig a
    /// 2 pt gap, the 7 pt state mark and 1 pt for the unhealthy triangle's
    /// corner, which reaches past the mark's box.
    nonisolated static func imageSize(_ text: String, rig: Bool) -> CGSize {
        let mark = ceil(frame(text).maxX)
        return CGSize(width: rig ? mark + 2 + 7 + 1 : mark, height: 16 + 2 * inset)
    }

    /// Where the rig's state mark goes beside a count: right of it, level
    /// with the brand mark's centre as in the bare icon.
    nonisolated static func rigMark(_ text: String) -> CGRect {
        CGRect(x: ceil(frame(text).maxX) + 2, y: inset + 4.5, width: 7, height: 7)
    }

    /// Clears a `halo` round the count, so it reads where it meets the
    /// arrow, then fills it.
    nonisolated static func draw(_ text: String, in context: CGContext) {
        let outline = outline(text)
        let ink = outline.boundingBoxOfPath
        let frame = frame(text)
        var place = CGAffineTransform(translationX: frame.minX - ink.minX, y: frame.minY + ink.maxY)
            .scaledBy(x: 1, y: -1)
        guard let placed = outline.copy(using: &place) else { return }
        context.saveGState()
        context.setBlendMode(.clear)
        context.setLineWidth(halo * 2)
        context.setLineJoin(.round)
        context.addPath(placed)
        context.replacePathWithStrokedPath()
        context.addPath(placed)
        context.fillPath()
        context.restoreGState()
        context.setFillColor(NSColor.black.cgColor)
        context.addPath(placed)
        context.fillPath()
    }
}

/// The pod/terminal identity, drawn directly at its display scale.
struct MicropodGlyph: View {
    var body: some View {
        GeometryReader { geometry in
            let scale = min(geometry.size.width / 96, geometry.size.height / 64)
            let x = (geometry.size.width - 96 * scale) / 2
            let y = (geometry.size.height - 64 * scale) / 2
            PodShape()
                .stroke(style: StrokeStyle(lineWidth: 7 * scale, lineCap: .square, lineJoin: .round))
                .frame(width: 96 * scale, height: 64 * scale)
                .offset(x: x, y: y)
        }
        .accessibilityHidden(true)
    }

    fileprivate struct PodShape: Shape {
        func path(in rect: CGRect) -> Path {
            func point(_ x: CGFloat, _ y: CGFloat) -> CGPoint {
                CGPoint(x: x * rect.width / 96, y: y * rect.height / 64)
            }
            var path = Path()
            path.move(to: point(10, 10))
            for point in [point(65, 10), point(86, 32), point(65, 54), point(10, 54)] {
                path.addLine(to: point)
            }
            path.closeSubpath()
            for x in [CGFloat(24), 37, 50] {
                path.move(to: point(x, 22))
                path.addLine(to: point(x, 42))
            }
            path.move(to: point(63, 22))
            path.addLine(to: point(72, 32))
            path.addLine(to: point(63, 42))
            return path
        }
    }
}

struct BrandMark: View {
    var size: CGFloat = 28

    var body: some View {
        MicropodGlyph()
            .foregroundStyle(.white)
            .frame(width: size * 0.78, height: size * 0.52)
            .frame(width: size, height: size)
            .background {
                RoundedRectangle(cornerRadius: size * 0.23, style: .continuous)
                    .fill(
                        LinearGradient(
                            colors: [
                                Color(red: 0.145, green: 0.647, blue: 1),
                                Tokens.Palette.action,
                            ],
                            startPoint: .topLeading, endPoint: .bottomTrailing))
            }
            .accessibilityHidden(true)
    }
}
