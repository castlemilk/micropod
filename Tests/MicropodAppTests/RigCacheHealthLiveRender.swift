import AppKit
import MicropodCore
import SwiftUI
import XCTest

@testable import MicropodApp

/// Renders the cache-health views from this Mac's live rig, for review:
/// `MICROPOD_RIG_LIVE_OUT=<dir> swift test --filter RigCacheHealthLiveRender`.
/// It only reads (the engine's watch routes, `/system/df`, the API's
/// capacity, the state file and the Cuttlefish agent's cache history) and
/// writes PNGs to the given directory. Skipped without the variable.
@MainActor
final class RigCacheHealthLiveRender: XCTestCase {
    func testRenderLiveCacheHealth() async throws {
        guard let out = ProcessInfo.processInfo.environment["MICROPOD_RIG_LIVE_OUT"], !out.isEmpty else {
            throw XCTSkip("set MICROPOD_RIG_LIVE_OUT to render the live rig")
        }
        let reader = LiveRigReader()
        guard await reader.engineReachable() else { throw XCTSkip("the hvf machine's engine is not serving") }
        let store = AppStore(
            dependencies: AppDependencies(client: AppTestCLI.makeFailing()), machineClient: FakeMachineControl(),
            role: .rigMonitor, rigReader: reader)
        store.hvfMachine.applyForPreview(try RigFixture.machineStatus())
        let monitor = store.rig
        for source in [RigMonitor.Source.record, .containers, .capacity, .version, .metrics, .caches, .diskUsage] {
            await monitor.read(source)
        }
        await monitor.read(.cacheHistory)
        let now = Date()
        let report = monitor.cacheHealth(now: now)
        print(Self.describe(report))
        if let error = monitor.cacheHistory.error { print("history error: \(error)") }

        for scheme in [ColorScheme.light, .dark] {
            let suffix = scheme == .dark ? "dark" : "light"
            let page = VStack(alignment: .leading, spacing: Tokens.Spacing.xl) {
                PanelCard(title: "Cache health by workload", icon: "cache") {
                    RigCacheHealthSection(report: report, growth: monitor.cacheGrowth, now: now)
                }
                PanelCard(title: "Jobs by hour", icon: "activity") {
                    RigCacheTimelineSection(monitor: monitor, report: report, now: now)
                }
                PanelCard(title: "Cache budget", icon: "storage") {
                    RigCacheBudgetSection(budget: report.budget, now: now)
                }
                PanelCard(title: "Sealed Go build store", icon: "cache-pin") {
                    RigSealedStoreSection(sealed: report.sealed, read: true, now: now)
                }
            }
            .padding(Tokens.Spacing.xl)
            .frame(width: 1180)
            .background(Tokens.Palette.canvas)
            try render(page, scheme: scheme, to: "\(out)/rig-cache-health-\(suffix).png", width: 1180)
            try render(
                MenuBarPanelView(store: store, activateRuntimeObservation: false).frame(width: 360).padding(12)
                    .background(Tokens.Palette.canvas),
                scheme: scheme, to: "\(out)/rig-panel-\(suffix).png", width: 384)
        }
    }

    static func describe(_ report: RigCacheHealthReport) -> String {
        var lines = ["columns: \(report.columns.map(\.title).joined(separator: ", "))"]
        for group in report.groups {
            lines.append("== \(group.tier.title)")
            for row in group.rows {
                let cells = report.columns.map { kind -> String in
                    let cell = row.cell(kind)
                    return "\(cell.state.title.prefix(4)):\(cell.headline)"
                }
                lines.append(
                    "\(row.project) jobs=\(row.jobs) run=\(row.running) [\(row.sources.map(\.rawValue).joined(separator: ","))] "
                        + cells.joined(separator: " | "))
            }
        }
        lines.append("quiet: \(report.quiet.map(\.id).joined(separator: ", "))")
        for item in report.attention { lines.append("! [\(item.severity)] \(item.title) — \(item.detail)") }
        lines.append("budget next: \(report.budget.next.map(\.id))")
        return lines.joined(separator: "\n")
    }

    private func render<Content: View>(_ view: Content, scheme: ColorScheme, to path: String, width: CGFloat) throws {
        let hosting = NSHostingView(rootView: view.environment(\.colorScheme, scheme))
        hosting.frame = NSRect(x: 0, y: 0, width: width, height: 800)
        let window = NSWindow(contentRect: hosting.frame, styleMask: [.borderless], backing: .buffered, defer: false)
        window.appearance = NSAppearance(named: scheme == .dark ? .darkAqua : .aqua)
        window.contentView = hosting
        window.orderBack(nil)
        defer { window.orderOut(nil) }
        hosting.layoutSubtreeIfNeeded()
        let fitting = hosting.fittingSize
        let size = NSSize(width: width, height: max(200, fitting.height))
        hosting.frame = NSRect(origin: .zero, size: size)
        window.setContentSize(size)
        hosting.layoutSubtreeIfNeeded()
        hosting.display()
        let rep = try XCTUnwrap(hosting.bitmapImageRepForCachingDisplay(in: hosting.bounds))
        hosting.cacheDisplay(in: hosting.bounds, to: rep)
        try XCTUnwrap(rep.representation(using: .png, properties: [:])).write(to: URL(fileURLWithPath: path))
    }
}
