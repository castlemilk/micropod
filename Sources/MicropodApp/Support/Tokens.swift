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

    enum Radius {
        static let sm: CGFloat = 6
        static let md: CGFloat = 8
        static let lg: CGFloat = 12
        static let popover: CGFloat = 12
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
        static let canvas = adaptive(light: 0xF4F5F7, dark: 0x121417)
        static let sidebar = adaptive(light: 0xEBEEF2, dark: 0x171A1E)
        static let surface = adaptive(light: 0xFFFFFF, dark: 0x1C2026)
        static let elevated = adaptive(light: 0xF8F9FB, dark: 0x242A32)
        static let separator = adaptive(light: 0xD5DAE1, dark: 0x303844)
        static let controlBorder = adaptive(light: 0x94A0B0, dark: 0x596577)
        // Native semantic labels follow Increased Contrast automatically.
        static let primary = Color(nsColor: .labelColor)
        static let secondary = Color(nsColor: .secondaryLabelColor)
        static let tertiary = Pair.tertiary.adaptive
        static let accent = adaptive(light: 0x0066CC, dark: 0x2E90FA)
        static let accentText = adaptive(light: 0x005EC4, dark: 0x6BB5FF)
        static let action = Color(red: 0, green: 102.0 / 255, blue: 204.0 / 255)
        static let success = Pair.success.adaptive
        static let warning = Pair.warning.adaptive
        static let danger = Pair.danger.adaptive
        static let selection = adaptive(light: 0xE3EFFD, dark: 0x16314D)
        static let focus = adaptive(light: 0x0066CC, dark: 0x6BB5FF)

        /// A status token's sRGB values in light and dark, for drawing
        /// outside SwiftUI in a known appearance (the menu bar's image).
        struct Pair: Sendable {
            let light: UInt32
            let dark: UInt32

            static let success = Pair(light: 0x16794B, dark: 0x52D18E)
            static let warning = Pair(light: 0x9A5B00, dark: 0xF0B44C)
            static let danger = Pair(light: 0xC22D37, dark: 0xFF7A80)
            static let tertiary = Pair(light: 0x5B6675, dark: 0x8F9BAA)

            var adaptive: Color { Tokens.adaptive(light: light, dark: dark) }

            func color(dark: Bool) -> NSColor { Tokens.srgb(dark ? self.dark : light) }
        }
    }

    enum Chart {
        static let cpu = adaptive(light: 0x0066CC, dark: 0x6BB5FF)
        static let memory = adaptive(light: 0x0F766E, dark: 0x4FD1C5)
        static let networkRx = adaptive(light: 0x0E7490, dark: 0x38BDF8)
        static let networkTx = adaptive(light: 0x9A5B00, dark: 0xF0B44C)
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
        static let bypassed = adaptive(light: 0x0066CC, dark: 0x6BB5FF)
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
