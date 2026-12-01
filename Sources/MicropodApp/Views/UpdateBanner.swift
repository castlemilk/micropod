import SwiftUI

/// Shows available/staged Sparkle app updates alongside actionable HVF machine
/// payload updates (Apply / Rollback) using unified design tokens and 4pt rhythm.
struct UpdateBanner: View {
    let updates: UpdateController
    var machine: MachineModel? = nil
    @State private var dismissedAppVersion: String?
    @State private var dismissedHVFVersion: String?

    var body: some View {
        VStack(spacing: Tokens.Spacing.sm) {
            if let version = visibleAppVersion {
                appUpdateBanner(version: version)
            }
            if let machine, let staged = visibleHVFStagedVersion(for: machine) {
                hvfUpdateBanner(machine: machine, stagedVersion: staged)
            }
        }
    }

    // MARK: - Sparkle app update

    private func appUpdateBanner(version: String) -> some View {
        HStack(spacing: Tokens.Spacing.md) {
            Image(systemName: updates.status == .readyToInstall ? "arrow.down.circle.fill" : "arrow.down.circle")
                .foregroundStyle(Tokens.Palette.accent)
                .font(.system(size: 14))
            Text(appMessage(version))
                .font(Tokens.Typography.metadata)
                .foregroundStyle(Tokens.Palette.primary)
                .lineLimit(2)
                .frame(maxWidth: .infinity, alignment: .leading)
            if updates.installableVersion != nil {
                Button("Update") { Task { await updates.applyStagedUpdate() } }
                    .buttonStyle(.borderedProminent)
                    .tint(Tokens.Palette.action)
                    .controlSize(.small)
                    .keyboardShortcut(.defaultAction)
                    .disabled(!updates.restartGuard.isAvailable || updates.restartGuard.state == .preparing)
            }
            dismissButton(help: "Hide until next launch", label: "Dismiss update notice") {
                dismissedAppVersion = version
            }
        }
        .padding(.horizontal, Tokens.Spacing.md)
        .padding(.vertical, Tokens.Spacing.sm)
        .background(Tokens.Palette.surface, in: RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous))
        .overlay {
            RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous)
                .strokeBorder(Tokens.Palette.accent.opacity(0.35), lineWidth: 1)
        }
    }

    // MARK: - HVF machine payload update

    private func hvfUpdateBanner(machine: MachineModel, stagedVersion: String) -> some View {
        HStack(spacing: Tokens.Spacing.md) {
            StatusDot(color: Tokens.Palette.warning, size: 8, active: machine.updating)
            VStack(alignment: .leading, spacing: Tokens.Spacing.xs) {
                Text(hvfMessage(machine: machine, stagedVersion: stagedVersion))
                    .font(Tokens.Typography.metadata.weight(.medium))
                    .foregroundStyle(Tokens.Palette.primary)
                    .lineLimit(2)
                if let failure = machine.lastActivationFailure {
                    Text(failure)
                        .font(Tokens.Typography.micro)
                        .foregroundStyle(Tokens.Palette.danger)
                        .lineLimit(2)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            HStack(spacing: Tokens.Spacing.sm) {
                if machine.canRollbackUpdate {
                    Button(machine.updateAction == .rollback ? "Rolling back…" : "Rollback") {
                        Task { await machine.rollbackUpdate() }
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                    .disabled(machine.updating || machine.pendingAction != nil)
                }
                Button(machine.updateAction == .apply ? "Applying…" : "Apply") {
                    Task { await machine.applyUpdate() }
                }
                .buttonStyle(.borderedProminent)
                .tint(Tokens.Palette.action)
                .controlSize(.small)
                .disabled(!machine.canApplyUpdate)
            }
            dismissButton(help: "Hide until next launch", label: "Dismiss machine update notice") {
                dismissedHVFVersion = stagedVersion
            }
        }
        .padding(.horizontal, Tokens.Spacing.md)
        .padding(.vertical, Tokens.Spacing.sm)
        .background(Tokens.Palette.surface, in: RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous))
        .overlay {
            RoundedRectangle(cornerRadius: Tokens.Radius.md, style: .continuous)
                .strokeBorder(Tokens.Palette.warning.opacity(0.4), lineWidth: 1)
        }
        .confirmationDialog(
            machine.deferral?.request == .rollbackUpdate ? "Roll back machine update?" : "Apply machine update?",
            isPresented: hvfDeferralBinding(for: machine),
            titleVisibility: .visible,
            presenting: machine.deferral
        ) { _ in
            Button(
                machine.deferral?.request == .rollbackUpdate ? "Roll back anyway" : "Apply anyway",
                role: .destructive
            ) {
                Task { await machine.confirmDeferral() }
            }
            Button("Cancel", role: .cancel) { machine.cancelDeferral() }
        } message: { deferral in
            Text("This interrupts \(deferral.reason).")
        }
    }

    private func dismissButton(help: String, label: String, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Image(systemName: "xmark")
                .font(.system(size: 10, weight: .semibold))
                .foregroundStyle(Tokens.Palette.secondary)
                .frame(width: 24, height: 24)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .subtleHoverSurface(cornerRadius: Tokens.Radius.sm)
        .help(help)
        .accessibilityLabel(label)
    }

    private var visibleAppVersion: String? {
        let version: String?
        switch updates.status {
        case .readyToInstall: version = updates.stagedVersion
        case .updateAvailable: version = updates.availableVersion
        default: version = nil
        }
        guard let version, version != dismissedAppVersion else { return nil }
        return version
    }

    private func visibleHVFStagedVersion(for machine: MachineModel) -> String? {
        guard machine.updatePending else { return nil }
        let staged = machine.stagedPayloadVersion ?? "staged"
        guard staged != dismissedHVFVersion else { return nil }
        return staged
    }

    private func hvfDeferralBinding(for machine: MachineModel) -> Binding<Bool> {
        Binding(
            get: {
                machine.deferral?.request == .applyUpdate || machine.deferral?.request == .rollbackUpdate
            },
            set: { if !$0 { machine.cancelDeferral() } })
    }

    private func appMessage(_ version: String) -> String {
        if let reason = updates.restartBlockedReason { return "Micropod \(version) available. \(reason)" }
        guard updates.status == .readyToInstall else { return "Micropod \(version) is available." }
        return updates.installsAutomatically
            ? "Micropod \(version) is ready. Installs automatically while idle."
            : "Micropod \(version) is ready to install."
    }

    private func hvfMessage(machine: MachineModel, stagedVersion: String) -> String {
        if let running = machine.runningPayloadVersion, running != stagedVersion {
            return "HVF machine payload \(stagedVersion) is staged (running \(running))."
        }
        return "HVF machine payload \(stagedVersion) is staged and ready to activate."
    }
}
