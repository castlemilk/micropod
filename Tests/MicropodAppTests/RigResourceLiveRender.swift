import AppKit
import MicropodCore
import MicropodRuntime
import SwiftUI
import XCTest

@testable import MicropodApp

/// Renders one container's detail pane from a live machine's engine, for
/// review: `MICROPOD_RIG_LIVE_OUT=<dir> MICROPOD_RIG_LIVE_CONTAINER=<name>
/// [MICROPOD_HVF_ROOT=<throwaway root>] swift test --filter RigResourceLiveRender`.
/// It only reads (the engine's stats routes and the container's inspect) and
/// writes PNGs to the given directory. Skipped without the variables.
@MainActor
final class RigResourceLiveRender: XCTestCase {
    func testRenderLiveDetailPane() async throws {
        let environment = ProcessInfo.processInfo.environment
        guard let out = environment["MICROPOD_RIG_LIVE_OUT"], !out.isEmpty,
            let name = environment["MICROPOD_RIG_LIVE_CONTAINER"], !name.isEmpty
        else { throw XCTSkip("set MICROPOD_RIG_LIVE_OUT and MICROPOD_RIG_LIVE_CONTAINER to render a live container") }
        let reader = LiveRigReader(layout: HVFMachineLayout(environment: environment))
        guard await reader.engineReachable() else { throw XCTSkip("the hvf machine's engine is not serving") }
        let list = try await reader.engineStats(RigResourceQuery.list(legacy: false, after: nil))
        let policy = list.hasMachine && list.machine.hasPressureGuard ? list.machine.pressureGuard : nil
        for window in [RigResourceWindow.tenMinutes, .hour] {
            let reply = try await reader.engineContainerStats(id: name, window.query())
            let mounts = (try? await reader.inspect(id: reply.container.id)).map { RigMountFact.parse(inspect: $0) }
            for scheme in [ColorScheme.dark, .light] {
                let pane = RigResourceDetailPane(
                    containerID: reply.container.id,
                    row: RigResourceRow.make(reply.container, machineCPUs: nil, machineMemory: nil), reader: reader,
                    guardPolicy: policy, close: {}, inspect: { _ in }, initial: reply.container,
                    initialMounts: mounts ?? [], window: window)
                let suffix = "\(scheme == .dark ? "dark" : "light")-\(window == .tenMinutes ? "10m" : "1h")"
                try render(pane.frame(width: 420), scheme: scheme, to: "\(out)/rig-detail-\(name)-\(suffix).png")
            }
        }
    }

    private func render<Content: View>(_ view: Content, scheme: ColorScheme, to path: String) throws {
        let hosting = NSHostingView(rootView: view.environment(\.colorScheme, scheme))
        hosting.frame = NSRect(x: 0, y: 0, width: 420, height: 1600)
        let window = NSWindow(contentRect: hosting.frame, styleMask: [.borderless], backing: .buffered, defer: false)
        window.appearance = NSAppearance(named: scheme == .dark ? .darkAqua : .aqua)
        window.contentView = hosting
        window.orderBack(nil)
        defer { window.orderOut(nil) }
        hosting.layoutSubtreeIfNeeded()
        hosting.display()
        let rep = try XCTUnwrap(hosting.bitmapImageRepForCachingDisplay(in: hosting.bounds))
        hosting.cacheDisplay(in: hosting.bounds, to: rep)
        try XCTUnwrap(rep.representation(using: .png, properties: [:])).write(to: URL(fileURLWithPath: path))
    }
}
