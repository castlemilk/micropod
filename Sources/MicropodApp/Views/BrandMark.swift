import AppKit
import CoreText
import SwiftUI

/// The menu bar's one image: the brand mark with the state in its three
/// bars (`MenuBarBars`) and the running count as its superscript
/// (`MenuBarBadge`).
///
/// One image, because the status item keeps only the label's image and
/// text: an overlay, a font or an offset on the label never reaches the
/// menu bar. It is not a template (the bars keep their colour), so it draws
/// its own ink for the bar it is on, when it is drawn: the status item
/// draws it in the menu bar's appearance (vibrant dark or light, which
/// follows the wallpaper as well as the system setting), while the label's
/// SwiftUI colour scheme says light in Dark Mode. The outline, the chevron
/// and the count are white on a dark bar and near-black on a light one.
@MainActor
enum MenuBarImages {
    /// The image for a state and a count, made once each: five states by
    /// at most 102 counts (none, "0" to "99" and "99+", from
    /// `MenuBarLabel.badgeText`).
    static func mark(_ indicator: RigIndicator, badge: String?) -> NSImage {
        let key = key(indicator, badge: badge)
        if let cached = cache[key] { return cached }
        let image = render(indicator, badge: badge)
        cache[key] = image
        return image
    }

    /// What tells two images apart: the label's identity, so the status
    /// item takes each new one.
    nonisolated static func key(_ indicator: RigIndicator, badge: String?) -> String {
        "\(indicator.rawValue)|\(badge ?? "")"
    }

    /// The bare mark is 24 x 16 pt; a count widens it by what the count
    /// needs and adds a point above and below (`MenuBarBadge`).
    nonisolated static func size(badge: String?) -> CGSize {
        badge.map(MenuBarBadge.imageSize) ?? CGSize(width: 24, height: 16)
    }

    /// The image, drawn when it is shown: in the appearance of what shows
    /// it and at its screen's scale.
    nonisolated static func render(_ indicator: RigIndicator, badge: String?) -> NSImage {
        // Not isolated: whatever draws the image runs this.
        let image = NSImage(size: size(badge: badge), flipped: true) { @Sendable _ in
            guard let context = NSGraphicsContext.current?.cgContext else { return false }
            draw(indicator, badge: badge, dark: isDark(NSAppearance.currentDrawing()), in: context)
            return true
        }
        image.isTemplate = false
        image.accessibilityDescription = "Micropod \(indicator.title)"
        return image
    }

    /// Whether an appearance is a dark one (the menu bar's is vibrant dark
    /// or vibrant light).
    nonisolated static func isDark(_ appearance: NSAppearance) -> Bool {
        let match = appearance.bestMatch(from: [.aqua, .darkAqua, .vibrantLight, .vibrantDark])
        return match == .darkAqua || match == .vibrantDark
    }

    /// The brand mark's 24 x 16 pt pod (below the count's row when there is
    /// one): its bars in the state's colour, then its outline and chevron
    /// in the bar's ink over the bars' halo, then the count.
    nonisolated static func draw(_ indicator: RigIndicator, badge: String?, dark: Bool, in context: CGContext) {
        let pod = podRect(badge: badge)
        let ink = MenuBarBars.ink(dark: dark)
        // Device pixels per point: 1 or 2 on a screen.
        let scale = max(1, context.userSpaceToDeviceSpaceTransform.a)
        MenuBarBars.of(indicator).draw(MenuBarBars.rects(in: pod, scale: scale), dark: dark, in: context)
        context.setLineWidth(MicropodGlyph.PodShape.lineWidth(in: pod))
        context.setLineCap(.square)
        context.setLineJoin(.round)
        context.setStrokeColor(ink.cgColor)
        context.addPath(MicropodGlyph.PodShape.frame(in: pod))
        context.strokePath()
        if let badge { MenuBarBadge.draw(badge, ink: ink, in: context) }
    }

    /// Where the pod is drawn (flipped, y down).
    nonisolated static func podRect(badge: String?) -> CGRect {
        CGRect(x: 0, y: badge == nil ? 0 : MenuBarBadge.inset, width: 24, height: 16)
    }

    /// The bars' ink at 2x (flipped, y down).
    nonisolated static func barsRect(badge: String?) -> CGRect {
        MenuBarBars.rects(in: podRect(badge: badge), scale: 2).reduce(CGRect.null) { $0.union($1) }
    }

    private static var cache: [String: NSImage] = [:]
}

/// What the menu-bar mark's three bars say about a state: the colour they
/// take (the palette's, as `RigIndicator.color` maps it) and how many of
/// them, from the left, are solid, the rest dimmed, so the state also reads
/// without colour: all three while it runs or idles, two when busy, one when
/// unhealthy and none when stopped or not yet known.
struct MenuBarBars: Equatable, Sendable {
    enum Tone: Equatable, Sendable {
        case success, warning, danger, neutral
    }

    var tone: Tone
    var solid: Int

    static func of(_ indicator: RigIndicator) -> MenuBarBars {
        switch indicator {
        case .running: MenuBarBars(tone: .success, solid: 3)
        case .idle: MenuBarBars(tone: .neutral, solid: 3)
        case .busy: MenuBarBars(tone: .warning, solid: 2)
        case .unhealthy: MenuBarBars(tone: .danger, solid: 1)
        case .stopped: MenuBarBars(tone: .neutral, solid: 0)
        }
    }

    /// A dimmed bar: the tone at this opacity.
    static let dimmed: CGFloat = 0.3
    /// Each solid bar sits on a soft halo of the other tone from the ink (a
    /// shadow, blur in points), so its colour holds on a wallpaper-tinted
    /// bar and under the item's highlight, where the bar behind it is
    /// mid-grey or blue rather than near-black or near-white. On a plain
    /// dark or light bar it does not show.
    static let haloBlur: CGFloat = 1
    static let haloOpacity: CGFloat = 0.6

    /// The tone on a dark or a light bar: the palette's dark value (light
    /// enough for a dark bar) or its light one (dark enough for a light
    /// bar), the same colours as the panel's status dots.
    static func color(_ tone: Tone, dark: Bool) -> NSColor {
        let pair: Tokens.Palette.Pair =
            switch tone {
            case .success: .success
            case .warning: .warning
            case .danger: .danger
            case .neutral: .tertiary
            }
        return pair.color(dark: dark)
    }

    /// The outline's, the chevron's and the count's colour: white on a dark
    /// bar, near-black on a light one, as the menu bar draws a template.
    static func ink(dark: Bool) -> NSColor {
        dark ? .white : NSColor(white: 0, alpha: 0.85)
    }

    /// The halo behind each bar: dark on a dark bar, light on a light one.
    static func halo(dark: Bool) -> NSColor {
        NSColor(white: dark ? 0 : 1, alpha: haloOpacity)
    }

    /// The bars' rectangles, left to right, for a screen's scale. At 2x,
    /// the brand's: 1.75 pt wide, 3.25 pt apart. At 1x those edges fall
    /// between pixels and the three smear into one block, so there each bar
    /// is whole pixels wide at whole-pixel steps (2 px wide, 1 px apart).
    static func rects(in pod: CGRect, scale: CGFloat) -> [CGRect] {
        let bars = MicropodGlyph.PodShape.barRects(in: pod)
        guard scale < 2, bars.count > 1 else { return bars }
        func pixels(_ value: CGFloat) -> CGFloat { (value * scale).rounded() / scale }
        let pitch = pixels(bars[1].minX - bars[0].minX)
        let left = pixels(bars[0].minX)
        let top = pixels(bars[0].minY)
        let snapped = CGRect(x: left, y: top, width: pixels(bars[0].width), height: pixels(bars[0].maxY) - top)
        return bars.indices.map { snapped.offsetBy(dx: CGFloat($0) * pitch, dy: 0) }
    }

    /// The bars, left to right: the dimmed ones faint in the tone, the
    /// solid ones in the tone on their halo.
    func draw(_ bars: [CGRect], dark: Bool, in context: CGContext) {
        let color = Self.color(tone, dark: dark)
        let solid = min(max(solid, 0), bars.count)
        context.setFillColor(color.withAlphaComponent(Self.dimmed).cgColor)
        context.fill(Array(bars[solid...]))
        guard solid > 0 else { return }
        // A shadow's blur is in device pixels.
        let scale = max(1, context.userSpaceToDeviceSpaceTransform.a)
        context.saveGState()
        context.setShadow(offset: .zero, blur: Self.haloBlur * scale, color: Self.halo(dark: dark).cgColor)
        context.setFillColor(color.cgColor)
        // Twice: one pass of the shadow is too faint to hold the colour on a
        // mid-tone bar.
        for _ in 0..<2 { context.fill(Array(bars[..<solid])) }
        context.restoreGState()
    }
}

/// The running count as a superscript on the menu-bar mark: tabular digits
/// in 8 pt bold condensed type (compressed for "99+"), raised above the
/// brand mark and right-aligned `overhang` past its 24 pt box, with a 1 pt
/// knockout where it meets the mark's arrow. It is drawn in the bar's ink,
/// like the mark's outline.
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

    /// Whole points wide: the brand mark and the count.
    nonisolated static func imageSize(_ text: String) -> CGSize {
        CGSize(width: ceil(frame(text).maxX), height: 16 + 2 * inset)
    }

    /// Clears a `halo` round the count, so it reads where it meets the
    /// arrow, then fills it in the ink.
    nonisolated static func draw(_ text: String, ink: NSColor, in context: CGContext) {
        let outline = outline(text)
        let bounds = outline.boundingBoxOfPath
        let frame = frame(text)
        var place = CGAffineTransform(translationX: frame.minX - bounds.minX, y: frame.minY + bounds.maxY)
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
        context.setFillColor(ink.cgColor)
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

    /// The tag's outline, its three bars and its chevron, on a 96 x 64
    /// grid scaled to `rect`.
    fileprivate struct PodShape: Shape {
        func path(in rect: CGRect) -> Path {
            var path = Path(Self.frame(in: rect))
            for bar in Self.bars(in: rect) { path.addPath(Path(bar)) }
            return path
        }

        private static func point(_ x: CGFloat, _ y: CGFloat, in rect: CGRect) -> CGPoint {
            CGPoint(x: rect.minX + x * rect.width / 96, y: rect.minY + y * rect.height / 64)
        }

        /// The outline and the chevron.
        static func frame(in rect: CGRect) -> CGPath {
            let path = CGMutablePath()
            path.move(to: point(10, 10, in: rect))
            for (x, y) in [(65.0, 10.0), (86, 32), (65, 54), (10, 54)] {
                path.addLine(to: point(x, y, in: rect))
            }
            path.closeSubpath()
            path.move(to: point(63, 22, in: rect))
            path.addLine(to: point(72, 32, in: rect))
            path.addLine(to: point(63, 42, in: rect))
            return path
        }

        /// The three bars, left to right.
        static func bars(in rect: CGRect) -> [CGPath] {
            barXs.map { x in
                let path = CGMutablePath()
                path.move(to: point(x, 22, in: rect))
                path.addLine(to: point(x, 42, in: rect))
                return path
            }
        }

        /// The three bars as drawn with the stroke's square caps, left to
        /// right.
        static func barRects(in rect: CGRect) -> [CGRect] {
            barXs.map { x in
                let from = point(x - 3.5, 22 - 3.5, in: rect)
                let to = point(x + 3.5, 42 + 3.5, in: rect)
                return CGRect(x: from.x, y: from.y, width: to.x - from.x, height: to.y - from.y)
            }
        }

        /// The stroke, 7 of the 64 units high.
        static func lineWidth(in rect: CGRect) -> CGFloat { 7 * rect.height / 64 }

        private static let barXs: [CGFloat] = [24, 37, 50]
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
