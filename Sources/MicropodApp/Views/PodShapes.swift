import SwiftUI

/// The logo's outline as a control: square on the left, pointed on the
/// right at 45 degrees. The selected row and main buttons take it.
struct PodTag: InsettableShape {
    var inset: CGFloat = 0

    func path(in rect: CGRect) -> Path {
        let rect = rect.insetBy(dx: inset, dy: inset)
        let point = min(rect.height / 2, rect.width / 2)
        var path = Path()
        path.move(to: CGPoint(x: rect.minX, y: rect.minY))
        path.addLine(to: CGPoint(x: rect.maxX - point, y: rect.minY))
        path.addLine(to: CGPoint(x: rect.maxX, y: rect.midY))
        path.addLine(to: CGPoint(x: rect.maxX - point, y: rect.maxY))
        path.addLine(to: CGPoint(x: rect.minX, y: rect.maxY))
        path.closeSubpath()
        return path
    }

    func inset(by amount: CGFloat) -> PodTag { PodTag(inset: inset + amount) }
}

/// The same outline for a panel: both right corners cut at 45 degrees.
struct PodPanel: InsettableShape {
    var cut: CGFloat = 10
    var inset: CGFloat = 0

    func path(in rect: CGRect) -> Path {
        let rect = rect.insetBy(dx: inset, dy: inset)
        let corner = min(cut, rect.height / 2, rect.width / 2)
        var path = Path()
        path.move(to: CGPoint(x: rect.minX, y: rect.minY))
        path.addLine(to: CGPoint(x: rect.maxX - corner, y: rect.minY))
        path.addLine(to: CGPoint(x: rect.maxX, y: rect.minY + corner))
        path.addLine(to: CGPoint(x: rect.maxX, y: rect.maxY - corner))
        path.addLine(to: CGPoint(x: rect.maxX - corner, y: rect.maxY))
        path.addLine(to: CGPoint(x: rect.minX, y: rect.maxY))
        path.closeSubpath()
        return path
    }

    func inset(by amount: CGFloat) -> PodPanel { PodPanel(cut: cut, inset: inset + amount) }
}

/// A view's one main action: ink on the canvas, in the logo's outline.
struct PodButtonStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View { Face(configuration: configuration) }

    private struct Face: View {
        let configuration: ButtonStyleConfiguration
        @Environment(\.isEnabled) private var isEnabled
        @Environment(\.controlSize) private var controlSize
        @Environment(\.accessibilityReduceMotion) private var reduceMotion
        @State private var hovering = false

        var body: some View {
            configuration.label
                .font(.system(size: fontSize, weight: .medium))
                .lineLimit(1)
                .foregroundStyle(Tokens.Palette.onAction)
                .padding(.leading, height * 0.45)
                .padding(.trailing, height * 0.65)
                .frame(minHeight: height)
                .background(Tokens.Palette.action.opacity(hovering && isEnabled ? 0.86 : 1), in: PodTag())
                .contentShape(PodTag())
                .opacity(isEnabled ? (configuration.isPressed ? 0.7 : 1) : 0.4)
                .animation(reduceMotion ? nil : .easeOut(duration: 0.12), value: hovering)
                .onHover { hovering = $0 }
        }

        private var height: CGFloat {
            switch controlSize {
            case .mini: 18
            case .small: 22
            case .large, .extraLarge: 32
            default: 26
            }
        }

        private var fontSize: CGFloat {
            switch controlSize {
            case .mini: 10
            case .small: 11
            default: 13
            }
        }
    }
}

extension ButtonStyle where Self == PodButtonStyle {
    static var pod: PodButtonStyle { PodButtonStyle() }
}
