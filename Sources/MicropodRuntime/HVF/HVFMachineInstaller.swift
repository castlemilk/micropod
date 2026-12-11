import Containerization
import ContainerizationEXT4
import ContainerizationExtras
import ContainerizationOCI
import Darwin
import Foundation
import MicropodCore
import SystemPackage

/// What `micropod machine install` copies into a root. Any asset left nil
/// keeps the root's existing copy; a root missing an asset needs its source.
public struct HVFInstallRequest: Sendable, Equatable {
    public var vmm: URL?
    public var kernel: URL?
    public var initrd: URL?
    public var tools: URL?
    /// ext4 image cloned (APFS `clonefile`) into `disk.ext4`.
    public var diskFrom: URL?
    /// OCI image unpacked into a fresh `disk.ext4` (instead of `diskFrom`).
    public var diskImage: String?
    public var diskBytes: UInt64
    /// Optional sparse ext4 cache disk size (`caches.ext4`, mounted at
    /// `/var/lib/micropod/caches`). Created only if absent; never replaced by `--replace-disk`.
    public var cacheDiskBytes: UInt64?
    /// The machine has no cache disk: machine.json stops expecting one
    /// (`cacheDiskBytes`). Refused while `caches.ext4` exists, since
    /// micropod-vmm would still attach it, and with `cacheDiskBytes`.
    public var noCacheDisk: Bool
    /// Allows a new disk to discard an existing machine disk.
    public var replaceDisk: Bool
    public var cpus: Int?
    public var memoryMiB: Int?
    public var workspace: String?
    /// machine.json `amd64`: "auto" or "off"; nil keeps what is set.
    public var amd64: String?
    /// Where missing runtime files come from, instead of the running
    /// executable's package: an app bundle (`Contents/MacOS/micropod-vmm`,
    /// `Contents/Resources/{vmlinux-hvf,mp-hvf-init.cpio,micropod-oci-tools,
    /// hvf-base-disk.ext4}`) or a directory holding the same files (a payload
    /// version's `Image` and `tools/` also work).
    public var distribution: URL?
    /// A disk source on another volume, which `clonefile` cannot clone, is
    /// copied (sparsely) instead of refused. `micropod setup` sets it.
    public var copyDiskAcrossVolumes: Bool

    public init(
        vmm: URL? = nil, kernel: URL? = nil, initrd: URL? = nil, tools: URL? = nil, diskFrom: URL? = nil,
        diskImage: String? = nil, diskBytes: UInt64 = 64 << 30, cacheDiskBytes: UInt64? = nil,
        noCacheDisk: Bool = false, replaceDisk: Bool = false, cpus: Int? = nil, memoryMiB: Int? = nil,
        workspace: String? = nil, distribution: URL? = nil, copyDiskAcrossVolumes: Bool = false,
        amd64: String? = nil
    ) {
        self.vmm = vmm
        self.kernel = kernel
        self.initrd = initrd
        self.tools = tools
        self.diskFrom = diskFrom
        self.diskImage = diskImage
        self.diskBytes = diskBytes
        self.cacheDiskBytes = cacheDiskBytes
        self.noCacheDisk = noCacheDisk
        self.replaceDisk = replaceDisk
        self.cpus = cpus
        self.memoryMiB = memoryMiB
        self.workspace = workspace
        self.distribution = distribution
        self.copyDiskAcrossVolumes = copyDiskAcrossVolumes
        self.amd64 = amd64
    }
}

public enum HVFMachineInstaller {
    public static let hypervisorEntitlement = "com.apple.security.hypervisor"

    /// The image Micropod's CI worker disk is unpacked from: Alpine with
    /// iptables, which the guest tools' `runner/start.sh` expects.
    public static let defaultDiskImage =
        "docker.io/library/docker:29.9.3-dind@sha256:7bf70dcb85c822e3fa6f2d332143e474b99147b9d7b39102b0cfe8b04a7dd61b"

    /// Installs into `layout`.
    ///
    /// Mutually exclusive with the machine: refuses while a supervisor runs
    /// or is being started, and holds `run/install.lock` (which every
    /// supervisor checks after taking its own lock) and `run/start.lock`
    /// (which on-demand starters take) for its whole run, so nothing can
    /// boot against a half-installed root.
    ///
    /// Every source is checked, and every fallible step — the disk pull and
    /// unpack or clone, the copies, the copied VMM's signature — is staged
    /// beside its target before anything installed is replaced: a bad
    /// request or a failed pull changes nothing. Staging an interrupted
    /// install left behind is removed by the next one.
    ///
    /// Returns what the installed machine lacks, for the caller to show as
    /// warnings: a cache disk machine.json expects that is gone.
    @discardableResult
    public static func install(
        _ request: HVFInstallRequest, layout: HVFMachineLayout, packagedExecutable: URL? = nil,
        progress: @Sendable (String) -> Void
    ) async throws -> [String] {
        try layout.validatePaths()
        let writing = try layout.holdAgainstRelocation("machine install")
        defer { writing?.release() }
        try refuseWhileRunning(layout)
        StorageExclusion.excludeFromBackup(layout.root)
        let fm = FileManager.default
        guard let installing = try HVFFileLock.acquire(layout.installLock, wait: .zero) else {
            throw MicropodError.message(
                "failedPrecondition: another `micropod machine install` is running on \(layout.root.path)")
        }
        defer { installing.release() }
        // A starter holds start.lock only until its supervisor holds the
        // supervisor lock; after that the check below sees the machine.
        guard
            let starting = try await HVFMachineClient.lock(
                layout.startLock, until: ContinuousClock.now + HVFMachineClient.startHandoverWait)
        else {
            throw MicropodError.message(
                "failedPrecondition: the hvf machine under \(layout.root.path) is being started; "
                    + "stop it first (`micropod machine stop`)")
        }
        defer { starting.release() }
        try refuseWhileRunning(layout)
        // A payload stage, activation, rollback or prune changes the boot
        // assets too: one of the two runs at a time.
        guard let updating = try HVFFileLock.acquire(layout.updateLock, wait: .milliseconds(250)) else {
            throw MicropodError.message(
                "failedPrecondition: an HVF payload update (stage, apply, rollback or prune) is running on "
                    + "\(layout.root.path); retry when it finishes")
        }
        defer { updating.release() }
        removeLeftovers(in: layout)
        if request.noCacheDisk {
            guard request.cacheDiskBytes == nil else {
                throw MicropodError.message(
                    "invalidArgument: --no-cache-disk and --cache-disk-size contradict each other")
            }
            guard !HVFMachineLayout.isRegularFile(layout.cacheDisk) else {
                throw MicropodError.message(
                    "failedPrecondition: \(layout.cacheDisk.path) exists, and micropod-vmm attaches it at every "
                        + "boot; --no-cache-disk only stops expecting a cache disk that is gone. Move or delete it "
                        + "first (the dependency caches on it go with it)")
            }
        }

        // machine.json as the install found it: what the install changes is
        // saved over what machine.json holds at the end, so a change another
        // writer saved during the copy (a host port, the cache policy) stays.
        let loaded = try HVFMachineConfig.load(from: layout.config)
        var config = loaded
        if let cpus = request.cpus { config.cpus = cpus }
        if let memoryMiB = request.memoryMiB { config.memoryMiB = memoryMiB }
        // "auto" is the default: saved as absent, as a machine.json without the key reads.
        if let amd64 = request.amd64 { config.amd64 = amd64 == "auto" ? nil : amd64 }
        if let workspace = request.workspace {
            config.workspace = workspace.isEmpty ? nil : HVFMachineLayout.canonicalPath(workspace)
        }
        try config.validate()
        if let workspace = config.workspace {
            var isDirectory: ObjCBool = false
            guard fm.fileExists(atPath: workspace, isDirectory: &isDirectory), isDirectory.boolValue else {
                throw MicropodError.message("invalidArgument: hvf workspace \(workspace) is not a directory")
            }
        }

        // Validate every source, and that nothing stays missing, up front.
        // Sources are read through symlinks (`copyfile` with COPYFILE_CLONE
        // would copy a link as a link).
        func resolved(_ url: URL?) -> URL? { url.map { URL(fileURLWithPath: HVFMachineLayout.canonicalPath($0.path)) } }
        let package =
            request.distribution.map { distributionDirectories(forDistribution: $0) }
            ?? packagedExecutable.flatMap { distributionDirectories(for: $0) }
        func source(_ explicit: URL?, target: URL, directory: URL?, name: String) -> URL? {
            if let explicit { return resolved(explicit) }
            guard !fm.fileExists(atPath: target.path), let directory else { return nil }
            return packaged(name, in: directory)
        }
        let vmm = source(request.vmm, target: layout.vmm, directory: package?.bin, name: "micropod-vmm")
        let kernel = source(request.kernel, target: layout.kernel, directory: package?.resources, name: "vmlinux-hvf")
        let initrd = source(
            request.initrd, target: layout.initrd, directory: package?.resources, name: "mp-hvf-init.cpio")
        let files: [(name: String, source: URL?, target: URL)] = [
            ("micropod-vmm", vmm, layout.vmm), ("Image", kernel, layout.kernel),
            ("mp-hvf-init.cpio", initrd, layout.initrd),
        ]
        let tools = source(
            request.tools, target: layout.tools, directory: package?.resources, name: "micropod-oci-tools")
        // A machine with no disk, and no disk named, gets the package's base
        // disk when it ships one.
        let baseDisk =
            request.diskFrom == nil && request.diskImage == nil && !HVFMachineLayout.isRegularFile(layout.disk)
            ? package.flatMap { packaged(baseDiskName, in: $0.resources) } : nil
        let diskFrom = resolved(request.diskFrom) ?? baseDisk
        // Versioned payloads are immutable: new boot assets go through a
        // stage and a probed activation, never into versions/<id>.
        let payload = layout.resolvePayload()
        if payload.isVersioned, [vmm, kernel, initrd, tools].contains(where: { $0 != nil }) {
            throw MicropodError.message(
                "failedPrecondition: \(layout.root.path) boots the versioned payload \(payload.id), which is "
                    + "immutable; stage new boot assets with `micropod update hvf stage --from <dir>` and activate "
                    + "them with `micropod update hvf apply` (nothing was changed)")
        }
        var unresolved: [String] = []
        for file in files {
            if let source = file.source {
                guard HVFMachineLayout.isRegularFile(source) else {
                    throw MicropodError.message("invalidArgument: \(file.name) source \(source.path) is not a file")
                }
            } else if !HVFMachineLayout.isRegularFile(file.target) {
                unresolved.append("--\(flag(for: file.name)) <\(file.name)>")
            }
        }
        if let vmm = files[0].source { try verifyHypervisorEntitlement(vmm) }
        if let tools {
            guard fm.fileExists(atPath: tools.appendingPathComponent("runner/start.sh").path) else {
                throw MicropodError.message(
                    "invalidArgument: \(tools.path) is not a guest tool bundle (no runner/start.sh)")
            }
        } else if layout.missingAssets().contains(where: { $0.hasPrefix("tools/") }) {
            unresolved.append("--tools <dir>")
        }
        if diskFrom != nil, request.diskImage != nil {
            throw MicropodError.message("invalidArgument: pass either --disk-from or --disk-image, not both")
        }
        let replacesDisk = diskFrom != nil || request.diskImage != nil
        if replacesDisk, HVFMachineLayout.isRegularFile(layout.disk), !request.replaceDisk {
            throw MicropodError.message(
                "failedPrecondition: \(layout.disk.path) already holds this machine's containers, images and "
                    + "volumes; pass --replace-disk to discard it")
        }
        if let disk = diskFrom {
            guard HVFMachineLayout.isRegularFile(disk) else {
                throw MicropodError.message("invalidArgument: disk source \(disk.path) is not a file")
            }
            guard isValidBaseDisk(disk) else {
                throw MicropodError.message("invalidArgument: \(disk.path) is not an ext4 image")
            }
        } else if let image = request.diskImage {
            guard request.diskBytes >= 1 << 30 else {
                throw MicropodError.message("invalidArgument: a machine disk needs at least 1 GiB")
            }
            _ = try Reference.parse(image)
        } else if !HVFMachineLayout.isRegularFile(layout.disk) {
            unresolved.append("--disk-from <ext4> (or --disk-image <ref>)")
        }
        guard unresolved.isEmpty else {
            throw MicropodError.message(
                "invalidArgument: \(layout.root.path) is missing assets; pass \(unresolved.joined(separator: " "))")
        }

        for directory in [layout.root, layout.runDirectory, layout.logsDirectory] {
            try fm.createDirectory(at: directory, withIntermediateDirectories: true)
        }
        // Stage: everything that can fail, before anything is replaced.
        var staged: [URL] = []
        defer { for url in staged { try? fm.removeItem(at: url) } }
        func stagingPath(for target: URL) -> URL {
            let url = target.deletingLastPathComponent()
                .appendingPathComponent(".install-\(UUID().uuidString)-\(target.lastPathComponent)")
            staged.append(url)
            return url
        }
        var stagedDisk: URL?
        var diskCopied = false
        if let disk = diskFrom {
            let into = stagingPath(for: layout.disk)
            diskCopied = try stageDisk(
                disk, into: into, root: layout.root, copyAcrossVolumes: request.copyDiskAcrossVolumes,
                progress: progress)
            stagedDisk = into
        } else if let image = request.diskImage {
            let into = stagingPath(for: layout.disk)
            let store = stagingPath(for: layout.root.appendingPathComponent("images"))
            try await provisionDisk(
                image: image, bytes: request.diskBytes, store: store, into: into, progress: progress)
            // The pulled blobs are only the unpack's input.
            try? fm.removeItem(at: store)
            stagedDisk = into
        }
        var stagedFiles: [(name: String, source: URL, staged: URL, target: URL)] = []
        for file in files {
            guard let source = file.source else { continue }
            let into = stagingPath(for: file.target)
            try copy(source, to: into)
            if file.target == layout.vmm {
                // The copy must still carry the signature that grants HVF access.
                try verifyHypervisorEntitlement(into)
            }
            stagedFiles.append((file.name, source, into, file.target))
        }
        var stagedTools: URL?
        if let tools {
            let into = stagingPath(for: layout.tools)
            try copy(tools, to: into)
            stagedTools = into
        }

        // Commit: renames within the root, disk last, then the config.
        for file in stagedFiles {
            try commit(file.staged, to: file.target)
            staged.removeAll { $0 == file.staged }
            progress("installed \(file.name) from \(file.source.path)")
        }
        if let stagedTools, let tools {
            try commit(stagedTools, to: layout.tools)
            staged.removeAll { $0 == stagedTools }
            progress("installed tools/ from \(tools.path)")
        }
        if let stagedDisk {
            try commit(stagedDisk, to: layout.disk)
            staged.removeAll { $0 == stagedDisk }
            // A new disk holds none of the old disk's containers.
            try? HVFContainerIndexStore(layout: layout).reset()
            if let disk = diskFrom {
                progress("\(diskCopied ? "copied" : "cloned") disk.ext4 from \(disk.path)")
            } else if let image = request.diskImage {
                progress("created disk.ext4 from \(image)")
            }
            if HVFMachineLayout.isRegularFile(layout.cacheDisk) {
                progress("preserved persistent caches.ext4")
            }
        }
        if let cacheBytes = request.cacheDiskBytes, !HVFMachineLayout.isRegularFile(layout.cacheDisk) {
            guard cacheBytes >= 256 << 20 else {
                throw MicropodError.message("invalidArgument: --cache-disk-size needs at least 256 MiB")
            }
            let stagedCache = stagingPath(for: layout.cacheDisk)
            try provisionCacheDisk(bytes: cacheBytes, into: stagedCache)
            try commit(stagedCache, to: layout.cacheDisk)
            staged.removeAll { $0 == stagedCache }
            progress("created persistent caches.ext4 (\(cacheBytes >> 20) MiB sparse ext4)")
            config.cacheDiskBytes = cacheBytes
        }
        // Every later boot expects the cache disk this one has (one installed
        // before machine.json recorded it, by its size); one that was expected
        // and is gone stays expected, and is reported, until --no-cache-disk.
        if request.noCacheDisk, let bytes = config.cacheDiskBytes {
            config.cacheDiskBytes = nil
            progress(
                "machine.json no longer expects a \(HVFCacheDiskState.gibibytes(bytes)) cache disk; the "
                    + "dependency caches live on the OS disk")
        }
        if config.cacheDiskBytes == nil, let size = layout.cacheDiskBytes() {
            config.cacheDiskBytes = size
        }
        let warnings = [layout.missingCacheDisk(config: config)].compactMap { $0 }
        try HVFMachineConfig.save(config, changing: loaded, layout: layout)
        progress("wrote \(layout.config.path) (\(config.cpus) vCPU, \(config.memoryMiB) MiB)")
        progress(buildKitReport(layout.missingBuildKitFiles()))
        return warnings
    }

    /// The base disk a package may ship (`Contents/Resources/` of the app,
    /// the root of the CLI tarball): an ext4 image (uncompressed or zstd-compressed)
    /// a new machine's disk is provisioned from when no disk is named.
    public static let baseDiskName = "hvf-base-disk.ext4"
    public static let compressedBaseDiskName = "hvf-base-disk.ext4.zst"

    /// Each layout file's names in a package: the distribution's, then a
    /// payload version's (`Image`, `tools/`).
    static let packagedNames: [String: [String]] = [
        "micropod-vmm": ["micropod-vmm"], "vmlinux-hvf": ["vmlinux-hvf", "Image"],
        "mp-hvf-init.cpio": ["mp-hvf-init.cpio"], "micropod-oci-tools": ["micropod-oci-tools", "tools"],
        baseDiskName: [baseDiskName, compressedBaseDiskName],
    ]

    /// Finds a bundled HVF base disk (`hvf-base-disk.ext4` or `hvf-base-disk.ext4.zst`)
    /// inside `resources`.
    public static func findBundledBaseDisk(in resources: URL) -> URL? {
        packaged(baseDiskName, in: resources)
    }

    /// `name` (or its payload-version spelling) inside `directory`, read
    /// through symlinks that stay inside it.
    static func packaged(_ name: String, in directory: URL) -> URL? {
        let canonicalDirectory = URL(fileURLWithPath: HVFMachineLayout.canonicalPath(directory.path))
        for candidate in packagedNames[name] ?? [name] {
            let member = directory.appendingPathComponent(candidate)
            guard FileManager.default.fileExists(atPath: member.path) else { continue }
            let canonical = URL(fileURLWithPath: HVFMachineLayout.canonicalPath(member.path))
            if canonical.pathComponents.starts(with: canonicalDirectory.pathComponents) { return canonical }
        }
        return nil
    }

    /// The bin and resources directories of an app bundle (`.app`, or any
    /// directory with `Contents/MacOS`) or of a plain directory.
    public static func distributionDirectories(forDistribution url: URL) -> (bin: URL, resources: URL) {
        let root = URL(fileURLWithPath: HVFMachineLayout.canonicalPath(url.path))
        let contents = root.appendingPathComponent("Contents")
        var isDirectory: ObjCBool = false
        if root.pathExtension == "app"
            || FileManager.default.fileExists(
                atPath: contents.appendingPathComponent("MacOS").path, isDirectory: &isDirectory)
                && isDirectory.boolValue
        {
            return (contents.appendingPathComponent("MacOS"), contents.appendingPathComponent("Resources"))
        }
        return (root, root)
    }

    /// The package the running executable came from: its app bundle, or
    /// the directory of a standalone (extracted tarball) CLI; nil for a
    /// development build.
    public static func packageDirectory(for executable: URL) -> URL? {
        let exe = URL(fileURLWithPath: HVFMachineLayout.canonicalPath(executable.path))
        switch CLIInstall.kind(of: exe) {
        case .appManaged(let app): return URL(fileURLWithPath: HVFMachineLayout.canonicalPath(app.path))
        case .standalone: return exe.deletingLastPathComponent()
        case .development: return nil
        }
    }

    /// Clones `disk` to `into` (APFS `clonefile`), decompressing first when `disk`
    /// is zstd-compressed (`hvf-base-disk.ext4.zst`); when cloning fails because
    /// they are on different volumes and `copyAcrossVolumes` allows it, copies
    /// it sparsely instead. Returns whether it copied/decompressed.
    static func stageDisk(
        _ disk: URL, into: URL, root: URL, copyAcrossVolumes: Bool,
        clone: (String, String) -> Int32 = { clonefile($0, $1, 0) == 0 ? 0 : errno },
        progress: (String) -> Void
    ) throws -> Bool {
        if isZstd(disk) {
            try decompressZstd(disk, to: into, progress: progress)
            guard chmod(into.path, 0o600) == 0 else { throw HVFFiles.posixError("chmod \(into.path)") }
            return true
        }
        var copied = false
        let code = clone(disk.path, into.path)
        if code != 0 {
            guard copyAcrossVolumes, [EXDEV, ENOTSUP, EOPNOTSUPP].contains(code) else {
                throw MicropodError.message(
                    "failedPrecondition: cannot clone \(disk.path) into \(root.path): "
                        + "\(String(cString: strerror(code))). The disk must be on the same APFS volume "
                        + "as the machine root (an instant `cp -c` copy-on-write clone)")
            }
            progress("\(disk.path) is on another volume than \(root.path): copying it (sparse)")
            unlink(into.path)
            let flags = copyfile_flags_t(COPYFILE_DATA | COPYFILE_DATA_SPARSE)
            guard copyfile(disk.path, into.path, nil, flags) == 0 else {
                throw HVFFiles.posixError("copy \(disk.path) to \(into.path)")
            }
            copied = true
        }
        guard chmod(into.path, 0o600) == 0 else { throw HVFFiles.posixError("chmod \(into.path)") }
        return copied
    }

    static func findZstdExecutable(environment: [String: String] = ProcessInfo.processInfo.environment) -> URL? {
        let fm = FileManager.default
        if let explicit = environment["MICROPOD_ZSTD"], !explicit.isEmpty, fm.isExecutableFile(atPath: explicit) {
            return URL(fileURLWithPath: explicit)
        }
        var candidates = ["/opt/homebrew/bin/zstd", "/usr/local/bin/zstd", "/usr/bin/zstd"]
        if let path = environment["PATH"] {
            for dir in path.split(separator: ":") {
                candidates.append(String(dir) + "/zstd")
            }
        }
        for path in candidates where fm.isExecutableFile(atPath: path) {
            return URL(fileURLWithPath: path)
        }
        return nil
    }

    static func decompressZstd(
        _ source: URL, to destination: URL,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        progress: (String) -> Void
    ) throws {
        guard let zstd = findZstdExecutable(environment: environment) else {
            throw MicropodError.message(
                "failedPrecondition: cannot decompress \(source.lastPathComponent): `zstd` is not installed "
                    + "(install zstd or pass --disk-from <ext4> / --disk-image default)")
        }
        progress("decompressing \(source.lastPathComponent) into \(destination.lastPathComponent)…")
        unlink(destination.path)
        // Pass --sparse so zeroed regions of the 4 GiB base disk remain APFS
        // sparse holes (~20 MiB allocated on disk instead of 4 GiB).
        let result = try run(zstd.path, ["-d", "-f", "-q", "--sparse", "-o", destination.path, source.path])
        guard result.status == 0 else {
            try? FileManager.default.removeItem(at: destination)
            throw MicropodError.message(
                "failedPrecondition: decompressing \(source.path) failed: "
                    + result.stderr.trimmingCharacters(in: .whitespacesAndNewlines))
        }
        guard isExt4(destination) else {
            try? FileManager.default.removeItem(at: destination)
            throw MicropodError.message("invalidArgument: decompressed \(source.path) is not a valid ext4 image")
        }
    }

    private static func distributionDirectories(for executable: URL) -> (bin: URL, resources: URL)? {
        let exe = URL(fileURLWithPath: HVFMachineLayout.canonicalPath(executable.path))
        switch CLIInstall.kind(of: exe) {
        case .appManaged(let app):
            let contents = URL(fileURLWithPath: HVFMachineLayout.canonicalPath(app.path)).appendingPathComponent(
                "Contents")
            return (contents.appendingPathComponent("MacOS"), contents.appendingPathComponent("Resources"))
        case .standalone:
            let directory = exe.deletingLastPathComponent()
            return (directory, directory)
        case .development:
            return nil
        }
    }

    /// What the installed tool bundle means for `docker buildx`.
    static func buildKitReport(_ missing: [String]) -> String {
        missing.isEmpty
            ? "guest tools ship BuildKit: `micropod machine buildkit-endpoint` names its socket"
            : "guest tools have no BuildKit (missing \(missing.joined(separator: ", "))): "
                + "this machine serves no buildx builder"
    }

    private static func refuseWhileRunning(_ layout: HVFMachineLayout) throws {
        if HVFFileLock.isHeld(layout.supervisorLock) {
            throw MicropodError.message(
                "failedPrecondition: the hvf machine under \(layout.root.path) is running; "
                    + "stop it first (`micropod machine stop`)")
        }
    }

    /// Staging (`.install-*`) and retired trees (`.retired-*`) an
    /// interrupted install left in the root, and the pull store earlier
    /// installers kept at `images/`. Only called under install.lock, so
    /// none of it belongs to a live install.
    static func removeLeftovers(in layout: HVFMachineLayout) {
        let fm = FileManager.default
        guard let names = try? fm.contentsOfDirectory(atPath: layout.root.path) else { return }
        for name in names where name.hasPrefix(".install-") || name.hasPrefix(".retired-") || name == "images" {
            try? fm.removeItem(at: layout.root.appendingPathComponent(name))
        }
    }

    /// Pulls `image` for this Mac's platform only into the staging `store`
    /// and unpacks it into a fresh journaled ext4 disk of `bytes` (sparse)
    /// at `disk`. The guest tools bring containerd and the engine; the
    /// image supplies the Linux userland they run on.
    static func provisionDisk(
        image: String, bytes: UInt64, store storePath: URL, into disk: URL, progress: @Sendable (String) -> Void
    ) async throws {
        let reference = try SandboxVM.normalize(image)
        let store = try ImageStore(path: storePath)
        progress("pulling \(reference)")
        // Bytes as they arrive: a first setup on a slow link shows motion.
        // The pull reports from its own tasks; its lines reach `progress`
        // here, through a stream that keeps only the newest.
        let (lines, reported) = AsyncStream<String>.makeStream(bufferingPolicy: .bufferingNewest(1))
        let meter = HVFDownloadProgress.Meter(reference: reference, report: { reported.yield($0) })
        async let pulling = pull(reference, from: store, meter: meter, finishing: reported)
        for await line in lines { progress(line) }
        let pulled = try await pulling
        progress("unpacking \(reference) into a \(bytes >> 30) GiB ext4 disk")
        // A journal: the disk outlives every VMM, including killed ones.
        _ = try await EXT4Unpacker(capacityInBytes: bytes, journal: .init(defaultMode: .ordered))
            .unpack(pulled, for: .current, at: disk)
        guard chmod(disk.path, 0o600) == 0 else { throw HVFFiles.posixError("chmod \(disk.path)") }
    }

    /// `store.pull` with its size events counted by `meter`; `finishing`
    /// ends when the pull does, either way.
    private static func pull(
        _ reference: String, from store: ImageStore, meter: HVFDownloadProgress.Meter,
        finishing: AsyncStream<String>.Continuation
    ) async throws -> Containerization.Image {
        defer { finishing.finish() }
        return try await store.pull(reference: reference, platform: .current) { events in
            for event in events {
                switch event {
                case .addSize(let bytes): meter.add(done: bytes)
                case .addTotalSize(let bytes): meter.add(total: bytes)
                default: break
                }
            }
        }
    }

    /// Formats a fresh sparse journaled ext4 disk for persistent dependency
    /// caches (`caches.ext4`), mounted at `/var/lib/micropod/caches`. BuildKit's
    /// state stays on the OS disk with the containerd snapshots it refers to.
    public static func provisionCacheDisk(bytes: UInt64, into disk: URL) throws {
        let formatter = try EXT4.Formatter(
            FilePath(disk), minDiskSize: bytes, journal: .init(defaultMode: .ordered))
        try formatter.close()
        guard chmod(disk.path, 0o600) == 0 else { throw HVFFiles.posixError("chmod \(disk.path)") }
    }

    private static func flag(for asset: String) -> String {
        switch asset {
        case "micropod-vmm": return "vmm"
        case "Image": return "kernel"
        default: return "initrd"
        }
    }

    /// Swaps a staged replacement in by rename: a new inode, so the kernel
    /// never serves a stale code signature for an executable rewritten in
    /// place. A staged item that is not swapped in stays the caller's to
    /// remove.
    private static func commit(_ staged: URL, to target: URL) throws {
        let fm = FileManager.default
        var isDirectory: ObjCBool = false
        guard fm.fileExists(atPath: target.path, isDirectory: &isDirectory), isDirectory.boolValue else {
            guard rename(staged.path, target.path) == 0 else { throw HVFFiles.posixError("install \(target.path)") }
            return
        }
        // rename(2) cannot replace a non-empty directory: move the old tree
        // aside first.
        let retired = target.deletingLastPathComponent()
            .appendingPathComponent(".retired-\(UUID().uuidString)-\(target.lastPathComponent)")
        try fm.moveItem(at: target, to: retired)
        guard rename(staged.path, target.path) == 0 else {
            let failure = HVFFiles.posixError("install \(target.path)")
            try? fm.moveItem(at: retired, to: target)
            throw failure
        }
        // Left behind only if this fails; the next install removes it.
        try? fm.removeItem(at: retired)
    }

    /// `copyfile(3)`: clones on APFS, copies elsewhere; recursive for trees.
    private static func copy(_ source: URL, to destination: URL) throws {
        var isDirectory: ObjCBool = false
        _ = FileManager.default.fileExists(atPath: source.path, isDirectory: &isDirectory)
        var flags = copyfile_flags_t(COPYFILE_ALL | COPYFILE_CLONE)
        if isDirectory.boolValue { flags |= copyfile_flags_t(COPYFILE_RECURSIVE) }
        guard copyfile(source.path, destination.path, nil, flags) == 0 else {
            throw HVFFiles.posixError("copy \(source.path) to \(destination.path)")
        }
    }

    /// `codesign --verify` plus the hypervisor entitlement in the signature.
    /// Without it Hypervisor.framework refuses `hv_vm_create`.
    /// When the binary carries a Developer ID authority, also verifies it belongs
    /// to Micropod's team (`WFTX6CN23F`); ad-hoc signatures remain permitted for
    /// local development builds.
    public static func verifyHypervisorEntitlement(_ binary: URL) throws {
        let verify = try run("/usr/bin/codesign", ["--verify", "--strict", binary.path])
        guard verify.status == 0 else {
            throw MicropodError.message(
                "failedPrecondition: \(binary.path) has no valid code signature: "
                    + verify.stderr.trimmingCharacters(in: .whitespacesAndNewlines))
        }
        let shown = try run("/usr/bin/codesign", ["-d", "--entitlements", "-", "--xml", binary.path])
        let entitlements =
            (try? PropertyListSerialization.propertyList(from: Data(shown.stdout.utf8), format: nil))
            as? [String: Any]
        guard shown.status == 0, entitlements?[hypervisorEntitlement] as? Bool == true else {
            throw MicropodError.message(
                "failedPrecondition: \(binary.path) is not signed with the \(hypervisorEntitlement) entitlement; "
                    + "sign it with `codesign --sign - --entitlements vmm/entitlements.plist --force \(binary.path)`")
        }
        let details = try run("/usr/bin/codesign", ["-dvv", binary.path])
        let combined = details.stdout + "\n" + details.stderr
        try verifyDeveloperIDTeamIfSigned(details: combined, path: binary.path)
    }

    /// Verifies that a Developer ID-signed binary matches Micropod's Team ID
    /// (`WFTX6CN23F`). Ad-hoc signed binaries (no `Authority=Developer ID`) pass.
    static func verifyDeveloperIDTeamIfSigned(
        details: String, path: String, expectedTeam: String = IsolatedRuntimePolicy.teamIdentifier
    ) throws {
        let lines = details.split(separator: "\n").map(String.init)
        let hasDeveloperID = lines.contains { $0.hasPrefix("Authority=Developer ID ") }
        guard hasDeveloperID else { return }
        let team = lines.first { $0.hasPrefix("TeamIdentifier=") }.map {
            String($0.dropFirst("TeamIdentifier=".count)).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        guard team == expectedTeam else {
            throw MicropodError.message(
                "failedPrecondition: \(path) is signed by Developer ID team '\(team ?? "unknown")', "
                    + "not Micropod's team \(expectedTeam)")
        }
    }

    private static func run(_ executable: String, _ arguments: [String]) throws -> (
        status: Int32, stdout: String, stderr: String
    ) {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: executable)
        process.arguments = arguments
        let out = Pipe()
        let err = Pipe()
        process.standardOutput = out
        process.standardError = err
        process.standardInput = FileHandle.nullDevice
        try process.run()
        let stdout = out.fileHandleForReading.readDataToEndOfFile()
        let stderr = err.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        return (
            process.terminationStatus, String(decoding: stdout, as: UTF8.self), String(decoding: stderr, as: UTF8.self)
        )
    }

    /// The ext4 superblock magic (0xEF53 at byte 1024 + 0x38).
    static func isExt4(_ url: URL) -> Bool {
        guard let handle = try? FileHandle(forReadingFrom: url) else { return false }
        defer { try? handle.close() }
        guard (try? handle.seek(toOffset: 1024 + 0x38)) != nil, let magic = try? handle.read(upToCount: 2),
            magic.count == 2
        else { return false }
        return magic[magic.startIndex] == 0x53 && magic[magic.startIndex + 1] == 0xEF
    }

    /// Zstandard frame magic (`0xFD2FB528`, little-endian `28 b5 2f fd`).
    static func isZstd(_ url: URL) -> Bool {
        guard let handle = try? FileHandle(forReadingFrom: url) else { return false }
        defer { try? handle.close() }
        guard let magic = try? handle.read(upToCount: 4), magic.count == 4 else { return false }
        return Array(magic) == [0x28, 0xB5, 0x2F, 0xFD]
    }

    /// Either an uncompressed ext4 image or a `.zst` Zstandard-compressed ext4 base disk.
    static func isValidBaseDisk(_ url: URL) -> Bool {
        isExt4(url) || (url.pathExtension.lowercased() == "zst" && isZstd(url))
    }
}
