import MicropodCore
import SwiftUI

/// Monochrome brand mark, observed running-workload count, and guest CPU.
/// Sampling stays in AppStore's shared visibility-aware tasks.
struct MenuBarLabel: View {
    let store: AppStore
    var activateRuntimeObservation = true
    @State private var didBootstrap = false
    @AppStorage(UserDefaultsKeys.showMenuBarCount) private var showMenuBarCount = true
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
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
    /// (`MenuBarImages.rig`) and the containers running on the machine.
    private var rigLabel: some View {
        let health = store.rig.health(machine: store.hvfMachine)
        let count = store.rig.runningCount(machine: store.hvfMachine)
        return HStack(spacing: Tokens.Spacing.xs) {
            Image(nsImage: MenuBarImages.rig(health.indicator))
                .renderingMode(.template)
            if showMenuBarCount, let count {
                Text("\(count)")
                    .font(.system(size: 11, weight: .semibold).monospacedDigit())
                    .contentTransition(.numericText())
                    .animation(reduceMotion ? nil : .snappy(duration: 0.2), value: count)
            }
        }
        .help(Self.rigAccessibilityLabel(health: health, running: count))
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(Self.rigAccessibilityLabel(health: health, running: count))
    }

    nonisolated static func rigAccessibilityLabel(health: RigHealth, running: Int?) -> String {
        let count = running.map { "\($0) container\($0 == 1 ? "" : "s") running" } ?? "running containers unknown"
        let why = health.reasons.first.map { " (\($0))" } ?? ""
        return "Micropod rig \(health.indicator.title)\(why), \(count)"
    }

    private var desktopLabel: some View {
        HStack(spacing: Tokens.Spacing.xs) {
            Image(nsImage: MenuBarImages.brandMark)
                .renderingMode(.template)
                .overlay(alignment: .bottomTrailing) {
                    Circle()
                        .fill(healthColor)
                        .frame(width: 6, height: 6)
                        .overlay(Circle().strokeBorder(.background, lineWidth: 1))
                        .offset(x: 2, y: 1)
                        .accessibilityHidden(true)
                }
            if showMenuBarCount, runningCount > 0 {
                Text("\(runningCount)")
                    .font(.system(size: 11, weight: .semibold).monospacedDigit())
                    .contentTransition(.numericText())
                    .animation(reduceMotion ? nil : .snappy(duration: 0.2), value: runningCount)
                if let cpu = cpuLabel {
                    Text(cpu)
                        .font(.system(size: 11, weight: .regular).monospacedDigit())
                        .foregroundStyle(Tokens.Palette.secondary)
                }
            }
        }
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
