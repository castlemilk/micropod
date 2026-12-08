import Foundation
import MicropodCore
import MicropodRuntime

/// `micropod cache policy`'s eviction flags: the janitor's caps, watermarks,
/// live trim, schedule and protected scopes (`HVFMachineCachePolicy.Eviction`).
/// Every knob takes `default`, which drops it from machine.json so its
/// default applies again.
extension MachineCommands {
    static let evictionValueFlags: Set<String> = [
        "--unit-cap", "--low-water", "--target-free", "--live-trim", "--live-trim-idle", "--cap-idle",
        "--janitor-interval",
        "--janitor-budget", "--protect-scopes", "--scope-cap", "--scope-priority", "--tool-cap", "--tool-live-trim",
    ]

    /// `policy` with the eviction flags in `parsed` applied (validated with
    /// the rest of the policy by `applyPolicyFlags`).
    static func applyEvictionFlags(_ parsed: ParsedArgs, to policy: inout HVFMachineCachePolicy) throws {
        guard evictionValueFlags.contains(where: { parsed.value($0) != nil }) else { return }
        var e = policy.eviction ?? HVFMachineCachePolicy.Eviction()
        func usage(_ text: String) -> UsageError { UsageError(message: "machine cache policy: \(text)") }
        func isDefault(_ raw: String) -> Bool {
            ["default", "reset"].contains(raw.trimmingCharacters(in: .whitespaces).lowercased())
        }
        func percent(_ raw: String, _ flag: String) throws -> Int {
            let text = raw.trimmingCharacters(in: .whitespaces)
            guard let pct = Int(text.hasSuffix("%") ? String(text.dropLast()) : text) else {
                throw usage("\(flag) wants a percentage such as 50%, got '\(raw)'")
            }
            return pct
        }
        func seconds(_ raw: String, _ flag: String) throws -> Int {
            do {
                return Int(try CacheCommands.parseDurationSeconds(raw, flag: flag))
            } catch {
                throw usage("\(flag) wants a duration such as 6h, 30m or 90s, or default, got '\(raw)'")
            }
        }
        func toggle(_ raw: String, _ flag: String) throws -> Bool {
            switch raw.trimmingCharacters(in: .whitespaces).lowercased() {
            case "on", "true", "yes", "1": return true
            case "off", "false", "no", "0": return false
            default: throw usage("\(flag) wants on, off or default, got '\(raw)'")
            }
        }
        /// `key=value` pairs, from repeated flags or comma lists.
        func pairs(_ flag: String) throws -> [(String, String)] {
            try parsed.values(flag).flatMap { $0.split(separator: ",") }.map { item in
                let parts = item.split(separator: "=", maxSplits: 1).map {
                    $0.trimmingCharacters(in: .whitespaces)
                }
                guard parts.count == 2, !parts[0].isEmpty, !parts[1].isEmpty else {
                    throw usage("\(flag) wants NAME=VALUE (several separated by commas), got '\(item)'")
                }
                return (parts[0], parts[1])
            }
        }
        func off(_ raw: String) -> Bool { ["off", "none", "0"].contains(raw.lowercased()) }

        if let raw = parsed.value("--unit-cap") {
            let text = raw.trimmingCharacters(in: .whitespaces)
            if isDefault(text) {
                (e.unitCapPct, e.unitCapBytes) = (nil, nil)
            } else if off(text) {
                (e.unitCapPct, e.unitCapBytes) = (0, nil)
            } else if text.hasSuffix("%") {
                (e.unitCapPct, e.unitCapBytes) = (try percent(text, "--unit-cap"), nil)
            } else {
                (e.unitCapPct, e.unitCapBytes) = (nil, try parseCacheSizeBytes(text, flag: "--unit-cap"))
            }
        }
        if let raw = parsed.value("--low-water") {
            e.lowWaterPct = isDefault(raw) ? nil : try percent(raw, "--low-water")
        }
        if let raw = parsed.value("--target-free") {
            e.targetFreeBytes =
                isDefault(raw) || raw.lowercased() == "auto" ? nil : try parseCacheSizeBytes(raw, flag: "--target-free")
        }
        if let raw = parsed.value("--live-trim") {
            e.liveTrim = isDefault(raw) ? nil : try toggle(raw, "--live-trim")
        }
        if let raw = parsed.value("--live-trim-idle") {
            e.liveTrimIdleSeconds = isDefault(raw) ? nil : try seconds(raw, "--live-trim-idle")
        }
        if let raw = parsed.value("--cap-idle") {
            e.capIdleSeconds = isDefault(raw) ? nil : try seconds(raw, "--cap-idle")
        }
        if let raw = parsed.value("--janitor-interval") {
            e.intervalSeconds = isDefault(raw) ? nil : try seconds(raw, "--janitor-interval")
        }
        if let raw = parsed.value("--janitor-budget") {
            e.passBudgetSeconds = isDefault(raw) ? nil : try seconds(raw, "--janitor-budget")
        }
        if let raw = parsed.value("--protect-scopes") {
            let scopes = raw.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }.filter {
                !$0.isEmpty
            }
            e.protectedScopes = scopes == ["none"] || isDefault(raw) ? nil : scopes
        }
        var scopeOverrides = e.scopes ?? [:]
        for (scope, value) in try pairs("--scope-cap") {
            var o = scopeOverrides[scope] ?? .init()
            o.capBytes = isDefault(value) || off(value) ? nil : try parseCacheSizeBytes(value, flag: "--scope-cap")
            scopeOverrides[scope] = o
        }
        for (scope, value) in try pairs("--scope-priority") {
            var o = scopeOverrides[scope] ?? .init()
            if isDefault(value) {
                o.priority = nil
            } else {
                guard let priority = Int(value) else {
                    throw usage(
                        "--scope-priority wants SCOPE=N (-100 to 100) or SCOPE=default, got '\(scope)=\(value)'")
                }
                o.priority = priority
            }
            scopeOverrides[scope] = o
        }
        scopeOverrides = scopeOverrides.filter { !$0.value.isEmpty }
        e.scopes = scopeOverrides.isEmpty ? nil : scopeOverrides
        var toolOverrides = e.tools ?? [:]
        for (kind, value) in try pairs("--tool-cap") {
            var o = toolOverrides[kind] ?? .init()
            o.capBytes = isDefault(value) || off(value) ? nil : try parseCacheSizeBytes(value, flag: "--tool-cap")
            toolOverrides[kind] = o
        }
        for (kind, value) in try pairs("--tool-live-trim") {
            var o = toolOverrides[kind] ?? .init()
            o.liveTrim = isDefault(value) ? nil : try toggle(value, "--tool-live-trim")
            toolOverrides[kind] = o
        }
        toolOverrides = toolOverrides.filter { !$0.value.isEmpty }
        e.tools = toolOverrides.isEmpty ? nil : toolOverrides
        policy.eviction = e.isEmpty ? nil : e
    }

    /// The `eviction:` block of `machine cache policy`: every knob, its value,
    /// whether it is the default or set in machine.json, and its flag.
    static func evictionLines(_ policy: HVFMachineCachePolicy) -> [String] {
        let settings = policy.evictionSettings
        let keyWidth = settings.map(\.key.count).max() ?? 0
        let valueWidth = settings.map { $0.value.count }.max() ?? 0
        func pad(_ text: String, _ width: Int) -> String {
            text.count >= width ? text : text + String(repeating: " ", count: width - text.count)
        }
        var lines = ["eviction:        (the janitor; `default` restores a knob)"]
        for s in settings {
            lines.append(
                "  \(pad(s.key, keyWidth))  \(pad(s.value, valueWidth))  [\(s.source)]  \(s.flag): \(s.meaning)")
        }
        return lines
    }
}
