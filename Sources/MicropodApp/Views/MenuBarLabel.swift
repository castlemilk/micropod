import MicropodCore
import SwiftUI

/// The brand mark as a gauge: processor, memory and disk use in its three
/// bars (`MenuBarLevels`), the state in its chevron (`MenuBarState`) and the
/// observed running-workload count as a small superscript (`MenuBarBadge`),
/// in one image (`MenuBarImages`). The state in words, guest CPU and the
/// full count are in the tooltip, the VoiceOver label and the panel.
/// Sampling stays in AppStore's shared visibility-aware tasks.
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

    /// The rig: its use in the mark's bars, its state in the chevron and the
    /// containers running on the machine as the mark's superscript; an
    /// unknown count draws none.
    private var rigLabel: some View {
        let health = store.rig.health(machine: store.hvfMachine)
        let count = store.rig.runningCount(machine: store.hvfMachine)
        return MenuBarMark(
            indicator: health.indicator, levels: MenuBarLevels(capacity: store.rig.capacity.value),
            badge: showMenuBarCount ? Self.badgeText(count, showsZero: true) : nil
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

    /// The desktop: the engine's use in the mark's bars, its health in the
    /// chevron and the running count as the mark's superscript. Guest CPU is in the tooltip, the VoiceOver
    /// label and the panel, not the bar.
    private var desktopLabel: some View {
        MenuBarMark(
            indicator: store.desktopIndicator,
            levels: MenuBarLevels(capacity: store.hvfMachine.drivesHeader ? store.hvfMachine.capacity : nil),
            badge: showMenuBarCount ? Self.badgeText(runningCount, showsZero: false) : nil
        )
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

    private func startBootstrapIfNeeded() {
        guard activateRuntimeObservation, !didBootstrap else { return }
        didBootstrap = true
        store.bootstrap()
    }
}

/// The status item's image: the brand mark with the machine's use in its
/// bars, the state in its chevron and the running count as its superscript
/// (`MenuBarImages`). Its identity
/// changes with the image, so the status item takes each new one. The count
/// is part of a static image, so it does not animate. Plain values, so it
/// renders without a store.
struct MenuBarMark: View {
    var indicator: RigIndicator
    var levels = MenuBarLevels.unknown
    var badge: String?

    var body: some View {
        Image(nsImage: MenuBarImages.mark(indicator, levels: levels, badge: badge))
            .id(MenuBarImages.key(indicator, levels: levels, badge: badge))
    }
}

extension AppStore {
    /// The desktop's health in the rig's terms, for the mark's chevron: running
    /// and healthy, busy (pressure, a transition or a degraded helper),
    /// unhealthy, or stopped and not yet known. The phases map as
    /// `MachineModel.color` colours them.
    var desktopIndicator: RigIndicator {
        if hvfMachine.drivesHeader {
            if hvfMachine.capacity?.headroom.underPressure == true { return .busy }
            switch hvfMachine.phase {
            case .running: return .running
            case .starting, .stopping, .notReady: return .busy
            case .failed, .unavailable: return .unhealthy
            case .stopped, .notInstalled: return .stopped
            }
        }
        if !clientAvailable { return .unhealthy }
        if runtimeHealth == .wedged || isHealingRuntime || isStartingRuntime
            || isRestartingRuntime || isInstallingKernel
            || agentStatuses.contains(where: { $0.state == .retryPending || $0.state == .missing })
        {
            return .busy
        }
        return isRuntimeRunning && runtimeHealth == .healthy ? .running : .stopped
    }
}
