import AppKit
import MicropodCore
import SwiftUI
import XCTest

@testable import MicropodApp

/// Deterministic Retina (2x) SwiftUI snapshots of the core desktop views used in
/// the Micropod documentation (`DashboardView`, Rig live metrics, and
/// `ContainerLogsView` with severity filtering and troubleshooting links).
/// Writes PNGs to `/tmp/micropod-doc-shots` only — never mutates repo files.
@MainActor
final class DocsScreenshotSnapshotTests: XCTestCase {
    private static let outputDir = URL(fileURLWithPath: "/tmp/micropod-doc-shots", isDirectory: true)

    func testRenderDocumentationScreenshots() throws {
        guard ProcessInfo.processInfo.environment["MICROPOD_DOC_SHOTS"] == "1" else {
            throw XCTSkip("set MICROPOD_DOC_SHOTS=1 to regenerate documentation screenshots")
        }
        try FileManager.default.createDirectory(at: Self.outputDir, withIntermediateDirectories: true)

        try renderDashboardScreenshot()
        try renderRigMetricsScreenshot()
        try renderLogsTroubleshootingScreenshot()
    }

    // MARK: - 1. Overview Dashboard (HVF Capacity + Diagnostics + Live Resource Area Charts)

    private func renderDashboardScreenshot() throws {
        let fixture = try AppTestCLI.makeMock()
        defer { AppTestCLI.cleanUp(fixture) }
        let store = AppStore(
            dependencies: AppDependencies(client: fixture.client),
            machineClient: FakeMachineControl(),
            appleRuntimeEnabled: false,
            role: .desktop,
            rigReader: FakeRigReader())

        var machine = try RigFixture.machineStatus()
        machine.phase = "running"
        machine.readiness = "running"
        var capacity = try RigFixture.capacity()
        capacity.headroom.underPressure = false
        capacity.headroom.limitedBy = "memory"
        capacity.headroom.containers = 28
        capacity.containers.running = 3
        capacity.maxContainers = 34
        capacity.cpus = 12
        capacity.memoryBytes = 24 * 1024 * 1024 * 1024
        capacity.usage.cpuBusyCpus = 3.45
        capacity.usage.load1 = 2.84
        capacity.usage.runnable = 4
        capacity.usage.memoryUsedBytes = 7_420_000_000
        capacity.usage.memoryAvailableBytes = 16_580_000_000
        capacity.pressure.available = true
        capacity.pressure.cpu.some.avg10 = 0.3
        capacity.pressure.memory.some.avg10 = 0.0
        capacity.pressure.io.some.avg10 = 0.2
        capacity.host.memoryPressure = "normal"

        store.hvfMachine.applyForPreview(machine, defaultRuntime: "hvf", capacity: capacity)
        store.containers = [
            Micropod_V1_Container.with {
                $0.id = "api-worker"
                $0.image = "ghcr.io/acme/api:dev"
                $0.state = "running"
            },
            Micropod_V1_Container.with {
                $0.id = "postgres-16"
                $0.image = "postgres:16-alpine"
                $0.state = "running"
            },
            Micropod_V1_Container.with {
                $0.id = "redis-7"
                $0.image = "redis:7-alpine"
                $0.state = "running"
            },
        ]

        // Seed realistic rolling CPU + Memory samples for the upgraded Live Resources area charts.
        let now = Date()
        let cpuProfile: [Double] = [
            18, 22, 26, 21, 34, 48, 62, 54, 41, 38, 45, 59, 68, 72, 64, 52, 43, 39, 44, 51, 46, 36, 31, 29,
        ]
        let memGiBProfile: [Double] = [
            4.6, 4.7, 4.8, 4.9, 5.2, 5.7, 6.1, 6.4, 6.2, 6.0, 6.3, 6.8, 7.1, 7.3, 7.2, 6.9, 6.7, 6.6, 6.8, 7.0, 6.9,
            6.7, 6.5, 6.4,
        ]
        let samples: [ResourceSample] = zip(cpuProfile.indices, zip(cpuProfile, memGiBProfile)).map { idx, pair in
            let offset = Double(idx - cpuProfile.count + 1) * 15.0
            let memBytes = UInt64(pair.1 * 1024 * 1024 * 1024)
            return ResourceSample(
                timestamp: now.addingTimeInterval(offset),
                cpuPercent: pair.0,
                memoryUsedBytes: memBytes,
                memoryLimitBytes: 24 * 1024 * 1024 * 1024,
                networkRxRate: 48_000_000 + Double(idx % 5) * 12_000_000,
                networkTxRate: 24_000_000 + Double(idx % 4) * 8_000_000)
        }
        store.applyForPreview(statsHistory: samples)

        let bytes = try render(
            DashboardView(store: store).frame(width: 1120, height: 1046),
            scheme: .light,
            name: "ui-dashboard",
            size: NSSize(width: 1120, height: 1046),
            useFittingHeight: false)
        XCTAssertGreaterThan(bytes.count, 10_000)
    }

    // MARK: - 2. Rig Live Metrics (CPU, Memory, PSI, Disk Write + Active Containers)

    private func renderRigMetricsScreenshot() throws {
        let store = AppStore(
            dependencies: AppDependencies(client: AppTestCLI.makeFailing()),
            machineClient: FakeMachineControl(),
            role: .rigMonitor,
            rigReader: FakeRigReader())
        store.hvfMachine.applyForPreview(try RigFixture.machineStatus())
        let snapshot = try RigFixture.resources()
        let now = RigFixture.statsSampledAt
        store.rig.applyForPreview(
            record: try RigFixture.record(),
            containers: try RigFixture.containers(),
            capacity: try RigFixture.capacity(),
            version: try RigFixture.version(),
            metrics: try RigFixture.metrics(),
            caches: try RigFixture.caches(),
            update: try RigFixture.updateStatus(),
            diskUsage: try RigFixture.diskUsage(),
            resources: snapshot,
            sizing: RigSizingFixture.report())

        let list = try RigFixture.engineStats()
        let selectedID = list.containers.first?.id

        let page = VStack(alignment: .leading, spacing: Tokens.Spacing.lg) {
            RigTabHeader(
                monitor: store.rig,
                machine: store.hvfMachine,
                controls: store.rigControls)
            PanelCard(title: "Resources", icon: "activity") {
                RigMachineResourcesSection(snapshot: snapshot, now: now)
            }
            PanelCard(title: "Containers", icon: "container") {
                RigResourceList(
                    snapshot: snapshot,
                    now: now,
                    selection: .constant(selectedID),
                    order: .constant(RigResourceOrder()),
                    allStopped: .constant(false))
            }
        }
        .padding(Tokens.Spacing.xl)
        .frame(width: 1240, alignment: .topLeading)
        .background(Tokens.Palette.canvas)

        let bytes = try render(
            page, scheme: .light, name: "ui-rig-metrics", size: NSSize(width: 1240, height: 1080),
            useFittingHeight: true)
        XCTAssertGreaterThan(bytes.count, 10_000)
    }

    // MARK: - 3. Container Logs & Troubleshooting (Severity Pills + Error/Warning Highlights)

    private func renderLogsTroubleshootingScreenshot() throws {
        let fixture = try AppTestCLI.makeMock()
        defer { AppTestCLI.cleanUp(fixture) }
        let store = AppStore(dependencies: AppDependencies(client: fixture.client))
        let base = Date().addingTimeInterval(-42)
        let lines: [LogLine] = [
            LogLine(
                text: "2026-12-11T10:14:02Z [info]  booting api-worker (linux/arm64, kernel 7.3.5-micropod)",
                timestamp: base),
            LogLine(
                text: "2026-12-11T10:14:02Z [info]  virtio-fs mount /work ready (cache=auto, direct-io=off)",
                timestamp: base.addingTimeInterval(1)),
            LogLine(
                text: "2026-12-11T10:14:03Z [info]  depproxy cache hit: 142 Go modules served from host store",
                timestamp: base.addingTimeInterval(2)),
            LogLine(
                text: "2026-12-11T10:14:05Z [info]  postgres pool connected tcp://127.0.0.1:5432 (tls=disable)",
                timestamp: base.addingTimeInterval(4)),
            LogLine(
                text: "2026-12-11T10:14:07Z [warn]  upstream registry timeout after 3000ms; retry=1 backoff=500ms",
                timestamp: base.addingTimeInterval(6)),
            LogLine(
                text:
                    "2026-12-11T10:14:08Z [info]  worker listening on http://0.0.0.0:8080 (forwarded to localhost:8080)",
                timestamp: base.addingTimeInterval(7)),
            LogLine(
                text: "2026-12-11T10:14:14Z [warn]  level=warn cgroup memory high watermark reached (88% of 2.00 GiB)",
                timestamp: base.addingTimeInterval(13)),
            LogLine(
                text:
                    "2026-12-11T10:14:19Z [err]   level=error failed: open /opt/external/data.bin: permission denied (outside $HOME mount)",
                timestamp: base.addingTimeInterval(18)),
            LogLine(
                text: "2026-12-11T10:14:20Z [info]  hint: grant extra volume via `micropod machine volume share add`",
                timestamp: base.addingTimeInterval(19)),
            LogLine(
                text: "2026-12-11T10:14:26Z [err]   worker job #4812 exited with exit status 137 (OOMKilled)",
                timestamp: base.addingTimeInterval(25)),
            LogLine(
                text: "2026-12-11T10:14:27Z [info]  supervisor restarted worker pid=412; healthcheck /readyz 200 OK",
                timestamp: base.addingTimeInterval(26)),
        ]

        let view = ContainerLogsView(store: store, containerID: "api-worker", previewLines: lines)
            .frame(width: 1080, height: 340)
            .background(Tokens.Palette.canvas)

        let bytes = try render(
            view, scheme: .light, name: "ui-logs", size: NSSize(width: 1080, height: 340),
            useFittingHeight: false)
        XCTAssertGreaterThan(bytes.count, 10_000)
    }

    // MARK: - Retina Snapshot Renderer

    private func render<Content: View>(
        _ view: Content, scheme: ColorScheme, name: String, size: NSSize, useFittingHeight: Bool
    ) throws -> Data {
        let hosting = NSHostingView(rootView: view.environment(\.colorScheme, scheme))
        hosting.frame = NSRect(origin: .zero, size: size)
        let window = NSWindow(contentRect: hosting.frame, styleMask: [.borderless], backing: .buffered, defer: false)
        window.appearance = NSAppearance(named: scheme == .dark ? .darkAqua : .aqua)
        window.contentView = hosting
        window.orderBack(nil)
        defer { window.orderOut(nil) }
        hosting.layoutSubtreeIfNeeded()
        let fitting = hosting.fittingSize
        let finalHeight = useFittingHeight && fitting.height > 0 ? fitting.height : size.height
        let final = NSSize(width: size.width, height: finalHeight)
        hosting.frame = NSRect(origin: .zero, size: final)
        window.setContentSize(final)
        hosting.layoutSubtreeIfNeeded()
        hosting.display()

        guard
            let rep = NSBitmapImageRep(
                bitmapDataPlanes: nil,
                pixelsWide: Int(hosting.bounds.width.rounded(.up)) * 2,
                pixelsHigh: Int(hosting.bounds.height.rounded(.up)) * 2,
                bitsPerSample: 8,
                samplesPerPixel: 4,
                hasAlpha: true,
                isPlanar: false,
                colorSpaceName: .deviceRGB,
                bytesPerRow: 0,
                bitsPerPixel: 0)
        else {
            throw NSError(domain: "DocsScreenshot", code: 1)
        }
        rep.size = hosting.bounds.size
        hosting.cacheDisplay(in: hosting.bounds, to: rep)
        guard let png = rep.representation(using: .png, properties: [:]) else {
            throw NSError(domain: "DocsScreenshot", code: 2)
        }
        try png.write(to: Self.outputDir.appendingPathComponent("\(name).png"))
        return png
    }
}
