import Darwin
import Foundation
import MicropodCore
import MicropodRuntime

/// `micropod vm` — first-class persistent Linux ARM64 VMs on `micropod-vmm` (HVF).
/// Dispatched before `Services` resolution so commands never wait on Apple's daemon.
enum VMCommands {
    static let helpText = """
        micropod vm — fast Hypervisor.framework Linux VMs (~100 ms boot, ~5 ms exec, APFS CoW clone)

        Usage:
          micropod vm create <name> [distro|image] [flags]   create a Linux VM (default: ubuntu:24.04)
          micropod vm ls [--json]                            list all Linux VMs
          micropod vm status <name> [--json]                 show VM state and resource summary
          micropod vm inspect <name>                         show full VM config, sockets, mounts and snapshots (JSON)
          micropod vm start <name>                           start a stopped VM
          micropod vm stop <name> [--force]                  gracefully power off a VM
          micropod vm restart <name> [--force]               stop (if running) and start a VM
          micropod vm shell <name>                           open an interactive login shell (auto-starts)
          micropod vm exec <name> [-it] [-e K=V] [-w dir] -- <cmd…>
          micropod vm snapshot <name> <snap>                 create an instant APFS CoW snapshot
          micropod vm clone <src> <dst> [--snapshot <snap>]  clone a VM via APFS CoW
          micropod vm logs <name> [-n N]                     show VM console log
          micropod vm ssh-config install|uninstall|show      manage owned ~/.micropod/ssh config & Include
          micropod vm ssh-agent grant|revoke|status <name>   opt-in per-machine SSH agent forwarding grant
          micropod vm ssh-proxy <name>                       OpenSSH ProxyCommand bridge over Unix/vsock
          micropod vm rm <name…> [--force]                   delete VM(s)

        Distro shortcuts: ubuntu, debian, alpine, fedora, arch (or any OCI Linux ARM64 image).

        Create flags:
          -c, --cpus <n>             vCPUs (default 4)
          -m, --memory <MiB>         RAM in MiB (default 2048)
          --disk <GiB>               sparse ext4 disk size in GiB (default 16)
          -v, --mount <host:/guest[:ro|rw]>  share a macOS directory via Virtio-FS (repeatable)
          --no-home                  do not share macOS $HOME into the VM
          --no-net                   disable outbound networking
          --expose-host <port>       allow guest access to host 127.0.0.1:<port> via host.micropod.internal
          --no-start                 create disk and config without booting
        """

    static func main(_ args: [String]) async -> Int32 {
        let mgr = HVFLinuxVMManager()
        do {
            guard let sub = args.first else {
                try list(mgr, [])
                return ExitCode.ok
            }
            let rest = Array(args.dropFirst())
            switch sub {
            case "ls", "list":
                try list(mgr, rest)
                return ExitCode.ok
            case "status":
                try statusCmd(mgr, rest)
                return ExitCode.ok
            case "inspect":
                try inspectCmd(mgr, rest)
                return ExitCode.ok
            case "create":
                try await create(mgr, rest)
                return ExitCode.ok
            case "start":
                guard let name = rest.first, !name.hasPrefix("-") else {
                    throw UsageError(message: "vm start <name>")
                }
                let t0 = ContinuousClock.now
                try await mgr.start(name)
                let ms = elapsedMs(since: t0)
                print("Started VM \(name) (\(ms) ms)")
                return ExitCode.ok
            case "stop":
                let parsed = try parseArgs(
                    rest, boolFlags: ["--force"], valueFlags: [], aliases: ["-f": "--force"], commandName: "vm stop")
                guard let name = parsed.positionals.first else {
                    throw UsageError(message: "vm stop <name> [--force]")
                }
                try await mgr.stop(name, force: parsed.has("--force"))
                print("Stopped VM \(name)")
                return ExitCode.ok
            case "restart":
                let parsed = try parseArgs(
                    rest, boolFlags: ["--force"], valueFlags: [], aliases: ["-f": "--force"], commandName: "vm restart")
                guard let name = parsed.positionals.first else {
                    throw UsageError(message: "vm restart <name> [--force]")
                }
                let t0 = ContinuousClock.now
                try await mgr.restart(name, force: parsed.has("--force"))
                print("Restarted VM \(name) (\(elapsedMs(since: t0)) ms)")
                return ExitCode.ok
            case "shell", "ssh":
                guard let name = rest.first, !name.hasPrefix("-") else {
                    throw UsageError(message: "vm shell <name>")
                }
                let onTTY = isatty(STDIN_FILENO) == 1 && isatty(STDOUT_FILENO) == 1
                return try await mgr.exec(name, argv: [], tty: onTTY, interactive: true, autoStart: true)
            case "exec", "run":
                return try await execCmd(mgr, rest)
            case "snapshot", "snap":
                guard rest.count >= 2 else {
                    throw UsageError(message: "vm snapshot <name> <snapshot>")
                }
                try await mgr.snapshot(rest[0], as: rest[1])
                print("Saved snapshot \(rest[0])@\(rest[1])")
                return ExitCode.ok
            case "clone":
                let parsed = try parseArgs(
                    rest, boolFlags: ["--no-start"], valueFlags: ["--snapshot"], commandName: "vm clone")
                guard parsed.positionals.count >= 2 else {
                    throw UsageError(message: "vm clone <src> <dst> [--snapshot <snap>] [--no-start]")
                }
                let t0 = ContinuousClock.now
                let st = try await mgr.clone(
                    from: parsed.positionals[0],
                    snapshot: parsed.value("--snapshot"),
                    to: parsed.positionals[1],
                    startNow: !parsed.has("--no-start")
                )
                print("Cloned VM \(st.name) (\(st.state), \(elapsedMs(since: t0)) ms)")
                return ExitCode.ok
            case "logs":
                let parsed = try parseArgs(
                    rest, boolFlags: [], valueFlags: ["--tail"], aliases: ["-n": "--tail"], commandName: "vm logs")
                guard let name = parsed.positionals.first else {
                    throw UsageError(message: "vm logs <name> [-n N]")
                }
                let out = try mgr.logs(name, tail: parsed.intValue("--tail", default: 100))
                if !out.isEmpty { print(out) }
                return ExitCode.ok
            case "rm", "delete":
                let parsed = try parseArgs(
                    rest, boolFlags: ["--force"], valueFlags: [], aliases: ["-f": "--force"], commandName: "vm rm")
                guard !parsed.positionals.isEmpty else {
                    throw UsageError(message: "vm rm <name…> [--force]")
                }
                let sshConfig = MachineSSHConfig(micropodExecutablePath: CommandLine.arguments.first ?? "micropod")
                for name in parsed.positionals {
                    try await mgr.remove(name, force: parsed.has("--force"))
                    try? sshConfig.removeMachine(name)
                    print("Removed VM \(name)")
                }
                return ExitCode.ok
            case "ssh-config":
                try sshConfigCmd(rest)
                return ExitCode.ok
            case "ssh-agent":
                try sshAgentCmd(rest)
                return ExitCode.ok
            case "ssh-proxy":
                return try await sshProxyCmd(mgr, rest)
            case "help", "--help", "-h":
                print(helpText)
                return ExitCode.ok
            default:
                if sub.hasPrefix("-") {
                    try list(mgr, args)
                    return ExitCode.ok
                }
                throw UsageError(message: "unknown vm subcommand '\(sub)' — run `micropod vm help`")
            }
        } catch let error as UsageError {
            FileHandle.standardError.write(Data("usage: \(error.message)\n".utf8))
            return ExitCode.usage
        } catch {
            FileHandle.standardError.write(Data("error: \(errorMessage(error))\n".utf8))
            return ExitCode.failure
        }
    }

    private static func list(_ mgr: HVFLinuxVMManager, _ args: [String]) throws {
        let parsed = try parseArgs(args, boolFlags: ["--json"], valueFlags: [], commandName: "vm ls")
        let items = mgr.list()
        if parsed.has("--json") || MicropodCLI.jsonOutput {
            let enc = JSONEncoder()
            enc.dateEncodingStrategy = .iso8601
            enc.outputFormatting = [.prettyPrinted, .sortedKeys]
            let data = try enc.encode(items)
            print(String(decoding: data, as: UTF8.self))
            return
        }
        if items.isEmpty {
            print("No Linux VMs. Create one with: micropod vm create dev ubuntu")
            return
        }
        let rows = items.map { vm in
            [
                vm.name,
                vm.state,
                vm.image,
                "\(vm.cpus)",
                "\(vm.memoryMiB) MiB",
                "\(vm.diskBytes >> 30) GiB",
                vm.pid.map(String.init) ?? "—",
            ]
        }
        print(renderTable(headers: ["NAME", "STATE", "IMAGE", "CPUS", "MEMORY", "DISK", "PID"], rows: rows))
    }

    private static func statusCmd(_ mgr: HVFLinuxVMManager, _ args: [String]) throws {
        let parsed = try parseArgs(args, boolFlags: ["--json"], valueFlags: [], commandName: "vm status")
        guard let name = parsed.positionals.first else {
            throw UsageError(message: "vm status <name> [--json]")
        }
        let st = try mgr.status(name)
        if parsed.has("--json") || MicropodCLI.jsonOutput {
            let enc = JSONEncoder()
            enc.dateEncodingStrategy = .iso8601
            enc.outputFormatting = [.prettyPrinted, .sortedKeys]
            let data = try enc.encode(st)
            print(String(decoding: data, as: UTF8.self))
            return
        }
        print("VM:      \(st.name)")
        print("State:   \(st.state)\(st.pid.map { " (pid \($0))" } ?? "")")
        print("Image:   \(st.image)")
        print("CPUs:    \(st.cpus)")
        print("Memory:  \(st.memoryMiB) MiB")
        print("Disk:    \(st.diskBytes >> 30) GiB")
    }

    private static func inspectCmd(_ mgr: HVFLinuxVMManager, _ args: [String]) throws {
        let parsed = try parseArgs(args, boolFlags: ["--json"], valueFlags: [], commandName: "vm inspect")
        guard let name = parsed.positionals.first else {
            throw UsageError(message: "vm inspect <name>")
        }
        let report = try mgr.inspect(name)
        let enc = JSONEncoder()
        enc.dateEncodingStrategy = .iso8601
        enc.outputFormatting = [.prettyPrinted, .sortedKeys]
        let data = try enc.encode(report)
        print(String(decoding: data, as: UTF8.self))
    }

    private static func create(_ mgr: HVFLinuxVMManager, _ args: [String]) async throws {
        let parsed = try parseArgs(
            args,
            boolFlags: ["--no-home", "--no-net", "--no-start"],
            valueFlags: ["--cpus", "--memory", "--disk", "--mount", "--expose-host"],
            aliases: ["-c": "--cpus", "-m": "--memory", "-v": "--mount"],
            commandName: "vm create"
        )
        guard let name = parsed.positionals.first else {
            throw UsageError(message: "vm create <name> [distro|image] [--cpus N] [--memory MiB] [--disk GiB]")
        }
        let image = parsed.positionals.count > 1 ? parsed.positionals[1] : "ubuntu"
        let cpus = parsed.value("--cpus").flatMap(Int.init) ?? 4
        let memoryMiB = parsed.value("--memory").flatMap(UInt64.init) ?? 2048
        let diskGiB = parsed.value("--disk").flatMap(UInt64.init) ?? 16
        let hostPorts = try parsed.values("--expose-host").map { raw -> UInt16 in
            guard let p = UInt16(raw), p > 0 else {
                throw UsageError(message: "--expose-host wants a valid port, got '\(raw)'")
            }
            return p
        }
        let cfg = HVFLinuxVMManager.Config(
            name: name,
            image: image,
            cpus: cpus,
            memoryMiB: memoryMiB,
            diskBytes: diskGiB << 30,
            mounts: parsed.values("--mount"),
            shareHome: !parsed.has("--no-home"),
            network: !parsed.has("--no-net"),
            allowHostPorts: hostPorts
        )
        let t0 = ContinuousClock.now
        let status = try await mgr.create(cfg, startNow: !parsed.has("--no-start")) { msg in
            FileHandle.standardError.write(Data("vm: \(msg)\n".utf8))
        }
        print("Created VM \(status.name) (\(status.image), \(status.state), \(elapsedMs(since: t0)) ms)")
    }

    private static func execCmd(_ mgr: HVFLinuxVMManager, _ args: [String]) async throws -> Int32 {
        let split = args.firstIndex(of: "--")
        let head = split.map { Array(args[..<$0]) } ?? args
        let trailing = split.map { Array(args[($0 + 1)...]) } ?? []
        let parsed = try parseArgs(
            head.flatMap { ["-it", "-ti"].contains($0) ? ["-i", "-t"] : [$0] },
            boolFlags: ["--interactive", "--tty"],
            valueFlags: ["--env", "--workdir"],
            aliases: ["-i": "--interactive", "-t": "--tty", "-e": "--env", "-w": "--workdir"],
            commandName: "vm exec"
        )
        guard let name = parsed.positionals.first else {
            throw UsageError(message: "vm exec <name> [-it] [-e K=V] [-w dir] -- <cmd…>")
        }
        let argv = !trailing.isEmpty ? trailing : Array(parsed.positionals.dropFirst())
        guard !argv.isEmpty else {
            throw UsageError(message: "vm exec <name> -- <cmd…>")
        }
        let tty = parsed.has("--tty")
        let interactive = parsed.has("--interactive") || tty
        return try await mgr.exec(
            name,
            argv: argv,
            env: parsed.values("--env"),
            workdir: parsed.value("--workdir"),
            tty: tty,
            interactive: interactive,
            autoStart: true
        )
    }

    private static func sshConfigCmd(_ args: [String]) throws {
        let exe = CommandLine.arguments.first ?? "micropod"
        let manager = MachineSSHConfig(micropodExecutablePath: exe)
        switch args.first ?? "show" {
        case "install":
            try manager.install()
            print("Installed Micropod SSH config at \(manager.managedConfigURL.path)")
            print("Included via owned block in \(manager.userSSHConfigURL.path)")
        case "uninstall":
            try manager.uninstall()
            print("Removed Micropod managed SSH config block (user entries preserved)")
        case "show":
            print(manager.renderManagedConfig(), terminator: "")
        default:
            throw UsageError(message: "vm ssh-config install|uninstall|show")
        }
    }

    private static func sshAgentCmd(_ args: [String]) throws {
        guard let action = args.first else {
            throw UsageError(message: "vm ssh-agent grant|revoke|status <name> [--ttl <seconds>]")
        }
        let parsed = try parseArgs(
            Array(args.dropFirst()),
            boolFlags: [],
            valueFlags: ["--ttl"],
            commandName: "vm ssh-agent \(action)")
        guard let name = parsed.positionals.first else {
            throw UsageError(message: "vm ssh-agent \(action) <name>")
        }
        let manager = MachineSSHConfig(micropodExecutablePath: CommandLine.arguments.first ?? "micropod")
        switch action {
        case "grant":
            let ttl = parsed.value("--ttl").flatMap(TimeInterval.init)
            let grant = try manager.grantAgentForwarding(machineName: name, profile: .isolatedVM, ttlSeconds: ttl)
            print("Granted SSH agent forwarding for \(grant.machineName) (\(grant.profile.rawValue))")
            print("Note: \(grant.profile.riskNotice)")
        case "revoke":
            try manager.revokeAgentForwarding(machineName: name)
            print("Revoked SSH agent forwarding for \(name)")
        case "status":
            let authorized = manager.isAgentForwardingAuthorized(machineName: name)
            print("\(name): agent forwarding \(authorized ? "authorized" : "denied (default)")")
        default:
            throw UsageError(message: "vm ssh-agent grant|revoke|status <name> [--ttl <seconds>]")
        }
    }

    private static func sshProxyCmd(_ mgr: HVFLinuxVMManager, _ args: [String]) async throws -> Int32 {
        guard let rawHost = args.first, !rawHost.isEmpty else {
            throw UsageError(message: "vm ssh-proxy <machine[.micropod.local]>")
        }
        let suffix = ".\(MachineSSHConfig.domainSuffix)"
        let name = rawHost.hasSuffix(suffix) ? String(rawHost.dropLast(suffix.count)) : rawHost
        try HVFLinuxVMManager.validateName(name)
        _ = try mgr.loadConfig(name)
        if mgr.runningPID(name) == nil {
            try await mgr.start(name)
        }
        let sshSocket = mgr.runDir(name).appendingPathComponent("ssh.sock").path
        guard FileManager.default.fileExists(atPath: sshSocket) else {
            throw MicropodError.message(
                "unavailable: VM '\(name)' SSH transport socket not active at \(sshSocket)")
        }
        let remoteFD = try MachineSSHStreamRelay.connectUnixSocket(path: sshSocket)
        defer { Darwin.close(remoteFD) }
        MachineSSHStreamRelay.bridgeBidirectional(fdA: STDIN_FILENO, fdB: remoteFD)
        return ExitCode.ok
    }

    private static func elapsedMs(since start: ContinuousClock.Instant) -> Int {
        let d = ContinuousClock.now - start
        return Int(d.components.seconds * 1000 + d.components.attoseconds / 1_000_000_000_000_000)
    }
}
