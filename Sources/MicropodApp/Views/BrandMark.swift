import AppKit
import CoreText
import MicropodCore
import SwiftUI

/// How full the machine is, for the mark's three bars: processor, memory
/// and disk, each in steps of a sixth so that a small change does not make
/// a new image. Nil is not known, and draws an empty bar.
struct MenuBarLevels: Hashable, Sendable {
    static let steps = 6
    /// At this share of a reading its bar takes the warning colour.
    static let nearlyFull = 0.9

    struct Level: Hashable, Sendable {
        let step: Int
        let nearlyFull: Bool

        init?(_ fraction: Double?) {
            guard let fraction, fraction.isFinite else { return nil }
            let share = min(1, max(0, fraction))
            // Any use shows, and only a full reading fills the bar.
            step = share == 0 ? 0 : min(steps, max(1, Int((share * Double(steps)).rounded(.down))))
            nearlyFull = share >= MenuBarLevels.nearlyFull
        }

        var height: CGFloat { CGFloat(step) / CGFloat(steps) }
    }

    var cpu: Level?
    var memory: Level?
    var disk: Level?

    static let unknown = MenuBarLevels()

    var all: [Level?] { [cpu, memory, disk] }
}

extension MenuBarLevels {
    /// The machine's own reading: processors busy, memory used, and the
    /// fuller of its two disks.
    init(capacity: Micropod_V1_MachineCapacity?) {
        guard let capacity else { return }
        cpu = Level(capacity.usage.cpuBusyFraction)
        if capacity.memoryBytes > 0 {
            memory = Level(Double(capacity.usage.memoryUsedBytes) / Double(capacity.memoryBytes))
        }
        var disks: [Micropod_V1_MachineDisk] = []
        if capacity.hasOsDisk { disks.append(capacity.osDisk) }
        if capacity.hasCacheDisk { disks.append(capacity.cacheDisk) }
        let used = disks.filter { $0.totalBytes > 0 }
            .map { 1 - Double(min($0.freeBytes, $0.totalBytes)) / Double($0.totalBytes) }
        disk = Level(used.max())
    }
}

/// The menu bar's one image: the brand mark as a gauge. Its three bars fill
/// with processor, memory and disk use (`MenuBarLevels`), its chevron says
/// the state (`MenuBarState`), and the running count is its superscript
/// (`MenuBarBadge`).
///
/// One image, because the status item keeps only the label's image and
/// text: an overlay, a font or an offset on the label never reaches the
/// menu bar. It is not a template (the chevron keeps its colour), so it
/// draws its own ink for the bar it is on, when it is drawn: the status item
/// draws it in the menu bar's appearance (vibrant dark or light, which
/// follows the wallpaper as well as the system setting), while the label's
/// SwiftUI colour scheme says light in Dark Mode. The outline, the bars and
/// the count are white on a dark bar and near-black on a light one.
@MainActor
enum MenuBarImages {
    /// The image for a state, its levels and a count, made once each and
    /// kept while there are fewer than `cacheLimit`.
    static func mark(_ indicator: RigIndicator, levels: MenuBarLevels = .unknown, badge: String?) -> NSImage {
        let key = key(indicator, levels: levels, badge: badge)
        if let cached = cache[key] { return cached }
        let image = render(indicator, levels: levels, badge: badge)
        if cache.count >= cacheLimit { cache.removeAll() }
        cache[key] = image
        return image
    }

    /// What tells two images apart: the label's identity, so the status
    /// item takes each new one.
    nonisolated static func key(_ indicator: RigIndicator, levels: MenuBarLevels = .unknown, badge: String?) -> String {
        let bars = levels.all.map { $0.map { "\($0.step)\($0.nearlyFull ? "!" : "")" } ?? "-" }.joined(separator: ",")
        return "\(indicator.rawValue)|\(bars)|\(badge ?? "")"
    }

    /// The bare mark is 24 x 16 pt; a count widens it by what the count
    /// needs and adds a point above and below (`MenuBarBadge`).
    nonisolated static func size(badge: String?) -> CGSize {
        badge.map(MenuBarBadge.imageSize) ?? CGSize(width: 24, height: 16)
    }

    /// The image, drawn when it is shown: in the appearance of what shows
    /// it and at its screen's scale.
    nonisolated static func render(_ indicator: RigIndicator, levels: MenuBarLevels, badge: String?) -> NSImage {
        // Not isolated: whatever draws the image runs this.
        let image = NSImage(size: size(badge: badge), flipped: true) { @Sendable _ in
            guard let context = NSGraphicsContext.current?.cgContext else { return false }
            let dark = isDark(NSAppearance.currentDrawing())
            draw(indicator, levels: levels, badge: badge, dark: dark, in: context)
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
    /// one): its bars, its outline in the bar's ink, the state's chevron,
    /// then the count.
    nonisolated static func draw(
        _ indicator: RigIndicator, levels: MenuBarLevels, badge: String?, dark: Bool, in context: CGContext
    ) {
        let pod = podRect(badge: badge)
        let ink = MenuBarState.ink(dark: dark)
        // Device pixels per point: 1 or 2 on a screen.
        let scale = max(1, context.userSpaceToDeviceSpaceTransform.a)
        let state = MenuBarState.of(indicator)
        MenuBarBars.draw(
            state.showsLevels ? levels : .unknown, in: MenuBarBars.rects(in: pod, scale: scale), scale: scale,
            dark: dark, context: context)
        context.setLineWidth(MicropodGlyph.PodShape.lineWidth(in: pod))
        context.setLineCap(.square)
        context.setLineJoin(.round)
        context.setStrokeColor(ink.cgColor)
        context.addPath(MicropodGlyph.PodShape.outline(in: pod))
        context.strokePath()
        state.draw(in: pod, scale: scale, dark: dark, context: context)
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

    /// Where the state's sign is drawn (flipped, y down): inside the
    /// outline's point, right of the bars.
    nonisolated static func signRect(badge: String?) -> CGRect {
        CGRect(x: 14.5, y: podRect(badge: badge).minY + 4, width: 4.5, height: 8)
    }

    private static let cacheLimit = 512
    private static var cache: [String: NSImage] = [:]
}

/// What the mark's chevron says about a state: its colour (the palette's,
/// as `RigIndicator.color` maps it) and its shape, so the state also reads
/// without colour. It points on while the machine runs or idles, is an
/// upright bar when busy and a cross when unhealthy, and is faint when
/// stopped or not yet known.
struct MenuBarState: Equatable, Sendable {
    enum Tone: Equatable, Sendable {
        case success, warning, danger, neutral
    }

    enum Sign: Equatable, Sendable {
        case chevron, upright, cross
    }

    var tone: Tone
    var sign: Sign
    var faint = false
    /// A stopped machine uses nothing, so its bars are empty.
    var showsLevels: Bool { !faint }

    static func of(_ indicator: RigIndicator) -> MenuBarState {
        switch indicator {
        case .running: MenuBarState(tone: .success, sign: .chevron)
        case .idle: MenuBarState(tone: .neutral, sign: .chevron)
        case .busy: MenuBarState(tone: .warning, sign: .upright)
        case .unhealthy: MenuBarState(tone: .danger, sign: .cross)
        case .stopped: MenuBarState(tone: .neutral, sign: .chevron, faint: true)
        }
    }

    /// A faint sign, and the empty part of a bar: the colour at this opacity.
    static let dimmed: CGFloat = 0.3
    /// The sign and a warning bar sit on a soft halo of the other tone from
    /// the ink (a shadow, blur in points), so their colour holds on a
    /// wallpaper-tinted bar and under the item's highlight, where the bar
    /// behind them is mid-grey or blue rather than near-black or near-white.
    /// On a plain dark or light bar it does not show.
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

    /// The outline's, the bars' and the count's colour: white on a dark
    /// bar, near-black on a light one, as the menu bar draws a template.
    static func ink(dark: Bool) -> NSColor {
        dark ? .white : NSColor(white: 0, alpha: 0.85)
    }

    /// The halo: dark on a dark bar, light on a light one.
    static func halo(dark: Bool) -> NSColor {
        NSColor(white: dark ? 0 : 1, alpha: haloOpacity)
    }

    func draw(in pod: CGRect, scale: CGFloat, dark: Bool, context: CGContext) {
        let color = Self.color(tone, dark: dark)
        context.saveGState()
        if !faint {
            // A shadow's blur is in device pixels.
            context.setShadow(offset: .zero, blur: Self.haloBlur * scale, color: Self.halo(dark: dark).cgColor)
        }
        context.setStrokeColor(color.withAlphaComponent(faint ? Self.dimmed : 1).cgColor)
        context.addPath(MicropodGlyph.PodShape.sign(sign, in: pod))
        context.strokePath()
        context.restoreGState()
    }
}

/// The mark's three bars as gauges: the empty part faint, the used part in
/// the bar's ink from the bottom, or in the warning colour when it is
/// nearly full.
enum MenuBarBars {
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

    /// The used part of a bar (flipped, y down), its top on a whole pixel.
    static func filled(_ bar: CGRect, _ level: MenuBarLevels.Level?, scale: CGFloat) -> CGRect {
        guard let level, level.step > 0 else { return .null }
        let height = max(1, (bar.height * level.height * scale).rounded()) / scale
        return CGRect(x: bar.minX, y: bar.maxY - height, width: bar.width, height: height)
    }

    static func draw(
        _ levels: MenuBarLevels, in bars: [CGRect], scale: CGFloat, dark: Bool, context: CGContext
    ) {
        let ink = MenuBarState.ink(dark: dark)
        for (bar, level) in zip(bars, levels.all) {
            context.setFillColor(ink.withAlphaComponent(MenuBarState.dimmed).cgColor)
            context.fill([bar])
            let used = filled(bar, level, scale: scale)
            guard let level, !used.isNull else { continue }
            context.saveGState()
            if level.nearlyFull {
                context.setShadow(
                    offset: .zero, blur: MenuBarState.haloBlur * scale, color: MenuBarState.halo(dark: dark).cgColor)
            }
            let color = level.nearlyFull ? MenuBarState.color(.warning, dark: dark) : ink
            context.setFillColor(color.cgColor)
            context.fill([used])
            context.restoreGState()
        }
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
    /// Draws only the chevron, to lay its own colour over the mark.
    var chevronOnly = false

    var body: some View {
        GeometryReader { geometry in
            let scale = min(geometry.size.width / 96, geometry.size.height / 64)
            let x = (geometry.size.width - 96 * scale) / 2
            let y = (geometry.size.height - 64 * scale) / 2
            PodShape(chevronOnly: chevronOnly)
                .stroke(style: StrokeStyle(lineWidth: 7 * scale, lineCap: .square, lineJoin: .round))
                .frame(width: 96 * scale, height: 64 * scale)
                .offset(x: x, y: y)
        }
        .accessibilityHidden(true)
    }

    /// The tag's outline, its three bars and its chevron, on a 96 x 64
    /// grid scaled to `rect`.
    fileprivate struct PodShape: Shape {
        var chevronOnly = false

        func path(in rect: CGRect) -> Path {
            let chevron = Path(Self.sign(.chevron, in: rect))
            if chevronOnly { return chevron }
            var path = Path(Self.outline(in: rect))
            path.addPath(chevron)
            for bar in Self.bars(in: rect) { path.addPath(Path(bar)) }
            return path
        }

        private static func point(_ x: CGFloat, _ y: CGFloat, in rect: CGRect) -> CGPoint {
            CGPoint(x: rect.minX + x * rect.width / 96, y: rect.minY + y * rect.height / 64)
        }

        /// The outline.
        static func outline(in rect: CGRect) -> CGPath {
            let path = CGMutablePath()
            path.move(to: point(10, 10, in: rect))
            for (x, y) in [(65.0, 10.0), (86, 32), (65, 54), (10, 54)] {
                path.addLine(to: point(x, y, in: rect))
            }
            path.closeSubpath()
            return path
        }

        /// What stands where the chevron does: the chevron itself, an
        /// upright bar or a cross.
        static func sign(_ sign: MenuBarState.Sign, in rect: CGRect) -> CGPath {
            let lines: [[(CGFloat, CGFloat)]] =
                switch sign {
                case .chevron: [[(63, 22), (72, 32), (63, 42)]]
                case .upright: [[(66, 24), (66, 40)]]
                case .cross: [[(61, 26), (73, 38)], [(73, 26), (61, 38)]]
                }
            let path = CGMutablePath()
            for line in lines { path.addLines(between: line.map { point($0.0, $0.1, in: rect) }) }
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

/// The mark on its tile: near-black in both appearances, with the chevron
/// in the running blue.
struct BrandMark: View {
    var size: CGFloat = 28

    var body: some View {
        ZStack {
            MicropodGlyph().foregroundStyle(.white)
            MicropodGlyph(chevronOnly: true).foregroundStyle(Tokens.Palette.running)
        }
        .frame(width: size * 0.78, height: size * 0.52)
        .frame(width: size, height: size)
        .background(Tokens.Palette.tile)
        .accessibilityHidden(true)
    }
}
