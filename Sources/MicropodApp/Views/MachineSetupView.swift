import AppKit
import MicropodCore
import SwiftUI

/// "Set up Micropod engine": one button that runs the same setup as
/// `micropod setup --autostart --docker --use` (``CLIMachineSetup``), its
/// progress while it runs (the step, and the disk image download when there
/// is one), and when it stops, where and why, the button again to retry and
/// the one command that finishes it from Terminal. `compact` is the
/// menu-bar card's version: the button, the progress and the failure.
struct MachineSetupView: View {
    let machine: MachineModel
    var compact = false

    var body: some View {
        VStack(alignment: .leading, spacing: compact ? Tokens.Spacing.xs : Tokens.Spacing.md) {
            if !compact {
                HStack(spacing: Tokens.Spacing.sm) {
                    WorkspaceIcon(name: "microvm", size: 16, fallback: "server.rack")
                        .foregroundStyle(Tokens.Palette.secondary)
                    Text(String(localized: "Set up the Micropod engine"))
                        .font(Tokens.Typography.section)
                        .foregroundStyle(Tokens.Palette.primary)
                    Spacer()
                    if machine.phase == .running && !machine.settingUp {
                        WorkspaceStatusBadge(title: "Ready", color: Tokens.Palette.success)
                    }
                }
            }
            if !machine.settingUp && machine.setupError == nil {
                Text(compact ? Self.shortExplanation : Self.explanation)
                    .font(compact ? Tokens.Typography.micro : Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }

            if machine.settingUp {
                progress
            }

            if !compact, !machine.setupSteps.isEmpty {
                VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                    ForEach(machine.setupSteps, id: \.id) { step in
                        stepRow(step)
                    }
                }
                .padding(.vertical, Tokens.Spacing.xs)
                .accessibilityIdentifier("machineSetup.steps")
            }

            if let error = machine.setupError, !machine.settingUp {
                Text(String(localized: "Setup stopped: \(error)"))
                    .font(compact ? Tokens.Typography.micro : Tokens.Typography.metadata)
                    .foregroundStyle(Tokens.Palette.danger)
                    .lineLimit(compact ? 3 : nil)
                    .fixedSize(horizontal: false, vertical: !compact)
                    .help(error)
                    .accessibilityIdentifier("machineSetup.error")
            }

            if !machine.settingUp && machine.phase != .running {
                HStack(spacing: Tokens.Spacing.sm) {
                    Button {
                        Task { await machine.setUp() }
                    } label: {
                        IconLabel(
                            title: machine.setupError == nil
                                ? String(localized: "Set up Micropod engine") : String(localized: "Try again"),
                            icon: "start", fallback: "play.fill")
                    }
                    .buttonStyle(.borderedProminent)
                    .tint(Tokens.Palette.action)
                    .controlSize(compact ? .small : .regular)
                    .accessibilityIdentifier("machineSetup.start")
                    Spacer(minLength: 0)
                }
            }

            if machine.setupError != nil && !machine.settingUp {
                terminalCommand
            }
        }
    }

    static let explanation = String(
        localized:
            "Containers run on the Micropod engine, one Linux VM on this Mac. Setup installs it from this app, creates its disks, starts it now and at login, and points the docker CLI at it. It takes a few minutes and needs no administrator password. If this Mac cannot unpack the disk this app carries, setup downloads the engine's disk image from Docker Hub instead."
    )

    static let shortExplanation = String(
        localized: "Setup takes a few minutes and needs no administrator password.")

    private var progress: some View {
        VStack(alignment: .leading, spacing: 4) {
            if let fraction = machine.setupFraction {
                ProgressView(value: fraction)
                    .progressViewStyle(.linear)
            } else {
                ProgressView()
                    .progressViewStyle(.linear)
            }
            Text(activityLine)
                .font(Tokens.Typography.micro.monospacedDigit())
                .foregroundStyle(Tokens.Palette.secondary)
                .lineLimit(2)
                .truncationMode(.middle)
        }
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("machineSetup.progress")
    }

    private var activityLine: String {
        let activity = machine.setupActivity ?? String(localized: "Starting setup…")
        guard machine.setupStepTotal > 0 else { return activity }
        let step = min(machine.setupStepIndex + 1, machine.setupStepTotal)
        return String(localized: "Step \(step) of \(machine.setupStepTotal): \(activity)")
    }

    private var terminalCommand: some View {
        HStack(spacing: Tokens.Spacing.sm) {
            Text(String(localized: "Or in Terminal:"))
                .font(Tokens.Typography.metadata)
                .foregroundStyle(Tokens.Palette.secondary)
            Text(machine.setupCommand)
                .font(Tokens.Typography.log)
                .foregroundStyle(Tokens.Palette.primary)
                .textSelection(.enabled)
                .lineLimit(2)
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

    private func stepRow(_ step: MachineModel.SetupStep) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: Tokens.Spacing.sm) {
            if step.state == "running" {
                ProgressView().controlSize(.mini)
            } else {
                Image(systemName: Self.symbol(step.state))
                    .foregroundStyle(Self.color(step.state))
                    .font(Tokens.Typography.metadata)
            }
            Text(Self.title(step.id))
                .font(Tokens.Typography.metadata.weight(.medium))
                .foregroundStyle(Tokens.Palette.primary)
                .frame(width: 110, alignment: .leading)
            Text(step.detail)
                .font(Tokens.Typography.metadata)
                .foregroundStyle(Tokens.Palette.secondary)
                .fixedSize(horizontal: false, vertical: true)
        }
    }

    static func title(_ id: String) -> String {
        switch id {
        case "runtime-files": String(localized: "Runtime files")
        case "disk": String(localized: "OS disk")
        case "cache-disk": String(localized: "Cache disk")
        case "start": String(localized: "Start engine")
        case "default-runtime": String(localized: "Default runtime")
        case "autostart": String(localized: "Start at login")
        case "docker": String(localized: "Docker context")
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
