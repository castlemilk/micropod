import MicropodCore
import SwiftUI

/// Monochrome brand mark with the observed running-workload count as a small
/// superscript drawn into it (`MenuBarBadge`). Guest CPU and the full count
/// are in the tooltip, the VoiceOver label and the panel. Sampling stays in
/// AppStore's shared visibility-aware tasks.
struct MenuBarLabel: View {
    let store: AppStore
    var activateRuntimeObservation = true
    @State private var didBootstrap = false
    @AppStorage(UserDefaultsKeys.showMenuBarCount) private var showMenuBarCount = true
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        HStack(spacing: Tokens.Spacing.xs) {
            if store.showsRigPanel { rigLabel } else { desktopLabel }
            // A verification copy (AppInstance) says so in the menu bar.
            if let marker = AppInstance.marker {
                Text(marker).font(.caption2.weight(.heavy)).accessibilityLabel("test copy")
            }
        }
        .onAppear { startBootstrapIfNeeded() }
        .task {
            startBootstrapIfNeeded()
            MainWindowPresenter.shared.register { openWindow(id: MainWindowPresenter.sceneID) }
        }
    }

    /// The rig: its state drawn beside the brand in one template image
    /// (`MenuBarImages.rig`) and the containers running on the machine as
    /// the brand's superscript; an unknown count draws none.
    private var rigLabel: some View {
        let health = store.rig.health(machine: store.hvfMachine)
        let count = store.rig.runningCount(machine: store.hvfMachine)
        return MenuBarMark(
            rig: health.indicator, badge: showMenuBarCount ? Self.badgeText(count, showsZero: true) : nil
        )
        .help(Self.rigAccessibilityLabel(health: health, running: count))
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(Self.rigAccessibilityLabel(health: health, running: count))
    }

    nonisolated static func rigAccessibilityLabel(health: RigHealth, running: Int?) -> String {
        let count = running.map { "\($0) container\($0 == 1 ? "" : "s") running" } ?? "running containers unknown"
        let why = health.reasons.first.map { " (\($0))" } ?? ""
        return "Micropod rig \(health.indicator.title)\(why), \(count)"
    }

    /// The superscript count drawn on the menu-bar mark: whole numbers to
    /// 99, then "99+", so the image stays within a few points of the bare
    /// mark (the tooltip, VoiceOver and the panel keep the full count). No
    /// count when it is unknown, and zero only where `showsZero` (the rig
    /// shows its "0"; the desktop shows nothing).
    nonisolated static func badgeText(_ count: Int?, showsZero: Bool) -> String? {
        guard let count, count > 0 || (showsZero && count == 0) else { return nil }
        return count > 99 ? "99+" : String(count)
    }

    /// The brand mark with the running count as its superscript. Guest CPU
    /// is in the tooltip, the VoiceOver label and the panel, not the bar.
    private var desktopLabel: some View {
        MenuBarMark(badge: showMenuBarCount ? Self.badgeText(runningCount, showsZero: false) : nil, dot: healthColor)
            .help(accessibilityLabel)
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(accessibilityLabel)
    }

    private var runningCount: Int {
        let workloads = store.workloadItems.count { $0.isRunning }
        if workloads > 0 { return workloads }
        if store.hvfMachine.drivesHeader, let status = store.hvfMachine.status, status.hasContainersRunning {
            return Int(status.containersRunning)
        }
        return 0
    }

    /// Consumed guest cores for the tooltip and VoiceOver; the bar shows
    /// only the count.
    private var cpuLabel: String? {
        if store.isRuntimeRunning {
            let metrics = MenuBarGuestMetrics(workloads: store.workloadItems)
            if metrics.cpuText != "—" {
                return metrics.cpuText.replacingOccurrences(of: " ", with: "") + "c"
            }
        }
        if store.hvfMachine.drivesHeader, store.hvfMachine.phase == .running, let cap = store.hvfMachine.capacity {
            return String(format: "%.2fc", cap.usage.cpuBusyCpus)
        }
        return nil
    }

    private var accessibilityLabel: String {
        let count = "\(runningCount) compute workload\(runningCount == 1 ? "" : "s")"
        let cpu = cpuLabel.map { ", \($0.dropLast()) consumed guest CPU cores" } ?? ""
        if store.hvfMachine.drivesHeader {
            return "Micropod: \(store.hvfMachine.headline.lowercased()), \(count) running\(cpu)"
        }
        if !store.clientAvailable { return "Micropod: runtime unavailable, \(count) last seen running" }
        if store.isHealingRuntime { return "Micropod: recovering runtime, \(count) last seen running" }
        if store.isStartingRuntime || store.isRestartingRuntime { return "Micropod: starting runtime" }
        if store.isInstallingKernel { return "Micropod: installing Linux kernel" }
        if store.runtimeHealth == .wedged { return "Micropod: runtime unresponsive, \(count) last seen running" }
        if !store.isRuntimeRunning { return "Micropod: runtime stopped, \(count) last seen running" }
        if helpersDegraded {
            return "Micropod: runtime running, a helper is unavailable, \(count) running\(cpu), active jobs unknown"
        }
        let health = store.runtimeHealth == .healthy ? "healthy" : "running, health not yet verified"
        return "Micropod: runtime \(health), \(count) running\(cpu), active jobs unknown"
    }

    private var helpersDegraded: Bool {
        store.agentStatuses.contains { $0.state == .retryPending || $0.state == .missing }
    }

    private var healthColor: Color {
        if store.hvfMachine.drivesHeader {
            if store.hvfMachine.capacity?.headroom.underPressure == true { return Tokens.Palette.warning }
            return store.hvfMachine.color
        }
        if !store.clientAvailable { return Tokens.Palette.danger }
        if store.runtimeHealth == .wedged || store.isHealingRuntime || store.isStartingRuntime
            || store.isRestartingRuntime || store.isInstallingKernel || helpersDegraded
        {
            return Tokens.Palette.warning
        }
        return store.isRuntimeRunning && store.runtimeHealth == .healthy
            ? Tokens.Palette.success : Tokens.Palette.tertiary
    }

    private func startBootstrapIfNeeded() {
        guard activateRuntimeObservation, !didBootstrap else { return }
        didBootstrap = true
        store.bootstrap()
    }
}

/// The status item's image: the brand mark, or the rig's icon with its
/// state, with the running count as a superscript drawn into the template
/// (`MenuBarBadge`). The count is part of a static image, so it does not
/// animate. Plain values, so it renders without a store.
struct MenuBarMark: View {
    var rig: RigIndicator? = nil
    var badge: String?
    /// The desktop's health dot, at the brand mark's bottom-trailing corner.
    var dot: Color? = nil

    var body: some View {
        Image(nsImage: image)
            .renderingMode(.template)
            .overlay(alignment: .topLeading) {
                if let dot {
                    Circle()
                        .fill(dot)
                        .frame(width: 6, height: 6)
                        .overlay(Circle().strokeBorder(.background, lineWidth: 1))
                        // The 24 x 16 pt brand mark's bottom-trailing corner;
                        // a count moves the mark down by MenuBarBadge.inset.
                        .offset(x: 20, y: 11 + (badge == nil ? 0 : MenuBarBadge.inset))
                        .accessibilityHidden(true)
                }
            }
    }

    private var image: NSImage {
        switch (rig, badge) {
        case (let rig?, let badge?): MenuBarImages.rig(rig, badge: badge)
        case (let rig?, nil): MenuBarImages.rig(rig)
        case (nil, let badge?): MenuBarImages.brandMark(badge: badge)
        case (nil, nil): MenuBarImages.brandMark
        }
    }
}
