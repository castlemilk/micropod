import Darwin
import Foundation
import MicropodCore
import MicropodRuntime

/// `micropod machine …` for the shared hvf machine: one supervised
/// micropod-vmm Linux VM whose Docker Engine API backs `--runtime hvf`.
/// Dispatched before `Services` resolution — none of it needs the Apple
/// runtime, and `serve` runs for the machine's whole life.
///
/// `machine stop <name>` and `machine logs <name>` keep acting on Apple
/// runtime machines; without a name they act on the hvf machine.
enum MachineCommands {
    static let helpText = """
        micropod machine — the shared hvf Linux machine (Hypervisor.framework VMM)

        Usage:
          micropod machine install [--vmm <micropod-vmm>] [--kernel <Image>] [--initrd <cpio>]
                                   [--tools <dir>] [--cpus N] [--memory-mib N] [--workspace <dir>|""]
                                   [--disk-from <ext4> | --disk-image <ref>|default [--disk-size 64g]]
                                   [--cache-disk-size 32g | --no-cache-disk] [--replace-disk]
                                   [--amd64 auto|off]
                                                  copy the assets into the machine root; the disk is
                                                  an APFS clone of --disk-from, or a fresh sparse ext4
                                                  unpacked from an OCI image; flags left out keep
                                                  what is installed. Missing runtime files come
                                                  from the app bundle or the extracted CLI package.
                                                  --no-cache-disk: stop expecting a cache disk
                                                  (caches.ext4) that is gone. --amd64 off: no
                                                  linux/amd64 containers (x86-64 emulation through
                                                  the bundle's qemu-x86_64 is on by default); at
                                                  the next boot
          micropod machine start [--timeout S]    boot it (detached supervisor) and wait for Docker
          micropod machine stop                   power the guest off gracefully
          micropod machine restart
          micropod machine drain [status|start|release] [--reason R] [--timeout S] [--ttl S] [--stop-containers]
                                                  standalone opt-in drain API (not required for upgrades)
          micropod machine status [--json]        phase, pids, restarts, last exit, endpoints and
                                                  capabilities (caches, docker build, BuildKit,
                                                  engine API range)
          micropod machine capacity [--json]      what the machine has, uses and can still take:
                                                  CPUs, memory, containers by family, the guest's
                                                  pressure (PSI), disk space, start latency and the
                                                  recommended headroom (RigService/GetMachineCapacity)
          micropod machine top [<container>] [--families | --machine] [--since 10m] [--step 30s]
                               [--state running|exited|all] [--family NAME] [--fields a,b] [--watch] [--json]
                                                  each running container's CPU, memory, IO and disk
                                                  with sparklines (--state all: stopped ones too), from
                                                  the series the engine samples every 5 s
                                                  (RigService/ListEngineContainerStats); --watch
                                                  refreshes. `machine stats <name>` is Apple machines'
          micropod machine resources [--json]     the machine's size: vCPUs, memory, both disks and the
                                                  engine cache budget, now, at the next start and in
                                                  use, with the bounds this Mac allows and what a
                                                  change needs (RigService/GetMachineResources)
          micropod machine resize [--cpus N] [--memory 64g] [--disk 128g] [--cache-disk 128g]
                                  [--cache-budget 32g|off] [--cache-max-age DAYS|off]
                                  [--cache-min-free 6g|off] [--dry-run] [--revert] [--restart [--force]]
                                                  change it within those bounds: the cache budget at
                                                  once; vCPUs and memory at the next restart; a disk
                                                  grows offline before the next boot and never
                                                  shrinks. --restart applies it now (deferred while
                                                  containers run unless --force); --revert drops what
                                                  waits; a size whose first boot fails is undone
          micropod machine disk [--json]          each disk's size: the image the guest sees, the
                                                  filesystem on it, and what it takes on the Mac
          micropod machine disk grow [--os 64g] [--cache 64g]
                                                  grow the OS disk and/or the cache disk, keeping
                                                  every image, container and volume: the machine must
                                                  be stopped; a clone of the disk is grown offline in
                                                  a maintenance boot (e2fsck, resize2fs, e2fsck) and
                                                  replaces the disk only once it grew. Never shrinks
          micropod machine logs [-f] [-n N] [--supervisor]
                                                  micropod-vmm console (or supervisor) log
          micropod machine docker-endpoint        unix:// socket for DOCKER_HOST
          micropod machine buildkit-endpoint      unix:// BuildKit socket for a remote buildx builder
                                                  (fails when the tool bundle ships no BuildKit)
          micropod machine link-socket [--force]  link ~/.micropod/docker.sock -> HVF docker.sock
                                                  (`start` and `restart` link it themselves only for
                                                  ~/.micropod/hvf, or when MICROPOD_DOCKER_SOCK names
                                                  the link or MICROPOD_LINK_DOCKER_SOCK=1; never over
                                                  another machine's live socket without --force)
          micropod machine cache policy [show] [--mode auto|off] [--default-scope S|none]
                                   [--allow-scopes a,b*] [--tools go,npm,…|all] [--go-trimpath on|off]
                                   [--default-trust trusted|untrusted] [--proxy-untrusted on|off]
                                   [--docker-socket trusted|any] [--default-limits job|none]
                                   [--privileged off|host|trusted] [--image-names shared|family]
                                   [--prune-anonymous-volumes off|on|DURATION]
                                   [--ephemeral-service-tmpfs off|on|SIZE]
                                   [--pnpm-legacy-env on|off] [--register-buildx on|off]
                                                  the dependency-cache policy every container on the
                                                  machine's Docker socket gets (machine.json `cache`);
                                                  applied at once while running. --image-names family:
                                                  a job family's tag, build, load and pull write names
                                                  of its own, never the machine's (shared, the default:
                                                  one set of names every job writes).
                                                  --prune-anonymous-volumes on (1h) or a duration such
                                                  as 6h: the engine removes an anonymous volume no
                                                  container has referenced for that long (off, the
                                                  default: kept until docker volume prune, as Docker).
                                                  --ephemeral-service-tmpfs on (4g) or SIZE: backs
                                                  ephemeral postgres/redis/mongo/rabbitmq/clickhouse
                                                  anonymous volumes with a bounded in-memory tmpfs pool
          micropod machine host-ports [show] | allow <port>… | deny <port>… [--json]
                                                  the Mac's loopback ports containers reach at
                                                  10.42.0.1:<port> (machine.json `allowHostPorts`);
                                                  every container, of any trust tier, reaches an
                                                  allowed port. Applies at the next start: says when a
                                                  restart is pending, never restarts
          micropod machine host-reach [show] | refuse | allow [--json]
                                                  whether containers reach this Mac's own addresses and
                                                  the networks only it reaches (machine.json
                                                  `hostReach`; refuse, the default, leaves only the host
                                                  ports). Applies at the next start, like host-ports
          micropod machine profile [show] | apply [--profile FILE|-] [--image-names shared|family]
                                 [--require-host-ports P,…] [--host-reach refuse|allow]
                                 [--docker-socket trusted|any] [--restart-if-needed [--if-idle]] [--json]
                                                  a rig's profile in one command: the cache policy's
                                                  image names and Docker socket policy, the host ports
                                                  (only added) and host reach, each set as the commands
                                                  above set it, in one machine.json write and only where
                                                  it differs. Reports per setting what was asked, what
                                                  machine.json holds, what the running machine does,
                                                  what changed and what waits for a restart;
                                                  --restart-if-needed restarts for it, --if-idle only
                                                  while the machine runs nothing (its drain status).
                                                  --profile takes {"imageNames", "requiredHostPorts",
                                                  "hostReach", "dockerSocket"} (RigService/
                                                  ApplyMachineProfile on the owner's API socket)
          micropod machine volume ls|share|grant|revoke|explain
                                                  attach extra macOS host directories (Virtio-FS shares,
                                                  e.g. /Volumes/…) and grant per-project or per-GitHub-
                                                  runner access or auto-mounts (host shares or named
                                                  Docker volumes); grants hot-reload without restarting
                                                  the machine (`micropod machine volume help` for flags)
          micropod machine builder install|status|rm
                                                  the lower-level form of `micropod docker install
                                                  --builder remote`: the fallback `docker build` path
                                                  for an engine that cannot build on its Docker
                                                  socket: docker context `micropod` and remote buildx
                                                  builder `micropod-buildkit` (then `BUILDX_BUILDER=
                                                  micropod-buildkit docker --context micropod build
                                                  …`); install never changes the current context or
                                                  any other builder; rm first selects the context
                                                  `micropod docker install --use` replaced when
                                                  `micropod` is current
          micropod machine autostart on [--no-load] [--program <path>] [--force]
          micropod machine autostart off [--force]
          micropod machine autostart status [--json]
                                                  a LaunchAgent that runs `machine serve` under
                                                  launchd: it starts the machine at login and stops it
                                                  cleanly (SIGTERM, guest poweroff) at logout and
                                                  shutdown. `on` loads it now, which starts the machine
                                                  under launchd (a running machine with containers is
                                                  deferred unless --force); --no-load takes effect at
                                                  the next login. `off` unloads it (deferred while
                                                  containers run unless --force) and starts a machine
                                                  that was running again outside launchd. Without it,
                                                  nothing stops the machine cleanly at logout
          micropod machine serve [--link-socket]  run the supervisor in the foreground; --link-socket
                                                  links the canonical Docker socket once it is ready
                                                  (as `machine start` does; the LaunchAgent passes it)

        The root is MICROPOD_HVF_ROOT or ~/.micropod/hvf. `micropod run --runtime hvf …`
        starts the machine on demand (enable the engine first: `micropod runtime enable hvf`).
        Docker bind mounts resolve under the workspace, the home directory by default
        (`--workspace ""` turns host bind mounts off).

        Dependency caches (Go, golangci-lint, npm, pnpm, yarn, pip, uv, cargo, corepack, Maven,
        Gradle, Bun, sccache, Playwright, SwiftPM) attach to every container by default, shared per
        scope ("default"); per container, the labels io.micropod.cache=auto|off|<tools> and
        io.micropod.cache.scope=<scope> (or `micropod run --cache … --cache-scope …`) refine the
        policy. Tools: go (= gomod,gobuild), gomod, gobuild, golangcilint, npm, pnpm, yarn,
        yarnberry, pip, uv, cargo, corepack, maven, gradle, bun, sccache, playwright, swiftpm.
        """

    static let hvfOnly: Set<String> = [
        "install", "start", "restart", "status", "capacity", "top", "serve", "docker-endpoint", "buildkit-endpoint",
        "link-socket",
        "help", "cache", "volume", "volumes", "builder", "autostart", "disk", "resources", "resize", "host-ports",
        "host-reach", "profile",
    ]

    /// The hvf machine command in a whole `micropod` argv, if it is one: the
    /// arguments after `machine` (or `machines`), with the global flags
    /// (`--json`, `--no-color`, `--cli <path>`) removed wherever they sit,
    /// the way the main dispatcher removes them.
    static func route(_ argv: [String]) -> (args: [String], json: Bool)? {
        var args = argv
        let json = args.contains("--json")
        args.removeAll { $0 == "--json" || $0 == "--no-color" }
        if let index = args.firstIndex(of: "--cli"), index + 1 < args.count {
            args.removeSubrange(index...index + 1)
        }
        guard args.first == "machine" || args.first == "machines" else { return nil }
        let machineArgs = Array(args.dropFirst())
        return handles(machineArgs) ? (machineArgs, json) : nil
    }

    /// True when `args` (after `machine`) is an hvf machine command.
    static func handles(_ args: [String]) -> Bool {
        guard let sub = args.first else { return false }
        if hvfOnly.contains(sub) { return true }
        let rest = Array(args.dropFirst())
        switch sub {
        case "stop":
            return (try? parseArgs(rest, boolFlags: [], valueFlags: ["--timeout"], commandName: "machine stop"))?
                .positionals.isEmpty ?? false
        case "logs":
            return (try? parseLogs(rest))?.positionals.isEmpty ?? false
        default:
            return false
        }
    }

    static func main(_ args: [String], json: Bool) async -> Int32 {
        let environment = ProcessInfo.processInfo.environment
        let client = HVFMachineClient(environment: environment)
        let rest = Array(args.dropFirst())
        do {
            switch args.first ?? "help" {
            case "install": try await install(rest, layout: client.layout)
            case "start":
                let parsed = try parseArgs(rest, boolFlags: [], valueFlags: ["--timeout"], commandName: "machine start")
                try await client.ensureRunning(timeout: .seconds(parsed.intValue("--timeout", default: 180)))
                autoLink(client)
                print("hvf machine running — DOCKER_HOST=\(client.layout.dockerEndpoint)")
                await afterStart(client, environment: environment)
            case "stop":
                let parsed = try parseArgs(rest, boolFlags: [], valueFlags: ["--timeout"], commandName: "machine stop")
                let stopped = try await client.stop(
                    timeout: parsed.value("--timeout").flatMap(Int.init).map { .seconds($0) })
                print(stopped ? "hvf machine stopped" : "hvf machine was not running")
            case "restart":
                _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine restart")
                try await client.restart()
                autoLink(client)
                print("hvf machine running — DOCKER_HOST=\(client.layout.dockerEndpoint)")
            case "status":
                _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine status")
                return try await status(client, json: json)
            case "capacity":
                _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine capacity")
                try await capacity(client, json: json)
            case "top": try await MachineTopCommand.run(rest, client: client, json: json)
            case "logs": try await logs(rest, layout: client.layout)
            case "docker-endpoint":
                _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine docker-endpoint")
                print(client.layout.dockerEndpoint)
            case "buildkit-endpoint":
                _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine buildkit-endpoint")
                print(try client.buildkitEndpoint())
            case "link-socket":
                let parsed = try parseArgs(
                    rest, boolFlags: ["--force"], valueFlags: [], commandName: "machine link-socket")
                let linkURL = try client.linkCanonicalDockerSocket(force: parsed.has("--force"))
                if json {
                    let payload = [
                        "link": linkURL.path,
                        "target": client.layout.dockerSocket.path,
                        "dockerEndpoint": "unix://" + linkURL.path,
                    ]
                    let data = try JSONSerialization.data(
                        withJSONObject: payload, options: [.prettyPrinted, .sortedKeys])
                    print(String(decoding: data, as: UTF8.self))
                } else {
                    print("linked \(linkURL.path) -> \(client.layout.dockerSocket.path)")
                }
            case "serve":
                let parsed = try parseArgs(
                    rest, boolFlags: ["--link-socket"], valueFlags: [], commandName: "machine serve")
                return try await serve(
                    layout: client.layout, environment: environment, linkSocket: parsed.has("--link-socket"))
            case "autostart":
                return try await autostartReportingPlainly(
                    rest, agent: HVFMachineAutostartAgent(layout: client.layout, environment: environment),
                    client: client, environment: environment, json: json)
            case "cache": try cache(rest, client: client, json: json)
            case "host-ports": try MachineHostAccessCommands.hostPorts(rest, client: client, json: json)
            case "host-reach": try MachineHostAccessCommands.hostReach(rest, client: client, json: json)
            case "profile": try await MachineProfileCommands.run(rest, client: client, json: json)
            case "volume", "volumes": try await MachineVolumeCommands.run(rest, client: client, json: json)
            case "drain": try await drain(rest, client: client, json: json)
            case "disk": try await disk(rest, layout: client.layout, json: json)
            case "resources":
                _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine resources")
                try await resources(client, json: json)
            case "resize": try await resize(rest, client: client, json: json)
            case "builder": try builder(rest, layout: client.layout, environment: environment, json: json)
            default:
                print(helpText)
                return args.first == "help" ? ExitCode.ok : ExitCode.usage
            }
            return ExitCode.ok
        } catch let error as UsageError {
            FileHandle.standardError.write(Data("usage: \(error.message)\n".utf8))
            return ExitCode.usage
        } catch {
            FileHandle.standardError.write(Data("error: \(errorMessage(error))\n".utf8))
            return ExitCode.failure
        }
    }

    /// After `machine start` or `machine restart`: points the canonical
    /// Docker socket at the machine when it is the standard one or the caller
    /// asked (`HVFMachineClient.autoLinksCanonicalDockerSocket`), and says so
    /// on stderr when it did not. Never fails the command.
    static func autoLink(_ client: HVFMachineClient) {
        switch client.autoLinkCanonicalDockerSocket() {
        case .linked: break
        case .skipped(let note), .refused(let note):
            FileHandle.standardError.write(Data("note: \(note)\n".utf8))
        }
    }

    // MARK: install

    static func install(_ args: [String], layout: HVFMachineLayout) async throws {
        let parsed = try parseArgs(
            args, boolFlags: ["--replace-disk", "--no-cache-disk"],
            valueFlags: [
                "--vmm", "--kernel", "--initrd", "--tools", "--disk-from", "--disk-image", "--disk-size",
                "--cache-disk-size", "--cpus", "--memory-mib", "--workspace", "--amd64",
            ],
            commandName: "machine install")
        guard parsed.positionals.isEmpty else {
            throw UsageError(message: "machine install takes no positional arguments")
        }
        func url(_ flag: String) -> URL? {
            parsed.value(flag).map { URL(fileURLWithPath: NSString(string: $0).expandingTildeInPath) }
        }
        func int(_ flag: String) throws -> Int? {
            guard let raw = parsed.value(flag) else { return nil }
            guard let value = Int(raw) else { throw UsageError(message: "\(flag) wants an integer, got '\(raw)'") }
            return value
        }
        let image = parsed.value("--disk-image").map { $0 == "default" ? HVFMachineInstaller.defaultDiskImage : $0 }
        let cacheDiskBytes = try parsed.value("--cache-disk-size").map { try diskBytes($0) }
        if let amd64 = parsed.value("--amd64"), !HVFMachineConfig.amd64Settings.contains(amd64) {
            throw UsageError(message: "--amd64 wants auto or off, got '\(amd64)'")
        }
        if cacheDiskBytes != nil, parsed.has("--no-cache-disk") {
            throw UsageError(message: "machine install: --no-cache-disk and --cache-disk-size contradict each other")
        }
        let request = HVFInstallRequest(
            vmm: url("--vmm"), kernel: url("--kernel"), initrd: url("--initrd"), tools: url("--tools"),
            diskFrom: url("--disk-from"), diskImage: image,
            diskBytes: try diskBytes(parsed.value("--disk-size") ?? defaultDiskSize),
            cacheDiskBytes: cacheDiskBytes, noCacheDisk: parsed.has("--no-cache-disk"),
            replaceDisk: parsed.has("--replace-disk"),
            cpus: try int("--cpus"), memoryMiB: try int("--memory-mib"),
            workspace: parsed.value("--workspace").map { $0.isEmpty ? "" : NSString(string: $0).expandingTildeInPath },
            amd64: parsed.value("--amd64"))
        let warnings = try await HVFMachineInstaller.install(
            request, layout: layout, packagedExecutable: CLIInstall.currentExecutable()
        ) {
            print($0)
        }
        for warning in warnings { FileHandle.standardError.write(Data("warning: \(warning)\n".utf8)) }
        if let hint = HVFMachineCachePolicy.rigDefaultTrustHint(layout: layout) { print("note: \(hint)") }
        print("hvf machine installed under \(layout.root.path)")
    }

    /// A fresh disk's size: sparse, so only what the guest writes is allocated.
    static let defaultDiskSize = "64g"

    /// "32g", "40960m" → bytes.
    static func diskBytes(_ raw: String, flag: String = "--disk-size") throws -> UInt64 {
        let lower = raw.lowercased()
        let scale: UInt64 = lower.hasSuffix("g") ? 1 << 30 : lower.hasSuffix("m") ? 1 << 20 : 0
        guard scale > 0, let count = UInt64(lower.dropLast()), count > 0 else {
            throw UsageError(message: "\(flag) wants a size such as 32g or 40960m, got '\(raw)'")
        }
        let (bytes, overflow) = count.multipliedReportingOverflow(by: scale)
        guard !overflow else { throw UsageError(message: "\(flag) '\(raw)' is too large") }
        return bytes
    }

    // MARK: status

    struct StatusReport: Encodable {
        var root: String
        /// The Docker Engine API (kept as `endpoint` for existing readers).
        var endpoint: String
        var dockerEndpoint: String
        /// nil when the tool bundle ships no BuildKit.
        var buildkitEndpoint: String?
        var installed: Bool
        var missing: [String]
        var problem: String?
        var phase: String
        var supervisorAlive: Bool
        var summary: String
        var state: HVFMachineState?
        var stateError: String?
        var capabilities: HVFMachineCapabilities
        /// The effective cache policy (machine.json `cache`, else the defaults).
        var cachePolicy: HVFMachineCachePolicy
        /// What the running machine's guest applies of `cachePolicy.imageNames`
        /// (its rendered policy file); nil while no machine runs.
        var imageNamesApplied: HVFMachineCachePolicy.ImageNames?
        /// The `caches:` line.
        var caches: String
        /// The `docker build:` line.
        var dockerBuild: String
        /// Host loopback ports open to the guest now and at the next start.
        var hostPorts: HVFHostPortStatus
        /// The `host reach:` line: whether containers reach this Mac's own
        /// addresses (`HVFHostReachPlan`).
        var hostReach: String
        /// Each disk's flush mode now and at the next start.
        var diskFlush: HVFDiskFlushStatus
        /// The guest's account of its cache disk and whether shared caches
        /// are on this boot (`unknown` while the machine is not running).
        var cacheDisk: HVFCacheDiskObservation
        /// Each disk's image, filesystem and allocated sizes.
        var diskSizes: [String: HVFMachineDisks.Sizes]
        /// Micropod's docker command (`micropod docker cli status`).
        var dockerCommand: DockerCommandInstall.Status
        /// The engine's unreferenced anonymous volumes; nil while the machine
        /// is not running or from an engine that predates the report.
        var anonymousVolumes: HVFAnonymousVolumes?
    }

    static func status(_ client: HVFMachineClient, json: Bool) async throws -> Int32 {
        let status = client.status()
        let capabilities = await client.capabilities()
        let buildkit = capabilities.buildkit ? client.layout.buildkitEndpoint : nil
        let config = (try? HVFMachineConfig.load(from: client.layout.config)) ?? HVFMachineConfig()
        let policy = config.effectiveCachePolicy
        let fallbackInstalled =
            capabilities.dockerBuild == .fallback
            ? fallbackContextInstalled(client.layout, environment: ProcessInfo.processInfo.environment) : nil
        let cachesLine = cachesLine(capabilities, policy: policy)
        let buildLine = dockerBuildLine(capabilities, fallbackInstalled: fallbackInstalled)
        let hostPorts = HVFHostPortStatus(config: config, state: status.state, supervisorAlive: status.supervisorAlive)
        let hostReach = HVFHostReachPlan.statusLine(
            layout: client.layout, config: config, state: status.state, supervisorAlive: status.supervisorAlive)
        // machine.json read on its own: a file that does not load refuses
        // the next start, and the line says so instead of the defaults.
        let diskFlush = HVFDiskFlushStatus.current(
            layout: client.layout, state: status.state, supervisorAlive: status.supervisorAlive)
        let cacheDisk = await client.cacheDiskObservation()
        let anonymousVolumes = await client.anonymousVolumes()
        var diskSizes: [String: HVFMachineDisks.Sizes] = [:]
        for disk in HVFMachineDisks.Disk.allCases {
            if let sizes = HVFMachineDisks.sizes(disk, layout: client.layout) { diskSizes[disk.rawValue] = sizes }
        }
        let dockerCommand = DockerCommandInstall(
            environment: ProcessInfo.processInfo.environment, engineSocket: client.layout.dockerSocket
        ).status()
        if json {
            let report = StatusReport(
                root: status.root, endpoint: client.layout.dockerEndpoint, dockerEndpoint: client.layout.dockerEndpoint,
                buildkitEndpoint: buildkit, installed: status.installed, missing: status.missing,
                problem: status.problem, phase: status.phase.rawValue, supervisorAlive: status.supervisorAlive,
                summary: status.summary, state: status.state, stateError: status.stateError,
                capabilities: capabilities, cachePolicy: policy,
                imageNamesApplied: HVFMachineCachePolicy.appliedImageNames(layout: client.layout), caches: cachesLine,
                dockerBuild: buildLine,
                hostPorts: hostPorts, hostReach: hostReach, diskFlush: diskFlush, cacheDisk: cacheDisk,
                diskSizes: diskSizes, dockerCommand: dockerCommand, anonymousVolumes: anonymousVolumes)
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
            encoder.dateEncodingStrategy = .iso8601
            print(String(decoding: try encoder.encode(report), as: UTF8.self))
            return ExitCode.ok
        }
        print("machine:    \(status.summary)")
        print("root:       \(status.root)")
        print("endpoint:   \(client.layout.dockerEndpoint)")
        if let buildkit {
            print("buildkit:   \(buildkit)")
        } else if status.installed {
            print("buildkit:   none (the tool bundle lacks \(capabilities.buildkitMissing.joined(separator: ", ")))")
        }
        if let engine = capabilities.engine {
            print("engine:     \(engine.version) (Docker API \(engine.minAPIVersion)–\(engine.apiVersion))")
        }
        if status.installed {
            print("caches:     \(cachesLine)")
            for warning in policy.loadWarnings { print("            warning: \(warning)") }
            print("cache disk: \(cacheDisk.summary)")
            print("docker build: \(buildLine)")
            print("host ports: \(hostPorts.summary)")
            for refusal in hostPorts.refused { print("            \(refusal.message)") }
            print("host reach: \(hostReach)")
            print("disk flush: \(diskFlush.summary)")
            print("disks:      \(diskSizesLine(diskSizes))")
            if let anonymousVolumes { print("volumes:    \(anonymousVolumes.summary)") }
        }
        print(
            "docker cmd: \(UpdateCommands.dockerCommandLine(dockerCommand).replacingOccurrences(of: "Docker command — ", with: ""))"
        )
        if let state = status.state {
            print("supervisor: pid \(state.supervisorPID)\(status.supervisorAlive ? "" : " (exited)")")
            if let vmm = state.vmmPID, status.supervisorAlive { print("vmm:        pid \(vmm)") }
            if let started = state.startedAt { print("started:    \(ISO8601DateFormatter().string(from: started))") }
            if let ready = state.readyAt, status.phase == .running {
                print("ready:      \(ISO8601DateFormatter().string(from: ready))")
            }
            print("restarts:   \(state.restartCount)")
            if let reason = state.lastExitReason { print("last exit:  \(reason)") }
            // The guest watchdog (machine.json `watchdog`): its mode, the
            // guest's last reading and the restarts it made.
            if let watchdog = HVFGuestWatchdog.statusLine(state: state, supervisorAlive: status.supervisorAlive) {
                print("watchdog:   \(watchdog)")
            }
        }
        return ExitCode.ok
    }

    /// `OS 64.0 GiB (filesystem 64.0 GiB, 21.3 GiB on the Mac), cache …`.
    static func diskSizesLine(_ sizes: [String: HVFMachineDisks.Sizes]) -> String {
        let parts = HVFMachineDisks.Disk.allCases.compactMap { disk -> String? in
            guard let s = sizes[disk.rawValue] else { return nil }
            let name = disk == .os ? "OS" : "cache"
            var fs = s.filesystemBytes.map { "filesystem \(HVFMachineDisks.gib($0))" } ?? "not ext4"
            if s.filesystemBehind { fs += ", not grown to the image: run `micropod machine disk grow`" }
            let mac = s.allocatedBytes.map { ", \(HVFMachineDisks.gib($0)) on the Mac" } ?? ""
            return "\(name) \(HVFMachineDisks.gib(s.imageBytes)) (\(fs)\(mac))"
        }
        return parts.isEmpty ? "none" : parts.joined(separator: "; ")
    }

    // MARK: disk

    static func disk(_ args: [String], layout: HVFMachineLayout, json: Bool) async throws {
        switch args.first {
        case nil, "status", "show":
            _ = try parseArgs(Array(args.dropFirst()), boolFlags: [], valueFlags: [], commandName: "machine disk")
            var sizes: [String: HVFMachineDisks.Sizes] = [:]
            for disk in HVFMachineDisks.Disk.allCases {
                if let s = HVFMachineDisks.sizes(disk, layout: layout) { sizes[disk.rawValue] = s }
            }
            if json {
                let encoder = JSONEncoder()
                encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
                print(String(decoding: try encoder.encode(sizes), as: UTF8.self))
            } else {
                print("disks: \(diskSizesLine(sizes))")
                // Not the machine's disk, but where a rig's disk also goes.
                if let line = RuntimeStorageCommands.diskLine() { print(line) }
            }
        case "grow":
            let parsed = try parseArgs(
                Array(args.dropFirst()), boolFlags: [], valueFlags: ["--os", "--cache"],
                commandName: "machine disk grow")
            guard parsed.positionals.isEmpty else {
                throw UsageError(message: "machine disk grow takes no positional arguments")
            }
            var targets: [HVFMachineDisks.Disk: UInt64] = [:]
            if let raw = parsed.value("--os") { targets[.os] = try diskBytes(raw, flag: "--os") }
            if let raw = parsed.value("--cache") { targets[.cache] = try diskBytes(raw, flag: "--cache") }
            guard !targets.isEmpty else {
                throw UsageError(message: "machine disk grow: name a new size with --os and/or --cache (such as 64g)")
            }
            let grown = try await HVFMachineDisks.grow(targets, layout: layout) { print($0) }
            if json {
                let encoder = JSONEncoder()
                encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
                print(String(decoding: try encoder.encode(grown), as: UTF8.self))
            } else if !grown.isEmpty {
                print("grew \(grown.map { $0.disk.label }.joined(separator: " and ")); start the machine to use it")
            }
        default:
            throw UsageError(message: "machine disk: unknown subcommand '\(args[0])' (status or grow)")
        }
    }

    // MARK: resources and resize

    /// `machine resources`: the report `GetMachineResources` answers, read
    /// in this process.
    static func resources(_ client: HVFMachineClient, json: Bool) async throws {
        let capacity = client.isServing ? try? await client.capacityMessage(timeout: .seconds(2)) : nil
        let report = HVFMachineResources.report(layout: client.layout, capacity: capacity)
        if json {
            print(try report.message.jsonString())
            return
        }
        for line in resourceLines(report) { print(line) }
    }

    static let resizeValueFlags: Set<String> = [
        "--cpus", "--memory", "--disk", "--cache-disk", "--cache-budget", "--cache-max-age", "--cache-min-free",
    ]

    /// The change `machine resize`'s flags name.
    static func resizeChange(_ parsed: ParsedArgs) throws -> HVFMachineResources.Change {
        func off(_ raw: String) -> Bool {
            ["off", "none", "0"].contains(raw.trimmingCharacters(in: .whitespaces).lowercased())
        }
        var change = HVFMachineResources.Change()
        if let raw = parsed.value("--cpus") {
            guard let cpus = Int(raw), cpus > 0 else {
                throw UsageError(message: "--cpus wants a whole number of vCPUs, got '\(raw)'")
            }
            change.cpus = cpus
        }
        if let raw = parsed.value("--memory") { change.memoryBytes = try parseCacheSizeBytes(raw, flag: "--memory") }
        if let raw = parsed.value("--disk") { change.osDiskBytes = try parseCacheSizeBytes(raw, flag: "--disk") }
        if let raw = parsed.value("--cache-disk") {
            change.cacheDiskBytes = try parseCacheSizeBytes(raw, flag: "--cache-disk")
        }
        if let raw = parsed.value("--cache-budget") {
            change.cacheBudgetBytes = off(raw) ? 0 : try parseCacheSizeBytes(raw, flag: "--cache-budget")
        }
        if let raw = parsed.value("--cache-max-age") {
            if off(raw) {
                change.cacheMaxAgeDays = 0
            } else {
                let trimmed = raw.lowercased().hasSuffix("d") ? String(raw.dropLast()) : raw
                guard let days = Int(trimmed), days > 0 else {
                    throw UsageError(message: "--cache-max-age wants a number of days or off, got '\(raw)'")
                }
                change.cacheMaxAgeDays = days
            }
        }
        if let raw = parsed.value("--cache-min-free") {
            change.cacheMinFreeBytes = off(raw) ? 0 : try parseCacheSizeBytes(raw, flag: "--cache-min-free")
        }
        return change
    }

    /// `machine resize`: checked and written in this process as the API's
    /// SetMachineResources does, then with `--restart` applied now.
    static func resize(_ args: [String], client: HVFMachineClient, json: Bool) async throws {
        let parsed = try parseArgs(
            args, boolFlags: ["--restart", "--force", "--dry-run", "--revert"], valueFlags: resizeValueFlags,
            commandName: "machine resize")
        guard parsed.positionals.isEmpty else {
            throw UsageError(message: "machine resize takes no positional arguments")
        }
        let change = try resizeChange(parsed)
        let revert = parsed.has("--revert")
        let restart = parsed.has("--restart")
        let dryRun = parsed.has("--dry-run")
        if revert, !change.isEmpty {
            throw UsageError(message: "machine resize: --revert takes no new size with it")
        }
        if parsed.has("--force"), !restart {
            throw UsageError(message: "machine resize: --force goes with --restart")
        }
        guard !change.isEmpty || revert || restart else {
            throw UsageError(
                message: "machine resize: name a size (--cpus N, --memory 64g, --disk 128g, --cache-disk 128g, "
                    + "--cache-budget 32g, --cache-max-age 30, --cache-min-free 6g), --revert or --restart; "
                    + "`micropod machine resources` shows the bounds")
        }
        let layout = client.layout
        let capacity = client.isServing ? try? await client.capacityMessage(timeout: .seconds(2)) : nil
        var applied: HVFMachineResources.Applied
        if revert {
            applied = try HVFMachineResources.revertPending(layout: layout, capacity: capacity, dryRun: dryRun)
        } else if change.isEmpty {
            applied = HVFMachineResources.Applied(
                report: HVFMachineResources.report(layout: layout, capacity: capacity), changes: [], warnings: [],
                dryRun: dryRun)
        } else {
            applied = try HVFMachineResources.apply(change, layout: layout, capacity: capacity, dryRun: dryRun)
        }
        if !json {
            for line in applied.changes { print("\(dryRun ? "would change" : "changed"): \(line)") }
        }
        for warning in applied.warnings { FileHandle.standardError.write(Data("warning: \(warning)\n".utf8)) }
        var appliedNow = false
        if restart, !dryRun, applied.report.resources.contains(where: { $0.pending != nil }) {
            if client.isServing {
                if !parsed.has("--force"), let busy = await client.activeWorkloadSummary() {
                    throw MicropodError.message(
                        "failedPrecondition: deferred: \(busy); the change is saved and waits for the next restart "
                            + "(--force to restart now, stopping them)")
                }
                if !json { print("restarting the machine to apply it…") }
                try await client.restart()
                autoLink(client)
                appliedNow = true
            } else {
                let grew = await HVFMachineResources.growPendingDisks(layout: layout) { line in
                    if !json { print(line) }
                }
                appliedNow = grew != nil
            }
            let after = client.isServing ? try? await client.capacityMessage(timeout: .seconds(2)) : nil
            applied.report = HVFMachineResources.report(layout: layout, capacity: after)
            if appliedNow, let outcome = applied.report.outcome, outcome.failed {
                throw MicropodError.message("internal: \(outcome.detail)")
            }
        }
        if json {
            let report = applied.report
            let result = Micropod_V1_SetMachineResourcesResult.with {
                $0.resources = report.message
                $0.changes = applied.changes
                $0.warnings = applied.warnings
                $0.appliedNow = appliedNow
            }
            print(try result.jsonString())
            return
        }
        for line in resourceLines(applied.report) { print(line) }
    }

    /// `machine resources` as text: one row per resource, then the Mac's
    /// share, the last outcome and the notes.
    static func resourceLines(_ r: HVFMachineResources.Report) -> [String] {
        func label(_ kind: HVFMachineResources.Kind) -> String {
            kind == .cacheMinFree ? "cache min free" : kind.title
        }
        func value(_ kind: HVFMachineResources.Kind, _ number: UInt64?) -> String { number.map(kind.format) ?? "—" }
        func used(_ resource: HVFMachineResources.Resource) -> String {
            guard let used = resource.used else { return "—" }
            return resource.kind == .cpus
                ? String(format: "%.1f busy", used) : HVFMachineResources.size(UInt64(max(0, used)))
        }
        func pad(_ text: String, _ width: Int) -> String {
            text.count >= width ? text + " " : text + String(repeating: " ", count: width - text.count)
        }
        let size = r.runningSize.map { " · \($0.summary)" } ?? ""
        let containers = r.containersRunning.map { " · \($0) container\($0 == 1 ? "" : "s") running" } ?? ""
        var lines = ["machine:  \(r.phase.rawValue)\(size)\(containers)"]
        lines.append(
            pad("", 16) + pad("NOW", 11) + pad("NEXT START", 18) + pad("IN USE", 12) + pad("RANGE", 22) + "CHANGE")
        for resource in r.resources {
            let kind = resource.kind
            var next = value(kind, resource.configured)
            if resource.pending != nil { next += " (waits)" }
            var range =
                resource.applies == .unavailable
                ? "—" : kind.formatRange(resource.min, resource.max)
            if kind.zeroClears, resource.applies != .unavailable { range += ", off" }
            let change: String =
                switch resource.applies {
                case .live: "at once"
                case .restart: kind.isDisk ? "restart (grows offline)" : "restart"
                case .unavailable: "unavailable: \(resource.unavailable ?? "")"
                }
            lines.append(
                pad(label(kind), 16) + pad(value(kind, resource.current), 11) + pad(next, 18) + pad(used(resource), 12)
                    + pad(range, 22) + change)
        }
        let gib = HVFMachineResources.size
        lines.append(
            "host:     \(r.host.cpus) cores · \(gib(r.host.memoryBytes)) memory, \(gib(r.host.memoryReserveBytes)) "
                + "kept for macOS · volume \(gib(r.host.volumeFreeBytes)) free, \(gib(r.host.volumeReserveBytes)) "
                + "kept free, the disks may still write \(gib(r.disksUnwrittenBytes))")
        if let outcome = r.outcome {
            let at = ISO8601DateFormatter().string(from: outcome.at)
            lines.append("last:     \(at) \(outcome.failed ? "FAILED: " : "")\(outcome.detail)")
        }
        for note in r.notes where note != r.outcome?.detail { lines.append("note:     \(note)") }
        return lines
    }

    /// `auto, scope default (engine 1a2b3c4d5e6f)`, or why there are none.
    static func cachesLine(_ capabilities: HVFMachineCapabilities, policy: HVFMachineCachePolicy) -> String {
        guard capabilities.caches else { return "unavailable (tool bundle has no cache support)" }
        let short = { (commit: String) in String(commit.prefix(12)) }
        var engine = capabilities.engineCommit.map { "engine \(short($0))" } ?? "engine commit unknown"
        if let live = capabilities.engine?.gitCommit, capabilities.engineCommitMatches == false {
            engine += "; the running engine reports \(short(live))"
        }
        return "\(policy.summary) (\(engine))"
    }

    /// How stock `docker build` reaches BuildKit.
    static func dockerBuildLine(_ capabilities: HVFMachineCapabilities, fallbackInstalled: Bool?) -> String {
        switch capabilities.dockerBuild {
        case .ready: return "ready (docker socket)"
        case .unavailable: return "unavailable (bundle lacks buildkitd)"
        case .fallback:
            let probe = capabilities.grpcProbeStatus.map { "; the engine answers /grpc with \($0)" } ?? ""
            return fallbackInstalled == true
                ? "fallback builder only (`\(HVFBuilderSetup.buildCommand)`\(probe))"
                : "fallback builder only (run `micropod machine builder install`\(probe))"
        }
    }

    /// Whether docker context `micropod` points at this machine; nil
    /// without a docker CLI. Cheap: it never contacts BuildKit.
    static func fallbackContextInstalled(_ layout: HVFMachineLayout, environment: [String: String]) -> Bool? {
        guard
            let setup = try? HVFBuilderSetup(
                layout: layout, environment: environment, runner: HVFProcessRunner(timeout: .seconds(10))),
            let (piece, _) = try? setup.contextState()
        else { return nil }
        return piece == .ok
    }

    /// After `machine start`: an engine that cannot build on its Docker
    /// socket gets the fallback builder (policy `buildkit.registerBuildx`)
    /// or a one-line hint. Never fails the start.
    static func afterStart(_ client: HVFMachineClient, environment: [String: String]) async {
        let capabilities = await client.capabilities()
        guard capabilities.buildkit, !capabilities.grpcBuild else { return }
        let config = (try? HVFMachineConfig.load(from: client.layout.config)) ?? HVFMachineConfig()
        if config.effectiveCachePolicy.buildkit.registerBuildx {
            do {
                let setup = try HVFBuilderSetup(layout: client.layout, environment: environment)
                for line in try setup.install() { print("builder: \(line)") }
            } catch {
                FileHandle.standardError.write(
                    Data("warning: could not install the fallback builder: \(errorMessage(error))\n".utf8))
            }
            return
        }
        if fallbackContextInstalled(client.layout, environment: environment) == true { return }
        print(
            "hint: this engine cannot serve `docker build` on its socket; "
                + "`micropod machine builder install` adds a fallback builder (`\(HVFBuilderSetup.buildCommand)`)")
    }

    // MARK: cache policy

    static let policyValueFlags: Set<String> = Set([
        "--mode", "--default-scope", "--allow-scopes", "--tools", "--go-trimpath", "--pnpm-legacy-env",
        "--register-buildx", "--share-l0", "--go-proxy", "--npm-registry", "--max-bytes", "--max-age-days",
        "--min-free-bytes", "--default-trust", "--proxy-untrusted", "--docker-socket",
        "--default-limits", "--privileged", "--image-names", "--prune-anonymous-volumes",
        "--ephemeral-service-tmpfs", "--sealed-go-mode", "--sealed-go-add", "--sealed-go-rm",
    ]).union(evictionValueFlags)

    /// `machine capacity`: the report `GetMachineCapacity` answers, read
    /// from the guest in this process.
    static func capacity(_ client: HVFMachineClient, json: Bool) async throws {
        let report: Micropod_V1_MachineCapacity
        do {
            report = try await client.capacityMessage()
        } catch let error as HVFMachineClient.CapacityUnavailable {
            throw MicropodError.message("unavailable: \(error.message)")
        }
        if json {
            print(try report.jsonString())
            return
        }
        for line in capacityLines(report) { print(line) }
    }

    static func capacityLines(_ r: Micropod_V1_MachineCapacity) -> [String] {
        func gib(_ bytes: UInt64) -> String { String(format: "%.1f GiB", Double(bytes) / 1_073_741_824) }
        func one(_ value: Double) -> String { String(format: "%.1f", value) }
        var lines = [
            "machine:    \(r.cpus) CPUs, \(gib(r.memoryBytes))",
            "cpu:        \(one(r.usage.cpuBusyCpus)) of \(r.cpus) busy, load \(one(r.usage.load1)) "
                + "\(one(r.usage.load5)) \(one(r.usage.load15)), \(r.usage.tasks) tasks of \(r.pidMax)",
            "memory:     \(gib(r.usage.memoryUsedBytes)) used, \(gib(r.usage.memoryAvailableBytes)) available",
            "containers: \(r.containers.running) running, \(r.containers.starting) starting, "
                + "\(r.containers.created) created, \(r.containers.exited) exited (limits: "
                + "\(one(Double(r.containers.requestedMilliCpu) / 1000)) CPUs, "
                + "\(gib(UInt64(max(0, r.containers.requestedMemoryBytes)))); \(r.containers.withoutCpuLimit) without a CPU limit)",
        ]
        for family in r.containers.families where family.running > 0 {
            lines.append(
                "  \(family.name.isEmpty ? "(host)" : family.name): \(family.running) running of \(family.total)")
        }
        lines.append(
            "starts:     \(r.engine.startsInFlight) in flight, p50 \(r.engine.startP50Ms) ms, "
                + "p95 \(r.engine.startP95Ms) ms over the last \(r.engine.startsSampled)")
        if r.pressure.available {
            lines.append(
                "pressure:   cpu \(one(r.pressure.cpu.some.avg10)), memory \(one(r.pressure.memory.some.avg10))/"
                    + "\(one(r.pressure.memory.full.avg10)), io \(one(r.pressure.io.some.avg10))/"
                    + "\(one(r.pressure.io.full.avg10)) (PSI avg10: some, or some/full)")
        } else {
            lines.append("pressure:   the guest kernel reports none (PSI is off)")
        }
        lines.append(
            "disks:      OS \(gib(r.osDisk.freeBytes)) free of \(gib(r.osDisk.totalBytes))"
                + (r.hasCacheDisk ? ", cache \(gib(r.cacheDisk.freeBytes)) free of \(gib(r.cacheDisk.totalBytes))" : "")
        )
        lines.append(
            "mac:        memory pressure \(r.host.memoryPressure.isEmpty ? "unknown" : r.host.memoryPressure), "
                + "\(gib(r.host.memoryAvailableBytes)) available of \(gib(r.host.memoryBytes)), load \(one(r.host.load1))"
        )
        let unit = "\(one(r.headroom.unitCpu)) CPU, \(gib(r.headroom.unitMemoryBytes))"
        if r.headroom.underPressure {
            lines.append("headroom:   0 — under pressure: \(r.headroom.reasons.joined(separator: "; "))")
        } else {
            lines.append(
                "headroom:   \(r.headroom.containers) more containers of \(unit) each (limited by "
                    + "\(r.headroom.limitedBy); cpu \(r.headroom.byCpu), memory \(r.headroom.byMemory), "
                    + "tasks \(r.headroom.byTasks), containers \(r.headroom.byContainers))")
        }
        return lines
    }

    static func cache(_ args: [String], client: HVFMachineClient, json: Bool) throws {
        guard args.first == "policy" else {
            throw UsageError(
                message: "machine cache policy [show] [--mode auto|off] [--default-scope S|none] "
                    + "[--allow-scopes a,b*] [--tools go,npm,…|all] [--share-l0 on|off] "
                    + "[--go-proxy URL|off] [--npm-registry URL|off] [--max-bytes SIZE|off] "
                    + "[--max-age-days N|off] [--min-free-bytes SIZE|off] "
                    + "[--default-trust trusted|untrusted] [--proxy-untrusted on|off] "
                    + "[--docker-socket trusted|any] [--default-limits job|none] [--privileged off|host|trusted] "
                    + "[--image-names shared|family] [--prune-anonymous-volumes off|on|DURATION] "
                    + "[--ephemeral-service-tmpfs off|on|SIZE] "
                    + "[--sealed-go-mode off|std|modules] [--sealed-go-add REPO@sha256:…] [--sealed-go-rm REPO@sha256:…] "
                    + "[--go-trimpath on|off] [--pnpm-legacy-env on|off] [--register-buildx on|off] "
                    + "[--unit-cap 50%|SIZE|off] [--low-water 90%] [--target-free SIZE|auto] "
                    + "[--live-trim on|off] [--live-trim-idle 24h] [--cap-idle 6h] [--janitor-interval 5m] [--janitor-budget 2m] "
                    + "[--protect-scopes a,b*|none] [--scope-cap S=SIZE] [--scope-priority S=N] "
                    + "[--tool-cap KIND=SIZE] [--tool-live-trim KIND=off] (each also takes default)")
        }
        let parsed = try parseArgs(
            Array(args.dropFirst()), boolFlags: [], valueFlags: policyValueFlags, commandName: "machine cache policy")
        guard parsed.positionals.isEmpty || parsed.positionals == ["show"] else {
            throw UsageError(message: "machine cache policy: unexpected \(parsed.positionals.joined(separator: " "))")
        }
        let layout = client.layout
        let editing = policyValueFlags.contains { parsed.value($0) != nil }
        guard editing else {
            let config = try HVFMachineConfig.load(from: layout.config)
            showPolicy(config.effectiveCachePolicy, layout: layout, json: json, applied: nil)
            return
        }
        guard parsed.positionals.isEmpty else {
            throw UsageError(message: "machine cache policy: `show` takes no flags")
        }
        if layout.installInProgress { throw layout.installInProgressError() }
        // A live supervisor (booting or running) launched its VMM with the
        // old policy: its guest's copy is replaced first, and put back if
        // machine.json cannot be saved, so the two never disagree. Otherwise
        // the next launch renders machine.json.
        let alive = client.status().supervisorAlive
        let (before, policy) = try HVFMachineConfig.withConfigLock(layout) {
            var config = try HVFMachineConfig.load(from: layout.config)
            let before = config.effectiveCachePolicy
            let policy = try applyPolicyFlags(parsed, to: before)
            config.cache = policy
            try config.validate()
            try FileManager.default.createDirectory(at: layout.root, withIntermediateDirectories: true)
            if alive { try HVFMachineCachePolicy.write(policy, layout: layout) }
            do {
                try config.save(to: layout.config)
            } catch {
                if alive { try? HVFMachineCachePolicy.write(before, layout: layout) }
                throw error
            }
            return (before, policy)
        }
        let (warnings, notes) = HVFMachineCachePolicy.changeNotices(from: before, to: policy)
        for warning in warnings { FileHandle.standardError.write(Data("warning: \(warning)\n".utf8)) }
        if !json { for note in notes { print("note: \(note)") } }
        showPolicy(policy, layout: layout, json: json, applied: alive, warnings: warnings)
    }

    /// The policy with the flags in `parsed` applied and validated.
    static func applyPolicyFlags(_ parsed: ParsedArgs, to original: HVFMachineCachePolicy) throws
        -> HVFMachineCachePolicy
    {
        var policy = original
        func list(_ raw: String) -> [String] {
            raw.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
        }
        func toggle(_ flag: String) throws -> Bool? {
            guard let raw = parsed.value(flag) else { return nil }
            switch raw.lowercased() {
            case "on", "true", "yes", "1": return true
            case "off", "false", "no", "0": return false
            default: throw UsageError(message: "machine cache policy: \(flag) wants on or off, got '\(raw)'")
            }
        }
        if let raw = parsed.value("--mode") {
            guard let mode = HVFMachineCachePolicy.Mode(rawValue: raw.lowercased()) else {
                throw UsageError(message: "machine cache policy: --mode wants auto or off, got '\(raw)'")
            }
            policy.mode = mode
        }
        if let raw = parsed.value("--allow-scopes") {
            let scopes = list(raw)
            for scope in scopes where !HVFMachineCachePolicy.isValidScopePattern(scope) {
                throw UsageError(
                    message: "machine cache policy: --allow-scopes entry '\(scope)' must be '*', a scope name "
                        + "(^[a-z0-9][a-z0-9_-]{0,62}$) or a scope-name prefix ending in '*'")
            }
            policy.allowedScopes = scopes
        }
        if let raw = parsed.value("--default-scope") {
            let scope = raw == "none" ? "" : raw
            guard scope.isEmpty || HVFMachineCachePolicy.isValidScope(scope) else {
                throw UsageError(
                    message: "machine cache policy: --default-scope '\(raw)' must match ^[a-z0-9][a-z0-9_-]{0,62}$ "
                        + "(or be `none`: caches only for containers that name a scope)")
            }
            policy.defaultScope = scope
        }
        if let raw = parsed.value("--tools") {
            let names = raw.lowercased() == "all" ? HVFMachineCachePolicy.toolKinds : list(raw)
            do {
                policy.tools = try HVFMachineCachePolicy.normalizedTools(names)
            } catch {
                throw UsageError(message: "machine cache policy: \(withoutCode(errorMessage(error)))")
            }
        }
        if let value = try toggle("--go-trimpath") { policy.goTrimpath = value }
        if let value = try toggle("--pnpm-legacy-env") { policy.pnpmLegacyEnv = value }
        if let value = try toggle("--register-buildx") { policy.buildkit.registerBuildx = value }
        if let value = try toggle("--share-l0") { policy.sharedL0 = value }
        if let raw = parsed.value("--default-trust") {
            guard let trust = HVFMachineCachePolicy.Trust(rawValue: raw.lowercased()) else {
                throw UsageError(
                    message: "machine cache policy: --default-trust wants trusted or untrusted, got '\(raw)'")
            }
            policy.defaultTrust = trust
        }
        if let value = try toggle("--proxy-untrusted") { policy.proxyUntrusted = value }
        if let raw = parsed.value("--docker-socket") {
            guard let socket = HVFMachineCachePolicy.DockerSocket(rawValue: raw.lowercased()) else {
                throw UsageError(
                    message: "machine cache policy: --docker-socket wants trusted or any, got '\(raw)'")
            }
            policy.dockerSocket = socket
        }
        if let raw = parsed.value("--default-limits") {
            guard let limits = HVFMachineCachePolicy.DefaultLimits(rawValue: raw.lowercased()) else {
                throw UsageError(
                    message: "machine cache policy: --default-limits wants job or none, got '\(raw)'")
            }
            policy.defaultLimits = limits
        }
        if let raw = parsed.value("--privileged") {
            guard let privileged = HVFMachineCachePolicy.PrivilegedContainers(rawValue: raw.lowercased()) else {
                throw UsageError(
                    message: "machine cache policy: --privileged wants off, host or trusted, got '\(raw)'")
            }
            policy.privilegedContainers = privileged
        }
        if let raw = parsed.value("--image-names") {
            guard let names = HVFMachineCachePolicy.ImageNames(rawValue: raw.lowercased()) else {
                throw UsageError(
                    message: "machine cache policy: --image-names wants shared or family, got '\(raw)'")
            }
            policy.imageNames = names
        }
        if let raw = parsed.value("--prune-anonymous-volumes") {
            policy.pruneAnonymousVolumesAfterSeconds = try pruneAnonymousVolumesSeconds(raw)
        }
        if let raw = parsed.value("--ephemeral-service-tmpfs") {
            policy.ephemeralServiceTmpfsBytes = try ephemeralServiceTmpfsBytes(raw)
        }
        if let raw = parsed.value("--sealed-go-mode") {
            guard
                let mode = HVFMachineCachePolicy.SealedGo.Mode(
                    rawValue: raw.trimmingCharacters(in: .whitespaces).lowercased())
            else {
                throw UsageError(
                    message: "machine cache policy: --sealed-go-mode wants off, std or modules, got '\(raw)'")
            }
            var sealed = policy.sealedGo ?? HVFMachineCachePolicy.SealedGo()
            sealed.mode = mode
            policy.sealedGo = sealed
        }
        if let raw = parsed.value("--sealed-go-add") {
            let refs = list(raw)
            guard !refs.isEmpty else {
                throw UsageError(message: "machine cache policy: --sealed-go-add wants repository@sha256:…")
            }
            var sealed = policy.sealedGo ?? HVFMachineCachePolicy.SealedGo()
            var seen = Set(sealed.toolchains.compactMap(HVFMachineCachePolicy.SealedGo.canonicalDigestReference))
            for ref in refs {
                guard let canonical = HVFMachineCachePolicy.SealedGo.canonicalDigestReference(ref) else {
                    throw UsageError(
                        message: "machine cache policy: --sealed-go-add '\(ref)' must be a digest reference "
                            + "(repository@sha256:<64 hex>)")
                }
                if seen.insert(canonical).inserted {
                    sealed.toolchains.append(canonical)
                }
            }
            if sealed.mode == .off { sealed.mode = .modules }
            policy.sealedGo = sealed
        }
        if let raw = parsed.value("--sealed-go-rm") {
            let refs = list(raw)
            guard !refs.isEmpty else {
                throw UsageError(message: "machine cache policy: --sealed-go-rm wants repository@sha256:…")
            }
            var sealed = policy.sealedGo ?? HVFMachineCachePolicy.SealedGo()
            var removeCanonical = Set<String>()
            for ref in refs {
                if let canonical = HVFMachineCachePolicy.SealedGo.canonicalDigestReference(ref) {
                    removeCanonical.insert(canonical)
                } else {
                    removeCanonical.insert(ref)
                }
            }
            sealed.toolchains.removeAll { existing in
                removeCanonical.contains(existing)
                    || HVFMachineCachePolicy.SealedGo.canonicalDigestReference(existing).map {
                        removeCanonical.contains($0)
                    } == true
            }
            if sealed.toolchains.isEmpty { sealed.mode = .off }
            policy.sealedGo = sealed
        }
        if let raw = parsed.value("--go-proxy") {
            let trimmed = raw.trimmingCharacters(in: .whitespaces)
            policy.goProxy = ["off", "none", ""].contains(trimmed.lowercased()) ? nil : trimmed
        }
        if let raw = parsed.value("--npm-registry") {
            let trimmed = raw.trimmingCharacters(in: .whitespaces)
            policy.npmRegistry = ["off", "none", ""].contains(trimmed.lowercased()) ? nil : trimmed
        }
        if let raw = parsed.value("--max-bytes") {
            let trimmed = raw.trimmingCharacters(in: .whitespaces)
            if ["off", "none", "0", ""].contains(trimmed.lowercased()) {
                policy.maxBytes = nil
            } else {
                policy.maxBytes = try parseCacheSizeBytes(trimmed, flag: "--max-bytes")
            }
        }
        if let raw = parsed.value("--min-free-bytes") {
            let trimmed = raw.trimmingCharacters(in: .whitespaces)
            if ["off", "none", "0", ""].contains(trimmed.lowercased()) {
                policy.minFreeBytes = nil
            } else {
                policy.minFreeBytes = try parseCacheSizeBytes(trimmed, flag: "--min-free-bytes")
            }
        }
        if let raw = parsed.value("--max-age-days") {
            let trimmed = raw.trimmingCharacters(in: .whitespaces)
            if ["off", "none", "0", ""].contains(trimmed.lowercased()) {
                policy.maxAgeDays = nil
            } else {
                guard let days = Int(trimmed), days > 0 else {
                    throw UsageError(
                        message: "machine cache policy: --max-age-days wants a positive integer or off, got '\(raw)'")
                }
                policy.maxAgeDays = days
            }
        }
        try applyEvictionFlags(parsed, to: &policy)
        do {
            try policy.validate()
        } catch {
            throw UsageError(message: "machine cache policy: \(withoutCode(errorMessage(error)))")
        }
        return policy
    }

    /// `--prune-anonymous-volumes`: nil for off, an hour for on, else a
    /// duration (`30m`, `6h`, `7d`, or seconds) from 5 minutes to 365 days.
    static func pruneAnonymousVolumesSeconds(_ raw: String) throws -> Int? {
        let flag = "--prune-anonymous-volumes"
        let trimmed = raw.trimmingCharacters(in: .whitespaces).lowercased()
        switch trimmed {
        case "off", "none", "0", "false", "no": return nil
        case "on", "true", "yes": return HVFMachineCachePolicy.defaultPruneAnonymousVolumesAfterSeconds
        default: break
        }
        let seconds: Int64
        do {
            seconds = try CacheCommands.parseDurationSeconds(trimmed, flag: flag)
        } catch {
            throw UsageError(
                message: "machine cache policy: \(flag) wants off, on (1h) or a duration such as 30m, 6h or 7d, "
                    + "got '\(raw)'")
        }
        let range = HVFMachineCachePolicy.pruneAnonymousVolumesRange
        guard seconds >= Int64(range.lowerBound), seconds <= Int64(range.upperBound) else {
            throw UsageError(
                message: "machine cache policy: \(flag) '\(raw)' is outside 5m to 365d (the engine looks every 5 "
                    + "minutes)")
        }
        return Int(seconds)
    }

    /// `--ephemeral-service-tmpfs`: nil for off, 4 GiB for on, else a byte
    /// size (`512m`, `8g`) from 256 MiB to 32 GiB.
    static func ephemeralServiceTmpfsBytes(_ raw: String) throws -> UInt64? {
        let flag = "--ephemeral-service-tmpfs"
        let trimmed = raw.trimmingCharacters(in: .whitespaces).lowercased()
        switch trimmed {
        case "off", "none", "0", "false", "no": return nil
        case "on", "true", "yes": return HVFMachineCachePolicy.defaultEphemeralServiceTmpfsBytes
        default: break
        }
        let bytes = try parseCacheSizeBytes(trimmed, flag: flag)
        let range = HVFMachineCachePolicy.ephemeralServiceTmpfsRange
        guard range.contains(bytes) else {
            throw UsageError(
                message: "machine cache policy: \(flag) '\(raw)' is outside 256m to 32g")
        }
        return bytes
    }

    /// Parses human byte sizes like "20g", "512m", "1024k", or raw byte count.
    static func parseCacheSizeBytes(_ raw: String, flag: String) throws -> UInt64 {
        let lower = raw.trimmingCharacters(in: .whitespaces).lowercased()
        let scale: UInt64
        let numPart: Substring
        if lower.hasSuffix("gib") {
            scale = 1 << 30
            numPart = lower.dropLast(3)
        } else if lower.hasSuffix("gb") {
            scale = 1 << 30
            numPart = lower.dropLast(2)
        } else if lower.hasSuffix("g") {
            scale = 1 << 30
            numPart = lower.dropLast(1)
        } else if lower.hasSuffix("mib") {
            scale = 1 << 20
            numPart = lower.dropLast(3)
        } else if lower.hasSuffix("mb") {
            scale = 1 << 20
            numPart = lower.dropLast(2)
        } else if lower.hasSuffix("m") {
            scale = 1 << 20
            numPart = lower.dropLast(1)
        } else if lower.hasSuffix("kib") {
            scale = 1 << 10
            numPart = lower.dropLast(3)
        } else if lower.hasSuffix("kb") {
            scale = 1 << 10
            numPart = lower.dropLast(2)
        } else if lower.hasSuffix("k") {
            scale = 1 << 10
            numPart = lower.dropLast(1)
        } else if lower.hasSuffix("b") {
            scale = 1
            numPart = lower.dropLast(1)
        } else {
            scale = 1
            numPart = lower[...]
        }
        guard let count = UInt64(numPart), count > 0 else {
            throw UsageError(message: "\(flag) wants a size such as 20g, 512m, or bytes, got '\(raw)'")
        }
        let (bytes, overflow) = count.multipliedReportingOverflow(by: scale)
        guard !overflow else { throw UsageError(message: "\(flag) '\(raw)' is too large") }
        return bytes
    }

    /// "invalidArgument: hvf cache policy: …" → "hvf cache policy: …".
    static func withoutCode(_ message: String) -> String {
        guard let colon = message.firstIndex(of: ":"),
            message[..<colon].allSatisfy({ $0.isLetter }), message[message.index(after: colon)...].hasPrefix(" ")
        else { return message }
        return String(message[message.index(colon, offsetBy: 2)...])
    }

    struct PolicyReport: Encodable {
        var policy: HVFMachineCachePolicy
        var file: String
        /// nil for `show`; true when the running machine's file was replaced.
        var applied: Bool?
        /// What the running machine's guest applies of `imageNames`; nil while
        /// no machine runs (`HVFMachineCachePolicy.appliedImageNames`).
        var imageNamesApplied: HVFMachineCachePolicy.ImageNames?
        /// What the change exposes (`HVFMachineCachePolicy.changeNotices`) and
        /// what machine.json says that was read otherwise (`loadWarnings`);
        /// nil when nothing.
        var warnings: [String]?
        /// Every eviction knob in force, whether it is the default or set in
        /// machine.json, and the flag that sets it.
        var evictionSettings: [HVFMachineCachePolicy.EvictionSetting]?
    }

    static func showPolicy(
        _ policy: HVFMachineCachePolicy, layout: HVFMachineLayout, json: Bool, applied: Bool?, warnings: [String] = []
    ) {
        let imageNamesApplied = HVFMachineCachePolicy.appliedImageNames(layout: layout)
        var warnings = warnings
        for warning in policy.loadWarnings {
            warnings.append(warning)
            FileHandle.standardError.write(Data("warning: \(warning)\n".utf8))
        }
        if let imageNamesApplied, imageNamesApplied != policy.effectiveImageNames {
            let warning =
                "the running engine applies image names \(imageNamesApplied.rawValue), not "
                + "\(policy.effectiveImageNames.rawValue) as machine.json says: its copy of the policy was not "
                + "rendered again; any `micropod machine cache policy` change (such as --image-names "
                + "\(policy.effectiveImageNames.rawValue)) renders it"
            warnings.append(warning)
            FileHandle.standardError.write(Data("warning: \(warning)\n".utf8))
        }
        if json {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
            let report = PolicyReport(
                policy: policy, file: layout.cachePolicyFile.path, applied: applied,
                imageNamesApplied: imageNamesApplied, warnings: warnings.isEmpty ? nil : warnings,
                evictionSettings: policy.evictionSettings)
            if let data = try? encoder.encode(report) { print(String(decoding: data, as: UTF8.self)) }
            return
        }
        let kinds = (try? HVFMachineCachePolicy.normalizedTools(policy.tools)) ?? policy.tools
        func onOff(_ value: Bool) -> String { value ? "on" : "off" }
        print("mode:            \(policy.mode.rawValue)")
        print(
            "default scope:   \(policy.defaultScope.isEmpty ? "none (only containers naming a scope)" : policy.defaultScope)"
        )
        print(
            "allowed scopes:  \(policy.allowedScopes.isEmpty ? "none" : policy.allowedScopes.joined(separator: ", "))")
        print("tools:           \(kinds.joined(separator: ", "))")
        print("go -trimpath:    \(onOff(policy.goTrimpath))")
        print("pnpm legacy env: \(onOff(policy.pnpmLegacyEnv)) (npm_config_store_dir for pnpm 9 and 10)")
        print(
            "shared L0 tier:  \(onOff(policy.sharedL0)) "
                + "(\(HVFMachineCachePolicy.globalKinds.joined(separator: ", ")) shared in scope 'global'; "
                + "every other store stays per scope)")
        print(
            "default trust:   \(policy.effectiveDefaultTrust.rawValue)"
                + (policy.defaultTrust == nil ? " (not set)" : "")
                + " (containers naming no io.micropod.cache.trust)")
        print("proxy untrusted: \(onOff(policy.proxyUntrusted)) (goProxy/npmRegistry for untrusted containers)")
        print(
            "docker socket:   \(policy.effectiveDockerSocket.rawValue)"
                + (policy.dockerSocket == nil ? " (not set)" : "")
                + (policy.effectiveDockerSocket == .any
                    ? " (a container of any tier that binds /var/run/docker.sock gets its own family-scoped socket)"
                    : " (only a trusted container that binds /var/run/docker.sock gets a socket)"))
        print(
            "default limits:  \(policy.effectiveDefaultLimits.rawValue)"
                + (policy.defaultLimits == nil ? " (not set)" : "")
                + (policy.effectiveDefaultLimits == .none
                    ? " (a container naming no limit gets no CPU quota, the machine's memory and 65536 processes)"
                    : " (a container naming no limit gets 1 CPU, 1 GiB and 512 processes)"))
        print(privilegedLine(policy))
        print(imageNamesLine(policy))
        print(pruneAnonymousVolumesLine(policy))
        print(ephemeralServiceTmpfsLine(policy))
        print(sealedGoLine(policy))
        if let gp = policy.goProxy { print("go proxy (L0):   \(gp)") }
        if let nr = policy.npmRegistry { print("npm proxy (L0):  \(nr)") }
        for line in evictionLines(policy) { print(line) }
        print("register buildx: \(onOff(policy.buildkit.registerBuildx))")
        if !policy.extra.isEmpty { print("other keys:      \(policy.extra.keys.sorted().joined(separator: ", "))") }
        switch applied {
        case true?: print("applied (\(layout.cachePolicyFile.path)): the running engine reads it within seconds")
        case false?: print("applies at next start (the machine is not running)")
        case nil: break
        }
    }

    /// The `image names:` line of `machine cache policy`.
    static func imageNamesLine(_ policy: HVFMachineCachePolicy) -> String {
        let meaning =
            switch policy.effectiveImageNames {
            case .shared:
                "one set of names: a job's tag, build, load or pull writes the names every job and this Mac's "
                    + "owner run by"
            case .family:
                "a job family's tag, build, load and pull write names of its own, never the machine's"
            }
        return "image names:     \(policy.effectiveImageNames.rawValue)"
            + (policy.imageNames == nil ? " (not set)" : "") + " (\(meaning))"
    }

    /// The `anon volumes:` line of `machine cache policy`.
    static func pruneAnonymousVolumesLine(_ policy: HVFMachineCachePolicy) -> String {
        guard let seconds = policy.pruneAnonymousVolumesAfterSeconds else {
            return "anon volumes:    kept (not set) (an anonymous volume no container references stays until "
                + "docker volume prune, as on Docker)"
        }
        return "anon volumes:    removed after \(HVFAnonymousVolumes.duration(seconds)) unreferenced (an anonymous "
            + "volume no container has referenced for \(HVFAnonymousVolumes.duration(seconds)) is removed; named "
            + "volumes never are)"
    }

    /// The `service tmpfs:` line of `machine cache policy`.
    static func ephemeralServiceTmpfsLine(_ policy: HVFMachineCachePolicy) -> String {
        guard let bytes = policy.ephemeralServiceTmpfsBytes else {
            return "service tmpfs:   off (not set) (ephemeral database/broker anonymous volumes stay on ext4)"
        }
        let formatted = HVFMachineCachePolicy.formatByteCap(bytes)
        return "service tmpfs:   on (pool up to \(formatted); ephemeral postgres/redis/valkey/mongo/rabbitmq/"
            + "clickhouse anonymous volumes run in tmpfs with ext4 fallback)"
    }

    /// The `sealed Go:` line of `machine cache policy`.
    static func sealedGoLine(_ policy: HVFMachineCachePolicy) -> String {
        guard let sealed = policy.sealedGo, sealed.mode != .off || !sealed.toolchains.isEmpty else {
            return "sealed Go:       off (pin a golang@sha256:… digest with --sealed-go-add to share stdlib/modules)"
        }
        let count = sealed.toolchains.count
        let suffix = count == 1 ? "1 pinned toolchain" : "\(count) pinned toolchains"
        return "sealed Go:       \(sealed.mode.rawValue) (\(suffix))"
    }

    /// The `privileged:` line of `machine cache policy`.
    static func privilegedLine(_ policy: HVFMachineCachePolicy) -> String {
        let kernel = "; a privileged container is root on the machine's kernel, which every job shares"
        let meaning: String
        switch policy.effectivePrivilegedContainers {
        case .off:
            meaning = "privileged containers are refused on every socket"
        case .host:
            meaning =
                "privileged containers (kind, docker-in-docker) may be created only on the machine's own "
                + "Docker socket\(kernel)"
        case .trusted:
            meaning =
                "privileged containers (kind, docker-in-docker) may be created on the machine's own Docker "
                + "socket and by trusted jobs on theirs\(kernel)"
        }
        return "privileged:      \(policy.effectivePrivilegedContainers.rawValue)"
            + (policy.privilegedContainers == nil ? " (not set)" : "") + " (\(meaning))"
    }

    // MARK: builder

    static func builder(_ args: [String], layout: HVFMachineLayout, environment: [String: String], json: Bool) throws {
        let sub = args.first ?? "status"
        _ = try parseArgs(Array(args.dropFirst()), boolFlags: [], valueFlags: [], commandName: "machine builder \(sub)")
        let setup = try HVFBuilderSetup(layout: layout, environment: environment)
        switch sub {
        case "install":
            for line in try setup.install() { print(line) }
            print("build with `\(HVFBuilderSetup.buildCommand) …`")
        case "status":
            let status = try setup.status()
            if json {
                let encoder = JSONEncoder()
                encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
                print(String(decoding: try encoder.encode(status), as: UTF8.self))
                return
            }
            func describe(_ piece: HVFBuilderSetup.Piece, _ target: String?) -> String {
                switch piece {
                case .ok: return "ok (\(target ?? "?"))"
                case .absent: return "absent"
                case .mismatch: return "not this machine's (\(target ?? "?"))"
                }
            }
            print("context '\(HVFBuilderSetup.contextName)': \(describe(status.context, status.contextHost))")
            print("builder '\(HVFBuilderSetup.builderName)': \(describe(status.builder, status.builderEndpoint))")
            print("default of the context: \(status.contextDefault ? "yes" : "no")")
            print(status.installed ? "installed" : "not installed (`micropod machine builder install`)")
        case "rm", "remove", "uninstall":
            for line in try setup.remove() { print(line) }
        default:
            throw UsageError(message: "machine builder install|status|rm")
        }
    }

    // MARK: logs

    static func parseLogs(_ args: [String]) throws -> ParsedArgs {
        try parseArgs(
            args, boolFlags: ["--follow", "--supervisor"], valueFlags: ["--tail"],
            aliases: ["-f": "--follow", "-n": "--tail"], commandName: "machine logs")
    }

    /// `--tail N`: a non-negative line count (default 100).
    static func tailLines(_ parsed: ParsedArgs) throws -> Int {
        guard let raw = parsed.value("--tail") else { return 100 }
        guard let lines = Int(raw), lines >= 0 else {
            throw UsageError(message: "machine logs: --tail wants a non-negative integer, got '\(raw)'")
        }
        return lines
    }

    static func logs(_ args: [String], layout: HVFMachineLayout) async throws {
        let parsed = try parseLogs(args)
        let url = parsed.has("--supervisor") ? layout.supervisorLog : layout.consoleLog
        let lines = try tailLines(parsed)
        var offset: UInt64 = 0
        var inode: UInt64 = 0
        if let handle = try? FileHandle(forReadingFrom: url) {
            defer { try? handle.close() }
            let end = try handle.seekToEnd()
            let window: UInt64 = 1 << 20
            try handle.seek(toOffset: end > window ? end - window : 0)
            let text = String(decoding: try handle.readToEnd() ?? Data(), as: UTF8.self)
            for line in text.split(separator: "\n", omittingEmptySubsequences: false).dropLast().suffix(lines) {
                print(line)
            }
            offset = end
            inode = fileID(url) ?? 0
        } else if !parsed.has("--follow") {
            throw MicropodError.message("notFound: no log at \(url.path) yet")
        }
        guard parsed.has("--follow") else { return }
        while true {
            try await Task.sleep(for: .milliseconds(250))
            guard let current = fileID(url) else { continue }
            if current != inode {  // rotated: read the new file from its start
                inode = current
                offset = 0
            }
            guard let handle = try? FileHandle(forReadingFrom: url) else { continue }
            defer { try? handle.close() }
            let end = try handle.seekToEnd()
            if end < offset { offset = 0 }
            guard end > offset else { continue }
            try handle.seek(toOffset: offset)
            if let data = try handle.read(upToCount: Int(end - offset)) {
                FileHandle.standardOutput.write(data)
                offset += UInt64(data.count)
            }
        }
    }

    private static func fileID(_ url: URL) -> UInt64? {
        var info = stat()
        guard stat(url.path, &info) == 0 else { return nil }
        return UInt64(info.st_ino)
    }

    // MARK: autostart

    /// `autostart`, with a refusal printed without its code prefix
    /// (`error: deferred: …`, not `error: failedPrecondition: deferred: …`).
    static func autostartReportingPlainly(
        _ args: [String], agent: HVFMachineAutostartAgent, client: HVFMachineClient, environment: [String: String],
        json: Bool
    ) async throws -> Int32 {
        do {
            return try await autostart(args, agent: agent, client: client, environment: environment, json: json)
        } catch let error as UsageError {
            throw error
        } catch {
            FileHandle.standardError.write(Data("error: \(withoutCode(errorMessage(error)))\n".utf8))
            return ExitCode.failure
        }
    }

    static let autostartUsage = "machine autostart on [--no-load] [--program <path>] [--force] | off [--force] | status"

    /// `machine autostart on|off|status`.
    static func autostart(
        _ args: [String], agent: HVFMachineAutostartAgent, client: HVFMachineClient, environment: [String: String],
        json: Bool, current: URL = CLIInstall.currentExecutable(), handover: Duration = .seconds(10)
    ) async throws -> Int32 {
        let sub = args.first ?? "status"
        let rest = Array(args.dropFirst())
        switch sub {
        case "on", "enable":
            let parsed = try parseArgs(
                rest, boolFlags: ["--no-load", "--force"], valueFlags: ["--program"],
                commandName: "machine autostart on")
            guard parsed.positionals.isEmpty else { throw UsageError(message: autostartUsage) }
            let program = HVFMachineAutostartAgent.resolveProgram(
                explicit: parsed.value("--program"), environment: environment, current: current)
            let load = !parsed.has("--no-load")
            let lines = try await agent.enable(load: load, program: program, force: parsed.has("--force"))
            var started: Bool?
            if load {
                // RunAtLoad: launchd's supervisor takes its lock within moments.
                let deadline = ContinuousClock.now + handover
                started = false
                while ContinuousClock.now < deadline {
                    if client.status().supervisorAlive {
                        started = true
                        break
                    }
                    try await Task.sleep(for: .milliseconds(50))
                }
            }
            try printAutostart(lines, status: await agent.status(), json: json)
            if started == false {
                FileHandle.standardError.write(
                    Data(
                        ("warning: launchd loaded \(agent.label) but no supervisor took the machine within "
                            + "\(handover); see \(client.layout.supervisorLog.path)\n").utf8))
            } else if started == true, !json {
                print("machine: starting under launchd (`micropod machine status`)")
            }
        case "off", "disable":
            let parsed = try parseArgs(
                rest, boolFlags: ["--force"], valueFlags: [], commandName: "machine autostart off")
            guard parsed.positionals.isEmpty else { throw UsageError(message: autostartUsage) }
            let lines = try await agent.disable(force: parsed.has("--force"))
            try printAutostart(lines, status: await agent.status(), json: json)
        case "status":
            let parsed = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine autostart status")
            guard parsed.positionals.isEmpty else { throw UsageError(message: autostartUsage) }
            try printAutostart([], status: await agent.status(), json: json)
        default:
            throw UsageError(message: autostartUsage)
        }
        return ExitCode.ok
    }

    struct AutostartReport: Encodable {
        var actions: [String]
        var autostart: HVFMachineAutostartAgent.Status
    }

    static func printAutostart(_ lines: [String], status: HVFMachineAutostartAgent.Status, json: Bool) throws {
        if json {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
            print(
                String(decoding: try encoder.encode(AutostartReport(actions: lines, autostart: status)), as: UTF8.self))
            return
        }
        // `on` and `off` say what they did; `status` (no actions) says what is.
        guard !lines.isEmpty else {
            print("autostart: \(status.summary)")
            return
        }
        for line in lines { print(line) }
        if let problem = status.problem { FileHandle.standardError.write(Data("warning: \(problem)\n".utf8)) }
    }

    // MARK: serve

    /// `machine serve`: the supervisor in this process until SIGTERM. With
    /// `linkSocket` (the autostart LaunchAgent passes it), the canonical
    /// Docker socket is linked once the machine is ready, under the rules
    /// `machine start` follows (`HVFMachineClient.autoLinkCanonicalDockerSocket`).
    static func serve(layout: HVFMachineLayout, environment: [String: String], linkSocket: Bool = false) async throws
        -> Int32
    {
        let linker =
            linkSocket
            ? Task { await linkWhenReady(HVFMachineClient(layout: layout, environment: environment)) } : nil
        defer { linker?.cancel() }
        switch try await HVFMachineSupervisor.serve(layout: layout, environment: environment) {
        case .stopped:
            return ExitCode.ok
        case .failed(let reason):
            FileHandle.standardError.write(Data("error: hvf machine failed: \(reason)\n".utf8))
            return ExitCode.failure
        case .alreadyRunning(let pid):
            FileHandle.standardError.write(
                Data("hvf machine supervisor already running\(pid.map { " (pid \($0))" } ?? "")\n".utf8))
            return ExitCode.failure
        }
    }

    /// Waits for the machine this process supervises to serve, then links
    /// the canonical socket once; the outcome goes to the supervisor log.
    static func linkWhenReady(_ client: HVFMachineClient, poll: Duration = .milliseconds(500)) async {
        while !Task.isCancelled {
            if client.isServing, await HVFMachineClient.ping(client.layout.dockerSocket) {
                let line: String
                switch client.autoLinkCanonicalDockerSocket() {
                case .linked(let url): line = "linked \(url.path) -> \(client.layout.dockerSocket.path)"
                case .skipped(let note), .refused(let note): line = note
                }
                HVFMachineSupervisor.stderrLog(line)
                return
            }
            try? await Task.sleep(for: poll)
        }
    }

    // MARK: Standalone Rig Drain

    static func drain(_ args: [String], client: HVFMachineClient, json: Bool) async throws {
        let sub = args.first ?? "status"
        let rest = args.isEmpty ? [] : Array(args.dropFirst())
        let status: HVFMachineDrainStatus
        switch sub {
        case "status":
            _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine drain status")
            status = await HVFMachineDrain.status(layout: client.layout, client: client)
        case "start", "drain":
            let parsed = try parseArgs(
                rest, boolFlags: ["--stop-containers"], valueFlags: ["--reason", "--operation", "--timeout", "--ttl"],
                commandName: "machine drain start")
            let timeout = parsed.intValue("--timeout", default: 0)
            let ttl = parsed.intValue("--ttl", default: 0)
            status = try await HVFMachineDrain.drain(
                layout: client.layout,
                reason: parsed.value("--reason"),
                operationID: parsed.value("--operation"),
                timeout: timeout > 0 ? .seconds(timeout) : .zero,
                stopContainers: parsed.has("--stop-containers"),
                ttl: ttl > 0 ? .seconds(ttl) : .zero,
                client: client)
        case "release", "clear", "off":
            _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "machine drain release")
            status = try await HVFMachineDrain.release(layout: client.layout, client: client)
        default:
            throw UsageError(message: "unknown machine drain action '\(sub)' (want status, start, or release)")
        }
        if json {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
            encoder.dateEncodingStrategy = .iso8601
            print(String(decoding: try encoder.encode(status), as: UTF8.self))
        } else {
            print(status.summary)
        }
    }
}
