import AppKit
import SwiftUI

/// Persists and restores the main window frame via NSWindow's autosave
/// (name-scoped, survives relaunches). HIG: state persistence.
struct MainWindowFrameRestorer: NSViewRepresentable {
    static let autosaveName = "micropod.main-window"

    func makeNSView(context: Context) -> NSView {
        let view = NSView()
        DispatchQueue.main.async {
            view.window?.setFrameAutosaveName(Self.autosaveName)
            if view.window?.frame.size.width == 0 {
                view.window?.setContentSize(NSSize(width: 1080, height: 700))
            }
        }
        return view
    }

    func updateNSView(_ nsView: NSView, context: Context) {}
}

/// Design tokens: spacing, radii, row heights, chart palette — the single
/// place for the app's visual rhythm (Phase 5 cross-cutting).
enum Tokens {
    enum Spacing {
        static let xs: CGFloat = 4
        static let sm: CGFloat = 8
        static let md: CGFloat = 12
        static let lg: CGFloat = 16
        static let xl: CGFloat = 24
        static let xxl: CGFloat = 32
        static let contentInset: CGFloat = 20
    }

    /// Corners are square: the one shape is the logo's (`PodShapes.swift`).
    enum Radius {
        static let sm: CGFloat = 0
        static let md: CGFloat = 0
        static let lg: CGFloat = 0
        static let popover: CGFloat = 0
    }

    enum RowHeight {
        static let compact: CGFloat = 24
        static let standard: CGFloat = 28
        static let spacious: CGFloat = 36
    }

    enum Layout {
        static let sidebar: CGFloat = 200
        static let inspector: CGFloat = 360
        static let tableRow: CGFloat = 40
        static let trayWidth: CGFloat = 360
        /// A page header over a grouped form: the form's cards are 704 pt at
        /// most, so the header's edges meet theirs.
        static let formWidth: CGFloat = 704 + 2 * Spacing.contentInset
    }

    enum Typography {
        static let pageTitle = Font.system(size: 22, weight: .semibold)
        static let body = Font.system(size: 13, weight: .regular)
        static let section = Font.system(size: 13, weight: .semibold)
        static let metadata = Font.system(size: 11, weight: .regular)
        static let micro = Font.system(size: 10, weight: .regular)
        static let metric = Font.system(size: 20, weight: .semibold).monospacedDigit()
        static let compactMetric = Font.system(size: 14, weight: .semibold).monospacedDigit()
        static let log = Font.system(size: 12, design: .monospaced)
    }

    enum Palette {
        static let canvas = adaptive(light: 0xF7F7F5, dark: 0x0B0C0E)
        static let sidebar = adaptive(light: 0xECEDEA, dark: 0x101114)
        static let surface = adaptive(light: 0xFFFFFF, dark: 0x16181B)
        static let elevated = adaptive(light: 0xE3E4E1, dark: 0x1F2226)
        static let separator = adaptive(light: 0xDADBD8, dark: 0x222427)
        static let controlBorder = adaptive(light: 0x7B8087, dark: 0x6D7178)
        // Native semantic labels follow Increased Contrast automatically.
        static let primary = Color(nsColor: .labelColor)
        static let secondary = Color(nsColor: .secondaryLabelColor)
        static let tertiary = Pair.tertiary.adaptive
        /// Blue says something is running; it is not used for selection or
        /// for buttons.
        static let accent = Pair.success.adaptive
        static let accentText = adaptive(light: 0x005EC4, dark: 0x6BB5FF)
        /// The ink of the selected row and of main buttons, and what is
        /// written on it.
        static let action = adaptive(light: 0x0B0C0E, dark: 0xF2F3F1)
        static let onAction = adaptive(light: 0xF2F3F1, dark: 0x0B0C0E)
        /// The logo's tile and the chevron on it, the same in light and dark.
        static let tile = Color(nsColor: Tokens.srgb(0x08090A))
        static let running = Color(nsColor: Tokens.srgb(0x3F9BFF))
        static let success = Pair.success.adaptive
        static let warning = Pair.warning.adaptive
        static let danger = Pair.danger.adaptive
        static let selection = adaptive(light: 0xE3E4E1, dark: 0x1F2226)
        static let focus = adaptive(light: 0x0066CC, dark: 0x6BB5FF)

        /// A status token's sRGB values in light and dark, for drawing
        /// outside SwiftUI in a known appearance (the menu bar's image).
        struct Pair: Sendable {
            let light: UInt32
            let dark: UInt32

            static let success = Pair(light: 0x1263D2, dark: 0x3F9BFF)
            static let warning = Pair(light: 0x8A5900, dark: 0xF0B84E)
            static let danger = Pair(light: 0xB9281C, dark: 0xFF7A70)
            static let tertiary = Pair(light: 0x5F6369, dark: 0x8A8F96)

            var adaptive: Color { Tokens.adaptive(light: light, dark: dark) }

            func color(dark: Bool) -> NSColor { Tokens.srgb(dark ? self.dark : light) }
        }
    }

    enum Chart {
        static let cpu = adaptive(light: 0x0066CC, dark: 0x6BB5FF)
        static let memory = adaptive(light: 0x0F766E, dark: 0x4FD1C5)
        static let networkRx = adaptive(light: 0x0E7490, dark: 0x38BDF8)
        static let networkTx = Palette.warning
        static let diskRead = networkTx
        static let diskWrite = adaptive(light: 0x0369A1, dark: 0x4CC9F0)
        /// Bytes held on disk (the rig's disks, a container's writable layer
        /// and volumes): drawn beside memory, so not a teal or cyan.
        static let storage = adaptive(light: 0x6D51B7, dark: 0xB7A6F7)
    }

    /// Cache health states (RigCacheHealthState). Each state also has its
    /// own symbol, so none is told apart by colour alone.
    enum CacheHealth {
        static let warm = Palette.success
        static let idle = adaptive(light: 0x6D51B7, dark: 0xB7A6F7)
        static let empty = adaptive(light: 0x6B7585, dark: 0x9AA5B5)
        static let missed = Palette.warning
        static let failing = Palette.danger
        static let bypassed = adaptive(light: 0x0F766E, dark: 0x4FD1C5)
        static let unused = adaptive(light: 0xC3C9D1, dark: 0x4A525E)
        /// A cell's fill under its state colour.
        static let fillOpacity = 0.16
    }

    private static func adaptive(light: UInt32, dark: UInt32) -> Color {
        Color(
            nsColor: NSColor(name: nil) { appearance in
                let isDark = appearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua
                return srgb(isDark ? dark : light)
            })
    }

    private static func srgb(_ value: UInt32) -> NSColor {
        NSColor(
            srgbRed: Double((value >> 16) & 255) / 255,
            green: Double((value >> 8) & 255) / 255,
            blue: Double(value & 255) / 255, alpha: 1)
    }
}
