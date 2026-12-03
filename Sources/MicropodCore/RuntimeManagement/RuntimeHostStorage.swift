import Darwin
import Foundation

/// What the dedicated runtime keeps on disk under `RuntimeHost`
/// (`/Library/Application Support/Micropod/RuntimeHost`) and why each part
/// is kept. The root helper answers it for `micropod runtime prune` and
/// `micropod df`; an item nothing keeps is reclaimable.
public struct IsolatedRuntimeStorageReport: Codable, Sendable, Equatable {
    /// Item kinds. Strings, so an older client still decodes a newer report.
    public enum Kind {
        /// `apple/versions/<version>-<package sha>[-<incarnation>]`: one
        /// verified copy of an Apple container build.
        public static let appleRuntime = "apple-runtime"
        /// `tools/<sha>`: a worker, or `tools/<api sha>[-<guest sha>]`: a
        /// dedicated API and its guest tool.
        public static let tool = "tool"
        /// `apple/staging/<id>`: a package being expanded and verified.
        public static let staging = "staging"
        /// `tools/.api-*`, `.guest-*`, `.worker-*`: an install's temporary copy.
        public static let temporary = "temporary"
        /// `apple/packages/<sha>.pkg`: the verified package, kept for an
        /// offline repair.
        public static let package = "package"
        /// `components/`: setup-app copies a component update retains for a
        /// rollback, pruned by the update itself.
        public static let components = "components"
        /// Anything else: reported, never removed.
        public static let unrecognized = "unrecognized"
    }

    public struct Item: Codable, Sendable, Equatable {
        public let kind: String
        public let name: String
        /// Allocated bytes (st_blocks), as `du` counts them.
        public let bytes: Int64
        /// Why it is kept. Empty: nothing references it.
        public var keptFor: [String]
        public var reclaimable: Bool { keptFor.isEmpty }
        public init(kind: String, name: String, bytes: Int64, keptFor: [String]) {
            self.kind = kind
            self.name = name
            self.bytes = bytes
            self.keptFor = keptFor
        }
    }

    public var items: [Item]
    public var totalBytes: Int64
    public var reclaimableBytes: Int64
    /// False when part of the tree could not be read (a client without
    /// root reads only the world-readable parts), or the reasons are unknown.
    public var complete: Bool
    /// More items existed than a reply carries; the totals still count them.
    public var truncated: Bool
    /// Prune replies: what was removed, and its size.
    public var removed: [Item]?
    public var removedBytes: Int64?
    /// Why nothing was or can be pruned, or what failed.
    public var note: String?

    public init(
        items: [Item], complete: Bool, truncated: Bool = false, totalBytes: Int64? = nil,
        reclaimableBytes: Int64? = nil
    ) {
        self.items = items
        self.complete = complete
        self.truncated = truncated
        self.totalBytes = totalBytes ?? items.reduce(0) { $0 + $1.bytes }
        self.reclaimableBytes = reclaimableBytes ?? items.filter(\.reclaimable).reduce(0) { $0 + $1.bytes }
    }
}

/// The records that keep parts of `RuntimeHost`: the serving and staged
/// Apple builds, the rollback target, the dedicated API configurations, the
/// worker and anything a live process runs from.
public struct RuntimeHostReferences: Sendable, Equatable {
    /// Directory name under `apple/versions` → reasons.
    public private(set) var versions: [String: [String]] = [:]
    /// Directory name under `tools` → reasons.
    public private(set) var tools: [String: [String]] = [:]
    /// Set when the records could not be read: every item is kept for it.
    public private(set) var everything: String?

    public init() {}

    public mutating func keep(_ selection: ManagedRuntimeLocation.Selection?, for reason: String) {
        guard let selection else { return }
        add(&versions, selection.directoryName, reason)
    }

    public mutating func keepTool(_ directoryName: String?, for reason: String) {
        guard let directoryName, !directoryName.isEmpty else { return }
        add(&tools, directoryName, reason)
    }

    /// Keeps the version or tool directory `path` lies in, if it lies in one
    /// under `root`.
    public mutating func keep(path: String?, under root: URL, for reason: String) {
        guard let path else { return }
        for (area, isVersion) in [("apple/versions/", true), ("tools/", false)] {
            let prefix = root.standardizedFileURL.path + "/" + area
            guard path.hasPrefix(prefix) else { continue }
            let name = String(path.dropFirst(prefix.count).prefix { $0 != "/" })
            guard !name.isEmpty else { continue }
            if isVersion { add(&versions, name, reason) } else { add(&tools, name, reason) }
        }
    }

    /// The records are unknown: nothing may be called reclaimable.
    public mutating func keepEverything(for reason: String) { everything = reason }

    private func add(_ table: inout [String: [String]], _ name: String, _ reason: String) {
        if !(table[name]?.contains(reason) ?? false) { table[name, default: []].append(reason) }
    }
}

public enum RuntimeHostStorage {
    /// How many items (and removed items) a reply lists; the totals always
    /// count every item. Bounded so a reply stays well inside the client's
    /// 64 KiB response limit.
    public static let maximumItems = 64
    /// Entries one item's size walk visits before it stops counting.
    static let maximumEntriesPerItem = 50_000

    public static func versions(_ root: URL) -> URL { root.appendingPathComponent("apple/versions") }
    public static func staging(_ root: URL) -> URL { root.appendingPathComponent("apple/staging") }
    public static func packages(_ root: URL) -> URL { root.appendingPathComponent("apple/packages") }
    public static func tools(_ root: URL) -> URL { root.appendingPathComponent("tools") }

    /// `<version>-<64 hex>` with an optional `-<UUID>` incarnation, the only
    /// names `ManagedRuntimeLocation.Selection.directoryName` produces.
    public static func isVersionDirectoryName(_ name: String) -> Bool {
        guard !name.hasPrefix("."), !name.contains("/") else { return false }
        var rest = Substring(name)
        if rest.count > 37, let uuid = UUID(uuidString: String(rest.suffix(36))),
            rest.dropLast(36).hasSuffix("-"), uuid.uuidString == String(rest.suffix(36))
        {
            rest = rest.dropLast(37)
        }
        guard rest.count > 65, rest.dropLast(64).hasSuffix("-") else { return false }
        let digest = rest.suffix(64)
        let version = rest.dropLast(65)
        return isLowerHex(digest) && !version.isEmpty
            && version.allSatisfy { $0.isLetter || $0.isNumber || ".+_-".contains($0) }
    }

    /// `<64 hex>` (a worker, or an API without a guest tool) or
    /// `<64 hex>-<64 hex>` (an API and its guest tool).
    public static func isToolDirectoryName(_ name: String) -> Bool {
        let parts = name.split(separator: "-", omittingEmptySubsequences: false)
        return (parts.count == 1 || parts.count == 2) && parts.allSatisfy { $0.count == 64 && isLowerHex($0) }
    }

    /// `.api-<UUID>`, `.guest-<UUID>` and `.worker-<UUID>`: the temporary
    /// copies `RootRuntimeStorage` installs from.
    public static func isTemporaryToolName(_ name: String) -> Bool {
        for prefix in [".api-", ".guest-", ".worker-"] where name.hasPrefix(prefix) {
            let rest = String(name.dropFirst(prefix.count))
            return UUID(uuidString: rest)?.uuidString == rest
        }
        return false
    }

    static func isLowerHex<S: StringProtocol>(_ value: S) -> Bool {
        value.utf8.allSatisfy { (48...57).contains($0) || (97...102).contains($0) }
    }

    /// Every part of `root` and why it is kept, as a reply carries it.
    public static func inventory(root: URL, references: RuntimeHostReferences) -> IsolatedRuntimeStorageReport {
        let (items, complete) = inventoryItems(root: root, references: references)
        var report = bounded(items, complete: complete)
        if let everything = references.everything { report.note = everything }
        return report
    }

    /// A reply's report of `items`: at most ``maximumItems`` listed, every
    /// item counted.
    public static func bounded(_ items: [IsolatedRuntimeStorageReport.Item], complete: Bool)
        -> IsolatedRuntimeStorageReport
    {
        IsolatedRuntimeStorageReport(
            items: Array(items.prefix(maximumItems)), complete: complete, truncated: items.count > maximumItems,
            totalBytes: items.reduce(0) { $0 + $1.bytes },
            reclaimableBytes: items.filter(\.reclaimable).reduce(0) { $0 + $1.bytes })
    }

    /// Every part of `root` and why it is kept, unbounded. Read-only: lstat
    /// and directory listings, nothing is opened or followed.
    public static func inventoryItems(root: URL, references: RuntimeHostReferences) -> (
        items: [IsolatedRuntimeStorageReport.Item], complete: Bool
    ) {
        var items: [IsolatedRuntimeStorageReport.Item] = []
        var complete = true
        func add(_ kind: String, _ directory: URL, _ name: String, _ kept: [String]) {
            let (bytes, counted) = allocatedBytes(directory.appendingPathComponent(name))
            if !counted { complete = false }
            let reasons = references.everything == nil || !kept.isEmpty ? kept : ["records unreadable"]
            items.append(.init(kind: kind, name: name, bytes: bytes, keptFor: reasons))
        }
        func entries(_ directory: URL) -> [String] {
            var info = stat()
            guard lstat(directory.path, &info) == 0 else { return [] }
            guard info.st_mode & S_IFMT == S_IFDIR,
                let names = try? FileManager.default.contentsOfDirectory(atPath: directory.path)
            else {
                complete = false
                return []
            }
            return names.sorted()
        }

        let versions = versions(root)
        for name in entries(versions) {
            if isVersionDirectoryName(name), isDirectory(versions.appendingPathComponent(name)) {
                add(IsolatedRuntimeStorageReport.Kind.appleRuntime, versions, name, references.versions[name] ?? [])
            } else {
                add(IsolatedRuntimeStorageReport.Kind.unrecognized, versions, name, ["unrecognized"])
            }
        }
        let tools = tools(root)
        for name in entries(tools) {
            if isToolDirectoryName(name), isDirectory(tools.appendingPathComponent(name)) {
                add(IsolatedRuntimeStorageReport.Kind.tool, tools, name, references.tools[name] ?? [])
            } else if isTemporaryToolName(name) {
                add(IsolatedRuntimeStorageReport.Kind.temporary, tools, name, [])
            } else {
                add(IsolatedRuntimeStorageReport.Kind.unrecognized, tools, name, ["unrecognized"])
            }
        }
        let staging = staging(root)
        for name in entries(staging) {
            add(IsolatedRuntimeStorageReport.Kind.staging, staging, name, [])
        }
        let packages = packages(root)
        for name in entries(packages) {
            add(IsolatedRuntimeStorageReport.Kind.package, packages, name, ["offline repair"])
        }
        let components = root.appendingPathComponent("components")
        var info = stat()
        if lstat(components.path, &info) == 0 {
            add(IsolatedRuntimeStorageReport.Kind.components, root, "components", ["runtime update rollback"])
        }
        return (items, complete)
    }

    static func isDirectory(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0 && info.st_mode & S_IFMT == S_IFDIR
    }

    /// Allocated bytes of `url` and everything below it, by lstat: a link is
    /// counted as itself and never followed. `counted` is false when part of
    /// the tree could not be listed or the walk stopped at its bound.
    public static func allocatedBytes(_ url: URL) -> (bytes: Int64, counted: Bool) {
        var pending = [url.path]
        var bytes: Int64 = 0
        var visited = 0
        var counted = true
        while let path = pending.popLast() {
            visited += 1
            guard visited <= maximumEntriesPerItem else { return (bytes, false) }
            var info = stat()
            guard lstat(path, &info) == 0 else { continue }
            bytes += Int64(info.st_blocks) * 512
            guard info.st_mode & S_IFMT == S_IFDIR else { continue }
            guard let names = try? FileManager.default.contentsOfDirectory(atPath: path) else {
                counted = false
                continue
            }
            pending.append(contentsOf: names.map { path + "/" + $0 })
        }
        return (bytes, counted)
    }

    /// What an account without root can establish: the world-readable
    /// dedicated API configurations (serving and staged). The operation and
    /// component journals that name the rollback target are root-only.
    public static func readableReferences(root: URL, owner: uid_t = 0) -> RuntimeHostReferences {
        var references = RuntimeHostReferences()
        for (file, reason) in [
            ("api-configuration.json", "dedicated API"), ("pending-api-configuration.json", "staged dedicated API"),
        ] {
            guard
                let data = try? RuntimeDurableFile.read(
                    root.appendingPathComponent(file), maximumBytes: 16384, ownerUID: owner),
                let configuration = try? JSONDecoder().decode(IsolatedRuntimeAPIConfiguration.self, from: data)
            else { continue }
            references.keep(configuration.selection, for: reason)
            references.keepTool(configuration.toolDirectoryName, for: reason)
        }
        return references
    }

    /// The report a client builds without the helper: sizes of what it can
    /// read, and only the references it can read. Never complete.
    public static func localReport(root: URL = IsolatedRuntimePolicy.root) -> IsolatedRuntimeStorageReport? {
        var info = stat()
        guard lstat(root.path, &info) == 0, info.st_mode & S_IFMT == S_IFDIR else { return nil }
        // `components/`, staging and packages are root-only: an account
        // cannot size them, so they are left out rather than shown as empty.
        let items = inventoryItems(root: root, references: readableReferences(root: root)).items.filter {
            $0.kind != IsolatedRuntimeStorageReport.Kind.components
        }
        var report = bounded(items, complete: false)
        report.note =
            "Measured without the runtime helper: the root-only parts (staging, packages, components) and the "
            + "rollback record are not readable, so `reclaimable` is an upper bound. "
            + "`micropod runtime prune --dry-run` asks the helper"
        return report
    }
}
