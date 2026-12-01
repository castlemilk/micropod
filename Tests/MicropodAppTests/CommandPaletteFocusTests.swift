import AppKit
import SwiftUI
import XCTest

@testable import MicropodApp

final class CommandPaletteFocusTests: XCTestCase {
    @MainActor
    func testPresentedPaletteTakesFieldEditorFocusFromUnderlyingSearch() async throws {
        var phase = "fixture"
        defer { print("CommandPaletteFocusTests finalPhase=\(phase)") }
        let fixture = try AppTestCLI.makeMock()
        defer { AppTestCLI.cleanUp(fixture) }
        let store = makeRunningStore(client: fixture.client)
        defer { store.stopPollers() }

        phase = "native-window"
        _ = NSApplication.shared
        let size = NSSize(width: 640, height: 460)
        let root = NSView(frame: NSRect(origin: .zero, size: size))
        let underlyingSearch = NSTextField(frame: NSRect(x: 20, y: 400, width: 300, height: 24))
        underlyingSearch.placeholderString = "Underlying search"
        root.addSubview(underlyingSearch)

        let window = NSWindow(
            contentRect: root.frame, styleMask: [.titled, .closable], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = root
        defer {
            store.showCommandPalette = false
            window.orderOut(nil)
            window.close()
        }

        // Command-line XCTest verifies the window-local responder handoff;
        // packaged foreground keyboard behavior is exercised separately.
        window.orderFront(nil)
        XCTAssertTrue(window.makeFirstResponder(underlyingSearch))
        phase = "underlying-editor"
        let previousEditor = try XCTUnwrap(underlyingSearch.currentEditor())
        XCTAssertTrue(window.firstResponder === previousEditor)

        phase = "palette-mount"
        store.showCommandPalette = true
        let lifecycle = PaletteLifecycle()
        let hosting = NSHostingView(
            rootView: PaletteFocusFixture(store: store, lifecycle: lifecycle))
        defer {
            window.makeFirstResponder(nil)
            hosting.removeFromSuperview()
            window.contentView = nil
        }
        hosting.sizingOptions = []
        hosting.frame = NSRect(origin: .zero, size: size)
        root.addSubview(hosting)
        hosting.layoutSubtreeIfNeeded()

        // SwiftUI mounts the palette, runs its focus task and removes it on its
        // own run-loop passes, and nothing signals when it is done, so each step
        // polls for its observable result. The bound is a failure deadline, not
        // an expected wait: focus takes about 60 ms here, but 0.6-0.9 s on a
        // loaded hosted runner, where the 800 ms bound this replaced failed.
        let settle: Duration = .seconds(10)

        func observed() -> String {
            let fields = editableTextFields(in: hosting)
            let responder = window.firstResponder.map { String(describing: type(of: $0)) } ?? "nil"
            return "palette appeared \(lifecycle.appeared), disappeared \(lifecycle.disappeared); "
                + "\(fields.count) editable field(s), palette editing \(fields.first?.currentEditor() != nil); "
                + "first responder \(responder); underlying search editing \(underlyingSearch.currentEditor() != nil)"
        }

        func dismissPalette() async throws {
            window.makeFirstResponder(underlyingSearch)
            store.showCommandPalette = false
            hosting.layoutSubtreeIfNeeded()
            // Retain the window and host until SwiftUI acknowledges removal.
            try await waitUntil(timeout: settle) {
                lifecycle.disappeared && self.editableTextFields(in: hosting).isEmpty
            }
        }

        do {
            // The native search field must become first responder after insertion;
            // an immediate SwiftUI onAppear focus request can leave focus underneath.
            phase = "focus-poll"
            try await waitUntil(timeout: settle) {
                guard let search = self.editableTextFields(in: hosting).first,
                    let editor = search.currentEditor()
                else { return false }
                return window.firstResponder === editor && underlyingSearch.currentEditor() == nil
            }

            phase = "focus-assertions"
            let fields = editableTextFields(in: hosting)
            XCTAssertEqual(fields.count, 1, "The palette has one editable search field")
            let paletteSearch = try XCTUnwrap(fields.first)
            let paletteEditor = try XCTUnwrap(paletteSearch.currentEditor())
            XCTAssertTrue(window.firstResponder === paletteEditor, "Typing must go to the palette's field editor")
            XCTAssertNil(underlyingSearch.currentEditor(), "The previous page search must relinquish editing")
            phase = "palette-dismiss"
            try await dismissPalette()
            phase = "complete"
        } catch {
            // Recorded here rather than rethrown: XCTest names a thrown error by
            // the last Swift error thrown on this thread, and the palette's
            // teardown throws (and swallows) SwiftUI's own gesture
            // `InvalidTransition { phase: idle targetPhase: failed(deinit) }`,
            // which then hides this one.
            let failurePhase = phase
            let state = observed()
            try? await dismissPalette()
            phase = failurePhase
            XCTFail("\(failurePhase): \(error.localizedDescription) (\(state))")
        }
    }

    @MainActor
    private func editableTextFields(in view: NSView) -> [NSTextField] {
        var fields: [NSTextField] = []
        if let field = view as? NSTextField, field.isEditable { fields.append(field) }
        for child in view.subviews { fields.append(contentsOf: editableTextFields(in: child)) }
        return fields
    }
}

@MainActor
private final class PaletteLifecycle {
    var appeared = false
    var disappeared = false
}

private struct PaletteFocusFixture: View {
    @Bindable var store: AppStore
    let lifecycle: PaletteLifecycle

    var body: some View {
        if store.showCommandPalette {
            CommandPaletteView(store: store)
                .environment(\.locale, Locale(identifier: "en"))
                .onAppear { lifecycle.appeared = true }
                .onDisappear { lifecycle.disappeared = true }
        }
    }
}
