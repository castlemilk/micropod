import Darwin
import Foundation

/// Where Micropod's bulky runtime data lives, and moving it to another
/// volume (an external drive on a rig whose internal disk is full).
///
/// Two trees hold the bulk:
/// - Apple `container`'s app root, `~/Library/Application Support/com.apple.container`:
///   images, container root filesystems, volumes, the k8s VM.
/// - Micropod's own data under `~/.micropod`: sandbox rootfs cache and
///   clones, checkpoints, the native k8s VM, build contexts.
///
/// A moved tree is reached through a **symlink at its default path**. That is
/// deliberate: `container system start` (1.5.0, `SystemStart.swift`) defaults
/// `--app-root` to `ApplicationRoot.defaultPath` and ignores
/// `CONTAINER_APP_ROOT`, so a setting would be lost by every plain start —
/// the app's own, a script's, the Cuttlefish agent's runtime repair. Through
/// a symlink every one of them lands on the configured volume, and Micropod's
/// own paths (which are built from `~/.micropod/…`) need no change either.
/// Each micropod tree moves whole, so the sandbox engine's APFS `clonefile`
/// keeps source and clone on one volume.
///
/// A missing volume is never papered over: the symlink dangles, the runtime
/// cannot start, and `health()` names the volume to mount.
public enum StorageLocation {
    /// `~/.micropod` subdirectories that move with the setting: the large,
    /// regenerable data. Sockets, config and the API daemon's binaries stay
    /// on the internal disk.
    public static let movedMicropodDirectories = [
        "hvf", "vms", "sandbox", "native", "k8s", "builds", "backup", "loads", "runner", "ci",
    ]

    /// Suffix of a tree moved aside by a relocation, kept until the user
    /// removes it (`removeOldData`).
    public static let oldDataSuffix = ".pre-relocate"

    public struct Paths: Sendable, Equatable {
        public var home: URL
        public init(home: URL = URL(fileURLWithPath: NSHomeDirectory())) { self.home = home }
        public var containerAppRoot: URL {
            home.appendingPathComponent("Library/Application Support/com.apple.container")
        }
        public var micropodHome: URL { home.appendingPathComponent(".micropod") }
        public var configFile: URL { micropodHome.appendingPathComponent("storage.json") }

        /// (default location, location under `root`) for every moved tree.
        public func trees(under root: URL) -> [(name: String, source: URL, target: URL)] {
            [("container", containerAppRoot, root.appendingPathComponent("container"))]
                + StorageLocation.movedMicropodDirectories.map {
                    ($0, micropodHome.appendingPathComponent($0), root.appendingPathComponent("micropod/\($0)"))
                }
        }
    }

    public struct Config: Codable, Sendable, Equatable {
        /// Absolute directory the data lives under; nil = the internal disk.
        public var root: String?
        /// The volume `root` is on, by UUID, and `root` relative to its mount
        /// point: a drive renamed or remounted at another `/Volumes/<name>`
        /// is still recognised (and relinked), and a disconnected one is
        /// named. Nil on the internal disk and in configs from before 0.11.10.
        public var volumeUUID: String?
        public var volumeName: String?
        public var relativePath: String?
        public init(root: String?, volumeUUID: String? = nil, volumeName: String? = nil, relativePath: String? = nil) {
            self.root = root
            self.volumeUUID = volumeUUID
            self.volumeName = volumeName
            self.relativePath = relativePath
        }

        /// A config for `root` on `volume` (nil: no volume identity).
        public static func at(_ root: URL, on volume: Volume?) -> Config {
            guard let volume, let uuid = volume.uuid, !volume.isInternal else { return Config(root: root.path) }
            let mount = volume.mountPoint.standardizedFileURL.path
            var relative = String(root.path.dropFirst(mount.count))
            while relative.hasPrefix("/") { relative.removeFirst() }
            return Config(root: root.path, volumeUUID: uuid, volumeName: volume.name, relativePath: relative)
        }

        /// Where the data lives now: the configured volume's current mount
        /// point plus the relative path, when that volume is among `mounted`;
        /// otherwise the recorded root.
        public func resolvedRoot(mounted: [Volume]) -> String? {
            guard let uuid = volumeUUID, let relativePath,
                let volume = mounted.first(where: { $0.uuid?.caseInsensitiveCompare(uuid) == .orderedSame })
            else { return root }
            return relativePath.isEmpty
                ? volume.mountPoint.standardizedFileURL.path
                : volume.mountPoint.appendingPathComponent(relativePath).standardizedFileURL.path
        }
    }

    public static func loadConfig(_ paths: Paths = Paths()) -> Config {
        guard let data = try? Data(contentsOf: paths.configFile),
            let config = try? JSONDecoder().decode(Config.self, from: data)
        else { return Config(root: nil) }
        return config
    }

    static func saveConfig(_ config: Config, _ paths: Paths) throws {
        try FileManager.default.createDirectory(at: paths.micropodHome, withIntermediateDirectories: true)
        StorageExclusion.excludeStandardDirectories(home: paths.home)
        if let root = config.root {
            let rootURL = URL(fileURLWithPath: root, isDirectory: true)
            StorageExclusion.excludeFromBackup(rootURL)
            StorageExclusion.excludeExternalVolumeFromSpotlight(rootURL)
        }
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        try encoder.encode(config).write(to: paths.configFile, options: .atomic)
    }

    // MARK: - Volumes

    public struct Volume: Sendable, Equatable {
        public enum Kind: String, Sendable, Equatable, Codable {
            /// The Mac's own disk (the volume holding the home directory).
            case `internal`
            /// A fixed external drive: Thunderbolt/USB SSD or HDD.
            case external
            /// Removable media: SD cards and the like.
            case removable
        }

        public var mountPoint: URL
        public var name: String
        /// `volumeTypeName`: "apfs", "hfs", "exfat", "msdos"…
        public var format: String
        public var availableBytes: Int64
        public var totalBytes: Int64
        public var isInternal: Bool
        public var isRemovable: Bool
        public var uuid: String? = nil
        /// Human format, e.g. "APFS" or "ExFAT" (falls back to `format`).
        public var formatDescription: String? = nil
        public var isEjectable: Bool = false

        public var isAPFS: Bool { format.lowercased() == "apfs" }
        public var kind: Kind { isInternal && !isRemovable ? .internal : isRemovable ? .removable : .external }
        public var usedBytes: Int64 { max(0, totalBytes - availableBytes) }
        /// Why it cannot hold the data, or nil when it can.
        public var unusableReason: String? { isAPFS ? nil : "Needs APFS — format it with Disk Utility" }
        /// The folder a click on this volume selects.
        public var defaultFolder: URL { mountPoint.appendingPathComponent("Micropod") }
    }

    /// One mounted volume as the system reports it, before filtering.
    /// Separate from `Volume` so the filtering is testable without disks.
    public struct VolumeDescriptor: Sendable, Equatable {
        public var volume: Volume
        public var isLocal: Bool
        public var isReadOnly: Bool
        public var isRootFileSystem: Bool
        /// Mounted from a disk image (a `.dmg`, per `hdiutil info`).
        public var isDiskImage: Bool
        public init(volume: Volume, isLocal: Bool, isReadOnly: Bool, isRootFileSystem: Bool, isDiskImage: Bool) {
            self.volume = volume
            self.isLocal = isLocal
            self.isReadOnly = isReadOnly
            self.isRootFileSystem = isRootFileSystem
            self.isDiskImage = isDiskImage
        }
    }

    private static let volumeKeys: Set<URLResourceKey> = [
        .volumeURLKey, .volumeNameKey, .volumeTypeNameKey, .volumeLocalizedFormatDescriptionKey,
        .volumeAvailableCapacityForImportantUsageKey, .volumeAvailableCapacityKey, .volumeTotalCapacityKey,
        .volumeIsInternalKey, .volumeIsRemovableKey, .volumeIsEjectableKey, .volumeIsLocalKey,
        .volumeIsReadOnlyKey, .volumeIsRootFileSystemKey, .volumeUUIDStringKey,
    ]

    private static func descriptor(at url: URL, diskImages: Set<String>) -> VolumeDescriptor? {
        guard let values = try? url.resourceValues(forKeys: volumeKeys), let mount = values.volume else { return nil }
        // "Important usage" counts purgeable space as free; fall back to the
        // plain figure where a filesystem (exFAT) does not report it.
        let available = values.volumeAvailableCapacityForImportantUsage ?? Int64(values.volumeAvailableCapacity ?? 0)
        let volume = Volume(
            mountPoint: mount, name: values.volumeName ?? mount.lastPathComponent,
            format: values.volumeTypeName ?? "unknown", availableBytes: available,
            totalBytes: Int64(values.volumeTotalCapacity ?? 0), isInternal: values.volumeIsInternal ?? false,
            isRemovable: values.volumeIsRemovable ?? false, uuid: values.volumeUUIDString,
            formatDescription: values.volumeLocalizedFormatDescription, isEjectable: values.volumeIsEjectable ?? false)
        return VolumeDescriptor(
            volume: volume, isLocal: values.volumeIsLocal ?? true, isReadOnly: values.volumeIsReadOnly ?? false,
            isRootFileSystem: values.volumeIsRootFileSystem ?? false,
            isDiskImage: diskImages.contains(mount.standardizedFileURL.path))
    }

    /// The volume `url` (or its nearest existing ancestor) is on.
    public static func volume(containing url: URL) -> Volume? {
        var probe = url.standardizedFileURL
        while !FileManager.default.fileExists(atPath: probe.path) {
            let parent = probe.deletingLastPathComponent()
            if parent.path == probe.path { return nil }
            probe = parent
        }
        return descriptor(at: probe, diskImages: [])?.volume
    }

    /// Whether a volume belongs in the picker: writable local storage, not
    /// the system's own volumes, backups, disk images or network shares.
    /// The home directory's volume (the internal Data volume, mounted under
    /// /System/Volumes) is kept: it is the default location.
    public static func isSelectable(_ d: VolumeDescriptor, homeVolume: URL?) -> Bool {
        let path = d.volume.mountPoint.standardizedFileURL.path
        if let homeVolume, path == homeVolume.standardizedFileURL.path { return d.volume.totalBytes > 0 }
        if d.volume.totalBytes <= 0 || !d.isLocal || d.isReadOnly || d.isDiskImage || d.isRootFileSystem {
            return false
        }
        if path == "/" || path.hasPrefix("/System/Volumes/") || path.hasPrefix("/private/") { return false }
        let name = d.volume.name
        if name == "Recovery" || name == "Preboot" || name == "VM" || name == "Update" { return false }
        // Time Machine: its APFS backup volumes and the snapshot mounts.
        let backupDB = d.volume.mountPoint.appendingPathComponent("Backups.backupdb").path
        if name.hasPrefix("Backups of ") || path.contains("/.timemachine/") || path.contains(".backupdb")
            || FileManager.default.fileExists(atPath: backupDB)
        {
            return false
        }
        return true
    }

    /// Filters and orders `descriptors` for the picker: the internal disk
    /// first, then other volumes by name. Duplicate mounts collapse.
    public static func classify(_ descriptors: [VolumeDescriptor], homeVolume: URL?) -> [Volume] {
        var seen = Set<String>()
        var volumes: [Volume] = []
        for d in descriptors where isSelectable(d, homeVolume: homeVolume) {
            let key = d.volume.uuid ?? d.volume.mountPoint.standardizedFileURL.path
            guard seen.insert(key).inserted else { continue }
            var volume = d.volume
            if let homeVolume, d.volume.mountPoint.standardizedFileURL.path == homeVolume.standardizedFileURL.path {
                volume.isInternal = true
                volume.isRemovable = false
            }
            volumes.append(volume)
        }
        let order: (Volume) -> Int = { $0.kind == .internal ? 0 : $0.kind == .external ? 1 : 2 }
        return volumes.sorted {
            (order($0), $0.name.localizedLowercase) < (order($1), $1.name.localizedLowercase)
        }
    }

    /// Writable local volumes a user could pick, internal disk first.
    public static func candidateVolumes(home: URL = URL(fileURLWithPath: NSHomeDirectory())) -> [Volume] {
        let images = diskImageMountPoints()
        var descriptors =
            (FileManager.default.mountedVolumeURLs(includingResourceValuesForKeys: Array(volumeKeys), options: [])
            ?? []).compactMap { descriptor(at: $0, diskImages: images) }
        let homeDescriptor = descriptor(at: home, diskImages: images)
        if let homeDescriptor { descriptors.insert(homeDescriptor, at: 0) }
        return classify(descriptors, homeVolume: homeDescriptor?.volume.mountPoint)
    }

    /// Mount points of attached disk images (`hdiutil info`): a mounted
    /// installer `.dmg` looks like any other external APFS/HFS volume.
    static func diskImageMountPoints() -> Set<String> {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/hdiutil")
        process.arguments = ["info", "-plist"]
        let out = Pipe()
        process.standardOutput = out
        process.standardError = FileHandle.nullDevice
        guard (try? process.run()) != nil else { return [] }
        let data = out.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        return parseDiskImageMountPoints(data)
    }

    static func parseDiskImageMountPoints(_ plist: Data) -> Set<String> {
        guard
            let root = try? PropertyListSerialization.propertyList(from: plist, format: nil) as? [String: Any],
            let images = root["images"] as? [[String: Any]]
        else { return [] }
        var mounts = Set<String>()
        for image in images {
            for entity in image["system-entities"] as? [[String: Any]] ?? [] {
                if let mount = entity["mount-point"] as? String {
                    mounts.insert(URL(fileURLWithPath: mount).standardizedFileURL.path)
                }
            }
        }
        return mounts
    }

    /// Resolves a `micropod storage set` argument: a path, or a volume's
    /// name or UUID among `volumes` (its `Micropod` folder). Nil when a
    /// name or UUID matches nothing.
    public static func resolveTarget(_ argument: String, volumes: [Volume]) -> String? {
        if argument.hasPrefix("/") || argument.hasPrefix("~") || argument.hasPrefix(".") {
            return (argument as NSString).expandingTildeInPath
        }
        let match =
            volumes.first { $0.uuid?.caseInsensitiveCompare(argument) == .orderedSame }
            ?? volumes.first { $0.name == argument }
            ?? volumes.first { $0.name.caseInsensitiveCompare(argument) == .orderedSame }
        return match?.defaultFolder.path
    }

    // MARK: - Space

    /// Space the move needs on the target: the data plus headroom (10%, at
    /// least 5 GiB) so containers can keep writing afterwards.
    public static func requiredBytes(forData data: Int64) -> Int64 {
        data + max(data / 10, 5 * 1_073_741_824)
    }

    /// Bytes on disk under `urls` (`du -sk`, following no links but the
    /// top-level ones: a moved tree is measured where it now lives).
    public static func estimateBytes(of urls: [URL]) -> Int64 {
        let existing = urls.map { $0.resolvingSymlinksInPath() }.filter {
            FileManager.default.fileExists(atPath: $0.path)
        }
        guard !existing.isEmpty else { return 0 }
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/du")
        process.arguments = ["-sk"] + existing.map(\.path)
        let out = Pipe()
        process.standardOutput = out
        process.standardError = FileHandle.nullDevice
        guard (try? process.run()) != nil else { return 0 }
        let text = String(decoding: out.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
        process.waitUntilExit()
        return text.split(separator: "\n").reduce(Int64(0)) { sum, line in
            sum + (Int64(line.split(whereSeparator: \.isWhitespace).first ?? "") ?? 0) * 1024
        }
    }

    /// The data a move to `root` would copy: every tree not already there.
    public static func dataToMove(root: String, paths: Paths = Paths()) -> [URL] {
        let rootURL = URL(fileURLWithPath: root).standardizedFileURL
        return paths.trees(under: rootURL).compactMap { _, source, target in
            if let link = try? FileManager.default.destinationOfSymbolicLink(atPath: source.path) {
                return URL(fileURLWithPath: link).standardizedFileURL == target ? nil : URL(fileURLWithPath: link)
            }
            return source
        }
    }

    // MARK: - Validation

    public enum Problem: Error, Equatable, CustomStringConvertible {
        case notAbsolute(String)
        case volumeNotMounted(String)
        case notAPFS(volume: String, format: String)
        case notWritable(String)
        case insideDefaultLocation(String)
        case targetNotEmpty(String)
        case doesNotFit(volume: String, needed: Int64, available: Int64)

        public var description: String {
            switch self {
            case .notAbsolute(let p): return "\(p) is not an absolute path"
            case .volumeNotMounted(let p):
                return "\(p) is not on a mounted volume (is the drive connected?)"
            case .notAPFS(let v, let f):
                return
                    "\(v) is \(f), not APFS: container and sandbox data rely on APFS clones and sparse files; reformat it as APFS"
            case .notWritable(let p): return "\(p) is not writable"
            case .insideDefaultLocation(let p):
                return
                    "\(p) is inside the data it would hold (pick a directory outside ~/.micropod and the container app root)"
            case .targetNotEmpty(let p):
                return "\(p) already holds data; pass --migrate only into an empty or Micropod-created directory"
            case .doesNotFit(let v, let needed, let available):
                return
                    "\(v) has \(ByteFormat.string(available)) free; the data needs \(ByteFormat.string(needed)) with headroom"
            }
        }
    }

    /// Checks `root` can hold the data. A path under `/Volumes/<name>` needs
    /// that volume mounted: the mount point itself must exist.
    public static func validate(root: String, paths: Paths = Paths()) -> [Problem] {
        guard root.hasPrefix("/") else { return [.notAbsolute(root)] }
        let url = URL(fileURLWithPath: root).standardizedFileURL
        let components = url.pathComponents
        if components.count >= 3, components[1] == "Volumes",
            !FileManager.default.fileExists(atPath: "/Volumes/\(components[2])")
        {
            return [.volumeNotMounted(root)]
        }
        for (_, source, _) in paths.trees(under: url)
        where url.path.hasPrefix(source.resolvingSymlinksInPath().path + "/")
            || url.path == source.path
        {
            return [.insideDefaultLocation(root)]
        }
        if url.path.hasPrefix(paths.micropodHome.path + "/") { return [.insideDefaultLocation(root)] }
        var problems: [Problem] = []
        guard let vol = volume(containing: url) else { return [.volumeNotMounted(root)] }
        if !vol.isAPFS { problems.append(.notAPFS(volume: vol.name, format: vol.format)) }
        var probe = url
        while !FileManager.default.fileExists(atPath: probe.path) { probe.deleteLastPathComponent() }
        if !FileManager.default.isWritableFile(atPath: probe.path) { problems.append(.notWritable(probe.path)) }
        return problems
    }

    // MARK: - Status

    public struct TreeStatus: Sendable, Equatable {
        public var name: String
        public var defaultPath: String
        /// Where the data actually is (the symlink's target when moved).
        public var location: String
        public var moved: Bool
        /// A moved tree whose target is gone: its volume is not mounted.
        public var missing: Bool
        public var oldDataLeft: Bool
    }

    public struct Status: Sendable, Equatable {
        public var configuredRoot: String?
        public var trees: [TreeStatus]
        /// Human-readable trouble, empty when healthy.
        public var problems: [String]
        /// The configured drive (by UUID) is not mounted: the runtime cannot
        /// start until it is reconnected.
        public var driveDisconnected: Bool = false
        /// The drive is mounted, but somewhere else (renamed, or remounted
        /// as `/Volumes/<name> 1`): `relink` points the data back at it.
        public var relinkTo: String? = nil
        public var volumeUUID: String? = nil
        public var volumeName: String? = nil
        public var healthy: Bool { problems.isEmpty }
    }

    /// `mounted` is consulted only for a config that names a volume by
    /// UUID; nil probes the system.
    public static func status(paths: Paths = Paths(), mounted: [Volume]? = nil) -> Status {
        let config = loadConfig(paths)
        let fm = FileManager.default
        var trees: [TreeStatus] = []
        var problems: [String] = []
        var disconnected = false
        var relinkTo: String?
        if let uuid = config.volumeUUID {
            let volumes = mounted ?? candidateVolumes(home: paths.home)
            if !volumes.contains(where: { $0.uuid?.caseInsensitiveCompare(uuid) == .orderedSame }) {
                disconnected = true
                problems.append(
                    "storage drive \(config.volumeName ?? uuid) is not connected: the runtime is stopped until it is")
            } else if let resolved = config.resolvedRoot(mounted: volumes), resolved != config.root {
                relinkTo = resolved
            }
        }
        let root = config.root.map { URL(fileURLWithPath: $0) } ?? paths.home
        for (name, source, _) in paths.trees(under: root) {
            let link = try? fm.destinationOfSymbolicLink(atPath: source.path)
            let target = link.map { URL(fileURLWithPath: $0, relativeTo: source.deletingLastPathComponent()).path }
            let missing = target.map { !fm.fileExists(atPath: $0) } ?? false
            let old = fm.fileExists(atPath: source.path + oldDataSuffix)
            trees.append(
                TreeStatus(
                    name: name, defaultPath: source.path, location: target ?? source.path, moved: link != nil,
                    missing: missing, oldDataLeft: old))
            if missing, let target, !disconnected, relinkTo == nil {
                problems.append(
                    "\(name) data is at \(target), which is not mounted (a locked or disconnected volume): "
                        + "unlock or connect it")
            }
        }
        if let relinkTo {
            problems.append(
                "storage drive \(config.volumeName ?? "") is now at \(relinkTo): relink (`micropod storage relink`)")
        }
        if let configured = config.root {
            let notMoved = trees.filter { !$0.moved && FileManager.default.fileExists(atPath: $0.defaultPath) }
            if !notMoved.isEmpty {
                problems.append(
                    "configured for \(configured) but \(notMoved.map(\.name).joined(separator: ", ")) still on the internal disk: run `micropod storage set \(configured) --migrate` again"
                )
            }
        }
        return Status(
            configuredRoot: config.root, trees: trees, problems: problems, driveDisconnected: disconnected,
            relinkTo: relinkTo, volumeUUID: config.volumeUUID, volumeName: config.volumeName)
    }

    /// Points the moved trees at the configured drive's current mount point
    /// (it was renamed or remounted elsewhere) and records the new root.
    /// Returns the trees relinked. The runtime is not touched: it could not
    /// start while the links dangled, so the caller starts it afterwards.
    @discardableResult
    public static func relink(paths: Paths = Paths(), mounted: [Volume]? = nil) throws -> [String] {
        var config = loadConfig(paths)
        let volumes = mounted ?? candidateVolumes(home: paths.home)
        guard let oldRoot = config.root, let newRoot = config.resolvedRoot(mounted: volumes), newRoot != oldRoot else {
            return []
        }
        let hold = try holdForRelocation(paths)
        defer { hold.release() }
        let fm = FileManager.default
        let newURL = URL(fileURLWithPath: newRoot)
        var relinked: [String] = []
        for (name, source, target) in paths.trees(under: newURL) {
            guard (try? fm.destinationOfSymbolicLink(atPath: source.path)) != nil else { continue }
            let staging = source.deletingLastPathComponent().appendingPathComponent(
                ".\(source.lastPathComponent).relink-\(getpid())")
            try? fm.removeItem(at: staging)
            try fm.createSymbolicLink(at: staging, withDestinationURL: target)
            guard rename(staging.path, source.path) == 0 else {
                let reason = String(cString: strerror(errno))
                try? fm.removeItem(at: staging)
                throw MicropodError.message("relinking \(source.path): \(reason)")
            }
            relinked.append(name)
        }
        config.root = newRoot
        try saveConfig(config, paths)
        return relinked
    }

    // MARK: - Applying

    /// Runs `container system stop|start`; injected so tests need no runtime.
    public typealias SystemControl = @Sendable (_ start: Bool) async throws -> Void

    public enum Step: Sendable, Equatable {
        case stopRuntime
        case copy(name: String, from: String, to: String)
        case moveAside(name: String, from: String, to: String)
        case link(name: String, at: String, to: String)
        case alreadyThere(name: String)
        case startRuntime
        /// A copy is about to be checked: `bytes` will be read and hashed
        /// (both sides; a sparse disk image's holes count).
        case verify(name: String, bytes: Int64)
        /// The check has hashed `hashed` of `of` bytes.
        case verifying(name: String, hashed: Int64, of: Int64)
    }

    /// Checks `copy` against `source` with progress: the size of the check
    /// first, then every few GiB hashed.
    static func verify(_ name: String, _ source: URL, _ copy: URL, progress: (Step) -> Void) throws {
        let total = bytesToVerify(source)
        progress(.verify(name: name, bytes: total))
        try withoutActuallyEscaping(progress) { report in
            try verifyCopy(of: source, at: copy) { hashed in
                report(.verifying(name: name, hashed: hashed, of: total))
            }
        }
    }

    /// Copies a tree for a move. Injected by tests to slow, fail or observe it.
    public typealias TreeCopier = @Sendable (_ from: URL, _ to: URL) throws -> Void

    public static let defaultCopier: TreeCopier = { from, to in _ = try TreeCopy.copy(from: from, to: to) }

    /// Moves every tree under `root` and points its default path there.
    /// `migrate` copies the current data across (`TreeCopy`, which keeps the
    /// holes in the HVF machine's sparse disk images; APFS clones are copied
    /// as separate files, and so are hard links between two trees); without
    /// it the new location starts empty. The old data is kept as
    /// `<default>.pre-relocate` either way; `removeOldData` deletes it once
    /// the move is complete. `progress` reports each step.
    ///
    /// The move holds the relocation lock and the HVF machine's supervisor
    /// lock from before the first copy until the last link is in place, so
    /// the machine cannot start on a tree being copied (`control` stops only
    /// Apple's `container` runtime). A copy is verified against its source
    /// in a staging directory before it is put in place. Each tree's step is
    /// journalled: a move cut short continues from the journal when run again.
    /// `checkpoint` is called after each journalled step; tests throw from it
    /// to cut a move short.
    public static func apply(
        root: String, migrate: Bool, paths: Paths = Paths(), control: SystemControl,
        estimate: @Sendable ([URL]) -> Int64 = { estimateBytes(of: $0) },
        copy: TreeCopier = defaultCopier,
        checkpoint: @Sendable (_ tree: String, _ step: String) throws -> Void = { _, _ in },
        progress: @Sendable (Step) -> Void = { _ in }
    ) async throws {
        let problems = validate(root: root, paths: paths)
        if let first = problems.first { throw MicropodError.message(first.description) }
        let hold = try holdForRelocation(paths)
        defer { hold.release() }
        let rootURL = URL(fileURLWithPath: root).standardizedFileURL
        let targetVolume = volume(containing: rootURL)
        // Refuse before stopping anything when the copy cannot fit.
        if migrate, let targetVolume {
            let needed = requiredBytes(forData: estimate(dataToMove(root: root, paths: paths)))
            if needed > targetVolume.availableBytes {
                let problem = Problem.doesNotFit(
                    volume: targetVolume.name, needed: needed, available: targetVolume.availableBytes)
                throw MicropodError.message(problem.description)
            }
        }
        // An unfinished move to the same root continues from its journal;
        // anything else starts a fresh one.
        var journal =
            loadJournal(paths).flatMap {
                $0.root == rootURL.path && $0.finished != true && $0.abandoned != true ? $0 : nil
            }
            ?? MoveJournal(root: rootURL.path, migrate: migrate)
        func record(_ name: String, _ phase: MoveJournal.Phase) throws {
            journal.phases[name] = phase
            try saveJournal(journal, paths)
            try checkpoint(name, phase.rawValue)
        }
        func noteUnlinking(_ name: String, _ from: URL) throws {
            var unlinking = journal.unlinking ?? [:]
            unlinking[name] = from.standardizedFileURL.path
            journal.unlinking = unlinking
            try saveJournal(journal, paths)
        }
        progress(.stopRuntime)
        try await control(false)
        do {
            for (name, source, target) in paths.trees(under: rootURL) {
                try moveTree(
                    name, source: source, target: target, migrate: migrate, journal: journal, hold: hold,
                    paths: paths, root: rootURL, copy: copy, record: record, noteUnlinking: noteUnlinking,
                    checkpoint: checkpoint,
                    progress: progress)
            }
            try saveConfig(Config.at(rootURL, on: targetVolume), paths)
            // Kept, marked finished: `removeOldData` deletes a moved-aside
            // copy only when a finished move to this root is on record.
            journal.finished = true
            try saveJournal(journal, paths)
        } catch {
            // Leave the runtime running on whatever is in place: a partial
            // move still has every tree reachable (aside or linked), and the
            // journal lets the same command finish it.
            progress(.startRuntime)
            try? await control(true)
            throw error
        }
        progress(.startRuntime)
        try await control(true)
    }

    private static func moveTree(
        _ name: String, source: URL, target: URL, migrate: Bool, journal: MoveJournal, hold: RelocationHold,
        paths: Paths, root: URL, copy: TreeCopier, record: (String, MoveJournal.Phase) throws -> Void,
        noteUnlinking: (String, URL) throws -> Void,
        checkpoint: (_ tree: String, _ step: String) throws -> Void, progress: (Step) -> Void
    ) throws {
        let fm = FileManager.default
        let current = (try? fm.destinationOfSymbolicLink(atPath: source.path)).map { URL(fileURLWithPath: $0) }
        if current?.standardizedFileURL == target {
            progress(.alreadyThere(name: name))
            try record(name, .linked)
            return
        }
        // An earlier run dropped the link to the previous location and was
        // cut short before the new link (the location is journalled only
        // after the copy was verified and placed). The default path is no
        // source: the data is at that previous location, and the target holds
        // its verified copy. This state never falls through to the copy
        // logic below, which could remove the target: finish the link, or
        // say what to do.
        let phase = journal.phases[name]
        if current == nil, let earlierPath = journal.unlinking?[name] {
            let earlier = URL(fileURLWithPath: earlierPath)
            guard fm.fileExists(atPath: target.path) else {
                throw MicropodError.message(
                    "this move's copy of \(name) at \(target.path) is missing, and the data it came from is at "
                        + "\(earlier.path): point \(source.path) back at it by hand (`ln -s`), then retry")
            }
            guard isMissingOrEmptyDirectory(source) else {
                throw MicropodError.message(
                    "\(source.path) holds data again (an install or setup recreates it), while this move's "
                        + "copy is at \(target.path) and the data it came from at \(earlier.path): move "
                        + "\(source.path) away, then run the same `micropod storage set` again to link the copy")
            }
            // With the previous location mounted, check the copy against it
            // again. Unmounted, the check made before the drop stands.
            if isDirectory(earlier) {
                do {
                    try verify(name, earlier, target, progress: progress)
                } catch {
                    throw MicropodError.message(
                        "the copy at \(target.path) no longer matches \(earlier.path), where \(name) was before "
                            + "this move (\(error.localizedDescription)): both are kept. Point \(source.path) back "
                            + "at one by hand (`ln -s`), then retry")
                }
            }
            try? fm.removeItem(at: source)
            try link(name, source: source, target: target, hold: hold, progress: progress)
            try record(name, .linked)
            return
        }
        let aside = URL(fileURLWithPath: source.path + oldDataSuffix)
        // The source was moved aside: by an earlier run that stopped before
        // the link, perhaps before it journalled the move-aside. The target
        // is then the verified copy and must never be removed: whatever is
        // at the default path now (an install or setup recreates it) is not
        // the data. Finish the link, or say what to move first.
        if current == nil, fm.fileExists(atPath: aside.path) {
            guard phase == .copied || phase == .aside, fm.fileExists(atPath: target.path) else {
                throw MicropodError.message(
                    "\(aside.path) is left from an earlier move and may be the only copy of that data: "
                        + "check it and move it away by hand before moving \(name) again")
            }
            guard isMissingOrEmptyDirectory(source) else {
                throw MicropodError.message(
                    "\(source.path) holds data again (an install or setup recreates it), while this move's "
                        + "verified copy is at \(target.path) and the original at \(aside.path): move "
                        + "\(source.path) away, then run the same `micropod storage set` again to link the copy")
            }
            try? fm.removeItem(at: source)
            try link(name, source: source, target: target, hold: hold, progress: progress)
            try record(name, .linked)
            return
        }
        try fm.createDirectory(at: target.deletingLastPathComponent(), withIntermediateDirectories: true)
        let dataAt = current ?? source
        let hasData = fm.fileExists(atPath: dataAt.path)
        if migrate, hasData {
            let earlier = journal.phases[name]
            var placed = false
            if earlier == .copied || earlier == .placing, fm.fileExists(atPath: target.path) {
                // Placed by an earlier run, perhaps cut short before it was
                // journalled as copied, or before the link: the default path
                // still serves the source, which may have changed since. Keep
                // the copy if it still verifies; otherwise copy again.
                do {
                    try verify(name, dataAt, target, progress: progress)
                    placed = true
                } catch {
                    try removeTree(.placedCopy(tree: name, root: root), paths: paths)
                }
            }
            if !placed {
                if !isMissingOrEmptyDirectory(target) {
                    throw MicropodError.message(Problem.targetNotEmpty(target.path).description)
                }
                let staging = target.deletingLastPathComponent().appendingPathComponent(
                    ".\(target.lastPathComponent).copying")
                try removeTree(.copyStaging(tree: name, root: root), paths: paths)
                progress(.copy(name: name, from: dataAt.path, to: target.path))
                do {
                    try copy(dataAt, staging)
                    try verify(name, dataAt, staging, progress: progress)
                } catch {
                    // A partial copy must not keep the disk full, nor block a retry.
                    try? removeTree(.copyStaging(tree: name, root: root), paths: paths)
                    throw error
                }
                try record(name, .placing)
                try? fm.removeItem(at: target)
                try fm.moveItem(at: staging, to: target)
                try checkpoint(name, "placed")
            }
        } else {
            try fm.createDirectory(at: target, withIntermediateDirectories: true)
        }
        try record(name, .copied)
        if let current {
            // Previously moved elsewhere: drop only the link; the old
            // location's data stays where it is. Where it is goes in the
            // journal first, for a run cut short right after the drop.
            try noteUnlinking(name, current)
            try fm.removeItem(at: source)
            try checkpoint(name, "link-removed")
            try record(name, .unlinked)
        } else if hasData {
            if fm.fileExists(atPath: aside.path) {
                throw MicropodError.message(
                    "\(aside.path) is left from an earlier move and may be the only copy of that data: "
                        + "check it and move it away by hand before moving \(name) again")
            }
            progress(.moveAside(name: name, from: source.path, to: aside.path))
            try fm.moveItem(at: source, to: aside)
            try record(name, .aside)
        }
        try link(name, source: source, target: target, hold: hold, progress: progress)
        try record(name, .linked)
    }

    /// Points `source` at `target`. For the HVF machine's tree, its new
    /// supervisor lock is held first, so the machine cannot start on the new
    /// tree before the move ends.
    private static func link(
        _ name: String, source: URL, target: URL, hold: RelocationHold, progress: (Step) -> Void
    ) throws {
        if name == "hvf", !(try hold.take(supervisorLock(target))) {
            throw MicropodError.message(hvfRunningMessage)
        }
        progress(.link(name: name, at: source.path, to: target.path))
        try FileManager.default.createDirectory(
            at: source.deletingLastPathComponent(), withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(at: source, withDestinationURL: target)
    }

    /// Moves the data back to the internal disk's default paths (copying it
    /// back with `migrate`) and clears the setting.
    ///
    /// With `migrate`, every moved tree's data must be reachable (its volume
    /// mounted and unlocked) and fit on the internal disk, or nothing is
    /// touched. Each tree is copied into a staging directory next to its
    /// default path, verified, and swapped with the link in one step
    /// (`renamex_np` `RENAME_SWAP`). A run cut short leaves each tree either
    /// linked or complete; running it again removes leftover staging and
    /// continues. The setting is cleared only when every tree is back.
    /// `available` is the free space of the internal disk; tests inject it.
    public static func reset(
        migrate: Bool, paths: Paths = Paths(), control: SystemControl,
        estimate: @Sendable ([URL]) -> Int64 = { estimateBytes(of: $0) },
        available: @Sendable (URL) -> Int64? = { volume(containing: $0)?.availableBytes },
        copy: TreeCopier = defaultCopier,
        progress: @Sendable (Step) -> Void = { _ in }
    ) async throws {
        let fm = FileManager.default
        let hold = try holdForRelocation(paths)
        defer { hold.release() }
        let moved: [(name: String, source: URL, target: URL)] = paths.trees(under: paths.home).compactMap {
            name, source, _ in
            guard let link = try? fm.destinationOfSymbolicLink(atPath: source.path) else { return nil }
            return (name, source, URL(fileURLWithPath: link, relativeTo: source.deletingLastPathComponent()))
        }
        if migrate {
            if let gone = moved.first(where: { !isDirectory($0.target) }) {
                throw MicropodError.message(
                    "\(gone.name) data is at \(gone.target.path), which is not available (a locked or "
                        + "disconnected volume): unlock or connect it and retry. `micropod storage reset` without "
                        + "--migrate starts on the internal disk without the data instead")
            }
            let needed = requiredBytes(forData: estimate(moved.map(\.target)))
            if let free = available(paths.home), needed > free {
                throw MicropodError.message(
                    Problem.doesNotFit(volume: "the internal disk", needed: needed, available: free).description)
            }
        }
        // A move cut short is over once the data goes back: a later `set` to
        // the same location must not resume it (and ask to move live data
        // away to link a stale copy).
        if var unfinished = loadJournal(paths), unfinished.finished != true, unfinished.abandoned != true {
            unfinished.abandoned = true
            try saveJournal(unfinished, paths)
        }
        progress(.stopRuntime)
        try await control(false)
        do {
            for (name, source, target) in moved {
                let staging = source.deletingLastPathComponent().appendingPathComponent(
                    ".\(source.lastPathComponent).reset-staging")
                try removeTree(.resetStaging(tree: name), paths: paths)
                if migrate {
                    progress(.copy(name: name, from: target.path, to: source.path))
                    do {
                        try copy(target, staging)
                        try verify(name, target, staging, progress: progress)
                    } catch {
                        try? removeTree(.resetStaging(tree: name), paths: paths)
                        throw error
                    }
                } else {
                    try fm.createDirectory(at: staging, withIntermediateDirectories: false)
                }
                if name == "hvf", !(try hold.take(supervisorLock(staging))) {
                    throw MicropodError.message(hvfRunningMessage)
                }
                guard renamex_np(staging.path, source.path, UInt32(RENAME_SWAP)) == 0 else {
                    throw MicropodError.message(
                        "putting \(name) back at \(source.path): \(String(cString: strerror(errno)))")
                }
                // The swap left the old link at the staging name.
                _ = unlink(staging.path)
            }
            try saveConfig(Config(root: nil), paths)
        } catch {
            progress(.startRuntime)
            try? await control(true)
            throw error
        }
        progress(.startRuntime)
        try await control(true)
    }

    static func isDirectory(_ url: URL) -> Bool {
        var isDir: ObjCBool = false
        return FileManager.default.fileExists(atPath: url.path, isDirectory: &isDir) && isDir.boolValue
    }

    /// Deletes the `.pre-relocate` copies a move left behind. Returns the
    /// paths removed. Refuses, deleting nothing, while any of them may be
    /// the only copy: its default path must link to an existing directory,
    /// and a finished move to the configured root must be on record (a
    /// missing or unfinished journal refuses). After `storage reset` the
    /// default path is a directory again and the copy left aside is the
    /// original from before the first move: `removeOldData` never deletes
    /// it, and says how to check before deleting it by hand.
    @discardableResult
    public static func removeOldData(paths: Paths = Paths()) throws -> [String] {
        let fm = FileManager.default
        var asides: [(name: String, path: String)] = []
        for (name, source, _) in paths.trees(under: paths.home) {
            let aside = source.path + oldDataSuffix
            guard fm.fileExists(atPath: aside) else { continue }
            if let refusal = asideRemovalRefusal(name, paths: paths) { throw MicropodError.message(refusal) }
            asides.append((name, aside))
        }
        // The descriptor walk: the original hvf tree has read-only
        // directories (`versions/<v>`, `tools`) `removeItem` cannot empty.
        for aside in asides { try removeTree(.movedAside(tree: aside.name), paths: paths) }
        return asides.map(\.path)
    }

    /// Why the `.pre-relocate` of `name` must be kept, or nil when it may
    /// go: its default path links to an existing directory, a finished move
    /// of that tree to the configured location is on record (a missing or
    /// unfinished journal refuses), and, for a move that copied the data
    /// (`--migrate`), the linked directory is not empty, so an emptied or
    /// replaced volume mounted at the same path authorises nothing.
    static func asideRemovalRefusal(_ name: String, paths: Paths) -> String? {
        let fm = FileManager.default
        guard let source = paths.trees(under: paths.home).first(where: { $0.name == name })?.source else {
            return "no data tree named \(name)"
        }
        let aside = source.path + oldDataSuffix
        guard
            let target = (try? fm.destinationOfSymbolicLink(atPath: source.path)).map({
                URL(fileURLWithPath: $0, relativeTo: source.deletingLastPathComponent())
            })
        else {
            return leftoverOriginalNote(aside: aside, source: source.path, bytes: nil)
        }
        let journal = loadJournal(paths)
        let configured = loadConfig(paths).root
        let finished =
            journal.map { $0.finished == true && $0.root == configured && $0.phases[name] == .linked } ?? false
        guard isDirectory(target), finished else {
            return "kept \(aside): no finished move of \(name) to the configured location is on record, so it "
                + "may be the only copy. Run the same `micropod storage set` again to finish or record the move, "
                + "then retry"
        }
        if journal?.migrate == true, (try? fm.contentsOfDirectory(atPath: target.path))?.isEmpty ?? true {
            return "kept \(aside): the move copied \(name) to \(target.path), which is empty now (an emptied "
                + "or replaced volume at the same path?), so this may be the only copy"
        }
        return nil
    }

    /// The `.pre-relocate` copies whose default path is a directory again
    /// (after `storage reset`): the originals from before the first move.
    public static func leftoverOriginals(paths: Paths = Paths()) -> [(aside: String, source: String)] {
        paths.trees(under: paths.home).compactMap { _, source, _ in
            let aside = source.path + oldDataSuffix
            guard FileManager.default.fileExists(atPath: aside),
                (try? FileManager.default.destinationOfSymbolicLink(atPath: source.path)) == nil
            else { return nil }
            return (aside, source.path)
        }
    }

    /// What a leftover original is, and the check to make before deleting it.
    public static func leftoverOriginalNote(aside: String, source: String, bytes: Int64?) -> String {
        let size = bytes.map { " (\(ByteFormat.string($0)))" } ?? ""
        return "\(aside)\(size) is the original from before the first move, not the data in use: "
            + "`micropod storage reset` put the moved data back at \(source). `micropod storage remove-old` "
            + "does not delete it. Before deleting it yourself, check that \(source) is complete: "
            + "`du -sh '\(source)' '\(aside)'` shows the sizes, and the engine starts from \(source) "
            + "(`micropod machine status`). Then: chmod -R u+w '\(aside)' && rm -rf '\(aside)'"
    }

    /// True while an HVF machine supervisor holds `hvf/run/supervisor.lock`
    /// (followed through a moved `hvf` link). The machine keeps `disk.ext4` and
    /// `caches.ext4` open and written: a copy taken then is not
    /// crash-consistent, and moving the tree aside leaves the VMM writing into
    /// the copy kept as `.pre-relocate`.
    public static func hvfMachineRunning(paths: Paths = Paths()) -> Bool {
        lockHeld(supervisorLock(paths.micropodHome.appendingPathComponent("hvf")))
    }
}
