import AppKit
import MicropodCore
import XCTest

@testable import MicropodApp

/// The menu-bar item is one image: the brand mark with the machine's use in
/// its three bars, the state in its chevron and the running count as a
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

    // MARK: The state

    /// Each state's colour is the palette's (`RigIndicator.color`), and its
    /// sign says the same without colour.
    func testEachStateHasItsOwnColourAndSign() {
        XCTAssertEqual(MenuBarState.of(.running), MenuBarState(tone: .success, sign: .chevron))
        XCTAssertEqual(MenuBarState.of(.idle), MenuBarState(tone: .neutral, sign: .chevron))
        XCTAssertEqual(MenuBarState.of(.busy), MenuBarState(tone: .warning, sign: .upright))
        XCTAssertEqual(MenuBarState.of(.unhealthy), MenuBarState(tone: .danger, sign: .cross))
        XCTAssertEqual(MenuBarState.of(.stopped), MenuBarState(tone: .neutral, sign: .chevron, faint: true))
        // Without colour, only running and idle look alike (both healthy;
        // the count, 0 when idle, tells them apart); with it, none do.
        for (i, a) in Self.indicators.enumerated() {
            for b in Self.indicators[(i + 1)...] {
                let (x, y) = (MenuBarState.of(a), MenuBarState.of(b))
                XCTAssertNotEqual(x, y, "\(a) and \(b)")
                if Set([a, b]) != [.running, .idle] {
                    XCTAssertTrue(x.sign != y.sign || x.faint != y.faint, "\(a) and \(b) without colour")
                }
            }
        }
    }

    /// The colours stand off the bar they are drawn on (WCAG's 3:1 for
    /// graphics on a dark and a light bar), and each is its own colour.
    func testStateColoursContrastWithTheirBarAndDifferFromEachOther() throws {
        let tones: [MenuBarState.Tone] = [.success, .warning, .danger, .neutral]
        for dark in [true, false] {
            let bar = NSColor(white: dark ? 0.12 : 0.93, alpha: 1)
            var seen: [NSColor] = []
            for tone in tones {
                let color = MenuBarState.color(tone, dark: dark)
                XCTAssertGreaterThanOrEqual(Self.contrast(color, bar), 3, "\(tone) on a \(dark ? "dark" : "light") bar")
                for other in seen { XCTAssertGreaterThan(Self.distance(color, other), 0.15, "\(tone)") }
                seen.append(color)
            }
        }
    }

    // MARK: The levels

    /// Levels move in sixths, so the image changes rarely: any use shows,
    /// only a full reading fills the bar, and an unknown one draws none.
    func testLevelsMoveInSixths() {
        XCTAssertNil(MenuBarLevels.Level(nil))
        XCTAssertNil(MenuBarLevels.Level(.nan))
        for (share, step) in [(-1.0, 0), (0, 0), (0.01, 1), (0.34, 2), (0.5, 3), (0.99, 5), (1, 6), (4, 6)] {
            XCTAssertEqual(MenuBarLevels.Level(share)?.step, step, "\(share)")
        }
        XCTAssertEqual(MenuBarLevels.Level(0.40), MenuBarLevels.Level(0.45), "a small change keeps the image")
        XCTAssertEqual(MenuBarLevels.Level(0.89)?.nearlyFull, false)
        XCTAssertEqual(MenuBarLevels.Level(0.90)?.nearlyFull, true)
    }

    /// Processors busy, memory used and the fuller disk of the machine.
    func testLevelsReadTheMachinesCapacity() {
        XCTAssertEqual(MenuBarLevels(capacity: nil), .unknown)
        var capacity = Micropod_V1_MachineCapacity()
        capacity.memoryBytes = 64
        capacity.usage.cpuBusyFraction = 0.5
        capacity.usage.memoryUsedBytes = 16
        capacity.osDisk.totalBytes = 100
        capacity.osDisk.freeBytes = 80
        capacity.cacheDisk.totalBytes = 100
        capacity.cacheDisk.freeBytes = 5
        let levels = MenuBarLevels(capacity: capacity)
        XCTAssertEqual(levels.cpu?.step, 3)
        XCTAssertEqual(levels.memory?.step, 1)
        XCTAssertEqual(levels.disk?.step, 5)
        XCTAssertEqual(levels.disk?.nearlyFull, true)
    }

    // MARK: The image

    func testMarkIsTheBareMarkPlusTheCountAndCached() {
        for indicator in Self.indicators {
            let bare = MenuBarImages.mark(indicator, badge: nil)
            XCTAssertFalse(bare.isTemplate, "the chevron keeps its colour")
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
        let bars = MenuBarImages.barsRect(badge: "0").insetBy(dx: -MenuBarState.haloBlur, dy: -MenuBarState.haloBlur)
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

    /// Drawn as the status item draws it, in the bar's appearance: the used
    /// part of each bar, the outline and the count are the bar's ink (white
    /// on a dark bar, near-black on a light one), the empty part is clearly
    /// fainter, and a nearly full bar takes the warning colour. The same
    /// cached image draws both, so it follows the bar when the appearance
    /// changes.
    func testBarsFillWithUseInTheBarsInk() throws {
        typealias Level = MenuBarLevels.Level
        let levels = MenuBarLevels(cpu: Level(0.5), memory: Level(0), disk: Level(1))
        for appearance in Self.appearances {
            let dark = appearance == .vibrantDark
            let ink = MenuBarState.ink(dark: dark)
            let bar = NSColor(white: dark ? 0.12 : 0.93, alpha: 1)
            let text = "12"
            let pixels = try render(MenuBarImages.mark(.running, levels: levels, badge: text), appearance)
            let top = MenuBarBadge.inset
            // At 2x: the bars' middles are x 6, 9.25 and 12.5 pt; they run
            // from 4.6 to 11.4 pt down the pod.
            func pixel(_ x: Double, _ y: Double) throws -> NSColor {
                try XCTUnwrap(pixels.colorAt(x: Int(x * 2), y: Int((top + y) * 2)))
            }
            let label = appearance.rawValue
            let (used, empty) = (try pixel(6, 10), try pixel(6, 6))
            XCTAssertLessThan(Self.distance(used, ink), 0.02, "\(label): used is \(used)")
            XCTAssertGreaterThan(
                Self.contrast(Self.over(empty, bar), Self.over(used, bar)), 2, "\(label): empty is clearly fainter")
            XCTAssertLessThan(try pixel(9.25, 10).alphaComponent, 0.5, "\(label): an unused bar is empty")
            let full = try pixel(12.5, 8)
            XCTAssertLessThan(
                Self.distance(full, MenuBarState.color(.warning, dark: dark)), 0.02, "\(label): full is \(full)")
            // The outline's left edge (x 2.5 pt) and the count.
            let edge = try pixel(2.5, 8)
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

    /// The sign's pixels are the state's colour, and a stopped machine's
    /// bars are empty whatever was last read.
    func testTheSignCarriesTheStatesColour() throws {
        let full = MenuBarLevels.Level(1)
        let levels = MenuBarLevels(cpu: full, memory: full, disk: full)
        for appearance in Self.appearances {
            let dark = appearance == .vibrantDark
            for indicator in Self.indicators where indicator != .stopped {
                let pixels = try render(MenuBarImages.mark(indicator, badge: nil), appearance)
                let color = MenuBarState.color(MenuBarState.of(indicator).tone, dark: dark)
                let sign = MenuBarImages.signRect(badge: nil)
                let matching = (Int(sign.minX * 2)..<Int(sign.maxX * 2)).flatMap { x in
                    (Int(sign.minY * 2)..<Int(sign.maxY * 2)).compactMap { pixels.colorAt(x: x, y: $0) }
                }
                .filter { $0.alphaComponent > 0.9 && Self.distance($0, color) < 0.05 }
                XCTAssertGreaterThan(matching.count, 6, "\(indicator) on \(appearance.rawValue)")
            }
            let stopped = try render(MenuBarImages.mark(.stopped, levels: levels, badge: nil), appearance)
            let bar = try XCTUnwrap(stopped.colorAt(x: 12, y: 16))
            XCTAssertLessThan(bar.alphaComponent, 0.5, "a stopped machine's bars are empty")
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
