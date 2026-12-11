import Containerization
import ContainerizationOCI
import Darwin
import Foundation
import MicropodCore

/// Fast Hypervisor.framework (`micropod-vmm`) backend for `micropod sandbox run`.
///
/// Boots an APFS CoW-cloned ext4 rootfs directly on `micropod-vmm` in ~100 ms cold
/// (~5-8x faster than Apple Virtualization.framework + vminitd, with zero `vmnet`
/// and zero macOS Local Network TCC prompts). Supports `-it` PTY + resize,
/// Virtio-FS shares (`:ro`, `:rw`, `:overlay` APFS CoW clones), `--allow-net`,
/// `--expose-host`, `--dns-resolver`, `--tmp-size`/`--no-tmpfs`, `--timeout`,
/// and `--from`/`--save-as` checkpoints sharing the same `~/.micropod/sandbox` store.
public enum HVFSandboxVM {
    public struct Assets: Sendable, Equatable {
        public let vmm: URL
        public let kernel: URL
        public let initrd: URL
    }

    public struct SpecPayload: Codable, Sendable {
        public var hostname: String
        public var network: Bool
        public var dns: [String]
        public var tmpfsTmp: Bool
        public var tmpSizeMiB: UInt64
        public var fastPoweroff: Bool
        public var shares: [SharePayload]

        private enum CodingKeys: String, CodingKey {
            case hostname, network, dns, shares
            case tmpfsTmp = "tmpfs_tmp"
            case tmpSizeMiB = "tmp_size_mib"
            case fastPoweroff = "fast_poweroff"
        }
    }

    public struct SharePayload: Codable, Sendable {
        public var tag: String
        public var target: String
        public var readOnly: Bool

        private enum CodingKeys: String, CodingKey {
            case tag, target
            case readOnly = "read_only"
        }
    }

    /// Resolve HVF VMM, kernel, and initrd assets from env overrides, `~/.micropod/hvf`,
    /// or beside the running executable. Returns `nil` if HVF assets are not staged.
    public static func resolveAssets(
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) -> Assets? {
        let fm = FileManager.default
        let layout = HVFMachineLayout(environment: environment)
        let payload = layout.resolvePayload()

        let vmm: URL? = {
            if let env = environment["MICROPOD_HVF_SANDBOX_VMM"] ?? environment["MICROPOD_CI_HVF_BIN"], !env.isEmpty {
                let u = URL(fileURLWithPath: NSString(string: env).expandingTildeInPath)
                if fm.isExecutableFile(atPath: u.path) { return u }
            }
            if fm.isExecutableFile(atPath: payload.vmm.path) { return payload.vmm }
            if let exe = Bundle.main.executableURL?.resolvingSymlinksInPath().deletingLastPathComponent() {
                let sib = exe.appendingPathComponent("micropod-vmm")
                if fm.isExecutableFile(atPath: sib.path) { return sib }
            }
            return nil
        }()

        let kernel: URL? = {
            if let env = environment["MICROPOD_HVF_SANDBOX_KERNEL"], !env.isEmpty {
                let u = URL(fileURLWithPath: NSString(string: env).expandingTildeInPath)
                if fm.fileExists(atPath: u.path) { return u }
            }
            if fm.fileExists(atPath: payload.kernel.path) { return payload.kernel }
            return nil
        }()

        let initrd: URL? = {
            if let env = environment["MICROPOD_HVF_SANDBOX_INITRD"], !env.isEmpty {
                let u = URL(fileURLWithPath: NSString(string: env).expandingTildeInPath)
                if fm.fileExists(atPath: u.path) { return u }
            }
            if fm.fileExists(atPath: payload.initrd.path) { return payload.initrd }
            return nil
        }()

        guard let vmm, let kernel, let initrd else { return nil }
        return Assets(vmm: vmm, kernel: kernel, initrd: initrd)
    }

    /// Whether `options` can execute on the fast HVF backend.
    /// Falls back to Apple Virtualization.framework only when explicitly requested
    /// (`MICROPOD_SANDBOX_BACKEND=vz`) or when VZ-specific features (rootless Docker,
    /// MITM egress policy, published host ports, or guestTool) are enabled.
    public static func canRun(
        _ options: SandboxVM.Options,
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) -> Bool {
        let backend = environment["MICROPOD_SANDBOX_BACKEND"]?.lowercased() ?? "auto"
        if backend == "vz" || backend == "apple" { return false }
        if options.rootlessDocker { return false }
        if !options.egress.isEmpty { return false }
        if !options.ports.isEmpty { return false }
        if options.guestTool != nil { return false }
        return resolveAssets(environment: environment) != nil
    }

    /// Boot an ephemeral HVF sandbox VM, execute the workload over vsock port 2380,
    /// shut down cleanly, and optionally save a checkpoint.
    public static func run(
        _ options: SandboxVM.Options,
        assets: Assets,
        progress: @Sendable (String) -> Void = { _ in }
    ) async throws -> Int32 {
        let trace = Trace()
        let id = "sbx-hvf-" + UUID().uuidString.lowercased().prefix(10)
        let runDir = SandboxVM.runsDir.appendingPathComponent(id)
        let fm = FileManager.default
        try fm.createDirectory(at: runDir, withIntermediateDirectories: true)
        StorageExclusion.excludeFromBackup(SandboxVM.runsDir.deletingLastPathComponent())
        defer { try? fm.removeItem(at: runDir) }

        let store = try SandboxVM.imageStore()
        let (baseDisk, imageRef, diskBytes) = try await SandboxVM.resolveBase(options, store: store, progress: progress)
        let image = try await store.get(reference: imageRef)
        let imageConfig = try await image.config(for: .current).config
        trace.mark("resolve")

        let rootfsPath = runDir.appendingPathComponent("rootfs.ext4")
        try SandboxVM.clone(baseDisk, to: rootfsPath)
        trace.mark("clone")

        // Prepare Virtio-FS shares (including APFS CoW overlay clones).
        var vmmShareArgs: [String] = []
        var specShares: [SharePayload] = []
        for (index, rawSpec) in options.mounts.enumerated() {
            let parsed = try parseMountSpec(rawSpec, runDir: runDir, index: index)
            let tag = "sbx-\(index)"
            let vmmSpec = parsed.readOnly ? "\(tag):\(parsed.hostPath):ro" : "\(tag):\(parsed.hostPath)"
            vmmShareArgs += ["--share", vmmSpec]
            specShares.append(SharePayload(tag: tag, target: parsed.guestPath, readOnly: parsed.readOnly))
        }

        let specDir = runDir.appendingPathComponent("spec")
        try fm.createDirectory(at: specDir, withIntermediateDirectories: true)
        let needsNet = options.network || !options.exposeHost.isEmpty
        let spec = SpecPayload(
            hostname: options.hostname,
            network: needsNet,
            dns: options.dnsResolvers,
            tmpfsTmp: options.tmpfsTmp,
            tmpSizeMiB: options.tmpSizeMiB ?? 0,
            fastPoweroff: options.saveAs == nil,
            shares: specShares
        )
        try JSONEncoder().encode(spec).write(to: specDir.appendingPathComponent("spec.json"), options: .atomic)

        // Build command argv, env, workdir from OCI image config + caller overrides.
        let argv: [String]
        if let entrypoint = options.entrypoint {
            argv = entrypoint + options.arguments
        } else if !options.arguments.isEmpty {
            argv = (imageConfig?.entrypoint ?? []) + options.arguments
        } else {
            let defaults = (imageConfig?.entrypoint ?? []) + (imageConfig?.cmd ?? [])
            argv = defaults.isEmpty ? ["/bin/sh"] : defaults
        }
        let env = SandboxVM.mergeEnv(imageConfig?.env ?? [], options.env)
        let workdir = options.workdir ?? imageConfig?.workingDir

        let execSock = runDir.appendingPathComponent("exec.sock")
        let consoleLog = runDir.appendingPathComponent("console.log")
        fm.createFile(atPath: consoleLog.path, contents: nil)
        let logHandle = try FileHandle(forWritingTo: consoleLog)

        var vmmArgs = [
            "--kernel", assets.kernel.path,
            "--initrd", assets.initrd.path,
            "--disk", rootfsPath.path,
            "--cpus", String(max(1, options.cpus)),
            "--memory-mib", String(max(256, options.memoryMiB)),
            "--share", "mp-spec:\(specDir.path):ro",
            "--vsock-expose", "\(execSock.path):\(HVFVsockExecClient.guestPort)",
            "--cmdline-append", "mp.mode=sandbox",
            "--cmdline-append", "mp.spec=1",
            "--cmdline-append", "rcupdate.rcu_expedited=1",
            "--cmdline-append", "swiotlb=noforce",
            "--cmdline-append", "workqueue.power_efficient=1",
            "--parent-pid", String(getpid()),
            "--quiet",
        ]
        if !needsNet {
            vmmArgs.append("--no-net")
        } else {
            for port in options.exposeHost {
                vmmArgs += ["--allow-host-port", String(port)]
            }
        }
        if options.saveAs == nil {
            // Ephemeral APFS clone deleted right after exit: avoid host F_BARRIERFSYNC stalls.
            vmmArgs += ["--disk-flush", "fsync"]
        }
        vmmArgs += vmmShareArgs

        let proc = Process()
        proc.executableURL = assets.vmm
        proc.arguments = vmmArgs
        proc.standardInput = FileHandle.nullDevice
        proc.standardOutput = logHandle
        proc.standardError = logHandle
        try proc.run()
        trace.mark("spawn")

        defer {
            if proc.isRunning {
                proc.terminate()
                let stopDeadline = ContinuousClock.now + .seconds(3)
                while proc.isRunning && ContinuousClock.now < stopDeadline {
                    usleep(10_000)
                }
                if proc.isRunning {
                    kill(proc.processIdentifier, SIGKILL)
                }
            }
            try? logHandle.close()
        }

        let execReq = HVFVsockExecClient.ExecRequest(
            argv: argv,
            env: env,
            workdir: workdir,
            tty: options.tty,
            poweroffOnExit: true
        )
        let exitCode = try await HVFVsockExecClient.run(
            socketPath: execSock.path,
            request: execReq,
            interactive: options.interactive,
            bootTimeout: options.bootTimeout,
            commandTimeoutSeconds: options.timeoutSeconds,
            isVMAlive: { proc.isRunning }
        )
        trace.mark("exec")

        // Wait for clean PSCI poweroff (remounts ext4 RO so checkpoints are crash-clean).
        let poweroffDeadline = ContinuousClock.now + .seconds(5)
        while proc.isRunning && ContinuousClock.now < poweroffDeadline {
            try await Task.sleep(for: .milliseconds(5))
        }
        if proc.isRunning {
            proc.terminate()
            let termDeadline = ContinuousClock.now + .seconds(2)
            while proc.isRunning && ContinuousClock.now < termDeadline {
                try await Task.sleep(for: .milliseconds(10))
            }
        }
        trace.mark("stop")

        if let name = options.saveAs, exitCode == 0 {
            try SandboxVM.saveCheckpoint(name: name, disk: rootfsPath, image: imageRef, diskBytes: diskBytes)
            progress("checkpoint '\(name)' saved")
        }
        trace.report()
        return exitCode
    }

    private struct ParsedShare {
        let hostPath: String
        let guestPath: String
        let readOnly: Bool
    }

    private static func parseMountSpec(_ spec: String, runDir: URL, index: Int) throws -> ParsedShare {
        let parts = spec.split(separator: ":", omittingEmptySubsequences: false).map(String.init)
        guard parts.count == 2 || (parts.count == 3 && ["ro", "rw", "overlay"].contains(parts[2])),
            !parts[0].isEmpty, parts[1].hasPrefix("/")
        else { throw MicropodError.message("mount '\(spec)' — want host:/guest[:ro|rw|overlay]") }
        let host = URL(fileURLWithPath: parts[0]).standardizedFileURL.path
        guard FileManager.default.fileExists(atPath: host) else {
            throw MicropodError.message("mount source \(host) does not exist")
        }
        let mode = parts.count == 3 ? parts[2] : "rw"
        if mode == "overlay" {
            guard host != "/" else {
                throw MicropodError.message("invalidArgument: refusing to overlay-mount /")
            }
            let cloneDst = runDir.appendingPathComponent(
                "mounts/\(index)-\(URL(fileURLWithPath: host).lastPathComponent)")
            try FileManager.default.createDirectory(
                at: cloneDst.deletingLastPathComponent(), withIntermediateDirectories: true)
            try SandboxVM.cloneTree(host, to: cloneDst.path)
            return ParsedShare(hostPath: cloneDst.path, guestPath: parts[1], readOnly: false)
        }
        return ParsedShare(hostPath: host, guestPath: parts[1], readOnly: mode == "ro")
    }
}
