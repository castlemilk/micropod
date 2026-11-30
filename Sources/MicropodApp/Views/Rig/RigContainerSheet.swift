import AppKit
import MicropodCore
import SwiftUI

/// One container's recent logs and its inspect document, read once from the
/// engine (no follow). Environment values are hidden in the inspect view.
struct RigContainerSheet: View {
    enum Pane: String, CaseIterable, Identifiable {
        case logs = "Logs"
        case inspect = "Inspect"
        var id: String { rawValue }
    }

    let row: RigContainerRow
    let reader: any RigReading
    @State private var pane: Pane
    @State private var text = ""
    @State private var error: String?
    @State private var loading = false
    @Environment(\.dismiss) private var dismiss

    static let tailLines = 400

    init(row: RigContainerRow, reader: any RigReading, pane: Pane = .logs) {
        self.row = row
        self.reader = reader
        _pane = State(initialValue: pane)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            HStack {
                VStack(alignment: .leading, spacing: 2) {
                    Text(row.name).font(Tokens.Typography.section).textSelection(.enabled)
                    Text("\(row.image) · \(row.status.isEmpty ? row.state : row.status)")
                        .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
                }
                Spacer()
                Picker("", selection: $pane) {
                    ForEach(Pane.allCases) { Text($0.rawValue).tag($0) }
                }
                .pickerStyle(.segmented).frame(width: 180)
            }
            ZStack(alignment: .topLeading) {
                ScrollView([.vertical, .horizontal]) {
                    Text(text.isEmpty ? (loading ? "" : "(empty)") : text)
                        .font(Tokens.Typography.log).textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading).padding(8)
                }
                .background(Tokens.Palette.surface)
                .clipShape(RoundedRectangle(cornerRadius: Tokens.Radius.md))
                if loading { ProgressView().padding() }
            }
            if let error { Text(error).foregroundStyle(Tokens.Palette.danger).font(Tokens.Typography.metadata) }
            HStack {
                Text(
                    pane == .logs
                        ? "The last \(Self.tailLines) lines, read once."
                        : "Environment values are hidden (\(RigInspectRedaction.hidden))."
                )
                .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.tertiary)
                Spacer()
                Button("Reload") { Task { await load() } }.disabled(loading)
                Button("Copy") {
                    NSPasteboard.general.clearContents()
                    NSPasteboard.general.setString(text, forType: .string)
                }
                .disabled(text.isEmpty)
                Button("Done") { dismiss() }.keyboardShortcut(.defaultAction)
            }
        }
        .padding(Tokens.Spacing.lg)
        .frame(minWidth: 720, minHeight: 480)
        .task(id: pane) { await load() }
    }

    private func load() async {
        loading = true
        error = nil
        defer { loading = false }
        do {
            switch pane {
            case .logs: text = try await reader.logs(id: row.id, tail: Self.tailLines)
            case .inspect: text = RigInspectRedaction.redact(try await reader.inspect(id: row.id))
            }
        } catch {
            text = ""
            self.error = MachineModel.describe(error)
        }
    }
}
