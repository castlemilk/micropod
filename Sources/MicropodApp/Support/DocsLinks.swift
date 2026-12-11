import AppKit
import Foundation

/// Canonical Micropod documentation & troubleshooting deep links opened from
/// the native macOS UI (Dashboard, Rig metrics, and Container Logs).
enum DocsLinks {
    static let base = "https://castlemilk.github.io/micropod/docs/"

    static let docs = URL(string: base)!
    static let troubleshooting = URL(string: "\(base)#troubleshooting")!
    static let uiTroubleshooting = URL(string: "\(base)#ui-troubleshooting")!
    static let dockerReplacement = URL(string: "\(base)#docker-replacement")!
    static let buildkit = URL(string: "\(base)#buildkit")!
    static let caches = URL(string: "\(base)#caches")!
    static let benchmarks = URL(string: "https://castlemilk.github.io/micropod/benchmarks/")!

    @MainActor
    static func open(_ url: URL) {
        NSWorkspace.shared.open(url)
    }
}
