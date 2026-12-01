import AppKit
import XCTest

@testable import MicropodApp

/// The menu-bar item is one image: the brand mark with the state in its
/// three bars (colour, and how many are solid) and the running count as a
/// superscript, a few points wider than the bare mark and capped so the
/// width stays bounded. It is not a template, so it draws its own ink for
/// the bar it is drawn on.
@MainActor
final class MenuBarBadgeTests: XCTestCase {
    static let indicators: [RigIndicator] = [.running, .idle, .busy, .unhealthy, .stopped]
    static let appearances: [NSAppearance.Name] = [.vibrantDark, .vibrantLight]

    func testBadgeTextCapsAtNinetyNineAndKeepsEachRolesZero() {
        XCTAssertNil(MenuBarLabel.badgeText(nil, showsZero: true), "an unknown rig count draws none")
        XCTAssertNil(MenuBarLabel.badgeText(nil, showsZero: false))
        XCTAssertNil(MenuBarLabel.badgeText(0, showsZero: false), "the desktop shows no zero")
        XCTAssertEqual(MenuBarLabel.badgeText(0, showsZero: true), "0", "the rig shows its zero")
        XCTAssertNil(MenuBarLabel.badgeText(-1, showsZero: true))
        for (count, text) in [(1, "1"), (7, "7"), (12, "12"), (99, "99"), (100, "99+"), (128, "99+"), (.max, "99+")] {
            XCTAssertEqual(MenuBarLabel.badgeText(count, showsZero: false), text)
            XCTAssertEqual(MenuBarLabel.badgeText(count, showsZero: true), text)
        }
    }

    // MARK: The bars

    /// Each state's colour is the palette's (`RigIndicator.color`), and the
    /// number of solid bars says the same without colour: the more solid,
    /// the healthier.
    func testBarsTakeEachStatesColourAndSolidCount() {
        XCTAssertEqual(MenuBarBars.of(.running), MenuBarBars(tone: .success, solid: 3))
        XCTAssertEqual(MenuBarBars.of(.idle), MenuBarBars(tone: .neutral, solid: 3))
        XCTAssertEqual(MenuBarBars.of(.busy), MenuBarBars(tone: .warning, solid: 2))
        XCTAssertEqual(MenuBarBars.of(.unhealthy), MenuBarBars(tone: .danger, solid: 1))
        XCTAssertEqual(MenuBarBars.of(.stopped), MenuBarBars(tone: .neutral, solid: 0))
        // Without colour, only running and idle look alike (both healthy;
        // the count, 0 when idle, tells them apart); with it, none do.
        for (i, a) in Self.indicators.enumerated() {
            for b in Self.indicators[(i + 1)...] {
                XCTAssertNotEqual(MenuBarBars.of(a), MenuBarBars.of(b), "\(a) and \(b)")
                if Set([a, b]) != [.running, .idle] {
                    XCTAssertNotEqual(MenuBarBars.of(a).solid, MenuBarBars.of(b).solid, "\(a) and \(b) without colour")
                }
            }
        }
    }

    /// The colours stand off the bar they are drawn on (WCAG's 3:1 for
    /// graphics on a dark and a light bar), and each is its own colour.
    func testBarColoursContrastWithTheirBarAndDifferFromEachOther() throws {
        let tones: [MenuBarBars.Tone] = [.success, .warning, .danger, .neutral]
        for dark in [true, false] {
            let bar = NSColor(white: dark ? 0.12 : 0.93, alpha: 1)
            var seen: [NSColor] = []
            for tone in tones {
                let color = MenuBarBars.color(tone, dark: dark)
                XCTAssertGreaterThanOrEqual(Self.contrast(color, bar), 3, "\(tone) on a \(dark ? "dark" : "light") bar")
                for other in seen { XCTAssertGreaterThan(Self.distance(color, other), 0.15, "\(tone)") }
                seen.append(color)
            }
        }
    }

    // MARK: The image

    func testMarkIsTheBareMarkPlusTheCountAndCached() {
        for indicator in Self.indicators {
            let bare = MenuBarImages.mark(indicator, badge: nil)
            XCTAssertFalse(bare.isTemplate, "the bars keep their colour")
            XCTAssertEqual(bare.size, CGSize(width: 24, height: 16), "\(indicator): no state shape beside the mark")
            XCTAssertTrue(bare === MenuBarImages.mark(indicator, badge: nil), "cached")
            for text in (0...99).map(String.init) {
                let badged = MenuBarImages.mark(indicator, badge: text)
                XCTAssertTrue(badged === MenuBarImages.mark(indicator, badge: text), "cached")
                XCTAssertGreaterThan(badged.size.width, 24, text)
                XCTAssertLessThanOrEqual(badged.size.width, 24 + 4, text)
                XCTAssertEqual(badged.size.height, 16 + 2 * MenuBarBadge.inset, "the mark stays centred: \(text)")
            }
            // The capped form widens the image rather than covering the
            // arrow, and is the widest the badge gets.
            XCTAssertLessThanOrEqual(MenuBarImages.mark(indicator, badge: "99+").size.width, 24 + 8)
        }
        let keys = Set(Self.indicators.flatMap { i in [nil, "0", "7", "99+"].map { MenuBarImages.key(i, badge: $0) } })
        XCTAssertEqual(keys.count, Self.indicators.count * 4, "each image has its own identity")
    }

    /// The count, with its knockout, is a superscript in the upper half of
    /// the mark, clear of the bars and their halo.
    func testBadgeIsASuperscriptClearOfTheBars() {
        let bars = MenuBarImages.barsRect(badge: "0").insetBy(dx: -MenuBarBars.haloBlur, dy: -MenuBarBars.haloBlur)
        for text in (0...99).map(String.init) + ["99+"] {
            let frame = MenuBarBadge.frame(text)
            let knockout = frame.insetBy(dx: -MenuBarBadge.halo, dy: -MenuBarBadge.halo)
            XCTAssertFalse(knockout.intersects(bars), "\(text): \(frame) meets the bars \(bars)")
            XCTAssertGreaterThanOrEqual(frame.minX, MenuBarBadge.minX, text)
            XCTAssertGreaterThanOrEqual(frame.minY, 0, text)
            XCTAssertLessThanOrEqual(frame.maxY, MenuBarBadge.inset + 8, "\(text) is a superscript")
            XCTAssertLessThanOrEqual(frame.maxX, MenuBarBadge.imageSize(text).width, text)
            XCTAssertGreaterThan(frame.width, 1, text)
        }
    }

    func testDarkAndLightAppearances() throws {
        XCTAssertTrue(MenuBarImages.isDark(try XCTUnwrap(NSAppearance(named: .vibrantDark))))
        XCTAssertTrue(MenuBarImages.isDark(try XCTUnwrap(NSAppearance(named: .darkAqua))))
        XCTAssertFalse(MenuBarImages.isDark(try XCTUnwrap(NSAppearance(named: .vibrantLight))))
        XCTAssertFalse(MenuBarImages.isDark(try XCTUnwrap(NSAppearance(named: .aqua))))
    }

    /// Drawn as the status item draws it, in the bar's appearance: the solid
    /// bars' pixels are the state's colour for that bar, the dimmed ones
    /// clearly fainter, and the outline and the count are the bar's ink:
    /// white on a dark bar, near-black on a light one. The same cached image
    /// draws both, so it follows the bar when the appearance changes.
    func testBarsCarryTheStateColourAndTheOutlineTheInk() throws {
        for appearance in Self.appearances {
            let dark = appearance == .vibrantDark
            let ink = MenuBarBars.ink(dark: dark)
            let bar = NSColor(white: dark ? 0.12 : 0.93, alpha: 1)
            for indicator in Self.indicators {
                let bars = MenuBarBars.of(indicator)
                let color = MenuBarBars.color(bars.tone, dark: dark)
                let text = "12"
                let pixels = try render(MenuBarImages.mark(indicator, badge: text), appearance)
                let top = MenuBarBadge.inset
                let label = "\(indicator) on \(appearance.rawValue)"
                // Each bar's middle, at 2x: x 6, 9.25 and 12.5 pt, y 8 pt
                // down the pod.
                var solid: [NSColor] = []
                var dimmed: [NSColor] = []
                for (index, x) in [6.0, 9.25, 12.5].enumerated() {
                    let pixel = try XCTUnwrap(pixels.colorAt(x: Int(x * 2), y: Int((top + 8) * 2)))
                    if index < bars.solid {
                        XCTAssertEqual(pixel.alphaComponent, 1, accuracy: 0.01, "\(label) bar \(index)")
                        XCTAssertLessThan(Self.distance(pixel, color), 0.02, "\(label) bar \(index) is \(pixel)")
                        solid.append(pixel)
                    } else {
                        dimmed.append(Self.over(pixel, bar))
                    }
                }
                XCTAssertEqual(solid.count, bars.solid, label)
                for faint in dimmed {
                    XCTAssertGreaterThan(Self.contrast(faint, color), 2, "\(label): a dimmed bar is clearly fainter")
                }
                // The outline's left edge (x 2.5 pt) and the count.
                let edge = try XCTUnwrap(pixels.colorAt(x: 5, y: Int((top + 8) * 2)))
                XCTAssertLessThan(Self.distance(edge, ink), 0.02, "\(label): outline is \(edge)")
                XCTAssertEqual(edge.alphaComponent, ink.alphaComponent, accuracy: 0.02, label)
                let count = MenuBarBadge.frame(text)
                let inked = (Int(count.minX * 2)..<Int(count.maxX * 2)).flatMap { x in
                    (Int(count.minY * 2)..<Int(count.maxY * 2)).compactMap { pixels.colorAt(x: x, y: $0) }
                }
                .filter { $0.alphaComponent > 0.8 && Self.distance($0, ink) < 0.05 }
                XCTAssertGreaterThan(inked.count, 12, "\(label): the count is in the ink")
            }
        }
    }

    // MARK: Helpers

    /// The image drawn as the status item draws it: in a bar's appearance,
    /// at 2x. Rows run down from the top, as the image's do.
    private func render(_ image: NSImage, _ appearance: NSAppearance.Name) throws -> NSBitmapImageRep {
        let rep = try XCTUnwrap(
            NSBitmapImageRep(
                bitmapDataPlanes: nil, pixelsWide: Int(image.size.width) * 2, pixelsHigh: Int(image.size.height) * 2,
                bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB,
                bytesPerRow: 0, bitsPerPixel: 0))
        rep.size = image.size
        NSGraphicsContext.saveGraphicsState()
        NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: rep)
        try XCTUnwrap(NSAppearance(named: appearance)).performAsCurrentDrawingAppearance {
            image.draw(in: NSRect(origin: .zero, size: image.size))
        }
        NSGraphicsContext.restoreGraphicsState()
        return rep
    }

    private static func rgb(_ color: NSColor) -> (Double, Double, Double) {
        let c = color.usingColorSpace(.sRGB) ?? color
        return (Double(c.redComponent), Double(c.greenComponent), Double(c.blueComponent))
    }

    /// The largest difference in any channel, 0 to 1.
    static func distance(_ a: NSColor, _ b: NSColor) -> Double {
        let (x, y) = (rgb(a), rgb(b))
        return max(abs(x.0 - y.0), abs(x.1 - y.1), abs(x.2 - y.2))
    }

    /// A pixel composited over the bar.
    static func over(_ pixel: NSColor, _ bar: NSColor) -> NSColor {
        let (p, b) = (rgb(pixel), rgb(bar))
        let a = Double(pixel.alphaComponent)
        return NSColor(
            srgbRed: p.0 * a + b.0 * (1 - a), green: p.1 * a + b.1 * (1 - a), blue: p.2 * a + b.2 * (1 - a), alpha: 1)
    }

    /// WCAG contrast ratio.
    static func contrast(_ a: NSColor, _ b: NSColor) -> Double {
        func luminance(_ color: NSColor) -> Double {
            let (r, g, b) = rgb(color)
            func linear(_ c: Double) -> Double { c <= 0.04045 ? c / 12.92 : pow((c + 0.055) / 1.055, 2.4) }
            return 0.2126 * linear(r) + 0.7152 * linear(g) + 0.0722 * linear(b)
        }
        let (x, y) = (luminance(a), luminance(b))
        return (max(x, y) + 0.05) / (min(x, y) + 0.05)
    }
}
