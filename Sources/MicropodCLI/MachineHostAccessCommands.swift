import Foundation
import MicropodCore
import MicropodRuntime

/// `micropod machine host-ports …` and `micropod machine host-reach …`: what
/// containers in the machine reach on this Mac (machine.json `allowHostPorts`
/// and `hostReach`, `HVFMachineHostAccess`). Each change is validated, written
/// with machine.json's atomic writer, and applies at the next machine start:
/// the command says whether one is pending and never restarts the machine.
enum MachineHostAccessCommands {
    static let hostPortsUsage = "machine host-ports [show] | allow <port>… | deny <port>… [--json]"
    static let hostReachUsage = "machine host-reach [show] | refuse | allow [--json]"

    // MARK: host-ports

    static func hostPorts(_ args: [String], client: HVFMachineClient, json: Bool) throws {
        let parsed = try parseArgs(args, boolFlags: [], valueFlags: [], commandName: "machine host-ports")
        let action = parsed.positionals.first ?? "show"
        let operands = Array(parsed.positionals.dropFirst())
        let layout = client.layout
        switch action {
        case "show", "status", "ls", "list":
            guard operands.isEmpty else { throw UsageError(message: hostPortsUsage) }
            let config = try HVFMachineConfig.load(from: layout.config)
            let status = client.status()
            let report = HVFHostPortsReport(
                config: config, state: status.state, supervisorAlive: status.supervisorAlive, file: layout.config)
            try printHostPorts(report, json: json, headline: nil)
        case "allow", "deny":
            let ports = try parsePorts(operands, action: action)
            if layout.installInProgress { throw layout.installInProgressError() }
            var updated = HVFMachineConfig()
            var added: [UInt16] = []
            var removed: [UInt16] = []
            var notes: [String] = []
            var changed = false
            try HVFMachineConfig.withConfigLock(layout) {
                let config = try HVFMachineConfig.load(from: layout.config)
                if action == "allow" {
                    do {
                        (updated, added) = try HVFMachineHostAccess.allowing(ports, in: config)
                    } catch {
                        throw UsageError(
                            message:
                                "machine host-ports allow: \(MachineCommands.withoutCode(errorMessage(error))); "
                                + "nothing was written")
                    }
                } else {
                    (updated, removed) = HVFMachineHostAccess.denying(ports, in: config)
                    notes = HVFMachineHostAccess.denyNotes(ports, after: updated, removed: removed)
                }
                changed = updated != config
                if changed {
                    try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
                    try updated.save(to: layout.config)
                }
            }
            let status = client.status()
            let report = HVFHostPortsReport(
                config: updated, state: status.state, supervisorAlive: status.supervisorAlive, file: layout.config,
                added: added, removed: removed, changed: changed, notes: notes)
            try printHostPorts(report, json: json, headline: hostPortsHeadline(action, ports, report))
        default:
            throw UsageError(message: "unknown machine host-ports action '\(action)': \(hostPortsUsage)")
        }
    }

    /// The ports `allow` and `deny` name: one or more, as separate words or
    /// comma-separated, each a TCP port number.
    static func parsePorts(_ words: [String], action: String) throws -> [UInt16] {
        let raws = words.flatMap { $0.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) } }
            .filter { !$0.isEmpty }
        guard !raws.isEmpty else {
            throw UsageError(message: "machine host-ports \(action): name at least one port (\(hostPortsUsage))")
        }
        return try raws.map { raw in
            guard let port = UInt16(raw), port > 0 else {
                throw UsageError(
                    message:
                        "machine host-ports \(action): '\(raw)' is not a TCP port (1024-65535); nothing was written")
            }
            return port
        }
    }

    static func hostPortsHeadline(_ action: String, _ ports: [UInt16], _ report: HVFHostPortsReport) -> String {
        let listed = "machine.json allowHostPorts: \(list(report.allowHostPorts))"
        if action == "allow" {
            let already = Set(ports).subtracting(report.added).sorted()
            var parts: [String] = []
            if !report.added.isEmpty { parts.append("allowed host port\(plural(report.added)) \(list(report.added))") }
            if !already.isEmpty { parts.append("host port\(plural(already)) \(list(already)) already allowed") }
            return parts.joined(separator: "; ") + " (\(report.changed ? listed : "machine.json unchanged"))"
        }
        guard !report.removed.isEmpty else { return "nothing removed (machine.json unchanged)" }
        return "denied host port\(plural(report.removed)) \(list(report.removed)) (\(listed))"
    }

    static func hostPortsLines(_ report: HVFHostPortsReport, headline: String?) -> [String] {
        var lines: [String] = []
        if let headline { lines.append(headline) }
        if headline == nil { lines.append("allowHostPorts: \(list(report.allowHostPorts)) (machine.json)") }
        lines.append("host ports:     \(report.hostPorts.summary)")
        for refusal in report.hostPorts.refused { lines.append("                \(refusal.message)") }
        lines += report.notes.map { "note: \($0)" }
        lines.append(report.applies)
        return lines
    }

    private static func printHostPorts(_ report: HVFHostPortsReport, json: Bool, headline: String?) throws {
        for warning in report.warnings { FileHandle.standardError.write(Data("warning: \(warning)\n".utf8)) }
        if json {
            try printJSON(report)
            return
        }
        for line in hostPortsLines(report, headline: headline) { print(line) }
    }

    // MARK: host-reach

    static func hostReach(_ args: [String], client: HVFMachineClient, json: Bool) throws {
        let parsed = try parseArgs(args, boolFlags: [], valueFlags: [], commandName: "machine host-reach")
        guard parsed.positionals.count <= 1 else { throw UsageError(message: hostReachUsage) }
        let action = parsed.positionals.first ?? "show"
        let layout = client.layout
        switch action {
        case "show", "status":
            let config = try HVFMachineConfig.load(from: layout.config)
            let status = client.status()
            let report = HVFHostReachReport(
                layout: layout, config: config, state: status.state, supervisorAlive: status.supervisorAlive)
            try printHostReach(report, json: json, headline: nil)
        case _ where HVFHostReachPlan.settings.contains(action):
            if layout.installInProgress { throw layout.installInProgressError() }
            let (config, updated) = try HVFMachineConfig.withConfigLock(layout) {
                let config = try HVFMachineConfig.load(from: layout.config)
                let updated = try HVFMachineHostAccess.settingHostReach(action, in: config)
                if updated != config {
                    try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
                    try updated.save(to: layout.config)
                }
                return (config, updated)
            }
            let changed = updated != config
            let status = client.status()
            let report = HVFHostReachReport(
                layout: layout, config: updated, state: status.state, supervisorAlive: status.supervisorAlive,
                changed: changed, loosened: action == "allow" && config.hostReach != "allow")
            let headline =
                changed
                ? "set hostReach to \(action) (machine.json)"
                : "hostReach is already \(action) (machine.json unchanged)"
            try printHostReach(report, json: json, headline: headline)
        default:
            throw UsageError(
                message:
                    "unknown machine host-reach setting '\(action)' (want \(HVFHostReachPlan.settings.joined(separator: " or ")), "
                    + "or show); nothing was written")
        }
    }

    static func hostReachLines(_ report: HVFHostReachReport, headline: String?) -> [String] {
        var lines: [String] = []
        if let headline { lines.append(headline) }
        let configured =
            report.configured.map { "machine.json hostReach \"\($0)\"" } ?? "not set in machine.json, which refuses"
        lines.append("host reach: \(report.setting) (\(configured))")
        lines.append("now:        \(report.now ?? "the machine is not running")")
        lines.append("next start: \(report.nextStart)")
        lines.append(report.applies)
        return lines
    }

    private static func printHostReach(_ report: HVFHostReachReport, json: Bool, headline: String?) throws {
        for warning in report.warnings { FileHandle.standardError.write(Data("warning: \(warning)\n".utf8)) }
        if json {
            try printJSON(report)
            return
        }
        for line in hostReachLines(report, headline: headline) { print(line) }
    }

    // MARK: Helpers

    private static func list(_ ports: [UInt16]) -> String {
        ports.isEmpty ? "none" : ports.map(String.init).joined(separator: ", ")
    }

    private static func plural(_ ports: [UInt16]) -> String { ports.count == 1 ? "" : "s" }

    private static func printJSON(_ value: some Encodable) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        print(String(decoding: try encoder.encode(value), as: UTF8.self))
    }
}
