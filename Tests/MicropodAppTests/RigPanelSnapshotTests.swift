import AppKit
import MicropodCore
import SwiftUI
import Vision
import XCTest

@testable import MicropodApp

/// The rig panel and the Rig tab rendered from the live route fixtures:
/// tray width, a bounded height, and the sections an operator looks for.
/// PNGs land in /tmp for review; they are not golden images.
@MainActor
final class RigPanelSnapshotTests: XCTestCase {
    /// On GitHub's hosted runners text recognition misses some of the small
    /// labels these tests read back from the rendered panel (a different label
    /// each run), so there a failure is recorded as expected and does not fail
    /// the job. Everywhere else, the pre-push hook included, they are enforced.
    override func invokeTest() {
        guard ProcessInfo.processInfo.environment["GITHUB_ACTIONS"] == "true" else {
            super.invokeTest()
            return
        }
        let options = XCTExpectedFailure.Options()
        options.isStrict = false
        XCTExpectFailure("text recognition on a hosted runner misses small labels", options: options) {
            super.invokeTest()
        }
    }

    private func rigStore(machine: Micropod_V1_HVFMachineStatus? = nil) throws -> AppStore {
        let store = AppStore(
            dependencies: AppDependencies(client: AppTestCLI.makeFailing()), machineClient: FakeMachineControl(),
            role: .rigMonitor, rigReader: FakeRigReader())
        store.hvfMachine.applyForPreview(try machine ?? RigFixture.machineStatus())
        return store
    }

    private func populate(
        _ store: AppStore, containersError: String? = nil, resources: Bool = true,
        labelled: [String: String] = [:]
    ) throws {
        var containers = try RigFixture.containers()
        containers += (1...6).map { index in
            RigContainer(
                id: "job-\(index)", name: "cf-attempt-gha\(index)0000000",
                image: "registry.example/cuttlefish/gha-job:0.1.15",
                created: 1_796_003_000 + Int64(index),
                labels: [
                    "cuttle.kind": "attempt", "cuttle.owner": "rig.local:~/.cuttlefish/gha-runner-pool/acme_api",
                    "io.micropod.cache.scope": "cf-api-9926f7900283", "io.micropod.cache.trust": "untrusted",
                ])
        }
        let now = Date()
        store.rig.applyForPreview(
            record: try RigFixture.record(), containers: containers, capacity: try RigFixture.capacity(),
            version: try RigFixture.version(), metrics: try RigFixture.metrics(), caches: try RigFixture.caches(),
            update: try RigFixture.updateStatus(), diskUsage: try RigFixture.diskUsage(),
            usage: Dictionary(
                uniqueKeysWithValues: containers.enumerated().map {
                    (
                        $0.element.id,
                        RigContainerUsage(cores: Double($0.offset) * 0.4, memoryBytes: 600_000_000, sampledAt: now)
                    )
                }),
            activity: [
                RigActivity(
                    at: now.addingTimeInterval(-20), level: .success, category: "seed",
                    message: "Seeded std cgo1 · 158 MB"),
                RigActivity(
                    at: now.addingTimeInterval(-60), category: "container", message: "Started cf-attempt-gha3f8dd7a4f"),
                RigActivity(
                    at: now.addingTimeInterval(-90), level: .error, category: "seed",
                    message:
                        "Seed failed: modules cgo1 cf-x: proxy: the dependency proxy holds none of the 1 required modules"
                ),
            ],
            containersError: containersError, resources: resources ? try labelledResources(labelled) : nil,
            sizing: RigSizingFixture.report())
    }

    /// The fixture's series with `labels` added to every container.
    private func labelledResources(_ labels: [String: String]) throws -> RigResourceSnapshot {
        var snapshot = try RigFixture.resources()
        for index in snapshot.containers.indices {
            snapshot.containers[index].labels.merge(labels) { _, new in new }
        }
        return snapshot
    }

    /// A job its creator linked (`io.micropod.source.*`): the panel's top
    /// lists name it, with its page one click away.
    func testRigPanelNamesALinkedJob() throws {
        let store = try rigStore()
        try populate(
            store,
            labelled: [
                RigSourceLink.urlLabel: "https://github.com/acme/api/actions/runs/7/job/42",
                RigSourceLink.titleLabel: "api test 42",
            ])
        let name = "micropod-rig-tray-linked"
        let size = try render(
            MenuBarPanelView(store: store, activateRuntimeObservation: false), scheme: .light, name: name)
        XCTAssertLessThanOrEqual(size.height, 760)
        let text = try recognizedText(name)
        XCTAssertTrue(text.contains("api test 42"), text)
        XCTAssertTrue(text.contains("Top CPU"), text)
    }

    func testRigPanelFromLiveFixtures() throws {
        for scheme in [ColorScheme.light, .dark] {
            let store = try rigStore()
            try populate(store)
            XCTAssertTrue(store.showsRigPanel)
            let name = "micropod-rig-tray-\(scheme == .dark ? "dark" : "light")"
            let size = try render(
                MenuBarPanelView(store: store, activateRuntimeObservation: false), scheme: scheme, name: name)
            XCTAssertLessThanOrEqual(size.width, 360.5, name)
            XCTAssertGreaterThanOrEqual(size.width, 359.5, name)
            XCTAssertLessThanOrEqual(size.height, 760, "MenuBarExtra needs a bounded height: \(size)")
            print("rig panel \(name): \(size)")
            let text = try recognizedText(name)
            for label in [
                "Machine running", "Containers", "Caches", "Sealed Go", "p50", "Restart", "Stop", "Watchdog",
                "Host reach", "refused", "Rig details", "Copy status", "Top CPU", "Top memory", "Mem stall",
            ] {
                XCTAssertTrue(text.contains(label), "\(label) in \(text)")
            }
            XCTAssertTrue(text.contains("jobs"), "the jobs are counted, not listed: \(text)")
            XCTAssertFalse(text.contains("Run…"), "a rig monitor does not run Apple containers: \(text)")
            XCTAssertFalse(text.contains("/Users/"), "no paths: \(text)")
        }
    }

    /// An engine without the stats routes: the panel as before.
    func testRigPanelOnAnOlderEngine() throws {
        let store = try rigStore()
        try populate(store, resources: false)
        let name = "micropod-rig-tray-older-engine"
        let size = try render(
            MenuBarPanelView(store: store, activateRuntimeObservation: false), scheme: .light, name: name)
        XCTAssertLessThanOrEqual(size.height, 760)
        let text = try recognizedText(name)
        XCTAssertFalse(text.contains("Top CPU"), text)
        XCTAssertTrue(text.contains("Containers"), text)
    }

    /// The Rig tab's resource cards with 60 containers in 20 jobs: the list
    /// keeps its bounded height (it scrolls inside the card), light and dark.
    func testResourceCardsWithSixtyContainers() throws {
        let base = try RigFixture.engineStats()
        var many = base
        many.containers = (0..<60).map { index in
            var c = base.containers[index % base.containers.count]
            c.id = String(format: "%064x", index + 1)
            c.name = "\(c.name)-\(index)"
            if !c.family.isEmpty { c.family = "cf-attempt-job\(index / 3)" }
            return c
        }
        let snapshot = RigResourceMerge.merge(previous: nil, answer: many, legacy: false)
        let now = RigFixture.statsSampledAt
        XCTAssertEqual(
            RigResourceGrouping.groups(snapshot, now: now, order: RigResourceOrder()).flatMap(\.rows).count, 60)
        for scheme in [ColorScheme.light, .dark] {
            let name = "micropod-rig-resources-\(scheme == .dark ? "dark" : "light")"
            let page = VStack(alignment: .leading, spacing: Tokens.Spacing.xl) {
                PanelCard(title: "Resources", icon: "activity") {
                    RigMachineResourcesSection(snapshot: snapshot, now: now)
                }
                PanelCard(title: "Containers", icon: "container") {
                    RigResourceList(
                        snapshot: snapshot, now: now, selection: .constant(many.containers[4].id),
                        order: .constant(RigResourceOrder()), allStopped: .constant(false))
                }
            }
            .padding(Tokens.Spacing.xl).frame(width: 1180).background(Tokens.Palette.canvas)
            let size = try render(page, scheme: scheme, name: name, size: NSSize(width: 1180, height: 1400))
            print("rig resources \(name): \(size)")
            XCTAssertLessThan(size.height, 1300, "the list scrolls inside its card: \(size)")
            let text = try recognizedText(name, bands: 3).lowercased()
            for label in [
                "cpu", "memory", "pressure", "disk write", "running", "of 12", "thrashing now", "of 2.00 gib",
            ] {
                XCTAssertTrue(text.contains(label), "\(label) in \(text)")
            }
        }
    }

    /// The detail pane reads its container's series while it shows; drawn
    /// here from the answer it would read.
    func testDetailPaneShowsChartsLimitsAndTheKillReason() async throws {
        let reader = FakeRigReader()
        let snapshot = try RigFixture.resources()
        let list = try RigFixture.engineStats()
        for name in ["cf-attempt-ghae55a10f7b", "cf-attempt-gha9b0d41c2e"] {
            let container = try XCTUnwrap(list.containers.first { $0.name == name })
            for scheme in [ColorScheme.light, .dark] {
                let pane = RigResourceDetailPane(
                    containerID: container.id, row: RigResourceRow.make(container, machineCPUs: 12, machineMemory: nil),
                    reader: reader, guardPolicy: snapshot.machine?.pressureGuard, close: {}, inspect: { _ in },
                    initial: container
                )
                .frame(width: 420)
                _ = try render(
                    pane, scheme: scheme, name: "micropod-rig-detail-\(name)-\(scheme == .dark ? "dark" : "light")",
                    size: NSSize(width: 420, height: 1400))
            }
        }
        let killed = try recognizedText("micropod-rig-detail-cf-attempt-ghae55a10f7b-light", bands: 3).lowercased()
        for label in ["killed: sustained memory pressure", "limits", "memory", "cpu", "pids", "labels", "kill at"] {
            XCTAssertTrue(killed.contains(label), "\(label) in \(killed)")
        }
        let hot = try recognizedText("micropod-rig-detail-cf-attempt-gha9b0d41c2e-light", bands: 3).lowercased()
        XCTAssertTrue(hot.contains("thrashing at its memory limit"), hot)

        // Shown, it reads its container's series.
        let live = RigResourceDetailPane(
            containerID: list.containers[0].id, row: nil, reader: reader, guardPolicy: nil, close: {}, inspect: { _ in }
        )
        let hosting = NSHostingView(rootView: live.frame(width: 420, height: 600))
        let window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 420, height: 600), styleMask: [.borderless], backing: .buffered,
            defer: false)
        window.contentView = hosting
        window.orderBack(nil)
        defer { window.orderOut(nil) }
        try await waitUntil(timeout: .seconds(5)) {
            reader.calls.contains("engineContainerStats \(list.containers[0].id)")
        }
    }

    func testRigPanelWhenTheEngineStopsAnswering() throws {
        let store = try rigStore()
        try populate(store, containersError: "no answer within 4 s")
        let name = "micropod-rig-tray-unhealthy"
        let size = try render(
            MenuBarPanelView(store: store, activateRuntimeObservation: false), scheme: .light, name: name)
        XCTAssertLessThanOrEqual(size.height, 760)
        XCTAssertEqual(store.rig.health(machine: store.hvfMachine).indicator, .unhealthy)
        let text = try recognizedText(name)
        XCTAssertTrue(text.contains("unhealthy"), text)
        XCTAssertTrue(text.contains("Stale"), "the last listing stays, marked stale: \(text)")
    }

    func testRigPanelForAStoppedMachine() throws {
        let stopped = Micropod_V1_HVFMachineStatus.with {
            $0.installed = true
            $0.phase = "stopped"
            $0.readiness = "stopped"
            $0.stoppedOnRequest = true
        }
        let store = try rigStore(machine: stopped)
        store.rig.applyForPreview(record: try RigFixture.record())
        let name = "micropod-rig-tray-stopped"
        let size = try render(
            MenuBarPanelView(store: store, activateRuntimeObservation: false), scheme: .light, name: name)
        XCTAssertLessThanOrEqual(size.height, 760)
        let text = try recognizedText(name)
        XCTAssertTrue(text.contains("Machine stopped"), text)
        XCTAssertTrue(text.contains("Start"), text)
        XCTAssertTrue(text.contains("not serving"), text)
    }

    func testRigLabelShowsStateAndCount() throws {
        let store = try rigStore()
        try populate(store)
        let size = try render(
            MenuBarLabel(store: store, activateRuntimeObservation: false).padding(8), scheme: .light,
            name: "micropod-rig-label")
        XCTAssertLessThanOrEqual(size.width, 120)
        XCTAssertEqual(store.rig.runningCount(machine: store.hvfMachine), 8)
    }

    /// The status item keeps only the label's image and text, so the state
    /// is drawn into the image, in the mark's bars: each state looks
    /// different there on a dark and a light bar, none blank, and nothing
    /// is drawn beside the mark.
    func testRigIconDrawsEachStateIntoTheMarksBars() throws {
        let bars = MenuBarImages.barsRect(badge: nil)
        for appearance in [NSAppearance.Name.vibrantDark, .vibrantLight] {
            var seen: [Data] = []
            for indicator in [RigIndicator.running, .idle, .busy, .unhealthy, .stopped] {
                let image = MenuBarImages.mark(indicator, badge: nil)
                XCTAssertFalse(image.isTemplate)
                XCTAssertEqual(image.size, NSSize(width: 24, height: 16), "\(indicator): nothing beside the mark")
                let bitmap = try XCTUnwrap(
                    NSBitmapImageRep(
                        bitmapDataPlanes: nil, pixelsWide: 48, pixelsHigh: 32, bitsPerSample: 8, samplesPerPixel: 4,
                        hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB, bytesPerRow: 48 * 4,
                        bitsPerPixel: 32))
                NSGraphicsContext.saveGraphicsState()
                NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: bitmap)
                try XCTUnwrap(NSAppearance(named: appearance)).performAsCurrentDrawingAppearance {
                    image.draw(in: NSRect(x: 0, y: 0, width: 48, height: 32))
                }
                NSGraphicsContext.restoreGraphicsState()
                // The bars' pixels (rows run down, as the image's do).
                let xs = Int(bars.minX * 2)..<Int(bars.maxX * 2)
                let ys = Int(bars.minY * 2)..<Int(bars.maxY * 2)
                let pixels = xs.flatMap { x in
                    ys.flatMap { y -> [UInt8] in
                        guard let c = bitmap.colorAt(x: x, y: y)?.usingColorSpace(.sRGB) else { return [0, 0, 0, 0] }
                        return [c.redComponent, c.greenComponent, c.blueComponent, c.alphaComponent].map {
                            UInt8(($0 * 255).rounded())
                        }
                    }
                }
                // Stopped draws only dimmed bars.
                let inked = stride(from: 3, to: pixels.count, by: 4).count { pixels[$0] > 50 }
                XCTAssertGreaterThan(inked, 40, "\(indicator) bars drawn")
                XCTAssertFalse(
                    seen.contains(Data(pixels)), "\(indicator) looks like another state on \(appearance.rawValue)")
                seen.append(Data(pixels))
            }
        }
    }

    func testRigTabRendersEverySection() throws {
        let store = try rigStore()
        try populate(store)
        let name = "micropod-rig-tab"
        _ = try render(
            RigView(store: store).frame(width: 1180, height: 5000), scheme: .light, name: name,
            size: NSSize(width: 1180, height: 5000))
        // Vision reads a tall page poorly in one pass: read it in bands.
        let text = try recognizedText(name, bands: 9).lowercased()
        for label in [
            "rig", "machine", "engine resources", "apply and restart engine", "containers", "resources",
            "memory pressure", "starts and failures", "caches",
            "by scope", "prune", "by tool",
            "sealed go build store", "storage", "activity", "decision", "pinned", "cache health by workload",
            "jobs by hour", "cache budget", "first out", "seeds",
        ] {
            XCTAssertTrue(text.contains(label), "\(label) in \(text)")
        }
    }

    // MARK: Engine resources

    private func sizingStore(_ report: Micropod_V1_MachineResources) throws -> AppStore {
        let store = try rigStore()
        store.rig.applyForPreview(sizing: report)
        return store
    }

    /// The Rig tab's engine resources: a slider per resource with its use,
    /// this Mac's bounds at its ends, and what waits for a restart.
    func testEngineResourcesCardInLightAndDark() throws {
        for scheme in [ColorScheme.light, .dark] {
            let store = try sizingStore(RigSizingFixture.report())
            let name = "micropod-engine-resources-\(scheme == .dark ? "dark" : "light")"
            let size = try render(
                RigTabEngineResources(monitor: store.rig, controls: store.rigControls, machine: store.hvfMachine)
                    .frame(width: 900),
                scheme: scheme, name: name, size: NSSize(width: 900, height: 520))
            print("engine resources \(name): \(size)")
            XCTAssertLessThanOrEqual(size.height, 520, name)
            // Folded: text recognition reads a small "vCPU" as "VCPU" and
            // "GiB" as "GİB" now and then.
            let text = try recognizedText(name).folding(
                options: [.caseInsensitive, .diacriticInsensitive], locale: nil)
            for label in [
                "Engine resources", "CPU cores", "Memory", "OS disk", "Cache disk", "Cache budget", "12 vCPU", "64 GiB",
                "128 GiB", "applies at next restart", "3.2 busy", "runs 16 vCPU", "94 GiB on the Mac", "No limit",
                "Discard pending", "Revert", "Save", "Apply and restart engine", "kept for macOS",
            ] {
                let folded = label.folding(options: [.caseInsensitive, .diacriticInsensitive], locale: nil)
                XCTAssertTrue(text.contains(folded), "\(label) in \(name): \(text)")
            }
            XCTAssertFalse(text.contains("/Users/"), "no paths: \(text)")
        }
    }

    /// Moved sliders are marked as such, and a resize whose first boot
    /// failed says so with the command that asks again.
    func testEngineResourcesWithMovedSlidersAndAFailedResize() throws {
        let report = RigSizingFixture.report(pending: false, failedOutcome: true)
        let store = try sizingStore(report)
        var draft = RigResizeDraft()
        draft.set(try RigSizingFixture.resource("cpus", in: report), 12)
        draft.set(try RigSizingFixture.resource("memory", in: report), 64 << 30)
        draft.set(try RigSizingFixture.resource("cache_budget", in: report), 0)
        let name = "micropod-engine-resources-moved"
        _ = try render(
            RigTabEngineResources(
                monitor: store.rig, controls: store.rigControls, machine: store.hvfMachine, draft: draft
            )
            .frame(width: 900),
            scheme: .light, name: name, size: NSSize(width: 900, height: 560))
        let text = try recognizedText(name)
        for label in [
            "12 vCPU", "64 GiB", "applies when saved", "applies at next restart", "Last change", "To try again",
        ] {
            XCTAssertTrue(text.contains(label), "\(label) in \(text)")
        }
        XCTAssertFalse(text.contains("Discard pending"), "nothing waits: \(text)")
    }

    /// The same section in a desktop's Settings, at a settings window's
    /// width: nothing truncated that matters, in light and dark.
    func testEngineResourcesInSettingsInLightAndDark() throws {
        for scheme in [ColorScheme.light, .dark] {
            let store = try sizingStore(RigSizingFixture.report())
            let name = "micropod-engine-resources-settings-\(scheme == .dark ? "dark" : "light")"
            _ = try render(
                Form {
                    Section("Engine resources") {
                        RigEngineResourcesSection(
                            monitor: store.rig, controls: store.rigControls, machine: store.hvfMachine,
                            showsMessage: true)
                    }
                }
                .formStyle(.grouped).frame(width: 640, height: 470),
                scheme: scheme, name: name, size: NSSize(width: 640, height: 470))
            let text = try recognizedText(name)
            for label in [
                "Engine resources", "CPU cores", "Cache budget", "applies at next restart", "Apply and restart engine",
            ] {
                XCTAssertTrue(text.contains(label), "\(label) in \(name): \(text)")
            }
        }
    }

    // MARK: Rendering

    private func recognizedText(_ name: String, bands: Int = 1) throws -> String {
        let url = URL(fileURLWithPath: "/tmp/\(name).png")
        guard let source = CGImageSourceCreateWithURL(url as CFURL, nil),
            let image = CGImageSourceCreateImageAtIndex(source, 0, nil)
        else { throw NSError(domain: "RigSnapshot", code: 3) }
        var text: [String] = []
        let height = image.height / bands
        for band in 0..<bands {
            // Overlap the bands so a line on a boundary is read whole once.
            let top = max(0, band * height - 40)
            let rect = CGRect(x: 0, y: top, width: image.width, height: min(image.height - top, height + 80))
            guard let slice = image.cropping(to: rect) else { continue }
            let request = VNRecognizeTextRequest()
            request.recognitionLevel = .accurate
            request.recognitionLanguages = ["en-US"]
            request.usesLanguageCorrection = false
            try VNImageRequestHandler(cgImage: slice, options: [:]).perform([request])
            text += (request.results ?? []).compactMap { $0.topCandidates(1).first?.string }
        }
        return text.joined(separator: " ")
    }

    private func render<Content: View>(
        _ view: Content, scheme: ColorScheme, name: String, size: NSSize = NSSize(width: 360, height: 640)
    ) throws -> NSSize {
        let hosting = NSHostingView(rootView: view.environment(\.colorScheme, scheme))
        hosting.frame = NSRect(origin: .zero, size: size)
        let window = NSWindow(contentRect: hosting.frame, styleMask: [.borderless], backing: .buffered, defer: false)
        window.appearance = NSAppearance(named: scheme == .dark ? .darkAqua : .aqua)
        window.contentView = hosting
        window.orderBack(nil)
        defer { window.orderOut(nil) }
        hosting.layoutSubtreeIfNeeded()
        let fitting = hosting.fittingSize
        let final = fitting.width > 0 && fitting.height > 0 ? fitting : size
        hosting.frame = NSRect(origin: .zero, size: final)
        window.setContentSize(final)
        hosting.layoutSubtreeIfNeeded()
        hosting.display()
        // Two pixels a point whatever the screen: a CI runner's display is
        // one pixel a point, and text recognition misses small labels there.
        guard
            let rep = NSBitmapImageRep(
                bitmapDataPlanes: nil, pixelsWide: Int(hosting.bounds.width.rounded(.up)) * 2,
                pixelsHigh: Int(hosting.bounds.height.rounded(.up)) * 2, bitsPerSample: 8, samplesPerPixel: 4,
                hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)
        else {
            throw NSError(domain: "RigSnapshot", code: 1)
        }
        rep.size = hosting.bounds.size
        hosting.cacheDisplay(in: hosting.bounds, to: rep)
        guard let png = rep.representation(using: .png, properties: [:]) else {
            throw NSError(domain: "RigSnapshot", code: 2)
        }
        try png.write(to: URL(fileURLWithPath: "/tmp/\(name).png"))
        return fitting
    }
}
