import Foundation
import MicropodCore
import MicropodRuntime

/// `micropod machine profile show|apply`: the rig profile (HVFMachineProfile)
/// in one command, for a CI coordinator that would otherwise run `machine
/// cache policy`, `machine host-ports` and `machine host-reach` and read
/// their text. `--json` prints RigService's MachineProfile in its JSON form,
/// the document `GET /v1/rig/profile` answers.
enum MachineProfileCommands {
    static let usage =
        "machine profile [show] | apply [--profile FILE|-] [--image-names shared|family] "
        + "[--require-host-ports P,…] [--host-reach refuse|allow] [--docker-socket trusted|any] "
        + "[--allow-loosen requiredHostPorts,hostReach,dockerSocket] [--restart-if-needed [--if-idle]] [--json]"

    static func run(_ args: [String], client: HVFMachineClient, json: Bool) async throws {
        let action = args.first ?? "show"
        let rest = Array(args.dropFirst())
        switch action {
        case "show", "status":
            _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine profile show")
            let config = try HVFMachineConfig.load(from: client.layout.config)
            try print(
                HVFMachineProfile.report(
                    layout: client.layout, config: config, status: client.status(),
                    enginePolicy: await HVFMachineProfile.enginePolicy(client: client)), json: json)
        case "apply":
            let parsed = try parseArgs(
                rest, boolFlags: ["--restart-if-needed", "--if-idle"],
                valueFlags: [
                    "--profile", "--image-names", "--require-host-ports", "--host-reach", "--docker-socket",
                    "--allow-loosen",
                ],
                commandName: "machine profile apply")
            guard parsed.positionals.isEmpty else { throw UsageError(message: usage) }
            if parsed.has("--if-idle"), !parsed.has("--restart-if-needed") {
                throw UsageError(message: "machine profile apply: --if-idle goes with --restart-if-needed")
            }
            let spec = try spec(parsed)
            guard !spec.isEmpty || parsed.has("--restart-if-needed") else {
                throw UsageError(
                    message: "machine profile apply: name a setting (--profile, --image-names, --require-host-ports, "
                        + "--host-reach, --docker-socket) or --restart-if-needed; nothing was written")
            }
            var report = try HVFMachineProfile.apply(
                spec, layout: client.layout, status: { client.status() }, origin: "micropod machine profile apply")
            report = HVFMachineProfile.withEngine(report, policy: await HVFMachineProfile.enginePolicy(client: client))
            if parsed.has("--restart-if-needed") {
                let applied = report
                report = try await HVFMachineProfile.restartIfNeeded(
                    report, ifIdle: parsed.has("--if-idle"), admission: .drain(client: client),
                    restart: {
                        if !json { Swift.print("restarting the machine to apply it…") }
                        try await client.restart()
                        MachineCommands.autoLink(client)
                    },
                    reread: {
                        guard let config = try? HVFMachineConfig.load(from: client.layout.config) else {
                            return applied
                        }
                        return HVFMachineProfile.report(
                            layout: client.layout, config: config, status: client.status(), spec: spec,
                            enginePolicy: await HVFMachineProfile.enginePolicy(client: client))
                    })
            }
            for warning in report.warnings { FileHandle.standardError.write(Data("warning: \(warning)\n".utf8)) }
            try print(report, json: json)
        default:
            throw UsageError(message: "unknown machine profile action '\(action)': \(usage)")
        }
    }

    /// The profile `--profile` names (a JSON document, `-` for stdin), with
    /// the setting flags over it.
    static func spec(_ parsed: ParsedArgs, stdin: () -> Data = { FileHandle.standardInput.readDataToEndOfFile() })
        throws -> HVFMachineProfile.Spec
    {
        var spec = HVFMachineProfile.Spec()
        if let source = parsed.value("--profile") {
            let data: Data
            if source == "-" {
                data = stdin()
            } else {
                do {
                    data = try Data(contentsOf: URL(fileURLWithPath: NSString(string: source).expandingTildeInPath))
                } catch {
                    throw UsageError(
                        message: "machine profile apply: cannot read \(source): \(error.localizedDescription)")
                }
            }
            do {
                spec = try HVFMachineProfile.Spec.decode(data)
            } catch {
                throw UsageError(message: "machine profile apply: \(MachineCommands.withoutCode(errorMessage(error)))")
            }
        }
        if let value = parsed.value("--image-names") { spec.imageNames = value.lowercased() }
        if !parsed.values("--require-host-ports").isEmpty {
            let ports = try MachineHostAccessCommands.parsePorts(parsed.values("--require-host-ports"), action: "allow")
            spec.requiredHostPorts = (spec.requiredHostPorts ?? []) + ports
        }
        if let value = parsed.value("--host-reach") { spec.hostReach = value.lowercased() }
        if let value = parsed.value("--docker-socket") { spec.dockerSocket = value.lowercased() }
        if !parsed.values("--allow-loosen").isEmpty {
            let named = parsed.values("--allow-loosen").flatMap { $0.split(separator: ",") }
                .map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
            spec.allowLoosen = Array(Set((spec.allowLoosen ?? []) + named)).sorted()
        }
        do {
            try spec.validate()
        } catch {
            throw UsageError(message: "machine profile apply: \(MachineCommands.withoutCode(errorMessage(error)))")
        }
        return spec
    }

    static func print(_ report: HVFMachineProfile.Report, json: Bool) throws {
        if json {
            // Proto3 JSON, as RigService answers: a field at its default
            // (false, empty, zero) is left out.
            Swift.print(try report.message.jsonString())
            return
        }
        for line in lines(report) { Swift.print(line) }
    }

    static func lines(_ r: HVFMachineProfile.Report) -> [String] {
        func ports(_ list: [UInt16]?) -> String {
            guard let list else { return "unknown" }
            return list.isEmpty ? "none" : list.map(String.init).joined(separator: ", ")
        }
        func row(
            _ name: String, _ desired: String?, _ configured: String, _ applied: String?, _ changed: Bool,
            _ restart: Bool
        ) -> String {
            var line = name.padding(toLength: 20, withPad: " ", startingAt: 0) + configured
            if let applied, applied != configured { line += " (the running machine: \(applied))" }
            if let desired, desired != configured { line += " (wanted \(desired))" }
            if changed { line += ", changed" }
            if restart { line += ", restart needed" }
            return line
        }
        // What the running engine applies, as it says; "unknown" when it did
        // not answer.
        func applied(_ s: HVFMachineProfile.Setting) -> String? {
            guard r.running else { return nil }
            return s.appliedKnown ? s.applied : "unknown"
        }
        let p = r.requiredHostPorts
        var out = [
            row(
                "image names:", r.imageNames.desired, r.imageNames.configured, applied(r.imageNames),
                r.imageNames.changed, false),
            row(
                "host ports:", p.desired.map { ports($0) }, ports(p.configured), r.running ? ports(p.applied) : nil,
                p.changed, p.restartNeeded),
            row(
                "host reach:", r.hostReach.desired, r.hostReach.configured, r.hostReach.applied, r.hostReach.changed,
                r.hostReach.restartNeeded),
            row(
                "docker socket:", r.dockerSocket.desired, r.dockerSocket.configured, applied(r.dockerSocket),
                r.dockerSocket.changed, false),
        ]
        if !p.added.isEmpty { out.append("added host ports: \(ports(p.added))") }
        if !r.loosened.isEmpty {
            out.append("loosened (named in --allow-loosen, logged): \(r.loosened.joined(separator: ", "))")
        }
        if !r.running {
            out.append("the machine is not running: its next start applies machine.json")
        } else if r.restartNeeded {
            out.append(
                "restart needed: the running machine opens other host ports or reaches otherwise than machine.json says"
            )
        } else {
            out.append("the running machine does what machine.json says")
        }
        if let restart = r.restart {
            if restart.performed {
                out.append("restarted the machine to apply it")
            } else if let deferred = restart.deferred {
                out.append("restart deferred: \(deferred)")
            }
        }
        return out
    }
}
