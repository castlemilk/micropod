import AppKit
import XCTest

@testable import MicropodApp

/// The running count is a superscript drawn into the menu-bar template
/// image: a few points wider than the bare mark, clear of the rig's state
/// mark and the desktop's health dot, and capped so the width stays bounded.
@MainActor
final class MenuBarBadgeTests: XCTestCase {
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

    func testBadgedMarksStayWithinFourPointsOfTheBareMark() {
        let bareBrand = MenuBarImages.brandMark.size.width
        let bareRig = MenuBarImages.rig(.running).size.width
        for text in (0...99).map(String.init) {
            let brand = MenuBarImages.brandMark(badge: text)
            XCTAssertTrue(brand.isTemplate)
            XCTAssertTrue(brand === MenuBarImages.brandMark(badge: text), "cached")
            XCTAssertGreaterThan(brand.size.width, bareBrand, text)
            XCTAssertLessThanOrEqual(brand.size.width, bareBrand + 4, text)
            XCTAssertEqual(brand.size.height, 16 + 2 * MenuBarBadge.inset, "the mark stays centred: \(text)")
            for indicator in [RigIndicator.running, .idle, .busy, .unhealthy, .stopped] {
                let rig = MenuBarImages.rig(indicator, badge: text)
                XCTAssertTrue(rig.isTemplate)
                XCTAssertTrue(rig === MenuBarImages.rig(indicator, badge: text), "cached")
                XCTAssertLessThanOrEqual(rig.size.width, bareRig + 4, "\(indicator) \(text)")
            }
        }
        // The capped form widens the image rather than covering the arrow,
        // and is the widest the badge gets.
        XCTAssertLessThanOrEqual(MenuBarImages.brandMark(badge: "99+").size.width, bareBrand + 8)
        XCTAssertLessThanOrEqual(MenuBarImages.rig(.running, badge: "99+").size.width, bareRig + 8)
    }

    /// The count, with its knockout, keeps clear of the rig's state mark (the
    /// triangle reaches 1 pt above and 0.5 pt beside its box), of the
    /// desktop's health dot, and of the arrow's tip; and it is a superscript:
    /// in the upper half of the brand mark.
    func testBadgeClearsTheStateMarkTheArrowAndTheHealthDot() {
        let dot = CGRect(x: 20, y: 11 + MenuBarBadge.inset, width: 6, height: 6)
        for text in (0...99).map(String.init) + ["99+"] {
            let frame = MenuBarBadge.frame(text)
            let knockout = frame.insetBy(dx: -MenuBarBadge.halo, dy: -MenuBarBadge.halo)
            let mark = MenuBarBadge.rigMark(text).insetBy(dx: -0.5, dy: -1)
            XCTAssertFalse(knockout.intersects(mark), "\(text): \(frame) meets the state mark \(mark)")
            XCTAssertFalse(knockout.intersects(dot), "\(text): \(frame) meets the health dot")
            XCTAssertGreaterThanOrEqual(frame.minX, MenuBarBadge.minX, text)
            XCTAssertGreaterThanOrEqual(frame.minY, 0, text)
            XCTAssertLessThanOrEqual(frame.maxY, MenuBarBadge.inset + 8, "\(text) is a superscript")
            XCTAssertLessThanOrEqual(frame.maxX, MenuBarBadge.imageSize(text, rig: false).width, text)
            XCTAssertLessThanOrEqual(mark.maxX, MenuBarBadge.imageSize(text, rig: true).width, "\(text): mark clipped")
            XCTAssertGreaterThan(frame.width, 1, text)
        }
    }

    /// Drawn into the template: the count has ink where `frame` says, and
    /// every state still draws its own shape beside it.
    func testBadgedRigIconsDrawTheCountAndKeepEachStateDistinct() throws {
        var seen: [Data] = []
        for indicator in [RigIndicator.running, .idle, .busy, .unhealthy, .stopped] {
            let text = "12"
            let image = MenuBarImages.rig(indicator, badge: text)
            let bitmap = try render(image, scale: 2)
            XCTAssertGreaterThan(ink(bitmap, in: MenuBarBadge.frame(text), scale: 2), 12, "\(indicator) count")
            let markRect = MenuBarBadge.rigMark(text).insetBy(dx: -1, dy: -1.5)
            XCTAssertGreaterThan(ink(bitmap, in: markRect, scale: 2), 8, "\(indicator) mark")
            let mark = pixels(bitmap, in: markRect, scale: 2)
            XCTAssertFalse(seen.contains(mark), "\(indicator) looks like another state")
            seen.append(mark)
        }
        let brand = try render(MenuBarImages.brandMark(badge: "7"), scale: 2)
        XCTAssertGreaterThan(ink(brand, in: MenuBarBadge.frame("7"), scale: 2), 8, "desktop count")
    }

    // MARK: Bitmaps

    private func render(_ image: NSImage, scale: Int) throws -> NSBitmapImageRep {
        let width = Int(image.size.width) * scale
        let height = Int(image.size.height) * scale
        let bitmap = try XCTUnwrap(
            NSBitmapImageRep(
                bitmapDataPlanes: nil, pixelsWide: width, pixelsHigh: height, bitsPerSample: 8, samplesPerPixel: 4,
                hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB, bytesPerRow: width * 4,
                bitsPerPixel: 32))
        NSGraphicsContext.saveGraphicsState()
        NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: bitmap)
        image.draw(in: NSRect(x: 0, y: 0, width: width, height: height))
        NSGraphicsContext.restoreGraphicsState()
        return bitmap
    }

    /// The image's rect in points, top-left origin (the images are flipped),
    /// as pixel columns and rows of the bitmap (whose rows also run down).
    private func pixelRange(_ bitmap: NSBitmapImageRep, _ rect: CGRect, scale: Int) -> (Range<Int>, Range<Int>) {
        let s = CGFloat(scale)
        let x0 = max(0, Int((rect.minX * s).rounded(.down)))
        let x1 = min(bitmap.pixelsWide, Int((rect.maxX * s).rounded(.up)))
        let y0 = max(0, Int((rect.minY * s).rounded(.down)))
        let y1 = min(bitmap.pixelsHigh, Int((rect.maxY * s).rounded(.up)))
        return (x0..<max(x0, x1), y0..<max(y0, y1))
    }

    private func ink(_ bitmap: NSBitmapImageRep, in rect: CGRect, scale: Int) -> Int {
        let (xs, ys) = pixelRange(bitmap, rect, scale: scale)
        return xs.reduce(0) { total, x in
            total + ys.count { y in (bitmap.colorAt(x: x, y: y)?.alphaComponent ?? 0) > 0.3 }
        }
    }

    private func pixels(_ bitmap: NSBitmapImageRep, in rect: CGRect, scale: Int) -> Data {
        let (xs, ys) = pixelRange(bitmap, rect, scale: scale)
        return Data(
            xs.flatMap { x in ys.map { y in (bitmap.colorAt(x: x, y: y)?.alphaComponent ?? 0) > 0.3 ? UInt8(1) : 0 } })
    }
}
