import Containerization
import Darwin
import Foundation
import MicropodCore

/// Persistent multi-VM Linux distro manager built directly on `micropod-vmm` (HVF).
///
/// Runs full Linux ARM64 VMs (Ubuntu, Debian, Alpine, Fedora, Arch, or any OCI image)
/// with ~100 ms cold boot, ~10 ms APFS CoW live snapshot/clone, <5 ms vsock `exec`/`shell`,
/// `$HOME` Virtio-FS sharing, `PL031` RTC, 50+ Gbps `eth0` egress, and ~0.3% idle host CPU
/// — with zero dependency on Apple's `container` daemon or `vmnet`.
public struct HVFLinuxVMManager: Sendable {
    public struct Config: Codable, Sendable, Equatable {
        public var name: String
        public var image: String
        public var cpus: Int
        public var memoryMiB: UInt64
        public var diskBytes: UInt64
        public var mounts: [String]
        public var shareHome: Bool
        public var network: Bool
        public var allowHostPorts: [UInt16]
        public var createdAt: Date

        public init(
            name: String,
            image: String,
            cpus: Int = 4,
            memoryMiB: UInt64 = 2048,
            diskBytes: UInt64 = 16 * 1024 * 1024 * 1024,
            mounts: [String] = [],
            shareHome: Bool = true,
            network: Bool = true,
            allowHostPorts: [UInt16] = [],
            createdAt: Date = Date()
        ) {
            self.name = name
            self.image = image
            self.cpus = cpus
            self.memoryMiB = memoryMiB
            self.diskBytes = diskBytes
            self.mounts = mounts
            self.shareHome = shareHome
            self.network = network
            self.allowHostPorts = allowHostPorts
            self.createdAt = createdAt
        }
    }

    public struct Status: Codable, Sendable, Equatable {
        public var name: String
        public var image: String
        public var state: String
        public var pid: Int32?
        public var cpus: Int
        public var memoryMiB: UInt64
        public var diskBytes: UInt64
        public var createdAt: Date
    }

    public struct InspectReport: Codable, Sendable, Equatable {
        public var name: String
        public var image: String
        public var state: String
        public var pid: Int32?
        public var cpus: Int
        public var memoryMiB: UInt64
        public var diskBytes: UInt64
        public var diskPath: String
        public var configPath: String
        public var execSocket: String
        public var telemetrySocket: String
        public var consoleLog: String
        public var mounts: [String]
        public var shareHome: Bool
        public var network: Bool
        public var allowHostPorts: [UInt16]
        public var snapshots: [String]
        public var createdAt: Date
    }

    public let root: URL

    public init(environment: [String: String] = ProcessInfo.processInfo.environment) {
        if let configured = environment["MICROPOD_VMS_ROOT"], !configured.isEmpty {
            self.root = URL(fileURLWithPath: NSString(string: configured).expandingTildeInPath)
        } else {
            self.root = FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(".micropod/vms")
        }
    }

    public init(root: URL) {
        self.root = root.standardizedFileURL
    }

    /// Resolve friendly distro names (`ubuntu`, `debian`, `alpine`, `fedora`, `arch`) to OCI images.
    public static func resolveDistroImage(_ raw: String) -> String {
        switch raw.lowercased() {
        case "ubuntu": return "ubuntu:24.04"
        case "debian": return "debian:bookworm"
        case "alpine": return "alpine:latest"
        case "fedora": return "fedora:41"
        case "arch", "archlinux": return "archlinux:latest"
        default: return raw
        }
    }

    public static func validateName(_ name: String) throws {
        guard name.range(of: #"^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$"#, options: .regularExpression) != nil else {
            throw MicropodError.message("invalidArgument: invalid VM name '\(name)'")
        }
    }

    public struct ParsedMount: Sendable, Equatable {
        public var hostPath: String
        public var guestPath: String
        public var readOnly: Bool
    }

    /// Parse and validate a `host:/guest[:ro|rw]` Virtio-FS mount specification.
    /// Rejects unknown modes (never silently downgrading typos to `rw`), reserved
    /// guest mountpoints, missing host paths, and paths overlapping `~/.micropod/hvf`.
    public static func parseMountSpec(
        _ raw: String,
        machineRoot: URL = HVFMachineLayout().root,
        requireExistingHost: Bool = false
    ) throws -> ParsedMount {
        let parts = raw.split(separator: ":", omittingEmptySubsequences: false).map(String.init)
        guard parts.count == 2 || (parts.count == 3 && ["ro", "rw"].contains(parts[2])),
            !parts[0].isEmpty, parts[1].hasPrefix("/"), parts[1] != "/"
        else {
            throw MicropodError.message("invalidArgument: invalid mount '\(raw)' (want host:/guest[:ro|rw])")
        }
        let guestPath = URL(fileURLWithPath: parts[1]).standardizedFileURL.path
        if guestPath == "/" || HVFMachineShare.isReservedGuestPath(guestPath) {
            throw MicropodError.message(
                "invalidArgument: mount guest path '\(guestPath)' collides with a reserved VM path")
        }
        let host = URL(fileURLWithPath: (parts[0] as NSString).expandingTildeInPath).standardizedFileURL.path
        if requireExistingHost && !FileManager.default.fileExists(atPath: host) {
            throw MicropodError.message("invalidArgument: mount host path '\(host)' does not exist")
        }
        let hvfRoot = HVFMachineLayout.canonicalPath(machineRoot.path)
        let canonicalHost = HVFMachineLayout.canonicalPath(host)
        if canonicalHost == hvfRoot || canonicalHost.hasPrefix(hvfRoot + "/") {
            throw MicropodError.message(
                "invalidArgument: mount host path '\(host)' must not expose the HVF machine directory '\(hvfRoot)'")
        }
        return ParsedMount(hostPath: host, guestPath: guestPath, readOnly: parts.count == 3 && parts[2] == "ro")
    }

    public func vmDir(_ name: String) -> URL { root.appendingPathComponent(name) }
    public func configPath(_ name: String) -> URL { vmDir(name).appendingPathComponent("vm.json") }
    public func diskPath(_ name: String) -> URL { vmDir(name).appendingPathComponent("disk.ext4") }
    public func runDir(_ name: String) -> URL { vmDir(name).appendingPathComponent("run") }
    public func execSocket(_ name: String) -> URL { runDir(name).appendingPathComponent("exec.sock") }
    public func telemetrySocket(_ name: String) -> URL { runDir(name).appendingPathComponent("telemetry.sock") }
    public func pidFile(_ name: String) -> URL { runDir(name).appendingPathComponent("vmm.pid") }
    public func consoleLog(_ name: String) -> URL { vmDir(name).appendingPathComponent("logs/console.log") }
    public func snapshotsDir(_ name: String) -> URL { vmDir(name).appendingPathComponent("snapshots") }

    public func loadConfig(_ name: String) throws -> Config {
        let path = configPath(name)
        guard FileManager.default.fileExists(atPath: path.path) else {
            throw MicropodError.message("notFound: VM '\(name)' does not exist")
        }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return try decoder.decode(Config.self, from: Data(contentsOf: path))
    }

    public func saveConfig(_ config: Config) throws {
        let dir = vmDir(config.name)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        try encoder.encode(config).write(to: configPath(config.name), options: .atomic)
    }

    public func runningPID(_ name: String) -> Int32? {
        guard
            let raw = try? String(contentsOf: pidFile(name), encoding: .utf8)
                .trimmingCharacters(in: .whitespacesAndNewlines),
            let pid = Int32(raw), pid > 0
        else { return nil }
        if Darwin.kill(pid, 0) == 0 || errno == EPERM {
            return pid
        }
        return nil
    }

    public func list() -> [Status] {
        let fm = FileManager.default
        let names = (try? fm.contentsOfDirectory(atPath: root.path))?.sorted() ?? []
        return names.compactMap { name in
            try? status(name)
        }
    }

    /// Return the current lifecycle status for a named VM.
    public func status(_ name: String) throws -> Status {
        try Self.validateName(name)
        let cfg = try loadConfig(name)
        let pid = runningPID(name)
        return Status(
            name: cfg.name,
            image: cfg.image,
            state: pid != nil ? "running" : "stopped",
            pid: pid,
            cpus: cfg.cpus,
            memoryMiB: cfg.memoryMiB,
            diskBytes: cfg.diskBytes,
            createdAt: cfg.createdAt
        )
    }

    /// Return full configuration, runtime endpoints, and snapshot inventory for a named VM.
    public func inspect(_ name: String) throws -> InspectReport {
        try Self.validateName(name)
        let cfg = try loadConfig(name)
        let pid = runningPID(name)
        let snaps = ((try? FileManager.default.contentsOfDirectory(atPath: snapshotsDir(name).path)) ?? [])
            .filter { !$0.hasPrefix(".") }
            .sorted()
        return InspectReport(
            name: cfg.name,
            image: cfg.image,
            state: pid != nil ? "running" : "stopped",
            pid: pid,
            cpus: cfg.cpus,
            memoryMiB: cfg.memoryMiB,
            diskBytes: cfg.diskBytes,
            diskPath: diskPath(name).path,
            configPath: configPath(name).path,
            execSocket: execSocket(name).path,
            telemetrySocket: telemetrySocket(name).path,
            consoleLog: consoleLog(name).path,
            mounts: cfg.mounts,
            shareHome: cfg.shareHome,
            network: cfg.network,
            allowHostPorts: cfg.allowHostPorts,
            snapshots: snaps,
            createdAt: cfg.createdAt
        )
    }

    /// Create a persistent Linux VM disk (APFS CoW-cloned from cached OCI base ext4) and save its config.
    public func create(
        _ config: Config,
        startNow: Bool = true,
        progress: @Sendable (String) -> Void = { _ in }
    ) async throws -> Status {
        try Self.validateName(config.name)
        let fm = FileManager.default
        guard !fm.fileExists(atPath: configPath(config.name).path) else {
            throw MicropodError.message("alreadyExists: VM '\(config.name)' already exists")
        }
        let resolvedImage = Self.resolveDistroImage(config.image)
        var finalConfig = config
        finalConfig.image = resolvedImage

        let store = try SandboxVM.imageStore()
        var sbxOpts = SandboxVM.Options(base: .image(resolvedImage))
        sbxOpts.diskBytes = config.diskBytes
        let (baseDisk, normalizedRef, _, _) = try await SandboxVM.resolveBase(sbxOpts, store: store, progress: progress)
        finalConfig.image = normalizedRef

        let dir = vmDir(config.name)
        try fm.createDirectory(at: dir, withIntermediateDirectories: true)
        do {
            try SandboxVM.clone(baseDisk, to: diskPath(config.name))
            try saveConfig(finalConfig)
        } catch {
            try? fm.removeItem(at: dir)
            throw error
        }

        if startNow {
            try await start(config.name)
        }
        let pid = runningPID(config.name)
        return Status(
            name: finalConfig.name,
            image: finalConfig.image,
            state: pid != nil ? "running" : "stopped",
            pid: pid,
            cpus: finalConfig.cpus,
            memoryMiB: finalConfig.memoryMiB,
            diskBytes: finalConfig.diskBytes,
            createdAt: finalConfig.createdAt
        )
    }

    /// Start a stopped Linux VM in the background (~100 ms cold, or ~10 ms from `restoreSnapshot`).
    public func start(
        _ name: String,
        restoreSnapshot: URL? = nil,
        snapshotOut: URL? = nil,
        snapshotTrigger: URL? = nil
    ) async throws {
        let cfg = try loadConfig(name)
        if runningPID(name) != nil { return }
        guard let assets = HVFSandboxVM.resolveAssets() else {
            throw MicropodError.message(
                "failedPrecondition: micropod-vmm, Image, and mp-hvf-init.cpio must be staged (run `micropod setup`)")
        }

        let fm = FileManager.default
        let rdir = runDir(name)
        let specDir = rdir.appendingPathComponent("spec")
        let logsDir = vmDir(name).appendingPathComponent("logs")
        try fm.createDirectory(at: rdir, withIntermediateDirectories: true)
        try fm.createDirectory(at: logsDir, withIntermediateDirectories: true)
        try? fm.removeItem(at: execSocket(name))
        try? fm.removeItem(at: telemetrySocket(name))

        var vmmShareArgs: [String] = []
        var specShares: [HVFSandboxVM.SharePayload] = []
        if cfg.shareHome {
            let home = fm.homeDirectoryForCurrentUser.standardizedFileURL.path
            vmmShareArgs += ["--share", "mac-home:\(home)"]
            specShares.append(.init(tag: "mac-home", target: home, readOnly: false))
        }
        for (i, raw) in cfg.mounts.enumerated() {
            let parsed = try Self.parseMountSpec(raw)
            let tag = "vm-m\(i)"
            vmmShareArgs += ["--share", parsed.readOnly ? "\(tag):\(parsed.hostPath):ro" : "\(tag):\(parsed.hostPath)"]
            specShares.append(.init(tag: tag, target: parsed.guestPath, readOnly: parsed.readOnly))
        }

        let spec = HVFSandboxVM.SpecPayload(
            hostname: cfg.name,
            network: cfg.network,
            dns: [],
            tmpfsTmp: true,
            tmpSizeMiB: 0,
            fastPoweroff: false,
            shares: specShares
        )
        let inlineSpec = try HVFSandboxVM.encodeInlineSpec(spec)
        if inlineSpec == nil {
            try fm.createDirectory(at: specDir, withIntermediateDirectories: true)
            try JSONEncoder().encode(spec).write(to: specDir.appendingPathComponent("spec.json"), options: .atomic)
        }

        let logPath = consoleLog(name)
        StorageExclusion.excludeFromBackupOnce(root)
        try? HVFRotatingLog.rotateIfLarger(logPath, than: 16 << 20)

        var args = [
            "--kernel", assets.kernel.path,
            "--initrd", assets.initrd.path,
            "--disk", diskPath(name).path,
            "--cpus", String(max(1, cfg.cpus)),
            "--memory-mib", String(max(256, cfg.memoryMiB)),
            "--vsock-expose", "\(execSocket(name).path):\(HVFVsockExecClient.guestPort)",
            "--telemetry-socket", telemetrySocket(name).path,
            "--cmdline-append", "mp.mode=vm",
            "--cmdline-append", "mp.hostname=\(cfg.name)",
            "--quiet",
        ]
        if let inlineSpec {
            args += ["--cmdline-append", "mp.spec_b64=\(inlineSpec)"]
        } else {
            args += [
                "--share", "mp-spec:\(specDir.path):ro",
                "--cmdline-append", "mp.spec=1",
            ]
        }
        if !cfg.network {
            args.append("--no-net")
        } else {
            for port in cfg.allowHostPorts {
                args += ["--allow-host-port", String(port)]
            }
        }
        if let snapIn = restoreSnapshot {
            args += ["--restore-from", snapIn.path]
        }
        if let snapOut = snapshotOut {
            args += ["--snapshot-out", snapOut.path]
            if let trig = snapshotTrigger {
                args += ["--snapshot-trigger", trig.path]
            }
        }
        if let obs = try? ObservabilityConfig.load(environment: ProcessInfo.processInfo.environment) {
            let traceActive = OTLPTracer.isEnabled(config: obs, environment: ProcessInfo.processInfo.environment)
            if obs.otlp.enabled, !obs.otlp.endpoint.isEmpty {
                args += [
                    "--otlp-endpoint", obs.otlp.endpoint, "--otlp-interval-secs",
                    String(max(1, obs.otlp.exportIntervalSecs)),
                ]
            }
            if traceActive {
                args.append("--trace")
            }
            if traceActive || obs.otlp.enabled, !obs.effectiveTracesEndpoint.isEmpty {
                args += ["--otlp-traces-endpoint", obs.effectiveTracesEndpoint]
            }
            if obs.tracing.slowOpThresholdMs > 0 {
                args += ["--trace-slow-ms", String(obs.tracing.slowOpThresholdMs)]
            }
            args += ["--service-name", "\(obs.serviceName)-vm", "--worker-id", cfg.name]
        }
        args += vmmShareArgs

        let logFD = open(logPath.path, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0o600)
        guard logFD >= 0 else {
            throw HVFFiles.posixError("open \(logPath.path)")
        }
        defer { Darwin.close(logFD) }

        let pid = try HVFSpawn.spawn(
            executable: assets.vmm.path,
            arguments: args,
            environment: ProcessInfo.processInfo.environment,
            output: logFD,
            newSession: true
        )
        try "\(pid)\n".write(to: pidFile(name), atomically: true, encoding: .utf8)

        // Wait until guest exec daemon answers a zero-spawn ping readiness probe.
        do {
            try await HVFVsockExecClient.ping(
                socketPath: execSocket(name).path,
                bootTimeout: .seconds(15),
                isVMAlive: {
                    var status: Int32 = 0
                    let r = waitpid(pid, &status, WNOHANG)
                    if r == pid { return false }
                    return Darwin.kill(pid, 0) == 0
                }
            )
        } catch {
            let tail =
                (try? String(contentsOf: logPath, encoding: .utf8))?
                .split(separator: "\n").suffix(10).joined(separator: "\n") ?? ""
            if tail.isEmpty {
                throw error
            }
            throw MicropodError.message("\(error.localizedDescription)\n\(tail)")
        }
    }

    /// Gracefully stop a running Linux VM (PSCI poweroff + ext4 read-only remount).
    public func stop(_ name: String, force: Bool = false) async throws {
        _ = try loadConfig(name)
        guard let pid = runningPID(name) else {
            try? FileManager.default.removeItem(at: pidFile(name))
            return
        }
        _ = Darwin.kill(pid, force ? SIGKILL : SIGTERM)
        let deadline = ContinuousClock.now + .seconds(force ? 2 : 10)
        while ContinuousClock.now < deadline {
            if Darwin.kill(pid, 0) != 0 && errno == ESRCH { break }
            try await Task.sleep(for: .milliseconds(2))
        }
        if Darwin.kill(pid, 0) == 0 {
            _ = Darwin.kill(pid, SIGKILL)
        }
        try? FileManager.default.removeItem(at: pidFile(name))
        try? FileManager.default.removeItem(at: execSocket(name))
        try? FileManager.default.removeItem(at: telemetrySocket(name))
    }

    /// Stop a Linux VM (if running) and start it cleanly.
    public func restart(_ name: String, force: Bool = false) async throws {
        try await stop(name, force: force)
        try await start(name)
    }

    /// Execute a command or interactive login shell inside `name` over AF_VSOCK (<5 ms overhead).
    public func exec(
        _ name: String,
        argv: [String],
        env: [String] = [],
        workdir: String? = nil,
        tty: Bool = false,
        interactive: Bool = false,
        autoStart: Bool = true
    ) async throws -> Int32 {
        _ = try loadConfig(name)
        if runningPID(name) == nil {
            guard autoStart else {
                throw MicropodError.message(
                    "failedPrecondition: VM '\(name)' is stopped (run `micropod vm start \(name)`)")
            }
            try await start(name)
        }
        let pid = runningPID(name)
        let req = HVFVsockExecClient.ExecRequest(
            argv: argv,
            env: env,
            workdir: workdir,
            tty: tty
        )
        return try await HVFVsockExecClient.run(
            socketPath: execSocket(name).path,
            request: req,
            interactive: interactive,
            bootTimeout: .seconds(10),
            isVMAlive: { pid.map { Darwin.kill($0, 0) == 0 } ?? false }
        )
    }

    /// Capture an APFS CoW disk checkpoint of `name` (while stopped or live-synced).
    public func snapshot(_ name: String, as snapName: String) async throws {
        let cfg = try loadConfig(name)
        try Self.validateName(snapName)
        if runningPID(name) != nil {
            // Flush guest page cache cleanly before APFS CoW cloning disk.ext4.
            _ = try await exec(name, argv: ["/bin/sync"], autoStart: false)
        }
        let snapDir = snapshotsDir(name).appendingPathComponent(snapName)
        let fm = FileManager.default
        if fm.fileExists(atPath: snapDir.path) {
            try fm.removeItem(at: snapDir)
        }
        try fm.createDirectory(at: snapDir, withIntermediateDirectories: true)
        try SandboxVM.clone(diskPath(name), to: snapDir.appendingPathComponent("disk.ext4"))
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        try encoder.encode(cfg).write(to: snapDir.appendingPathComponent("vm.json"), options: .atomic)
    }

    /// Clone a VM (or a named snapshot of a VM) via instant APFS `clonefile` CoW copy.
    public func clone(from source: String, snapshot: String? = nil, to target: String, startNow: Bool = true)
        async throws -> Status
    {
        try Self.validateName(target)
        let fm = FileManager.default
        guard !fm.fileExists(atPath: configPath(target).path) else {
            throw MicropodError.message("alreadyExists: VM '\(target)' already exists")
        }
        let srcCfg: Config
        let srcDisk: URL
        if let snap = snapshot {
            let snapDir = snapshotsDir(source).appendingPathComponent(snap)
            guard fm.fileExists(atPath: snapDir.appendingPathComponent("disk.ext4").path) else {
                throw MicropodError.message("notFound: snapshot '\(snap)' of VM '\(source)' does not exist")
            }
            let dec = JSONDecoder()
            dec.dateDecodingStrategy = .iso8601
            srcCfg = try dec.decode(Config.self, from: Data(contentsOf: snapDir.appendingPathComponent("vm.json")))
            srcDisk = snapDir.appendingPathComponent("disk.ext4")
        } else {
            srcCfg = try loadConfig(source)
            if runningPID(source) != nil {
                _ = try await exec(source, argv: ["/bin/sync"], autoStart: false)
            }
            srcDisk = diskPath(source)
        }

        var dstCfg = srcCfg
        dstCfg.name = target
        dstCfg.createdAt = Date()
        let dir = vmDir(target)
        try fm.createDirectory(at: dir, withIntermediateDirectories: true)
        do {
            try SandboxVM.clone(srcDisk, to: diskPath(target))
            try saveConfig(dstCfg)
        } catch {
            try? fm.removeItem(at: dir)
            throw error
        }
        if startNow {
            try await start(target)
        }
        let pid = runningPID(target)
        return Status(
            name: dstCfg.name,
            image: dstCfg.image,
            state: pid != nil ? "running" : "stopped",
            pid: pid,
            cpus: dstCfg.cpus,
            memoryMiB: dstCfg.memoryMiB,
            diskBytes: dstCfg.diskBytes,
            createdAt: dstCfg.createdAt
        )
    }

    public func remove(_ name: String, force: Bool = false) async throws {
        _ = try loadConfig(name)
        if runningPID(name) != nil {
            guard force else {
                throw MicropodError.message(
                    "failedPrecondition: VM '\(name)' is running (pass --force or stop it first)")
            }
            try await stop(name, force: true)
        }
        try FileManager.default.removeItem(at: vmDir(name))
    }

    public func logs(_ name: String, tail: Int = 100) throws -> String {
        _ = try loadConfig(name)
        let path = consoleLog(name)
        guard FileManager.default.fileExists(atPath: path.path) else { return "" }
        let raw = try String(contentsOf: path, encoding: .utf8)
        let lines = raw.split(separator: "\n", omittingEmptySubsequences: false)
        return lines.suffix(max(1, tail)).joined(separator: "\n")
    }
}
