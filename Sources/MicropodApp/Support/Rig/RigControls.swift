import AppKit
import Foundation
import MicropodCore
import MicropodRuntime
import Observation

/// The rig's controls: each asks first, and sends only what the operator
/// confirmed (`RigMachineGuard`, `RigPruneGuard`). Nothing here runs on a
/// timer or on a state change. Trust policy, the watchdog mode and host
/// reach have no control at all.
@MainActor
@Observable
final class RigControls {
    /// A confirmation waiting for the operator.
    var machinePlan: RigMachinePlan?
    var prunePreview: RigPrunePreview?
    /// The last outcome, shown until the next request.
    private(set) var message: String?
    private(set) var messageIsError = false
    private(set) var busy = false
    private(set) var lastPrune: Micropod_V1_PruneCachesResponse?

    @ObservationIgnored let monitor: RigMonitor
    @ObservationIgnored let machine: MachineModel
    @ObservationIgnored let layout: HVFMachineLayout
    /// Seams for tests: the clipboard, opening a file, the status command.
    @ObservationIgnored var copy: @MainActor (String) -> Void = { text in
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(text, forType: .string)
    }
    @ObservationIgnored var open: @MainActor (URL) -> Void = { url in RigControls.openInConsole(url) }
    @ObservationIgnored var runStatus: @Sendable (RigStatusCommand) async throws -> String = { command in
        try await RigControls.run(command)
    }
    @ObservationIgnored var now: @Sendable () -> Date = { Date() }

    init(monitor: RigMonitor, machine: MachineModel, layout: HVFMachineLayout) {
        self.monitor = monitor
        self.machine = machine
        self.layout = layout
    }

    private func report(_ text: String, error: Bool = false) {
        message = text
        messageIsError = error
    }

    func clearMessage() { message = nil }

    // MARK: Machine

    /// Asks for `action`; the plan names the running containers from the
    /// latest listing (read again first when it is older than a poll).
    func requestMachine(_ action: MachineModel.Action) async {
        guard !busy, machine.pendingAction == nil else { return }
        if monitor.containers.isStale(now: now(), after: 10) { await monitor.read(.containers) }
        let decision = RigMachineGuard.plan(
            action, phase: machine.phase, containers: monitor.containers.failures == 0 ? monitor.containers.value : nil,
            listedAt: monitor.containers.failures == 0 ? monitor.containers.updatedAt : nil,
            apiRunning: machine.status.map { Int($0.containersRunning) }, now: now())
        switch decision {
        case .confirm(let plan): machinePlan = plan
        case .refuse(let why): report(why, error: true)
        }
    }

    /// The operator confirmed `plan`: list again, then send, ask again or
    /// refuse as the guard says.
    func confirmMachine(_ plan: RigMachinePlan) async {
        machinePlan = nil
        guard !busy else { return }
        busy = true
        defer { busy = false }
        var current: [RigContainer]?
        if plan.action != .start {
            await monitor.read(.containers)
            current = monitor.containers.failures == 0 ? monitor.containers.value : nil
        }
        switch RigMachineGuard.execute(confirmed: plan, current: current, phase: machine.phase) {
        case .refuse(let why): report(why, error: true)
        case .reconfirm(let again): machinePlan = again
        case .send(let force):
            await machine.perform(plan.action, force: force)
            if let deferral = machine.deferral {
                // The API held it back. Its reason does not name the
                // containers, so it is never forced from here.
                machine.cancelDeferral()
                report(
                    "The API deferred the \(plan.action.rawValue): \(deferral.reason). Nothing was stopped.",
                    error: true)
            } else if let error = machine.actionError {
                report(error, error: true)
            } else {
                report("Machine \(plan.action.rawValue) sent; \(machine.headline.lowercased()).")
            }
            monitor.refreshNow()
        }
    }

    func cancelMachine() { machinePlan = nil }

    // MARK: Cache prune

    func previewPrune(scope: String) {
        guard let report = monitor.caches.value, let readAt = monitor.caches.updatedAt else {
            self.report("The cache inventory has not been read yet.", error: true)
            return
        }
        switch RigPruneGuard.preview(scope: scope, report: report, readAt: readAt) {
        case .success(let preview): prunePreview = preview
        case .failure(let refusal): self.report(refusal.message, error: true)
        }
    }

    /// The operator confirmed `preview`: read the inventory again and prune
    /// only if it still matches.
    func confirmPrune(_ preview: RigPrunePreview) async {
        prunePreview = nil
        guard !busy else { return }
        busy = true
        defer { busy = false }
        await monitor.read(.caches)
        guard let current = monitor.caches.value, let readAt = monitor.caches.updatedAt, monitor.caches.failures == 0
        else {
            report("The cache inventory could not be read again; nothing was pruned.", error: true)
            return
        }
        switch RigPruneGuard.request(confirming: preview, current: current, readAt: readAt, now: now()) {
        case .failure(let refusal): report(refusal.message, error: true)
        case .success(let request):
            do {
                let result = try await monitor.reader.prune(request)
                lastPrune = result
                report(
                    "Pruned \(preview.scope): \(result.evictedUnits) unit(s), \(ByteFormat.string(result.freedBytes)) freed"
                        + (result.skippedInUse > 0 ? ", \(result.skippedInUse) in use skipped" : "") + ".")
            } catch {
                report("The prune failed: \(MachineModel.describe(error))", error: true)
            }
            await monitor.read(.caches)
        }
    }

    func cancelPrune() { prunePreview = nil }

    // MARK: Read-only

    func copyMachineStatus() async {
        guard !busy else { return }
        busy = true
        defer { busy = false }
        let command = RigStatusCommand.make()
        do {
            let output = try await runStatus(command)
            copy(output)
            report("Copied `micropod machine status` (\(output.split(separator: "\n").count) lines).")
        } catch {
            report("`micropod machine status` failed: \(MachineModel.describe(error))", error: true)
        }
    }

    func openLog(_ kind: RigLogs.Kind) {
        let url = RigLogs.url(kind, layout: layout)
        guard FileManager.default.fileExists(atPath: url.path) else {
            report("\(kind.title) is not there yet (\(url.lastPathComponent)).", error: kind != .incidents)
            return
        }
        open(url)
    }

    func revealLogs() {
        NSWorkspace.shared.activateFileViewerSelecting([layout.logsDirectory])
    }

    // MARK: Plumbing

    nonisolated static func openInConsole(_ url: URL) {
        let console = URL(fileURLWithPath: "/System/Applications/Utilities/Console.app")
        let configuration = NSWorkspace.OpenConfiguration()
        configuration.activates = true
        if FileManager.default.fileExists(atPath: console.path) {
            NSWorkspace.shared.open([url], withApplicationAt: console, configuration: configuration)
        } else {
            NSWorkspace.shared.open(url)
        }
    }

    /// Runs `command` with no terminal attached and returns its standard
    /// output; killed after `RigStatusCommand.timeout`.
    nonisolated static func run(_ command: RigStatusCommand) async throws -> String {
        guard FileManager.default.isExecutableFile(atPath: command.executable.path) else {
            throw MicropodError.message("\(command.executable.path) is not there")
        }
        return try await Task.detached(priority: .userInitiated) {
            let process = Process()
            process.executableURL = command.executable
            process.arguments = command.arguments
            process.environment = command.environment
            let stdout = Pipe()
            let stderr = Pipe()
            process.standardOutput = stdout
            process.standardError = stderr
            process.standardInput = FileHandle.nullDevice
            try process.run()
            let deadline = DispatchTime.now() + .seconds(Int(RigStatusCommand.timeout.components.seconds))
            let watchdog = DispatchWorkItem { if process.isRunning { process.terminate() } }
            DispatchQueue.global().asyncAfter(deadline: deadline, execute: watchdog)
            let output = stdout.fileHandleForReading.readDataToEndOfFile()
            let errors = stderr.fileHandleForReading.readDataToEndOfFile()
            process.waitUntilExit()
            watchdog.cancel()
            guard process.terminationStatus == 0 else {
                let text = String(decoding: errors, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
                throw MicropodError.message(text.isEmpty ? "exit status \(process.terminationStatus)" : text)
            }
            return String(decoding: output, as: UTF8.self)
        }.value
    }
}
