import Foundation
import MicropodCore

/// `micropod runtime prune`, and the dedicated Apple runtime's share of
/// `micropod df` and `micropod machine disk`: what `RuntimeHost` keeps and
/// why. Only the root helper removes anything, over its authenticated
/// service (``IsolatedRuntimeAction/prune``); this command only asks.
enum RuntimeStorageCommands {
    static let usage = """
        usage: micropod runtime prune [--dry-run] [--json]
          Removes what the dedicated Apple runtime keeps under RuntimeHost that no record references: copies of
          the Apple container build and runtime tools that are not serving, not staged for the next restart, not
          the rollback target and not in use, abandoned staging, and temporary install copies. The runtime
          helper decides and removes; it refuses while a runtime operation or update is in flight. The command
          waits for the helper to finish, showing progress, and fails if any item could not be removed.
          --dry-run  list everything RuntimeHost keeps and why (exactly what a prune would remove now), and
                     remove nothing
        """

    static func run(_ args: [String]) async throws {
        let parsed = try parseArgs(args, boolFlags: ["--dry-run"], valueFlags: [], commandName: "runtime prune")
        guard !parsed.has("--help") else {
            print(usage)
            return
        }
        guard parsed.positionals.isEmpty else { throw UsageError(message: usage) }
        let dryRun = parsed.has("--dry-run")
        let report: IsolatedRuntimeStorageReport
        do {
            report = try await helperReport(
                prune: !dryRun,
                progress: { line in FileHandle.standardError.write(Data((line + "\n").utf8)) })
        } catch {
            // A dry run still shows what this account can measure; only the
            // helper can say what is kept, and only it removes anything.
            guard dryRun, var local = RuntimeHostStorage.localReport() else { throw error }
            local.note = error.localizedDescription + "\n" + (local.note ?? "")
            report = local
        }
        if MicropodCLI.jsonOutput {
            print(encode(report))
        } else {
            print(render(report, dryRun: dryRun))
        }
        try requireSuccess(report, dryRun: dryRun)
    }

    /// How long `prune` keeps waiting for a helper that is still removing.
    /// Removing ~10 GB of copies takes seconds to a few minutes.
    static let pruneWaitLimit: Duration = .seconds(3600)

    /// The helper's report. A prune runs in the helper, off its request
    /// path: while it removes, each reply carries its progress
    /// (`inProgress`) and the same request is asked again until the outcome
    /// comes back. A request that times out is asked again as well, as the
    /// prune goes on in the helper regardless. A helper that predates storage
    /// reporting refuses the action; it is named rather than guessed around.
    static func helperReport(
        prune: Bool,
        call: @Sendable (IsolatedRuntimeRequest) async throws -> IsolatedRuntimeStatus = {
            try await IsolatedRuntimeClient().call($0)
        },
        waitLimit: Duration = pruneWaitLimit, pollInterval: Duration = .milliseconds(250),
        progress: (String) -> Void = { _ in }
    ) async throws -> IsolatedRuntimeStorageReport {
        let request = IsolatedRuntimeRequest(action: prune ? .prune : .storage)
        let deadline = ContinuousClock.now.advanced(by: waitLimit)
        func stillWaiting() throws {
            guard ContinuousClock.now < deadline else {
                throw MicropodError.message(
                    "The runtime helper is still pruning after \(waitLimit.components.seconds / 60) minutes; it finishes "
                        + "on its own. `micropod runtime prune --dry-run` shows what remains")
            }
        }
        while true {
            let status: IsolatedRuntimeStatus
            do { status = try await call(request) } catch is RuntimeHelperTimedOut where prune {
                try stillWaiting()
                progress("Pruning: the runtime helper has not answered yet; still waiting")
                try await Task.sleep(for: pollInterval)
                continue
            }
            guard let report = status.storage else {
                throw MicropodError.message(
                    "The runtime helper cannot report or prune its storage (\(status.error ?? status.message)). "
                        + "`micropod runtime update` installs a helper that can")
            }
            guard prune, report.inProgress == true else { return report }
            progress(report.note ?? "Pruning")
            try stillWaiting()
            try await Task.sleep(for: pollInterval)
        }
    }

    /// A prune that failed to remove an item, or did not run to the end,
    /// fails the command, naming what was left and why.
    static func requireSuccess(_ report: IsolatedRuntimeStorageReport, dryRun: Bool) throws {
        guard !dryRun else { return }
        if let failed = report.failed, !failed.isEmpty {
            throw MicropodError.message(
                (report.note ?? "Could not remove \(failed.count) item(s)") + ": "
                    + failed.map { "\($0.kind) \($0.name): \($0.error)" }.joined(separator: "; "))
        }
        if report.incomplete == true { throw MicropodError.message(report.note ?? "The prune did not finish") }
        // A helper that predates `incomplete`: a note, nothing removed and
        // something reclaimable.
        if report.incomplete == nil, let note = report.note, (report.removed ?? []).isEmpty,
            report.reclaimableBytes > 0
        {
            throw MicropodError.message(note)
        }
    }

    static func render(_ report: IsolatedRuntimeStorageReport, dryRun: Bool) -> String {
        var lines: [String] = []
        let unkept = !report.complete ? "no readable record" : dryRun ? "nothing: reclaimable" : "nothing"
        let rows = report.items.map { item -> [String] in
            [
                item.kind, shortName(item.name), ByteFormat.string(item.bytes),
                item.reclaimable ? unkept : item.keptFor.joined(separator: ", "),
            ]
        }
        if !rows.isEmpty {
            lines.append(renderTable(headers: ["KIND", "NAME", "SIZE", "KEPT FOR"], rows: rows))
        }
        if let removed = report.removed {
            if removed.isEmpty {
                lines.append("Removed nothing.")
            } else {
                lines.append("Removed \(removed.count) item(s), \(ByteFormat.string(report.removedBytes ?? 0)):")
                for item in removed { lines.append("  \(item.kind) \(shortName(item.name))") }
            }
        }
        if let failed = report.failed, !failed.isEmpty {
            lines.append("Not removed:")
            for item in failed { lines.append("  \(item.kind) \(shortName(item.name)): \(item.error)") }
        }
        lines.append(
            "RuntimeHost holds \(report.complete ? "" : "at least ")\(ByteFormat.string(report.totalBytes)); "
                + "\(report.complete ? "" : "up to ")\(ByteFormat.string(report.reclaimableBytes)) reclaimable"
                + (report.truncated ? " (listing truncated)" : ""))
        if let note = report.note { lines.append(note) }
        if dryRun, report.complete, report.reclaimableBytes > 0 { lines.append("Reclaim it: micropod runtime prune") }
        return lines.joined(separator: "\n")
    }

    /// `1.5.0-<64 hex>-<UUID>` as `1.5.0-a24808cb2023-93197F49`, and a tool
    /// directory's digests as their first 12 characters.
    static func shortName(_ name: String) -> String {
        var base = name
        var incarnation = ""
        if name.count > 37, let uuid = UUID(uuidString: String(name.suffix(36))),
            uuid.uuidString == String(name.suffix(36))
        {
            base = String(name.dropLast(37))
            incarnation = "-" + uuid.uuidString.prefix(8)
        }
        let parts = base.split(separator: "-", omittingEmptySubsequences: false).map { part -> String in
            part.count == 64 && part.allSatisfy(\.isHexDigit) ? String(part.prefix(12)) : String(part)
        }
        return parts.joined(separator: "-") + incarnation
    }

    static func encode(_ report: IsolatedRuntimeStorageReport) -> String {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        return (try? encoder.encode(report)).map { String(decoding: $0, as: UTF8.self) } ?? "{}"
    }

    // MARK: df and machine disk

    /// `micropod df`'s dedicated-runtime section: the helper's report, else
    /// what this account can measure itself. Nil when there is no
    /// dedicated runtime on this Mac.
    static func dfReport() async -> (report: IsolatedRuntimeStorageReport, source: String)? {
        var info = stat()
        guard lstat(IsolatedRuntimePolicy.root.path, &info) == 0 else { return nil }
        if let report = try? await helperReport(prune: false) { return (report, "helper") }
        return RuntimeHostStorage.localReport().map { ($0, "local") }
    }

    static func dfJSON(_ report: IsolatedRuntimeStorageReport, source: String) -> [String: Any] {
        var payload =
            ((try? JSONSerialization.jsonObject(with: JSONEncoder().encode(report))) as? [String: Any]) ?? [:]
        payload["root"] = IsolatedRuntimePolicy.root.path
        payload["source"] = source
        return payload
    }

    static func dfText(_ report: IsolatedRuntimeStorageReport, source: String) -> String {
        var byKind: [String: (bytes: Int64, count: Int, reclaimable: Int64)] = [:]
        var order: [String] = []
        for item in report.items {
            if byKind[item.kind] == nil { order.append(item.kind) }
            var entry = byKind[item.kind] ?? (0, 0, 0)
            entry.bytes += item.bytes
            entry.count += 1
            if item.reclaimable { entry.reclaimable += item.bytes }
            byKind[item.kind] = entry
        }
        let rows = order.map { kind -> [String] in
            let entry = byKind[kind]!
            return [kind, ByteFormat.string(entry.bytes), "\(entry.count)", ByteFormat.string(entry.reclaimable)]
        }
        var lines = ["DEDICATED APPLE RUNTIME (\(IsolatedRuntimePolicy.root.path))"]
        if !rows.isEmpty {
            lines.append(renderTable(headers: ["TYPE", "SIZE", "COUNT", "RECLAIMABLE"], rows: rows))
        }
        let bound = report.complete ? "" : "up to "
        lines.append(
            "Reclaimable in RuntimeHost: \(bound)\(ByteFormat.string(report.reclaimableBytes)) of "
                + "\(ByteFormat.string(report.totalBytes))")
        if source == "local", let note = report.note { lines.append(note) }
        if report.reclaimableBytes > 0 { lines.append("Cleanup: micropod runtime prune [--dry-run]") }
        return lines.joined(separator: "\n")
    }

    /// `micropod machine disk`'s line, measured here without asking the
    /// helper (only the world-readable parts).
    static func diskLine() -> String? {
        guard let report = RuntimeHostStorage.localReport(), report.totalBytes > 0 else { return nil }
        let copies = report.items.filter { $0.kind == IsolatedRuntimeStorageReport.Kind.appleRuntime }.count
        return "dedicated Apple runtime (outside the machine): at least \(ByteFormat.string(report.totalBytes)) in "
            + "RuntimeHost, \(copies) Apple build cop\(copies == 1 ? "y" : "ies"); "
            + "`micropod runtime prune --dry-run` shows what is reclaimable"
    }
}
