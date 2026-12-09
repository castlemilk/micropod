import Darwin
import Foundation

/// The app is neither release the upgrade knows: something else replaced it
/// (a Sparkle install on quit, a person). Retrying cannot change that.
struct RigUnidentifiedApp: LocalizedError {
    let message: String
    var errorDescription: String? { message }
}

extension RigUpgradeEngine {
    // MARK: Drain

    func drain(_ journal: inout RigUpgradeJournal) async throws {
        // A resume after the outcome was recorded: an undrained one still
        // refuses, whatever happened between recording it and refusing.
        if let decided = journal.drain {
            guard decided.isDrained || journal.options.forceUndrained else {
                throw MicropodError.message(
                    "Cuttlefish did not drain this rig (\(decided.rawValue)). Retry once Cuttlefish drains, or pass "
                        + "--force-undrained to interrupt its jobs without one.")
            }
            return
        }
        if journal.options.alreadyDrained {
            journal.drain = .alreadyDrained
            journal.notes.append("Host was declared already drained (--already-drained); skipping coordinator drain.")
            try save(&journal)
            return
        }
        for other in environment.otherCoordinators() {
            let note = "A Cuttlefish coordinator at \(other) belongs to another account and is not asked to drain."
            environment.log(note)
            if !journal.notes.contains(note) { journal.notes.append(note) }
        }
        guard environment.drain.isConfigured() else {
            journal.drain = .skipped
            journal.notes.append("No Cuttlefish rig coordinator is configured for this account; nothing was drained.")
            try save(&journal)
            return
        }
        if journal.drainStartedAt == nil {
            // Intent before the first request: a reply can be lost after
            // Cuttlefish took the hold.
            try ledger.add(journal.drainSpec)
            journal.drainStartedAt = environment.now()
            journal.drainRequested = true
            try save(&journal)
        }
        let started = journal.drainStartedAt ?? environment.now()
        let deadline = started.addingTimeInterval(journal.options.drainTimeout)
        var last: RigDrainReply = RigDrainReply(.draining, reason: "no answer yet")
        var unavailableSince: Date?
        var outcome: RigUpgradeJournal.DrainOutcome?
        while outcome == nil {
            let reply = await environment.drain.drain(journal.drainSpec)
            last = reply
            if [.draining, .drained].contains(reply.state) { try? ledger.acknowledge(journal.drainSpec) }
            switch reply.state {
            case .drained:
                journal.drain = .drained
                journal.notes.append("Cuttlefish drained in \(Int(environment.now().timeIntervalSince(started))) s.")
                try save(&journal)
                return
            case .incompatible:
                outcome = .incompatible
                continue
            case .unavailable:
                let since = unavailableSince ?? environment.now()
                unavailableSince = since
                if environment.now().timeIntervalSince(since) >= Self.unavailableGrace {
                    outcome = .unavailable
                    continue
                }
            case .draining, .refused:
                unavailableSince = nil
            }
            try environment.checkpoint("draining:poll")
            if environment.now() >= deadline {
                switch last.state {
                case .draining: outcome = .timedOut
                case .unavailable: outcome = .unavailable
                default: outcome = .refused
                }
                continue
            }
            try await environment.sleep(.seconds(2))
        }
        let result = outcome ?? .refused
        journal.drain = result
        let detail = last.reason ?? last.state.rawValue
        if result == .timedOut {
            journal.notes.append(
                "Cuttlefish held the rig but had not drained after \(Int(journal.options.drainTimeout)) s "
                    + "(\(detail)); work still running was interrupted.")
            try save(&journal)
            return
        }
        let message = "Cuttlefish did not drain this rig (\(result.rawValue): \(detail))"
        guard journal.options.forceUndrained else {
            try save(&journal)
            throw MicropodError.message(
                message + ". Retry once Cuttlefish drains, or pass --force-undrained to interrupt its jobs without one."
            )
        }
        journal.notes.append(message + "; --force-undrained: its jobs are interrupted without a hand-back.")
        try save(&journal)
    }

    /// Releases this journal's drain if it was ever requested. A release the
    /// coordinator rejects ends the drain only when Cuttlefish never
    /// acknowledged it (an older Cuttlefish rejects every call); otherwise
    /// the close may be transient and the ledger keeps it for a retry.
    func releaseDrain(_ journal: inout RigUpgradeJournal) async {
        guard journal.drainRequested, !journal.drainReleased else { return }
        do {
            let outcome = try await environment.drain.release(journal.drainSpec)
            if outcome == .rejected {
                guard journal.drain == .incompatible, !ledger.isAcknowledged(journal.drainSpec) else {
                    throw MicropodError.message("Cuttlefish closed the release without answering")
                }
            }
            journal.drainReleased = true
            try? ledger.remove(journal.drainSpec)
        } catch {
            journal.notes.append(
                "Cuttlefish's drain was not released (\(Self.describe(error))). Cuttlefish lets go of it after two "
                    + "minutes without a heartbeat; the next upgrade or `micropod update recover --rig` releases it.")
        }
        try? save(&journal)
    }

    /// Releases drains earlier upgrades left outstanding; `keeping` is the
    /// running upgrade's own.
    func releaseOutstandingDrains(keeping current: RigDrainSpec?) async -> [String] {
        var notes: [String] = []
        for entry in ledger.entries() where entry.spec != current {
            let spec = entry.spec
            if environment.now().timeIntervalSince(spec.createdAt) > RigDrainLedger.retention {
                try? ledger.remove(spec)
                continue
            }
            do {
                let outcome = try await environment.drain.release(spec)
                if outcome == .rejected, entry.acknowledged {
                    throw MicropodError.message("Cuttlefish closed the release without answering")
                }
                try? ledger.remove(spec)
                notes.append("Released the drain of rig upgrade \(spec.operation.uuidString).")
            } catch {
                notes.append("The drain of rig upgrade \(spec.operation.uuidString) is still outstanding.")
            }
        }
        return notes
    }

    // MARK: Before disruption

    func verifyBeforeDisruption(_ journal: RigUpgradeJournal) throws {
        let app = URL(fileURLWithPath: journal.appPath)
        let staged = URL(fileURLWithPath: journal.stagedBundle)
        guard journal.source.matches(app) else {
            throw MicropodError.message("The installed app changed after the upgrade was prepared")
        }
        guard journal.target.matches(staged) else {
            throw MicropodError.message(
                "The staged \(journal.target.version) release changed after it was verified; it was not installed")
        }
        try environment.verifier.verifyApp(staged)
        guard journal.target.matches(URL(fileURLWithPath: journal.targetPayload)) else {
            throw MicropodError.message("The \(journal.target.version) service payload changed after it was verified")
        }
        for file in journal.files where Self.digest(file.replacement) != file.replacementSHA256 {
            throw MicropodError.message("The replacement for \(file.installed) changed after it was verified")
        }
        try refuseConcurrentUpdates()
    }

    /// The Sparkle updater and runtime maintenance replace parts of what this
    /// upgrade stops; neither may be in flight.
    func refuseConcurrentUpdates() throws {
        guard !environment.runtimeMaintenance() else {
            throw MicropodError.message(
                "Runtime maintenance holds the runtime's admission gate; let it finish or run "
                    + "`micropod runtime recover` first")
        }
        if let installer = environment.desktopInstaller() {
            throw MicropodError.message(
                "Sparkle's installer is running for Micropod (\(installer)); let it finish first")
        }
        let receipt: UpdateContinuityReceipt?
        do {
            receipt = try layout.desktopUpdates.read()
        } catch {
            throw MicropodError.message(
                "The desktop update transaction cannot be read (\(Self.describe(error))); "
                    + "reconcile it with `micropod update recover` first")
        }
        if let receipt, !receipt.isTerminal {
            throw MicropodError.message(
                "A desktop update to \(receipt.targetVersion) is \(receipt.phase.rawValue); "
                    + "finish or reconcile it with `micropod update recover` first")
        }
    }

    // MARK: Forward steps

    func stopAll(_ journal: RigUpgradeJournal) async throws {
        try await environment.app.stop(URL(fileURLWithPath: journal.appPath), timeout: .seconds(20))
        try checkpoint(journal, "stopped-app")
        for service in journal.services {
            try await environment.launch.bootout(service.label)
            try checkpoint(journal, "bootout:" + service.id)
        }
    }

    func swapApp(_ journal: RigUpgradeJournal) throws {
        let app = URL(fileURLWithPath: journal.appPath)
        let staged = URL(fileURLWithPath: journal.stagedBundle)
        if journal.target.matches(app) { return }
        guard journal.source.matches(app) else {
            throw RigUnidentifiedApp(
                message: "\(app.path) is neither \(journal.source.version) nor \(journal.target.version): something "
                    + "else replaced it after the upgrade was prepared")
        }
        guard journal.target.matches(staged) else {
            throw MicropodError.message("The staged \(journal.target.version) bundle changed; it was not installed")
        }
        try environment.verifier.verifyApp(staged)
        if journal.appIsSymlink {
            try Self.atomicSymlinkSwap(target: staged.path, at: app)
        } else {
            try environment.swap(staged, app)
        }
        try checkpoint(journal, "swapped-app")
        guard journal.target.matches(app) else {
            throw MicropodError.message("The swap did not install \(journal.target.version)")
        }
    }

    func installFiles(_ journal: RigUpgradeJournal) throws {
        for file in journal.files {
            if Self.digest(file.installed) == file.replacementSHA256 { continue }
            guard Self.digest(file.replacement) == file.replacementSHA256 else {
                throw MicropodError.message("The replacement for \(file.installed) changed; it was not installed")
            }
            try Self.install(
                URL(fileURLWithPath: file.replacement), at: URL(fileURLWithPath: file.installed), mode: file.mode)
            try checkpoint(journal, "installed:" + URL(fileURLWithPath: file.installed).lastPathComponent)
        }
    }

    func startAll(_ journal: inout RigUpgradeJournal) async throws {
        for service in journal.services where service.wasLoaded {
            try await environment.launch.bootstrap(URL(fileURLWithPath: service.plist), label: service.label)
            try checkpoint(journal, "bootstrap:" + service.id)
        }
        if journal.appWasRunning {
            // What the launch came to, with times, is kept whatever it was:
            // `update status` reports it (RigUpgradeJournal.appLaunch).
            let started = environment.now()
            do {
                let happened = try await environment.app.launch(
                    URL(fileURLWithPath: journal.appPath), controlSocket: journal.options.appControlSocket,
                    budget: Self.launchBudget(journal, restoring: false))
                journal.appLaunch = Self.appLaunchRecord(journal.target.version, at: started, happened)
                try save(&journal)
            } catch let interruption as RigUpgradeInterruption {
                throw interruption
            } catch {
                // The detail (what the app wrote, the paths) stays in the
                // journal; the error, reported beyond this Mac, is the
                // failure's closed words.
                let detail = (error as? RigAppLaunchFailure)?.detail ?? Self.describe(error)
                journal.appLaunch = Self.appLaunchRecord(journal.target.version, at: started, detail)
                try? save(&journal)
                throw error
            }
            try checkpoint(journal, "launched-app")
        }
        if journal.hvfInstalled {
            try await environment.hvf.activate(
                force: journal.options.forceUndrained || journal.options.alreadyDrained,
                drainTimeout: journal.options.drainTimeout)
            try checkpoint(journal, "activated-hvf")
        }
    }

    /// How long a launch of the app may take in all: the health gate's
    /// timeout (120 s by default), and at most 60 s when a rollback
    /// restores the release that ran before, as its own gate.
    static func launchBudget(_ journal: RigUpgradeJournal, restoring: Bool) -> Duration {
        let seconds = max(10, journal.options.healthTimeout)
        return .milliseconds(Int64((restoring ? min(seconds, 60) : seconds) * 1000))
    }

    /// `2026-12-09T10:23:24Z 0.19.0: <what happened>`.
    static func appLaunchRecord(_ version: String, at date: Date, _ happened: String) -> String {
        ISO8601DateFormatter().string(from: date) + " " + version + ": " + happened
    }

    func verify(_ journal: inout RigUpgradeJournal) async throws {
        let expectation = expectation(journal, restoring: false)
        let report = try await gate(expectation, timeout: journal.options.healthTimeout)
        for note in report.notes where !journal.notes.contains(note) { journal.notes.append(note) }
        if let image = journal.baseline.smokeImage {
            guard report.runtimeAvailable else {
                throw MicropodError.message(
                    "The Apple runtime is not available on \(journal.target.version), though the smoke container "
                        + "ran before the upgrade")
            }
            try await environment.health.smoke(expectation, image: image)
            journal.notes.append("A \(image) smoke container ran and was removed on \(journal.target.version).")
        }
        try save(&journal)
    }

    func gate(_ expectation: RigHealthExpectation, timeout: TimeInterval) async throws -> RigHealthReport {
        let deadline = environment.now().addingTimeInterval(timeout)
        while true {
            let report = await environment.health.check(expectation)
            if report.healthy { return report }
            if environment.now() >= deadline {
                throw MicropodError.message(
                    "\(expectation.version) did not pass its health gate within \(Int(timeout)) s: "
                        + report.failures.joined(separator: "; "))
            }
            try await environment.sleep(.seconds(1))
        }
    }

    func complete(_ journal: inout RigUpgradeJournal) async throws {
        journal.notes += keepPrevious(journal)
        try checkpoint(journal, "kept-previous")
        await releaseDrain(&journal)
        try checkpoint(journal, "released-drain")
        for note in collectGarbage(journal) where !journal.notes.contains(note) { journal.notes.append(note) }
        var summary =
            "Micropod \(journal.target.version) replaced \(journal.source.version): the app with its CLI and MCP"
        let replaced = journal.services.map(\.id)
        if !replaced.isEmpty { summary += ", " + replaced.joined(separator: ", ") }
        summary += ". Drain: \(journal.drain?.rawValue ?? "skipped")."
        if journal.dedicatedRuntime { summary += " " + Self.dedicatedNote }
        journal.reason = summary
        try transition(&journal, to: .completed)
    }

    // MARK: Rollback

    /// Restores what it can, step by step, and always starts the services
    /// that were loaded and the app that was running before it reports what
    /// it could not restore. A failure that retrying might fix is retried by
    /// the next run; one it cannot (an app neither release knows) ends in
    /// recoveryRequired at once.
    func rollBack(_ journal: inout RigUpgradeJournal) async throws -> RigUpgradeJournal {
        var problems: [String] = []
        var permanent = false
        var health = ""
        func step(_ name: String, _ body: () async throws -> Void) async throws {
            do {
                try await body()
            } catch let interruption as RigUpgradeInterruption {
                throw interruption
            } catch let error as RigUnidentifiedApp {
                permanent = true
                problems.append(error.message)
            } catch {
                problems.append("\(name): \(Self.describe(error))")
            }
        }
        try await whileHeld(journal) {
            try await step("stopping the app") {
                try await environment.app.stop(URL(fileURLWithPath: journal.appPath), timeout: .seconds(20))
                try checkpoint(journal, "stopped-app")
            }
            for service in journal.services {
                try await step("booting out \(service.label)") {
                    try await environment.launch.bootout(service.label)
                    try checkpoint(journal, "bootout:" + service.id)
                }
            }
            try await step("restoring the app") { try restoreApp(journal) }
            for file in journal.files.reversed() {
                try await step("restoring \(file.installed)") { try restore(file, journal) }
            }
            if journal.hvfInstalled {
                try await step("rolling back HVF payload") {
                    try await environment.hvf.rollback(fromVersion: journal.target.version, force: true)
                    try checkpoint(journal, "rolled-back-hvf")
                }
            }
            problems += try await startAllBestEffort(journal)
            guard problems.isEmpty else { return }
            do {
                _ = try await gate(
                    expectation(journal, restoring: true), timeout: min(journal.options.healthTimeout, 60))
            } catch let interruption as RigUpgradeInterruption {
                throw interruption
            } catch {
                health =
                    " The restored \(journal.source.version) did not pass its own health gate: \(Self.describe(error))"
            }
        }
        let dedicated = journal.dedicatedRuntime ? " " + Self.dedicatedNote : ""
        if problems.isEmpty {
            await releaseDrain(&journal)
            journal.reason =
                "Rolled back to \(journal.source.version): \(journal.failure ?? "the upgrade failed")." + health
                + dedicated
            try transition(&journal, to: .rolledBack)
            return journal
        }
        let summary = problems.joined(separator: "; ")
        journal.notes.append("Rollback run \(journal.attempts): \(summary)")
        guard permanent || journal.attempts >= Self.maximumAttempts else {
            try? save(&journal)
            throw MicropodError.message("Rollback did not finish (\(summary)); the next run resumes it")
        }
        journal.reason =
            "Rollback could not restore everything after \(journal.failure ?? "the upgrade failed"): \(summary). "
            + "Services and the app were started as they are; `micropod update recover --rig` retries." + dedicated
        journal.phase = .recoveryRequired
        await releaseDrain(&journal)
        try save(&journal)
        return journal
    }

    func restoreApp(_ journal: RigUpgradeJournal) throws {
        let app = URL(fileURLWithPath: journal.appPath)
        let staged = URL(fileURLWithPath: journal.stagedBundle)
        if journal.source.matches(app) { return }
        if journal.appIsSymlink {
            guard let previousTarget = journal.previousSymlinkTarget else {
                throw RigUnidentifiedApp(
                    message: "No recorded previous symlink target for \(app.path); leaving it as it is")
            }
            let previousURL = URL(fileURLWithPath: previousTarget)
            guard journal.source.matches(previousURL) else {
                throw RigUnidentifiedApp(
                    message: "Previous symlink target \(previousTarget) is no longer \(journal.source.version); "
                        + "leaving \(app.path) as it is")
            }
            try Self.atomicSymlinkSwap(target: previousTarget, at: app)
            try checkpoint(journal, "swapped-back")
            guard journal.source.matches(app) else {
                throw MicropodError.message("The symlink restore did not restore \(journal.source.version)")
            }
            return
        }
        guard journal.target.matches(app), journal.source.matches(staged) else {
            throw RigUnidentifiedApp(
                message: "Neither \(app.path) nor \(staged.path) is the previous \(journal.source.version) app; "
                    + "both are kept as they are")
        }
        try environment.swap(staged, app)
        try checkpoint(journal, "swapped-back")
        guard journal.source.matches(app) else {
            throw MicropodError.message("The swap back did not restore \(journal.source.version)")
        }
    }

    func restore(_ file: RigFileReplacement, _ journal: RigUpgradeJournal) throws {
        let installed = URL(fileURLWithPath: file.installed)
        if let backup = file.backup {
            if Self.digest(file.installed) == file.backupSHA256 { return }
            guard Self.digest(backup) == file.backupSHA256 else {
                throw MicropodError.message("The saved copy of \(file.installed) changed; it was not restored")
            }
            try Self.install(URL(fileURLWithPath: backup), at: installed, mode: file.mode)
        } else {
            var info = stat()
            guard lstat(installed.path, &info) == 0 else { return }
            try RuntimeDurableFile.remove(installed)
        }
        try checkpoint(journal, "restored:" + installed.lastPathComponent)
    }

    /// Bootstraps every job that was loaded and relaunches the app if it was
    /// running, whatever fails along the way; returns what failed.
    func startAllBestEffort(_ journal: RigUpgradeJournal) async throws -> [String] {
        var problems: [String] = []
        for service in journal.services where service.wasLoaded {
            do {
                try await environment.launch.bootstrap(URL(fileURLWithPath: service.plist), label: service.label)
                try checkpoint(journal, "bootstrap:" + service.id)
            } catch let interruption as RigUpgradeInterruption {
                throw interruption
            } catch {
                problems.append("starting \(service.label): \(Self.describe(error))")
            }
        }
        if journal.appWasRunning {
            do {
                _ = try await environment.app.launch(
                    URL(fileURLWithPath: journal.appPath), controlSocket: journal.options.appControlSocket,
                    budget: Self.launchBudget(journal, restoring: true))
                try checkpoint(journal, "launched-app")
            } catch let interruption as RigUpgradeInterruption {
                throw interruption
            } catch {
                problems.append("launching the app: \(Self.describe(error))")
            }
        }
        return problems
    }

    /// The gate for the target release, or, `restoring`, for the release a
    /// rollback brings back.
    func expectation(_ journal: RigUpgradeJournal, restoring: Bool) -> RigHealthExpectation {
        let identity = restoring ? journal.source : journal.target
        return RigHealthExpectation(
            operation: journal.operation, version: identity.version, revision: identity.revision,
            appRunning: journal.appWasRunning, appControlSocket: journal.options.appControlSocket,
            sockets: journal.baseline.sockets, connectPort: journal.options.connectPort,
            connectRequired: journal.baseline.connectAnswered,
            connectVersionGated: journal.baseline.connectReplaced,
            components: gatePlan(journal, restoring: restoring).required)
    }

    /// What the gate requires of the components it reads from Ping, judged
    /// on what this host ran before the upgrade:
    ///
    /// - a retained service (`docker-shim`, `shared-fs`) whose launchd job
    ///   was loaded and that Ping reported running must run again: at the
    ///   target, or after a rollback at the release it ran before. That need
    ///   not be the app's: only a rig upgrade moves a retained record, so a
    ///   host installed another way keeps an older one;
    /// - the hvf machine, if Ping reported it running, must run again: at
    ///   the target when this upgrade installs its payload, else at the
    ///   release it ran before.
    ///
    /// A service whose job was not loaded is one this host does not run (an
    /// hvf rig's engine serves the Docker endpoint itself, and its
    /// docker-shim job stays disabled), and one that was not running cannot
    /// be required to run now. `ungated` says why for each.
    func gatePlan(_ journal: RigUpgradeJournal, restoring: Bool) -> (
        required: [RigComponentExpectation], ungated: [String]
    ) {
        let observed = journal.baseline.observed
        func before(_ name: String) -> RigObservedComponent? { observed?.first { $0.name == name } }
        var required: [RigComponentExpectation] = []
        var ungated: [String] = []
        for id in journal.baseline.retainedComponents {
            guard let service = journal.services.first(where: { $0.id == id }) else { continue }
            guard service.wasLoaded else {
                ungated.append(
                    "\(id) is not health-gated: its launchd job \(service.label) was not loaded before the upgrade, "
                        + "so this rig does not run it. Its record still moves to \(journal.target.version), which "
                        + "is what it would start if the job were loaded later.")
                continue
            }
            let seen = before(id)
            // Journals written before `observed` was kept: loaded is all
            // that is known.
            if observed != nil, seen?.state != "running" {
                ungated.append(
                    "\(id) is not health-gated: its launchd job \(service.label) was loaded, but Ping reported it "
                        + "\(seen?.state ?? "unreported") before the upgrade, so the gate does not require it to run "
                        + "now.")
                continue
            }
            let log = layout.servicesRoot.appendingPathComponent(id + ".log").path
            required.append(
                RigComponentExpectation(
                    name: id,
                    version: restoring ? seen?.version ?? journal.source.version : journal.target.version,
                    remedy: "it ran before the upgrade from launchd job \(service.label); its log is \(log)"))
        }
        if let machine = before("hvf-machine"), machine.state == "running" {
            required.append(
                RigComponentExpectation(
                    name: machine.name,
                    version: !restoring && journal.hvfInstalled ? journal.target.version : machine.version,
                    remedy: "it ran before the upgrade; `micropod machine status` says why it does not now"))
        }
        return (required, ungated)
    }
}
