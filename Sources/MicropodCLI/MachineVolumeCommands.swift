import Foundation
import MicropodCore
import MicropodRuntime

/// `micropod machine volume …` — manage additional host Virtio-FS shares and
/// per-project / per-GitHub-runner volume grants on the shared HVF machine.
enum MachineVolumeCommands {
    static let helpText = """
        micropod machine volume — host shares and per-project / per-GitHub-runner volume grants

        Usage:
          micropod machine volume ls [--json]
          micropod machine volume share add <name> <host-path> [--guest-path <path>] [--ro]
                                            [--default-access deny|ro|rw] [--required] [--json]
          micropod machine volume share rm <name> [--force] [--json]
          micropod machine volume share ls [--json]
          micropod machine volume grant <id> --source <share:<name>[/sub]|volume:<name>[/sub]|/path>
                                        [--target <container-path>] [--auto-mount]
                                        [--ro | --rw] [--untrusted-ro | --no-untrusted-ro]
                                        [--trust any|trusted]
                                        [--runner <pat>]... [--project <pat>]... [--scope <pat>]...
                                        [--label <k=pat>]... [--name <pat>]...
                                        [--env <KEY=VALUE>]... [--json]
          micropod machine volume revoke <id> [--json]
          micropod machine volume explain [--runner <repo>] [--project <proj>] [--scope <scope>]
                                          [--label <k=v>]... [--name <container>]
                                          [--trust trusted|untrusted] [--json]

        Notes:
          • Adding a new host share updates machine.json and volumes-policy.json; run
            `micropod machine restart` once so micropod-vmm attaches the new Virtio-FS device.
          • Grants, revocations, and named Docker volume mounts hot-reload within ~2s with
            zero VM restart.
          • --runner matches io.micropod.runner, io.micropod.github.repository, github.repository,
            and Cuttlefish's cuttle.owner runner-pool directory (normalizing '/' <-> '_').
          • By default, untrusted containers (e.g. untrusted PR runners) are downgraded to
            read-only unless --no-untrusted-ro is explicitly set.
        """

    static func run(_ args: [String], client: HVFMachineClient, json: Bool) async throws {
        guard let sub = args.first else {
            try await list(client: client, json: json)
            return
        }
        let rest = Array(args.dropFirst())
        switch sub {
        case "ls", "list", "show":
            _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine volume ls")
            try await list(client: client, json: json)
        case "share", "shares":
            try await share(rest, client: client, json: json)
        case "grant", "add":
            try grant(rest, client: client, json: json)
        case "revoke", "rm", "remove":
            try revoke(rest, client: client, json: json)
        case "explain":
            try explain(rest, client: client, json: json)
        case "help", "-h", "--help":
            print(helpText)
        default:
            throw UsageError(
                message: "machine volume: unknown subcommand '\(sub)' (try: ls, share, grant, revoke, explain)")
        }
    }

    // MARK: - share add|rm|ls

    private static func share(_ args: [String], client: HVFMachineClient, json: Bool) async throws {
        guard let sub = args.first else {
            try await listShares(client: client, json: json)
            return
        }
        let rest = Array(args.dropFirst())
        switch sub {
        case "ls", "list":
            _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine volume share ls")
            try await listShares(client: client, json: json)
        case "add":
            try shareAdd(rest, client: client, json: json)
        case "rm", "remove":
            try shareRemove(rest, client: client, json: json)
        default:
            throw UsageError(message: "machine volume share: expected add, rm, or ls; got '\(sub)'")
        }
    }

    private static func shareAdd(_ args: [String], client: HVFMachineClient, json: Bool) throws {
        let parsed = try parseArgs(
            args,
            boolFlags: ["--ro", "--required"],
            valueFlags: ["--guest-path", "--default-access"],
            commandName: "machine volume share add"
        )
        let name = try parsed.requirePositional(0, "name")
        let rawHostPath = try parsed.requirePositional(1, "host-path")
        guard parsed.positionals.count == 2 else {
            throw UsageError(message: "machine volume share add: unexpected extra arguments")
        }
        let hostPath = HVFMachineLayout.canonicalPath(NSString(string: rawHostPath).expandingTildeInPath)
        let guestPath = parsed.value("--guest-path").map { HVFMachineLayout.canonicalPath($0) }
        let defaultAccessRaw = parsed.value("--default-access") ?? HVFMachineShare.DefaultAccess.deny.rawValue
        guard let defaultAccess = HVFMachineShare.DefaultAccess(rawValue: defaultAccessRaw) else {
            throw UsageError(
                message:
                    "machine volume share add: --default-access must be deny, ro, or rw (got '\(defaultAccessRaw)')"
            )
        }

        let layout = client.layout
        if layout.installInProgress { throw layout.installInProgressError() }
        var config = try loadConfigOrDefault(layout: layout)
        let share = HVFMachineShare(
            name: name,
            hostPath: hostPath,
            guestPath: guestPath,
            readOnly: parsed.has("--ro"),
            defaultAccess: defaultAccess,
            required: parsed.has("--required")
        )
        let existed = config.shares.contains { $0.name == name }
        if let idx = config.shares.firstIndex(where: { $0.name == name }) {
            config.shares[idx] = share
        } else {
            config.shares.append(share)
        }
        try config.validate(machineRoot: layout.root)
        try saveAndApply(config: config, client: client)

        let supervisorAlive = client.status().supervisorAlive
        let restartNeeded = supervisorAlive && !existed
        if json {
            struct Output: Encodable {
                let share: HVFMachineShare
                let updated: Bool
                let restartRequired: Bool
            }
            try printJSON(Output(share: share, updated: existed, restartRequired: restartNeeded))
        } else {
            let verb = existed ? "updated" : "added"
            print(
                "\(verb) share '\(share.name)': \(share.hostPath) -> \(share.effectiveGuestPath) (tag=\(share.virtiofsTag), defaultAccess=\(share.defaultAccess.rawValue)\(share.readOnly ? ", ro" : "")\(share.required ? ", required" : ""))"
            )
            if !FileManager.default.fileExists(atPath: share.hostPath) {
                FileHandle.standardError.write(
                    Data(
                        "note: host path \(share.hostPath) does not currently exist; it will be skipped at boot unless present\n"
                            .utf8)
                )
            }
            if restartNeeded {
                print(
                    "note: run `micropod machine restart` once so micropod-vmm attaches Virtio-FS device '\(share.virtiofsTag)'"
                )
            }
        }
    }

    private static func shareRemove(_ args: [String], client: HVFMachineClient, json: Bool) throws {
        let parsed = try parseArgs(
            args,
            boolFlags: ["--force"],
            valueFlags: [],
            commandName: "machine volume share rm"
        )
        let name = try parsed.requirePositional(0, "name")
        guard parsed.positionals.count == 1 else {
            throw UsageError(message: "machine volume share rm: unexpected extra arguments")
        }
        let layout = client.layout
        if layout.installInProgress { throw layout.installInProgressError() }
        var config = try loadConfigOrDefault(layout: layout)
        guard config.shares.contains(where: { $0.name == name }) else {
            throw MicropodError.message("share '\(name)' is not configured")
        }
        var policy = config.volumes ?? HVFMachineVolumePolicy()
        let dependentGrants = policy.grants.filter {
            (try? $0.parsedSource()).map { $0.kind == "share" && $0.name == name } ?? false
        }
        if !dependentGrants.isEmpty && !parsed.has("--force") {
            let ids = dependentGrants.map(\.id).joined(separator: ", ")
            throw MicropodError.message(
                "share '\(name)' is still referenced by grants [\(ids)] — revoke them first or pass --force"
            )
        }
        let removedGrantIDs = dependentGrants.map(\.id)
        if !dependentGrants.isEmpty {
            let drop = Set(removedGrantIDs)
            policy.grants.removeAll { drop.contains($0.id) }
            config.volumes = policy.grants.isEmpty ? nil : policy
        }
        config.shares.removeAll { $0.name == name }
        try config.validate(machineRoot: layout.root)
        try saveAndApply(config: config, client: client)

        if json {
            struct Output: Encodable {
                let removedShare: String
                let removedGrants: [String]
            }
            try printJSON(Output(removedShare: name, removedGrants: removedGrantIDs))
        } else {
            print("removed share '\(name)'")
            if !removedGrantIDs.isEmpty {
                print("also revoked dependent grants: \(removedGrantIDs.joined(separator: ", "))")
            }
            if client.status().supervisorAlive {
                print(
                    "note: access is revoked immediately; the Virtio-FS device detaches on the next `micropod machine restart`"
                )
            }
        }
    }

    private static func listShares(client: HVFMachineClient, json: Bool) async throws {
        let config = try loadConfigOrDefault(layout: client.layout)
        let live = try? await client.volumePolicyStatus()
        let liveByName = Dictionary(uniqueKeysWithValues: (live?.shares ?? []).map { ($0.name, $0) })

        struct ShareRow: Encodable {
            let name: String
            let tag: String
            let hostPath: String
            let guestPath: String
            let readOnly: Bool
            let defaultAccess: String
            let required: Bool
            let status: String
        }
        let rows: [ShareRow] = config.shares.map { sh in
            let st: String
            if let liveSh = liveByName[sh.name] {
                st = liveSh.status
            } else if client.status().supervisorAlive {
                st = "unknown"
            } else {
                st = "stopped"
            }
            return ShareRow(
                name: sh.name,
                tag: sh.virtiofsTag,
                hostPath: sh.hostPath,
                guestPath: sh.effectiveGuestPath,
                readOnly: sh.readOnly,
                defaultAccess: sh.defaultAccess.rawValue,
                required: sh.required,
                status: st
            )
        }
        if json {
            try printJSON(rows)
            return
        }
        if rows.isEmpty {
            print(
                "no extra host shares configured (add one with `micropod machine volume share add <name> <host-path>`)")
            return
        }
        for r in rows {
            let mode = r.readOnly ? "ro" : "rw"
            print("\(r.name)\t\(r.status)\t\(mode)\tdefault=\(r.defaultAccess)\t\(r.hostPath) -> \(r.guestPath)")
        }
    }

    // MARK: - grant / revoke

    private static func grant(_ args: [String], client: HVFMachineClient, json: Bool) throws {
        let parsed = try parseArgs(
            args,
            boolFlags: ["--auto-mount", "--ro", "--rw", "--untrusted-ro", "--no-untrusted-ro"],
            valueFlags: [
                "--source", "--target", "--trust", "--runner", "--project", "--scope", "--label", "--name", "--env",
            ],
            commandName: "machine volume grant"
        )
        let id = try parsed.requirePositional(0, "id")
        guard parsed.positionals.count == 1 else {
            throw UsageError(message: "machine volume grant: unexpected extra arguments")
        }
        guard let rawSource = parsed.value("--source"), !rawSource.isEmpty else {
            throw UsageError(
                message: "machine volume grant: --source is required (e.g. share:gamma-1/sfh-next or volume:my-data)")
        }
        if parsed.has("--ro") && parsed.has("--rw") {
            throw UsageError(message: "machine volume grant: --ro and --rw are mutually exclusive")
        }
        if parsed.has("--untrusted-ro") && parsed.has("--no-untrusted-ro") {
            throw UsageError(
                message: "machine volume grant: --untrusted-ro and --no-untrusted-ro are mutually exclusive")
        }

        let trustRaw = parsed.value("--trust") ?? HVFVolumeGrant.TrustRequirement.any.rawValue
        guard let trust = HVFVolumeGrant.TrustRequirement(rawValue: trustRaw) else {
            throw UsageError(message: "machine volume grant: --trust must be any or trusted (got '\(trustRaw)')")
        }

        var labels: [String: String] = [:]
        for item in parsed.values("--label") {
            guard let eq = item.firstIndex(of: "="), eq != item.startIndex else {
                throw UsageError(message: "machine volume grant: --label expects KEY=PATTERN, got '\(item)'")
            }
            let k = String(item[..<eq])
            let v = String(item[item.index(after: eq)...])
            labels[k] = v
        }

        var env: [String: String] = [:]
        for item in parsed.values("--env") {
            guard let eq = item.firstIndex(of: "="), eq != item.startIndex else {
                throw UsageError(message: "machine volume grant: --env expects KEY=VALUE, got '\(item)'")
            }
            let k = String(item[..<eq])
            let v = String(item[item.index(after: eq)...])
            env[k] = v
        }

        let layout = client.layout
        if layout.installInProgress { throw layout.installInProgressError() }
        var config = try loadConfigOrDefault(layout: layout)
        let normalizedSource = try normalizeGrantSource(rawSource, shares: config.shares)
        let target = parsed.value("--target").map { HVFMachineLayout.canonicalPath($0) }

        let matcher = HVFVolumeMatcher(
            runners: parsed.values("--runner"),
            projects: parsed.values("--project"),
            scopes: parsed.values("--scope"),
            labels: labels,
            names: parsed.values("--name")
        )
        let grant = HVFVolumeGrant(
            id: id,
            source: normalizedSource,
            target: target,
            autoMount: parsed.has("--auto-mount"),
            readOnly: parsed.has("--ro"),
            untrustedReadOnly: !parsed.has("--no-untrusted-ro"),
            trust: trust,
            match: matcher,
            env: env
        )

        var policy = config.volumes ?? HVFMachineVolumePolicy()
        let updated = policy.grants.contains { $0.id == id }
        if let idx = policy.grants.firstIndex(where: { $0.id == id }) {
            policy.grants[idx] = grant
        } else {
            policy.grants.append(grant)
        }
        config.volumes = policy
        try config.validate(machineRoot: layout.root)
        let applied = try saveAndApply(config: config, client: client)

        if json {
            struct Output: Encodable {
                let grant: HVFVolumeGrant
                let updated: Bool
                let hotReloaded: Bool
            }
            try printJSON(Output(grant: grant, updated: updated, hotReloaded: applied))
        } else {
            let verb = updated ? "updated" : "granted"
            let tgt = grant.target.map { " -> \($0)" } ?? ""
            let auto = grant.autoMount ? " [auto-mount]" : ""
            let mode = grant.readOnly ? "ro" : (grant.untrustedReadOnly ? "rw (untrusted:ro)" : "rw")
            print("\(verb) '\(grant.id)': \(grant.source)\(tgt) (\(mode))\(auto)")
            if applied {
                print("applied live to running machine (effective within ~2s, no VM restart needed)")
            }
        }
    }

    private static func revoke(_ args: [String], client: HVFMachineClient, json: Bool) throws {
        let parsed = try parseArgs(args, boolFlags: [], valueFlags: [], commandName: "machine volume revoke")
        let id = try parsed.requirePositional(0, "id")
        guard parsed.positionals.count == 1 else {
            throw UsageError(message: "machine volume revoke: unexpected extra arguments")
        }
        let layout = client.layout
        if layout.installInProgress { throw layout.installInProgressError() }
        var config = try loadConfigOrDefault(layout: layout)
        var policy = config.volumes ?? HVFMachineVolumePolicy()
        guard policy.grants.contains(where: { $0.id == id }) else {
            throw MicropodError.message("volume grant '\(id)' does not exist")
        }
        policy.grants.removeAll { $0.id == id }
        config.volumes = policy.grants.isEmpty ? nil : policy
        try config.validate(machineRoot: layout.root)
        let applied = try saveAndApply(config: config, client: client)

        if json {
            struct Output: Encodable {
                let revoked: String
                let hotReloaded: Bool
            }
            try printJSON(Output(revoked: id, hotReloaded: applied))
        } else {
            print("revoked volume grant '\(id)'")
            if applied {
                print("applied live to running machine (effective within ~2s)")
            }
        }
    }

    // MARK: - ls / explain

    private static func list(client: HVFMachineClient, json: Bool) async throws {
        let config = try loadConfigOrDefault(layout: client.layout)
        let live = try? await client.volumePolicyStatus()
        if json {
            struct Output: Encodable {
                let shares: [HVFMachineShare]
                let grants: [HVFVolumeGrant]
                let live: HVFVolumePolicyStatus?
            }
            try printJSON(Output(shares: config.shares, grants: config.volumes?.grants ?? [], live: live))
            return
        }

        let liveByName = Dictionary(uniqueKeysWithValues: (live?.shares ?? []).map { ($0.name, $0) })
        print("Host shares (\(config.shares.count)):")
        if config.shares.isEmpty {
            print("  (none)")
        } else {
            for sh in config.shares {
                let st = liveByName[sh.name]?.status ?? (client.status().supervisorAlive ? "unknown" : "stopped")
                let mode = sh.readOnly ? "ro" : "rw"
                print(
                    "  \(sh.name)  [\(st)]  \(mode)  default=\(sh.defaultAccess.rawValue)  \(sh.hostPath) -> \(sh.effectiveGuestPath)"
                )
            }
        }

        let grants = config.volumes?.grants ?? []
        print("\nVolume grants (\(grants.count)):")
        if grants.isEmpty {
            print("  (none)")
        } else {
            for g in grants {
                let tgt = g.target.map { " -> \($0)" } ?? ""
                let auto = g.autoMount ? " auto-mount" : ""
                let mode = g.readOnly ? "ro" : (g.untrustedReadOnly ? "rw/untrusted:ro" : "rw")
                let selectors = formatMatcher(g.match)
                print("  \(g.id)  \(g.source)\(tgt)  (\(mode), trust=\(g.trust.rawValue)\(auto))  match: \(selectors)")
                if !g.env.isEmpty {
                    let envStr = g.env.keys.sorted().map { "\($0)=\(g.env[$0] ?? "")" }.joined(separator: " ")
                    print("    env: \(envStr)")
                }
            }
        }

        if let counters = live?.counters {
            print(
                "\nLive counters: autoMounts=\(counters.autoMounts) explicitAllows=\(counters.explicitAllows) denies=\(counters.denies) skippedUnmounted=\(counters.skippedUnmounted)"
            )
        }
    }

    private static func explain(_ args: [String], client: HVFMachineClient, json: Bool) throws {
        let parsed = try parseArgs(
            args,
            boolFlags: [],
            valueFlags: ["--runner", "--project", "--scope", "--label", "--name", "--trust"],
            commandName: "machine volume explain"
        )
        guard parsed.positionals.isEmpty else {
            throw UsageError(message: "machine volume explain takes no positional arguments")
        }
        var labels: [String: String] = [:]
        for item in parsed.values("--label") {
            guard let eq = item.firstIndex(of: "="), eq != item.startIndex else {
                throw UsageError(message: "machine volume explain: --label expects KEY=VALUE, got '\(item)'")
            }
            labels[String(item[..<eq])] = String(item[item.index(after: eq)...])
        }
        if let runner = parsed.value("--runner"), !runner.isEmpty {
            labels["io.micropod.runner"] = runner
        }
        if let project = parsed.value("--project"), !project.isEmpty {
            labels["io.micropod.project"] = project
        }
        let scope = parsed.value("--scope") ?? ""
        let trustRaw = (parsed.value("--trust") ?? "untrusted").lowercased()
        let trusted: Bool
        switch trustRaw {
        case "trusted": trusted = true
        case "untrusted": trusted = false
        default: throw UsageError(message: "machine volume explain: --trust must be trusted or untrusted")
        }

        let config = try loadConfigOrDefault(layout: client.layout)
        let input = HVFMachineVolumePolicy.EvaluationInput(
            containerName: parsed.value("--name") ?? "",
            scope: scope,
            labels: labels,
            trusted: trusted
        )
        let matches = HVFMachineVolumePolicy.evaluate(config: config, input: input)
        if json {
            try printJSON(matches)
            return
        }
        if matches.isEmpty {
            print("no volume grants match (trust=\(trusted ? "trusted" : "untrusted"))")
            return
        }
        for m in matches {
            let tgt = m.target.map { " -> \($0)" } ?? ""
            let mode = m.effectiveReadOnly ? "ro" : "rw"
            let auto = m.autoMount ? " [auto-mount]" : " [explicit-bind]"
            print("\(m.id)  \(m.resolvedSource)\(tgt)  (\(mode))\(auto)")
            if !m.env.isEmpty {
                let envStr = m.env.keys.sorted().map { "\($0)=\(m.env[$0] ?? "")" }.joined(separator: " ")
                print("  env: \(envStr)")
            }
        }
    }

    // MARK: - Helpers

    /// Accepts `share:<name>[/sub]`, `volume:<name>[/sub]`, or an absolute host
    /// path that lies inside a configured share (automatically normalizing it to
    /// `share:<name>[/sub]`).
    static func normalizeGrantSource(_ raw: String, shares: [HVFMachineShare]) throws -> String {
        if raw.hasPrefix("share:") || raw.hasPrefix("volume:") {
            return raw
        }
        if raw.hasPrefix("/") || raw.hasPrefix("~") {
            let expanded = HVFMachineLayout.canonicalPath(NSString(string: raw).expandingTildeInPath)
            var best: (share: HVFMachineShare, base: String)?
            for sh in shares {
                for base in [sh.hostPath, sh.effectiveGuestPath] {
                    if expanded == base || expanded.hasPrefix(base + "/") {
                        if best == nil || base.count > best!.base.count {
                            best = (sh, base)
                        }
                    }
                }
            }
            guard let match = best else {
                throw MicropodError.message(
                    "host path '\(expanded)' is not inside any configured share — add one first with `micropod machine volume share add <name> <host-path>`"
                )
            }
            if expanded == match.base {
                return "share:\(match.share.name)"
            }
            let sub = String(expanded.dropFirst(match.base.count + 1))
            return "share:\(match.share.name)/\(sub)"
        }
        throw UsageError(
            message:
                "machine volume grant: --source must be share:<name>[/sub], volume:<name>[/sub], or a path inside a configured share (got '\(raw)')"
        )
    }

    private static func loadConfigOrDefault(layout: HVFMachineLayout) throws -> HVFMachineConfig {
        if FileManager.default.fileExists(atPath: layout.config.path) {
            return try HVFMachineConfig.load(from: layout.config)
        }
        return HVFMachineConfig()
    }

    @discardableResult
    private static func saveAndApply(config: HVFMachineConfig, client: HVFMachineClient) throws -> Bool {
        let layout = client.layout
        try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
        try config.save(to: layout.config)
        if client.status().supervisorAlive {
            try HVFMachineSupervisor.rewriteVolumePolicy(layout: layout)
            return true
        }
        return false
    }

    private static func formatMatcher(_ m: HVFVolumeMatcher) -> String {
        var parts: [String] = []
        if !m.runners.isEmpty { parts.append("runners=[\(m.runners.joined(separator: ","))]") }
        if !m.projects.isEmpty { parts.append("projects=[\(m.projects.joined(separator: ","))]") }
        if !m.scopes.isEmpty { parts.append("scopes=[\(m.scopes.joined(separator: ","))]") }
        if !m.labels.isEmpty {
            let ls = m.labels.keys.sorted().map { "\($0)=\(m.labels[$0] ?? "")" }.joined(separator: ",")
            parts.append("labels=[\(ls)]")
        }
        if !m.names.isEmpty { parts.append("names=[\(m.names.joined(separator: ","))]") }
        return parts.joined(separator: " ")
    }

    private static func printJSON<T: Encodable>(_ value: T) throws {
        let enc = JSONEncoder()
        enc.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        let data = try enc.encode(value)
        print(String(decoding: data, as: UTF8.self))
    }
}
