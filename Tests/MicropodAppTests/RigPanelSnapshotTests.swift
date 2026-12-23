import AppKit
import MicropodCore
import SwiftUI
import XCTest

@testable import MicropodApp

/// Layout bounds, icon drawing, and live-series loading for the rig panel and
/// Rig tab, backed by the scrubbed live route fixtures.
@MainActor
final class RigPanelSnapshotTests: XCTestCase {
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

    private func labelledResources(_ labels: [String: String]) throws -> RigResourceSnapshot {
        var snapshot = try RigFixture.resources()
        for index in snapshot.containers.indices {
            snapshot.containers[index].labels.merge(labels) { _, new in new }
        }
        return snapshot
    }

    /// The tray panel keeps its fixed width and bounded height across healthy,
    /// linked, older-engine, unhealthy, and stopped states.
    func testRigPanelSizeBoundsAcrossStates() throws {
        let populated = try rigStore()
        try populate(populated)
        XCTAssertTrue(populated.showsRigPanel)
        let populatedSize = fittingSize(MenuBarPanelView(store: populated, activateRuntimeObservation: false))
        XCTAssertLessThanOrEqual(populatedSize.width, 360.5)
        XCTAssertGreaterThanOrEqual(populatedSize.width, 359.5)
        XCTAssertLessThanOrEqual(populatedSize.height, 440, "at rest: \(populatedSize)")
        for section in [PanelSection.machine, .caches, .activity] {
            let open = fittingSize(
                MenuBarPanelView(store: populated, activateRuntimeObservation: false)
                    .environment(\.panelPreview, PanelPreview(section: section, showsAll: true)))
            XCTAssertEqual(open.width, 360, accuracy: 0.5, "\(section)")
            XCTAssertLessThanOrEqual(open.height, 860, "MenuBarExtra needs a bounded height: \(section) \(open)")
        }
        // Pointing at a row changes what it shows, never the panel's size.
        let row = try XCTUnwrap(populated.rig.resources.value?.containers.first?.id)
        let hovered = fittingSize(
            MenuBarPanelView(store: populated, activateRuntimeObservation: false)
                .environment(\.panelPreview, PanelPreview(hovered: row)))
        XCTAssertEqual(hovered.height, populatedSize.height, accuracy: 0.5)

        let linked = try rigStore()
        try populate(
            linked,
            labelled: [
                RigSourceLink.urlLabel: "https://github.com/acme/api/actions/runs/7/job/42",
                RigSourceLink.titleLabel: "api test 42",
            ])
        let linkedSize = fittingSize(MenuBarPanelView(store: linked, activateRuntimeObservation: false))
        XCTAssertLessThanOrEqual(linkedSize.height, 760)
        let linkedTitles = (linked.rig.resources.value?.containers ?? []).compactMap {
            RigSourceLink(labels: $0.labels)?.title
        }
        XCTAssertTrue(linkedTitles.contains("api test 42"))

        let older = try rigStore()
        try populate(older, resources: false)
        XCTAssertLessThanOrEqual(
            fittingSize(MenuBarPanelView(store: older, activateRuntimeObservation: false)).height, 760)
        XCTAssertNil(older.rig.resources.value)

        let unhealthy = try rigStore()
        try populate(unhealthy, containersError: "no answer within 4 s")
        XCTAssertLessThanOrEqual(
            fittingSize(MenuBarPanelView(store: unhealthy, activateRuntimeObservation: false)).height, 760)
        XCTAssertEqual(unhealthy.rig.health(machine: unhealthy.hvfMachine).indicator, .unhealthy)

        let stoppedMachine = Micropod_V1_HVFMachineStatus.with {
            $0.installed = true
            $0.phase = "stopped"
            $0.readiness = "stopped"
            $0.stoppedOnRequest = true
        }
        let stopped = try rigStore(machine: stoppedMachine)
        stopped.rig.applyForPreview(record: try RigFixture.record())
        XCTAssertLessThanOrEqual(
            fittingSize(MenuBarPanelView(store: stopped, activateRuntimeObservation: false)).height, 760)
        XCTAssertEqual(stopped.rig.health(machine: stopped.hvfMachine).indicator, .stopped)
    }

    /// The Rig tab's resource cards with 60 containers in 20 jobs keep a
    /// bounded height (the list scrolls inside the card).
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
        let size = fittingSize(page, proposal: NSSize(width: 1180, height: 1400))
        XCTAssertLessThan(size.height, 1300, "the list scrolls inside its card: \(size)")
    }

    /// The detail pane reads its container's series while shown.
    func testDetailPaneReadsSeriesWhenShown() async throws {
        let reader = FakeRigReader()
        let list = try RigFixture.engineStats()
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
        try await waitUntil {
            reader.calls.contains("engineContainerStats \(list.containers[0].id)")
        }
    }

    func testRigLabelShowsStateAndCount() throws {
        let store = try rigStore()
        try populate(store)
        let size = fittingSize(MenuBarLabel(store: store, activateRuntimeObservation: false).padding(8))
        XCTAssertLessThanOrEqual(size.width, 120)
        XCTAssertEqual(store.rig.runningCount(machine: store.hvfMachine), 8)
    }

    /// The status item keeps only the label's image and text, so the state
    /// is drawn into the image, in the mark's chevron: each state looks
    /// different there on a dark and a light bar, none blank, and nothing
    /// is drawn beside the mark.
    func testRigIconDrawsEachStateIntoTheMark() throws {
        let sign = MenuBarImages.signRect(badge: nil)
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
                let xs = Int(sign.minX * 2)..<Int(sign.maxX * 2)
                let ys = Int(sign.minY * 2)..<Int(sign.maxY * 2)
                let pixels = xs.flatMap { x in
                    ys.flatMap { y -> [UInt8] in
                        guard let c = bitmap.colorAt(x: x, y: y)?.usingColorSpace(.sRGB) else { return [0, 0, 0, 0] }
                        return [c.redComponent, c.greenComponent, c.blueComponent, c.alphaComponent].map {
                            UInt8(($0 * 255).rounded())
                        }
                    }
                }
                let inked = stride(from: 3, to: pixels.count, by: 4).count { pixels[$0] > 50 }
                XCTAssertGreaterThan(inked, 16, "\(indicator) sign drawn")
                XCTAssertFalse(
                    seen.contains(Data(pixels)), "\(indicator) looks like another state on \(appearance.rawValue)")
                seen.append(Data(pixels))
            }
        }
    }

    func testEngineResourcesCardFitsInBounds() throws {
        let store = try rigStore()
        store.rig.applyForPreview(sizing: RigSizingFixture.report())
        let size = fittingSize(
            RigTabEngineResources(monitor: store.rig, controls: store.rigControls, machine: store.hvfMachine)
                .frame(width: 900),
            proposal: NSSize(width: 900, height: 520))
        XCTAssertLessThanOrEqual(size.height, 520)
    }

    private func fittingSize<Content: View>(
        _ view: Content, proposal: NSSize = NSSize(width: 360, height: 640)
    ) -> NSSize {
        let hosting = NSHostingView(rootView: view.environment(\.colorScheme, .light))
        hosting.frame = NSRect(origin: .zero, size: proposal)
        hosting.layoutSubtreeIfNeeded()
        return hosting.fittingSize
    }
}
