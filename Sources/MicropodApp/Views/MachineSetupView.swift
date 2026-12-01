import AppKit
import MicropodCore
import SwiftUI

/// First run of the hvf machine from the app: one button that asks the API
/// to set it up (`SetupMachine`: the runtime files and base disk from this
/// app's bundle, a cache disk, then a start), the steps as they came back,
/// and, when the bundle has no base disk, a local disk image to choose or
/// the exact command to run instead. Nothing is downloaded from here.
struct MachineSetupView: View {
    let machine: MachineModel

    var body: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            HStack(spacing: Tokens.Spacing.sm) {
                WorkspaceIcon(name: "microvm", size: 16, fallback: "server.rack")
                    .foregroundStyle(Tokens.Palette.secondary)
                Text(String(localized: "Set up the HVF Linux machine"))
                    .font(Tokens.Typography.section)
                    .foregroundStyle(Tokens.Palette.primary)
                Spacer()
                if machine.phase == .running {
                    WorkspaceStatusBadge(title: "Ready", color: Tokens.Palette.success)
                }
            }
            Text(
                String(
                    localized:
                        "Containers run inside one rootless Linux VM on this Mac. Setup installs the bundled runtime, creates the OS and cache disks, and boots the engine."
                )
            )
            .font(Tokens.Typography.metadata)
            .foregroundStyle(Tokens.Palette.secondary)
            .fixedSize(horizontal: false, vertical: true)

            if !machine.setupSteps.isEmpty {
                VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                    ForEach(Array(machine.setupSteps.enumerated()), id: \.offset) { _, step in
                        stepRow(step)
                    }
                }
                .padding(.vertical, Tokens.Spacing.xs)
                .accessibilityIdentifier("machineSetup.steps")
            }

            if let error = machine.setupError {
                Text(error)
                    .font(Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.danger)
                    .fixedSize(horizontal: false, vertical: true)
            }

            HStack(spacing: Tokens.Spacing.sm) {
                if machine.settingUp {
                    ProgressView().controlSize(.small)
                    Text(String(localized: "Installing runtime files, creating disks, and starting the machine…"))
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.secondary)
                } else if machine.phase != .running {
                    Button {
                        Task { await machine.setUp() }
                    } label: {
                        IconLabel(title: String(localized: "Set Up Machine"), icon: "start", fallback: "play.fill")
                    }
                    .buttonStyle(.borderedProminent)
                    .tint(Tokens.Palette.action)
                    .accessibilityIdentifier("machineSetup.start")
                    if machine.setupFailure?.id == "disk" {
                        Button(String(localized: "Choose Disk Image…")) { chooseDisk() }
                            .buttonStyle(.bordered)
                            .accessibilityIdentifier("machineSetup.chooseDisk")
                    }
                }
                Spacer(minLength: 0)
            }

            if machine.setupFailure != nil || machine.setupError != nil {
                HStack(spacing: Tokens.Spacing.sm) {
                    Text(String(localized: "Run in Terminal:"))
                        .font(Tokens.Typography.metadata)
                        .foregroundStyle(Tokens.Palette.secondary)
                    Text(machine.setupCommand)
                        .font(Tokens.Typography.log)
                        .foregroundStyle(Tokens.Palette.primary)
                        .textSelection(.enabled)
                    Button {
                        NSPasteboard.general.clearContents()
                        NSPasteboard.general.setString(machine.setupCommand, forType: .string)
                    } label: {
                        Image(systemName: "doc.on.doc")
                    }
                    .buttonStyle(.borderless)
                    .foregroundStyle(Tokens.Palette.secondary)
                    .help(String(localized: "Copy setup command"))
                    .accessibilityLabel("Copy setup command")
                }
                .padding(.horizontal, Tokens.Spacing.sm)
                .padding(.vertical, Tokens.Spacing.xs)
                .background(
                    RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                        .fill(Tokens.Palette.elevated)
                        .overlay {
                            RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                                .strokeBorder(Tokens.Palette.separator.opacity(0.7), lineWidth: 1)
                        }
                )
            }
        }
    }

    private func stepRow(_ step: Micropod_V1_SetupMachineStep) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: Tokens.Spacing.sm) {
            Image(systemName: Self.symbol(step.state))
                .foregroundStyle(Self.color(step.state))
                .font(Tokens.Typography.metadata)
            Text(Self.title(step.id))
                .font(Tokens.Typography.metadata.weight(.medium))
                .foregroundStyle(Tokens.Palette.primary)
                .frame(width: 100, alignment: .leading)
            Text(step.detail)
                .font(Tokens.Typography.metadata)
                .foregroundStyle(Tokens.Palette.secondary)
                .fixedSize(horizontal: false, vertical: true)
        }
    }

    private func chooseDisk() {
        let panel = NSOpenPanel()
        panel.title = String(localized: "Choose an ext4 disk image for the machine")
        panel.canChooseFiles = true
        panel.canChooseDirectories = false
        panel.allowsMultipleSelection = false
        guard panel.runModal() == .OK, let url = panel.url else { return }
        Task { await machine.setUp(diskFrom: url) }
    }

    static func title(_ id: String) -> String {
        switch id {
        case "runtime-files": String(localized: "Runtime files")
        case "disk": String(localized: "OS disk")
        case "cache-disk": String(localized: "Cache disk")
        case "start": String(localized: "Start engine")
        case "default-runtime": String(localized: "Default runtime")
        default: id
        }
    }

    static func symbol(_ state: String) -> String {
        switch state {
        case "done", "kept": "checkmark.circle.fill"
        case "failed": "xmark.octagon.fill"
        case "skipped": "minus.circle"
        default: "circle.dotted"
        }
    }

    static func color(_ state: String) -> Color {
        switch state {
        case "done", "kept": Tokens.Palette.success
        case "failed": Tokens.Palette.danger
        default: Tokens.Palette.tertiary
        }
    }
}
