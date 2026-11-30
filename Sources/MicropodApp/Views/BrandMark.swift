import AppKit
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
            context.setStrokeColor(NSColor.black.cgColor)
            context.setFillColor(NSColor.black.cgColor)
            context.setLineWidth(7 * 16 / 64)
            context.setLineCap(.square)
            context.setLineJoin(.round)
            context.addPath(MicropodGlyph.PodShape().path(in: CGRect(x: 0, y: 0, width: 24, height: 16)).cgPath)
            context.strokePath()
            let mark = CGRect(x: 26, y: 4.5, width: 7, height: 7)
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
            return true
        }
        image.isTemplate = true
        image.accessibilityDescription = "Micropod rig \(indicator.title)"
        rigCache[indicator] = image
        return image
    }

    @MainActor private static var rigCache: [RigIndicator: NSImage] = [:]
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
