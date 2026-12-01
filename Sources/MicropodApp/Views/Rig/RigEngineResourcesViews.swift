import MicropodCore
import SwiftUI

/// The engine machine's size: a slider for its CPU cores, memory, OS disk,
/// cache disk and the engine cache's budget, with what is in use beside each,
/// the bounds this Mac allows at its ends, and "applies at next restart"
/// while a change waits. Revert drops what was moved; Save… writes it once
/// the API's dry run has shown what it changes; Apply and restart engine…
/// saves it and restarts through the machine's restart confirmation, which
/// names every container a restart stops.
///
/// Reads only `monitor.sizing` and the controls' state, so the engine's
/// other reads do not redraw it.
struct RigEngineResourcesSection: View {
    let monitor: RigMonitor
    let controls: RigControls
    let machine: MachineModel
    /// Settings shows the controls' last outcome here; the Rig tab shows it
    /// in its header.
    var showsMessage = false
    @State private var draft: RigResizeDraft

    /// `draft`: sliders already moved (previews and snapshot tests).
    init(
        monitor: RigMonitor, controls: RigControls, machine: MachineModel, showsMessage: Bool = false,
        draft: RigResizeDraft = RigResizeDraft()
    ) {
        self.monitor = monitor
        self.controls = controls
        self.machine = machine
        self.showsMessage = showsMessage
        _draft = State(initialValue: draft)
    }

    /// The resources with a slider, in order. The cache's max age and free
    /// space floor are `micropod machine resize` flags.
    static let sliders = ["cpus", "memory", "os_disk", "cache_disk", "cache_budget"]

    var body: some View {
        VStack(alignment: .leading, spacing: Tokens.Spacing.md) {
            if let report = monitor.sizing.value {
                Grid(alignment: .leading, horizontalSpacing: Tokens.Spacing.md, verticalSpacing: Tokens.Spacing.sm) {
                    ForEach(Self.sliders, id: \.self) { name in
                        if let resource = report.resources.first(where: { $0.name == name }) {
                            row(resource)
                        }
                    }
                }
                footer(report)
                actions(report)
            } else {
                Text(
                    monitor.sizing.error.map { "The engine's resources could not be read: \($0)" } ?? "Not read yet."
                )
                .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
            }
            if let error = monitor.sizing.error, monitor.sizing.value != nil {
                RigStaleNote(error: error, since: monitor.sizing.updatedAt, now: Date())
            }
            if showsMessage, let message = controls.message {
                RigMessageLine(text: message, error: controls.messageIsError)
            }
        }
        // Shown outside the Rig tab (Settings), the monitor is not told it
        // is visible: read it on appear unless a read is recent.
        .task {
            if monitor.sizing.isStale(now: Date(), after: RigMonitor.Source.sizing.cadence.visible) {
                await monitor.read(.sizing)
            }
        }
    }

    // MARK: Rows

    private func row(_ resource: Micropod_V1_MachineResource) -> some View {
        let slider = RigSizingSlider(resource: resource)
        let moved = draft.moved(resource)
        let value = draft.value(resource)
        let unavailable = resource.applies == "unavailable"
        return GridRow {
            Text(RigSizingFormat.title(resource.name))
                .font(Tokens.Typography.metadata).foregroundStyle(Tokens.Palette.secondary)
                .lineLimit(1).fixedSize()
            // Snapped in the binding, not by the slider's own step: a step
            // draws a tick per stop, a dotted line for 94 GiB of memory.
            Slider(
                value: Binding(get: { slider.position(value) }, set: { draft.set(resource, slider.value(at: $0)) }),
                in: slider.range
            ) {
                Text(RigSizingFormat.title(resource.name))
            } minimumValueLabel: {
                Text(slider.lowerLabel).font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.tertiary)
            } maximumValueLabel: {
                Text(slider.upperLabel).font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.tertiary)
            }
            .labelsHidden()
            .controlSize(.small)
            .disabled(unavailable || !slider.movable || controls.busy)
            .frame(minWidth: 150, maxWidth: .infinity)
            .help(resource.hasUnavailable ? resource.unavailable : resource.bounds)
            .accessibilityValue(RigSizingFormat.value(resource, value))
            Text(RigSizingFormat.value(resource, value))
                .font(Tokens.Typography.metadata.monospacedDigit().weight(.semibold))
                .foregroundStyle(moved ? Tokens.Palette.accentText : Tokens.Palette.primary)
                .lineLimit(1).fixedSize()
                .gridColumnAlignment(.trailing)
            VStack(alignment: .leading, spacing: 1) {
                Text(Self.useLine(resource))
                    .font(Tokens.Typography.micro.monospacedDigit()).foregroundStyle(Tokens.Palette.secondary)
                    .lineLimit(1).truncationMode(.tail)
                status(resource, moved: moved)
            }
            .frame(minWidth: 150, maxWidth: 230, alignment: .leading)
        }
    }

    @ViewBuilder private func status(_ resource: Micropod_V1_MachineResource, moved: Bool) -> some View {
        let restart = resource.applies == "restart"
        if resource.applies == "unavailable" {
            Text(resource.unavailable).font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.tertiary)
                .lineLimit(1).truncationMode(.tail).help(resource.unavailable)
        } else if moved {
            marker(restart ? "applies at next restart" : "applies when saved", icon: "pencil")
                .foregroundStyle(Tokens.Palette.accentText)
        } else if resource.hasPending {
            marker("applies at next restart", icon: "clock")
                .foregroundStyle(Tokens.Palette.warning)
                .help("Saved; the machine still runs with \(Self.runs(resource) ?? "its earlier size").")
        } else {
            Text(restart ? "applies at a restart" : "applies at once")
                .font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.tertiary).lineLimit(1)
        }
    }

    private func marker(_ text: String, icon: String) -> some View {
        HStack(spacing: 3) {
            Image(systemName: icon).imageScale(.small)
            Text(text)
        }
        .font(Tokens.Typography.micro).lineLimit(1)
    }

    /// What is in use, and what the machine runs with when that differs (a
    /// disk's size now is its slider's low end).
    static func useLine(_ resource: Micropod_V1_MachineResource) -> String {
        var parts: [String] = []
        switch resource.name {
        case "cpus":
            if resource.hasUsed { parts.append(String(format: "%.1f busy", resource.used)) }
        case "os_disk", "cache_disk":
            if resource.hasUsed { parts.append("\(RigSizingFormat.bytes(resource.used)) used") }
            if resource.hasHostAllocatedBytes {
                parts.append("\(RigSizingFormat.bytes(resource.hostAllocatedBytes)) on the Mac")
            }
        case "cache_budget":
            if resource.hasUsed { parts.append("\(RigSizingFormat.bytes(resource.used)) stored") }
        default:
            if resource.hasUsed { parts.append("\(RigSizingFormat.bytes(resource.used)) used") }
        }
        if resource.hasPending, !["os_disk", "cache_disk"].contains(resource.name), let runs = runs(resource) {
            parts.append("runs \(runs)")
        }
        return parts.isEmpty ? "—" : parts.joined(separator: " · ")
    }

    private static func runs(_ resource: Micropod_V1_MachineResource) -> String? {
        resource.hasCurrent ? RigSizingFormat.value(resource, resource.current) : nil
    }

    // MARK: Footer and actions

    @ViewBuilder private func footer(_ report: Micropod_V1_MachineResources) -> some View {
        let host = report.host
        Text(
            "This Mac: \(host.cpus) cores · \(RigSizingFormat.bytes(host.memoryBytes)) memory, \(RigSizingFormat.bytes(host.memoryReserveBytes)) kept for macOS · \(RigSizingFormat.bytes(host.volumeFreeBytes)) free on its volume, \(RigSizingFormat.bytes(host.volumeReserveBytes)) kept free, \(RigSizingFormat.bytes(host.disksUnwrittenBytes)) the disks may still write. Disks grow offline at the restart and never shrink."
        )
        .font(Tokens.Typography.micro).foregroundStyle(Tokens.Palette.tertiary)
        .fixedSize(horizontal: false, vertical: true)
        if report.hasLastOutcome {
            Text("Last change: \(report.lastOutcome)")
                .font(Tokens.Typography.micro)
                .foregroundStyle(report.lastOutcomeFailed ? Tokens.Palette.danger : Tokens.Palette.secondary)
                .lineLimit(3).textSelection(.enabled)
        }
    }

    private func actions(_ report: Micropod_V1_MachineResources) -> some View {
        let pending = report.resources.contains(where: \.hasPending)
        let canRestart = RigResizeGuard.canApplyWithRestart(draft: draft, report: report, phase: machine.phase)
        return HStack(spacing: Tokens.Spacing.sm) {
            if pending, draft.isEmpty {
                Button("Discard pending…") {
                    Task {
                        await controls.requestResize(.with { $0.revertPending = true }, restart: false)
                    }
                }
                .help("Drop what waits for the restart: vCPUs and memory back to what runs, no disk grow")
            }
            Spacer(minLength: Tokens.Spacing.xs)
            Button("Revert") { draft.revert() }
                .disabled(draft.isEmpty)
                .help("Put the sliders back to what the next start gets")
            Button("Save…") {
                let request = draft.request(against: report)
                Task {
                    await controls.requestResize(request, restart: false)
                    if controls.resizePlan == nil, !controls.messageIsError { draft.revert() }
                }
            }
            .disabled(draft.isEmpty || controls.busy)
            .help("Preview and save: the cache budget applies at once, the rest at the next restart")
            Button("Apply and restart engine…") {
                let request = draft.request(against: report)
                Task { await controls.requestResize(request, restart: true) }
            }
            .disabled(!canRestart || controls.busy || machine.pendingAction != nil)
            .help(
                machine.phase == .running
                    ? "Save, then restart the machine; the confirmation names every container it stops"
                    : "The machine is not running: saved changes apply when it starts")
        }
        .buttonStyle(.bordered).controlSize(.small)
        // A confirmed save or restart reads the report again; what was
        // moved is then what the next start gets.
        .onChange(of: report.resources.map(\.configured)) { _, _ in draft.revert() }
    }
}

/// One resource's slider: positions in GiB (bytes), vCPUs or days, the step
/// it snaps to, and for a setting 0 turns off, a last stop past the bound
/// that means off.
struct RigSizingSlider: Equatable {
    let resource: Micropod_V1_MachineResource
    let scale: Double
    let lower: Double
    let bound: Double
    let step: Double
    let range: ClosedRange<Double>
    /// False when the bounds leave nothing to choose (a full volume).
    let movable: Bool

    init(resource: Micropod_V1_MachineResource) {
        self.resource = resource
        scale = resource.unit == "bytes" ? Double(1 << 30) : 1
        lower = Double(resource.min) / scale
        bound = Double(max(resource.max, resource.min)) / scale
        step = Self.step(resource) / scale
        var upper = Self.offable(resource) ? bound + step : bound
        movable = upper > lower
        if !movable { upper = lower + step }
        range = lower...upper
    }

    /// Whole vCPUs and days, 1 GiB of memory or budget, 4 GiB of disk.
    static func step(_ resource: Micropod_V1_MachineResource) -> Double {
        switch resource.name {
        case "os_disk", "cache_disk": Double(4 << 30)
        default: Double(max(resource.step, 1))
        }
    }

    /// The cache budget's last stop is no limit.
    static func offable(_ resource: Micropod_V1_MachineResource) -> Bool { resource.name == "cache_budget" }

    func position(_ value: UInt64) -> Double {
        if value == 0, Self.offable(resource) { return range.upperBound }
        return min(max(Double(value) / scale, range.lowerBound), range.upperBound)
    }

    /// The value at a slider position, snapped to the step from the low end
    /// (the bound itself is a stop too).
    func value(at position: Double) -> UInt64 {
        if Self.offable(resource), position > bound + step / 2 { return 0 }
        var clamped = min(max(position, lower), bound)
        clamped = clamped >= bound - step / 2 ? bound : lower + ((clamped - lower) / step).rounded() * step
        let value: UInt64 =
            resource.unit == "bytes" ? UInt64((clamped * 1024).rounded()) << 20 : UInt64(clamped.rounded())
        return min(max(value, resource.min), max(resource.max, resource.min))
    }

    var lowerLabel: String { RigSizingFormat.value(resource, resource.min) }
    var upperLabel: String {
        Self.offable(resource) ? "No limit" : RigSizingFormat.value(resource, max(resource.max, resource.min))
    }
}

/// The engine resources card on the Rig tab.
struct RigTabEngineResources: View {
    let monitor: RigMonitor
    let controls: RigControls
    let machine: MachineModel
    var draft = RigResizeDraft()

    var body: some View {
        PanelCard(
            title: "Engine resources", icon: "cpu",
            subtitle:
                "What the engine machine is given. CPU cores, memory and the disks apply at the next restart; the cache budget applies when saved."
        ) {
            RigEngineResourcesSection(monitor: monitor, controls: controls, machine: machine, draft: draft)
        }
    }
}

extension View {
    /// The engine resources' save (or discard) confirmation: the change as
    /// the API's dry run put it, sent only on the confirm button.
    func rigResizeConfirmation(_ controls: RigControls) -> some View {
        modifier(RigResizeConfirmation(controls: controls))
    }
}

private struct RigResizeConfirmation: ViewModifier {
    @Bindable var controls: RigControls

    func body(content: Content) -> some View {
        content.confirmationDialog(
            controls.resizePlan?.title ?? "", isPresented: presented, titleVisibility: .visible,
            presenting: controls.resizePlan
        ) { plan in
            Button(plan.confirmLabel, role: plan.reverting ? .destructive : nil) {
                Task { await controls.confirmResize(plan) }
            }
            Button("Cancel", role: .cancel) { controls.cancelResize() }
        } message: { plan in
            Text(plan.message)
        }
    }

    private var presented: Binding<Bool> {
        Binding(get: { controls.resizePlan != nil }, set: { if !$0 { controls.cancelResize() } })
    }
}
