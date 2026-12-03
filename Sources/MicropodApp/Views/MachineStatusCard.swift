import MicropodCore
import SwiftUI

/// The hvf machine at the top of the menu-bar panel (and Overview): its state
/// and why, engine, containers, live capacity/headroom strip, cache disk, disk
/// flush, interactive staged payload update, and Start, Stop and Restart;
/// an engine that is not set up yet offers "Set up Micropod engine" instead.
/// Everything goes through `MachineModel` over the API. With `controls`,
/// each action asks first and names the running containers a stop or
/// restart interrupts (`RigControls`); without, a stop or restart the API
/// defers asks before it is retried with `force`. A deferred update apply
/// asks first too. Without `appliesUpdate` (a rig monitor, AppRole) a staged
/// update is shown but not applied from here.
struct MachineStatusCard: View {
    @Bindable var model: MachineModel
    var controls: RigControls? = nil
    var appliesUpdate = true
    /// Offer setup here; off where the page shows `MachineSetupView` itself.
    var showsSetup = true

    var body: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.sm) {
            HStack(spacing: Tokens.Spacing.sm) {
                StatusDot(color: model.color, size: 8, active: model.transitioning || model.updating)
                Text(model.headline)
                    .font(.system(size: 12, weight: .semibold))
                    .foregroundStyle(Tokens.Palette.primary)
                    .lineLimit(1)
                    .fixedSize()
                Spacer(minLength: Tokens.Spacing.xs)
                actions
            }
            .accessibilityElement(children: .contain)

            if model.needsSetup && showsSetup {
                // Not set up yet: the one action, not a list of what is missing.
                MachineSetupView(machine: model, compact: true)
            } else if let reason = model.reason, !model.needsSetup {
                Text(reason)
                    .font(Tokens.Typography.micro)
                    .foregroundStyle(Tokens.Palette.danger)
                    .lineLimit(2)
                    .truncationMode(.tail)
                    .help(reason)
            }

            let details = [model.engineLine, model.containersLine].compactMap { $0 }
            if !details.isEmpty {
                Text(details.joined(separator: "  ·  "))
                    .font(Tokens.Typography.micro)
                    .monospacedDigit()
                    .foregroundStyle(Tokens.Palette.secondary)
                    .lineLimit(1)
            }

            if let cap = model.capacity {
                capacityStrip(cap)
            }

            let disks = [model.cacheDiskLine, model.diskFlushLine].compactMap { $0 }
            if !disks.isEmpty {
                Text(disks.joined(separator: "  ·  "))
                    .font(Tokens.Typography.micro)
                    .monospacedDigit()
                    .foregroundStyle(Tokens.Palette.tertiary)
                    .lineLimit(1)
                    .truncationMode(.tail)
                    .help(disks.joined(separator: "\n"))
            }

            if model.updatePending {
                updateBar
            }
        }
        .padding(.horizontal, Tokens.Spacing.md)
        .padding(.vertical, Tokens.Spacing.sm)
        .frame(maxWidth: .infinity, alignment: .leading)
        .cardSurface(cornerRadius: Tokens.Radius.lg, fillOpacity: 1)
        .confirmationDialog(
            deferralTitle, isPresented: deferralShown, titleVisibility: .visible, presenting: model.deferral
        ) { _ in
            Button(deferralConfirm, role: .destructive) { Task { await model.confirmDeferral() } }
            Button("Cancel", role: .cancel) { model.cancelDeferral() }
        } message: { deferral in
            Text("This interrupts \(deferral.reason).")
        }
    }

    private func capacityStrip(_ cap: Micropod_V1_MachineCapacity) -> some View {
        HStack(spacing: Tokens.Spacing.sm) {
            telemetryCell(
                label: "vCPU",
                value: String(format: "%.1f/%u", cap.usage.cpuBusyCpus, cap.cpus),
                tint: Tokens.Chart.cpu)
            Divider().frame(height: 16)
            telemetryCell(
                label: "Memory",
                value: "\(ByteFormat.string(cap.usage.memoryUsedBytes))/\(ByteFormat.string(cap.memoryBytes))",
                tint: Tokens.Chart.memory)
            Divider().frame(height: 16)
            HStack(spacing: Tokens.Spacing.xs) {
                telemetryCell(
                    label: "Headroom",
                    value: "+\(cap.headroom.containers)",
                    tint: cap.headroom.underPressure ? Tokens.Palette.warning : Tokens.Palette.success)
                if cap.headroom.underPressure {
                    Image(systemName: "exclamationmark.triangle.fill")
                        .font(.system(size: 10))
                        .foregroundStyle(Tokens.Palette.warning)
                        .help(
                            cap.headroom.reasons.isEmpty
                                ? "Machine is under resource pressure"
                                : cap.headroom.reasons.joined(separator: "; "))
                }
            }
        }
        .padding(.horizontal, Tokens.Spacing.sm)
        .padding(.vertical, Tokens.Spacing.xs)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(
            RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                .fill(Tokens.Palette.elevated)
                .overlay {
                    RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                        .strokeBorder(Tokens.Palette.separator.opacity(0.65), lineWidth: 1)
                }
        )
    }

    private func telemetryCell(label: String, value: String, tint: Color) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            Text(label)
                .font(.system(size: 9, weight: .medium))
                .foregroundStyle(Tokens.Palette.tertiary)
                .lineLimit(1)
            Text(value)
                .font(.system(size: 10, weight: .semibold).monospacedDigit())
                .foregroundStyle(Tokens.Palette.primary)
                .lineLimit(1)
                .minimumScaleFactor(0.8)
        }
        .frame(minWidth: 0, maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(label): \(value)")
    }

    private var updateBar: some View {
        HStack(spacing: Tokens.Spacing.sm) {
            HStack(spacing: Tokens.Spacing.xs) {
                StatusDot(color: Tokens.Palette.warning, size: 6, active: model.updateAction == .apply)
                Text(model.updateLabel)
                    .font(.system(size: 10, weight: .semibold))
                    .foregroundStyle(Tokens.Palette.warning)
                    .lineLimit(1)
            }
            Spacer(minLength: Tokens.Spacing.xs)
            if model.updateAction == .apply {
                HStack(spacing: Tokens.Spacing.xs) {
                    ProgressView().controlSize(.mini)
                    Text("Applying…")
                        .font(.system(size: 10, weight: .medium))
                        .foregroundStyle(Tokens.Palette.secondary)
                }
            } else if appliesUpdate {
                Button("Apply update") {
                    Task { await model.applyUpdate() }
                }
                .buttonStyle(.borderedProminent)
                .tint(Tokens.Palette.action)
                .controlSize(.mini)
                .disabled(!model.canApplyUpdate)
                .accessibilityLabel("Apply machine runtime update")
            }
        }
        .padding(.horizontal, Tokens.Spacing.sm)
        .padding(.vertical, Tokens.Spacing.xs)
        .background(
            RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                .fill(Tokens.Palette.warning.opacity(0.08))
                .overlay {
                    RoundedRectangle(cornerRadius: Tokens.Radius.sm, style: .continuous)
                        .strokeBorder(Tokens.Palette.warning.opacity(0.28), lineWidth: 1)
                }
        )
        .help(
            appliesUpdate
                ? "Activate the staged HVF machine payload" : "A staged HVF machine payload waits to be activated")
    }

    @ViewBuilder private var actions: some View {
        HStack(spacing: Tokens.Spacing.xs) {
            if model.canStart {
                Button(controls == nil ? "Start" : "Start…") { request(.start) }
                    .accessibilityLabel("Start the machine")
            }
            if model.canStop {
                Button(controls == nil ? "Stop" : "Stop…") { request(.stop) }
                    .accessibilityLabel("Stop the machine")
            }
            if model.canRestart {
                Button(controls == nil ? "Restart" : "Restart…") { request(.restart) }
                    .accessibilityLabel("Restart the machine")
            }
        }
        .buttonStyle(.bordered)
        .controlSize(.small)
        .disabled(controls?.busy == true)
    }

    private func request(_ action: MachineModel.Action) {
        if let controls {
            Task { await controls.requestMachine(action) }
        } else {
            Task { await model.perform(action) }
        }
    }

    /// The card asks about its own control and update requests; Settings asks about autostart.
    private var deferralShown: Binding<Bool> {
        Binding(
            get: {
                switch model.deferral?.request {
                case .control, .applyUpdate, .rollbackUpdate: true
                default: false
                }
            },
            set: { if !$0 { model.cancelDeferral() } })
    }

    private var deferralTitle: String {
        switch model.deferral?.request {
        case .control(.restart): "Restart the machine?"
        case .applyUpdate: "Apply machine update?"
        case .rollbackUpdate: "Roll back machine update?"
        default: "Stop the machine?"
        }
    }

    private var deferralConfirm: String {
        switch model.deferral?.request {
        case .control(.restart): "Restart anyway"
        case .applyUpdate: "Apply anyway"
        case .rollbackUpdate: "Roll back anyway"
        default: "Stop anyway"
        }
    }
}
